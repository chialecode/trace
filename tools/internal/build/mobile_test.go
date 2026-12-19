package build

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"trace.invalid/trace/internal/companionapi"
	"trace.invalid/trace/internal/testutil"
)

func TestMobileIdentityOf(t *testing.T) {
	stable, err := MobileIdentityOf("stable")
	testutil.NoError(t, err)
	if stable.PackageName != companionapi.AndroidPackageStable || stable.Slug != "trace" || stable.DisplayName != "TRACE" {
		t.Fatalf("unexpected stable mobile identity: %+v", stable)
	}

	if _, err := MobileIdentityOf("dev"); err == nil {
		t.Fatal("retired dev package accepted")
	}
	if strings.Contains(stable.PackageName, "-") {
		t.Fatalf("invalid Android package: %q", stable.PackageName)
	}
	if _, err := MobileIdentityOf("test"); err == nil {
		t.Fatal("expected test channel to be rejected for mobile")
	}
}

func TestMobileVersionCodeMonotonic(t *testing.T) {
	s1, err := MobileVersionCode("0.1.1")
	if err != nil || s1 != 1001 {
		t.Fatalf("stable 0.1.1 -> (%d, %v), want 1001", s1, err)
	}
	s2, err := MobileVersionCode("1.2.3")
	if err != nil || s2 != 1002003 {
		t.Fatalf("stable 1.2.3 -> (%d, %v), want 1002003", s2, err)
	}
	if _, err := MobileVersionCode("0.1000.0"); err == nil {
		t.Fatal("expected minor >= 1000 to be rejected")
	}

}

func TestNormalizeMobileABI(t *testing.T) {
	cases := []struct {
		in           string
		wantPlatform string
		wantABI      string
		wantErr      bool
	}{
		{"", "android", "", false},
		{"all", "android", "", false},
		{"arm64", "android/arm64", "arm64-v8a", false},
		{"arm64-v8a", "android/arm64", "arm64-v8a", false},
		{"amd64", "android/amd64", "x86_64", false},
		{"x86_64", "android/amd64", "x86_64", false},
		{"arm", "android/arm", "armeabi-v7a", false},
		{"armeabi-v7a", "android/arm", "armeabi-v7a", false},
		{"mips64", "", "", true},
	}
	for _, tc := range cases {
		p, abi, err := NormalizeMobileABI(tc.in)
		if (err != nil) != tc.wantErr || p != tc.wantPlatform || abi != tc.wantABI {
			t.Errorf("NormalizeMobileABI(%q) = (%q, %q, %v), want (%q, %q, err=%v)",
				tc.in, p, abi, err, tc.wantPlatform, tc.wantABI, tc.wantErr)
		}
	}
}

func TestMobileChannelConfigAndLDFlags(t *testing.T) {
	basePath := filepath.Join("..", "..", "..", "cmd", "trace-mobile", "mygo.json")
	base, err := os.ReadFile(basePath)
	if err != nil {
		t.Fatalf("read %s: %v", basePath, err)
	}

	raw, err := MobileChannelConfig(base, "stable", "0.1.4", 1004, "out-dir", []string{"../../LICENSE", "../../dist/THIRD-PARTY-NOTICES.txt"})
	if err != nil {
		t.Fatalf("MobileChannelConfig failed: %v", err)
	}
	var cfg struct {
		Name       string   `json:"name"`
		Slug       string   `json:"slug"`
		Identifier string   `json:"identifier"`
		Version    string   `json:"version"`
		Icon       string   `json:"icon"`
		Out        string   `json:"out"`
		Resources  []string `json:"resources"`
		Android    struct {
			MinSDK      int `json:"minSdk"`
			VersionCode int `json:"versionCode"`
		} `json:"android"`
	}
	testutil.NoError(t, json.Unmarshal(raw, &cfg))
	if cfg.Name != "TRACE" || cfg.Slug != "trace" || cfg.Identifier != companionapi.AndroidPackageStable {
		t.Fatalf("unexpected stable mobile config identity: %+v", cfg)
	}
	if cfg.Version != "0.1.4" || cfg.Android.VersionCode != 1004 || cfg.Android.MinSDK != 26 {
		t.Fatalf("unexpected stable mobile config version/android: %+v", cfg)
	}
	if cfg.Icon != "../../assets/icon.png" || cfg.Out != "out-dir" {
		t.Fatalf("unexpected icon/out: %+v", cfg)
	}
	if !slices.Contains(cfg.Resources, "../../LICENSE") || !slices.Contains(cfg.Resources, "../../dist/THIRD-PARTY-NOTICES.txt") {
		t.Fatalf("missing bundled notices/license in resources: %v", cfg.Resources)
	}

	ldflags := MobileLDFlags("0.1.4")
	if !strings.Contains(ldflags, "-X main.channel=stable") || !strings.Contains(ldflags, "-X main.version=0.1.4") {
		t.Fatalf("unexpected MobileLDFlags: %q", ldflags)
	}
}
