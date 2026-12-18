package pagekit

import (
	"strings"

	"trace.invalid/trace/internal/companionapi"
)

// AppUpdateState describes the lifecycle of LAN desktop-hosted mobile app updates (DEC-110).
type AppUpdateState string

const (
	UpdateUpToDate       AppUpdateState = "up_to_date"
	UpdateChecking       AppUpdateState = "checking"
	UpdateAvailable      AppUpdateState = "available"
	UpdateDownloading    AppUpdateState = "downloading"
	UpdateVerifying      AppUpdateState = "verifying"
	UpdateNeedPermission AppUpdateState = "need_permission"
	UpdateReadyToInstall AppUpdateState = "ready_to_install"
	UpdateError          AppUpdateState = "error"
)

// AppUpdateSnapshot is an immutable snapshot of mobile app update state rendered
// by 我的电脑, the global Liquid Glass update banner, and the protocol_mismatch gate.
type AppUpdateSnapshot struct {
	State                AppUpdateState
	Supported            bool
	Checked              bool
	InstalledVersion     string
	InstalledVersionCode int64
	InstalledPackage     string
	InstalledABIs        []string
	ChannelLabel         string

	Remote         companionapi.MobileUpdateResponse
	Compatible     bool
	IncompatReason string

	DownloadedBytes int64
	TotalBytes      int64
	SpeedBps        int64
	Progress        float64 // 0..1
	HasPartial      bool
	PausedByCancel  bool

	ErrorMessage string
	Dismissed    bool
}

// ShowUpdateIndicator reports whether the app should display the blue dot on
// 我的电脑 and the compact floating update banner on other tabs.
func (s AppUpdateSnapshot) ShowUpdateIndicator() bool {
	if !s.Remote.Available || !s.Compatible || s.Dismissed {
		return false
	}
	switch s.State {
	case UpdateAvailable, UpdateDownloading, UpdateVerifying, UpdateNeedPermission, UpdateReadyToInstall:
		return true
	default:
		return false
	}
}

// DisplayVersion formats a version string with a single leading "v" when it
// starts with a digit (e.g. "0.1.2" -> "v0.1.2", "v0.1.2" -> "v0.1.2").
func DisplayVersion(v string) string {
	s := strings.TrimSpace(v)
	if s == "" {
		return "未知"
	}
	if s[0] >= '0' && s[0] <= '9' {
		return "v" + s
	}
	return s
}

// AppUpdateHost is an optional interface implemented by the mobile App shell
// Host to expose mobile app update state and actions to 我的电脑.
type AppUpdateHost interface {
	AppUpdateSnapshot() AppUpdateSnapshot
	CheckAppUpdate(manual bool)
	StartAppUpdateDownload()
	CancelAppUpdateDownload()
	OpenUnknownSourcesSettings()
	InstallDownloadedUpdate()
	RetryAppUpdate()
	DismissAppUpdateBanner()
}
