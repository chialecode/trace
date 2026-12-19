package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"trace.invalid/trace/internal/appdirs"
	"trace.invalid/trace/internal/companion"
	"trace.invalid/trace/tools/internal/build"
)

// mobileBuildSummary is the sanitized structured build receipt emitted by
// `go run ./tools/package -mobile` (contains zero local absolute paths).
type mobileBuildSummary struct {
	Channel     string   `json:"channel"`
	PackageName string   `json:"packageName"`
	Version     string   `json:"version"`
	VersionCode int64    `json:"versionCode"`
	MinSDK      int      `json:"minSdk,omitempty"`
	ABIs        []string `json:"abis"`
	SizeBytes   int64    `json:"sizeBytes"`
	SHA256      string   `json:"sha256"`
	CertSHA256  string   `json:"certSha256"`
	FileName    string   `json:"fileName"`
	OutputDir   string   `json:"outputDir"`
	Staged      bool     `json:"staged"`
}

type mobileBuildOptions struct {
	Root            string
	Now             time.Time
	ABI             string
	Stage           bool
	StageDir        string // optional test override; when empty uses installed DataDir/mobile-updates
	RunAndroidBuild func(mobileDir, outAbs, platform, ldflags string) (string, error)
	GenerateNotices func(root, outPath string) error
	Output          io.Writer
}

// buildMobile builds the Android APK for cmd/trace-mobile into
// dist/trace-mobile/stable/, verifies it with pure-Go companion.InspectAPK,
// optionally stages it into the local DataDir/mobile-updates/, and prints a structured summary.
func buildMobile(now time.Time, abiFlag string, stage bool) error {
	root, err := os.Getwd()
	if err != nil {
		return err
	}
	_, err = buildMobileWith(mobileBuildOptions{
		Root:   root,
		Now:    now,
		ABI:    abiFlag,
		Stage:  stage,
		Output: os.Stdout,
	})
	return err
}

func buildMobileWith(opt mobileBuildOptions) (mobileBuildSummary, error) {
	outW := opt.Output
	if outW == nil {
		outW = io.Discard
	}
	if opt.Now.IsZero() {
		opt.Now = time.Now()
	}
	if opt.RunAndroidBuild == nil {
		opt.RunAndroidBuild = func(mobileDir, outAbs, platform, ldflags string) (string, error) {
			return build.MygoBuildAndroid(mobileDir, outAbs, platform, ldflags, nil)
		}
	}
	if opt.GenerateNotices == nil {
		opt.GenerateNotices = build.MobileThirdPartyNotices
	}

	platformArg, wantABI, err := build.NormalizeMobileABI(opt.ABI)
	if err != nil {
		return mobileBuildSummary{}, err
	}

	info, _, err := packageInfo(opt.Root, opt.Now)
	if err != nil {
		return mobileBuildSummary{}, err
	}
	id, err := build.MobileIdentityOf(build.ChannelStable)
	if err != nil {
		return mobileBuildSummary{}, err
	}
	versionCode, err := build.MobileVersionCode(info.Version)
	if err != nil {
		return mobileBuildSummary{}, err
	}

	mobileDir := filepath.Join(opt.Root, "cmd", "trace-mobile")
	mobileCfgPath := filepath.Join(mobileDir, "mygo.json")
	mobileBase, err := os.ReadFile(mobileCfgPath)
	if err != nil {
		return mobileBuildSummary{}, fmt.Errorf("read cmd/trace-mobile/mygo.json: %w", err)
	}

	distRoot := filepath.Join(opt.Root, "dist")
	if err := os.MkdirAll(distRoot, 0o755); err != nil {
		return mobileBuildSummary{}, err
	}
	staging, err := os.MkdirTemp(distRoot, ".staging-mobile-"+opt.Now.UTC().Format("20060102-150405")+"-")
	if err != nil {
		return mobileBuildSummary{}, fmt.Errorf("create mobile staging dir: %w", err)
	}
	defer os.RemoveAll(staging)
	stagingAbs, err := filepath.Abs(staging)
	if err != nil {
		return mobileBuildSummary{}, err
	}

	stagedNotices := filepath.Join(stagingAbs, "THIRD-PARTY-NOTICES.txt")
	if err := opt.GenerateNotices(opt.Root, stagedNotices); err != nil {
		return mobileBuildSummary{}, fmt.Errorf("generate mobile THIRD-PARTY-NOTICES.txt: %w", err)
	}
	relNotices, err := filepath.Rel(mobileDir, stagedNotices)
	if err != nil {
		return mobileBuildSummary{}, err
	}

	cfg, err := build.MobileChannelConfig(
		mobileBase,
		build.ChannelStable,
		info.Version,
		versionCode,
		stagingAbs,
		[]string{"../../LICENSE", filepath.ToSlash(relNotices)},
	)
	if err != nil {
		return mobileBuildSummary{}, err
	}

	ldflags := build.MobileLDFlags(info.Version)
	fmt.Fprintf(outW, "==> [package -mobile] building %s %s (versionCode=%d, platform=%s, commit=%s)...\n",
		id.DisplayName, info.Version, versionCode, platformArg, info.Commit)

	err = build.WithConfig(mobileCfgPath, cfg, func() error {
		outText, bErr := opt.RunAndroidBuild(mobileDir, stagingAbs, platformArg, ldflags)
		if outText != "" {
			fmt.Fprint(outW, outText)
		}
		return bErr
	})
	if err != nil {
		return mobileBuildSummary{}, err
	}

	apkName := id.Slug + "-" + info.Version + ".apk"
	builtAPK := filepath.Join(stagingAbs, "android", apkName)
	st, err := os.Stat(builtAPK)
	if err != nil || st.Size() == 0 {
		return mobileBuildSummary{}, fmt.Errorf("missing or empty built APK %s: %v", apkName, err)
	}

	// Verify the freshly built APK using the exact same pure-Go inspector the desktop server runs.
	meta, err := companion.InspectAPK(builtAPK)
	if err != nil {
		return mobileBuildSummary{}, fmt.Errorf("APK inspection failed for %s: %w", apkName, err)
	}
	if meta.PackageName != id.PackageName {
		return mobileBuildSummary{}, fmt.Errorf("built APK packageName %q != expected %q", meta.PackageName, id.PackageName)
	}
	if meta.VersionCode != int64(versionCode) {
		return mobileBuildSummary{}, fmt.Errorf("built APK versionCode %d != expected %d", meta.VersionCode, versionCode)
	}
	if meta.VersionName != info.Version {
		return mobileBuildSummary{}, fmt.Errorf("built APK versionName %q != expected %q", meta.VersionName, info.Version)
	}
	if wantABI != "" && !slices.Contains(meta.ABIs, wantABI) {
		return mobileBuildSummary{}, fmt.Errorf("built APK ABIs %v missing requested %q", meta.ABIs, wantABI)
	}

	bundleDir := filepath.Join(stagingAbs, "bundle")
	if err := os.MkdirAll(bundleDir, 0o755); err != nil {
		return mobileBuildSummary{}, err
	}
	if err := build.CopyFile(builtAPK, filepath.Join(bundleDir, apkName)); err != nil {
		return mobileBuildSummary{}, fmt.Errorf("stage %s: %w", apkName, err)
	}
	if err := build.CopyFile(filepath.Join(opt.Root, "LICENSE"), filepath.Join(bundleDir, "LICENSE")); err != nil {
		return mobileBuildSummary{}, fmt.Errorf("stage LICENSE: %w", err)
	}
	if err := build.CopyFile(stagedNotices, filepath.Join(bundleDir, "THIRD-PARTY-NOTICES.txt")); err != nil {
		return mobileBuildSummary{}, fmt.Errorf("stage THIRD-PARTY-NOTICES.txt: %w", err)
	}
	versionTxt := build.MobileVersionFile(info, versionCode, meta.PackageName, meta.ABIs, meta.CertSHA256)
	versionTxt += "apk_sha256=" + meta.SHA256 + "\n"
	if err := os.WriteFile(filepath.Join(bundleDir, "VERSION.txt"), []byte(versionTxt), 0o644); err != nil {
		return mobileBuildSummary{}, err
	}

	files := []string{apkName, "LICENSE", "THIRD-PARTY-NOTICES.txt", "VERSION.txt"}
	sums, err := build.WriteSums(bundleDir, "SHA256SUMS.txt", files)
	if err != nil {
		return mobileBuildSummary{}, err
	}

	destRel := filepath.ToSlash(filepath.Join("dist", "trace-mobile", build.ChannelStable))
	destDir := filepath.Join(opt.Root, "dist", "trace-mobile", build.ChannelStable)
	if err := build.PublishBundle(bundleDir, destDir, append(files, "SHA256SUMS.txt"), true); err != nil {
		return mobileBuildSummary{}, err
	}
	fmt.Fprintf(outW, "==> [package -mobile] staged and verified into %s:\n%s", destRel, sums)

	staged := false
	if opt.Stage {
		stageDir := strings.TrimSpace(opt.StageDir)
		if stageDir == "" {
			dataDir, dErr := resolveMobileUpdatesDir()
			if dErr != nil {
				return mobileBuildSummary{}, dErr
			}
			stageDir = dataDir
		}
		if err := stageMobileAPKToDir(filepath.Join(destDir, apkName), stageDir, id.Slug, meta); err != nil {
			return mobileBuildSummary{}, fmt.Errorf("stage mobile APK: %w", err)
		}
		staged = true
		fmt.Fprintf(outW, "==> [package -mobile] synced APK to mobile-updates directory\n")
	}

	summary := mobileBuildSummary{
		Channel:     build.ChannelStable,
		PackageName: meta.PackageName,
		Version:     meta.VersionName,
		VersionCode: meta.VersionCode,
		MinSDK:      meta.MinSDK,
		ABIs:        meta.ABIs,
		SizeBytes:   meta.SizeBytes,
		SHA256:      meta.SHA256,
		CertSHA256:  meta.CertSHA256,
		FileName:    apkName,
		OutputDir:   destRel,
		Staged:      staged,
	}
	if rawSummary, mErr := json.MarshalIndent(summary, "", "  "); mErr == nil {
		fmt.Fprintf(outW, "==> [package -mobile] summary:\n%s\n", rawSummary)
	}
	return summary, nil
}

// resolveMobileUpdatesDir resolves the stable DataDir/mobile-updates/
// directory for the installed TRACE application.
func resolveMobileUpdatesDir() (string, error) {
	loc, err := appdirs.ResolveWithOptions(appdirs.Options{
		Channel:   build.ChannelStable,
		ForceMode: "installed",
	})
	if err != nil {
		return "", fmt.Errorf("resolve appdirs: %w", err)
	}
	if loc.Channel != build.ChannelStable || loc.AppName != "trace" {
		return "", errors.New("refusing to stage mobile APK outside stable channel directory")
	}
	if os.Getenv("TRACE_DATA_DIR") != "" {
		return "", errors.New("refusing to stage into a custom data directory")
	}
	if pending, err := appdirs.LegacyDataPending(filepath.Dir(loc.DataDir)); err != nil {
		return "", err
	} else if pending {
		return "", errors.New("run tools/package -install to import TRACE Dev first")
	}
	return filepath.Join(loc.DataDir, companion.MobileUpdatesRelDir), nil
}

func stageMobileAPKToDir(srcAPK, destDir, slug string, meta companion.APKMetadata) error {
	if err := os.MkdirAll(destDir, 0o700); err != nil {
		return err
	}
	if dinfo, err := os.Lstat(destDir); err != nil || !dinfo.IsDir() || dinfo.Mode()&os.ModeSymlink != 0 {
		return errors.New("invalid mobile-updates staging directory")
	}
	short := meta.SHA256
	if len(short) > 8 {
		short = short[:8]
	}
	targetName := fmt.Sprintf("%s-%s-%d-%s.apk", slug, sanitizeMobileFilenamePart(meta.VersionName), meta.VersionCode, short)
	targetPath := filepath.Join(destDir, targetName)

	var rnd [8]byte
	_, _ = rand.Read(rnd[:])
	tmpPath := filepath.Join(destDir, ".stage-"+hex.EncodeToString(rnd[:])+".tmp")
	if err := build.CopyFile(srcAPK, tmpPath); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, targetPath); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	// Prune older staged APKs so mobile-updates/ holds only the newest package.
	if entries, err := os.ReadDir(destDir); err == nil {
		for _, ent := range entries {
			name := ent.Name()
			if name == targetName || ent.IsDir() {
				continue
			}
			if strings.EqualFold(filepath.Ext(name), ".apk") || strings.HasPrefix(name, ".stage-") {
				_ = os.Remove(filepath.Join(destDir, name))
			}
		}
	}
	return nil
}

func sanitizeMobileFilenamePart(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == '-' || c == '_' {
			b.WriteByte(c)
		}
	}
	out := strings.Trim(b.String(), ".-_")
	if out == "" {
		return "unknown"
	}
	return out
}
