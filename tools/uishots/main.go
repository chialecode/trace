package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"image/png"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"trace.invalid/trace/internal/player"
	"trace.invalid/trace/internal/shell"
	"trace.invalid/trace/internal/storage"
	"trace.invalid/trace/internal/ui"
)

type readmeShotSpec struct {
	Scene    string
	FileName string
	Width    int
	Height   int
}

var curatedReadmeShots = []readmeShotSpec{
	{Scene: "home", FileName: "trace-home.png", Width: 1280, Height: shotHeight},
	{Scene: "player", FileName: "trace-player.png", Width: 1280, Height: shotHeight},
	{Scene: "subscriptions", FileName: "trace-subscriptions.png", Width: 1280, Height: shotHeight},
	{Scene: "tasks-live", FileName: "trace-tasks-live.png", Width: 1280, Height: shotHeight},
}

func main() {
	outDir := flag.String("out", "artifacts/uishots", "output directory for UI screenshots and assertions.json")
	readmeOut := flag.String("readme-out", "", "optional docs/assets directory to export curated README screenshots")
	flag.Parse()

	_ = os.Setenv("TRACE_QUIET", "1")
	_ = shell.SetBelowNormalPriority()

	cwd, err := os.Getwd()
	if err != nil {
		fmt.Fprintf(os.Stderr, "uishots failed: resolve cwd: %v\n", err)
		os.Exit(1)
	}
	repoRoot, err := findRepoRoot(cwd)
	if err != nil {
		fmt.Fprintf(os.Stderr, "uishots failed: %v\n", err)
		os.Exit(1)
	}

	if strings.TrimSpace(*readmeOut) != "" {
		rawReadme := *readmeOut
		if !filepath.IsAbs(rawReadme) {
			rawReadme = filepath.Join(cwd, rawReadme)
		}
		validatedReadme, err := validateReadmeOutDir(repoRoot, rawReadme)
		if err != nil {
			fmt.Fprintf(os.Stderr, "uishots failed: %v\n", err)
			os.Exit(1)
		}
		if err := exportReadmeShots(validatedReadme); err != nil {
			fmt.Fprintf(os.Stderr, "uishots failed: %v\n", err)
			os.Exit(1)
		}
		return
	}

	rawOut := *outDir
	if rawOut != "" && !filepath.IsAbs(rawOut) {
		rawOut = filepath.Join(cwd, rawOut)
	}
	validatedOut, err := validateCLIOutDir(repoRoot, rawOut)
	if err != nil {
		fmt.Fprintf(os.Stderr, "uishots failed: %v\n", err)
		os.Exit(1)
	}

	if err := runUIShots(validatedOut); err != nil {
		fmt.Fprintf(os.Stderr, "uishots failed: %v\n", err)
		os.Exit(1)
	}
}

func findRepoRoot(startDir string) (string, error) {
	dir, err := filepath.Abs(startDir)
	if err != nil {
		return "", err
	}
	for {
		if fi, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil && !fi.IsDir() {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("could not locate repository root (go.mod) from %s", startDir)
		}
		dir = parent
	}
}

func strictSubpath(base, target string) (string, bool) {
	rel, err := filepath.Rel(base, target)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", false
	}
	return rel, true
}

func sameCleanPath(a, b string) bool {
	ca, cb := filepath.Clean(a), filepath.Clean(b)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(ca, cb)
	}
	return ca == cb
}

func checkComponentSafeDir(pathAbs, expectedReal string) error {
	fi, err := os.Lstat(pathAbs)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("output path %q must not be or traverse a symlink", pathAbs)
	}
	if !fi.IsDir() {
		return fmt.Errorf("output path %q is not a directory", pathAbs)
	}
	actualReal, err := filepath.EvalSymlinks(pathAbs)
	if err != nil {
		return fmt.Errorf("resolve output path %q: %w", pathAbs, err)
	}
	if !sameCleanPath(actualReal, expectedReal) {
		return fmt.Errorf("output path %q resolves through a symlink or junction", pathAbs)
	}
	return nil
}

// validateCLIOutDir enforces engineering.md §5: the CLI -out target must resolve
// strictly inside <repo>/artifacts/<category>/ and must not be or traverse a symlink.
func validateCLIOutDir(repoRoot, outDir string) (string, error) {
	if strings.TrimSpace(outDir) == "" {
		return "", errors.New("output directory must not be empty")
	}
	repoAbs, err := filepath.Abs(repoRoot)
	if err != nil {
		return "", err
	}
	repoReal, err := filepath.EvalSymlinks(repoAbs)
	if err != nil {
		return "", fmt.Errorf("resolve repository root: %w", err)
	}

	candAbs := outDir
	if !filepath.IsAbs(candAbs) {
		candAbs = filepath.Join(repoAbs, candAbs)
	}
	candAbs = filepath.Clean(candAbs)

	artifactsAbs := filepath.Join(repoAbs, "artifacts")
	artifactsReal := filepath.Join(repoReal, "artifacts")

	rel, ok := strictSubpath(artifactsAbs, candAbs)
	if !ok {
		rel, ok = strictSubpath(artifactsReal, candAbs)
	}
	if !ok {
		return "", fmt.Errorf("output directory %q must be a subdirectory inside %s", outDir, artifactsAbs)
	}

	if err := checkComponentSafeDir(artifactsAbs, artifactsReal); err != nil {
		return "", err
	}
	curAbs := artifactsAbs
	curReal := artifactsReal
	for _, seg := range strings.Split(rel, string(filepath.Separator)) {
		if seg == "" || seg == "." {
			continue
		}
		curAbs = filepath.Join(curAbs, seg)
		curReal = filepath.Join(curReal, seg)
		if err := checkComponentSafeDir(curAbs, curReal); err != nil {
			return "", err
		}
	}
	return filepath.Join(artifactsAbs, rel), nil
}

func isGeneratedShotFile(name string) bool {
	lower := strings.ToLower(name)
	return lower == "assertions.json" || strings.HasSuffix(lower, ".png")
}

// prepareCleanOutDir rejects symlinks/junctions at outDir and deletes only known
// generated output files (*.png and assertions.json), preserving all other files.
func prepareCleanOutDir(outDir string) error {
	if strings.TrimSpace(outDir) == "" {
		return errors.New("output directory must not be empty")
	}
	absOut, err := filepath.Abs(outDir)
	if err != nil {
		return err
	}
	if fi, err := os.Lstat(absOut); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("output directory %q must not be a symlink", outDir)
		}
		if !fi.IsDir() {
			return fmt.Errorf("output path %q is not a directory", outDir)
		}
		parentReal, pErr := filepath.EvalSymlinks(filepath.Dir(absOut))
		selfReal, sErr := filepath.EvalSymlinks(absOut)
		if pErr == nil && sErr == nil && !sameCleanPath(selfReal, filepath.Join(parentReal, filepath.Base(absOut))) {
			return fmt.Errorf("output directory %q must not be a symlink or junction", outDir)
		}
	} else if !os.IsNotExist(err) {
		return err
	}

	if err := os.MkdirAll(absOut, 0o755); err != nil {
		return err
	}
	entries, err := os.ReadDir(absOut)
	if err != nil {
		return err
	}
	for _, ent := range entries {
		if !ent.Type().IsRegular() || !isGeneratedShotFile(ent.Name()) {
			continue
		}
		if err := os.Remove(filepath.Join(absOut, ent.Name())); err != nil {
			return err
		}
	}
	return nil
}

type uiShotsOptions struct {
	// pngScenes restricts PNG rasterization and encoding to the named scenes
	// when non-nil; nil encodes PNGs for every scene (CLI default).
	pngScenes map[string]bool
}

func runUIShots(outDir string) error {
	return runUIShotsWithOptions(outDir, uiShotsOptions{})
}

func runUIShotsWithOptions(outDir string, opts uiShotsOptions) error {
	defer ui.UseAccent("blue")

	if err := prepareCleanOutDir(outDir); err != nil {
		return err
	}
	return runParallelWorkersAndWriteReport(outDir, opts)
}

// validateReadmeOutDir ensures -readme-out resolves strictly to <repo>/docs/assets
// (or a subdirectory inside it) without traversing any symlink or junction.
func validateReadmeOutDir(repoRoot, outDir string) (string, error) {
	if strings.TrimSpace(outDir) == "" {
		return "", errors.New("readme output directory must not be empty")
	}
	repoAbs, err := filepath.Abs(repoRoot)
	if err != nil {
		return "", err
	}
	repoReal, err := filepath.EvalSymlinks(repoAbs)
	if err != nil {
		return "", fmt.Errorf("resolve repository root: %w", err)
	}
	candAbs := outDir
	if !filepath.IsAbs(candAbs) {
		candAbs = filepath.Join(repoAbs, candAbs)
	}
	candAbs = filepath.Clean(candAbs)

	docsAbs := filepath.Join(repoAbs, "docs")
	docsReal := filepath.Join(repoReal, "docs")
	assetsAbs := filepath.Join(docsAbs, "assets")
	assetsReal := filepath.Join(docsReal, "assets")

	if err := checkComponentSafeDir(docsAbs, docsReal); err != nil {
		return "", err
	}
	if err := checkComponentSafeDir(assetsAbs, assetsReal); err != nil {
		return "", err
	}
	if sameCleanPath(candAbs, assetsAbs) || sameCleanPath(candAbs, assetsReal) {
		return assetsAbs, nil
	}
	rel, ok := strictSubpath(assetsAbs, candAbs)
	if !ok {
		rel, ok = strictSubpath(assetsReal, candAbs)
	}
	if !ok {
		return "", fmt.Errorf("readme output directory %q must be %s or a subdirectory inside it", outDir, assetsAbs)
	}
	curAbs := assetsAbs
	curReal := assetsReal
	for _, seg := range strings.Split(rel, string(filepath.Separator)) {
		if seg == "" || seg == "." {
			continue
		}
		curAbs = filepath.Join(curAbs, seg)
		curReal = filepath.Join(curReal, seg)
		if err := checkComponentSafeDir(curAbs, curReal); err != nil {
			return "", err
		}
	}
	return filepath.Join(assetsAbs, rel), nil
}

// exportReadmeShots renders the curated deterministic synthetic scenes into outDir
// with BestCompression PNG encoding for documentation embeds.
func exportReadmeShots(outDir string) error {
	defer ui.UseAccent("blue")
	ui.UseAccent("blue")
	_ = ui.TraceTheme()
	if _, err := getFixtureMediaBlobs(); err != nil {
		return err
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return err
	}

	env, err := seedFixtures()
	if err != nil {
		return err
	}
	defer env.close()

	app := ui.NewApp(env.backend, player.NewNullAudioSink())
	defer app.Close()
	env.seedRecentAndLive(app)

	st := newSceneTester(app, 1280, shotHeight)
	allScenes := buildAllScenes(env, app, st.clickAt1280)
	byName := make(map[string]sceneSpec, len(allScenes))
	for _, sc := range allScenes {
		byName[sc.Name] = sc
	}

	enc := png.Encoder{CompressionLevel: png.BestCompression}
	var buf bytes.Buffer
	for _, spec := range curatedReadmeShots {
		sc, ok := byName[spec.Scene]
		if !ok {
			return fmt.Errorf("curated README scene %q not found", spec.Scene)
		}
		resetWorkerAppState(env, app)
		sc.Setup()
		st.render(spec.Width, spec.Height, sc.TitleBar)
		assertion, img := evaluateSceneCore(st.tt, sc, spec.Width, spec.Height, spec.FileName, true, false, nil)
		if sc.Teardown != nil {
			sc.Teardown()
		}
		if !assertion.Passed {
			return fmt.Errorf("curated README scene %q failed assertions: %+v", spec.Scene, assertion)
		}
		buf.Reset()
		if err := enc.Encode(&buf, img); err != nil {
			return fmt.Errorf("encode %s: %w", spec.FileName, err)
		}
		if err := storage.WriteFileAtomic(filepath.Join(outDir, spec.FileName), buf.Bytes(), 0o644); err != nil {
			return fmt.Errorf("write %s: %w", spec.FileName, err)
		}
	}
	return nil
}
