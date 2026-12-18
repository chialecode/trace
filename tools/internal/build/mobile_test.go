package build

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"trace.invalid/trace/internal/companionapi"
)

func TestMobileIdentityOf(t *testing.T) {
	stable, err := MobileIdentityOf("stable")
	if err != nil {
		t.Fatal(err)
	}
	if stable.PackageName != companionapi.AndroidPackageStable || stable.Slug != "trace" || stable.DisplayName != "TRACE" {
		t.Fatalf("unexpected stable mobile identity: %+v", stable)
	}

	dev, err := MobileIdentityOf("dev")
	if err != nil {
		t.Fatal(err)
	}
	if dev.PackageName != companionapi.AndroidPackageDev || dev.Slug != "trace-dev" || dev.DisplayName != "TRACE Dev" {
		t.Fatalf("unexpected dev mobile identity: %+v", dev)
	}
	if strings.Contains(dev.PackageName, "-") {
		t.Fatalf("Android package name must never contain hyphens: %q", dev.PackageName)
	}

	if _, err := MobileIdentityOf("test"); err == nil {
		t.Fatal("expected test channel to be rejected for mobile")
	}
}

func TestMobileVersionCodeMonotonic(t *testing.T) {
	t1 := time.Date(2026, 12, 17, 6, 0, 0, 0, time.UTC)
	t2 := t1.Add(10 * time.Second)

	c1, err := MobileVersionCode("dev", "0.1.1-dev.202612170600", t1)
	if err != nil {
		t.Fatal(err)
	}
	c2, err := MobileVersionCode("dev", "0.1.1-dev.202612170600", t2)
	if err != nil {
		t.Fatal(err)
	}
	if c1 <= 100 || c2 <= c1 || c2 > MaxAndroidVersionCode {
		t.Fatalf("dev versionCodes must be monotonic and > 100: c1=%d c2=%d", c1, c2)
	}

	s1, err := MobileVersionCode("stable", "0.1.1", t1)
	if err != nil || s1 != 1001 {
		t.Fatalf("stable 0.1.1 -> (%d, %v), want 1001", s1, err)
	}
	s2, err := MobileVersionCode("stable", "1.2.3", t1)
	if err != nil || s2 != 1002003 {
		t.Fatalf("stable 1.2.3 -> (%d, %v), want 1002003", s2, err)
	}
	if _, err := MobileVersionCode("stable", "0.1000.0", t1); err == nil {
		t.Fatal("expected minor >= 1000 to be rejected")
	}
	if _, err := MobileVersionCode("test", "0.1.1", t1); err == nil {
		t.Fatal("expected test channel to be rejected")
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

	raw, err := MobileChannelConfig(base, "dev", "0.1.1-dev.202612171430", 179751780, "out-dir", []string{"../../LICENSE", "../../dist/THIRD-PARTY-NOTICES.txt"})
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
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.Name != "TRACE Dev" || cfg.Slug != "trace-dev" || cfg.Identifier != companionapi.AndroidPackageDev {
		t.Fatalf("unexpected dev mobile config identity: %+v", cfg)
	}
	if cfg.Version != "0.1.1-dev.202612171430" || cfg.Android.VersionCode != 179751780 || cfg.Android.MinSDK != 26 {
		t.Fatalf("unexpected dev mobile config version/android: %+v", cfg)
	}
	if cfg.Icon != "../../assets/icon-dev.png" || cfg.Out != "out-dir" {
		t.Fatalf("unexpected icon/out: %+v", cfg)
	}
	if !slices.Contains(cfg.Resources, "../../LICENSE") || !slices.Contains(cfg.Resources, "../../dist/THIRD-PARTY-NOTICES.txt") {
		t.Fatalf("missing bundled notices/license in resources: %v", cfg.Resources)
	}

	ldflags := MobileLDFlags("dev", "0.1.1-dev.202612171430")
	if !strings.Contains(ldflags, "-X main.channel=dev") || !strings.Contains(ldflags, "-X main.version=0.1.1-dev.202612171430") {
		t.Fatalf("unexpected MobileLDFlags: %q", ldflags)
	}
}
