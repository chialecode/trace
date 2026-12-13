package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// workflowJobs splits release.yml into its full text, top-level parts, and jobs.
func workflowJobs(t *testing.T) (string, string, map[string]string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "release.yml"))
	if err != nil {
		t.Fatal(err)
	}
	text := strings.ReplaceAll(string(raw), "\r\n", "\n")
	head, body, ok := strings.Cut(text, "\njobs:\n")
	if !ok {
		t.Fatal("release.yml has no jobs")
	}
	jobs := map[string]string{}
	name := ""
	for _, line := range strings.Split(body, "\n") {
		if m := regexp.MustCompile(`^  ([a-z-]+):\s*$`).FindStringSubmatch(line); m != nil {
			name = m[1]
			continue
		}
		if name != "" {
			jobs[name] += line + "\n"
		}
	}
	return text, head, jobs
}

// workflowTriggers parses the trigger keys under the top-level `on:` block and
// returns each trigger's indented body.
func workflowTriggers(t *testing.T, head string) map[string]string {
	t.Helper()
	_, afterOn, ok := strings.Cut(head, "\non:\n")
	if !ok {
		t.Fatal("workflow has no on: section")
	}
	triggers := map[string]string{}
	cur := ""
	for _, line := range strings.Split(afterOn, "\n") {
		if line != "" && !strings.HasPrefix(line, " ") && !strings.HasPrefix(line, "#") {
			break
		}
		if m := regexp.MustCompile(`^  ([a-z_]+):(.*)$`).FindStringSubmatch(line); m != nil {
			cur = m[1]
			triggers[cur] = strings.TrimSpace(m[2])
			continue
		}
		if cur != "" && strings.TrimSpace(line) != "" && !strings.HasPrefix(strings.TrimSpace(line), "#") {
			if triggers[cur] != "" {
				triggers[cur] += "\n"
			}
			triggers[cur] += line
		}
	}
	return triggers
}

// release.yml: weekly Release Build Check on main only (Monday 00:00 UTC +
// bare workflow_dispatch); check (ubuntu-24.04) and build (windows-2025,
// release environment) only, no publish job; every action pinned to a full
// 40-char commit SHA with persist-credentials: false and no setup-go;
// top-level permissions: {} and read-only permissions on every job (zero
// write permissions); always runs docs check + vulnerability audit, runs heavy
// Linux checks/uishots and Windows build/rehearsal on active weeks or manual
// workflow_dispatch (Option A HEAD-changed gate, fail-open); signing secret
// strictly once in build's release step; retains 7-day upload-artifact with
// no download-artifact, gh release, or TRACE_RELEASE_PUBLISH.
func TestReleaseWorkflow(t *testing.T) {
	t.Parallel()
	full, head, jobs := workflowJobs(t)

	if !regexp.MustCompile(`(?m)^name: Release Build Check$`).MatchString(head) {
		t.Fatal("workflow name must be Release Build Check")
	}
	if !strings.Contains(head, "concurrency:\n  group: release-build-check\n  cancel-in-progress: false\n") {
		t.Fatal("concurrency must use group release-build-check with cancel-in-progress: false")
	}
	if !strings.Contains(head, "permissions: {}\n") {
		t.Fatal("the workflow must set top-level permissions: {}")
	}

	triggers := workflowTriggers(t, head)
	if len(triggers) != 2 {
		t.Fatalf("expected exactly 2 triggers (schedule, workflow_dispatch), got %v", triggers)
	}
	sched, hasSched := triggers["schedule"]
	if !hasSched || !strings.Contains(sched, `cron: "0 0 * * 1"`) {
		t.Fatalf("schedule trigger must run Monday 00:00 UTC, got %q", sched)
	}
	dispatch, hasDispatch := triggers["workflow_dispatch"]
	if !hasDispatch || dispatch != "" {
		t.Fatalf("workflow_dispatch must be bare with no inputs, got %q", dispatch)
	}
	for _, forbidden := range []string{"inputs:", "publish:", "push:", "pull_request"} {
		if strings.Contains(head, forbidden) {
			t.Fatalf("workflow head must not contain %q", forbidden)
		}
	}

	if len(jobs) != 2 || jobs["check"] == "" || jobs["build"] == "" {
		t.Fatalf("expected only check and build jobs, got %d jobs", len(jobs))
	}
	if jobs["publish"] != "" {
		t.Fatal("release.yml must not have a publish job")
	}

	checkJob := jobs["check"]
	buildJob := jobs["build"]
	if !strings.Contains(checkJob, "    runs-on: ubuntu-24.04\n") || strings.Contains(checkJob, "ubuntu-latest") {
		t.Fatal("check job must run on ubuntu-24.04, not ubuntu-latest")
	}
	if !strings.Contains(buildJob, "    runs-on: windows-2025\n") {
		t.Fatal("build job must run on windows-2025")
	}
	if !strings.Contains(buildJob, "    needs: [check]\n") {
		t.Fatal("build job must depend on check")
	}
	if !strings.Contains(buildJob, "    environment: release\n") {
		t.Fatal("build job must run in the release environment")
	}

	if !strings.Contains(checkJob, "    if: github.ref == 'refs/heads/main'\n") {
		t.Fatal("check job must guard with if: github.ref == 'refs/heads/main'")
	}
	if !strings.Contains(buildJob, "    if: github.ref == 'refs/heads/main' && needs.check.outputs.run_heavy == 'true'\n") {
		t.Fatal("build job must guard with main ref and needs.check.outputs.run_heavy == 'true'")
	}
	for _, skipGate := range []string{"needs.check.outputs.release", "steps.plan.outputs.release"} {
		if strings.Contains(full, skipGate) {
			t.Fatalf("release.yml must not contain legacy skip gate %q", skipGate)
		}
	}

	for _, want := range []string{
		"go run ./tools/release -plan",
		`GITHUB_EVENT_NAME}" = "workflow_dispatch"`,
		"run_heavy=true",
		"run_heavy=false",
		"go run ./tools/checkdocs",
		"go run ./tools/deps -audit",
		"go run ./tools/check -skip-test",
		"go run ./tools/smoke -server",
		"go run ./tools/uishots -out artifacts/uishots",
	} {
		if !strings.Contains(checkJob, want) {
			t.Errorf("check job missing required fragment %q", want)
		}
	}

	if !strings.Contains(checkJob, "    permissions:\n      contents: read\n      actions: read\n") {
		t.Error("check job must set read-only permissions (contents: read, actions: read)")
	}
	if !strings.Contains(buildJob, "    permissions:\n      contents: read\n") {
		t.Error("build job must set permissions: contents: read")
	}
	if regexp.MustCompile(`:\s*write\b`).MatchString(full) {
		t.Fatal("release.yml must never grant write permissions")
	}

	all := checkJob + buildJob
	uses := regexp.MustCompile(`uses:\s*(\S+)`).FindAllStringSubmatch(all, -1)
	if len(uses) == 0 {
		t.Fatal("no actions")
	}
	pinned := regexp.MustCompile(`^actions/(checkout|cache|upload-artifact)@[0-9a-f]{40}$`)
	checkoutCount := 0
	cacheCount := 0
	uploadCount := 0
	for _, u := range uses {
		if !pinned.MatchString(u[1]) {
			t.Errorf("action not pinned to a full commit or not allowed in release.yml: %s", u[1])
		}
		switch {
		case strings.HasPrefix(u[1], "actions/checkout@"):
			checkoutCount++
		case strings.HasPrefix(u[1], "actions/cache@"):
			cacheCount++
		case strings.HasPrefix(u[1], "actions/upload-artifact@"):
			uploadCount++
		}
	}
	if checkoutCount != 2 {
		t.Fatalf("expected 2 actions/checkout steps, got %d", checkoutCount)
	}
	if cacheCount != 2 {
		t.Fatalf("expected 2 actions/cache steps (check and build), got %d", cacheCount)
	}
	if idxCache, idxPlan := strings.Index(checkJob, "uses: actions/cache@"), strings.Index(checkJob, "go run ./tools/release -plan"); idxCache < 0 || idxPlan < 0 || idxCache >= idxPlan {
		t.Fatalf("check job must restore Go cache before running go run ./tools/release -plan (cache=%d plan=%d)", idxCache, idxPlan)
	}
	if idxCache, idxRel := strings.Index(buildJob, "uses: actions/cache@"), strings.Index(buildJob, "run: go run ./tools/release"); idxCache < 0 || idxRel < 0 || idxCache >= idxRel {
		t.Fatalf("build job must restore Go/NSIS cache before running go run ./tools/release (cache=%d release=%d)", idxCache, idxRel)
	}
	if n := strings.Count(all, "persist-credentials: false"); n != checkoutCount {
		t.Fatalf("every actions/checkout step must set persist-credentials: false (checkouts=%d, persist-credentials=%d)", checkoutCount, n)
	}
	if uploadCount != 1 {
		t.Fatalf("expected 1 actions/upload-artifact step in build, got %d", uploadCount)
	}
	if !strings.Contains(buildJob, "uses: actions/upload-artifact@") ||
		!strings.Contains(buildJob, "retention-days: 7\n") ||
		!strings.Contains(buildJob, "if-no-files-found: error\n") {
		t.Fatal("build job must retain actions/upload-artifact with retention-days: 7 and if-no-files-found: error")
	}

	for _, forbidden := range []string{"setup-go", "download-artifact", "gh release", "TRACE_RELEASE_PUBLISH"} {
		if strings.Contains(full, forbidden) {
			t.Fatalf("release.yml must not contain %q", forbidden)
		}
	}

	if n := strings.Count(full, "secrets."); n != 1 {
		t.Fatalf("expected exactly 1 secret reference, got %d", n)
	}
	if strings.Contains(checkJob, "secrets.") {
		t.Fatal("check job must not reference any secrets")
	}
	if !regexp.MustCompile(`MYGO_UPDATER_PRIVATE_KEY: \$\{\{ secrets\.MYGO_UPDATER_PRIVATE_KEY \}\}\n\s+run: go run \./tools/release\n`).MatchString(buildJob) {
		t.Fatal("MYGO_UPDATER_PRIVATE_KEY must be used only in the go run ./tools/release step of build")
	}
}

func TestCIWorkflowHardening(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "ci.yml"))
	if err != nil {
		t.Fatal(err)
	}
	text := strings.ReplaceAll(string(raw), "\r\n", "\n")
	head, _, ok := strings.Cut(text, "\njobs:\n")
	if !ok {
		t.Fatal("ci.yml has no jobs section")
	}
	if !strings.Contains(text, "  repository-quality:\n") {
		t.Fatal("ci.yml must keep required job name repository-quality")
	}
	// Never add on.pull_request.paths / paths-ignore: main-protection ruleset
	// requires repository-quality to report on every PR.
	triggers := workflowTriggers(t, head)
	for trig, body := range triggers {
		if strings.Contains(body, "paths:") || strings.Contains(body, "paths-ignore:") {
			t.Fatalf("ci.yml trigger %q must not use paths/paths-ignore (breaks required status check)", trig)
		}
	}
	if !strings.Contains(head, "concurrency:\n  group: ci-${{ github.workflow }}-${{ github.ref }}\n  cancel-in-progress: ${{ github.event_name == 'pull_request' }}\n") {
		t.Fatal("ci.yml must configure PR-only cancel-in-progress concurrency")
	}
	if !strings.Contains(text, "persist-credentials: false") || !strings.Contains(text, "fetch-depth: 0") {
		t.Fatal("ci.yml checkout must set fetch-depth: 0 and persist-credentials: false")
	}
	uses := regexp.MustCompile(`uses:\s*(\S+)`).FindAllStringSubmatch(text, -1)
	if len(uses) == 0 {
		t.Fatal("ci.yml has no actions")
	}
	pinned := regexp.MustCompile(`^actions/(checkout|cache|upload-artifact|download-artifact)@[0-9a-f]{40}$`)
	cacheCount := 0
	for _, u := range uses {
		if !pinned.MatchString(u[1]) {
			t.Errorf("ci.yml action not pinned to a full commit or not allowed: %s", u[1])
		}
		if strings.HasPrefix(u[1], "actions/cache@") {
			cacheCount++
		}
	}
	if cacheCount != 2 {
		t.Fatalf("ci.yml must split Go module and build caches into 2 pinned actions/cache steps, got %d", cacheCount)
	}
	modCacheStep := regexp.MustCompile(`(?m)^      - name: Cache Go modules\n        if: steps\.scope\.outputs\.docs_only != 'true'\n        uses: actions/cache@[0-9a-f]{40}[^\n]*\n        with:\n          path: ~/go/pkg/mod\n          key: go-mod-\$\{\{ runner\.os \}\}-\$\{\{ hashFiles\('go\.mod', 'go\.sum'\) \}\}\n          restore-keys: \|\n            go-mod-\$\{\{ runner\.os \}\}-\s*$`)
	if !modCacheStep.MatchString(text) {
		t.Fatal("ci.yml must cache ~/go/pkg/mod with immutable go-mod-${{ runner.os }}-${{ hashFiles('go.mod', 'go.sum') }} key and go-mod-${{ runner.os }}- restore key")
	}
	buildCacheStep := regexp.MustCompile(`(?m)^      - name: Cache Go build cache\n        if: steps\.scope\.outputs\.docs_only != 'true'\n        uses: actions/cache@[0-9a-f]{40}[^\n]*\n        with:\n          path: ~/\.cache/go-build\n          key: go-build-\$\{\{ runner\.os \}\}-\$\{\{ hashFiles\('go\.mod', 'go\.sum'\) \}\}-\$\{\{ github\.sha \}\}\n          restore-keys: \|\n            go-build-\$\{\{ runner\.os \}\}-\$\{\{ hashFiles\('go\.mod', 'go\.sum'\) \}\}-\n            go-build-\$\{\{ runner\.os \}\}-\s*$`)
	if !buildCacheStep.MatchString(text) {
		t.Fatal("ci.yml must cache ~/.cache/go-build with rolling go-build-...-${{ github.sha }} key and tiered restore-keys")
	}
	if idxMod, idxBuild, idxCheck := strings.Index(text, "name: Cache Go modules"), strings.Index(text, "name: Cache Go build cache"), strings.Index(text, "go run ./tools/check -skip-test"); idxMod < 0 || idxBuild < 0 || idxCheck < 0 || idxMod >= idxCheck || idxBuild >= idxCheck {
		t.Fatalf("ci.yml must restore Go module and build caches before running tools/check (mod=%d build=%d check=%d)", idxMod, idxBuild, idxCheck)
	}
	if strings.Contains(text, "setup-go") {
		t.Error("ci.yml must not use setup-go")
	}
	if !strings.Contains(text, "      CGO_ENABLED: \"0\"\n") {
		t.Fatal("ci.yml must keep job-level CGO_ENABLED: \"0\" for pure-Go checks and remote smoke")
	}
	for _, want := range []string{
		"name: Verify DCO Signed-off-by trailers",
		"Signed-off-by:",
		"git rev-list --no-merges",
		"id: scope",
		".github/*)",
		"*.md|docs/assets/*.png|docs/assets/*.svg)",
		"steps.scope.outputs.docs_only == 'true'",
		"steps.scope.outputs.docs_only != 'true'",
		"go run ./tools/checkdocs",
		"git diff --check HEAD",
		"go run ./tools/check -skip-test",
		"go build ./...",
		"TestStatisticsAuthorItemCountAndBytesWithViaAnd5000Items",
		"TestHomeRestoresPositionQuicklyWith5000Posts",
		"TestLibrary5000ItemsGridFilterSheetViewerAndReadOnlyDetail",
		"run: go run ./tools/smoke -server\n",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("ci.yml missing required fragment %q", want)
		}
	}
	if idxDCO, idxScope := strings.Index(text, "name: Verify DCO Signed-off-by trailers"), strings.Index(text, "name: Classify changed files"); idxDCO < 0 || idxScope < 0 || idxDCO >= idxScope {
		t.Fatalf("ci.yml must verify DCO Signed-off-by before Classify changed files so docs-only PRs are checked too (dco=%d scope=%d)", idxDCO, idxScope)
	}
	perfStep := regexp.MustCompile(`(?m)^      - name: Run non-race performance budget tests\n        if: steps\.scope\.outputs\.docs_only != 'true'\n        run: go test -count=1 -run '\^\(TestStatisticsAuthorItemCountAndBytesWithViaAnd5000Items\|TestHomeRestoresPositionQuicklyWith5000Posts\|TestLibrary5000ItemsGridFilterSheetViewerAndReadOnlyDetail\)\$' \./internal/library \./internal/ui \./cmd/trace-mobile/internal/pages/library\s*$`)
	if !perfStep.MatchString(text) {
		t.Fatal("ci.yml must combine the 3 non-race 5000-item performance budget tests into a single go test -count=1 invocation")
	}
	raceStep := regexp.MustCompile(`(?m)^      - name: Run race detector tests\n        if: steps\.scope\.outputs\.docs_only != 'true'\n        env:\n          CGO_ENABLED: "1"\n        run: go test -race -count=1(?: -timeout [0-9]+[ms])? \./\.\.\.\s*$`)
	if !raceStep.MatchString(text) {
		t.Fatal("ci.yml must run go test -race -count=1 ./... in a dedicated step with CGO_ENABLED: \"1\"")
	}

	// Verify .github/actions-policy.json mirror includes actions/cache@* and keeps SHA pinning enforced.
	policyRaw, err := os.ReadFile(filepath.Join("..", "..", ".github", "actions-policy.json"))
	if err != nil {
		t.Fatal(err)
	}
	var policy struct {
		Permissions struct {
			SHAPinningRequired bool `json:"sha_pinning_required"`
		} `json:"permissions"`
		SelectedActions struct {
			GitHubOwnedAllowed bool     `json:"github_owned_allowed"`
			PatternsAllowed    []string `json:"patterns_allowed"`
		} `json:"selectedActions"`
	}
	if err := json.Unmarshal(policyRaw, &policy); err != nil {
		t.Fatalf("parse actions-policy.json: %v", err)
	}
	if !policy.Permissions.SHAPinningRequired || policy.SelectedActions.GitHubOwnedAllowed {
		t.Fatalf("actions-policy.json weakened pinning/allowlist: %+v", policy)
	}
	allowed := map[string]bool{}
	for _, p := range policy.SelectedActions.PatternsAllowed {
		allowed[p] = true
	}
	for _, req := range []string{"actions/checkout@*", "actions/cache@*", "actions/upload-artifact@*"} {
		if !allowed[req] {
			t.Fatalf("actions-policy.json missing required pattern %q", req)
		}
	}
}

func TestPRTemplateUsesPlainBullets(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile(filepath.Join("..", "..", ".github", "PULL_REQUEST_TEMPLATE.md"))
	if err != nil {
		t.Fatal(err)
	}
	text := strings.ReplaceAll(string(raw), "\r\n", "\n")
	if regexp.MustCompile(`(?m)^\s*[-*]\s+\[[ xX]\]`).MatchString(text) {
		t.Fatal("PULL_REQUEST_TEMPLATE.md must not use tasklist checkboxes (- [ ] / - [x]); use plain - bullets instead")
	}
	if !strings.Contains(text, "## 验证\n") || !strings.Contains(text, "\n- 通过：") {
		t.Fatal("PULL_REQUEST_TEMPLATE.md must list verification items as plain - bullets under ## 验证")
	}
}
