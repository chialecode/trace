package build

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"trace.invalid/trace/internal/appdirs"
)

// PermissiveLicenses is the explicit allowlist of SPDX identifiers permitted in
// TRACE's Go dependency graph (docs/dev-rules/sources-and-safety.md).
var PermissiveLicenses = map[string]bool{
	"MIT":           true,
	"Apache-2.0":    true,
	"BSD-3-Clause":  true,
	"BSD-2-Clause":  true,
	"BSD-0-Clause":  true,
	"ISC":           true,
	"Unlicense":     true,
	"Public-Domain": true,
	"Zlib":          true,
	"CC0-1.0":       true,
	"OFL-1.1":       true,
}

var primaryLicenseFilenames = []string{
	"LICENSE", "LICENSE.md", "LICENSE.txt",
	"LICENSE-GO", "COPYING", "COPYING.md", "COPYING.txt",
}

// ClassifyLicenseText classifies a primary license text into an SPDX identifier,
// whether it is in PermissiveLicenses, and any matched forbidden copyleft family.
func ClassifyLicenseText(text string) (spdx string, permissive bool, forbidden string) {
	lower := strings.ToLower(strings.TrimSpace(text))
	if lower == "" {
		return "UNKNOWN", false, ""
	}
	// Reject copyleft / non-permissive licenses first.
	switch {
	case strings.Contains(lower, "gnu affero general public license"):
		return "", false, "AGPL"
	case strings.Contains(lower, "gnu lesser general public license"),
		strings.Contains(lower, "gnu library general public license"):
		return "", false, "LGPL"
	case strings.Contains(lower, "gnu general public license"):
		return "", false, "GPL"
	case strings.Contains(lower, "server side public license"):
		return "", false, "SSPL"
	case strings.Contains(lower, "business source license"):
		return "", false, "BSL"
	case strings.Contains(lower, "creative commons attribution-noncommercial"):
		return "", false, "CC-BY-NC"
	}

	switch {
	case strings.Contains(lower, "apache license") && strings.Contains(lower, "version 2.0"):
		spdx = "Apache-2.0"
	case strings.Contains(lower, "permission is hereby granted, free of charge") ||
		strings.Contains(lower, "the mit license") ||
		strings.HasPrefix(lower, "mit license"):
		spdx = "MIT"
	case strings.Contains(lower, "redistribution and use in source and binary forms") &&
		(strings.Contains(lower, "neither the name of") || strings.Contains(lower, "may not be used to endorse or promote")):
		spdx = "BSD-3-Clause"
	case strings.Contains(lower, "redistribution and use in source and binary forms") &&
		strings.Contains(lower, "redistributions in binary form must reproduce"):
		spdx = "BSD-2-Clause"
	case strings.Contains(lower, "permission to use, copy, modify, and/or distribute this software for any purpose with or without fee"):
		spdx = "BSD-0-Clause"
	case strings.Contains(lower, "permission to use, copy, modify, and/or distribute this software") &&
		strings.Contains(lower, "provided that the above copyright notice"):
		spdx = "ISC"
	case strings.Contains(lower, "this is free and unencumbered software released into the public domain") ||
		strings.Contains(lower, "the unlicense"):
		spdx = "Unlicense"
	case strings.Contains(lower, "cc0 1.0 universal") || strings.Contains(lower, "creative commons zero"):
		spdx = "CC0-1.0"
	case strings.Contains(lower, "this software is provided 'as-is'") &&
		strings.Contains(lower, "altered source versions must be plainly marked"):
		spdx = "Zlib"
	case strings.Contains(lower, "sil open font license"):
		spdx = "OFL-1.1"
	case strings.Contains(lower, "dedicated to the public domain") || strings.Contains(lower, "released into the public domain"):
		spdx = "Public-Domain"
	default:
		return "UNKNOWN", false, ""
	}
	return spdx, PermissiveLicenses[spdx], ""
}

// ParseGoModRequired parses required module paths -> versions from go.mod text.
func ParseGoModRequired(raw []byte) map[string]string {
	out := make(map[string]string)
	inRequire := false
	for _, rawLine := range strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(rawLine)
		if idx := strings.Index(line, "//"); idx >= 0 {
			line = strings.TrimSpace(line[:idx])
		}
		if line == "" {
			continue
		}
		switch {
		case strings.HasPrefix(line, "require ("):
			inRequire = true
		case inRequire && line == ")":
			inRequire = false
		case strings.HasPrefix(line, "require "):
			fields := strings.Fields(strings.TrimPrefix(line, "require "))
			if len(fields) >= 2 {
				out[fields[0]] = fields[1]
			}
		case inRequire:
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				out[fields[0]] = fields[1]
			}
		}
	}
	return out
}

// parseNoticeGoModules extracts "- <modulePath> <version>" entries from Sections
// 2 and 3 of root THIRD-PARTY-NOTICES.txt.
func parseNoticeGoModules(tpn string) map[string]string {
	out := make(map[string]string)
	inGoSection := false
	for _, rawLine := range strings.Split(strings.ReplaceAll(tpn, "\r\n", "\n"), "\n") {
		trimmed := strings.TrimSpace(rawLine)
		if strings.HasPrefix(trimmed, "2. DIRECT GO MODULE") || strings.HasPrefix(trimmed, "3. INDIRECT GO MODULE") {
			inGoSection = true
			continue
		}
		if strings.HasPrefix(trimmed, "4. ") || strings.HasPrefix(trimmed, "5. ") || strings.HasPrefix(trimmed, "6. ") {
			inGoSection = false
			continue
		}
		if !inGoSection || !strings.HasPrefix(trimmed, "- ") {
			continue
		}
		fields := strings.Fields(strings.TrimPrefix(trimmed, "- "))
		if len(fields) >= 2 && strings.Contains(fields[0], ".") && strings.HasPrefix(fields[1], "v") {
			out[fields[0]] = fields[1]
		}
	}
	return out
}

func listAllGoModules(root string) ([]goModuleInfo, error) {
	cmd := exec.Command("go", "list", "-m", "-json", "all")
	cmd.Dir = root
	cmd.Env = append(CleanGitEnv(os.Environ()), "CGO_ENABLED=0")
	appdirs.SetSubprocessQuiet(cmd)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("go list -m -json all: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	dec := json.NewDecoder(bytes.NewReader(out))
	var mods []goModuleInfo
	for {
		var m goModuleInfo
		if err := dec.Decode(&m); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, fmt.Errorf("decode go list -m -json all: %w", err)
		}
		if m.Main {
			continue
		}
		mods = append(mods, m)
	}
	return mods, nil
}

func listCompiledModulePaths(root string) (map[string]bool, error) {
	cmd := exec.Command("go", "list", "-deps", "-f", `{{if and .Module (not .Module.Main)}}{{.Module.Path}}{{end}}`, ".", "./cmd/...", "./internal/...", "./tools/...")
	cmd.Dir = root
	cmd.Env = append(CleanGitEnv(os.Environ()), "CGO_ENABLED=0")
	appdirs.SetSubprocessQuiet(cmd)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("go list -deps: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	used := make(map[string]bool)
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		p := strings.TrimSpace(line)
		if p != "" {
			used[p] = true
		}
	}
	return used, nil
}

// AuditThirdPartyNotices verifies that:
//  1. Root THIRD-PARTY-NOTICES.txt exists and uses LF line endings.
//  2. Every required/compiled module resolved by `go list -m -json all` is
//     documented in THIRD-PARTY-NOTICES.txt at its exact locked version.
//  3. No stale Go module remains listed in THIRD-PARTY-NOTICES.txt that is no
//     longer required or compiled.
//  4. Every downloaded required/compiled module's upstream license file passes
//     the permissive license allowlist with zero GPL/AGPL/LGPL/SSPL violations.
func AuditThirdPartyNotices(root string) error {
	compiledPaths, err := listCompiledModulePaths(root)
	if err != nil {
		return err
	}
	return AuditThirdPartyNoticesForModules(root, compiledPaths)
}

// AuditThirdPartyNoticesForModules reuses a caller's go list -deps result.
func AuditThirdPartyNoticesForModules(root string, compiledPaths map[string]bool) error {
	tpnRaw, err := os.ReadFile(filepath.Join(root, "THIRD-PARTY-NOTICES.txt"))
	if err != nil {
		return fmt.Errorf("read THIRD-PARTY-NOTICES.txt: %w", err)
	}
	goModRaw, err := os.ReadFile(filepath.Join(root, "go.mod"))
	if err != nil {
		return fmt.Errorf("read go.mod: %w", err)
	}
	allMods, err := listAllGoModules(root)
	if err != nil {
		return err
	}
	return auditThirdPartyNoticesWith(tpnRaw, goModRaw, allMods, compiledPaths, os.ReadFile)
}

func auditThirdPartyNoticesWith(
	tpnRaw []byte,
	goModRaw []byte,
	allMods []goModuleInfo,
	compiledPaths map[string]bool,
	readFile func(string) ([]byte, error),
) error {
	if bytes.Contains(tpnRaw, []byte("\r\n")) {
		return errors.New("THIRD-PARTY-NOTICES.txt must use LF line endings")
	}
	tpn := string(tpnRaw)
	goModReq := ParseGoModRequired(goModRaw)
	if len(goModReq) == 0 {
		return errors.New("go.mod parsed 0 required modules")
	}

	byPath := make(map[string]goModuleInfo, len(allMods))
	for _, m := range allMods {
		byPath[m.Path] = m
	}

	activePaths := make(map[string]bool, len(goModReq)+len(compiledPaths))
	for p := range goModReq {
		activePaths[p] = true
	}
	for p := range compiledPaths {
		activePaths[p] = true
	}

	sortedPaths := make([]string, 0, len(activePaths))
	for p := range activePaths {
		sortedPaths = append(sortedPaths, p)
	}
	sort.Strings(sortedPaths)

	noticeMods := parseNoticeGoModules(tpn)
	var errs []string

	for _, modPath := range sortedPaths {
		m, ok := byPath[modPath]
		if !ok {
			m = goModuleInfo{Path: modPath, Version: goModReq[modPath]}
		}
		if m.Version == "" {
			errs = append(errs, fmt.Sprintf("module %s has empty resolved version", modPath))
			continue
		}

		// 1. Coverage + version drift check against THIRD-PARTY-NOTICES.txt.
		recordedVer, listed := noticeMods[modPath]
		if !listed {
			errs = append(errs, fmt.Sprintf("THIRD-PARTY-NOTICES.txt missing Go module %s %s", modPath, m.Version))
		} else if recordedVer != m.Version {
			errs = append(errs, fmt.Sprintf("THIRD-PARTY-NOTICES.txt version drift for %s: notices has %s, go list resolved %s", modPath, recordedVer, m.Version))
		}

		// 2. Permissive license allowlist check on module's primary license text.
		licText, err := readModulePrimaryLicense(m, readFile)
		if err != nil {
			errs = append(errs, err.Error())
			continue
		}
		if licText != "" {
			spdx, permissive, forbidden := ClassifyLicenseText(licText)
			if forbidden != "" {
				errs = append(errs, fmt.Sprintf("module %s %s uses forbidden license %s", modPath, m.Version, forbidden))
			} else if !permissive {
				errs = append(errs, fmt.Sprintf("module %s %s license %q is not in permissive allowlist", modPath, m.Version, spdx))
			}
		}
	}

	// 3. Detect stale Go module notices no longer present in go.mod / build graph.
	var stalePaths []string
	for p := range noticeMods {
		if !activePaths[p] {
			stalePaths = append(stalePaths, p)
		}
	}
	sort.Strings(stalePaths)
	for _, p := range stalePaths {
		errs = append(errs, fmt.Sprintf("THIRD-PARTY-NOTICES.txt lists stale Go module %s %s absent from go.mod/build", p, noticeMods[p]))
	}

	if len(errs) > 0 {
		return errors.New(strings.Join(errs, "\n"))
	}
	return nil
}

func readModulePrimaryLicense(m goModuleInfo, readFile func(string) ([]byte, error)) (string, error) {
	if m.Dir == "" {
		// Module is not present in the local module cache (e.g. tool-only indirect
		// dep on an offline/minimal cache); fallback to exact-version supplement if any.
		if m.Path == "github.com/yeqown/reedsolomon" && m.Version == "v1.0.0" {
			return reedSolomonLicense, nil
		}
		return "", nil
	}
	var parts []string
	for _, name := range primaryLicenseFilenames {
		raw, err := readFile(filepath.Join(m.Dir, name))
		if err == nil && len(bytes.TrimSpace(raw)) > 0 {
			parts = append(parts, string(raw))
		}
	}
	if len(parts) > 0 {
		return strings.Join(parts, "\n\n"), nil
	}
	if m.Path == "github.com/yeqown/reedsolomon" && m.Version == "v1.0.0" {
		return reedSolomonLicense, nil
	}
	return "", fmt.Errorf("missing primary license file for module %s %s in %s", m.Path, m.Version, m.Dir)
}
