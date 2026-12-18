package build

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"trace.invalid/trace/internal/appdirs"
)

// Verbatim third-party license and notice texts bundled into mobile APKs
// (provenance and SHA-256 recorded in tools/internal/build/licenses/README.md).
var (
	//go:embed licenses/apache-2.0.txt
	apache20License string

	//go:embed licenses/libyuv-bsd-3-clause.txt
	libyuvBSD3License string

	//go:embed licenses/zxing-notice.txt
	zxingNotice string
)

var gradleCoordRe = regexp.MustCompile(`(?m)\b(?:implementation|api)\(\s*"([A-Za-z0-9_.-]+:[A-Za-z0-9_.-]+):([^"]+)"\s*\)`)

type gradleCoord struct {
	GroupArtifact string
	Version       string
	Source        string
}

type mobileNativeGradleNotice struct {
	GroupArtifact string
	Version       string
	Component     string
	Upstream      string
	License       string
}

// expectedMobileNativeGradleCoords locks every third-party Gradle coordinate
// declared in cmd/trace-mobile/internal/*/kotlin/build.gradle.kts so version
// bumps or newly added Android dependencies fail MobileThirdPartyNotices until
// their license and NOTICE attributions are audited and updated here.
var expectedMobileNativeGradleCoords = []mobileNativeGradleNotice{
	{
		GroupArtifact: "androidx.camera:camera-core",
		Version:       "1.6.2",
		Component:     "AndroidX CameraX Core (includes JNI libyuv)",
		Upstream:      "https://developer.android.com/jetpack/androidx/releases/camera",
		License:       "Apache-2.0 (bundled libyuv: BSD-3-Clause)",
	},
	{
		GroupArtifact: "androidx.camera:camera-camera2",
		Version:       "1.6.2",
		Component:     "AndroidX CameraX Camera2",
		Upstream:      "https://developer.android.com/jetpack/androidx/releases/camera",
		License:       "Apache-2.0",
	},
	{
		GroupArtifact: "androidx.camera:camera-lifecycle",
		Version:       "1.6.2",
		Component:     "AndroidX CameraX Lifecycle",
		Upstream:      "https://developer.android.com/jetpack/androidx/releases/camera",
		License:       "Apache-2.0",
	},
	{
		GroupArtifact: "androidx.camera:camera-view",
		Version:       "1.6.2",
		Component:     "AndroidX CameraX View",
		Upstream:      "https://developer.android.com/jetpack/androidx/releases/camera",
		License:       "Apache-2.0",
	},
	{
		GroupArtifact: "androidx.core:core",
		Version:       "1.16.0",
		Component:     "AndroidX Core (FileProvider & PackageInfoCompat)",
		Upstream:      "https://developer.android.com/jetpack/androidx/releases/core",
		License:       "Apache-2.0",
	},
	{
		GroupArtifact: "com.google.zxing:core",
		Version:       "3.5.4",
		Component:     "ZXing Core",
		Upstream:      "https://github.com/zxing/zxing",
		License:       "Apache-2.0",
	},
}

// allowedMyGoAndroidHostCoords lists the Apache-2.0 Gradle coordinates
// declared by MyGo's Android host library (internal/mobile/android/mygo/build.gradle.kts).
var allowedMyGoAndroidHostCoords = map[string]string{
	"androidx.core:core-ktx":                           "Apache-2.0 (The Android Open Source Project)",
	"androidx.activity:activity":                       "Apache-2.0 (The Android Open Source Project)",
	"androidx.webkit:webkit":                           "Apache-2.0 (The Android Open Source Project)",
	"com.google.android.material:material":             "Apache-2.0 (The Android Open Source Project)",
	"org.jetbrains.kotlinx:kotlinx-coroutines-android": "Apache-2.0 (JetBrains s.r.o.)",
}

// MobileThirdPartyNotices writes THIRD-PARTY-NOTICES.txt for cmd/trace-mobile
// Android packages: the Go standard library, the bundled Inter 4.1 font
// (OFL-1.1), every Go module compiled into ./cmd/trace-mobile for
// android/arm64, every Android/Kotlin Gradle dependency declared in
// cmd/trace-mobile/internal/*/kotlin/build.gradle.kts and MyGo's Android host
// library, plus verbatim libyuv (BSD-3-Clause), ZXing NOTICE, and Apache-2.0
// license texts. It fails loudly if any Gradle dependency is unregistered or
// version-drifted, or if any linked Go module lacks license files.
func MobileThirdPartyNotices(root, outPath string) error {
	var b strings.Builder
	b.WriteString("TRACE Mobile Third-Party Notices\n")
	b.WriteString("================================\n\n")

	writeGoStdlibNotice(&b)

	oflPath := filepath.Join(root, "cmd", "trace-mobile", "internal", "theme", "fonts", "OFL.txt")
	ofl, err := os.ReadFile(oflPath)
	if err != nil || len(bytes.TrimSpace(ofl)) == 0 {
		return fmt.Errorf("missing license for the bundled mobile Inter font: %v", err)
	}
	b.WriteString("------------------------------------------------------------------------\n")
	b.WriteString("Component: Inter 4.1 font (cmd/trace-mobile/internal/theme/fonts/InterVariable.ttf)\n")
	b.WriteString("------------------------------------------------------------------------\n")
	b.WriteString(strings.TrimSpace(string(ofl)) + "\n\n")

	mods, mygoDir, err := mobileLinkedGoModules(root)
	if err != nil {
		return err
	}
	if err := writeGoModuleNotices(&b, mods); err != nil {
		return err
	}

	nativeCoords, err := collectMobileGradleCoords(root)
	if err != nil {
		return err
	}
	if err := validateMobileNativeGradleCoords(nativeCoords); err != nil {
		return err
	}

	var hostCoords []gradleCoord
	if mygoDir != "" {
		hostBuild := filepath.Join(mygoDir, "internal", "mobile", "android", "mygo", "build.gradle.kts")
		if raw, rErr := os.ReadFile(hostBuild); rErr == nil {
			hostCoords = parseGradleCoordinates(string(raw), "mygo/internal/mobile/android/mygo/build.gradle.kts")
			if err := validateMyGoAndroidHostCoords(hostCoords); err != nil {
				return err
			}
		}
	}

	writeMobileAndroidNotices(&b, hostCoords)
	return os.WriteFile(outPath, []byte(b.String()), 0o644)
}

func mobileLinkedGoModules(root string) ([]goModuleInfo, string, error) {
	cmd := exec.Command("go", "list", "-deps", "-json", "./cmd/trace-mobile")
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=android", "GOARCH=arm64")
	appdirs.SetSubprocessQuiet(cmd)
	out, err := cmd.Output()
	if err != nil {
		return nil, "", fmt.Errorf("go list -deps -json ./cmd/trace-mobile: %w", err)
	}
	dec := json.NewDecoder(bytes.NewReader(out))
	seen := map[string]goModuleInfo{}
	var mygoDir string
	for {
		var pkg struct {
			Module *goModuleInfo `json:"Module"`
		}
		if err := dec.Decode(&pkg); err != nil {
			if err == io.EOF {
				break
			}
			return nil, "", err
		}
		if pkg.Module == nil || pkg.Module.Main {
			continue
		}
		if pkg.Module.Dir == "" {
			return nil, "", fmt.Errorf("linked mobile module %s %s has no local Dir", pkg.Module.Path, pkg.Module.Version)
		}
		if pkg.Module.Path == "github.com/egoist/mygo" {
			mygoDir = pkg.Module.Dir
		}
		seen[pkg.Module.Path] = *pkg.Module
	}
	mods := make([]goModuleInfo, 0, len(seen))
	for _, m := range seen {
		mods = append(mods, m)
	}
	sort.Slice(mods, func(i, j int) bool { return mods[i].Path < mods[j].Path })
	return mods, mygoDir, nil
}

func collectMobileGradleCoords(root string) ([]gradleCoord, error) {
	pattern := filepath.Join(root, "cmd", "trace-mobile", "internal", "*", "kotlin", "build.gradle.kts")
	matches, err := filepath.Glob(pattern)
	if err != nil {
		return nil, fmt.Errorf("glob mobile build.gradle.kts: %w", err)
	}
	if len(matches) == 0 {
		return nil, fmt.Errorf("no mobile Kotlin build.gradle.kts found under %s", pattern)
	}
	sort.Strings(matches)
	var coords []gradleCoord
	for _, path := range matches {
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", path, err)
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			rel = path
		}
		coords = append(coords, parseGradleCoordinates(string(raw), filepath.ToSlash(rel))...)
	}
	return coords, nil
}

func parseGradleCoordinates(text, source string) []gradleCoord {
	matches := gradleCoordRe.FindAllStringSubmatch(text, -1)
	out := make([]gradleCoord, 0, len(matches))
	for _, m := range matches {
		out = append(out, gradleCoord{
			GroupArtifact: strings.TrimSpace(m[1]),
			Version:       strings.TrimSpace(m[2]),
			Source:        source,
		})
	}
	return out
}

func validateMobileNativeGradleCoords(found []gradleCoord) error {
	expected := make(map[string]mobileNativeGradleNotice, len(expectedMobileNativeGradleCoords))
	for _, e := range expectedMobileNativeGradleCoords {
		expected[e.GroupArtifact] = e
	}
	seen := make(map[string]bool, len(found))
	for _, c := range found {
		want, ok := expected[c.GroupArtifact]
		if !ok {
			return fmt.Errorf("unregistered mobile Gradle dependency %s:%s in %s: add its license/NOTICE to tools/internal/build/mobile_notices.go", c.GroupArtifact, c.Version, c.Source)
		}
		if c.Version != want.Version {
			return fmt.Errorf("mobile Gradle dependency %s version drift in %s: got %s, notices pin %s", c.GroupArtifact, c.Source, c.Version, want.Version)
		}
		seen[c.GroupArtifact] = true
	}
	for _, e := range expectedMobileNativeGradleCoords {
		if !seen[e.GroupArtifact] {
			return fmt.Errorf("stale mobile Gradle notice entry %s:%s not found in any cmd/trace-mobile build.gradle.kts", e.GroupArtifact, e.Version)
		}
	}
	return nil
}

func validateMyGoAndroidHostCoords(found []gradleCoord) error {
	for _, c := range found {
		if _, ok := allowedMyGoAndroidHostCoords[c.GroupArtifact]; !ok {
			return fmt.Errorf("unregistered MyGo Android host Gradle dependency %s:%s in %s: verify its license and update tools/internal/build/mobile_notices.go", c.GroupArtifact, c.Version, c.Source)
		}
	}
	return nil
}

func writeMobileAndroidNotices(b *strings.Builder, hostCoords []gradleCoord) {
	b.WriteString("------------------------------------------------------------------------\n")
	b.WriteString("Android Native-Module Dependencies (cmd/trace-mobile)\n")
	b.WriteString("------------------------------------------------------------------------\n")
	for _, dep := range expectedMobileNativeGradleCoords {
		b.WriteString(fmt.Sprintf("- %s:%s — %s\n  Upstream: %s\n  License: %s\n", dep.GroupArtifact, dep.Version, dep.Component, dep.Upstream, dep.License))
	}
	b.WriteString("  (Full Apache License, Version 2.0 terms are reproduced below.)\n\n")

	if len(hostCoords) > 0 {
		sort.Slice(hostCoords, func(i, j int) bool { return hostCoords[i].GroupArtifact < hostCoords[j].GroupArtifact })
		b.WriteString("------------------------------------------------------------------------\n")
		b.WriteString("Android Host Library Dependencies (MyGo dev.mygo)\n")
		b.WriteString("------------------------------------------------------------------------\n")
		for _, c := range hostCoords {
			b.WriteString(fmt.Sprintf("- %s:%s — %s\n", c.GroupArtifact, c.Version, allowedMyGoAndroidHostCoords[c.GroupArtifact]))
		}
		b.WriteString("- org.jetbrains.kotlin:kotlin-stdlib — Apache-2.0 (JetBrains s.r.o.)\n")
		b.WriteString("  (Full Apache License, Version 2.0 terms are reproduced below.)\n\n")
	}

	b.WriteString("------------------------------------------------------------------------\n")
	b.WriteString("Component: libyuv (bundled in androidx.camera:camera-core:1.6.2 libimage_processing_util_jni.so)\n")
	b.WriteString("------------------------------------------------------------------------\n")
	b.WriteString("[LICENSE (BSD-3-Clause)]\n")
	b.WriteString(strings.TrimSpace(libyuvBSD3License) + "\n\n")

	b.WriteString("------------------------------------------------------------------------\n")
	b.WriteString("Component: ZXing Core (com.google.zxing:core:3.5.4)\n")
	b.WriteString("------------------------------------------------------------------------\n")
	b.WriteString("Copyright (C) 2010 ZXing authors (https://github.com/zxing/zxing)\n")
	b.WriteString("Licensed under the Apache License, Version 2.0 (reproduced below).\n\n")
	b.WriteString("[NOTICE]\n")
	b.WriteString(strings.TrimSpace(zxingNotice) + "\n\n")

	b.WriteString("------------------------------------------------------------------------\n")
	b.WriteString("Apache License, Version 2.0 (Full Text for Apache-2.0 Android Components)\n")
	b.WriteString("------------------------------------------------------------------------\n")
	b.WriteString(strings.TrimSpace(apache20License) + "\n")
}
