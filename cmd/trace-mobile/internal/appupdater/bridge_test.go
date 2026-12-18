package appupdater

import (
	"errors"
	"strings"
	"testing"

	"trace.invalid/trace/internal/companionapi"
)

type fakeUpdater struct {
	info        AppInfo
	archive     ArchiveInfo
	canInstall  bool
	openedSet   int
	installed   []string
	cleanedKeep []string
	closed      int
	inspectErr  error
	installErr  error
}

func (f *fakeUpdater) GetAppInfo() (AppInfo, error) { return f.info, nil }
func (f *fakeUpdater) InspectArchive(apkPath string) (ArchiveInfo, error) {
	if f.inspectErr != nil {
		return ArchiveInfo{}, f.inspectErr
	}
	return f.archive, nil
}
func (f *fakeUpdater) CanRequestPackageInstalls() bool { return f.canInstall }
func (f *fakeUpdater) OpenUnknownSourcesSettings() error {
	f.openedSet++
	return nil
}
func (f *fakeUpdater) InstallAPK(apkPath string) error {
	f.installed = append(f.installed, apkPath)
	return f.installErr
}
func (f *fakeUpdater) CleanupOldAPKs(keepPath string) (int64, error) {
	f.cleanedKeep = append(f.cleanedKeep, keepPath)
	return 4096, nil
}
func (f *fakeUpdater) Close() error {
	f.closed++
	return nil
}

func TestBridgeUnsupportedOnNonAndroidAndTestHook(t *testing.T) {
	SetFactoryForTest(nil)
	if _, err := Open(); !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("expected ErrUnsupported without hook on non-Android, got %v", err)
	}
	if ok, err := CanRequestPackageInstalls(); ok || !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("expected (false, ErrUnsupported), got (%v, %v)", ok, err)
	}

	fake := &fakeUpdater{
		info: AppInfo{
			PackageName:               companionapi.AndroidPackageDev,
			VersionName:               "0.1.1-dev.202612170600",
			VersionCode:               179749000,
			SupportedABIs:             []string{"x86_64", "arm64-v8a"},
			CertSHA256:                strings.Repeat("A", 64),
			UpdatesDir:                "/cache/updates",
			CanRequestPackageInstalls: true,
			SDKInt:                    36,
		},
		archive: ArchiveInfo{
			PackageName: companionapi.AndroidPackageDev,
			VersionName: "0.1.1-dev.202612170610",
			VersionCode: 179749010,
			CertSHA256:  strings.Repeat("A", 64),
			MinSDK:      26,
		},
		canInstall: true,
	}
	SetFactoryForTest(func() (Updater, error) { return fake, nil })
	defer SetFactoryForTest(nil)

	info, err := GetAppInfo()
	if err != nil || info.VersionCode != 179749000 || info.CertSHA256 != strings.Repeat("a", 64) {
		t.Fatalf("unexpected GetAppInfo: %+v err=%v", info, err)
	}
	arch, err := InspectArchive("/cache/updates/abc.apk")
	if err != nil || arch.VersionCode != 179749010 || arch.CertSHA256 != strings.Repeat("a", 64) {
		t.Fatalf("unexpected InspectArchive: %+v err=%v", arch, err)
	}
	if ok, err := CanRequestPackageInstalls(); err != nil || !ok {
		t.Fatalf("expected CanRequestPackageInstalls=true, got (%v, %v)", ok, err)
	}
	if err := OpenUnknownSourcesSettings(); err != nil || fake.openedSet != 1 {
		t.Fatalf("OpenUnknownSourcesSettings failed: err=%v count=%d", err, fake.openedSet)
	}
	if err := InstallAPK("/cache/updates/abc.apk"); err != nil || len(fake.installed) != 1 {
		t.Fatalf("InstallAPK failed: err=%v installed=%v", err, fake.installed)
	}
	if freed, err := CleanupOldAPKs(""); err != nil || freed != 4096 || len(fake.cleanedKeep) != 1 {
		t.Fatalf("CleanupOldAPKs failed: freed=%d err=%v keep=%v", freed, err, fake.cleanedKeep)
	}
	if fake.closed != 6 {
		t.Fatalf("expected every bridge helper to close updater (6), got %d", fake.closed)
	}
}

func TestIsNewerVersion(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		instCode int64
		instVer  string
		remCode  int64
		remVer   string
		want     bool
	}{
		{"higher_code", 100, "0.1.1-dev.1", 101, "0.1.1-dev.1", true},
		{"lower_code", 101, "0.1.1-dev.2", 100, "0.2.0", false},
		{"equal_code_higher_semver", 100, "0.1.1-dev.1", 100, "0.1.1-dev.2", true},
		{"equal_code_equal_semver", 100, "0.1.1", 100, "0.1.1", false},
		{"equal_code_release_beats_dev", 100, "0.1.1-dev.1", 100, "0.1.1", true},
		{"unknown_installed_code_falls_back_semver", 0, "0.1.1", 1002, "0.1.2", true},
		{"unknown_installed_code_same_semver", 0, "0.1.1", 1001, "0.1.1", false},
	}
	for _, tc := range cases {
		if got := IsNewerVersion(tc.instCode, tc.instVer, tc.remCode, tc.remVer); got != tc.want {
			t.Errorf("%s: IsNewerVersion(%d,%q,%d,%q)=%v want %v", tc.name, tc.instCode, tc.instVer, tc.remCode, tc.remVer, got, tc.want)
		}
	}
}

func TestCheckCompatibilityAndVerifyDownloadedArchive(t *testing.T) {
	t.Parallel()
	certA := strings.Repeat("a", 64)
	certB := strings.Repeat("b", 64)

	info := AppInfo{
		PackageName:   companionapi.AndroidPackageDev,
		VersionName:   "0.1.1-dev.1",
		VersionCode:   100,
		SupportedABIs: []string{"arm64-v8a", "armeabi-v7a"},
		CertSHA256:    certA,
		SDKInt:        35,
	}
	goodRemote := companionapi.MobileUpdateResponse{
		Available:   true,
		Channel:     companionapi.ChannelDev,
		PackageName: companionapi.AndroidPackageDev,
		VersionName: "0.1.1-dev.2",
		VersionCode: 105,
		MinSDK:      26,
		ABIs:        []string{"arm64-v8a"},
		CertSHA256:  certA,
	}

	if ok, reason := CheckCompatibility(info, goodRemote); !ok || reason != "" {
		t.Fatalf("expected compatible, got ok=%v reason=%q", ok, reason)
	}
	if abi, ok := MatchingABI(info.SupportedABIs, goodRemote.ABIs); !ok || abi != "arm64-v8a" {
		t.Fatalf("unexpected MatchingABI: %q %v", abi, ok)
	}

	// Channel/package mismatch
	crossChannel := goodRemote
	crossChannel.PackageName = companionapi.AndroidPackageStable
	if ok, reason := CheckCompatibility(info, crossChannel); ok || !strings.Contains(reason, "通道") {
		t.Fatalf("expected channel mismatch rejection, got ok=%v reason=%q", ok, reason)
	}

	// MinSDK too high
	highSDK := goodRemote
	highSDK.MinSDK = 36
	if ok, reason := CheckCompatibility(info, highSDK); ok || !strings.Contains(reason, "API 36") {
		t.Fatalf("expected minSdk rejection, got ok=%v reason=%q", ok, reason)
	}

	// ABI mismatch
	wrongABI := goodRemote
	wrongABI.ABIs = []string{"x86_64"}
	if ok, reason := CheckCompatibility(info, wrongABI); ok || !strings.Contains(reason, "架构") {
		t.Fatalf("expected ABI mismatch rejection, got ok=%v reason=%q", ok, reason)
	}

	// Signature certificate mismatch
	wrongCert := goodRemote
	wrongCert.CertSHA256 = certB
	if ok, reason := CheckCompatibility(info, wrongCert); ok || !strings.Contains(reason, "签名") {
		t.Fatalf("expected cert mismatch rejection, got ok=%v reason=%q", ok, reason)
	}

	// VerifyDownloadedArchive checks
	goodArch := ArchiveInfo{
		PackageName: companionapi.AndroidPackageDev,
		VersionName: "0.1.1-dev.2",
		VersionCode: 105,
		CertSHA256:  certA,
		MinSDK:      26,
	}
	if err := VerifyDownloadedArchive(info, goodRemote, goodArch); err != nil {
		t.Fatalf("expected valid archive to pass, got %v", err)
	}

	missingCert := info
	missingCert.CertSHA256 = ""
	if ok, _ := CheckCompatibility(missingCert, goodRemote); ok || VerifyDownloadedArchive(missingCert, goodRemote, goodArch) == nil {
		t.Fatal("accepted missing local certificate")
	}
	incomplete := goodRemote
	incomplete.CertSHA256 = ""
	if ok, _ := CheckCompatibility(info, incomplete); ok || VerifyDownloadedArchive(info, incomplete, goodArch) == nil {
		t.Fatal("accepted missing remote certificate")
	}
	incomplete = goodRemote
	incomplete.ABIs = nil
	if ok, _ := CheckCompatibility(info, incomplete); ok {
		t.Fatal("accepted missing ABI")
	}
	badCertArch := goodArch
	badCertArch.CertSHA256 = certB
	if err := VerifyDownloadedArchive(info, goodRemote, badCertArch); err == nil || !strings.Contains(err.Error(), "签名") {
		t.Fatalf("expected signature mismatch error, got %v", err)
	}

	downgradeArch := goodArch
	downgradeArch.VersionCode = 99
	remOld := goodRemote
	remOld.VersionCode = 99
	if err := VerifyDownloadedArchive(info, remOld, downgradeArch); err == nil || !strings.Contains(err.Error(), "降级") {
		t.Fatalf("expected downgrade rejection, got %v", err)
	}

	wrongPkgArch := goodArch
	wrongPkgArch.PackageName = companionapi.AndroidPackageStable
	if err := VerifyDownloadedArchive(info, goodRemote, wrongPkgArch); err == nil || !strings.Contains(err.Error(), "应用标识") {
		t.Fatalf("expected package mismatch rejection, got %v", err)
	}
}
