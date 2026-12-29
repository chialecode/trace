// Command package builds TRACE for the current user. -install also
// imports legacy data on first use and launches the installed application.
// tools/release separately produces signed update archives for publication.
package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"trace.invalid/trace/internal/appdirs"
	"trace.invalid/trace/internal/update"
	"trace.invalid/trace/tools/internal/build"
)

func main() {
	appdirs.LowerCurrentProcessPriority()
	install := flag.Bool("install", false, "after building, install the package on this machine (before handing over for the person's checks)")
	installOnly := flag.Bool("install-only", false, "install the package already in dist/trace-local without building")
	server := flag.Bool("server", false, "build the trace-server packages for linux/amd64 and linux/arm64 into dist/trace-server")
	mobile := flag.Bool("mobile", false, "build the Android mobile APK into dist/trace-mobile/stable")
	abi := flag.String("abi", "all", "Android ABI target for -mobile: all, arm64, amd64, or arm")
	stage := flag.Bool("stage", true, "with -mobile, copy the verified APK into TRACE mobile-updates/")
	flag.BoolVar(stage, "stage-dev", true, "deprecated alias of -stage")
	mobileAuto := flag.Bool("mobile-auto", true, "with -install, also rebuild and stage the Android APK when mobile sources changed since the hosted APK (failures only warn); -mobile-auto=false to skip")
	flag.Parse()

	started := time.Now()
	if *mobile {
		if *server || *install || *installOnly {
			fmt.Fprintln(os.Stderr, "package: -mobile cannot be combined with -server, -install, or -install-only")
			os.Exit(2)
		}
		if err := buildMobile(started, *abi, *stage); err != nil {
			fmt.Fprintf(os.Stderr, "package -mobile failed: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("package (mobile) built in %s\n", time.Since(started).Round(time.Millisecond))
		return
	}
	if *server {
		if *install || *installOnly {
			fmt.Fprintln(os.Stderr, "package: -server cannot be combined with -install")
			os.Exit(2)
		}
		if err := buildServer(started); err != nil {
			fmt.Fprintf(os.Stderr, "package -server failed: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("package (server) built in %s\n", time.Since(started).Round(time.Millisecond))
		return
	}
	if !*installOnly {
		if err := buildDesktop(started); err != nil {
			fmt.Fprintf(os.Stderr, "package failed: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("package (stable) built in %s\n", time.Since(started).Round(time.Millisecond))
	}
	if !*install && !*installOnly {
		fmt.Println("==> [install] not asked (-install): TRACE on this machine is left as it is")
		return
	}
	if err := installDesktop(filepath.Join("dist", "trace-local"), *install && *mobileAuto, *abi); err != nil {
		fmt.Fprintf(os.Stderr, "install failed: %v\n", err)
		os.Exit(1)
	}
}

// packageInfo is the version of a local build made now, from mygo.json
// and the tags this clone knows.
func packageInfo(root string, now time.Time) (build.Info, []byte, error) {
	base, err := os.ReadFile(filepath.Join(root, "mygo.json"))
	if err != nil {
		return build.Info{}, nil, fmt.Errorf("read mygo.json (run from the repository root): %w", err)
	}
	cfgVersion, err := build.ConfigVersion(base)
	if err != nil {
		return build.Info{}, nil, err
	}
	line, err := build.VersionLine(cfgVersion)
	if err != nil {
		return build.Info{}, nil, err
	}
	// Local builds use the tags this clone knows; `git fetch --tags`
	// brings in new releases. Nothing here asks GitHub.
	tags, err := build.LocalTags(root)
	if err != nil {
		return build.Info{}, nil, err
	}
	version := build.StableVersion(cfgVersion, line, tags)
	commit, dirty, err := build.HeadInfo(root)
	if err != nil {
		return build.Info{}, nil, err
	}
	if dirty {
		commit += "-dirty"
	}
	return build.Info{
		Version:   version,
		Channel:   build.ChannelStable,
		Commit:    commit,
		BuildTime: now.UTC().Format(time.RFC3339),
	}, base, nil
}

// buildDesktop builds the stable package with its version and
// replaces the registered files of dist/trace-local/.
func buildDesktop(now time.Time) error {
	root, err := os.Getwd()
	if err != nil {
		return err
	}
	info, base, err := packageInfo(root, now)
	if err != nil {
		return err
	}
	binding, err := build.ComputeSourceFingerprint(root)
	if err != nil {
		return err
	}
	if err := os.MkdirAll("dist", 0o755); err != nil {
		return err
	}
	staging, err := os.MkdirTemp("dist", ".staging-"+now.UTC().Format("20060102-150405")+"-")
	if err != nil {
		return fmt.Errorf("create staging dir: %w", err)
	}
	defer os.RemoveAll(staging)
	stagingAbs, err := filepath.Abs(staging)
	if err != nil {
		return err
	}

	stagedNotices := filepath.Join(stagingAbs, "THIRD-PARTY-NOTICES.txt")
	if err := build.ThirdPartyNotices(root, stagedNotices); err != nil {
		return fmt.Errorf("generate THIRD-PARTY-NOTICES.txt: %w", err)
	}
	relNotices, err := filepath.Rel(root, stagedNotices)
	if err != nil {
		return err
	}
	updates, err := build.ConfigUpdates(base)
	if err != nil {
		return err
	}
	if err := update.VerifyReleaseKeyParity(updates.PublicKey); err != nil {
		return err
	}
	published := updates
	if updates.Feed() == "" {
		published = nil
	}
	cfg, err := build.ChannelConfigWithResources(base, build.ChannelStable, info.Version, "dist", published, []string{"LICENSE", filepath.ToSlash(relNotices)})
	if err != nil {
		return err
	}

	fmt.Printf("==> [package] building TRACE %s (%s)...\n", info.Version, info.Commit)
	err = build.WithConfig("mygo.json", cfg, func() error {
		out, err := build.MygoBuild(root, stagingAbs, build.LDFlags(info, updates.Feed(), updates.PublicKey), []string{"MYGO_UPDATER_PRIVATE_KEY="})
		fmt.Print(out)
		return err
	})
	if err != nil {
		return err
	}

	builtDir := filepath.Join(staging, "windows-amd64")
	setup := build.SetupName(build.ChannelStable, info.Version)
	for _, name := range []string{exeName, setup, "LICENSE", "THIRD-PARTY-NOTICES.txt"} {
		st, err := os.Stat(filepath.Join(builtDir, name))
		if err != nil || st.Size() == 0 {
			return fmt.Errorf("missing or empty artifact %s: %v", name, err)
		}
	}
	peRep, err := build.AuditPEImports(filepath.Join(builtDir, exeName))
	if err != nil {
		return fmt.Errorf("PE import audit failed for TRACE.exe: %w", err)
	}
	fmt.Printf("==> [package] PE import audit passed for TRACE.exe (imports=%v, delayImports=%v)\n", peRep.Imports, peRep.DelayImports)
	versionFile := build.VersionFile(info) + fmt.Sprintf("head=%s\nfingerprint=%s\ndirty=%t\n", binding.GitHeadSHA, binding.SourceFingerprint, binding.Dirty)
	if err := os.WriteFile(filepath.Join(builtDir, "VERSION.txt"), []byte(versionFile), 0o644); err != nil {
		return err
	}
	files := []string{exeName, setup, "LICENSE", "THIRD-PARTY-NOTICES.txt", "VERSION.txt"}
	sums, err := build.WriteSums(builtDir, "SHA256SUMS.txt", files)
	if err != nil {
		return err
	}
	dest := filepath.Join("dist", "trace-local")
	if err := build.PublishBundle(builtDir, dest, append(files, "SHA256SUMS.txt"), true); err != nil {
		return err
	}
	fmt.Printf("==> [package] staged and verified into %s:\n%s", dest, sums)
	return nil
}

// installDesktop installs the package of dist/trace-local on this machine and
// writes artifacts/package/install.json.
func installDesktop(dir string, mobileAuto bool, abi string) error {
	resultPath := filepath.FromSlash(installResultTo)
	at := time.Now().UTC().Format(time.RFC3339)
	var binding build.SourceBinding
	skip := func(reason, guidance, version string) error {
		fmt.Println("==> [install] " + appdirs.SanitizeTerminalLine(guidance))
		return writeInstallResult(resultPath, installResult{
			Identity:          appIdentity,
			Skipped:           true,
			Reason:            nullableString(reason),
			Guidance:          nullableString(guidance),
			NewVersion:        nullableString(version),
			GitHeadSHA:        nullableString(binding.GitHeadSHA),
			SourceFingerprint: nullableString(binding.SourceFingerprint),
			Dirty:             binding.Dirty,
			At:                at,
		})
	}
	invalid := func(err error) error {
		res := installResult{
			Identity:          appIdentity,
			Reason:            "package_invalid",
			Error:             nullableString(err.Error()),
			GitHeadSHA:        nullableString(binding.GitHeadSHA),
			SourceFingerprint: nullableString(binding.SourceFingerprint),
			Dirty:             binding.Dirty,
			At:                at,
		}
		if werr := writeInstallResult(resultPath, res); werr != nil {
			return errors.Join(err, werr)
		}
		return err
	}
	if reason, guidance := skipReason(os.Getenv); reason != "" {
		return skip(reason, guidance, "")
	}
	raw, err := os.ReadFile(filepath.Join(dir, "VERSION.txt"))
	if err != nil {
		return invalid(fmt.Errorf("no package in %s: %w", dir, err))
	}
	fields := build.ParseVersionFile(string(raw))
	version := fields["version"]
	if fields["channel"] != build.ChannelStable || version == "" {
		return invalid(fmt.Errorf("%s/VERSION.txt is not a stable package", dir))
	}
	names, err := build.VerifySums(dir, "SHA256SUMS.txt")
	if err != nil {
		return invalid(fmt.Errorf("package in %s does not match SHA256SUMS.txt: %w", dir, err))
	}
	setupName := build.SetupName(build.ChannelStable, version)
	if !slices.Contains(names, setupName) || !slices.Contains(names, "VERSION.txt") || !slices.Contains(names, exeName) {
		return invalid(errors.New("package manifest is incomplete"))
	}
	binding = build.SourceBinding{GitHeadSHA: fields["head"], SourceFingerprint: fields["fingerprint"], Dirty: fields["dirty"] == "true"}
	setup, err := filepath.Abs(filepath.Join(dir, setupName))
	if err != nil {
		return invalid(err)
	}
	reg, procs, run, err := platformInstaller()
	if err != nil {
		return skip("unsupported_platform", err.Error()+"，跳过", version)
	}
	d := &desktopInstaller{
		LocalAppData: os.Getenv("LOCALAPPDATA"),
		Setup:        setup, Version: version, Registry: reg, Procs: procs, RunSetup: run,
		Now: time.Now, Sleep: time.Sleep, Timeout: quitTimeout, WindowWait: windowWait, WindowPoll: windowPoll,
		SourceBinding: binding,
		Logf:          func(format string, args ...any) { fmt.Printf(format+"\n", args...) },
	}
	res, runErr := d.Run()
	if err := writeInstallResult(resultPath, res); err != nil {
		return err
	}
	switch {
	case runErr != nil:
		return runErr
	case res.Skipped:
		fmt.Println("==> [install] " + string(res.Guidance))
	default:
		how := "已在托盘打开"
		if res.InJob {
			how += "；它仍在运行这个命令的作业对象里，命令结束后可能被一起结束，请从开始菜单打开一次"
		}
		from := strings.TrimSpace(string(res.OldVersion))
		if res.FirstInstall {
			from = "首次安装"
		}
		fmt.Printf("==> [install] %s %s → %s，%s（%d ms）\n", displayName, from, res.NewVersion, how, res.ElapsedMs)
		if mobileAuto {
			autoStageMobile(time.Now(), abi, os.Stdout)
		}
	}
	return nil
}
