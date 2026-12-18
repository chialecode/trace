package appupdater

import (
	"errors"
	"fmt"
	"strings"
	"sync"

	"trace.invalid/trace/internal/companionapi"
)

// Factory creates an Updater; replaced in unit tests on non-Android platforms.
type Factory func() (Updater, error)

var (
	factoryMu     sync.RWMutex
	customFactory Factory
)

// SetFactoryForTest overrides NewUpdater for unit testing (pass nil to restore).
func SetFactoryForTest(fn Factory) {
	factoryMu.Lock()
	customFactory = fn
	factoryMu.Unlock()
}

// Open returns an Updater from the installed test hook or native platform bridge.
// On desktop/non-Android without a test hook, Open returns errors.ErrUnsupported.
func Open() (Updater, error) {
	factoryMu.RLock()
	fn := customFactory
	factoryMu.RUnlock()
	if fn != nil {
		return fn()
	}
	return NewUpdater()
}

// GetAppInfo queries the installed Android app identity, ABIs, signing
// certificate SHA-256, updates cache directory, and install permission.
func GetAppInfo() (AppInfo, error) {
	u, err := Open()
	if err != nil {
		return AppInfo{}, err
	}
	defer func() { _ = u.Close() }()
	info, err := u.GetAppInfo()
	if err != nil {
		return AppInfo{}, err
	}
	info.CertSHA256 = strings.ToLower(strings.TrimSpace(info.CertSHA256))
	return info, nil
}

// InspectArchive parses and verifies a downloaded APK inside the updates cache
// directory via Android's PackageManager.getPackageArchiveInfo.
func InspectArchive(apkPath string) (ArchiveInfo, error) {
	u, err := Open()
	if err != nil {
		return ArchiveInfo{}, err
	}
	defer func() { _ = u.Close() }()
	info, err := u.InspectArchive(apkPath)
	if err != nil {
		return ArchiveInfo{}, err
	}
	info.CertSHA256 = strings.ToLower(strings.TrimSpace(info.CertSHA256))
	return info, nil
}

// CanRequestPackageInstalls reports whether Android allows this app to launch
// APK installations. Returns (false, errors.ErrUnsupported) on non-Android.
func CanRequestPackageInstalls() (bool, error) {
	u, err := Open()
	if err != nil {
		return false, err
	}
	defer func() { _ = u.Close() }()
	return u.CanRequestPackageInstalls(), nil
}

// OpenUnknownSourcesSettings opens Android's per-app "Install unknown apps" screen.
func OpenUnknownSourcesSettings() error {
	u, err := Open()
	if err != nil {
		return err
	}
	defer func() { _ = u.Close() }()
	return u.OpenUnknownSourcesSettings()
}

// InstallAPK launches Android's system package installer for apkPath via UpdateFileProvider.
func InstallAPK(apkPath string) error {
	u, err := Open()
	if err != nil {
		return err
	}
	defer func() { _ = u.Close() }()
	return u.InstallAPK(apkPath)
}

// CleanupOldAPKs removes leftover .apk/.part/.tmp files in the updates cache
// directory (except keepPath when non-empty) and returns total freed bytes.
func CleanupOldAPKs(keepPath string) (int64, error) {
	u, err := Open()
	if err != nil {
		return 0, err
	}
	defer func() { _ = u.Close() }()
	return u.CleanupOldAPKs(keepPath)
}

// IsNewerVersion reports whether remote is strictly newer than the installed
// mobile app: compares VersionCode first when both are positive, falling back
// to companionapi.CompareAppVersion when VersionCodes tie or are unavailable.
func IsNewerVersion(installedCode int64, installedVer string, remoteCode int64, remoteVer string) bool {
	if installedCode > 0 && remoteCode > 0 {
		if remoteCode != installedCode {
			return remoteCode > installedCode
		}
		return companionapi.CompareAppVersion(remoteVer, installedVer) > 0
	}
	if strings.TrimSpace(remoteVer) != "" && strings.TrimSpace(installedVer) != "" {
		return companionapi.CompareAppVersion(remoteVer, installedVer) > 0
	}
	return remoteCode > installedCode
}

// MatchingABI returns the highest-priority device ABI supported by apkABIs.
func MatchingABI(supportedABIs, apkABIs []string) (string, bool) {
	if len(supportedABIs) == 0 || len(apkABIs) == 0 {
		return "", false
	}
	avail := make(map[string]string, len(apkABIs))
	for _, a := range apkABIs {
		norm := strings.ToLower(strings.TrimSpace(a))
		if norm != "" {
			avail[norm] = strings.TrimSpace(a)
		}
	}
	for _, dev := range supportedABIs {
		norm := strings.ToLower(strings.TrimSpace(dev))
		if orig, ok := avail[norm]; ok {
			return orig, true
		}
	}
	return "", false
}

// PrimaryABI returns the first non-empty ABI supported by the device.
func PrimaryABI(info AppInfo) string {
	for _, abi := range info.SupportedABIs {
		if s := strings.TrimSpace(abi); s != "" {
			return s
		}
	}
	return ""
}

// CheckCompatibility runs pre-download compatibility checks (package/channel,
// minSdk, ABI intersection, and signing certificate match) so incompatible APKs
// are blocked before downloading with a clear Chinese explanation.
func CheckCompatibility(info AppInfo, remote companionapi.MobileUpdateResponse) (bool, string) {
	if !remote.Available {
		return false, "电脑端暂无可用的手机端安装包"
	}
	if strings.TrimSpace(info.PackageName) == "" ||
		strings.TrimSpace(info.PackageName) != strings.TrimSpace(remote.PackageName) {
		return false, fmt.Sprintf("安装包通道与当前应用不一致（目标 %s，当前 %s），无法覆盖安装",
			strings.TrimSpace(remote.PackageName), strings.TrimSpace(info.PackageName))
	}
	if remote.MinSDK > 0 && info.SDKInt > 0 && info.SDKInt < remote.MinSDK {
		return false, fmt.Sprintf("当前 Android 系统版本（API %d）低于安装包最低要求（API %d）", info.SDKInt, remote.MinSDK)
	}
	if len(info.SupportedABIs) == 0 || len(remote.ABIs) == 0 {
		return false, "缺少手机或安装包的架构信息，无法检查兼容性"
	}
	if _, ok := MatchingABI(info.SupportedABIs, remote.ABIs); !ok {
		return false, fmt.Sprintf("安装包架构（%s）与当前手机（%s）不兼容",
			strings.Join(remote.ABIs, " / "), strings.Join(info.SupportedABIs, " / "))
	}
	instCert := strings.ToLower(strings.TrimSpace(info.CertSHA256))
	remCert := strings.ToLower(strings.TrimSpace(remote.CertSHA256))
	if len(instCert) != 64 || len(remCert) != 64 {
		return false, "无法核对当前应用与安装包的签名证书，请重新检查更新"
	}
	if instCert != remCert {
		return false, "安装包签名与当前已安装版本不一致，无法覆盖安装（请确认电脑端导入了同一签名密钥构建的 APK）"
	}
	return true, ""
}

// VerifyDownloadedArchive cross-checks Android's PackageManager archive
// inspection result against both the installed app and desktop update metadata.
func VerifyDownloadedArchive(info AppInfo, remote companionapi.MobileUpdateResponse, arch ArchiveInfo) error {
	archPkg := strings.TrimSpace(arch.PackageName)
	if archPkg == "" {
		return errors.New("安装包缺少有效的应用包名")
	}
	if info.PackageName != "" && archPkg != strings.TrimSpace(info.PackageName) {
		return fmt.Errorf("安装包应用标识（%s）与当前应用（%s）不一致，无法覆盖安装", archPkg, info.PackageName)
	}
	if remote.PackageName != "" && archPkg != strings.TrimSpace(remote.PackageName) {
		return fmt.Errorf("安装包应用标识（%s）与电脑端声明（%s）不一致", archPkg, remote.PackageName)
	}
	if remote.VersionCode > 0 && arch.VersionCode != remote.VersionCode {
		return fmt.Errorf("安装包版本号（%d）与电脑端声明（%d）不一致", arch.VersionCode, remote.VersionCode)
	}
	if info.VersionCode > 0 && arch.VersionCode < info.VersionCode {
		return fmt.Errorf("安装包版本号（%d）低于当前已安装版本（%d），无法降级安装", arch.VersionCode, info.VersionCode)
	}
	archCert := strings.ToLower(strings.TrimSpace(arch.CertSHA256))
	if len(archCert) != 64 {
		return errors.New("安装包缺少有效的签名证书")
	}
	if remCert := strings.ToLower(strings.TrimSpace(remote.CertSHA256)); archCert != remCert {
		return errors.New("安装包签名与电脑端校验信息不一致，已中止安装")
	}
	if instCert := strings.ToLower(strings.TrimSpace(info.CertSHA256)); archCert != instCert {
		return errors.New("安装包签名与当前已安装版本不一致，无法覆盖安装")
	}
	return nil
}
