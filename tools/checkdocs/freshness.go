package main

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

type goModInfo struct {
	ModulePath  string
	GoVersion   string
	GoMajorMin  string
	DirectDeps  map[string]string
	AllDeps     map[string]string
	ToolModules map[string]bool
}

var (
	goModDirectiveRe       = regexp.MustCompile(`^go\s+(\d+\.\d+)(?:\.(\d+))?$`)
	goModModuleRe          = regexp.MustCompile(`^module\s+(\S+)$`)
	goVersionCiteRe        = regexp.MustCompile(`(?i)(?:^|[^A-Za-z0-9_]|%20)go(?:[ \t` + "`" + `-]+(?:>=?[ \t]*)?|%20)?(\d+\.\d+)(?:\.\d+)?\b`)
	mygoVersionCiteRe      = regexp.MustCompile(`(?i)(?:^|[^A-Za-z0-9_]|%20)mygo(?:[ \t` + "`" + `-]+|%20)+v?(\d+\.\d+)(?:\.\d+)?\b`)
	sqliteDepVersionCiteRe = regexp.MustCompile(`(?i)modernc\.org/sqlite[ \t@` + "`" + `]+v?(\d+\.\d+)(?:\.\d+)?\b`)
	mp4ffDepVersionCiteRe  = regexp.MustCompile(`(?i)(?:github\.com/Eyevinn/|\b)mp4ff[ \t@` + "`" + `]+v?(\d+\.\d+)(?:\.\d+)?\b`)

	currentSchemaVersionRe = regexp.MustCompile(`(?m)^[ \t]*(?:const[ \t]+)?CurrentSchemaVersion(?:[ \t]+int)?[ \t]*=[ \t]*(\d+)\b`)
	schemaVersionRefRe     = regexp.MustCompile(`(?i)\bschema[ \t]+v(\d+)\b`)
	libraryDBVersionRefRe  = regexp.MustCompile(`(?i)library\.db` + "`?" + `(?:[ \t（(]+|[ \t]+(?:保持|stays?)[ \t]+)v(\d+)\b`)

	mdLinkDestStripRe    = regexp.MustCompile(`\]\([^)]*\)`)
	httpURLStripRe       = regexp.MustCompile(`https?://[^\s"'<>` + "`" + `)]+`)
	negationCueRe        = regexp.MustCompile(`(?i)(?:零|无需|无|不依赖|不使用|不引入|不含|并非|非|脱离|告别了?|去掉|\b(?:zero|no|non|without|not|never|neither|nor|free\s+of|instead\s+of|rather\s+than)\b)`)
	affirmativeRebreakRe = regexp.MustCompile(`(?i)(?:,\s*(?:and\s+)?|\bbut\s+|\bwhile\s+)(?:uses?|using|built\s+with|powered\s+by|based\s+on|depends?\s+on|requires?|embeds?|ships?\s+with)\b|(?:但|而|却|改)(?:使用|采用|基于|依赖|引入)`)
	plannedLineRe        = regexp.MustCompile(`(?i)规划中|尚未实现|\bplanned\b|not\s+yet\s+implemented`)

	h2HeadingRe    = regexp.MustCompile(`(?m)^##[ \t]+\S`)
	mdImgRe        = regexp.MustCompile(`!\[[^\]]*\]\(([^)]+)\)`)
	htmlImgSrcRe   = regexp.MustCompile(`(?i)<img\b[^>]*\bsrc=["']([^"']+)["']`)
	htmlSrcsetRe   = regexp.MustCompile(`(?i)<source\b[^>]*\bsrcset=["']([^"']+)["']`)
	activeStackMap = []struct {
		label  string
		re     *regexp.Regexp
		module string
	}{
		{label: "MyGo", re: regexp.MustCompile(`(?i)\bmygo\b`), module: "github.com/egoist/mygo"},
		{label: "SQLite", re: regexp.MustCompile(`(?i)\bsqlite\b`), module: "modernc.org/sqlite"},
		{label: "mp4ff", re: regexp.MustCompile(`(?i)\bmp4ff\b`), module: "github.com/Eyevinn/mp4ff"},
		{label: "go-qrcode", re: regexp.MustCompile(`(?i)\bgo-qrcode\b`), module: "github.com/yeqown/go-qrcode/v2"},
		{label: "protobuf", re: regexp.MustCompile(`(?i)\bprotobuf\b`), module: "google.golang.org/protobuf"},
	}
	retiredDepPatterns = []struct {
		name string
		re   *regexp.Regexp
	}{
		{name: "WebView2/WebView", re: regexp.MustCompile(`(?i)\bwebview2?\b`)},
		{name: "Wails", re: regexp.MustCompile(`(?i)\bwails\b`)},
		{name: "Electron", re: regexp.MustCompile(`(?i)\belectron\b`)},
		{name: "Tauri", re: regexp.MustCompile(`(?i)\btauri\b`)},
		{name: "Node.js", re: regexp.MustCompile(`(?i)\bnode\.js\b`)},
		{name: "React", re: regexp.MustCompile(`(?i)\breact\b`)},
		{name: "Vite", re: regexp.MustCompile(`(?i)\bvite\b`)},
		{name: "TypeScript", re: regexp.MustCompile(`(?i)\btypescript\b`)},
		{name: "mattn/go-sqlite3", re: regexp.MustCompile(`(?i)\b(?:mattn/)?go-sqlite3\b`)},
	}
)

func runFreshnessGuards(absRoot string) ([]string, error) {
	var findings []string

	f1, err := checkToolchainLockfileParity(absRoot)
	if err != nil {
		return findings, err
	}
	findings = append(findings, f1...)

	f2, err := checkDBSchemaVersion(absRoot)
	if err != nil {
		return findings, err
	}
	findings = append(findings, f2...)

	f3, err := checkActiveStackAndGhostDeps(absRoot)
	if err != nil {
		return findings, err
	}
	findings = append(findings, f3...)

	f4, err := checkBilingualReadmeParity(absRoot)
	if err != nil {
		return findings, err
	}
	findings = append(findings, f4...)

	return findings, nil
}

func parseGoMod(goModPath string) (*goModInfo, bool, error) {
	raw, err := os.ReadFile(goModPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, false, nil
		}
		return nil, false, err
	}
	info := &goModInfo{
		DirectDeps:  make(map[string]string),
		AllDeps:     make(map[string]string),
		ToolModules: make(map[string]bool),
	}
	block := ""
	for _, rawLine := range strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n") {
		codePart, commentPart, _ := strings.Cut(rawLine, "//")
		isIndirect := strings.Contains(strings.ToLower(commentPart), "indirect")
		line := strings.TrimSpace(codePart)
		if line == "" {
			continue
		}
		if block != "" {
			if line == ")" {
				block = ""
				continue
			}
			fields := strings.Fields(line)
			switch block {
			case "require":
				if len(fields) >= 2 {
					info.AllDeps[fields[0]] = fields[1]
					if !isIndirect {
						info.DirectDeps[fields[0]] = fields[1]
					}
				}
			case "tool":
				if len(fields) >= 1 {
					info.ToolModules[fields[0]] = true
				}
			}
			continue
		}
		if m := goModModuleRe.FindStringSubmatch(line); m != nil {
			info.ModulePath = m[1]
			continue
		}
		if m := goModDirectiveRe.FindStringSubmatch(line); m != nil {
			info.GoMajorMin = m[1]
			if m[2] != "" {
				info.GoVersion = m[1] + "." + m[2]
			} else {
				info.GoVersion = m[1]
			}
			continue
		}
		if strings.HasPrefix(line, "require") {
			rest := strings.TrimSpace(strings.TrimPrefix(line, "require"))
			if rest == "(" {
				block = "require"
				continue
			}
			fields := strings.Fields(rest)
			if len(fields) >= 2 {
				info.AllDeps[fields[0]] = fields[1]
				if !isIndirect {
					info.DirectDeps[fields[0]] = fields[1]
				}
			}
			continue
		}
		if strings.HasPrefix(line, "tool") {
			rest := strings.TrimSpace(strings.TrimPrefix(line, "tool"))
			if rest == "(" {
				block = "tool"
				continue
			}
			fields := strings.Fields(rest)
			if len(fields) >= 1 {
				info.ToolModules[fields[0]] = true
			}
		}
	}
	return info, true, nil
}

func versionMajorMinor(ver string) string {
	v := strings.TrimPrefix(strings.TrimSpace(ver), "v")
	parts := strings.Split(v, ".")
	if len(parts) < 2 {
		return ""
	}
	return parts[0] + "." + parts[1]
}

// Guard 1: Toolchain Lockfile Parity.
// Parses go.mod `go X.Y[.Z]` directive and direct deps, asserting README.md and
// README.en.md match the locked Go major.minor version (and MyGo if cited), and
// docs/dev-rules/engineering.md matches modernc.org/sqlite & mp4ff major.minor if cited.
func checkToolchainLockfileParity(absRoot string) ([]string, error) {
	info, ok, err := parseGoMod(filepath.Join(absRoot, "go.mod"))
	if err != nil || !ok {
		return nil, err
	}
	var findings []string
	if info.GoMajorMin == "" {
		return []string{"go.mod: missing go X.Y directive"}, nil
	}

	mygoMM := versionMajorMinor(info.AllDeps["github.com/egoist/mygo"])
	sqliteMM := versionMajorMinor(info.AllDeps["modernc.org/sqlite"])
	mp4ffMM := versionMajorMinor(info.AllDeps["github.com/Eyevinn/mp4ff"])

	for _, relPath := range []string{"README.md", "README.en.md"} {
		fullPath := filepath.Join(absRoot, filepath.FromSlash(relPath))
		raw, readErr := os.ReadFile(fullPath)
		if readErr != nil {
			if os.IsNotExist(readErr) {
				continue
			}
			return findings, readErr
		}
		text := stripFencedCodeBlocks(string(raw))
		matches := goVersionCiteRe.FindAllStringSubmatch(text, -1)
		if len(matches) == 0 {
			findings = append(findings, fmt.Sprintf("%s: missing Go version matching go.mod (expected Go %s)", relPath, info.GoMajorMin))
		} else {
			seenMismatch := map[string]bool{}
			for _, m := range matches {
				gotMM := m[1]
				if gotMM != info.GoMajorMin && !seenMismatch[gotMM] {
					seenMismatch[gotMM] = true
					findings = append(findings, fmt.Sprintf("%s: Go version %q does not match go.mod locked Go %s (go %s)", relPath, gotMM, info.GoMajorMin, info.GoVersion))
				}
			}
		}
		if mygoMM != "" {
			seenMismatch := map[string]bool{}
			for _, m := range mygoVersionCiteRe.FindAllStringSubmatch(text, -1) {
				if m[1] != mygoMM && !seenMismatch[m[1]] {
					seenMismatch[m[1]] = true
					findings = append(findings, fmt.Sprintf("%s: MyGo version v%s does not match go.mod v%s", relPath, m[1], mygoMM))
				}
			}
		}
		findings = append(findings, checkCitedDepMajorMinor(relPath, text, "modernc.org/sqlite", sqliteDepVersionCiteRe, sqliteMM)...)
		findings = append(findings, checkCitedDepMajorMinor(relPath, text, "github.com/Eyevinn/mp4ff", mp4ffDepVersionCiteRe, mp4ffMM)...)
	}

	engRel := "docs/dev-rules/engineering.md"
	engRaw, engErr := os.ReadFile(filepath.Join(absRoot, filepath.FromSlash(engRel)))
	if engErr != nil {
		if !os.IsNotExist(engErr) {
			return findings, engErr
		}
	} else {
		engText := stripFencedCodeBlocks(string(engRaw))
		findings = append(findings, checkCitedDepMajorMinor(engRel, engText, "modernc.org/sqlite", sqliteDepVersionCiteRe, sqliteMM)...)
		findings = append(findings, checkCitedDepMajorMinor(engRel, engText, "github.com/Eyevinn/mp4ff", mp4ffDepVersionCiteRe, mp4ffMM)...)
	}

	return findings, nil
}

func checkCitedDepMajorMinor(relPath, text, depName string, re *regexp.Regexp, wantMM string) []string {
	if wantMM == "" {
		return nil
	}
	var findings []string
	seen := map[string]bool{}
	for _, m := range re.FindAllStringSubmatch(text, -1) {
		gotMM := m[1]
		if gotMM != wantMM && !seen[gotMM] {
			seen[gotMM] = true
			findings = append(findings, fmt.Sprintf("%s: %s version v%s does not match go.mod v%s", relPath, depName, gotMM, wantMM))
		}
	}
	return findings
}

// Guard 2: DB Schema Version Guard.
// Parses CurrentSchemaVersion from internal/library/schema.go and verifies any
// `Schema vN` or `library.db vN` reference in README.md, README.en.md, and
// docs/design/*.md matches live CurrentSchemaVersion.
func checkDBSchemaVersion(absRoot string) ([]string, error) {
	schemaPath := filepath.Join(absRoot, "internal", "library", "schema.go")
	raw, err := os.ReadFile(schemaPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	m := currentSchemaVersionRe.FindStringSubmatch(string(raw))
	if m == nil {
		return []string{"internal/library/schema.go: could not parse CurrentSchemaVersion"}, nil
	}
	liveVer, err := strconv.Atoi(m[1])
	if err != nil {
		return []string{fmt.Sprintf("internal/library/schema.go: invalid CurrentSchemaVersion %q", m[1])}, nil
	}

	targets := []string{"README.md", "README.en.md"}
	designDir := filepath.Join(absRoot, "docs", "design")
	if entries, readErr := os.ReadDir(designDir); readErr == nil {
		var designFiles []string
		for _, ent := range entries {
			if !ent.IsDir() && strings.EqualFold(filepath.Ext(ent.Name()), ".md") {
				designFiles = append(designFiles, "docs/design/"+ent.Name())
			}
		}
		sort.Strings(designFiles)
		targets = append(targets, designFiles...)
	}

	var findings []string
	for _, relPath := range targets {
		fullPath := filepath.Join(absRoot, filepath.FromSlash(relPath))
		docRaw, readErr := os.ReadFile(fullPath)
		if readErr != nil {
			if os.IsNotExist(readErr) {
				continue
			}
			return findings, readErr
		}
		text := stripFencedCodeBlocks(string(docRaw))
		seenSchema := map[int]bool{}
		for _, sm := range schemaVersionRefRe.FindAllStringSubmatch(text, -1) {
			gotVer, convErr := strconv.Atoi(sm[1])
			if convErr == nil && gotVer != liveVer && !seenSchema[gotVer] {
				seenSchema[gotVer] = true
				findings = append(findings, fmt.Sprintf("%s: cites Schema v%d, expected Schema v%d (internal/library/schema.go CurrentSchemaVersion)", relPath, gotVer, liveVer))
			}
		}
		seenDB := map[int]bool{}
		for _, dm := range libraryDBVersionRefRe.FindAllStringSubmatch(text, -1) {
			gotVer, convErr := strconv.Atoi(dm[1])
			if convErr == nil && gotVer != liveVer && !seenDB[gotVer] {
				seenDB[gotVer] = true
				findings = append(findings, fmt.Sprintf("%s: cites library.db v%d, expected v%d (internal/library/schema.go CurrentSchemaVersion)", relPath, gotVer, liveVer))
			}
		}
	}
	return findings, nil
}

// Guard 3: Active-Stack / Anti-Ghost-Dep Guard.
// Verifies core Go module dependencies mentioned in README.md / README.en.md active
// tech stack exist in go.mod and zero WebView2 / retired dependencies are claimed as active.
func checkActiveStackAndGhostDeps(absRoot string) ([]string, error) {
	info, ok, err := parseGoMod(filepath.Join(absRoot, "go.mod"))
	if err != nil || !ok {
		return nil, err
	}

	var findings []string
	for _, relPath := range []string{"README.md", "README.en.md"} {
		fullPath := filepath.Join(absRoot, filepath.FromSlash(relPath))
		raw, readErr := os.ReadFile(fullPath)
		if readErr != nil {
			if os.IsNotExist(readErr) {
				continue
			}
			return findings, readErr
		}
		text := stripFencedCodeBlocks(string(raw))
		seenMissing := map[string]bool{}
		seenRetired := map[string]bool{}

		for _, line := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
			if strings.TrimSpace(line) == "" || plannedLineRe.MatchString(line) {
				continue
			}

			// A. Named active-stack components must be backed by go.mod.
			for _, spec := range activeStackMap {
				for _, loc := range spec.re.FindAllStringIndex(line, -1) {
					if isNegatedInClause(line, loc[0]) {
						continue
					}
					if !goModHasModule(info, spec.module) && !seenMissing[spec.module] {
						seenMissing[spec.module] = true
						findings = append(findings, fmt.Sprintf("%s: active stack mentions %s (%s), which is absent from go.mod", relPath, spec.label, spec.module))
					}
				}
			}

			// B. Explicit Go module paths mentioned outside URLs/link destinations must exist in go.mod.
			proseLine := httpURLStripRe.ReplaceAllString(mdLinkDestStripRe.ReplaceAllString(line, "]()"), "")
			for _, cite := range findGoModuleCitations(proseLine) {
				if isNegatedInClause(proseLine, cite.start) {
					continue
				}
				if info.ModulePath != "" && (cite.path == info.ModulePath || strings.HasPrefix(cite.path, info.ModulePath+"/")) {
					continue
				}
				if !goModHasModule(info, cite.path) && !seenMissing[cite.path] {
					seenMissing[cite.path] = true
					findings = append(findings, fmt.Sprintf("%s: mentions Go module %q in active stack, which is not in go.mod", relPath, cite.path))
				}
			}

			// C. Zero WebView2 / retired dependencies claimed as active.
			for _, dep := range retiredDepPatterns {
				for _, loc := range dep.re.FindAllStringIndex(line, -1) {
					if isNegatedInClause(line, loc[0]) {
						continue
					}
					if !seenRetired[dep.name] {
						seenRetired[dep.name] = true
						findings = append(findings, fmt.Sprintf("%s: claims retired/non-active dependency %q as active", relPath, dep.name))
					}
				}
			}
		}
	}
	return findings, nil
}

func goModHasModule(info *goModInfo, modPath string) bool {
	if _, ok := info.AllDeps[modPath]; ok {
		return true
	}
	for dep := range info.AllDeps {
		if strings.HasPrefix(modPath, dep+"/") {
			return true
		}
	}
	for tool := range info.ToolModules {
		if modPath == tool || strings.HasPrefix(modPath, tool+"/") || strings.HasPrefix(tool, modPath+"/") {
			return true
		}
	}
	return false
}

type goModCitation struct {
	start int
	path  string
}

func isGoModTokenChar(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') ||
		b == '_' || b == '.' || b == '/' || b == '-'
}

func isValidGoModSegment(seg string) bool {
	if seg == "" || seg == "." || seg == ".." {
		return false
	}
	for i := 0; i < len(seg); i++ {
		b := seg[i]
		if !((b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') ||
			b == '_' || b == '.' || b == '-') {
			return false
		}
	}
	return true
}

func validGoModuleCitation(tok string) bool {
	var rest string
	minSegs := 0
	switch {
	case strings.HasPrefix(tok, "github.com/"):
		rest = tok[len("github.com/"):]
		minSegs = 2
	case strings.HasPrefix(tok, "golang.org/x/"):
		rest = tok[len("golang.org/x/"):]
		minSegs = 1
	case strings.HasPrefix(tok, "google.golang.org/"):
		rest = tok[len("google.golang.org/"):]
		minSegs = 1
	case strings.HasPrefix(tok, "modernc.org/"):
		rest = tok[len("modernc.org/"):]
		minSegs = 1
	default:
		return false
	}
	segs := strings.Split(rest, "/")
	if len(segs) < minSegs {
		return false
	}
	for _, seg := range segs {
		if !isValidGoModSegment(seg) {
			return false
		}
	}
	return true
}

// findGoModuleCitations scans proseLine without regular expressions for explicit
// Go module/package import paths under known hosts (github.com, golang.org/x,
// google.golang.org, modernc.org), requiring exact host prefix boundaries.
func findGoModuleCitations(line string) []goModCitation {
	var out []goModCitation
	for i := 0; i < len(line); {
		if !isGoModTokenChar(line[i]) {
			i++
			continue
		}
		start := i
		for i < len(line) && isGoModTokenChar(line[i]) {
			i++
		}
		tok := line[start:i]
		for len(tok) > 0 && (tok[0] == '.' || tok[0] == '/') {
			tok = tok[1:]
			start++
		}
		tok = strings.TrimRight(tok, "./")
		if validGoModuleCitation(tok) {
			out = append(out, goModCitation{start: start, path: tok})
		}
	}
	return out
}

func isNegatedInClause(line string, matchStart int) bool {
	if matchStart <= 0 {
		return false
	}
	prefix := line[:matchStart]
	clauseStart := 0
	for i := 0; i < len(prefix); {
		r := rune(prefix[i])
		if r < 128 {
			switch r {
			case ';', ':', '!', '?':
				clauseStart = i + 1
			case '.':
				if i+1 < len(prefix) && (prefix[i+1] == ' ' || prefix[i+1] == '\t') {
					clauseStart = i + 1
				}
			}
			i++
			continue
		}
		rest := prefix[i:]
		switch {
		case strings.HasPrefix(rest, "。"):
			clauseStart = i + len("。")
			i += len("。")
		case strings.HasPrefix(rest, "；"):
			clauseStart = i + len("；")
			i += len("；")
		case strings.HasPrefix(rest, "，"):
			clauseStart = i + len("，")
			i += len("，")
		case strings.HasPrefix(rest, "："):
			clauseStart = i + len("：")
			i += len("：")
		case strings.HasPrefix(rest, "—"):
			clauseStart = i + len("—")
			i += len("—")
		case strings.HasPrefix(rest, "–"):
			clauseStart = i + len("–")
			i += len("–")
		default:
			i++
		}
	}
	clausePrefix := prefix[clauseStart:]
	locs := negationCueRe.FindAllStringIndex(clausePrefix, -1)
	if len(locs) == 0 {
		return false
	}
	lastNegEnd := locs[len(locs)-1][1]
	afterNeg := clausePrefix[lastNegEnd:]
	return !affirmativeRebreakRe.MatchString(afterNeg)
}

type parsedMDLink struct {
	text    string
	target  string
	isImage bool
}

// extractMarkdownLinks parses Markdown links and images outside fenced code blocks
// and outside inline code spans, while preserving inline code inside link labels
// (e.g. [`cmd/trace-server/deploy/README.md` (zh-CN)](cmd/trace-server/deploy/README.md)).
func extractMarkdownLinks(md string) []parsedMDLink {
	text := stripFencedCodeBlocks(md)
	var links []parsedMDLink
	n := len(text)
	for i := 0; i < n; {
		if text[i] == '`' {
			ticks := 0
			for i+ticks < n && text[i+ticks] == '`' {
				ticks++
			}
			end := findClosingBackticks(text, i+ticks, ticks)
			if end >= 0 {
				i = end + ticks
				continue
			}
			i += ticks
			continue
		}
		if text[i] == '[' {
			isImage := i > 0 && text[i-1] == '!'
			labelEnd := findMatchingBracket(text, i)
			if labelEnd > i && labelEnd+1 < n && text[labelEnd+1] == '(' {
				destEnd := findClosingParen(text, labelEnd+1)
				if destEnd > labelEnd+1 {
					target := strings.TrimSpace(text[labelEnd+2 : destEnd])
					if idx := strings.IndexAny(target, " \t"); idx > 0 {
						target = target[:idx]
					}
					target = strings.Trim(target, "<>")
					links = append(links, parsedMDLink{
						text:    text[i+1 : labelEnd],
						target:  target,
						isImage: isImage,
					})
					i = destEnd + 1
					continue
				}
			}
		}
		i++
	}
	return links
}

func findClosingBackticks(s string, start int, count int) int {
	n := len(s)
	for i := start; i < n; {
		if s[i] == '\n' {
			return -1
		}
		if s[i] == '`' {
			run := 0
			for i+run < n && s[i+run] == '`' {
				run++
			}
			if run == count {
				return i
			}
			i += run
			continue
		}
		i++
	}
	return -1
}

func findMatchingBracket(s string, openIdx int) int {
	depth := 0
	n := len(s)
	for i := openIdx; i < n; {
		if s[i] == '\n' {
			return -1
		}
		if s[i] == '`' {
			ticks := 0
			for i+ticks < n && s[i+ticks] == '`' {
				ticks++
			}
			if end := findClosingBackticks(s, i+ticks, ticks); end >= 0 {
				i = end + ticks
				continue
			}
			i += ticks
			continue
		}
		if s[i] == '\\' && i+1 < n {
			i += 2
			continue
		}
		if s[i] == '[' {
			depth++
		} else if s[i] == ']' {
			depth--
			if depth == 0 {
				return i
			}
		}
		i++
	}
	return -1
}

func findClosingParen(s string, openIdx int) int {
	depth := 0
	n := len(s)
	for i := openIdx; i < n; i++ {
		if s[i] == '\n' {
			return -1
		}
		if s[i] == '\\' && i+1 < n {
			i++
			continue
		}
		if s[i] == '(' {
			depth++
		} else if s[i] == ')' {
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

func normalizeDocLinkTarget(target string) string {
	linkPath, _, _ := strings.Cut(strings.TrimSpace(target), "#")
	linkPath, _, _ = strings.Cut(linkPath, "?")
	if linkPath == "" {
		return ""
	}
	cleaned := path.Clean(filepath.ToSlash(linkPath))
	cleaned = strings.TrimPrefix(cleaned, "./")
	if cleaned == "." {
		return ""
	}
	return cleaned
}

func extractDocsAssetImages(md string) []string {
	text := stripFencedCodeBlocks(md)
	seen := map[string]bool{}
	addAsset := func(rawTarget string) {
		if rawTarget == "" || isExternalLink(rawTarget) {
			return
		}
		norm := normalizeDocLinkTarget(rawTarget)
		if strings.HasPrefix(norm, "docs/assets/") {
			seen[norm] = true
		}
	}
	for _, l := range extractMarkdownLinks(text) {
		if l.isImage {
			addAsset(l.target)
		}
	}
	for _, m := range mdImgRe.FindAllStringSubmatch(stripCodeBlocksAndSpans(md), -1) {
		target := strings.TrimSpace(m[1])
		if idx := strings.IndexAny(target, " \t"); idx > 0 {
			target = target[:idx]
		}
		addAsset(strings.Trim(target, "<>"))
	}
	for _, m := range htmlImgSrcRe.FindAllStringSubmatch(text, -1) {
		addAsset(m[1])
	}
	for _, m := range htmlSrcsetRe.FindAllStringSubmatch(text, -1) {
		for _, candidate := range strings.Split(m[1], ",") {
			fields := strings.Fields(strings.TrimSpace(candidate))
			if len(fields) > 0 {
				addAsset(fields[0])
			}
		}
	}
	out := make([]string, 0, len(seen))
	for p := range seen {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

func isChineseOnlyDocTarget(normTarget string) bool {
	if normTarget == "cmd/trace-server/deploy/README.md" {
		return true
	}
	lower := strings.ToLower(normTarget)
	return strings.HasPrefix(lower, "docs/") && strings.HasSuffix(lower, ".md") && !strings.HasSuffix(lower, ".en.md")
}

// Guard 4: Bilingual README.md <-> README.en.md Parity Guard.
// When README.en.md exists, verifies:
// (a) exact same `## ` (H2) heading count as README.md,
// (b) mutual language switcher links (README.en.md in README.md and README.md in README.en.md),
// (c) identical docs/assets/* image set (all existing on disk), and
// (d) every link in README.en.md pointing to a Chinese-only docs/ or
//
//	cmd/trace-server/deploy/README.md file carries `(zh-CN)` in its link text.
func checkBilingualReadmeParity(absRoot string) ([]string, error) {
	enPath := filepath.Join(absRoot, "README.en.md")
	enRaw, err := os.ReadFile(enPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	zhPath := filepath.Join(absRoot, "README.md")
	zhRaw, err := os.ReadFile(zhPath)
	if err != nil {
		if os.IsNotExist(err) {
			return []string{"README.en.md: exists without primary README.md"}, nil
		}
		return nil, err
	}

	zhText := string(zhRaw)
	enText := string(enRaw)
	var findings []string

	// (a) Exact H2 heading count parity
	zhH2 := len(h2HeadingRe.FindAllStringIndex(stripFencedCodeBlocks(zhText), -1))
	enH2 := len(h2HeadingRe.FindAllStringIndex(stripFencedCodeBlocks(enText), -1))
	if zhH2 != enH2 {
		findings = append(findings, fmt.Sprintf("README.en.md: H2 heading count mismatch with README.md (README.md=%d, README.en.md=%d)", zhH2, enH2))
	}

	// (b) Mutual language switcher links
	zhLinks := extractMarkdownLinks(zhText)
	enLinks := extractMarkdownLinks(enText)
	zhHasSwitcher := false
	for _, l := range zhLinks {
		if !l.isImage && !isExternalLink(l.target) && normalizeDocLinkTarget(l.target) == "README.en.md" {
			zhHasSwitcher = true
			break
		}
	}
	if !zhHasSwitcher {
		findings = append(findings, "README.md: missing language switcher link to README.en.md")
	}
	enHasSwitcher := false
	for _, l := range enLinks {
		if !l.isImage && !isExternalLink(l.target) && normalizeDocLinkTarget(l.target) == "README.md" {
			enHasSwitcher = true
			break
		}
	}
	if !enHasSwitcher {
		findings = append(findings, "README.en.md: missing language switcher link to README.md")
	}

	// (c) Identical docs/assets/* image set (and all existing on disk)
	zhAssets := extractDocsAssetImages(zhText)
	enAssets := extractDocsAssetImages(enText)
	zhSet := make(map[string]bool, len(zhAssets))
	enSet := make(map[string]bool, len(enAssets))
	allAssets := make(map[string]bool)
	for _, a := range zhAssets {
		zhSet[a] = true
		allAssets[a] = true
	}
	for _, a := range enAssets {
		enSet[a] = true
		allAssets[a] = true
	}
	for _, a := range zhAssets {
		if !enSet[a] {
			findings = append(findings, fmt.Sprintf("README.en.md: missing docs/assets image %q present in README.md", a))
		}
	}
	for _, a := range enAssets {
		if !zhSet[a] {
			findings = append(findings, fmt.Sprintf("README.en.md: extra docs/assets image %q absent from README.md", a))
		}
	}
	sortedAll := make([]string, 0, len(allAssets))
	for a := range allAssets {
		sortedAll = append(sortedAll, a)
	}
	sort.Strings(sortedAll)
	for _, a := range sortedAll {
		full := filepath.Join(absRoot, filepath.FromSlash(a))
		st, statErr := os.Stat(full)
		if statErr != nil || st.IsDir() {
			findings = append(findings, fmt.Sprintf("README.en.md: docs/assets image %q does not exist on disk", a))
		}
	}

	// (d) Every link in README.en.md to Chinese-only docs/ or cmd/trace-server/deploy/README.md carries (zh-CN)
	for _, l := range enLinks {
		if l.isImage || isExternalLink(l.target) {
			continue
		}
		norm := normalizeDocLinkTarget(l.target)
		if isChineseOnlyDocTarget(norm) && !strings.Contains(l.text, "(zh-CN)") {
			findings = append(findings, fmt.Sprintf("README.en.md: link %q to Chinese-only doc %q must carry \"(zh-CN)\" in its link text", l.text, norm))
		}
	}

	return findings, nil
}
