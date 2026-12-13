package main

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"trace.invalid/trace/internal/appdirs"
)

type stagedEntry struct {
	relPath string
	oid     string
	mode    string
	isMD    bool
}

func scanMarkdownHygiene(label, text string, refTerms []string, siblingMatchers []siblingMatcher) []string {
	var findings []string
	if m := winAbsPathRe.FindString(text); m != "" {
		findings = append(findings, fmt.Sprintf("%s: contains local Windows absolute path %q", label, m))
	}
	if m := unixHomeRe.FindString(text); m != "" {
		findings = append(findings, fmt.Sprintf("%s: contains local Unix home path %q", label, m))
	}
	if m := cookieLeakRe.FindString(text); m != "" {
		findings = append(findings, fmt.Sprintf("%s: contains Cookie/token value %q", label, redactSecretMatch(m)))
	}
	for _, redacted := range findXSecretLeaks(text) {
		findings = append(findings, fmt.Sprintf("%s: contains Cookie/token value %q", label, redacted))
	}
	if m := signedURLLeakRe.FindString(text); m != "" {
		findings = append(findings, fmt.Sprintf("%s: contains signed URL %q", label, redactSignedURL(m)))
	} else if m := signedQueryLeakRe.FindString(text); m != "" {
		findings = append(findings, fmt.Sprintf("%s: contains signed URL %q", label, redactSignedQuery(m)))
	}
	for _, redacted := range findXSignedURLLeaks(text) {
		findings = append(findings, fmt.Sprintf("%s: contains signed URL %q", label, redacted))
	}

	lowerText := strings.ToLower(text)
	for _, term := range refTerms {
		if strings.Contains(lowerText, strings.ToLower(term)) {
			findings = append(findings, fmt.Sprintf("%s: contains reference project name %q", label, term))
		}
	}
	for _, sm := range siblingMatchers {
		if sm.matches(text) {
			findings = append(findings, fmt.Sprintf("%s: contains sibling repository mention %q", label, sm.name))
		}
	}
	return findings
}

func isForbiddenStagedSecretPath(relSlash string) bool {
	lower := strings.ToLower(strings.TrimSpace(relSlash))
	if lower == "" {
		return false
	}
	base := strings.ToLower(filepath.Base(lower))
	if base == ".env.example" || base == ".env.sample" || base == ".env.template" {
		return false
	}
	if base == ".env.local" || base == ".env" || strings.HasPrefix(base, ".env.") {
		return true
	}
	if strings.HasPrefix(lower, ".local/") {
		return true
	}
	return false
}

// parseStageEntries parses NUL-delimited `git ls-files --stage -z` output.
// Each record has the form "<mode> <oid> <stage>\t<path>".
func parseStageEntries(raw []byte) []stagedEntry {
	var out []stagedEntry
	for _, rec := range bytes.Split(raw, []byte{0}) {
		if len(rec) == 0 {
			continue
		}
		meta, pathPart, ok := bytes.Cut(rec, []byte{'\t'})
		if !ok {
			continue
		}
		fields := strings.Fields(string(meta))
		if len(fields) < 3 {
			continue
		}
		mode, oid := fields[0], fields[1]
		rel := filepath.ToSlash(strings.TrimSpace(string(pathPart)))
		if rel == "" || oid == "" {
			continue
		}
		out = append(out, stagedEntry{
			relPath: rel,
			oid:     oid,
			mode:    mode,
			isMD:    strings.HasSuffix(strings.ToLower(rel), ".md"),
		})
	}
	return out
}

// readGitBlobsBatch reads all requested blob OIDs in a single `git cat-file --batch`
// subprocess (avoiding per-file `git show` process storms on Windows). Blobs larger
// than maxBytes are streamed directly to io.Discard without buffering in memory.
func readGitBlobsBatch(absRoot string, oids []string, maxBytes int64) (map[string][]byte, error) {
	if len(oids) == 0 {
		return nil, nil
	}
	var stdinBuf bytes.Buffer
	for _, oid := range oids {
		stdinBuf.WriteString(oid)
		stdinBuf.WriteByte('\n')
	}

	cmd := exec.Command("git", "cat-file", "--batch")
	cmd.Dir = absRoot
	cmd.Env = cleanGitEnv(os.Environ())
	appdirs.SetSubprocessQuiet(cmd)
	cmd.Stdin = &stdinBuf
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return nil, err
	}

	blobs := make(map[string][]byte, len(oids))
	br := bufio.NewReaderSize(stdoutPipe, 64*1024)
	var readErr error
	for _, wantOID := range oids {
		header, err := br.ReadString('\n')
		if err != nil {
			readErr = fmt.Errorf("git cat-file --batch header for %s: %w", wantOID, err)
			break
		}
		header = strings.TrimRight(header, "\r\n")
		parts := strings.Fields(header)
		if len(parts) < 2 {
			readErr = fmt.Errorf("git cat-file --batch malformed header %q", header)
			break
		}
		if parts[1] == "missing" || parts[1] == "ambiguous" {
			continue
		}
		if len(parts) < 3 {
			readErr = fmt.Errorf("git cat-file --batch incomplete header %q", header)
			break
		}
		size, parseErr := strconv.ParseInt(parts[2], 10, 64)
		if parseErr != nil || size < 0 {
			readErr = fmt.Errorf("git cat-file --batch invalid size in %q", header)
			break
		}
		if parts[1] != "blob" || size > maxBytes {
			if _, copyErr := io.CopyN(io.Discard, br, size+1); copyErr != nil {
				readErr = fmt.Errorf("git cat-file --batch skip %s: %w", parts[0], copyErr)
				break
			}
			continue
		}
		buf := make([]byte, size)
		if _, fullErr := io.ReadFull(br, buf); fullErr != nil {
			readErr = fmt.Errorf("git cat-file --batch read %s: %w", parts[0], fullErr)
			break
		}
		// Consume the single LF terminator emitted after each object payload.
		if _, lfErr := br.ReadByte(); lfErr != nil {
			readErr = fmt.Errorf("git cat-file --batch trailing LF for %s: %w", parts[0], lfErr)
			break
		}
		blobs[parts[0]] = buf
	}

	waitErr := cmd.Wait()
	if readErr != nil {
		return nil, readErr
	}
	if waitErr != nil {
		return nil, fmt.Errorf("git cat-file --batch: %w: %s", waitErr, strings.TrimSpace(stderr.String()))
	}
	return blobs, nil
}

// scanGitIndex performs the Git Index half of dual-snapshot scanning using
// `git ls-files --stage -z` and a single batched `git cat-file --batch` call.
// It catches leaks staged in the index even if the working tree was later
// cleaned without re-staging.
func scanGitIndex(absRoot string, refTerms []string, siblingMatchers []siblingMatcher) ([]string, error) {
	if _, statErr := os.Stat(filepath.Join(absRoot, ".git")); statErr != nil {
		return nil, nil
	}
	stageOut, err := runGitQuiet(absRoot, "ls-files", "--stage", "-z")
	if err != nil {
		return nil, nil
	}
	entries := parseStageEntries(stageOut)
	if len(entries) == 0 {
		return nil, nil
	}

	var findings []string
	var toScan []stagedEntry
	oidSet := make(map[string]bool)
	var uniqueOIDs []string

	for _, ent := range entries {
		if isForbiddenStagedSecretPath(ent.relPath) {
			findings = append(findings, fmt.Sprintf("%s (staged): forbidden local/secret file staged in git index", ent.relPath))
			continue
		}
		if ent.mode != "100644" && ent.mode != "100755" {
			continue
		}
		if !ent.isMD && !(len(siblingMatchers) > 0 && shouldScanTrackedPathForSibling(ent.relPath)) {
			continue
		}
		toScan = append(toScan, ent)
		if !oidSet[ent.oid] {
			oidSet[ent.oid] = true
			uniqueOIDs = append(uniqueOIDs, ent.oid)
		}
	}

	sort.Strings(uniqueOIDs)
	blobs, err := readGitBlobsBatch(absRoot, uniqueOIDs, maxSiblingScanBytes)
	if err != nil {
		return findings, err
	}

	sort.Slice(toScan, func(i, j int) bool {
		if toScan[i].relPath != toScan[j].relPath {
			return toScan[i].relPath < toScan[j].relPath
		}
		return toScan[i].oid < toScan[j].oid
	})

	for _, ent := range toScan {
		raw, ok := blobs[ent.oid]
		if !ok || len(raw) == 0 || isBinaryContent(raw) {
			continue
		}
		text := string(raw)
		label := ent.relPath + " (staged)"
		if ent.isMD {
			findings = append(findings, scanMarkdownHygiene(label, text, refTerms, siblingMatchers)...)
			continue
		}
		for _, sm := range siblingMatchers {
			if sm.matches(text) {
				findings = append(findings, fmt.Sprintf("%s: contains sibling repository mention %q", label, sm.name))
			}
		}
	}
	return findings, nil
}
