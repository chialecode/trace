// Package appupdater bridges Android PackageManager inspection, FileProvider
// APK installation, unknown-sources permission navigation, and cache cleanup
// for LAN desktop-hosted mobile app updates (DEC-110, FR-MOB-031).
// On non-Android platforms (desktop/tests), NewUpdater returns
// errors.ErrUnsupported so desktop builds and tests need no cgo.
package appupdater

// AppInfo describes the currently installed Android application build and
// device update capabilities reported by PackageManager.
type AppInfo struct {
	PackageName               string
	VersionName               string
	VersionCode               int64
	SupportedABIs             []string
	CertSHA256                string
	UpdatesDir                string
	CanRequestPackageInstalls bool
	SDKInt                    int
}

// ArchiveInfo describes an APK file inspected via PackageManager.getPackageArchiveInfo
// prior to launching the system package installer.
type ArchiveInfo struct {
	PackageName string
	VersionName string
	VersionCode int64
	CertSHA256  string
	MinSDK      int
}

// Updater exposes Android app self-update primitives to TRACE Mobile.
//
//mygo:native
type Updater interface {
	// GetAppInfo reads the installed package metadata, signing certificate
	// SHA-256, supported ABIs, updates cache directory, and install permission.
	GetAppInfo() (AppInfo, error)

	// InspectArchive parses a downloaded APK inside the updates cache directory
	// via PackageManager.getPackageArchiveInfo and verifies its signing
	// certificate and package identity against the installed app.
	InspectArchive(apkPath string) (ArchiveInfo, error)

	// CanRequestPackageInstalls reports whether the user has granted
	// "Install unknown apps" permission to this package.
	CanRequestPackageInstalls() bool

	// OpenUnknownSourcesSettings opens Android's per-app "Install unknown apps"
	// settings screen for this package.
	OpenUnknownSourcesSettings() error

	// InstallAPK validates that apkPath resides strictly inside the updates
	// cache directory and launches the system package installer via
	// UpdateFileProvider.
	InstallAPK(apkPath string) error

	// CleanupOldAPKs deletes leftover .apk and .part files in the updates cache
	// directory other than keepPath (if non-empty) and returns total freed bytes.
	CleanupOldAPKs(keepPath string) (int64, error)

	// Close releases resources held by the updater.
	Close() error
}
