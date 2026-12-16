package main

import (
	"bytes"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"trace.invalid/trace/internal/appdirs"
	"trace.invalid/trace/tools/internal/build"
)

const (
	modulePath      = "trace.invalid/trace"
	modulePrefix    = modulePath + "/"
	internalPref    = modulePrefix + "internal/"
	sitePkg         = internalPref + "site"
	companionAPIPkg = internalPref + "companionapi"
	bilibiliPkg     = internalPref + "site/bilibili"
	douyinPkg       = internalPref + "site/douyin"
	douyinSignPkg   = internalPref + "site/douyin/sign"
	douyinGuardPkg  = internalPref + "site/douyin/guard"
	weiboPkg        = internalPref + "site/weibo"
	xPkg            = internalPref + "site/x"
	credPkg         = internalPref + "credential"
	uiPkg           = internalPref + "ui"
	serverCmd       = modulePrefix + "cmd/trace-server"
	mobileCmd       = modulePrefix + "cmd/trace-mobile"
)

// serverForbidden are the packages trace-server must not link: the window,
// player and shell, so the Linux build stays small and needs no cgo
// (docs/design/remote.md §2).
var serverForbidden = []string{
	"github.com/egoist/mygo",
	internalPref + "ui",
	internalPref + "player",
	internalPref + "shell",
	internalPref + "locales",
	internalPref + "companion",
}

// mobileForbidden are desktop-only internal packages cmd/trace-mobile must never
// link (docs/design/mobile.md §7.1: phone never contacts sites, holds no
// credentials, and does no downloading/recording/library indexing).
var mobileForbidden = []string{
	sitePkg,
	credPkg,
	internalPref + "hlsremux",
	internalPref + "download",
	internalPref + "live",
	internalPref + "subscription",
	internalPref + "library",
	internalPref + "service",
	internalPref + "companion",
}

func isAllowedMyGoPackage(pkg string) bool {
	if allowedMyGoPackages[pkg] {
		return true
	}
	return hasPkgOrSubpkg(pkg, mobileCmd)
}

var allowedMyGoPackages = map[string]bool{
	internalPref + "shell":  true,
	internalPref + "ui":     true,
	internalPref + "player": true,
	// The Chinese catalogs of MyGo's own strings and of the installer.
	internalPref + "locales":       true,
	modulePrefix + "tools/uishots": true,
}

// Legacy packages permitted to directly import internal/site/bilibili.
// Core packages (download, library, live, subscription, storage, settings, uistate)
// must never depend on internal/site/bilibili; no new internal package may be added here.
var allowedLegacyBilibiliImporters = map[string]bool{
	internalPref + "service": true,
	internalPref + "ui":      true,
}

var forbiddenUpperSiteDeps = []string{
	internalPref + "storage",
	internalPref + "library",
	internalPref + "download",
	internalPref + "subscription",
	internalPref + "live",
	internalPref + "service",
	internalPref + "ui",
}

var siteAgnosticCorePackages = []string{
	internalPref + "hlsremux",
	internalPref + "download",
	internalPref + "live",
	internalPref + "subscription",
	internalPref + "library",
	internalPref + "storage",
	internalPref + "settings",
	internalPref + "uistate",
}

var zeroBilibiliDepsPackages = []string{
	internalPref + "hlsremux",
	internalPref + "download",
	internalPref + "library",
	internalPref + "live",
	internalPref + "subscription",
	internalPref + "storage",
	internalPref + "settings",
	internalPref + "uistate",
}

type checkStep struct {
	name string
	fn   func() (string, error)
}

func checkStepConcurrency(numCPU int) int {
	if numCPU < 2 {
		return 2
	}
	if numCPU > 6 {
		return 6
	}
	return numCPU
}

func runStepSerial(s checkStep, stdout, stderr io.Writer) error {
	stepStart := time.Now()
	fmt.Fprintf(stdout, "==> [check] %s ...\n", s.name)
	out, err := s.fn()
	if out != "" {
		fmt.Fprint(stdout, out)
		if !strings.HasSuffix(out, "\n") {
			fmt.Fprintln(stdout)
		}
	}
	if err != nil {
		fmt.Fprintf(stderr, "FAIL [check] %s (%s): %v\n", s.name, time.Since(stepStart).Round(time.Millisecond), err)
		return err
	}
	fmt.Fprintf(stdout, "OK  [check] %s (%s)\n", s.name, time.Since(stepStart).Round(time.Millisecond))
	return nil
}

// runStepsParallel executes independent check steps concurrently (bounded by
// maxConc) and writes their captured outputs and OK/FAIL lines in deterministic
// slice order once all steps complete.
func runStepsParallel(steps []checkStep, maxConc int, stdout, stderr io.Writer) error {
	if len(steps) == 0 {
		return nil
	}
	if len(steps) == 1 {
		return runStepSerial(steps[0], stdout, stderr)
	}
	if maxConc < 1 {
		maxConc = 1
	}
	names := make([]string, len(steps))
	for i, s := range steps {
		names[i] = s.name
	}
	fmt.Fprintf(stdout, "==> [check] parallel (%d): %s ...\n", len(steps), strings.Join(names, ", "))

	type stepResult struct {
		out string
		err error
		dur time.Duration
	}
	results := make([]stepResult, len(steps))
	sem := make(chan struct{}, maxConc)
	var wg sync.WaitGroup
	for i, s := range steps {
		wg.Add(1)
		go func(idx int, step checkStep) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			t0 := time.Now()
			out, err := step.fn()
			results[idx] = stepResult{out: out, err: err, dur: time.Since(t0)}
		}(i, s)
	}
	wg.Wait()

	var firstErr error
	for i, s := range steps {
		r := results[i]
		if r.out != "" {
			fmt.Fprint(stdout, r.out)
			if !strings.HasSuffix(r.out, "\n") {
				fmt.Fprintln(stdout)
			}
		}
		if r.err != nil {
			fmt.Fprintf(stderr, "FAIL [check] %s (%s): %v\n", s.name, r.dur.Round(time.Millisecond), r.err)
			if firstErr == nil {
				firstErr = fmt.Errorf("%s: %w", s.name, r.err)
			}
			continue
		}
		fmt.Fprintf(stdout, "OK  [check] %s (%s)\n", s.name, r.dur.Round(time.Millisecond))
	}
	return firstErr
}

func main() {
	fast := flag.Bool("fast", false, "run fast local gate scoped to changed packages with -short (docs-only skips Go checks)")
	skipTest := flag.Bool("skip-test", false, "skip go test step (used when CI runs a single -race test pass separately)")
	ciScope := flag.Bool("ci-scope", false, "classify CI changed files and emit docs_only=true|false (for .github/workflows/ci.yml)")
	eventName := flag.String("event", "", "optional GitHub event name override for -ci-scope (defaults to GITHUB_EVENT_NAME)")
	baseRef := flag.String("base", "", "optional git base ref for -fast or -ci-scope (defaults to merge-base HEAD origin/main or BASE_SHA)")
	beforeRef := flag.String("before", "", "optional git before ref for push events in -ci-scope (defaults to BEFORE_SHA)")
	githubOutput := flag.String("github-output", "", "optional GITHUB_OUTPUT file path for -ci-scope")
	flag.Parse()

	if *ciScope {
		if err := runCIScope(*eventName, *baseRef, *beforeRef, *githubOutput, os.Stdout, os.Stderr); err != nil {
			fmt.Fprintf(os.Stderr, "FAIL [check -ci-scope]: %v\n", err)
			os.Exit(1)
		}
		return
	}

	appdirs.LowerCurrentProcessPriority()
	start := time.Now()

	var parallelSteps []checkStep
	var testStep *checkStep
	if *fast {
		plan, note := buildFastPlan(*baseRef)
		if note != "" {
			fmt.Println(note)
		}
		if plan.docsOnly {
			parallelSteps = []checkStep{
				{"tools/checkdocs", checkDocs},
				{"git diff --check HEAD", checkGitDiff},
			}
		} else {
			parallelSteps = append(parallelSteps,
				checkStep{"gofmt -l", checkGofmt},
				checkStep{"go vet ./...", checkGoVet},
				checkStep{"dependency direction", checkDependencyDirection},
				checkStep{"internal package DAG", checkInternalDAG},
				checkStep{"third-party notices & licenses", checkThirdPartyNotices},
			)
			if plan.needServerBuild {
				parallelSteps = append(parallelSteps, checkStep{"trace-server linux build (fast)", func() (string, error) {
					return "", checkServerBuild(false)
				}})
			}
			parallelSteps = append(parallelSteps,
				checkStep{"tools/checkdocs", checkDocs},
				checkStep{"git diff --check HEAD", checkGitDiff},
			)
			if !*skipTest {
				s := checkStep{plan.testLabel, func() (string, error) {
					return checkGoTestFast(plan)
				}}
				testStep = &s
			}
		}
	} else {
		parallelSteps = []checkStep{
			{"gofmt -l", checkGofmt},
			{"go vet ./...", checkGoVet},
			{"dependency direction", checkDependencyDirection},
			{"internal package DAG", checkInternalDAG},
			{"third-party notices & licenses", checkThirdPartyNotices},
			{"trace-server linux build", func() (string, error) {
				return "", checkServerBuild(true)
			}},
			{"tools/checkdocs", checkDocs},
			{"git diff --check HEAD", checkGitDiff},
		}
		if !*skipTest {
			s := checkStep{"go test ./...", checkGoTest}
			testStep = &s
		}
	}

	if err := runStepsParallel(parallelSteps, checkStepConcurrency(runtime.NumCPU()), os.Stdout, os.Stderr); err != nil {
		os.Exit(1)
	}
	if testStep != nil {
		if err := runStepSerial(*testStep, os.Stdout, os.Stderr); err != nil {
			os.Exit(1)
		}
	}

	fmt.Printf("ALL CHECKS PASSED in %s\n", time.Since(start).Round(time.Millisecond))
}

var gitHookEnvKeys = map[string]bool{
	"GIT_DIR":                          true,
	"GIT_WORK_TREE":                    true,
	"GIT_INDEX_FILE":                   true,
	"GIT_COMMON_DIR":                   true,
	"GIT_OBJECT_DIRECTORY":             true,
	"GIT_ALTERNATE_OBJECT_DIRECTORIES": true,
	"GIT_PREFIX":                       true,
}

func cleanGitEnv(env []string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		k, _, ok := strings.Cut(kv, "=")
		if ok && gitHookEnvKeys[strings.ToUpper(k)] {
			continue
		}
		out = append(out, kv)
	}
	return out
}

func newCheckCmd(extraEnv []string, name string, args ...string) *exec.Cmd {
	cmd := exec.Command(name, args...)
	cmd.Env = append(cleanGitEnv(os.Environ()), "CGO_ENABLED=0", "TRACE_QUIET=1")
	cmd.Env = append(cmd.Env, extraEnv...)
	appdirs.SetSubprocessQuiet(cmd)
	return cmd
}

func runCmd(name string, args ...string) (string, error) {
	return runCmdWithEnv(nil, name, args...)
}

func runCmdWithEnv(extraEnv []string, name string, args ...string) (string, error) {
	cmd := newCheckCmd(extraEnv, name, args...)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	return out.String(), err
}

func runCmdStdout(name string, args ...string) (string, error) {
	return runCmdStdoutWithEnv(nil, name, args...)
}

// runCmdStdoutWithEnv captures stdout and stderr separately so structured
// stdout parsers (such as `go list -json`, `go list -f`, and `git` queries)
// are not corrupted by progress or warning messages written to stderr
// (for example `go: downloading ...` on a cold module cache), while still
// surfacing stderr in the returned error when the command exits non-zero.
func runCmdStdoutWithEnv(extraEnv []string, name string, args ...string) (string, error) {
	cmd := newCheckCmd(extraEnv, name, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err != nil {
		if errOut := strings.TrimSpace(stderr.String()); errOut != "" {
			return stdout.String(), fmt.Errorf("%w: %s", err, errOut)
		}
		return stdout.String(), err
	}
	return stdout.String(), nil
}

func checkGofmt() (string, error) {
	out, err := runCmd("gofmt", "-l", "main.go", "cmd", "internal", "tools")
	if err != nil {
		return "", fmt.Errorf("gofmt failed: %w\n%s", err, out)
	}
	if strings.TrimSpace(out) != "" {
		return "", fmt.Errorf("unformatted Go files:\n%s", out)
	}
	return "", nil
}

func checkGoVet() (string, error) {
	out, err := runCmd("go", "vet", "./...")
	if err != nil {
		return "", fmt.Errorf("%w\n%s", err, out)
	}
	return "", nil
}

func goTestParallelism(isCI bool, numCPU int) int {
	if numCPU < 1 {
		return 1
	}
	if isCI {
		return numCPU
	}
	half := numCPU / 2
	if half < 1 {
		return 1
	}
	return half
}

func goTestPerPackageParallel(isCI bool, numCPU int) int {
	if numCPU < 1 {
		return 1
	}
	if isCI {
		if numCPU > 8 {
			return 8
		}
		return numCPU
	}
	per := numCPU / 3
	if per < 2 {
		per = 2
	}
	if per > 6 {
		per = 6
	}
	if per > numCPU {
		return numCPU
	}
	return per
}

func checkGoTest() (string, error) {
	isCI := strings.EqualFold(strings.TrimSpace(os.Getenv("CI")), "true")
	p := goTestParallelism(isCI, runtime.NumCPU())
	par := goTestPerPackageParallel(isCI, runtime.NumCPU())
	out, err := runCmd("go", "test", "-p", strconv.Itoa(p), "-parallel", strconv.Itoa(par), "./...")
	if err != nil {
		return "", fmt.Errorf("%w\n%s", err, out)
	}
	return out, nil
}

type fastPlan struct {
	docsOnly         bool
	fullShort        bool
	needServerBuild  bool
	needNSISFullTest bool
	changedDirs      []string
	extraPackages    []string
	testTargets      []string
	testLabel        string
}

func normalizeRepoPath(p string) string {
	s := strings.TrimSpace(filepath.ToSlash(p))
	for strings.HasPrefix(s, "./") {
		s = strings.TrimPrefix(s, "./")
	}
	return s
}

// isDocsOnlyFile returns true only for Markdown documents outside .github/
// and static documentation images under docs/assets/*.{png,svg}.
// .github/* files (including PULL_REQUEST_TEMPLATE.md and workflows) are always
// treated as non-docs so tools/release contract tests still run.
func isDocsOnlyFile(rel string) bool {
	p := normalizeRepoPath(rel)
	if p == "" || strings.HasPrefix(p, ".github/") {
		return false
	}
	lower := strings.ToLower(p)
	if strings.HasSuffix(lower, ".md") {
		return true
	}
	if strings.HasPrefix(lower, "docs/assets/") && !strings.Contains(lower[len("docs/assets/"):], "/") {
		return strings.HasSuffix(lower, ".png") || strings.HasSuffix(lower, ".svg")
	}
	return false
}

func classifyFastChanges(files []string, hasDeletedGo bool) fastPlan {
	if len(files) == 0 {
		return fastPlan{
			fullShort:       true,
			needServerBuild: true,
			testTargets:     []string{"./..."},
			testLabel:       "go test -short ./...",
		}
	}

	allDocs := true
	for _, raw := range files {
		if !isDocsOnlyFile(raw) {
			allDocs = false
			break
		}
	}
	if allDocs {
		return fastPlan{docsOnly: true}
	}

	plan := fastPlan{fullShort: hasDeletedGo, needServerBuild: hasDeletedGo}
	dirSeen := map[string]bool{}
	extraSeen := map[string]bool{}
	addDir := func(d string) {
		if !dirSeen[d] {
			dirSeen[d] = true
			plan.changedDirs = append(plan.changedDirs, d)
		}
	}
	addExtra := func(pkg string) {
		if !extraSeen[pkg] {
			extraSeen[pkg] = true
			plan.extraPackages = append(plan.extraPackages, pkg)
		}
	}

	for _, raw := range files {
		p := normalizeRepoPath(raw)
		if p == "" || isDocsOnlyFile(p) {
			continue
		}
		switch {
		case p == "go.mod" || p == "go.sum" || p == "mygo.json" || strings.HasPrefix(p, "tools/check/"):
			plan.fullShort = true
			plan.needServerBuild = true
		case strings.HasPrefix(p, "tools/internal/build/") || strings.HasPrefix(p, "assets/installer/"):
			plan.needNSISFullTest = true
			addExtra("./tools/internal/build")
		case strings.HasPrefix(p, ".github/"):
			addExtra("./tools/release")
		case p == "LICENSE" || p == "THIRD-PARTY-NOTICES.txt":
			addExtra("./tools/internal/build")
			addExtra("./tools/package")
			addExtra("./tools/release")
		case strings.HasPrefix(p, "release-keys/"):
			addExtra("./internal/update")
			addExtra("./tools/release")
		case strings.HasPrefix(p, "assets/"):
			addExtra("./internal/brandicon")
			addExtra("./tools/internal/build")
			addExtra("./tools/package")
		case strings.HasPrefix(p, "tools/deps/"):
			addExtra("./tools/deps")
		}

		if strings.HasPrefix(p, "cmd/trace-server/") ||
			strings.HasPrefix(p, "internal/remoteserver/") ||
			strings.HasSuffix(p, "_linux.go") ||
			strings.HasSuffix(p, "_other.go") {
			plan.needServerBuild = true
		}

		if strings.HasSuffix(p, ".go") {
			d := path.Dir(p)
			if d == "." {
				d = ""
			}
			addDir(d)
		} else if idx := strings.Index(p, "/testdata/"); idx > 0 {
			addDir(p[:idx])
		}
	}

	sort.Strings(plan.changedDirs)
	sort.Strings(plan.extraPackages)

	if !plan.fullShort && len(plan.changedDirs) == 0 && len(plan.extraPackages) == 0 {
		plan.fullShort = true
	}
	if plan.fullShort {
		plan.testTargets = []string{"./..."}
		plan.testLabel = "go test -short ./..."
	}
	return plan
}

// expandReverseDepPackages resolves changed directories and explicit extra package patterns
// into the affected package set (changed packages + transitive dependents + test dependents).
// graphRaw is formatted by `go list -f "{{.ImportPath}}|{{join .Deps \",\"}}|{{join .TestImports \",\"}}|{{join .XTestImports \",\"}}" ./...`.
func expandReverseDepPackages(changedDirs []string, extraPackages []string, graphRaw string) ([]string, bool, bool) {
	type pkgNode struct {
		deps         map[string]bool
		testImports  []string
		xTestImports []string
	}
	nodes := map[string]*pkgNode{}
	for _, line := range strings.Split(strings.TrimSpace(graphRaw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.Split(line, "|")
		if len(parts) < 4 {
			continue
		}
		ip := strings.TrimSpace(parts[0])
		if ip == "" {
			continue
		}
		n := &pkgNode{
			deps:         map[string]bool{},
			testImports:  splitCSVPackages(parts[2]),
			xTestImports: splitCSVPackages(parts[3]),
		}
		for _, dep := range splitCSVPackages(parts[1]) {
			n.deps[dep] = true
		}
		nodes[ip] = n
	}
	if len(nodes) == 0 {
		return []string{"./..."}, true, true
	}

	seeds := map[string]bool{}
	for _, d := range changedDirs {
		ip := modulePath
		if d != "" {
			ip = modulePrefix + d
		}
		if _, ok := nodes[ip]; !ok {
			// Changed Go file in a package absent from host go list (e.g. other GOOS): fail open.
			return []string{"./..."}, true, true
		}
		seeds[ip] = true
	}
	for _, pat := range extraPackages {
		trimmed := strings.TrimPrefix(normalizeRepoPath(pat), "./")
		ip := modulePath
		if trimmed != "" && trimmed != "." {
			ip = modulePrefix + trimmed
		}
		if _, ok := nodes[ip]; ok {
			seeds[ip] = true
		}
	}

	affected := map[string]bool{}
	for ip := range seeds {
		affected[ip] = true
	}
	for changed := true; changed; {
		changed = false
		for ip, n := range nodes {
			if affected[ip] {
				continue
			}
			for dep := range n.deps {
				if affected[dep] {
					affected[ip] = true
					changed = true
					break
				}
			}
		}
	}

	// Include any package whose tests import an affected package directly or transitively.
	testAffected := map[string]bool{}
	for ip := range affected {
		testAffected[ip] = true
	}
	for ip, n := range nodes {
		if testAffected[ip] {
			continue
		}
		allTestImps := append(append([]string(nil), n.testImports...), n.xTestImports...)
		for _, ti := range allTestImps {
			if affected[ti] {
				testAffected[ip] = true
				break
			}
			if tn, ok := nodes[ti]; ok {
				for s := range seeds {
					if tn.deps[s] {
						testAffected[ip] = true
						break
					}
				}
			}
			if testAffected[ip] {
				break
			}
		}
	}

	touchesServer := affected[serverCmd]
	targets := make([]string, 0, len(testAffected))
	for ip := range testAffected {
		if ip == modulePath {
			targets = append(targets, ".")
		} else if strings.HasPrefix(ip, modulePrefix) {
			targets = append(targets, "./"+strings.TrimPrefix(ip, modulePrefix))
		}
	}
	sort.Strings(targets)
	if len(targets) == 0 {
		return []string{"./..."}, true, true
	}
	return targets, touchesServer, false
}

func parseGitNameStatus(raw string) ([]string, bool) {
	var files []string
	hasDeletedGo := false
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		fields := strings.Split(line, "\t")
		if len(fields) < 2 {
			continue
		}
		status := fields[0]
		if strings.HasPrefix(status, "D") {
			if strings.HasSuffix(fields[1], ".go") {
				hasDeletedGo = true
			}
			files = append(files, fields[1])
			continue
		}
		if (strings.HasPrefix(status, "R") || strings.HasPrefix(status, "C")) && len(fields) >= 3 {
			if strings.HasSuffix(fields[1], ".go") && path.Dir(normalizeRepoPath(fields[1])) != path.Dir(normalizeRepoPath(fields[2])) {
				hasDeletedGo = true
			}
			files = append(files, fields[1], fields[2])
			continue
		}
		files = append(files, fields[1])
	}
	return files, hasDeletedGo
}

func collectFastChangedFiles(baseRef string) ([]string, bool, string, error) {
	base := strings.TrimSpace(baseRef)
	if base == "" {
		if out, err := runCmdStdout("git", "merge-base", "HEAD", "origin/main"); err == nil && strings.TrimSpace(out) != "" {
			base = strings.TrimSpace(out)
		} else if out, err := runCmdStdout("git", "merge-base", "HEAD", "main"); err == nil && strings.TrimSpace(out) != "" {
			base = strings.TrimSpace(out)
		} else {
			base = "HEAD"
		}
	}

	diffOut, err := runCmdStdout("git", "diff", "--name-status", base)
	if err != nil {
		return nil, false, base, err
	}
	files, hasDeletedGo := parseGitNameStatus(diffOut)

	if untrackedOut, err := runCmdStdout("git", "ls-files", "--others", "--exclude-standard"); err == nil {
		for _, line := range strings.Split(strings.TrimSpace(untrackedOut), "\n") {
			if p := strings.TrimSpace(line); p != "" {
				files = append(files, p)
			}
		}
	}

	seen := map[string]bool{}
	dedup := make([]string, 0, len(files))
	for _, f := range files {
		p := normalizeRepoPath(f)
		if p != "" && !seen[p] {
			seen[p] = true
			dedup = append(dedup, p)
		}
	}
	sort.Strings(dedup)
	return dedup, hasDeletedGo, base, nil
}

func buildFastPlan(baseRef string) (fastPlan, string) {
	files, hasDeletedGo, base, err := collectFastChangedFiles(baseRef)
	if err != nil {
		return fastPlan{
			fullShort:       true,
			needServerBuild: true,
			testTargets:     []string{"./..."},
			testLabel:       "go test -short ./...",
		}, fmt.Sprintf("[check -fast] git change detection failed (%v); falling back to full -short ./...", err)
	}

	plan := classifyFastChanges(files, hasDeletedGo)
	if plan.docsOnly {
		return plan, fmt.Sprintf("[check -fast] docs-only changes (%d files vs %s); skipping Go build/test", len(files), shortRef(base))
	}
	if plan.fullShort {
		return plan, fmt.Sprintf("[check -fast] %d changed files vs %s -> running full -short ./...", len(files), shortRef(base))
	}

	graphOut, err := runCmdStdout("go", "list", "-f", "{{.ImportPath}}|{{join .Deps \",\"}}|{{join .TestImports \",\"}}|{{join .XTestImports \",\"}}", "./...")
	if err != nil {
		plan.fullShort = true
		plan.needServerBuild = true
		plan.testTargets = []string{"./..."}
		plan.testLabel = "go test -short ./..."
		return plan, fmt.Sprintf("[check -fast] go list dependency graph failed (%v); falling back to full -short ./...", err)
	}

	targets, touchesServer, fellOpen := expandReverseDepPackages(plan.changedDirs, plan.extraPackages, graphOut)
	plan.testTargets = targets
	if touchesServer {
		plan.needServerBuild = true
	}
	if fellOpen {
		plan.fullShort = true
		plan.testLabel = "go test -short ./..."
		return plan, fmt.Sprintf("[check -fast] %d changed files vs %s -> fail-open to full -short ./...", len(files), shortRef(base))
	}
	plan.testLabel = fmt.Sprintf("go test -short (%d pkgs)", len(targets))
	return plan, fmt.Sprintf("[check -fast] %d changed files vs %s -> testing %d affected packages (serverBuild=%v, nsisFull=%v)", len(files), shortRef(base), len(targets), plan.needServerBuild, plan.needNSISFullTest)
}

func shortRef(ref string) string {
	if len(ref) > 12 {
		return ref[:12]
	}
	return ref
}

func checkGoTestFast(plan fastPlan) (string, error) {
	isCI := strings.EqualFold(strings.TrimSpace(os.Getenv("CI")), "true")
	p := goTestParallelism(isCI, runtime.NumCPU())
	par := goTestPerPackageParallel(isCI, runtime.NumCPU())
	args := append([]string{"test", "-short", "-p", strconv.Itoa(p), "-parallel", strconv.Itoa(par)}, plan.testTargets...)
	out, err := runCmd("go", args...)
	if err != nil {
		return "", fmt.Errorf("%w\n%s", err, out)
	}
	var buf strings.Builder
	buf.WriteString(out)
	if plan.needNSISFullTest && runtime.GOOS == "windows" {
		buf.WriteString("==> [check] tools/internal/build (full NSIS test) ...\n")
		nsisOut, nsisErr := runCmd("go", "test", "./tools/internal/build")
		if nsisErr != nil {
			return buf.String(), fmt.Errorf("tools/internal/build full NSIS test: %w\n%s", nsisErr, nsisOut)
		}
		buf.WriteString(nsisOut)
	}
	return buf.String(), nil
}

func dependencyCheckTargets(hostGOOS string) []string {
	if hostGOOS == "" || hostGOOS == "linux" {
		return []string{"linux"}
	}
	return []string{hostGOOS, "linux"}
}

func checkDependencyDirection() (string, error) {
	return "", checkDependencyDirectionWith(dependencyCheckTargets(runtime.GOOS), func(goos string) (string, error) {
		extra := []string{"GOOS=" + goos}
		if goos == "linux" {
			extra = append(extra, "GOARCH=amd64")
		}
		return runCmdStdoutWithEnv(extra, "go", "list", "-f", "{{.ImportPath}}|{{join .Imports \",\"}}|{{join .Deps \",\"}}|{{join .TestImports \",\"}}|{{join .XTestImports \",\"}}", "./cmd/...", "./internal/...", "./tools/...")
	})
}

func checkDependencyDirectionWith(targets []string, listFn func(goos string) (string, error)) error {
	for _, goos := range targets {
		out, err := listFn(goos)
		if err != nil {
			if trimmed := strings.TrimSpace(out); trimmed != "" {
				return fmt.Errorf("go list (GOOS=%s) failed: %w\n%s", goos, err, trimmed)
			}
			return fmt.Errorf("go list (GOOS=%s) failed: %w", goos, err)
		}
		if err := validateDependencyOutput(out); err != nil {
			return fmt.Errorf("GOOS=%s: %w", goos, err)
		}
	}
	return nil
}

// validateDependencyOutput validates newline-separated `go list` records formatted as
// "pkg|imports|deps|testImports|xTestImports" (5 columns), "pkg|imports|deps" (3 columns),
// or synthetic "pkg|deps" (2 columns).
func validateDependencyOutput(raw string) error {
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.Split(line, "|")
		if len(parts) < 2 {
			continue
		}
		pkg := strings.TrimSpace(parts[0])
		if pkg == "" {
			continue
		}
		var imports, deps, testImports []string
		if len(parts) == 2 {
			deps = splitCSVPackages(parts[1])
			imports = deps
		} else {
			imports = splitCSVPackages(parts[1])
			deps = unionPackages(imports, splitCSVPackages(parts[2]))
			if len(parts) >= 4 {
				testImports = splitCSVPackages(parts[3])
			}
			if len(parts) >= 5 {
				testImports = unionPackages(testImports, splitCSVPackages(parts[4]))
			}
		}
		if err := validatePackageDepsWithTests(pkg, imports, deps, testImports); err != nil {
			return err
		}
	}
	return nil
}

func splitCSVPackages(s string) []string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	raw := strings.Split(s, ",")
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		trimmed := strings.TrimSpace(item)
		if trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func unionPackages(a, b []string) []string {
	seen := make(map[string]bool, len(a)+len(b))
	out := make([]string, 0, len(a)+len(b))
	for _, list := range [][]string{a, b} {
		for _, item := range list {
			if !seen[item] {
				seen[item] = true
				out = append(out, item)
			}
		}
	}
	return out
}

func hasPkgOrSubpkg(target string, base string) bool {
	return target == base || strings.HasPrefix(target, base+"/")
}

func isStdlibImportPath(path string) bool {
	if strings.HasPrefix(path, modulePrefix) {
		return false
	}
	first, _, _ := strings.Cut(path, "/")
	return !strings.Contains(first, ".")
}

func validatePackageDeps(pkg string, imports []string, deps []string) error {
	return validatePackageDepsWithTests(pkg, imports, deps, nil)
}

func validatePackageDepsWithTests(pkg string, imports []string, deps []string, testImports []string) error {
	// 1. MyGo UI boundary (INV-05): only shell, ui, player, locales, tools/uishots, and cmd/trace-mobile/... may depend on MyGo.
	for _, dep := range deps {
		if strings.HasPrefix(dep, "github.com/egoist/mygo") && !isAllowedMyGoPackage(pkg) {
			return fmt.Errorf("INV-05 violation: package %s depends on %s", pkg, dep)
		}
	}

	// 2. internal/site and internal/companionapi must use the Go standard library only
	// (zero internal/... or external module deps).
	if pkg == sitePkg || pkg == companionAPIPkg {
		label := "site"
		if pkg == companionAPIPkg {
			label = "companionapi"
		}
		for _, dep := range deps {
			if dep == pkg {
				continue
			}
			if !isStdlibImportPath(dep) {
				return fmt.Errorf("%s stdlib-only violation: %s depends on %s", label, pkg, dep)
			}
		}
	}

	// 3. internal/site/bilibili (and subpackages): no upper-layer deps and no cross-site deps.
	if hasPkgOrSubpkg(pkg, bilibiliPkg) {
		for _, dep := range deps {
			for _, forbidden := range forbiddenUpperSiteDeps {
				if hasPkgOrSubpkg(dep, forbidden) {
					return fmt.Errorf("layer violation: %s depends on %s", pkg, dep)
				}
			}
			if hasPkgOrSubpkg(dep, douyinPkg) || hasPkgOrSubpkg(dep, weiboPkg) || hasPkgOrSubpkg(dep, xPkg) {
				return fmt.Errorf("cross-site violation: %s depends on %s", pkg, dep)
			}
		}
	}

	// 4. internal/site/douyin (and subpackages, including sign): no upper-layer deps and no cross-site deps.
	if hasPkgOrSubpkg(pkg, douyinPkg) {
		for _, dep := range deps {
			for _, forbidden := range forbiddenUpperSiteDeps {
				if hasPkgOrSubpkg(dep, forbidden) {
					return fmt.Errorf("layer violation: %s depends on %s", pkg, dep)
				}
			}
			if hasPkgOrSubpkg(dep, bilibiliPkg) || hasPkgOrSubpkg(dep, weiboPkg) || hasPkgOrSubpkg(dep, xPkg) {
				return fmt.Errorf("cross-site violation: %s depends on %s", pkg, dep)
			}
		}
	}

	// 4b. internal/site/weibo (and subpackages): no upper-layer deps and no cross-site deps.
	if hasPkgOrSubpkg(pkg, weiboPkg) {
		for _, dep := range deps {
			for _, forbidden := range forbiddenUpperSiteDeps {
				if hasPkgOrSubpkg(dep, forbidden) {
					return fmt.Errorf("layer violation: %s depends on %s", pkg, dep)
				}
			}
			if hasPkgOrSubpkg(dep, bilibiliPkg) || hasPkgOrSubpkg(dep, douyinPkg) || hasPkgOrSubpkg(dep, xPkg) {
				return fmt.Errorf("cross-site violation: %s depends on %s", pkg, dep)
			}
		}
	}

	// 4c. internal/site/x (and subpackages): no upper-layer deps and no cross-site deps.
	if hasPkgOrSubpkg(pkg, xPkg) {
		for _, dep := range deps {
			for _, forbidden := range forbiddenUpperSiteDeps {
				if hasPkgOrSubpkg(dep, forbidden) {
					return fmt.Errorf("layer violation: %s depends on %s", pkg, dep)
				}
			}
			if hasPkgOrSubpkg(dep, bilibiliPkg) || hasPkgOrSubpkg(dep, douyinPkg) || hasPkgOrSubpkg(dep, weiboPkg) {
				return fmt.Errorf("cross-site violation: %s depends on %s", pkg, dep)
			}
		}
	}

	// 5. internal/site/douyin/sign and internal/site/douyin/guard must remain pure computation
	// (no internal/credential and no net/http).
	if hasPkgOrSubpkg(pkg, douyinSignPkg) || hasPkgOrSubpkg(pkg, douyinGuardPkg) {
		for _, dep := range deps {
			if hasPkgOrSubpkg(dep, credPkg) {
				return fmt.Errorf("sign purity violation: %s depends on %s", pkg, dep)
			}
			if hasPkgOrSubpkg(dep, "net/http") {
				return fmt.Errorf("sign purity violation: %s depends on %s", pkg, dep)
			}
		}
	}

	// 6. Core managers & storage packages must never depend on internal/site/douyin, internal/site/weibo, or internal/site/x
	// (neither in production code nor in test imports).
	for _, corePkg := range siteAgnosticCorePackages {
		if hasPkgOrSubpkg(pkg, corePkg) {
			for _, dep := range deps {
				if hasPkgOrSubpkg(dep, douyinPkg) || hasPkgOrSubpkg(dep, weiboPkg) || hasPkgOrSubpkg(dep, xPkg) {
					return fmt.Errorf("decoupling violation: %s depends on %s", pkg, dep)
				}
			}
			for _, timp := range testImports {
				if hasPkgOrSubpkg(timp, douyinPkg) || hasPkgOrSubpkg(timp, weiboPkg) || hasPkgOrSubpkg(timp, xPkg) {
					return fmt.Errorf("decoupling violation (test): %s test imports %s", pkg, timp)
				}
			}
		}
	}

	// 7. Lock internal/site/bilibili importers: only legacy service/ui may directly import internal/site/bilibili,
	// and download/library/live/subscription/storage/settings/uistate must have zero bilibili deps (production and tests).
	if strings.HasPrefix(pkg, internalPref) && !hasPkgOrSubpkg(pkg, bilibiliPkg) {
		if !allowedLegacyBilibiliImporters[pkg] {
			for _, imp := range imports {
				if hasPkgOrSubpkg(imp, bilibiliPkg) {
					return fmt.Errorf("locked bilibili-importer violation: %s directly imports %s", pkg, imp)
				}
			}
		}
		for _, cleanPkg := range zeroBilibiliDepsPackages {
			if hasPkgOrSubpkg(pkg, cleanPkg) {
				for _, dep := range deps {
					if hasPkgOrSubpkg(dep, bilibiliPkg) {
						return fmt.Errorf("locked bilibili-dependency violation: %s depends on %s", pkg, dep)
					}
				}
				for _, timp := range testImports {
					if hasPkgOrSubpkg(timp, bilibiliPkg) {
						return fmt.Errorf("locked bilibili-dependency violation (test): %s test imports %s", pkg, timp)
					}
				}
			}
		}
	}

	// 8. internal/ui must not import internal/site/douyin, internal/site/weibo, or internal/site/x directly (only service DTOs).
	// Transitive dependency via internal/service is permitted.
	if hasPkgOrSubpkg(pkg, uiPkg) {
		for _, imp := range imports {
			if hasPkgOrSubpkg(imp, douyinPkg) || hasPkgOrSubpkg(imp, weiboPkg) || hasPkgOrSubpkg(imp, xPkg) {
				return fmt.Errorf("ui decoupling violation: %s directly imports %s", pkg, imp)
			}
		}
	}

	// 9. trace-server links no window, player or shell code.
	if pkg == serverCmd {
		for _, dep := range deps {
			for _, forbidden := range serverForbidden {
				if hasPkgOrSubpkg(dep, forbidden) {
					return fmt.Errorf("server size violation: %s depends on %s", pkg, dep)
				}
			}
		}
	}

	// 10. cmd/trace-mobile (and subpackages) must never link desktop site,
	// credential, download, live, subscription, library, service, or companion server packages.
	if hasPkgOrSubpkg(pkg, mobileCmd) {
		for _, dep := range deps {
			if dep == internalPref+"companionclient" || dep == internalPref+"companionapi" {
				continue
			}
			for _, forbidden := range mobileForbidden {
				if hasPkgOrSubpkg(dep, forbidden) {
					return fmt.Errorf("mobile boundary violation: %s depends on %s", pkg, dep)
				}
			}
		}
	}

	return nil
}

type serverBuildTask struct {
	label string
	fn    func() error
}

// runServerBuildTasks executes independent cross-compile and linux vet tasks
// concurrently and returns the first failure in deterministic task order.
func runServerBuildTasks(tasks []serverBuildTask) error {
	if len(tasks) == 0 {
		return nil
	}
	errs := make([]error, len(tasks))
	var wg sync.WaitGroup
	for i, task := range tasks {
		wg.Add(1)
		go func(idx int, t serverBuildTask) {
			defer wg.Done()
			errs[idx] = t.fn()
		}(i, task)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			return fmt.Errorf("%s: %w", tasks[i].label, err)
		}
	}
	return nil
}

// checkServerBuild cross-compiles trace-server for linux/amd64 and
// linux/arm64 without cgo and optionally vets the tree for Linux concurrently.
func checkServerBuild(includeLinuxVet bool) error {
	dir, err := os.MkdirTemp("", "trace-check-server-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	baseEnv := cleanGitEnv(os.Environ())
	var tasks []serverBuildTask
	for _, arch := range []string{"amd64", "arm64"} {
		arch := arch
		tasks = append(tasks, serverBuildTask{
			label: "linux/" + arch,
			fn: func() error {
				cmd := exec.Command("go", "build", "-trimpath", "-o", filepath.Join(dir, "trace-server-"+arch), "./cmd/trace-server")
				cmd.Env = append(append([]string(nil), baseEnv...), "CGO_ENABLED=0", "GOOS=linux", "GOARCH="+arch, "TRACE_QUIET=1")
				appdirs.SetSubprocessQuiet(cmd)
				if out, err := cmd.CombinedOutput(); err != nil {
					return fmt.Errorf("%w\n%s", err, out)
				}
				return nil
			},
		})
	}
	// Skip redundant GOOS=linux GOARCH=amd64 go vet ./... when the host already
	// ran go vet ./... for linux/amd64 in checkGoVet() or in -fast mode.
	if includeLinuxVet && !(runtime.GOOS == "linux" && runtime.GOARCH == "amd64") {
		tasks = append(tasks, serverBuildTask{
			label: "GOOS=linux go vet",
			fn: func() error {
				cmd := exec.Command("go", "vet", "./...")
				cmd.Env = append(append([]string(nil), baseEnv...), "CGO_ENABLED=0", "GOOS=linux", "GOARCH=amd64", "TRACE_QUIET=1")
				appdirs.SetSubprocessQuiet(cmd)
				if out, err := cmd.CombinedOutput(); err != nil {
					return fmt.Errorf("%w\n%s", err, out)
				}
				return nil
			},
		})
	}
	return runServerBuildTasks(tasks)
}

func checkThirdPartyNotices() (string, error) {
	if err := build.AuditThirdPartyNotices("."); err != nil {
		return "", err
	}
	return "", nil
}

func checkDocs() (string, error) {
	out, err := runCmd("go", "run", "./tools/checkdocs")
	if err != nil {
		return "", fmt.Errorf("%w\n%s", err, out)
	}
	return out, nil
}

func checkGitDiff() (string, error) {
	out, err := runCmd("git", "diff", "--check", "HEAD")
	if err != nil {
		return "", fmt.Errorf("git diff --check HEAD found whitespace issues:\n%s", out)
	}
	if strings.TrimSpace(out) != "" {
		return "", fmt.Errorf("git diff --check HEAD output:\n%s", out)
	}
	return "", nil
}
