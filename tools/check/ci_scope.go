package main

import (
	"fmt"
	"io"
	"os"
	"strings"
)

const zeroGitSHA = "0000000000000000000000000000000000000000"

type ciScopeResult struct {
	DocsOnly bool
	Reason   string
	Files    []string
}

// classifyCIScope determines whether a CI event (pull_request or push) affects
// strictly documentation files (Markdown outside .github/ and docs/assets/*.{png,svg}).
// Any missing/unknown base commit, empty diff, error, or non-doc file fails closed
// to DocsOnly=false so code/workflow/license/lockfile changes always run full CI.
func classifyCIScope(
	eventName, baseSHA, beforeSHA string,
	commitExists func(sha string) bool,
	diffFiles func(spec string) ([]string, error),
) ciScopeResult {
	event := strings.TrimSpace(eventName)
	base := ""
	diffRangeSep := ".."
	switch event {
	case "pull_request", "pull_request_target":
		base = strings.TrimSpace(baseSHA)
		diffRangeSep = "..."
	default:
		cand := strings.TrimSpace(beforeSHA)
		if cand != "" && cand != zeroGitSHA {
			base = cand
		}
	}
	if base == "" {
		return ciScopeResult{DocsOnly: false, Reason: "no valid base commit"}
	}
	if !commitExists(base) {
		return ciScopeResult{DocsOnly: false, Reason: fmt.Sprintf("base commit %s not found locally", shortRef(base))}
	}
	files, err := diffFiles(base + diffRangeSep + "HEAD")
	if err != nil {
		return ciScopeResult{DocsOnly: false, Reason: fmt.Sprintf("git diff failed: %v", err)}
	}
	var nonEmpty []string
	for _, f := range files {
		if p := normalizeRepoPath(f); p != "" {
			nonEmpty = append(nonEmpty, p)
		}
	}
	if len(nonEmpty) == 0 {
		return ciScopeResult{DocsOnly: false, Reason: "empty changed file list"}
	}
	for _, f := range nonEmpty {
		if !isDocsOnlyFile(f) {
			return ciScopeResult{
				DocsOnly: false,
				Reason:   fmt.Sprintf("non-doc file changed: %s", f),
				Files:    nonEmpty,
			}
		}
	}
	return ciScopeResult{
		DocsOnly: true,
		Reason:   fmt.Sprintf("all %d changed file(s) are docs-only", len(nonEmpty)),
		Files:    nonEmpty,
	}
}

func runCIScope(eventName, baseSHA, beforeSHA, githubOutput string, stdout, stderr io.Writer) error {
	if strings.TrimSpace(eventName) == "" {
		eventName = os.Getenv("GITHUB_EVENT_NAME")
	}
	if strings.TrimSpace(baseSHA) == "" {
		baseSHA = os.Getenv("BASE_SHA")
	}
	if strings.TrimSpace(beforeSHA) == "" {
		beforeSHA = os.Getenv("BEFORE_SHA")
	}
	if strings.TrimSpace(githubOutput) == "" {
		githubOutput = os.Getenv("GITHUB_OUTPUT")
	}

	commitExists := func(sha string) bool {
		_, err := runCmd("git", "cat-file", "-e", sha+"^{commit}")
		return err == nil
	}
	diffFiles := func(spec string) ([]string, error) {
		out, err := runCmdStdout("git", "diff", "--name-only", spec)
		if err != nil {
			return nil, err
		}
		return strings.Split(strings.ReplaceAll(out, "\r\n", "\n"), "\n"), nil
	}

	res := classifyCIScope(eventName, baseSHA, beforeSHA, commitExists, diffFiles)
	line := fmt.Sprintf("docs_only=%t\n", res.DocsOnly)
	fmt.Fprint(stdout, line)
	fmt.Fprintf(stderr, "[check -ci-scope] %s (%s)\n", strings.TrimSpace(line), res.Reason)
	return writeCIScopeOutput(githubOutput, line)
}

func writeCIScopeOutput(path, line string) error {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("write GITHUB_OUTPUT %s: %w", path, err)
	}
	defer f.Close()
	if _, err := io.WriteString(f, line); err != nil {
		return fmt.Errorf("write GITHUB_OUTPUT %s: %w", path, err)
	}
	return nil
}
