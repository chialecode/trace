package app

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"trace.invalid/trace/cmd/trace-mobile/internal/appupdater"
	"trace.invalid/trace/cmd/trace-mobile/internal/pagekit"
	"trace.invalid/trace/internal/companionapi"
	"trace.invalid/trace/internal/companionclient"
)

type appUpdateManager struct {
	mu sync.Mutex

	initOnce   sync.Once
	initDone   chan struct{}
	infoLoaded bool
	supported  bool
	installed  appupdater.AppInfo

	state                pagekit.AppUpdateState
	checked              bool
	remote               companionapi.MobileUpdateResponse
	compatible           bool
	incompatReason       string
	downloadedBytes      int64
	totalBytes           int64
	speedBps             int64
	hasPartial           bool
	pausedByCancel       bool
	downloadedAPKPath    string
	downloadedAPKSHA     string
	autoInstallAfterPerm bool
	errMsg               string
	lastFailedAction     string // "check", "download", "install"
	dismissedSHA         string

	checkGen    uint64
	dlCancel    context.CancelFunc
	dlGen       uint64
	recoveryCli *companionclient.Client
}

func (a *App) initUpdateManager() {
	a.upd.initDone = make(chan struct{})
	a.upd.state = pagekit.UpdateUpToDate
}

// startUpdaterInit asynchronously cleans stale cached APKs/parts and queries
// PackageManager for the installed Android build metadata (DEC-110, NFR-MOB-DATA-001).
func (a *App) startUpdaterInit() {
	a.upd.initOnce.Do(func() {
		go func() {
			defer close(a.upd.initDone)

			_, _ = appupdater.CleanupOldAPKs("")
			info, err := appupdater.GetAppInfo()

			a.upd.mu.Lock()
			if err == nil {
				a.upd.installed = info
				a.upd.supported = true
			} else if errors.Is(err, errors.ErrUnsupported) {
				a.upd.supported = false
			}
			a.upd.infoLoaded = true
			a.upd.mu.Unlock()

			a.Update(nil)
		}()
	})
}

func (a *App) waitUpdaterInit(ctx context.Context) bool {
	a.startUpdaterInit()
	select {
	case <-a.upd.initDone:
		return true
	case <-ctx.Done():
		return false
	}
}

// AppUpdateSnapshot returns an immutable snapshot of the mobile app update state.
// Never performs disk I/O or network calls so it is safe on the UI thread.
func (a *App) AppUpdateSnapshot() pagekit.AppUpdateSnapshot {
	a.upd.mu.Lock()
	defer a.upd.mu.Unlock()

	st := a.upd.state
	if st == "" {
		st = pagekit.UpdateUpToDate
	}
	instVer := strings.TrimSpace(a.upd.installed.VersionName)
	if instVer == "" {
		instVer = a.appVersion
	}
	chLabel := "正式版"
	if a.channel == companionapi.ChannelDev {
		chLabel = "开发版"
	}

	var prog float64
	if a.upd.totalBytes > 0 && a.upd.downloadedBytes > 0 {
		prog = float64(a.upd.downloadedBytes) / float64(a.upd.totalBytes)
		if prog > 1 {
			prog = 1
		}
	}
	dismissed := a.upd.dismissedSHA != "" && a.upd.remote.SHA256 != "" &&
		strings.EqualFold(a.upd.dismissedSHA, a.upd.remote.SHA256)

	rem := a.upd.remote
	rem.ABIs = append([]string(nil), rem.ABIs...)

	return pagekit.AppUpdateSnapshot{
		State:                st,
		Supported:            a.upd.supported,
		Checked:              a.upd.checked,
		InstalledVersion:     instVer,
		InstalledVersionCode: a.upd.installed.VersionCode,
		InstalledPackage:     a.upd.installed.PackageName,
		InstalledABIs:        append([]string(nil), a.upd.installed.SupportedABIs...),
		ChannelLabel:         chLabel,
		Remote:               rem,
		Compatible:           a.upd.compatible,
		IncompatReason:       a.upd.incompatReason,
		DownloadedBytes:      a.upd.downloadedBytes,
		TotalBytes:           a.upd.totalBytes,
		SpeedBps:             a.upd.speedBps,
		Progress:             prog,
		HasPartial:           a.upd.hasPartial,
		PausedByCancel:       a.upd.pausedByCancel,
		ErrorMessage:         a.upd.errMsg,
		Dismissed:            dismissed,
	}
}

func (a *App) getOrCreateUpdateClient() *companionclient.Client {
	a.mu.Lock()
	cli := a.client
	a.mu.Unlock()
	if cli != nil {
		return cli
	}

	a.upd.mu.Lock()
	if a.upd.recoveryCli != nil {
		recCli := a.upd.recoveryCli
		a.upd.mu.Unlock()
		return recCli
	}
	a.upd.mu.Unlock()

	rec, ok := a.store.LoadPairing()
	if !ok {
		return nil
	}
	tok, err := a.store.LoadToken()
	if err != nil || tok == "" {
		return nil
	}
	created, err := companionclient.NewClient(rec, tok, a.appVersion, a.channel)
	if err != nil {
		return nil
	}

	a.upd.mu.Lock()
	if a.upd.recoveryCli != nil {
		existing := a.upd.recoveryCli
		a.upd.mu.Unlock()
		created.Close()
		return existing
	}
	a.upd.recoveryCli = created
	a.upd.mu.Unlock()
	return created
}

func (a *App) closeRecoveryUpdateClient() {
	a.upd.mu.Lock()
	cli := a.upd.recoveryCli
	a.upd.recoveryCli = nil
	a.upd.mu.Unlock()
	if cli != nil {
		cli.Close()
	}
}

func (a *App) isForeground() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.foreground
}

// CheckAppUpdate queries GET /api/v1/mobile/update on the paired desktop.
// Works both when connected and during protocol_mismatch recovery (DEC-110).
func (a *App) CheckAppUpdate(manual bool) {
	a.startUpdaterInit()

	a.upd.mu.Lock()
	if a.upd.state == pagekit.UpdateDownloading || a.upd.state == pagekit.UpdateVerifying {
		a.upd.mu.Unlock()
		return
	}
	a.upd.checkGen++
	myGen := a.upd.checkGen
	startDlGen := a.upd.dlGen
	prevState := a.upd.state
	if manual || (prevState != pagekit.UpdateNeedPermission && prevState != pagekit.UpdateReadyToInstall) {
		a.upd.state = pagekit.UpdateChecking
		a.upd.errMsg = ""
	}
	a.upd.mu.Unlock()

	a.Update(nil)

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
		defer cancel()

		if !a.waitUpdaterInit(ctx) {
			return
		}

		cli := a.getOrCreateUpdateClient()
		if cli == nil {
			a.upd.mu.Lock()
			if a.upd.checkGen == myGen && a.upd.dlGen == startDlGen {
				if manual {
					a.upd.state = pagekit.UpdateError
					a.upd.errMsg = "未连接到电脑，无法检查更新"
					a.upd.lastFailedAction = "check"
				} else if a.upd.state == pagekit.UpdateChecking {
					a.upd.state = prevState
				}
			}
			a.upd.mu.Unlock()
			a.Update(nil)
			return
		}

		a.upd.mu.Lock()
		info := a.upd.installed
		a.upd.mu.Unlock()

		resp, err := cli.CheckMobileUpdate(ctx, appupdater.PrimaryABI(info), info.VersionCode)
		if err != nil {
			a.upd.mu.Lock()
			if a.upd.checkGen == myGen && a.upd.dlGen == startDlGen &&
				a.upd.state != pagekit.UpdateDownloading && a.upd.state != pagekit.UpdateVerifying {
				if manual {
					a.upd.state = pagekit.UpdateError
					a.upd.errMsg = asCompanionError(err).UserMessage()
					a.upd.lastFailedAction = "check"
				} else if a.upd.state == pagekit.UpdateChecking {
					a.upd.state = prevState
				}
			}
			a.upd.mu.Unlock()
			a.Update(nil)
			return
		}

		instVer := strings.TrimSpace(info.VersionName)
		if instVer == "" {
			instVer = a.appVersion
		}
		isNewer := resp.Available && appupdater.IsNewerVersion(info.VersionCode, instVer, resp.VersionCode, resp.VersionName)

		var compat bool
		var incompatReason string
		var partSize int64
		var checkedAPKPath string
		var apkOnDisk bool
		if isNewer {
			compat, incompatReason = appupdater.CheckCompatibility(info, resp)
			if compat {
				if info.UpdatesDir != "" && len(resp.SHA256) >= 16 {
					partSize = existingPartSize(info.UpdatesDir, resp.SHA256, resp.SizeBytes)
				}
				// Inspect live ready/need_permission APK path outside the lock so we
				// never overwrite a concurrent OnBecomeActive() promotion.
				a.upd.mu.Lock()
				if a.upd.downloadedAPKPath != "" && strings.EqualFold(a.upd.downloadedAPKSHA, resp.SHA256) &&
					(a.upd.state == pagekit.UpdateNeedPermission || a.upd.state == pagekit.UpdateReadyToInstall) {
					checkedAPKPath = a.upd.downloadedAPKPath
				}
				a.upd.mu.Unlock()
				if checkedAPKPath != "" {
					if fi, sErr := os.Stat(checkedAPKPath); sErr == nil && fi.Mode().IsRegular() && fi.Size() > 0 {
						apkOnDisk = true
					}
				}
			}
		}

		a.upd.mu.Lock()
		if a.upd.checkGen != myGen || a.upd.dlGen != startDlGen ||
			a.upd.state == pagekit.UpdateDownloading || a.upd.state == pagekit.UpdateVerifying {
			a.upd.mu.Unlock()
			return
		}
		a.upd.checked = true
		a.upd.remote = resp
		a.upd.errMsg = ""
		if !isNewer {
			a.upd.state = pagekit.UpdateUpToDate
			a.upd.compatible = false
			a.upd.incompatReason = ""
			a.upd.hasPartial = false
			a.upd.pausedByCancel = false
			a.upd.downloadedBytes = 0
			a.upd.totalBytes = 0
			a.upd.speedBps = 0
			a.upd.downloadedAPKPath = ""
			a.upd.downloadedAPKSHA = ""
			a.upd.autoInstallAfterPerm = false
		} else {
			a.upd.compatible = compat
			a.upd.incompatReason = incompatReason
			keepLiveReady := compat && apkOnDisk &&
				a.upd.downloadedAPKPath == checkedAPKPath &&
				strings.EqualFold(a.upd.downloadedAPKSHA, resp.SHA256) &&
				(a.upd.state == pagekit.UpdateNeedPermission || a.upd.state == pagekit.UpdateReadyToInstall)
			if keepLiveReady {
				// Preserve live state (e.g. UpdateReadyToInstall promoted by OnBecomeActive).
				a.upd.hasPartial = false
			} else {
				a.upd.state = pagekit.UpdateAvailable
				a.upd.totalBytes = resp.SizeBytes
				a.upd.speedBps = 0
				a.upd.hasPartial = partSize > 0
				a.upd.downloadedBytes = partSize
				if !strings.EqualFold(a.upd.downloadedAPKSHA, resp.SHA256) {
					a.upd.downloadedAPKPath = ""
					a.upd.downloadedAPKSHA = ""
					a.upd.pausedByCancel = false
					a.upd.autoInstallAfterPerm = false
				}
			}
		}
		a.upd.mu.Unlock()
		a.Update(nil)
	}()
}

// StartAppUpdateDownload downloads the compatible desktop APK with Range
// resumption, verifies SHA-256 + PackageManager archive signature, and either
// prompts for unknown-sources permission or launches system installation.
func (a *App) StartAppUpdateDownload() {
	a.startUpdaterInit()

	a.upd.mu.Lock()
	if a.upd.state == pagekit.UpdateDownloading || a.upd.state == pagekit.UpdateVerifying {
		a.upd.mu.Unlock()
		return
	}
	if !a.upd.remote.Available || !a.upd.compatible || len(a.upd.remote.SHA256) < 16 {
		a.upd.mu.Unlock()
		return
	}
	if a.upd.infoLoaded && !a.upd.supported {
		a.upd.state = pagekit.UpdateError
		a.upd.errMsg = "当前设备不支持应用内安装 Android 安装包"
		a.upd.lastFailedAction = "check"
		a.upd.mu.Unlock()
		a.Update(nil)
		return
	}
	if a.upd.dlCancel != nil {
		a.upd.dlCancel()
	}
	dlCtx, cancel := context.WithCancel(context.Background())
	a.upd.dlCancel = cancel
	a.upd.checkGen++
	a.upd.dlGen++
	myGen := a.upd.dlGen
	remote := a.upd.remote
	a.upd.state = pagekit.UpdateDownloading
	a.upd.totalBytes = remote.SizeBytes
	a.upd.speedBps = 0
	a.upd.pausedByCancel = false
	a.upd.errMsg = ""
	a.upd.lastFailedAction = "download"
	a.upd.mu.Unlock()

	a.Update(nil)

	go func() {
		defer func() {
			a.upd.mu.Lock()
			if a.upd.dlGen == myGen {
				a.upd.dlCancel = nil
			}
			a.upd.mu.Unlock()
			cancel()
		}()

		if !a.waitUpdaterInit(dlCtx) {
			return
		}

		a.upd.mu.Lock()
		info := a.upd.installed
		supported := a.upd.supported
		a.upd.mu.Unlock()

		if !supported || strings.TrimSpace(info.UpdatesDir) == "" {
			a.failDownload(myGen, "当前设备不支持应用内安装 Android 安装包", "check", 0)
			return
		}

		cli := a.getOrCreateUpdateClient()
		if cli == nil {
			a.failDownload(myGen, "未连接到电脑，无法下载安装包", "download", existingPartSize(info.UpdatesDir, remote.SHA256, remote.SizeBytes))
			return
		}

		prefix := strings.ToLower(remote.SHA256[:16])
		keepPath := filepath.Join(info.UpdatesDir, prefix+".apk.part")
		finalCandidate := filepath.Join(info.UpdatesDir, prefix+".apk")
		if fi, sErr := os.Lstat(finalCandidate); sErr == nil && fi.Mode()&os.ModeSymlink == 0 && fi.Mode().IsRegular() && fi.Size() > 0 {
			keepPath = finalCandidate
		}
		_, _ = appupdater.CleanupOldAPKs(keepPath)

		apkPath, err := cli.DownloadMobileAPK(dlCtx, companionclient.DownloadAPKOptions{
			UpdatesDir:     info.UpdatesDir,
			ExpectedSHA256: remote.SHA256,
			ExpectedSize:   remote.SizeBytes,
			OnVerifying: func() {
				a.upd.mu.Lock()
				if a.upd.dlGen == myGen {
					a.upd.state = pagekit.UpdateVerifying
					a.upd.speedBps = 0
				}
				a.upd.mu.Unlock()
				a.Update(nil)
			},
		}, func(downloaded, total, speedBps int64) {
			a.upd.mu.Lock()
			if a.upd.dlGen == myGen && a.upd.state == pagekit.UpdateDownloading {
				a.upd.downloadedBytes = downloaded
				if total > 0 {
					a.upd.totalBytes = total
				}
				a.upd.speedBps = speedBps
			}
			a.upd.mu.Unlock()
			a.Update(nil)
		})
		if err != nil {
			if companionclient.KindOf(err) == companionclient.KindCanceled || dlCtx.Err() != nil {
				partSz := existingPartSize(info.UpdatesDir, remote.SHA256, remote.SizeBytes)
				a.upd.mu.Lock()
				if a.upd.dlGen == myGen {
					a.upd.state = pagekit.UpdateAvailable
					a.upd.pausedByCancel = true
					a.upd.hasPartial = partSz > 0
					a.upd.downloadedBytes = partSz
					a.upd.speedBps = 0
					a.upd.errMsg = ""
				}
				a.upd.mu.Unlock()
				a.Update(nil)
				return
			}
			ce := asCompanionError(err)
			if ce.Status == http.StatusConflict {
				a.failDownload(myGen, "电脑端的手机安装包已更新，请重新检查更新后再下载", "check", 0)
				return
			}
			partSz := existingPartSize(info.UpdatesDir, remote.SHA256, remote.SizeBytes)
			a.failDownload(myGen, ce.UserMessage(), "download", partSz)
			return
		}

		// Secondary verification via Android PackageManager.getPackageArchiveInfo.
		a.upd.mu.Lock()
		if a.upd.dlGen != myGen {
			a.upd.mu.Unlock()
			return
		}
		a.upd.state = pagekit.UpdateVerifying
		a.upd.speedBps = 0
		a.upd.mu.Unlock()
		a.Update(nil)

		arch, inspErr := appupdater.InspectArchive(apkPath)
		if inspErr != nil {
			_ = os.Remove(apkPath)
			a.failDownload(myGen, inspErr.Error(), "check", 0)
			return
		}
		if vErr := appupdater.VerifyDownloadedArchive(info, remote, arch); vErr != nil {
			_ = os.Remove(apkPath)
			a.failDownload(myGen, vErr.Error(), "check", 0)
			return
		}

		canInstall, permErr := appupdater.CanRequestPackageInstalls()
		if permErr != nil {
			canInstall = false
		}

		a.upd.mu.Lock()
		if a.upd.dlGen != myGen {
			a.upd.mu.Unlock()
			return
		}
		a.upd.downloadedAPKPath = apkPath
		a.upd.downloadedAPKSHA = remote.SHA256
		a.upd.hasPartial = false
		a.upd.pausedByCancel = false
		a.upd.downloadedBytes = remote.SizeBytes
		a.upd.totalBytes = remote.SizeBytes
		a.upd.speedBps = 0
		a.upd.errMsg = ""
		if !canInstall {
			a.upd.state = pagekit.UpdateNeedPermission
			a.upd.autoInstallAfterPerm = true
			a.upd.mu.Unlock()
			a.Update(nil)
			return
		}
		a.upd.state = pagekit.UpdateReadyToInstall
		a.upd.autoInstallAfterPerm = false
		a.upd.mu.Unlock()
		a.Update(nil)

		// Do not launch the system installer Activity if canceled or backgrounded during verification.
		if dlCtx.Err() != nil || !a.isForeground() {
			return
		}
		if instErr := appupdater.InstallAPK(apkPath); instErr != nil {
			a.upd.mu.Lock()
			if a.upd.dlGen == myGen && a.upd.downloadedAPKPath == apkPath {
				a.upd.state = pagekit.UpdateError
				a.upd.errMsg = instErr.Error()
				a.upd.lastFailedAction = "install"
			}
			a.upd.mu.Unlock()
			a.Update(nil)
		}
	}()
}

func (a *App) failDownload(gen uint64, msg, retryAction string, partSz int64) {
	a.upd.mu.Lock()
	if a.upd.dlGen == gen {
		a.upd.state = pagekit.UpdateError
		a.upd.errMsg = msg
		a.upd.lastFailedAction = retryAction
		a.upd.speedBps = 0
		a.upd.hasPartial = partSz > 0
		a.upd.downloadedBytes = partSz
	}
	a.upd.mu.Unlock()
	a.Update(nil)
}

// CancelAppUpdateDownload cancels an in-flight download while preserving the
// .part file on disk for Range resumption.
func (a *App) CancelAppUpdateDownload() {
	a.upd.mu.Lock()
	cancel := a.upd.dlCancel
	a.upd.dlCancel = nil
	a.upd.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// OpenUnknownSourcesSettings opens Android's per-app "Install unknown apps"
// settings screen and arms automatic resume in OnBecomeActive().
func (a *App) OpenUnknownSourcesSettings() {
	a.upd.mu.Lock()
	a.upd.autoInstallAfterPerm = true
	a.upd.mu.Unlock()
	go func() {
		if err := appupdater.OpenUnknownSourcesSettings(); err != nil {
			a.upd.mu.Lock()
			a.upd.state = pagekit.UpdateError
			a.upd.errMsg = err.Error()
			a.upd.lastFailedAction = "install"
			a.upd.mu.Unlock()
			a.Update(nil)
		}
	}()
}

// InstallDownloadedUpdate re-checks file presence and unknown-sources
// permission, then launches Android's system package installer.
func (a *App) InstallDownloadedUpdate() {
	a.upd.mu.Lock()
	apkPath := a.upd.downloadedAPKPath
	apkGen := a.upd.dlGen
	a.upd.mu.Unlock()
	if apkPath == "" {
		a.CheckAppUpdate(true)
		return
	}
	go func() {
		if fi, err := os.Stat(apkPath); err != nil || !fi.Mode().IsRegular() || fi.Size() <= 0 {
			a.upd.mu.Lock()
			if a.upd.downloadedAPKPath != apkPath || a.upd.dlGen != apkGen {
				a.upd.mu.Unlock()
				return
			}
			a.upd.downloadedAPKPath = ""
			a.upd.downloadedAPKSHA = ""
			a.upd.state = pagekit.UpdateAvailable
			a.upd.errMsg = ""
			a.upd.mu.Unlock()
			a.Update(nil)
			return
		}
		canInstall, err := appupdater.CanRequestPackageInstalls()
		if err != nil || !canInstall {
			a.upd.mu.Lock()
			if a.upd.downloadedAPKPath != apkPath || a.upd.dlGen != apkGen {
				a.upd.mu.Unlock()
				return
			}
			a.upd.state = pagekit.UpdateNeedPermission
			a.upd.autoInstallAfterPerm = true
			a.upd.mu.Unlock()
			a.Update(nil)
			return
		}
		a.upd.mu.Lock()
		if a.upd.downloadedAPKPath != apkPath || a.upd.dlGen != apkGen {
			a.upd.mu.Unlock()
			return
		}
		a.upd.state = pagekit.UpdateReadyToInstall
		a.upd.autoInstallAfterPerm = false
		a.upd.errMsg = ""
		a.upd.mu.Unlock()
		a.Update(nil)

		if err := appupdater.InstallAPK(apkPath); err != nil {
			a.upd.mu.Lock()
			if a.upd.downloadedAPKPath == apkPath && a.upd.dlGen == apkGen {
				a.upd.state = pagekit.UpdateError
				a.upd.errMsg = err.Error()
				a.upd.lastFailedAction = "install"
			}
			a.upd.mu.Unlock()
			a.Update(nil)
		}
	}()
}

// RetryAppUpdate retries the last failed update action (download resumes .part).
func (a *App) RetryAppUpdate() {
	a.upd.mu.Lock()
	action := a.upd.lastFailedAction
	canDownload := a.upd.remote.Available && a.upd.compatible
	hasAPK := a.upd.downloadedAPKPath != ""
	a.upd.mu.Unlock()

	switch {
	case action == "download" && canDownload:
		a.StartAppUpdateDownload()
	case action == "install" && hasAPK:
		a.InstallDownloadedUpdate()
	default:
		a.CheckAppUpdate(true)
	}
}

// DismissAppUpdateBanner hides the floating update banner and tab dot for the
// current remote SHA-256 during this session.
func (a *App) DismissAppUpdateBanner() {
	a.upd.mu.Lock()
	a.upd.dismissedSHA = a.upd.remote.SHA256
	a.upd.mu.Unlock()
	a.Update(nil)
}

// onAppBecameActiveCheckUpdate runs from App.OnBecomeActive() (Android onResume).
// If waiting for "Install unknown apps" permission, it re-checks the permission
// and automatically transitions to ready_to_install / launches installation once granted.
func (a *App) onAppBecameActiveCheckUpdate() {
	a.upd.mu.Lock()
	if a.upd.state != pagekit.UpdateNeedPermission || a.upd.downloadedAPKPath == "" {
		a.upd.mu.Unlock()
		return
	}
	apkPath := a.upd.downloadedAPKPath
	autoInstall := a.upd.autoInstallAfterPerm
	a.upd.mu.Unlock()

	go func() {
		canInstall, err := appupdater.CanRequestPackageInstalls()
		if err != nil || !canInstall {
			return
		}
		a.upd.mu.Lock()
		if a.upd.state != pagekit.UpdateNeedPermission || a.upd.downloadedAPKPath != apkPath {
			a.upd.mu.Unlock()
			return
		}
		a.upd.state = pagekit.UpdateReadyToInstall
		a.upd.autoInstallAfterPerm = false
		a.upd.errMsg = ""
		a.upd.mu.Unlock()
		a.Update(nil)

		if autoInstall {
			if instErr := appupdater.InstallAPK(apkPath); instErr != nil {
				a.upd.mu.Lock()
				if a.upd.downloadedAPKPath == apkPath {
					a.upd.state = pagekit.UpdateError
					a.upd.errMsg = instErr.Error()
					a.upd.lastFailedAction = "install"
				}
				a.upd.mu.Unlock()
				a.Update(nil)
			}
		}
	}()
}

// resetUpdateOnUnpair cancels any download, closes recovery client, clears
// cached update state, and removes leftover cached APKs.
func (a *App) resetUpdateOnUnpair() {
	a.CancelAppUpdateDownload()
	a.closeRecoveryUpdateClient()

	a.upd.mu.Lock()
	a.upd.checkGen++
	a.upd.dlGen++
	a.upd.state = pagekit.UpdateUpToDate
	a.upd.checked = false
	a.upd.remote = companionapi.MobileUpdateResponse{}
	a.upd.compatible = false
	a.upd.incompatReason = ""
	a.upd.downloadedBytes = 0
	a.upd.totalBytes = 0
	a.upd.speedBps = 0
	a.upd.hasPartial = false
	a.upd.pausedByCancel = false
	a.upd.downloadedAPKPath = ""
	a.upd.downloadedAPKSHA = ""
	a.upd.autoInstallAfterPerm = false
	a.upd.errMsg = ""
	a.upd.lastFailedAction = ""
	a.upd.dismissedSHA = ""
	a.upd.mu.Unlock()

	go func() {
		_, _ = appupdater.CleanupOldAPKs("")
	}()
}

func existingPartSize(updatesDir, sha256Hex string, expectedSize int64) int64 {
	if strings.TrimSpace(updatesDir) == "" || len(sha256Hex) < 16 {
		return 0
	}
	partPath := filepath.Join(updatesDir, strings.ToLower(sha256Hex[:16])+".apk.part")
	fi, err := os.Lstat(partPath)
	if err != nil || fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return 0
	}
	if fi.Size() <= 0 || (expectedSize > 0 && fi.Size() > expectedSize) {
		return 0
	}
	return fi.Size()
}

// compile-time verification that tabHost satisfies pagekit.AppUpdateHost.
var _ pagekit.AppUpdateHost = (*tabHost)(nil)

func (h *tabHost) AppUpdateSnapshot() pagekit.AppUpdateSnapshot { return h.app.AppUpdateSnapshot() }
func (h *tabHost) CheckAppUpdate(manual bool)                   { h.app.CheckAppUpdate(manual) }
func (h *tabHost) StartAppUpdateDownload()                      { h.app.StartAppUpdateDownload() }
func (h *tabHost) CancelAppUpdateDownload()                     { h.app.CancelAppUpdateDownload() }
func (h *tabHost) OpenUnknownSourcesSettings()                  { h.app.OpenUnknownSourcesSettings() }
func (h *tabHost) InstallDownloadedUpdate()                     { h.app.InstallDownloadedUpdate() }
func (h *tabHost) RetryAppUpdate()                              { h.app.RetryAppUpdate() }
func (h *tabHost) DismissAppUpdateBanner()                      { h.app.DismissAppUpdateBanner() }
