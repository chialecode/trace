package main

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"trace.invalid/trace/internal/appdirs"
	"trace.invalid/trace/tools/internal/build"
)

// mobileSourcePaths are the repository paths whose changes require a new dev
// Android APK (the mobile app, the shared companion protocol/client, and the
// module graph).
var mobileSourcePaths = []string{
	"cmd/trace-mobile",
	"internal/companionapi",
	"internal/companionclient",
	"go.mod",
	"go.sum",
}

// mobileAutoDeps lets tests replace the environment probes and the build.
type mobileAutoDeps struct {
	Root       string
	StageDir   func() (string, error)
	Git        func(root string, args ...string) (string, int, error)
	BuildStage func(abi string) error
}

// autoStageDevMobile runs after a successful `-install`: when mobile sources
// changed since the APK currently hosted in the dev DataDir/mobile-updates/
// (or nothing is hosted yet), it rebuilds the dev APK and stages it there so
// paired dev phones see the update. Any failure only warns; the desktop
// install has already succeeded and is never rolled back.
func autoStageDevMobile(now time.Time, abi string, out io.Writer) {
	root, err := os.Getwd()
	if err != nil {
		fmt.Fprintf(out, "==> [mobile-auto] skipped: %v\n", err)
		return
	}
	runAutoStageDevMobile(mobileAutoDeps{
		Root:     root,
		StageDir: resolveDevMobileUpdatesDir,
		Git:      runGit,
		BuildStage: func(abi string) error {
			_, err := buildMobileWith(mobileBuildOptions{
				Root:     root,
				Now:      now,
				ABI:      abi,
				StageDev: true,
				Output:   out,
			})
			return err
		},
	}, abi, out)
}

func runAutoStageDevMobile(deps mobileAutoDeps, abi string, out io.Writer) {
	need, why := devMobileNeedsRebuild(deps, abi)
	if !need {
		fmt.Fprintf(out, "==> [mobile-auto] dev APK is up to date (%s); not rebuilding\n", why)
		return
	}
	fmt.Fprintf(out, "==> [mobile-auto] %s: building and staging the dev Android APK...\n", why)
	if err := deps.BuildStage(abi); err != nil {
		fmt.Fprintf(out, "==> [mobile-auto] WARNING: dev APK was not rebuilt (desktop install is unaffected): %v\n", err)
		fmt.Fprintln(out, "==> [mobile-auto] check the Android toolchain (`go tool mygo doctor`) and rerun `go run ./tools/package -mobile`")
		return
	}
	fmt.Fprintln(out, "==> [mobile-auto] dev APK staged into the dev mobile-updates directory (stable untouched)")
}

// devMobileNeedsRebuild decides whether the hosted dev APK is stale.
func devMobileNeedsRebuild(deps mobileAutoDeps, abi string) (bool, string) {
	stageDir, err := deps.StageDir()
	if err != nil {
		return false, "dev mobile-updates directory unavailable: " + err.Error()
	}
	version := readMobileVersion(filepath.Join(deps.Root, "dist", "trace-mobile", build.ChannelDev, "VERSION.txt"))
	if !hostedAPKMatches(stageDir, version["apk_sha256"]) {
		return true, "hosted APK does not match this build"
	}
	_, want, err := build.NormalizeMobileABI(abi)
	if err != nil {
		return true, err.Error()
	}
	required := []string{want}
	if want == "" {
		required = []string{"arm64-v8a", "armeabi-v7a", "x86_64"}
	}
	abis := strings.Split(version["abis"], ",")
	for _, arch := range required {
		if !slices.Contains(abis, arch) {
			return true, "hosted APK lacks requested ABI"
		}
	}
	staged := version["commit"]
	if staged == "" || strings.HasSuffix(staged, "-dirty") {
		return true, "hosted dev APK has no clean source commit on record"
	}
	if st, code, err := deps.Git(deps.Root, append([]string{"status", "--porcelain", "--"}, mobileSourcePaths...)...); err != nil || code != 0 || strings.TrimSpace(st) != "" {
		return true, "mobile sources have uncommitted changes"
	}
	_, code, err := deps.Git(deps.Root, append([]string{"diff", "--quiet", staged, "HEAD", "--"}, mobileSourcePaths...)...)
	switch {
	case err == nil && code == 0:
		return false, "no mobile source changes since " + staged
	case err == nil && code == 1:
		return true, "mobile sources changed since " + staged
	default:
		return true, "cannot compare with hosted APK commit " + staged
	}
}

// Multiple candidates make it unsafe to assume which file the server will serve.
func hostedAPKMatches(dir, expected string) bool {
	if len(expected) != 64 {
		return false
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() {
		return false
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	var apk string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".") || !strings.EqualFold(filepath.Ext(e.Name()), ".apk") {
			continue
		}
		if apk != "" || !e.Type().IsRegular() {
			return false
		}
		apk = filepath.Join(dir, e.Name())
	}
	if apk == "" {
		return false
	}
	got, err := build.SHA256File(apk)
	return err == nil && got == expected
}

func readMobileVersion(path string) map[string]string {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	version := make(map[string]string)
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if key, value, ok := strings.Cut(sc.Text(), "="); ok {
			version[key] = strings.TrimSpace(value)
		}
	}
	if sc.Err() != nil {
		return nil
	}
	return version
}

// runGit runs git in root and returns stdout and the exit code (err is set
// only when git could not run at all).
func runGit(root string, args ...string) (string, int, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = root
	cmd.Env = build.CleanGitEnv(os.Environ())
	appdirs.SetSubprocessQuiet(cmd)
	outRaw, err := cmd.Output()
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			return string(outRaw), ee.ExitCode(), nil
		}
		return "", -1, err
	}
	return string(outRaw), 0, nil
}
