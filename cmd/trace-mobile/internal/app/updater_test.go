package app

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"trace.invalid/trace/cmd/trace-mobile/internal/appupdater"
	"trace.invalid/trace/cmd/trace-mobile/internal/pagekit"
	"trace.invalid/trace/internal/companionapi"
	"trace.invalid/trace/internal/companionclient"
)

type mockAppUpdater struct {
	mu          sync.Mutex
	info        appupdater.AppInfo
	archive     appupdater.ArchiveInfo
	inspectErr  error
	onInspect   func()
	canInstall  bool
	openedSet   int
	installed   []string
	cleanedKeep []string
}

func (m *mockAppUpdater) GetAppInfo() (appupdater.AppInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.info, nil
}

func (m *mockAppUpdater) InspectArchive(string) (appupdater.ArchiveInfo, error) {
	m.mu.Lock()
	hook := m.onInspect
	m.mu.Unlock()
	if hook != nil {
		hook()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.inspectErr != nil {
		return appupdater.ArchiveInfo{}, m.inspectErr
	}
	return m.archive, nil
}

func (m *mockAppUpdater) CanRequestPackageInstalls() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.canInstall
}

func (m *mockAppUpdater) OpenUnknownSourcesSettings() error {
	m.mu.Lock()
	m.openedSet++
	m.mu.Unlock()
	return nil
}

func (m *mockAppUpdater) InstallAPK(apkPath string) error {
	m.mu.Lock()
	m.installed = append(m.installed, apkPath)
	m.mu.Unlock()
	return nil
}

func (m *mockAppUpdater) CleanupOldAPKs(keepPath string) (int64, error) {
	m.mu.Lock()
	m.cleanedKeep = append(m.cleanedKeep, keepPath)
	dir := m.info.UpdatesDir
	m.mu.Unlock()
	if dir == "" {
		return 0, nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, nil
	}
	var freed int64
	keepAbs, _ := filepath.Abs(keepPath)
	for _, ent := range entries {
		if ent.IsDir() {
			continue
		}
		p := filepath.Join(dir, ent.Name())
		abs, _ := filepath.Abs(p)
		if keepPath != "" && abs == keepAbs {
			continue
		}
		lower := strings.ToLower(ent.Name())
		if strings.HasSuffix(lower, ".apk") || strings.HasSuffix(lower, ".part") {
			if fi, sErr := os.Stat(p); sErr == nil {
				if os.Remove(p) == nil {
					freed += fi.Size()
				}
			}
		}
	}
	return freed, nil
}

func (m *mockAppUpdater) Close() error { return nil }

func makePairedConnectedTestApp() *App {
	store := NewMemoryStore()
	_ = store.SavePairing(companionclient.PairingRecord{
		Node:     "node-upd-ui",
		Name:     "Desk-PC",
		Channel:  "dev",
		FP:       strings.Repeat("a", 64),
		Addrs:    []string{"192.168.1.20:47382"},
		LastAddr: "192.168.1.20:47382",
	})
	_ = store.SaveToken("tok-123456789012345678901234567890")
	a := newTestApp(store)
	a.connState = pagekit.ConnConnected
	a.desktop = pagekit.DesktopSnapshot{
		NodeID:       "node-upd-ui",
		ComputerName: "Desk-PC",
		Version:      "0.1.1-dev",
		Channel:      "dev",
		ChannelLabel: "开发版",
		UptimeText:   "1 小时 10 分钟",
		CurrentAddr:  "192.168.1.20:47382",
		DiskFree:     64 << 30,
		DiskTotal:    256 << 30,
		LoggedIn:     true,
	}
	a.upd.supported = true
	a.upd.infoLoaded = true
	a.upd.installed = appupdater.AppInfo{
		PackageName:   companionapi.AndroidPackageDev,
		VersionName:   "0.1.1-dev.202612170600",
		VersionCode:   179749000,
		SupportedABIs: []string{"x86_64", "arm64-v8a"},
		CertSHA256:    strings.Repeat("e", 64),
		SDKInt:        36,
	}
	return a
}

func TestComputerPageAppUpdateAllStatesAndResponsiveWidths(t *testing.T) {
	t.Parallel()
	sizes := [][2]int{{360, 800}, {412, 915}, {800, 1280}}
	sampleRemote := companionapi.MobileUpdateResponse{
		Available:   true,
		Channel:     "dev",
		PackageName: companionapi.AndroidPackageDev,
		VersionName: "0.1.2-dev.202612170700",
		VersionCode: 179749050,
		MinSDK:      26,
		ABIs:        []string{"x86_64", "arm64-v8a"},
		SizeBytes:   22 << 20,
		SHA256:      strings.Repeat("1", 64),
		CertSHA256:  strings.Repeat("e", 64),
		Notes:       "修复局域网播放与更新体验",
	}

	cases := []struct {
		name     string
		setup    func(*App)
		wantText []string
		wantBtns []string
		noBtns   []string
	}{
		{
			name: "up_to_date_latest",
			setup: func(a *App) {
				a.upd.state = pagekit.UpdateUpToDate
				a.upd.checked = true
				a.upd.remote = sampleRemote
			},
			wantText: []string{"手机端应用与更新", "当前已是最新版本", "179749000"},
			wantBtns: []string{"检查手机端更新"},
		},
		{
			name: "checking",
			setup: func(a *App) {
				a.upd.state = pagekit.UpdateChecking
			},
			wantText: []string{"正在检查电脑端更新"},
		},
		{
			name: "available_compatible",
			setup: func(a *App) {
				a.upd.state = pagekit.UpdateAvailable
				a.upd.checked = true
				a.upd.remote = sampleRemote
				a.upd.compatible = true
				a.upd.incompatReason = ""
				a.upd.hasPartial = false
				a.upd.pausedByCancel = false
			},
			wantText: []string{"发现新版本", "v0.1.2-dev.202612170700", "22.0 MB", "x86_64 / arm64-v8a"},
			wantBtns: []string{"下载并安装更新"},
		},
		{
			name: "available_resume_partial",
			setup: func(a *App) {
				a.upd.state = pagekit.UpdateAvailable
				a.upd.checked = true
				a.upd.remote = sampleRemote
				a.upd.compatible = true
				a.upd.hasPartial = true
				a.upd.pausedByCancel = true
				a.upd.downloadedBytes = 10 << 20
				a.upd.totalBytes = 22 << 20
			},
			wantText: []string{"已保留断点缓存", "继续下载"},
			wantBtns: []string{"继续下载更新"},
		},
		{
			name: "available_incompatible_cert",
			setup: func(a *App) {
				a.upd.state = pagekit.UpdateAvailable
				a.upd.checked = true
				a.upd.remote = sampleRemote
				a.upd.compatible = false
				a.upd.incompatReason = "安装包签名与当前已安装版本不一致，无法覆盖安装"
			},
			wantText: []string{"不兼容", "安装包签名与当前已安装版本不一致"},
			wantBtns: []string{"检查手机端更新"},
			noBtns:   []string{"下载并安装更新"},
		},
		{
			name: "downloading",
			setup: func(a *App) {
				a.upd.state = pagekit.UpdateDownloading
				a.upd.remote = sampleRemote
				a.upd.compatible = true
				a.upd.downloadedBytes = 11 << 20
				a.upd.totalBytes = 22 << 20
				a.upd.speedBps = 5 << 20
			},
			wantText: []string{"正在下载 v0.1.2-dev.202612170700", "50%", "11.0 MB / 22.0 MB", "5.0 MB/s"},
			wantBtns: []string{"取消下载更新"},
		},
		{
			name: "verifying",
			setup: func(a *App) {
				a.upd.state = pagekit.UpdateVerifying
				a.upd.remote = sampleRemote
				a.upd.compatible = true
			},
			wantText: []string{"正在校验安装包完整性与签名"},
		},
		{
			name: "need_permission",
			setup: func(a *App) {
				a.upd.state = pagekit.UpdateNeedPermission
				a.upd.remote = sampleRemote
				a.upd.compatible = true
			},
			wantText: []string{"允许安装未知应用", "自动继续安装"},
			wantBtns: []string{"前往开启未知来源安装权限", "复查权限并安装更新"},
		},
		{
			name: "ready_to_install",
			setup: func(a *App) {
				a.upd.state = pagekit.UpdateReadyToInstall
				a.upd.remote = sampleRemote
				a.upd.compatible = true
			},
			wantText: []string{"已校验就绪", "v0.1.2-dev.202612170700"},
			wantBtns: []string{"安装手机端更新"},
		},
		{
			name: "error_with_partial",
			setup: func(a *App) {
				a.upd.state = pagekit.UpdateError
				a.upd.remote = sampleRemote
				a.upd.compatible = true
				a.upd.hasPartial = true
				a.upd.errMsg = "连接中断，请重试下载"
			},
			wantText: []string{"连接中断，请重试下载", "断点续传"},
			wantBtns: []string{"重试手机端更新", "检查手机端更新"},
		},
	}

	a := makePairedConnectedTestApp()
	a.activeTab = int(pagekit.TabComputer)
	tt := newMobileTester(a.View, sizes[0][0], sizes[0][1])

	for _, tc := range cases {
		tc.setup(a)
		for _, sz := range sizes {
			tt.SetSize(sz[0], sz[1])
			tt.Frame()
			for _, w := range tc.wantText {
				if !tt.HasText(w) {
					t.Fatalf("%s (%dx%d): missing text %q; got %v", tc.name, sz[0], sz[1], w, tt.Texts())
				}
			}
			for _, b := range tc.wantBtns {
				if _, ok := tt.Find(b); !ok {
					t.Fatalf("%s (%dx%d): missing button %q", tc.name, sz[0], sz[1], b)
				}
			}
			for _, nb := range tc.noBtns {
				if _, ok := tt.Find(nb); ok {
					t.Fatalf("%s (%dx%d): unexpected button %q", tc.name, sz[0], sz[1], nb)
				}
			}
			assertNoHorizontalOverflow(t, tt, sz[0])
		}
	}
}

func TestGlobalLiquidGlassUpdateBannerAndDismissal(t *testing.T) {
	t.Parallel()
	a := makePairedConnectedTestApp()
	a.activeTab = int(pagekit.TabHome)
	a.upd.state = pagekit.UpdateAvailable
	a.upd.checked = true
	a.upd.compatible = true
	a.upd.remote = companionapi.MobileUpdateResponse{
		Available:   true,
		Channel:     "dev",
		PackageName: companionapi.AndroidPackageDev,
		VersionName: "0.1.2-dev.202612170705",
		VersionCode: 179749060,
		ABIs:        []string{"x86_64"},
		SizeBytes:   21 << 20,
		SHA256:      strings.Repeat("2", 64),
		CertSHA256:  strings.Repeat("e", 64),
	}

	tt := newMobileTester(a.View, 360, 800)
	a.invalidate = tt.Frame

	// Verify banner renders without horizontal overflow across all three responsive widths.
	for _, sz := range [][2]int{{360, 800}, {412, 915}, {800, 1280}} {
		tt.SetSize(sz[0], sz[1])
		tt.Frame()
		if !tt.HasText("发现手机端新版本 v0.1.2-dev.202612170705") {
			t.Fatalf("%dx%d: expected global floating update banner, got %v", sz[0], sz[1], tt.Texts())
		}
		assertNoHorizontalOverflow(t, tt, sz[0])
	}

	// Tapping [去更新] jumps straight to 我的电脑 and hides the floating banner there.
	tt.SetSize(412, 915)
	tt.Frame()
	if err := tt.Click("去更新"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if a.activeTab != int(pagekit.TabComputer) {
		t.Fatalf("expected activeTab=TabComputer after clicking 去更新, got %d", a.activeTab)
	}
	if _, ok := tt.Find("手机端新版本提示条"); ok {
		t.Fatal("floating update banner must not show on 我的电脑 tab")
	}

	// Switch back to Home and dismiss with [×] for this SHA-256.
	a.activeTab = int(pagekit.TabHome)
	tt.Frame()
	if err := tt.Click("关闭新版本提示"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if _, ok := tt.Find("手机端新版本提示条"); ok {
		t.Fatal("floating update banner must hide after dismissal for same SHA-256")
	}
	if a.AppUpdateSnapshot().ShowUpdateIndicator() {
		t.Fatal("tab dot must also hide after dismissal for same SHA-256")
	}

	// A newer SHA-256 re-enables the banner and dot.
	a.upd.remote.SHA256 = strings.Repeat("3", 64)
	a.upd.remote.VersionName = "0.1.3-dev"
	tt.Frame()
	if !tt.HasText("发现手机端新版本 v0.1.3-dev") {
		t.Fatalf("expected banner to reappear for new SHA-256, got %v", tt.Texts())
	}

	// Incompatible APK must NOT display global banner or tab dot.
	a.upd.compatible = false
	tt.Frame()
	if _, ok := tt.Find("手机端新版本提示条"); ok {
		t.Fatal("incompatible update must not show global floating banner")
	}
}

func TestAppUpdateFullLifecycleResumePermissionAndBecomeActive(t *testing.T) {
	updatesDir := filepath.Join(t.TempDir(), "updates")
	if err := os.MkdirAll(updatesDir, 0o700); err != nil {
		t.Fatal(err)
	}
	// Seed a leftover APK from an older version to verify startup CleanupOldAPKs("").
	staleAPK := filepath.Join(updatesDir, "stale_old.apk")
	if err := os.WriteFile(staleAPK, []byte("old-apk-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}

	apkBytes := make([]byte, 384<<10)
	for i := range apkBytes {
		apkBytes[i] = byte((i*13 + 7) & 0xff)
	}
	sum := sha256.Sum256(apkBytes)
	apkSHA := hex.EncodeToString(sum[:])
	certSHA := strings.Repeat("d", 64)

	var (
		rangeHits atomic.Int32
		gate      = make(chan struct{})
		halfReady = make(chan struct{})
		firstOnce sync.Once
	)
	t.Cleanup(func() {
		select {
		case <-gate:
		default:
			close(gate)
		}
	})

	srv, addr, fp := makeSelfSignedTLSServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case companionapi.PathMobileUpdate:
			_ = json.NewEncoder(w).Encode(companionapi.MobileUpdateResponse{
				Available:   true,
				Channel:     "dev",
				PackageName: companionapi.AndroidPackageDev,
				VersionName: "0.1.2-dev.202612170800",
				VersionCode: 179749100,
				MinSDK:      26,
				ABIs:        []string{"x86_64"},
				SizeBytes:   int64(len(apkBytes)),
				SHA256:      apkSHA,
				CertSHA256:  certSHA,
			})
		case companionapi.PathMobileUpdateAPK:
			if r.URL.Query().Get("sha256") != apkSHA {
				w.WriteHeader(http.StatusConflict)
				return
			}
			w.Header().Set("Content-Type", "application/vnd.android.package-archive")
			w.Header().Set(companionapi.HeaderAPKSHA256, apkSHA)
			w.Header().Set("ETag", fmt.Sprintf(`"%s"`, apkSHA))
			w.Header().Set("Accept-Ranges", "bytes")
			if r.Header.Get("Range") == "" {
				w.Header().Set("Content-Length", fmt.Sprintf("%d", len(apkBytes)))
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(apkBytes[:128<<10])
				if fl, ok := w.(http.Flusher); ok {
					fl.Flush()
				}
				firstOnce.Do(func() { close(halfReady) })
				select {
				case <-r.Context().Done():
				case <-gate:
				}
				return
			}
			rangeHits.Add(1)
			http.ServeContent(w, r, "trace-dev.apk", time.Unix(1700000000, 0), bytes.NewReader(apkBytes))
		default:
			http.NotFound(w, r)
		}
	})
	defer srv.Close()

	mock := &mockAppUpdater{
		info: appupdater.AppInfo{
			PackageName:               companionapi.AndroidPackageDev,
			VersionName:               "0.1.1-dev.202612170600",
			VersionCode:               179749000,
			SupportedABIs:             []string{"x86_64"},
			CertSHA256:                certSHA,
			UpdatesDir:                updatesDir,
			CanRequestPackageInstalls: false,
			SDKInt:                    36,
		},
		archive: appupdater.ArchiveInfo{
			PackageName: companionapi.AndroidPackageDev,
			VersionName: "0.1.2-dev.202612170800",
			VersionCode: 179749100,
			CertSHA256:  certSHA,
			MinSDK:      26,
		},
		canInstall: false,
	}
	appupdater.SetFactoryForTest(func() (appupdater.Updater, error) { return mock, nil })
	defer appupdater.SetFactoryForTest(nil)

	store := NewMemoryStore()
	rec := companionclient.PairingRecord{
		Node: "node-e2e", Name: "Desk-PC", Channel: "dev", FP: fp, Addrs: []string{addr}, LastAddr: addr,
	}
	_ = store.SavePairing(rec)
	_ = store.SaveToken("tok-e2e-secret-1234567890")

	a := newTestApp(store)
	cli, err := companionclient.NewClient(rec, "tok-e2e-secret-1234567890", "0.1.1-dev", "dev")
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	a.client = cli
	a.connState = pagekit.ConnConnected

	waitCond := func(desc string, cond func() bool) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if cond() {
				return
			}
			time.Sleep(15 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %s (snap=%+v)", desc, a.AppUpdateSnapshot())
	}

	// 1. Trigger check -> runs startup CleanupOldAPKs("") first and discovers update.
	a.CheckAppUpdate(true)
	waitCond("UpdateAvailable", func() bool {
		s := a.AppUpdateSnapshot()
		return s.State == pagekit.UpdateAvailable && s.Compatible
	})
	if _, err := os.Stat(staleAPK); !os.IsNotExist(err) {
		t.Fatalf("expected startup CleanupOldAPKs to remove stale APK, stat err=%v", err)
	}

	// 2. Start download, cancel mid-stream -> returns to UpdateAvailable with .part retained.
	a.StartAppUpdateDownload()
	select {
	case <-halfReady:
		time.Sleep(40 * time.Millisecond)
		a.CancelAppUpdateDownload()
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for first download half")
	}
	waitCond("UpdateAvailable after cancel with partial", func() bool {
		s := a.AppUpdateSnapshot()
		return s.State == pagekit.UpdateAvailable && s.PausedByCancel && s.HasPartial
	})

	// 3. Resume download -> hits Range endpoint, verifies SHA-256 + InspectArchive -> enters need_permission.
	a.StartAppUpdateDownload()
	waitCond("UpdateNeedPermission", func() bool {
		return a.AppUpdateSnapshot().State == pagekit.UpdateNeedPermission
	})
	if rangeHits.Load() < 1 {
		t.Fatalf("expected Range resume request, got %d", rangeHits.Load())
	}

	// 4. Open Unknown Sources settings & go background -> need_permission MUST survive backgrounding!
	a.OpenUnknownSourcesSettings()
	waitCond("OpenUnknownSourcesSettings called", func() bool {
		mock.mu.Lock()
		defer mock.mu.Unlock()
		return mock.openedSet == 1
	})
	a.SetForeground(false)
	if st := a.AppUpdateSnapshot().State; st != pagekit.UpdateNeedPermission {
		t.Fatalf("need_permission must survive backgrounding when opening system settings, got %v", st)
	}

	// 5. Grant permission in settings and return -> OnBecomeActive() auto-switches to ready_to_install and launches InstallAPK!
	mock.mu.Lock()
	mock.canInstall = true
	mock.mu.Unlock()
	a.OnBecomeActive()
	waitCond("UpdateReadyToInstall and InstallAPK launched", func() bool {
		mock.mu.Lock()
		n := len(mock.installed)
		mock.mu.Unlock()
		return a.AppUpdateSnapshot().State == pagekit.UpdateReadyToInstall && n == 1
	})
	mock.mu.Lock()
	installedPath := mock.installed[0]
	mock.mu.Unlock()
	if want := filepath.Join(updatesDir, apkSHA[:16]+".apk"); installedPath != want {
		t.Fatalf("unexpected InstallAPK path %q, want %q", installedPath, want)
	}

	// 6. WebSocket EventMobileUpdateChanged triggers an automatic re-check cleanly
	// while preserving ready_to_install when the remote SHA-256 is unchanged.
	a.dispatchEvent(companionclient.EventFrame{
		Type: companionapi.EventMobileUpdateChanged,
		Key:  apkSHA,
	})
	time.Sleep(100 * time.Millisecond)
	if st := a.AppUpdateSnapshot().State; st != pagekit.UpdateReadyToInstall {
		t.Fatalf("expected ready_to_install preserved when WS update event has same SHA-256, got %v", st)
	}
}

func TestProtocolMismatchSelfRescueGateUIAndDownload(t *testing.T) {
	updatesDir := filepath.Join(t.TempDir(), "updates")
	apkBytes := bytes.Repeat([]byte("RESCUE-APK-DATA-"), 2048)
	sum := sha256.Sum256(apkBytes)
	apkSHA := hex.EncodeToString(sum[:])
	certSHA := strings.Repeat("f", 64)

	srv, addr, fp := makeSelfSignedTLSServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case companionapi.PathMobileUpdate:
			_ = json.NewEncoder(w).Encode(companionapi.MobileUpdateResponse{
				Available:      true,
				Channel:        "dev",
				PackageName:    companionapi.AndroidPackageDev,
				VersionName:    "0.2.0-dev",
				VersionCode:    190000010,
				MinSDK:         26,
				ABIs:           []string{"x86_64"},
				SizeBytes:      int64(len(apkBytes)),
				SHA256:         apkSHA,
				CertSHA256:     certSHA,
				MinProtocol:    "2",
				TargetProtocol: "2",
			})
		case companionapi.PathMobileUpdateAPK:
			w.Header().Set(companionapi.HeaderAPKSHA256, apkSHA)
			w.Header().Set("ETag", fmt.Sprintf(`"%s"`, apkSHA))
			http.ServeContent(w, r, "trace-dev.apk", time.Unix(1700000000, 0), bytes.NewReader(apkBytes))
		default:
			http.NotFound(w, r)
		}
	})
	defer srv.Close()

	mock := &mockAppUpdater{
		info: appupdater.AppInfo{
			PackageName:               companionapi.AndroidPackageDev,
			VersionName:               "0.1.1-dev",
			VersionCode:               179749000,
			SupportedABIs:             []string{"x86_64"},
			CertSHA256:                certSHA,
			UpdatesDir:                updatesDir,
			CanRequestPackageInstalls: true,
			SDKInt:                    36,
		},
		archive: appupdater.ArchiveInfo{
			PackageName: companionapi.AndroidPackageDev,
			VersionName: "0.2.0-dev",
			VersionCode: 190000010,
			CertSHA256:  certSHA,
			MinSDK:      26,
		},
		canInstall: true,
	}
	appupdater.SetFactoryForTest(func() (appupdater.Updater, error) { return mock, nil })
	defer appupdater.SetFactoryForTest(nil)

	store := NewMemoryStore()
	_ = store.SavePairing(companionclient.PairingRecord{
		Node: "node-rescue", Name: "Upgrade-PC", Channel: "dev", FP: fp, Addrs: []string{addr}, LastAddr: addr,
	})
	_ = store.SaveToken("tok-rescue-secret-123456")

	a := newTestApp(store)
	q := newTestUpdateQueue()
	a.postUpdate = q.post

	tt := newMobileTester(a.View, 360, 800)
	pumpUntil := func(desc string, cond func() bool) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			q.drain()
			tt.Frame()
			if cond() {
				return
			}
			select {
			case <-q.notify:
			case <-time.After(15 * time.Millisecond):
			}
		}
		t.Fatalf("timed out waiting for %s (snap=%+v)", desc, a.AppUpdateSnapshot())
	}

	// Trigger protocol_mismatch disconnect -> auto-checks /api/v1/mobile/update!
	a.handleDisconnect(t.Context(), &companionclient.Error{
		Kind:           companionclient.KindProtocolMismatch,
		ServerVersion:  "0.2.0-dev",
		ServerProtocol: "2",
		ClientVersion:  "0.1.1-dev",
		ClientProtocol: "1",
		UpdateSide:     "mobile",
	})

	pumpUntil("protocol_mismatch embedded update card", func() bool {
		return a.AppUpdateSnapshot().State == pagekit.UpdateAvailable && a.AppUpdateSnapshot().Compatible
	})

	// Check 3 responsive widths on the protocol_mismatch gate with embedded update card.
	for _, sz := range [][2]int{{360, 800}, {412, 915}, {800, 1280}} {
		tt.SetSize(sz[0], sz[1])
		tt.Frame()
		for _, want := range []string{"请更新手机上的 TRACE", "从电脑直接更新手机端", "v0.2.0-dev"} {
			if !tt.HasText(want) {
				t.Fatalf("%dx%d: missing %q; got %v", sz[0], sz[1], want, tt.Texts())
			}
		}
		if _, ok := tt.Find("从电脑下载并安装更新"); !ok {
			t.Fatalf("%dx%d: missing embedded download button", sz[0], sz[1])
		}
		if _, ok := tt.Find("打开下载页"); !ok {
			t.Fatalf("%dx%d: missing fallback 打开下载页 button", sz[0], sz[1])
		}
		assertNoHorizontalOverflow(t, tt, sz[0])
	}

	// Click embedded rescue download CTA and verify full download + InstallAPK!
	tt.SetSize(412, 915)
	tt.Frame()
	if err := tt.Click("从电脑下载并安装更新"); err != nil {
		t.Fatal(err)
	}
	pumpUntil("rescue InstallAPK launched", func() bool {
		mock.mu.Lock()
		n := len(mock.installed)
		mock.mu.Unlock()
		return a.AppUpdateSnapshot().State == pagekit.UpdateReadyToInstall && n == 1
	})
	a.Shutdown()
}

func TestUpdateFailureAndCancelDuringInit(t *testing.T) {
	waitState := func(a *App, want pagekit.AppUpdateSnapshot) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			snap := a.AppUpdateSnapshot()
			if snap.State == want.State && snap.PausedByCancel == want.PausedByCancel {
				return
			}
			time.Sleep(time.Millisecond)
		}
		t.Fatalf("unexpected update state: %+v", a.AppUpdateSnapshot())
	}
	a := newTestApp(nil)
	defer a.Shutdown()
	// Hold both automatic checks until the newer one owns the result.
	a.upd.initOnce.Do(func() {})
	a.CheckAppUpdate(false)
	a.CheckAppUpdate(false)
	close(a.upd.initDone)
	waitState(a, pagekit.AppUpdateSnapshot{State: pagekit.UpdateError})
	a.RetryAppUpdate()
	waitState(a, pagekit.AppUpdateSnapshot{State: pagekit.UpdateError})
	b := newTestApp(nil)
	defer b.Shutdown()
	b.upd.initOnce.Do(func() {})
	b.upd.remote = companionapi.MobileUpdateResponse{Available: true, SHA256: strings.Repeat("a", 64)}
	b.upd.compatible = true
	b.StartAppUpdateDownload()
	b.CancelAppUpdateDownload()
	waitState(b, pagekit.AppUpdateSnapshot{State: pagekit.UpdateAvailable, PausedByCancel: true})
	close(b.upd.initDone)
}

func TestCheckAppUpdateRaceDoesNotRevertBecomeActiveOrDownloadReady(t *testing.T) {
	updatesDir := filepath.Join(t.TempDir(), "updates")
	if err := os.MkdirAll(updatesDir, 0o700); err != nil {
		t.Fatal(err)
	}
	apkBytes := bytes.Repeat([]byte("RACE-GUARD-APK-"), 1024)
	sum := sha256.Sum256(apkBytes)
	apkSHA := hex.EncodeToString(sum[:])
	certSHA := strings.Repeat("a", 64)

	var (
		gateMu       sync.Mutex
		checkEntered chan struct{}
		checkRelease chan struct{}
	)
	armGate := func() (entered <-chan struct{}, release func()) {
		ent := make(chan struct{})
		rel := make(chan struct{})
		gateMu.Lock()
		checkEntered = ent
		checkRelease = rel
		gateMu.Unlock()
		var once sync.Once
		return ent, func() {
			once.Do(func() { close(rel) })
		}
	}
	clearGate := func() {
		gateMu.Lock()
		checkEntered = nil
		checkRelease = nil
		gateMu.Unlock()
	}

	srv, addr, fp := makeSelfSignedTLSServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case companionapi.PathMobileUpdate:
			gateMu.Lock()
			ent := checkEntered
			rel := checkRelease
			checkEntered = nil
			gateMu.Unlock()
			if ent != nil {
				close(ent)
			}
			if rel != nil {
				select {
				case <-rel:
				case <-r.Context().Done():
					return
				}
			}
			_ = json.NewEncoder(w).Encode(companionapi.MobileUpdateResponse{
				Available:   true,
				Channel:     "dev",
				PackageName: companionapi.AndroidPackageDev,
				VersionName: "0.1.2-dev.202612170900",
				VersionCode: 179749200,
				MinSDK:      26,
				ABIs:        []string{"x86_64"},
				SizeBytes:   int64(len(apkBytes)),
				SHA256:      apkSHA,
				CertSHA256:  certSHA,
			})
		case companionapi.PathMobileUpdateAPK:
			w.Header().Set(companionapi.HeaderAPKSHA256, apkSHA)
			w.Header().Set("ETag", fmt.Sprintf(`"%s"`, apkSHA))
			http.ServeContent(w, r, "trace-dev.apk", time.Unix(1700000000, 0), bytes.NewReader(apkBytes))
		default:
			http.NotFound(w, r)
		}
	})
	defer srv.Close()

	mock := &mockAppUpdater{
		info: appupdater.AppInfo{
			PackageName:               companionapi.AndroidPackageDev,
			VersionName:               "0.1.1-dev.202612170600",
			VersionCode:               179749000,
			SupportedABIs:             []string{"x86_64"},
			CertSHA256:                certSHA,
			UpdatesDir:                updatesDir,
			CanRequestPackageInstalls: false,
			SDKInt:                    36,
		},
		archive: appupdater.ArchiveInfo{
			PackageName: companionapi.AndroidPackageDev,
			VersionName: "0.1.2-dev.202612170900",
			VersionCode: 179749200,
			CertSHA256:  certSHA,
			MinSDK:      26,
		},
		canInstall: false,
	}
	appupdater.SetFactoryForTest(func() (appupdater.Updater, error) { return mock, nil })
	defer appupdater.SetFactoryForTest(nil)

	store := NewMemoryStore()
	rec := companionclient.PairingRecord{
		Node: "node-race", Name: "Race-PC", Channel: "dev", FP: fp, Addrs: []string{addr}, LastAddr: addr,
	}
	_ = store.SavePairing(rec)
	_ = store.SaveToken("tok-race-secret-1234567890")

	a := newTestApp(store)
	cli, err := companionclient.NewClient(rec, "tok-race-secret-1234567890", "0.1.1-dev", "dev")
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	a.client = cli
	a.connState = pagekit.ConnConnected

	waitCond := func(desc string, cond func() bool) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if cond() {
				return
			}
			time.Sleep(15 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %s (snap=%+v)", desc, a.AppUpdateSnapshot())
	}

	// Case A: In-flight CheckAppUpdate(false) during UpdateNeedPermission must NOT
	// revert UpdateReadyToInstall promoted concurrently by OnBecomeActive().
	a.CheckAppUpdate(true)
	waitCond("initial UpdateAvailable", func() bool {
		return a.AppUpdateSnapshot().State == pagekit.UpdateAvailable && a.AppUpdateSnapshot().Compatible
	})
	a.StartAppUpdateDownload()
	waitCond("UpdateNeedPermission", func() bool {
		return a.AppUpdateSnapshot().State == pagekit.UpdateNeedPermission
	})

	entA, relA := armGate()
	defer relA()
	a.CheckAppUpdate(false)
	select {
	case <-entA:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Case A check HTTP request")
	}

	// Promote to UpdateReadyToInstall via OnBecomeActive while CheckAppUpdate(false) is still in flight.
	mock.mu.Lock()
	mock.canInstall = true
	mock.mu.Unlock()
	a.OnBecomeActive()
	waitCond("UpdateReadyToInstall via OnBecomeActive", func() bool {
		mock.mu.Lock()
		n := len(mock.installed)
		mock.mu.Unlock()
		return a.AppUpdateSnapshot().State == pagekit.UpdateReadyToInstall && n == 1
	})

	// Now release the in-flight CheckAppUpdate(false) and ensure state stays UpdateReadyToInstall.
	relA()
	clearGate()
	time.Sleep(100 * time.Millisecond)
	if st := a.AppUpdateSnapshot().State; st != pagekit.UpdateReadyToInstall {
		t.Fatalf("in-flight CheckAppUpdate(false) reverted state to %v, want UpdateReadyToInstall", st)
	}

	// Case B: An older in-flight CheckAppUpdate(false) started while UpdateAvailable
	// must NOT overwrite UpdateNeedPermission produced by a subsequent download.
	a.upd.mu.Lock()
	a.upd.state = pagekit.UpdateAvailable
	a.upd.downloadedAPKPath = ""
	a.upd.downloadedAPKSHA = ""
	a.upd.mu.Unlock()
	mock.mu.Lock()
	mock.canInstall = false
	mock.mu.Unlock()

	entB, relB := armGate()
	defer relB()
	a.CheckAppUpdate(false)
	select {
	case <-entB:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Case B check HTTP request")
	}

	// Start download while old CheckAppUpdate(false) is still blocked.
	a.StartAppUpdateDownload()
	waitCond("UpdateNeedPermission from download", func() bool {
		return a.AppUpdateSnapshot().State == pagekit.UpdateNeedPermission
	})

	// Release old CheckAppUpdate(false): checkGen/dlGen guard must discard stale result.
	relB()
	clearGate()
	time.Sleep(100 * time.Millisecond)
	if st := a.AppUpdateSnapshot().State; st != pagekit.UpdateNeedPermission {
		t.Fatalf("stale CheckAppUpdate(false) overwrote download state to %v, want UpdateNeedPermission", st)
	}
}

func TestCancelOrBackgroundDuringVerificationSkipsInstallAPK(t *testing.T) {
	updatesDir := filepath.Join(t.TempDir(), "updates")
	apkBytes := bytes.Repeat([]byte("VERIFY-CANCEL-APK-"), 1024)
	sum := sha256.Sum256(apkBytes)
	apkSHA := hex.EncodeToString(sum[:])
	certSHA := strings.Repeat("b", 64)

	srv, addr, fp := makeSelfSignedTLSServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case companionapi.PathMobileUpdate:
			_ = json.NewEncoder(w).Encode(companionapi.MobileUpdateResponse{
				Available:   true,
				Channel:     "dev",
				PackageName: companionapi.AndroidPackageDev,
				VersionName: "0.1.2-dev.202612170930",
				VersionCode: 179749300,
				MinSDK:      26,
				ABIs:        []string{"x86_64"},
				SizeBytes:   int64(len(apkBytes)),
				SHA256:      apkSHA,
				CertSHA256:  certSHA,
			})
		case companionapi.PathMobileUpdateAPK:
			w.Header().Set(companionapi.HeaderAPKSHA256, apkSHA)
			w.Header().Set("ETag", fmt.Sprintf(`"%s"`, apkSHA))
			http.ServeContent(w, r, "trace-dev.apk", time.Unix(1700000000, 0), bytes.NewReader(apkBytes))
		default:
			http.NotFound(w, r)
		}
	})
	defer srv.Close()

	inspectEntered := make(chan struct{})
	inspectRelease := make(chan struct{})
	var relOnce sync.Once
	releaseInspect := func() { relOnce.Do(func() { close(inspectRelease) }) }
	defer releaseInspect()

	mock := &mockAppUpdater{
		info: appupdater.AppInfo{
			PackageName:               companionapi.AndroidPackageDev,
			VersionName:               "0.1.1-dev.202612170600",
			VersionCode:               179749000,
			SupportedABIs:             []string{"x86_64"},
			CertSHA256:                certSHA,
			UpdatesDir:                updatesDir,
			CanRequestPackageInstalls: true,
			SDKInt:                    36,
		},
		archive: appupdater.ArchiveInfo{
			PackageName: companionapi.AndroidPackageDev,
			VersionName: "0.1.2-dev.202612170930",
			VersionCode: 179749300,
			CertSHA256:  certSHA,
			MinSDK:      26,
		},
		onInspect: func() {
			close(inspectEntered)
			<-inspectRelease
		},
		canInstall: true,
	}
	appupdater.SetFactoryForTest(func() (appupdater.Updater, error) { return mock, nil })
	defer appupdater.SetFactoryForTest(nil)

	store := NewMemoryStore()
	rec := companionclient.PairingRecord{
		Node: "node-bg", Name: "BG-PC", Channel: "dev", FP: fp, Addrs: []string{addr}, LastAddr: addr,
	}
	_ = store.SavePairing(rec)
	_ = store.SaveToken("tok-bg-secret-1234567890")

	a := newTestApp(store)
	cli, err := companionclient.NewClient(rec, "tok-bg-secret-1234567890", "0.1.1-dev", "dev")
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	a.client = cli
	a.connState = pagekit.ConnConnected

	waitCond := func(desc string, cond func() bool) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if cond() {
				return
			}
			time.Sleep(15 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %s (snap=%+v)", desc, a.AppUpdateSnapshot())
	}

	a.CheckAppUpdate(true)
	waitCond("UpdateAvailable", func() bool {
		return a.AppUpdateSnapshot().State == pagekit.UpdateAvailable && a.AppUpdateSnapshot().Compatible
	})

	a.StartAppUpdateDownload()
	select {
	case <-inspectEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for InspectArchive during verification")
	}

	// Simulate app going to background while InspectArchive is running.
	a.SetForeground(false)
	releaseInspect()

	// Verified APK is still retained as UpdateReadyToInstall, but InstallAPK must NOT launch in background!
	waitCond("UpdateReadyToInstall without background InstallAPK", func() bool {
		return a.AppUpdateSnapshot().State == pagekit.UpdateReadyToInstall
	})
	time.Sleep(80 * time.Millisecond)
	mock.mu.Lock()
	installedCount := len(mock.installed)
	mock.mu.Unlock()
	if installedCount != 0 {
		t.Fatalf("InstallAPK must NOT be invoked after backgrounding/cancel during verification, got %d call(s)", installedCount)
	}
}
