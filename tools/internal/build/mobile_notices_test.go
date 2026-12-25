package build

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestMobileThirdPartyNotices verifies MobileThirdPartyNotices succeeds on the
// live repository and emits verbatim attributions for Go stdlib, mobile Inter
// font (OFL-1.1), every compiled Android Go module, AndroidX CameraX 1.7.0 +
// bundled libyuv (BSD-3-Clause), com.google.zxing:core:3.6.0 (Apache-2.0 +
// NOTICE), MyGo Android host deps, and full Apache-2.0 license text.
func TestMobileThirdPartyNotices(t *testing.T) {
	root := filepath.Join("..", "..", "..")
	outPath := filepath.Join(t.TempDir(), "THIRD-PARTY-NOTICES.txt")
	if err := MobileThirdPartyNotices(root, outPath); err != nil {
		t.Fatalf("MobileThirdPartyNotices: %v", err)
	}
	raw, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatalf("read generated mobile THIRD-PARTY-NOTICES.txt: %v", err)
	}
	notices := string(raw)

	for _, want := range []string{
		"TRACE Mobile Third-Party Notices",
		"Component: Go Standard Library",
		"Component: Inter 4.1 font (cmd/trace-mobile/internal/theme/fonts/InterVariable.ttf)",
		"SIL OPEN FONT LICENSE Version 1.1",
		"Module: github.com/ebitengine/purego",
		"Module: github.com/egoist/mygo",
		"Module: github.com/go-text/typesetting",
		"Module: golang.org/x/image",
		"Module: golang.org/x/text",
		"androidx.camera:camera-core:1.7.0",
		"androidx.camera:camera-camera2:1.7.0",
		"androidx.camera:camera-lifecycle:1.7.0",
		"androidx.camera:camera-view:1.7.0",
		"androidx.core:core:1.18.0",
		"com.google.zxing:core:3.6.0",
		"androidx.core:core-ktx:",
		"com.google.android.material:material:",
		"org.jetbrains.kotlinx:kotlinx-coroutines-android:",
		"Copyright 2011 The LibYuv Project Authors. All rights reserved.",
		"NOTICES FOR BARCODE4J",
		"NOTICES FOR JCOMMANDER",
		"Apache License",
		"Version 2.0, January 2004",
		"END OF TERMS AND CONDITIONS",
	} {
		if !strings.Contains(notices, want) {
			t.Errorf("mobile THIRD-PARTY-NOTICES.txt missing %q", want)
		}
	}

	// Desktop/server-only modules must not be falsely listed in mobile notices.
	for _, unlinked := range []string{
		"Module: modernc.org/sqlite",
		"Module: github.com/Eyevinn/mp4ff",
	} {
		if strings.Contains(notices, unlinked) {
			t.Errorf("mobile THIRD-PARTY-NOTICES.txt unexpectedly includes unlinked desktop module %q", unlinked)
		}
	}
}

func TestValidateMobileGradleCoordsDriftGuard(t *testing.T) {
	base := make([]gradleCoord, 0, len(expectedMobileNativeGradleCoords))
	for _, dep := range expectedMobileNativeGradleCoords {
		base = append(base, gradleCoord{
			GroupArtifact: dep.GroupArtifact,
			Version:       dep.Version,
			Source:        "cmd/trace-mobile/internal/qrscanner/kotlin/build.gradle.kts",
		})
	}
	if err := validateMobileNativeGradleCoords(base); err != nil {
		t.Fatalf("valid baseline rejected: %v", err)
	}

	// 1. Unknown dependency added to build.gradle.kts must fail loudly.
	withExtra := append(append([]gradleCoord(nil), base...), gradleCoord{
		GroupArtifact: "com.example:unregistered",
		Version:       "1.0.0",
		Source:        "cmd/trace-mobile/internal/qrscanner/kotlin/build.gradle.kts",
	})
	if err := validateMobileNativeGradleCoords(withExtra); err == nil || !strings.Contains(err.Error(), "unregistered") {
		t.Fatalf("expected unregistered dependency error, got %v", err)
	}

	// 2. Version bump without updating notices must fail loudly.
	drifted := append([]gradleCoord(nil), base...)
	drifted[0].Version = "1.6.3"
	if err := validateMobileNativeGradleCoords(drifted); err == nil || !strings.Contains(err.Error(), "version drift") {
		t.Fatalf("expected version drift error, got %v", err)
	}

	// 3. Removed dependency leaving stale notice entry must fail loudly.
	if err := validateMobileNativeGradleCoords(base[1:]); err == nil || !strings.Contains(err.Error(), "stale") {
		t.Fatalf("expected stale notice error, got %v", err)
	}

	// 4. Unregistered MyGo host Android dep must fail loudly.
	if err := validateMyGoAndroidHostCoords([]gradleCoord{{
		GroupArtifact: "com.example:new-host-dep",
		Version:       "2.0.0",
		Source:        "mygo/internal/mobile/android/mygo/build.gradle.kts",
	}}); err == nil || !strings.Contains(err.Error(), "unregistered MyGo Android host") {
		t.Fatalf("expected unregistered MyGo host dependency error, got %v", err)
	}
}
