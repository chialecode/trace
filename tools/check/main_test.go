package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"trace.invalid/trace/internal/testutil"
)

func TestDependencyDirectionRulesSynthetic(t *testing.T) {
	// One representative per distinct policy, including test-only imports and
	// indirect imports. Site permutations are exercised by the matrix below.
	cases := []struct {
		name, pkg            string
		imports, deps, tests []string
		want                 string
	}{
		{"mygo allowed in internal/ui", modulePrefix + "internal/ui", []string{"github.com/egoist/mygo", modulePrefix + "internal/service"}, nil, nil, ""},
		{"mygo rejected in internal/service", modulePrefix + "internal/service", []string{"github.com/egoist/mygo"}, nil, nil, "INV-05 violation"},
		{"mygo rejected in internal/companion", modulePrefix + "internal/companion", []string{"github.com/egoist/mygo/ui"}, nil, nil, "INV-05 violation"},
		{"internal/site stdlib only accepted", modulePrefix + "internal/site", []string{"context", "crypto/sha256", "encoding/hex", "errors", "fmt", "net/http", "net/url", "regexp", "strconv", "strings", "sync", "unicode"}, []string{"context", "crypto/internal/entropy/v1.0.0", "vendor/golang.org/x/net/idna"}, nil, ""},
		{"internal/site importing internal package rejected", modulePrefix + "internal/site", []string{"context", modulePrefix + "internal/credential"}, nil, nil, "site stdlib-only violation"},
		{"internal/site importing external module rejected", modulePrefix + "internal/site", []string{"context", "golang.org/x/net/html"}, nil, nil, "site stdlib-only violation"},
		{"internal/companionapi stdlib only accepted", modulePrefix + "internal/companionapi", []string{"crypto/sha256", "encoding/base64", "encoding/hex", "encoding/json", "errors", "fmt", "net", "net/url", "strings", "time"}, nil, nil, ""},
		{"internal/companionapi importing internal package rejected", modulePrefix + "internal/companionapi", []string{"encoding/json", modulePrefix + "internal/service"}, nil, nil, "companionapi stdlib-only violation"},
		{"internal/companionapi importing external module rejected", modulePrefix + "internal/companionapi", []string{"encoding/json", "github.com/egoist/mygo"}, nil, nil, "INV-05 violation"},
		{"internal/site/douyin/sign pure stdlib accepted", modulePrefix + "internal/site/douyin/sign", []string{"bytes", "crypto/rc4", "encoding/binary", "fmt", "math/rand", "strings", "time"}, nil, nil, ""},
		{"internal/site/douyin/sign depending on credential rejected", modulePrefix + "internal/site/douyin/sign", []string{"bytes", modulePrefix + "internal/credential"}, nil, nil, "sign purity violation"},
		{"internal/site/douyin/sign depending on net/http rejected", modulePrefix + "internal/site/douyin/sign", []string{"bytes", "net/http"}, nil, nil, "sign purity violation"},
		{"internal/site/douyin/guard pure stdlib accepted", modulePrefix + "internal/site/douyin/guard", []string{"crypto/ecdh", "crypto/ecdsa", "crypto/elliptic", "crypto/rand", "crypto/sha256", "crypto/x509", "encoding/base64", "encoding/json", "strings", "time"}, nil, nil, ""},
		{"internal/site/douyin/guard depending on credential rejected", modulePrefix + "internal/site/douyin/guard", []string{"crypto/ecdsa", modulePrefix + "internal/credential"}, nil, nil, "sign purity violation"},
		{"internal/site/douyin/guard depending on net/http rejected", modulePrefix + "internal/site/douyin/guard", []string{"crypto/ecdsa", "net/http"}, nil, nil, "sign purity violation"},
		{"internal/download using internal/site accepted", modulePrefix + "internal/download", []string{modulePrefix + "internal/site"}, []string{modulePrefix + "internal/site"}, []string{modulePrefix + "internal/site"}, ""},
		{"internal/service legacy bilibili importer accepted", modulePrefix + "internal/service", []string{modulePrefix + "internal/site", modulePrefix + "internal/site/bilibili"}, []string{modulePrefix + "internal/site", modulePrefix + "internal/site/bilibili"}, nil, ""},
		{"internal/download directly importing bilibili rejected", modulePrefix + "internal/download", []string{modulePrefix + "internal/site", modulePrefix + "internal/site/bilibili"}, []string{modulePrefix + "internal/site", modulePrefix + "internal/site/bilibili"}, nil, "locked bilibili-importer violation"},
		{"internal/download transitively depending on bilibili rejected", modulePrefix + "internal/download", []string{modulePrefix + "internal/site"}, []string{modulePrefix + "internal/site", modulePrefix + "internal/site/bilibili"}, nil, "locked bilibili-dependency violation"},
		{"internal/download test importing bilibili rejected", modulePrefix + "internal/download", []string{modulePrefix + "internal/site"}, []string{modulePrefix + "internal/site"}, []string{modulePrefix + "internal/site/bilibili"}, "locked bilibili-dependency violation (test)"},
		{"internal/live xtest importing bilibili rejected", modulePrefix + "internal/live", []string{modulePrefix + "internal/site"}, []string{modulePrefix + "internal/site"}, []string{modulePrefix + "internal/site/bilibili"}, "locked bilibili-dependency violation (test)"},
		{"internal/download test importing douyin rejected", modulePrefix + "internal/download", []string{modulePrefix + "internal/site"}, []string{modulePrefix + "internal/site"}, []string{modulePrefix + "internal/site/douyin"}, "decoupling violation (test)"},
		{"internal/download depending on douyin rejected", modulePrefix + "internal/download", []string{modulePrefix + "internal/site/douyin"}, nil, nil, "decoupling violation"},
		{"internal/storage using internal/site accepted", modulePrefix + "internal/storage", []string{"database/sql", modulePrefix + "internal/site"}, nil, nil, ""},
		{"internal/storage adding bilibili dependency rejected", modulePrefix + "internal/storage", []string{"database/sql", modulePrefix + "internal/site/bilibili"}, nil, nil, "bilibili"},
		{"internal/uistate adding douyin dependency rejected", modulePrefix + "internal/uistate", []string{modulePrefix + "internal/site/douyin"}, nil, nil, "decoupling violation"},
		{"new subpackage importing bilibili rejected", modulePrefix + "internal/player", []string{modulePrefix + "internal/site/bilibili"}, []string{modulePrefix + "internal/site/bilibili"}, nil, "locked bilibili-importer violation"},
		{"internal/ui using internal/service (which transitively uses douyin) accepted", modulePrefix + "internal/ui", []string{modulePrefix + "internal/service", modulePrefix + "internal/site/bilibili"}, []string{modulePrefix + "internal/service", modulePrefix + "internal/site/bilibili", modulePrefix + "internal/site/douyin", modulePrefix + "internal/site/douyin/sign"}, nil, ""},
		{"internal/ui directly importing internal/site/douyin rejected", modulePrefix + "internal/ui", []string{modulePrefix + "internal/service", modulePrefix + "internal/site/douyin"}, []string{modulePrefix + "internal/service", modulePrefix + "internal/site/douyin"}, nil, "ui decoupling violation"},
		{"internal/ui directly importing internal/site/douyin/sign rejected", modulePrefix + "internal/ui", []string{modulePrefix + "internal/site/douyin/sign"}, []string{modulePrefix + "internal/site/douyin/sign"}, nil, "ui decoupling violation"},
		{"trace-server with service and remoteserver accepted", modulePrefix + "cmd/trace-server", []string{modulePrefix + "internal/remoteserver"}, []string{modulePrefix + "internal/service", modulePrefix + "internal/uistate"}, nil, ""},
		{"trace-server depending on MyGo rejected", modulePrefix + "cmd/trace-server", []string{modulePrefix + "internal/remoteserver"}, []string{"github.com/egoist/mygo/ui"}, nil, "INV-05 violation"},
		{"trace-server depending on the player rejected", modulePrefix + "cmd/trace-server", []string{modulePrefix + "internal/remoteserver"}, []string{modulePrefix + "internal/player"}, nil, "server size violation"},
		{"trace-server depending on companion rejected", modulePrefix + "cmd/trace-server", []string{modulePrefix + "internal/remoteserver"}, []string{modulePrefix + "internal/companion"}, nil, "server size violation"},
		{"settings using internal/site accepted", modulePrefix + "internal/settings", []string{modulePrefix + "internal/site"}, []string{modulePrefix + "internal/site"}, nil, ""},
		{"ui directly importing weibo rejected", modulePrefix + "internal/ui", []string{modulePrefix + "internal/service", modulePrefix + "internal/site/weibo"}, []string{modulePrefix + "internal/service", modulePrefix + "internal/site/weibo"}, nil, "ui decoupling violation"},
		{"trace-server depending on ui rejected", modulePrefix + "cmd/trace-server", []string{modulePrefix + "internal/remoteserver"}, []string{modulePrefix + "internal/ui"}, nil, "server size violation"},
		{"uistate using internal/site accepted", modulePrefix + "internal/uistate", []string{modulePrefix + "internal/site"}, []string{modulePrefix + "internal/site"}, nil, ""},
		{"ui directly importing x rejected", modulePrefix + "internal/ui", []string{modulePrefix + "internal/service", modulePrefix + "internal/site/x"}, []string{modulePrefix + "internal/service", modulePrefix + "internal/site/x"}, nil, "ui decoupling violation"},
		{"ui directly importing x subpackage rejected", modulePrefix + "internal/ui", []string{modulePrefix + "internal/site/x/txid"}, []string{modulePrefix + "internal/site/x/txid"}, nil, "ui decoupling violation"},
		{"trace-mobile using mygo and companionclient accepted", modulePrefix + "cmd/trace-mobile", []string{"github.com/egoist/mygo", modulePrefix + "internal/companionclient"}, []string{"github.com/egoist/mygo", modulePrefix + "internal/companionclient"}, nil, ""},
		{"companionclient depending on mygo rejected", modulePrefix + "internal/companionclient", []string{"github.com/egoist/mygo"}, nil, nil, "INV-05 violation"},
		{"trace-mobile depending on site rejected", modulePrefix + "cmd/trace-mobile", []string{modulePrefix + "internal/site/bilibili"}, nil, nil, "mobile boundary violation"},
		{"trace-mobile subpackage depending on service rejected", modulePrefix + "cmd/trace-mobile/internal/app", []string{modulePrefix + "internal/service"}, nil, nil, "mobile boundary violation"},
		{"trace-mobile depending on credential rejected", modulePrefix + "cmd/trace-mobile", []string{modulePrefix + "internal/credential"}, nil, nil, "mobile boundary violation"},
		{"trace-mobile depending on download rejected", modulePrefix + "cmd/trace-mobile", []string{modulePrefix + "internal/download"}, nil, nil, "mobile boundary violation"},
		{"trace-mobile depending on live rejected", modulePrefix + "cmd/trace-mobile", []string{modulePrefix + "internal/live"}, nil, nil, "mobile boundary violation"},
		{"trace-mobile depending on subscription rejected", modulePrefix + "cmd/trace-mobile", []string{modulePrefix + "internal/subscription"}, nil, nil, "mobile boundary violation"},
		{"trace-mobile depending on library rejected", modulePrefix + "cmd/trace-mobile", []string{modulePrefix + "internal/library"}, nil, nil, "mobile boundary violation"},
		{"trace-mobile depending on companion server rejected", modulePrefix + "cmd/trace-mobile", []string{modulePrefix + "internal/companion"}, nil, nil, "mobile boundary violation"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validatePackageDepsWithTests(tc.pkg, tc.imports, unionPackages(tc.imports, tc.deps), tc.tests)
			if (tc.want == "") != (err == nil) || err != nil && !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
		})
	}
}

func TestSiteAdapterBoundaries(t *testing.T) {
	adapters := []string{bilibiliPkg, douyinPkg, weiboPkg, xPkg}
	for _, adapter := range adapters {
		if err := validatePackageDepsWithTests(adapter, nil, []string{sitePkg, credPkg}, nil); err != nil {
			t.Fatal(err)
		}
		for _, other := range adapters {
			if other != adapter {
				err := validatePackageDepsWithTests(adapter+"/nested", nil, []string{other}, nil)
				if err == nil || !strings.Contains(err.Error(), "cross-site violation") {
					t.Fatalf("%s -> %s: %v", adapter, other, err)
				}
			}
		}
	}
	// The same layer rule covers all adapters. Exercise each forbidden layer once.
	for i, upper := range []string{"storage", "library", "download", "subscription", "live", "service", "ui"} {
		adapter := adapters[i%len(adapters)]
		err := validatePackageDepsWithTests(adapter, nil, []string{internalPref + upper}, nil)
		if err == nil || !strings.Contains(err.Error(), "layer violation") {
			t.Fatalf("%s -> %s: %v", adapter, upper, err)
		}
	}
}

func TestCheckDependencyDirectionTargetsAndLinuxOnlyViolation(t *testing.T) {
	if got := strings.Join(dependencyCheckTargets("windows"), ","); got != "windows,linux" {
		t.Fatalf("dependencyCheckTargets(windows) = %q, want windows,linux", got)
	}
	if got := strings.Join(dependencyCheckTargets("linux"), ","); got != "linux" {
		t.Fatalf("dependencyCheckTargets(linux) = %q, want linux", got)
	}

	graph, err := decodeGraph(`{"ImportPath":"local/pkg","Module":{"Path":"local","Main":true}}
    {"ImportPath":"fmt","DepOnly":true}
    {"ImportPath":"dependency/sub","DepOnly":true,"Module":{"Path":"dependency"}}`)
	if err != nil || len(graph.packages) != 1 || graph.packages[0].ImportPath != "local/pkg" || len(graph.compiled) != 1 || !graph.compiled["dependency"] {
		t.Fatalf("incorrect repository packages or compiled modules: %+v, %v", graph, err)
	}
	var checked []string
	err = checkDependencyDirectionWith(dependencyCheckTargets("windows"), func(goos string) ([]goListPkgJSON, error) {
		checked = append(checked, goos)
		if goos == "windows" {
			return []goListPkgJSON{{ImportPath: sitePkg, Imports: []string{"context", "strings"}}}, nil
		}
		// Forbidden import present only under GOOS=linux (e.g. *_linux.go / *_other.go).
		return []goListPkgJSON{{ImportPath: sitePkg, Imports: []string{credPkg}}}, nil
	})
	if strings.Join(checked, ",") != "windows,linux" {
		t.Fatalf("checked GOOS list = %v, want [windows linux]", checked)
	}
	if err == nil || !strings.Contains(err.Error(), "GOOS=linux") || !strings.Contains(err.Error(), "site stdlib-only violation") {
		t.Fatalf("expected GOOS=linux violation, got %v", err)
	}
}

func TestGoTestParallelism(t *testing.T) {
	if got := goTestParallelism(false, 20); got != 10 {
		t.Fatalf("local 20 CPUs = %d, want 10", got)
	}
	if got := goTestParallelism(false, 1); got != 1 {
		t.Fatalf("local 1 CPU = %d, want 1", got)
	}
	if got := goTestParallelism(true, 4); got != 4 {
		t.Fatalf("CI 4 CPUs = %d, want 4", got)
	}
	if got := goTestParallelism(true, 2); got != 2 {
		t.Fatalf("CI 2 CPUs = %d, want 2", got)
	}
	if got := goTestPerPackageParallel(false, 20); got != 6 {
		t.Fatalf("local per-pkg 20 CPUs = %d, want 6", got)
	}
	if got := goTestPerPackageParallel(false, 1); got != 1 {
		t.Fatalf("local per-pkg 1 CPU = %d, want 1", got)
	}
	if got := goTestPerPackageParallel(true, 4); got != 4 {
		t.Fatalf("CI per-pkg 4 CPUs = %d, want 4", got)
	}
}

func TestIsDocsOnlyFile(t *testing.T) {
	docsFiles := []string{
		"README.md",
		"docs/dev-rules/workflow.md",
		"docs/assets/example.png",
		"docs/assets/architecture.svg",
		"CHANGELOG.md",
		"LESSONS.md",
	}
	for _, f := range docsFiles {
		if !isDocsOnlyFile(f) {
			t.Fatalf("isDocsOnlyFile(%q) = false, want true", f)
		}
	}
	nonDocs := []string{
		".github/PULL_REQUEST_TEMPLATE.md",
		".github/workflows/ci.yml",
		".github/actions-policy.json",
		"LICENSE",
		"THIRD-PARTY-NOTICES.txt",
		"assets/icon.png",
		"docs/assets/nested/file.png",
		"go.mod",
		"internal/service/backend.go",
		".githooks/pre-push",
	}
	for _, f := range nonDocs {
		if isDocsOnlyFile(f) {
			t.Fatalf("isDocsOnlyFile(%q) = true, want false", f)
		}
	}
}

func TestClassifyFastChanges(t *testing.T) {
	if p := classifyFastChanges([]string{"internal/ui/app.go", "cmd/trace-mobile/mygo.json"}, false); !p.fullShort {
		t.Fatal("unknown inputs mixed with Go changes must run the full suite")
	}

	if p := classifyFastChanges([]string{"README.md", "docs/dev-rules/engineering.md"}, false); !p.docsOnly {
		t.Fatalf("expected docsOnly=true, got %+v", p)
	}
	if p := classifyFastChanges(nil, false); !p.fullShort || !p.needServerBuild {
		t.Fatalf("empty diff must fail open to fullShort+needServerBuild, got %+v", p)
	}
	if p := classifyFastChanges([]string{"internal/site/douyin/sign/abogus.go"}, false); p.docsOnly || p.fullShort || p.needServerBuild || p.needNSISFullTest {
		t.Fatalf("leaf package edit should stay scoped, got %+v", p)
	}
	if p := classifyFastChanges([]string{"assets/installer/shortcuts.nsh"}, false); !p.needNSISFullTest || strings.Join(p.extraPackages, ",") != "./tools/internal/build" {
		t.Fatalf("installer script edit must trigger full NSIS test on tools/internal/build, got %+v", p)
	}
	if p := classifyFastChanges([]string{".github/PULL_REQUEST_TEMPLATE.md"}, false); p.docsOnly || p.fullShort || strings.Join(p.extraPackages, ",") != "./tools/release" {
		t.Fatalf(".github edit must not be docsOnly and must test tools/release, got %+v", p)
	}
	if p := classifyFastChanges([]string{"go.mod"}, false); !p.fullShort || !p.needServerBuild {
		t.Fatalf("go.mod change must trigger fullShort+needServerBuild, got %+v", p)
	}
	if p := classifyFastChanges([]string{"internal/library/paths_other.go"}, false); !p.needServerBuild {
		t.Fatalf("*_other.go change must trigger needServerBuild, got %+v", p)
	}
	if p := classifyFastChanges([]string{"internal/library/old.go"}, true); !p.fullShort || !p.needServerBuild {
		t.Fatalf("deleted .go file must fail open to fullShort+needServerBuild, got %+v", p)
	}
}

func TestExpandReverseDepPackages(t *testing.T) {
	graph := []goListPkgJSON{
		{ImportPath: sitePkg},
		{ImportPath: internalPref + "service", Deps: []string{sitePkg}},
		{ImportPath: uiPkg, Deps: []string{internalPref + "service"}},
		{ImportPath: serverCmd, Deps: []string{internalPref + "service"}},
		{ImportPath: modulePrefix + "tools/uicheck", Deps: []string{uiPkg}},
		{ImportPath: modulePrefix + "tools/actcheck", TestImports: []string{internalPref + "service"}},
		{ImportPath: modulePrefix + "tools/checkdocs"},
	}
	targets, touchesServer, fellOpen := expandReverseDepPackages([]string{"internal/service"}, nil, graph)
	if fellOpen {
		t.Fatal("unexpected fail-open")
	}
	if !touchesServer {
		t.Fatal("expected cmd/trace-server dependency to set touchesServer=true")
	}
	got := strings.Join(targets, ",")
	want := "./cmd/trace-server,./internal/service,./internal/ui,./tools/actcheck,./tools/uicheck"
	if got != want {
		t.Fatalf("targets = %q, want %q", got, want)
	}

	leafTargets, leafServer, leafOpen := expandReverseDepPackages([]string{"tools/checkdocs"}, nil, graph)
	if leafOpen || leafServer || strings.Join(leafTargets, ",") != "./tools/checkdocs" {
		t.Fatalf("leaf checkdocs = targets=%v server=%v open=%v", leafTargets, leafServer, leafOpen)
	}

	openTargets, openServer, fellOpen2 := expandReverseDepPackages([]string{"internal/linuxonly"}, nil, graph)
	if !fellOpen2 || !openServer || strings.Join(openTargets, ",") != "./..." {
		t.Fatalf("missing pkg should fail open: targets=%v server=%v open=%v", openTargets, openServer, fellOpen2)
	}
}

func TestParseGitNameStatusAndCleanGitEnv(t *testing.T) {
	files, delGo := parseGitNameStatus("M\tinternal/ui/app.go\nD\tinternal/ui/old.go\nR100\ta/x.go\tb/x.go\n")
	if !delGo || len(files) != 4 {
		t.Fatalf("parseGitNameStatus = files=%v delGo=%v", files, delGo)
	}
	cleaned := cleanGitEnv([]string{"PATH=/bin", "GIT_DIR=/tmp/.git", "git_work_tree=/tmp", "TRACE_QUIET=1"})
	if strings.Join(cleaned, ",") != "PATH=/bin,TRACE_QUIET=1" {
		t.Fatalf("cleanGitEnv = %v", cleaned)
	}
}

func TestRunStepsParallelDeterministicOrderAndErrorReporting(t *testing.T) {
	t.Parallel()
	secondDone := make(chan struct{})
	steps := []checkStep{
		{
			name: "step-a",
			fn: func() (string, error) {
				<-secondDone // force step-b to finish strictly before step-a
				return "out-a\n", nil
			},
		},
		{
			name: "step-b",
			fn: func() (string, error) {
				defer close(secondDone)
				return "out-b\n", errors.New("boom-b")
			},
		},
		{
			name: "step-c",
			fn: func() (string, error) {
				return "out-c", errors.New("boom-c")
			},
		},
	}
	var outBuf, errBuf bytes.Buffer
	err := runStepsParallel(steps, 3, &outBuf, &errBuf)
	if err == nil || !strings.Contains(err.Error(), "step-b") || !strings.Contains(err.Error(), "boom-b") {
		t.Fatalf("runStepsParallel err = %v, want first failing step step-b", err)
	}
	outStr := outBuf.String()
	idxA := strings.Index(outStr, "out-a\nOK  [check] step-a")
	idxB := strings.Index(outStr, "out-b\n")
	idxC := strings.Index(outStr, "out-c\n")
	if idxA < 0 || idxB < 0 || idxC < 0 || !(idxA < idxB && idxB < idxC) {
		t.Fatalf("stdout not deterministically ordered (a=%d b=%d c=%d):\n%s", idxA, idxB, idxC, outStr)
	}
	errStr := errBuf.String()
	failB := strings.Index(errStr, "FAIL [check] step-b")
	failC := strings.Index(errStr, "FAIL [check] step-c")
	if failB < 0 || failC < 0 || !(failB < failC) {
		t.Fatalf("stderr failures not deterministically ordered (b=%d c=%d):\n%s", failB, failC, errStr)
	}
}

func TestRunServerBuildTasksParallelAndDeterministicError(t *testing.T) {
	t.Parallel()
	enteredBoth := make(chan struct{}, 2)
	release := make(chan struct{})
	tasks := []serverBuildTask{
		{
			label: "linux/amd64",
			fn: func() error {
				enteredBoth <- struct{}{}
				<-release
				return errors.New("amd64 fail")
			},
		},
		{
			label: "linux/arm64",
			fn: func() error {
				enteredBoth <- struct{}{}
				<-release
				return errors.New("arm64 fail")
			},
		},
	}
	done := make(chan error, 1)
	go func() {
		done <- runServerBuildTasks(tasks)
	}()
	// Receiving both tokens before closing release proves concurrent execution.
	<-enteredBoth
	<-enteredBoth
	close(release)
	err := <-done
	if err == nil || !strings.Contains(err.Error(), "linux/amd64") || !strings.Contains(err.Error(), "amd64 fail") {
		t.Fatalf("runServerBuildTasks err = %v, want deterministic first error linux/amd64", err)
	}
}

func TestClassifyCIScopeAndOutput(t *testing.T) {
	exists := func(sha string) bool { return sha == "abc123" }

	cases := []struct {
		name      string
		event     string
		base      string
		before    string
		files     []string
		diffErr   error
		wantDocs  bool
		wantRange string
	}{
		{
			name:      "PR docs and curated assets only",
			event:     "pull_request",
			base:      "abc123",
			files:     []string{"README.md", "README.en.md", "docs/guides/quick-start.md", "docs/assets/example.png", "docs/assets/diagram.svg"},
			wantDocs:  true,
			wantRange: "abc123...HEAD",
		},
		{
			name:      "PR touching .github/workflows escalates",
			event:     "pull_request",
			base:      "abc123",
			files:     []string{"README.md", ".github/workflows/ci.yml"},
			wantDocs:  false,
			wantRange: "abc123...HEAD",
		},
		{
			name:      "PR touching .github/PULL_REQUEST_TEMPLATE.md escalates",
			event:     "pull_request",
			base:      "abc123",
			files:     []string{".github/PULL_REQUEST_TEMPLATE.md"},
			wantDocs:  false,
			wantRange: "abc123...HEAD",
		},
		{
			name:      "PR touching LICENSE escalates",
			event:     "pull_request",
			base:      "abc123",
			files:     []string{"README.md", "LICENSE"},
			wantDocs:  false,
			wantRange: "abc123...HEAD",
		},
		{
			name:      "PR touching THIRD-PARTY-NOTICES.txt escalates",
			event:     "pull_request",
			base:      "abc123",
			files:     []string{"THIRD-PARTY-NOTICES.txt"},
			wantDocs:  false,
			wantRange: "abc123...HEAD",
		},
		{
			name:      "PR touching go.mod escalates",
			event:     "pull_request",
			base:      "abc123",
			files:     []string{"go.mod"},
			wantDocs:  false,
			wantRange: "abc123...HEAD",
		},
		{
			name:      "push with valid before SHA docs-only",
			event:     "push",
			before:    "abc123",
			files:     []string{"docs/README.md"},
			wantDocs:  true,
			wantRange: "abc123..HEAD",
		},
		{
			name:     "push with zero before SHA fails closed",
			event:    "push",
			before:   zeroGitSHA,
			files:    []string{"README.md"},
			wantDocs: false,
		},
		{
			name:     "missing base commit fails closed",
			event:    "pull_request",
			base:     "missing999",
			files:    []string{"README.md"},
			wantDocs: false,
		},
		{
			name:     "empty changed file list fails closed",
			event:    "pull_request",
			base:     "abc123",
			files:    nil,
			wantDocs: false,
		},
		{
			name:     "git diff error fails closed",
			event:    "pull_request",
			base:     "abc123",
			diffErr:  errors.New("git diff failed"),
			wantDocs: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotSpec string
			res := classifyCIScope(tc.event, tc.base, tc.before, exists, func(spec string) ([]string, error) {
				gotSpec = spec
				return tc.files, tc.diffErr
			})
			if res.DocsOnly != tc.wantDocs {
				t.Fatalf("DocsOnly = %v (%s), want %v", res.DocsOnly, res.Reason, tc.wantDocs)
			}
			if tc.wantRange != "" && gotSpec != tc.wantRange {
				t.Fatalf("diff spec = %q, want %q", gotSpec, tc.wantRange)
			}
		})
	}

	outFile := filepath.Join(t.TempDir(), "github_output.txt")
	if err := writeCIScopeOutput(outFile, "docs_only=true\n"); err != nil {
		t.Fatalf("writeCIScopeOutput: %v", err)
	}
	raw, err := os.ReadFile(outFile)
	testutil.NoError(t, err)
	if string(raw) != "docs_only=true\n" {
		t.Fatalf("GITHUB_OUTPUT content = %q, want docs_only=true\\n", string(raw))
	}
}

func TestInternalPackageDAGGuard(t *testing.T) {
	validateInternalDAGJSON := func(raw string) error {
		graph, err := decodeGraph(raw)
		if err != nil {
			return err
		}
		return validateInternalDAG(graph.packages)
	}
	t.Run("valid unidirectional internal DAG passes", func(t *testing.T) {
		stream := strings.Join([]string{
			`{"ImportPath":"trace.invalid/trace/internal/storage","Imports":["os","path/filepath"]}`,
			`{"ImportPath":"trace.invalid/trace/internal/library","Imports":["trace.invalid/trace/internal/storage","trace.invalid/trace/internal/site"]}`,
			`{"ImportPath":"trace.invalid/trace/internal/ui","Imports":["trace.invalid/trace/internal/service","trace.invalid/trace/internal/player"]}`,
			`{"ImportPath":"trace.invalid/trace/internal/shell","Imports":["trace.invalid/trace/internal/ui","trace.invalid/trace/internal/service"]}`,
		}, "\n")
		if err := validateInternalDAGJSON(stream); err != nil {
			t.Fatalf("expected valid DAG to pass, got: %v", err)
		}
	})

	t.Run("lower layer importing ui or shell is rejected", func(t *testing.T) {
		for _, tc := range []struct {
			pkg string
			imp string
		}{
			{"internal/storage", "internal/ui"},
			{"internal/credential", "internal/shell"},
			{"internal/site", "internal/ui"},
			{"internal/library", "internal/shell"},
			{"internal/service", "internal/ui"},
			{"internal/ui", "internal/shell"},
		} {
			stream := `{"ImportPath":"trace.invalid/trace/` + tc.pkg + `","Imports":["trace.invalid/trace/` + tc.imp + `"]}`
			err := validateInternalDAGJSON(stream)
			if err == nil || !strings.Contains(err.Error(), "internal DAG violation") {
				t.Fatalf("%s -> %s: expected internal DAG violation, got: %v", tc.pkg, tc.imp, err)
			}
		}
	})

	t.Run("lower layer test importing ui or shell is rejected", func(t *testing.T) {
		stream := `{"ImportPath":"trace.invalid/trace/internal/library","Imports":["trace.invalid/trace/internal/storage"],"TestImports":["trace.invalid/trace/internal/ui"]}`
		err := validateInternalDAGJSON(stream)
		if err == nil || !strings.Contains(err.Error(), "internal DAG test violation") {
			t.Fatalf("expected internal DAG test violation, got: %v", err)
		}
	})

	t.Run("unregistered internal package fails loudly", func(t *testing.T) {
		stream := `{"ImportPath":"trace.invalid/trace/internal/mystery","Imports":["fmt"]}`
		err := validateInternalDAGJSON(stream)
		if err == nil || !strings.Contains(err.Error(), "unregistered internal package") {
			t.Fatalf("expected unregistered package error, got: %v", err)
		}
	})
}

func TestRunCmdStdoutHelperProcess(t *testing.T) {
	if os.Getenv("TRACE_CHECK_TEST_HELPER") != "1" {
		return
	}
	fmt.Fprintln(os.Stderr, "go: downloading example.com/synthetic/mod v1.0.0")
	fmt.Fprintln(os.Stderr, "go: downloading example.com/synthetic/dep v2.1.0")
	if out := os.Getenv("TRACE_CHECK_TEST_STDOUT"); out != "" {
		fmt.Fprint(os.Stdout, out)
	}
	if os.Getenv("TRACE_CHECK_TEST_FAIL") == "1" {
		fmt.Fprintln(os.Stderr, "synthetic go list error detail")
		os.Exit(2)
	}
	os.Exit(0)
}

func TestRunCmdStdoutWithEnvSeparatesStderr(t *testing.T) {
	t.Run("cold-cache stderr does not corrupt internal DAG JSON stdout", func(t *testing.T) {
		dagJSON := strings.Join([]string{
			`{"ImportPath":"trace.invalid/trace/internal/storage","Imports":["os"]}`,
			`{"ImportPath":"trace.invalid/trace/internal/library","Imports":["trace.invalid/trace/internal/storage"]}`,
		}, "\n") + "\n"
		env := []string{
			"TRACE_CHECK_TEST_HELPER=1",
			"TRACE_CHECK_TEST_STDOUT=" + dagJSON,
		}

		out, err := runCmdStdoutWithEnv(env, os.Args[0], "-test.run=^TestRunCmdStdoutHelperProcess$")
		if err != nil {
			t.Fatal(err)
		}
		if err := checkDependencyDirectionWith([]string{"linux"}, func(string) ([]goListPkgJSON, error) { graph, err := decodeGraph(out); return graph.packages, err }); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("non-zero exit surfaces stderr diagnostic loudly", func(t *testing.T) {
		env := []string{
			"TRACE_CHECK_TEST_HELPER=1",
			"TRACE_CHECK_TEST_FAIL=1",
			"TRACE_CHECK_TEST_STDOUT=partial-output",
		}

		out, err := runCmdStdoutWithEnv(env, os.Args[0], "-test.run=^TestRunCmdStdoutHelperProcess$")
		if err == nil {
			t.Fatal("expected non-zero exit error, got nil")
		}
		if out != "partial-output" {
			t.Fatalf("stdout = %q, want %q", out, "partial-output")
		}
		if !strings.Contains(err.Error(), "synthetic go list error detail") {
			t.Fatalf("err = %q, want stderr detail", err.Error())
		}

		depErr := checkDependencyDirectionWith([]string{"linux"}, func(string) ([]goListPkgJSON, error) { return nil, err })
		if depErr == nil || !strings.Contains(depErr.Error(), "GOOS=linux") || !strings.Contains(depErr.Error(), "synthetic go list error detail") {
			t.Fatalf("checkDependencyDirectionWith err = %v, want GOOS=linux and stderr detail", depErr)
		}
	})
}
