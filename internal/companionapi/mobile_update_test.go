package companionapi

import (
	"encoding/json"
	"slices"
	"testing"
)

func TestAndroidPackageForChannel(t *testing.T) {
	tests := []struct {
		in     string
		want   string
		wantOK bool
	}{
		{"stable", AndroidPackageStable, true},
		{"release", AndroidPackageStable, true},
		{"  STABLE ", AndroidPackageStable, true},
		{"dev", AndroidPackageDev, true},
		{"development", AndroidPackageDev, true},
		{"source", AndroidPackageDev, true},
		{"test", "", false},
		{"", "", false},
		{"beta", "", false},
	}
	for _, tc := range tests {
		got, ok := AndroidPackageForChannel(tc.in)
		if got != tc.want || ok != tc.wantOK {
			t.Errorf("AndroidPackageForChannel(%q) = (%q, %v), want (%q, %v)", tc.in, got, ok, tc.want, tc.wantOK)
		}
	}
}

func TestCompareAppVersion(t *testing.T) {
	tests := []struct {
		a, b string
		want int
	}{
		{"0.1.1", "0.1.1", 0},
		{"v0.1.1", "0.1.1", 0},
		{"0.1.1", "0.1.2", -1},
		{"0.1.10", "0.1.2", 1},
		{"0.2.0", "0.1.99", 1},
		{"1.0.0", "0.99.99", 1},
		{"0.1.1", "0.1.1-dev.202612171430", 1},
		{"0.1.1-dev.202612171430", "0.1.1", -1},
		{"0.1.1-dev.202612171430", "0.1.1-dev.202612171431", -1},
		{"0.1.1-dev.202612171431", "0.1.1-dev.202612171430", 1},
		{"0.1.1-dev.202612171430", "0.1.1-dev.202612171430", 0},
		{"0.1.1-dev.9", "0.1.1-dev.10", -1},
		{"0.0.0-dev", "0.1.1-dev.202612171430", -1},
		{"0.1.1-dev", "0.1.1-dev.202612171430", -1},
		{"0.1.1+build1", "0.1.1+build2", 0},
		{"0.1.0", "invalid", 1},
		{"invalid", "0.1.0", -1},
	}
	for _, tc := range tests {
		got := CompareAppVersion(tc.a, tc.b)
		if got != tc.want {
			t.Errorf("CompareAppVersion(%q, %q) = %d, want %d", tc.a, tc.b, got, tc.want)
		}
	}
}

func TestMobileUpdateConstantsAndDTORoundTrip(t *testing.T) {
	if !slices.Contains(V2Capabilities(), CapMobileUpdate) {
		t.Fatalf("V2Capabilities() missing %q", CapMobileUpdate)
	}
	if EventMobileUpdateChanged != "mobile:update_changed" {
		t.Fatalf("EventMobileUpdateChanged = %q", EventMobileUpdateChanged)
	}
	if HeaderAPKSHA256 != "X-Trace-APK-SHA256" || HeaderAPKVersionCode != "X-Trace-APK-Version-Code" {
		t.Fatalf("unexpected APK header constants: %q / %q", HeaderAPKSHA256, HeaderAPKVersionCode)
	}
	if got := MobileUpdateAPKPath(""); got != "/api/v1/mobile/update/apk" {
		t.Fatalf("MobileUpdateAPKPath empty = %q", got)
	}
	if got := MobileUpdateAPKPath("ABCDEF01"); got != "/api/v1/mobile/update/apk?sha256=abcdef01" {
		t.Fatalf("MobileUpdateAPKPath = %q", got)
	}

	orig := MobileUpdateResponse{
		Available:      true,
		Channel:        ChannelDev,
		PackageName:    AndroidPackageDev,
		VersionName:    "0.1.1-dev.202612171430",
		VersionCode:    179751780,
		MinSDK:         26,
		ABIs:           []string{"arm64-v8a", "x86_64"},
		SizeBytes:      14_500_000,
		SHA256:         "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		CertSHA256:     "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210",
		FileName:       "trace-dev-0.1.1-dev.202612171430.apk",
		UpdatedAt:      "2026-12-17T06:30:00Z",
		MinProtocol:    ProtocolVersion,
		TargetProtocol: ProtocolVersion,
		Notes:          "Bug fixes",
	}
	raw, err := json.Marshal(orig)
	if err != nil {
		t.Fatal(err)
	}
	var got MobileUpdateResponse
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if !got.Available || got.PackageName != orig.PackageName || got.VersionCode != orig.VersionCode ||
		got.SHA256 != orig.SHA256 || got.CertSHA256 != orig.CertSHA256 || len(got.ABIs) != 2 {
		t.Fatalf("MobileUpdateResponse round-trip mismatch: %+v", got)
	}
}
