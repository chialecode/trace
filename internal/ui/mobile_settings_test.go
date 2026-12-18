package ui

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"trace.invalid/trace/internal/companion"
	"trace.invalid/trace/internal/companionapi"
	"trace.invalid/trace/internal/service"
	"trace.invalid/trace/internal/uistate"
)

type fakeCompanionAPI struct {
	snap       companion.StatusSnapshot
	applyErr   error
	applyCalls []struct {
		enabled bool
		port    int
	}
	startCalls      int
	cancelCalls     int
	approvedIDs     []string
	rejectedIDs     []string
	renamed         map[string]string
	revokedIDs      []string
	resetCalls      int
	importedPaths   []string
	importErr       error
	refreshAPKCalls int
	removeAPKCalls  int
	removeAPKErr    error
	fallbackBundled *companion.MobileAPKStatus
}

func newFakeCompanionAPI() *fakeCompanionAPI {
	return &fakeCompanionAPI{
		snap: companion.StatusSnapshot{
			Supported:    true,
			Enabled:      false,
			Running:      false,
			Port:         companionapi.DefaultStablePort,
			DefaultPort:  companionapi.DefaultStablePort,
			Channel:      companionapi.ChannelStable,
			NodeID:       "node-test-01",
			NodeName:     "DeskPC",
			IdentityCode: "A1B2-C3D4-E5F6-0718",
			CloseAction:  "tray",
		},
		renamed: map[string]string{},
	}
}

func (f *fakeCompanionAPI) Status() companion.StatusSnapshot { return f.snap }

func (f *fakeCompanionAPI) ApplySettings(enabled bool, port int) error {
	f.applyCalls = append(f.applyCalls, struct {
		enabled bool
		port    int
	}{enabled: enabled, port: port})
	if f.applyErr != nil {
		f.snap.Enabled = false
		f.snap.Running = false
		f.snap.ListenAddrs = nil
		return f.applyErr
	}
	f.snap.Enabled = enabled
	f.snap.Running = enabled
	f.snap.Port = port
	if enabled {
		f.snap.ListenAddrs = []string{"192.168.1.24"}
	} else {
		f.snap.ListenAddrs = nil
		f.snap.ActivePairing = nil
		f.snap.PendingPairs = nil
		f.snap.SleepInhibited = false
	}
	return nil
}

func (f *fakeCompanionAPI) SetPreventSleep(enabled bool) {
	f.snap.PreventSleep = enabled
	hasOnline := false
	for _, d := range f.snap.Devices {
		if d.Online {
			hasOnline = true
			break
		}
	}
	f.snap.SleepInhibited = f.snap.Running && enabled && hasOnline
}

func (f *fakeCompanionAPI) StartPairing() (companion.PairingSessionInfo, error) {
	f.startCalls++
	payload, _ := companionapi.EncodePairPayload(companionapi.PairPayload{
		Version:     companionapi.PairPayloadVersion,
		Node:        f.snap.NodeID,
		Name:        f.snap.NodeName,
		Channel:     f.snap.Channel,
		Fingerprint: strings.Repeat("a", 64),
		Addrs:       []string{"192.168.1.24"},
		Port:        f.snap.Port,
		Code:        "0123456789abcdef0123456789abcdef",
	})
	sess := companion.PairingSessionInfo{
		Payload:      payload,
		ShortCode:    "ABCD-2345",
		IdentityCode: f.snap.IdentityCode,
		Addrs:        []string{"192.168.1.24"},
		Port:         f.snap.Port,
		ExpiresAt:    time.Now().Add(5 * time.Minute).UTC().Format(time.RFC3339),
	}
	f.snap.ActivePairing = &sess
	return sess, nil
}

func (f *fakeCompanionAPI) CancelPairing() {
	f.cancelCalls++
	f.snap.ActivePairing = nil
}

func (f *fakeCompanionAPI) ApprovePairing(pairID string) (companion.DeviceSummary, error) {
	f.approvedIDs = append(f.approvedIDs, pairID)
	dev := companion.DeviceSummary{
		ID:       "dev-new-1",
		Name:     "我的 Android 手机",
		Model:    "Pixel 9",
		Platform: "android",
		Online:   true,
		LastAddr: "192.168.1.50",
	}
	f.snap.PendingPairs = nil
	f.snap.ActivePairing = nil
	f.snap.Devices = append(f.snap.Devices, dev)
	return dev, nil
}

func (f *fakeCompanionAPI) RejectPairing(pairID string) error {
	f.rejectedIDs = append(f.rejectedIDs, pairID)
	f.snap.PendingPairs = nil
	return nil
}

func (f *fakeCompanionAPI) RenameDevice(deviceID, newName string) error {
	f.renamed[deviceID] = newName
	for i := range f.snap.Devices {
		if f.snap.Devices[i].ID == deviceID {
			f.snap.Devices[i].Name = newName
		}
	}
	return nil
}

func (f *fakeCompanionAPI) RevokeDevice(deviceID string) error {
	f.revokedIDs = append(f.revokedIDs, deviceID)
	out := f.snap.Devices[:0]
	for _, d := range f.snap.Devices {
		if d.ID != deviceID {
			out = append(out, d)
		}
	}
	f.snap.Devices = out
	return nil
}

func (f *fakeCompanionAPI) ResetIdentity() error {
	f.resetCalls++
	f.snap.Devices = nil
	f.snap.IdentityCode = "1111-2222-3333-4444"
	return nil
}

func (f *fakeCompanionAPI) ImportMobileAPK(srcPath string) (companion.MobileAPKStatus, error) {
	f.importedPaths = append(f.importedPaths, srcPath)
	if f.importErr != nil {
		return companion.MobileAPKStatus{}, f.importErr
	}
	st := companion.MobileAPKStatus{
		Source:      companion.APKSourceImported,
		Channel:     f.snap.Channel,
		PackageName: companionapi.AndroidPackageStable,
		VersionName: "0.1.2",
		VersionCode: 1002,
		MinSDK:      26,
		ABIs:        []string{"arm64-v8a", "x86_64"},
		SizeBytes:   18_400_000,
		SHA256:      strings.Repeat("12", 32),
		CertSHA256:  strings.Repeat("34", 32),
		FileName:    "trace-0.1.2-1002-12121212.apk",
		UpdatedAt:   time.Now().UTC().Format(time.RFC3339),
	}
	f.snap.MobileAPK = &st
	return st, nil
}

func (f *fakeCompanionAPI) RefreshMobileAPK() *companion.MobileAPKStatus {
	f.refreshAPKCalls++
	return f.snap.MobileAPK
}

func (f *fakeCompanionAPI) RemoveImportedMobileAPK() error {
	f.removeAPKCalls++
	if f.removeAPKErr != nil {
		return f.removeAPKErr
	}
	f.snap.MobileAPK = f.fallbackBundled
	return nil
}

func TestMobileSettingsTogglePortPairingAndDevices(t *testing.T) {
	t.Parallel()
	app, _, cleanup := newTestUIApp(t)
	defer cleanup()
	fake := newFakeCompanionAPI()
	app.BindCompanion(fake)
	app.SettingsCategory = "mobile"
	app.Navigate(RouteSettings)

	tt := newTestTester(app.View, 1280, 860)
	settle(tt, 2)
	if !tt.HasText("允许手机连接") {
		t.Fatalf("expected master switch text on Settings › 移动端")
	}
	if _, ok := tt.Find("添加手机"); !ok {
		t.Fatalf("expected 添加手机 button")
	}

	// Toggle master switch on.
	if err := tt.Click("允许手机连接开关"); err != nil {
		t.Fatalf("click master switch: %v", err)
	}
	settle(tt, 2)
	if !fake.snap.Enabled || !app.DraftSettings.Companion.Enabled {
		t.Fatalf("expected companion enabled in manager and draft settings")
	}
	if !tt.HasText("正在监听 192.168.1.24:47381") {
		t.Fatalf("expected listening status text after enabling; texts=%v", tt.Texts())
	}

	// Toggle prevent-sleep switch on and verify persistence + active hint when phone online.
	if fake.snap.PreventSleep || app.DraftSettings.Companion.PreventSleep {
		t.Fatalf("expected preventSleep off by default")
	}
	if err := tt.Click("手机连接时阻止电脑睡眠开关"); err != nil {
		t.Fatalf("click prevent sleep switch: %v", err)
	}
	settle(tt, 2)
	if !fake.snap.PreventSleep || !app.DraftSettings.Companion.PreventSleep {
		t.Fatalf("expected preventSleep enabled in manager and draft settings")
	}
	if err := tt.Click("手机连接时阻止电脑睡眠开关"); err != nil {
		t.Fatalf("toggle prevent sleep switch off: %v", err)
	}
	settle(tt, 2)
	if fake.snap.PreventSleep || app.DraftSettings.Companion.PreventSleep {
		t.Fatalf("expected preventSleep disabled again")
	}

	// Port busy failure keeps companion disabled.
	fake.applyErr = errors.New("端口 47389 已被其他程序占用")
	app.Mobile.PortInput = "47389"
	if err := tt.Click("应用移动端端口"); err != nil {
		t.Fatalf("click apply port: %v", err)
	}
	settle(tt, 2)
	if app.Mobile.Err == "" {
		t.Fatalf("expected error banner on port busy")
	}
	if app.DraftSettings.Companion.Enabled {
		t.Fatalf("expected companion disabled in settings after bind error")
	}

	// Recover with valid port and re-enable.
	fake.applyErr = nil
	app.Mobile.PortInput = "47381"
	if err := tt.Click("应用移动端端口"); err != nil {
		t.Fatalf("click apply port recover: %v", err)
	}
	settle(tt, 2)
	if err := tt.Click("允许手机连接开关"); err != nil {
		t.Fatalf("re-enable companion: %v", err)
	}
	settle(tt, 2)

	// Open pairing QR dialog.
	if err := tt.Click("添加手机"); err != nil {
		t.Fatalf("click 添加手机: %v", err)
	}
	settle(tt, 2)
	if !app.Mobile.PairDialogOpen || app.Mobile.PairQRBitmap == nil {
		t.Fatalf("expected pairing QR dialog open with rendered QR bitmap")
	}
	_, okQR := tt.Find("移动端配对二维码")
	hasID := tt.HasText("A1B2-C3D4-E5F6-0718")
	hasCode := tt.HasText("ABCD-2345")
	if !okQR || !hasID || !hasCode {
		t.Fatalf("expected QR image, identity code, and short code in dialog (okQR=%v hasID=%v hasCode=%v texts=%v)", okQR, hasID, hasCode, tt.Texts())
	}

	// Simulate incoming phone pairing request -> desktop confirmation dialog.
	fake.snap.PendingPairs = []companion.PendingPairInfo{{
		PairID:     "pair-1",
		DeviceName: "我的 Android 手机",
		Model:      "Pixel 9",
		Platform:   "android",
		RemoteAddr: "192.168.1.50",
		ExpiresAt:  time.Now().Add(2 * time.Minute).UTC().Format(time.RFC3339),
	}}
	settle(tt, 2)
	if !tt.HasText("允许『我的 Android 手机』连接这台电脑？") {
		t.Fatalf("expected desktop confirmation prompt")
	}
	if err := tt.Click("允许手机连接"); err != nil {
		t.Fatalf("click approve pairing: %v", err)
	}
	settle(tt, 2)
	if len(fake.approvedIDs) != 1 || fake.approvedIDs[0] != "pair-1" {
		t.Fatalf("approvedIDs = %v, want [pair-1]", fake.approvedIDs)
	}
	if _, ok := tt.Find("已配对手机：我的 Android 手机"); !ok {
		t.Fatalf("expected newly paired device row")
	}

	// Rename device.
	if err := tt.Click("改名手机：我的 Android 手机"); err != nil {
		t.Fatalf("click rename: %v", err)
	}
	settle(tt, 2)
	app.Mobile.RenameInput = "主力机"
	if err := tt.Click("保存手机名称"); err != nil {
		t.Fatalf("click save rename: %v", err)
	}
	settle(tt, 2)
	if fake.renamed["dev-new-1"] != "主力机" {
		t.Fatalf("renamed = %v, want 主力机", fake.renamed)
	}

	// Revoke device via inline confirmation.
	if err := tt.Click("移除手机：主力机"); err != nil {
		t.Fatalf("click revoke: %v", err)
	}
	settle(tt, 2)
	if err := tt.Click("确认移除手机"); err != nil {
		t.Fatalf("click confirm revoke: %v", err)
	}
	settle(tt, 2)
	if len(fake.revokedIDs) != 1 || fake.revokedIDs[0] != "dev-new-1" {
		t.Fatalf("revokedIDs = %v, want [dev-new-1]", fake.revokedIDs)
	}

	// Reset identity via inline confirmation.
	if err := tt.Click("重置移动端身份"); err != nil {
		t.Fatalf("click reset identity: %v", err)
	}
	settle(tt, 2)
	if err := tt.Click("确认重置移动端身份"); err != nil {
		t.Fatalf("click confirm reset: %v", err)
	}
	settle(tt, 2)
	if fake.resetCalls != 1 {
		t.Fatalf("resetCalls = %d, want 1", fake.resetCalls)
	}
}

func TestMobileFeedSeenEventSyncsDesktopHomeBaseline(t *testing.T) {
	t.Parallel()
	app, _, cleanup := newTestUIApp(t)
	defer cleanup()
	if _, err := app.backend.ImportCookie(context.Background(), "SESSDATA=fixture; DedeUserID=12345", ""); err != nil {
		t.Fatal(err)
	}
	app.CompleteLogin()
	if _, err := app.backend.MutateUIState(func(st *uistate.State) {
		st.HomeSeen = map[string]int64{"sub-1": 100}
	}); err != nil {
		t.Fatalf("MutateUIState: %v", err)
	}
	app.RestartHomeSession()
	app.Navigate(RouteHome)
	if app.homeSeenLocal["sub-1"] != 100 {
		t.Fatalf("initial homeSeenLocal = %v, want 100", app.homeSeenLocal["sub-1"])
	}

	// Simulate phone calling POST /api/v1/feed/seen for sub-1.
	if _, err := app.backend.MutateUIState(func(st *uistate.State) {
		st.HomeSeen["sub-1"] = 999
	}); err != nil {
		t.Fatalf("MutateUIState phone seen: %v", err)
	}
	app.handleBackendEvent(service.Event{
		Type:    service.EventLibraryChanged,
		Message: "feed_seen:sub-1",
	})
	if app.homeSeenLocal["sub-1"] != 999 {
		t.Fatalf("synced homeSeenLocal = %d, want 999", app.homeSeenLocal["sub-1"])
	}
}

type blockingCompanionAPI struct {
	*fakeCompanionAPI
	mu   sync.Mutex
	gate chan struct{}
}

func (b *blockingCompanionAPI) Status() companion.StatusSnapshot {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.fakeCompanionAPI.Status()
}

func (b *blockingCompanionAPI) ApplySettings(enabled bool, port int) error {
	<-b.gate
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.fakeCompanionAPI.ApplySettings(enabled, port)
}

func (b *blockingCompanionAPI) RevokeDevice(deviceID string) error {
	<-b.gate
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.fakeCompanionAPI.RevokeDevice(deviceID)
}

func (b *blockingCompanionAPI) ResetIdentity() error {
	<-b.gate
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.fakeCompanionAPI.ResetIdentity()
}

func (b *blockingCompanionAPI) ApprovePairing(pairID string) (companion.DeviceSummary, error) {
	<-b.gate
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.fakeCompanionAPI.ApprovePairing(pairID)
}

func (b *blockingCompanionAPI) ImportMobileAPK(srcPath string) (companion.MobileAPKStatus, error) {
	<-b.gate
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.fakeCompanionAPI.ImportMobileAPK(srcPath)
}

func (b *blockingCompanionAPI) RefreshMobileAPK() *companion.MobileAPKStatus {
	<-b.gate
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.fakeCompanionAPI.RefreshMobileAPK()
}

func (b *blockingCompanionAPI) RemoveImportedMobileAPK() error {
	<-b.gate
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.fakeCompanionAPI.RemoveImportedMobileAPK()
}

// TestMobileSettingsBlockingActionsNeverStallBoundUIThread verifies that
// companion lifecycle actions (ApplySettings, RevokeDevice, ResetIdentity,
// ApprovePairing) execute off the UI main thread when BindEventLoop is attached.
func TestMobileSettingsBlockingActionsNeverStallBoundUIThread(t *testing.T) {
	t.Parallel()
	app, _, cleanup := newTestUIApp(t)
	defer cleanup()

	gate := make(chan struct{})
	closed := false
	t.Cleanup(func() {
		if !closed {
			close(gate)
		}
	})
	fake := newFakeCompanionAPI()
	fake.snap.Devices = []companion.DeviceSummary{{ID: "dev-1", Name: "Phone"}}
	fake.snap.PendingPairs = []companion.PendingPairInfo{{PairID: "pair-1", DeviceName: "Phone2"}}
	blocking := &blockingCompanionAPI{fakeCompanionAPI: fake, gate: gate}
	app.BindCompanion(blocking)

	mainQueue := make(chan func(), 32)
	app.BindEventLoop(func(fn func()) { mainQueue <- fn })

	done := make(chan struct{})
	go func() {
		defer close(done)
		app.toggleCompanionEnabled(true, fake.Status())
		app.revokeCompanionDevice("dev-1", "Phone")
		app.resetCompanionIdentity()
		app.approveCompanionPairing("pair-1")
	}()
	select {
	case <-done:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("companion settings actions blocked the UI main thread")
	}
	if app.hasForegroundPending() {
		t.Fatal("companion-* background actions should not trigger top-bar foreground loading banner")
	}

	closed = true
	close(gate)

	// Drain all 4 completion callbacks onto the UI thread.
	for i := 0; i < 4; i++ {
		select {
		case fn := <-mainQueue:
			fn()
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for companion action callback %d/4", i+1)
		}
	}
	if len(fake.applyCalls) != 1 || len(fake.revokedIDs) != 1 || fake.resetCalls != 1 || len(fake.approvedIDs) != 1 {
		t.Fatalf("unexpected companion call counts: apply=%d revoke=%d reset=%d approve=%d",
			len(fake.applyCalls), len(fake.revokedIDs), fake.resetCalls, len(fake.approvedIDs))
	}
}

func TestMobileSettingsAPKCardImportRefreshRemoveAndAsync(t *testing.T) {
	t.Parallel()
	app, _, cleanup := newTestUIApp(t)
	defer cleanup()
	fake := newFakeCompanionAPI()
	app.BindCompanion(fake)

	var gotDialogOpts []FileDialogOptions
	pickedPath := `C:\mock\trace-mobile.apk`
	app.BindFileDialog(func(opts FileDialogOptions) (string, error) {
		gotDialogOpts = append(gotDialogOpts, opts)
		return pickedPath, nil
	})
	app.SettingsCategory = "mobile"
	app.Navigate(RouteSettings)

	tt := newTestTester(app.View, 1000, 860)
	settle(tt, 2)
	if _, ok := tt.Find("手机端安装包卡片"); !ok {
		t.Fatal("expected 手机端安装包卡片")
	}
	if !tt.HasText("尚未发现当前通道的手机端安装包") {
		t.Fatal("expected empty APK hint when no APK is hosted")
	}
	if _, ok := tt.Find("移除已导入手机端安装包"); ok {
		t.Fatal("expected 移除已导入 button to be hidden when no APK is hosted")
	}

	// Click 导入 APK… -> opens .apk file dialog -> imports APK -> renders metadata & remove button.
	if err := tt.Click("导入手机端 APK"); err != nil {
		t.Fatalf("click import apk: %v", err)
	}
	settle(tt, 3)
	if len(gotDialogOpts) != 1 || gotDialogOpts[0].Kind != FileDialogOpenFile || len(gotDialogOpts[0].Filters) == 0 || gotDialogOpts[0].Filters[0].Extensions[0] != "apk" {
		t.Fatalf("unexpected APK file dialog opts: %+v", gotDialogOpts)
	}
	if len(fake.importedPaths) != 1 || fake.importedPaths[0] != pickedPath {
		t.Fatalf("importedPaths = %v", fake.importedPaths)
	}
	if !tt.HasText("v0.1.2（versionCode 1002）") || !tt.HasText("已导入") {
		t.Fatalf("expected imported APK metadata; texts=%v", tt.Texts())
	}
	if _, ok := tt.Find("移除已导入手机端安装包"); !ok {
		t.Fatal("expected 移除已导入 button to appear for imported APK")
	}

	// Click 刷新.
	if err := tt.Click("刷新手机端安装包"); err != nil {
		t.Fatalf("click refresh apk: %v", err)
	}
	settle(tt, 2)
	if fake.refreshAPKCalls != 1 {
		t.Fatalf("refreshAPKCalls = %d, want 1", fake.refreshAPKCalls)
	}

	// Remove imported APK -> falls back to bundled APK -> hides 移除已导入 button.
	fake.fallbackBundled = &companion.MobileAPKStatus{
		Source:      companion.APKSourceBundled,
		Channel:     companionapi.ChannelStable,
		PackageName: companionapi.AndroidPackageStable,
		VersionName: "0.1.1",
		VersionCode: 1001,
		ABIs:        []string{"arm64-v8a"},
		SizeBytes:   14_000_000,
		SHA256:      strings.Repeat("aa", 32),
		CertSHA256:  strings.Repeat("bb", 32),
		FileName:    "trace-0.1.1.apk",
	}
	if err := tt.Click("移除已导入手机端安装包"); err != nil {
		t.Fatalf("click remove imported apk: %v", err)
	}
	settle(tt, 2)
	if fake.removeAPKCalls != 1 {
		t.Fatalf("removeAPKCalls = %d, want 1", fake.removeAPKCalls)
	}
	if !tt.HasText("v0.1.1（versionCode 1001）") || !tt.HasText("随程序附带") {
		t.Fatalf("expected bundled fallback APK metadata; texts=%v", tt.Texts())
	}
	if _, ok := tt.Find("移除已导入手机端安装包"); ok {
		t.Fatal("expected 移除已导入 button to be hidden when source is bundled")
	}

	// Error handling on cross-channel import.
	fake.importErr = errors.New("通道不匹配：所选安装包为开发版")
	if err := tt.Click("导入手机端 APK"); err != nil {
		t.Fatalf("click import error case: %v", err)
	}
	settle(tt, 2)
	if !strings.Contains(app.Mobile.APKErr, "通道不匹配") {
		t.Fatalf("expected APKErr to show channel mismatch, got %q", app.Mobile.APKErr)
	}

	// Responsive width render check (720 / 1000 / 1280).
	for _, w := range []int{720, 1000, 1280} {
		rt := newTestTester(app.View, w, 860)
		settle(rt, 2)
		if _, ok := rt.Find("手机端安装包卡片"); !ok {
			t.Fatalf("missing APK card at width %d", w)
		}
	}
}

func TestMobileSettingsAPKActionsNeverBlockUIThread(t *testing.T) {
	t.Parallel()
	app, _, cleanup := newTestUIApp(t)
	defer cleanup()

	gate := make(chan struct{})
	closed := false
	t.Cleanup(func() {
		if !closed {
			close(gate)
		}
	})
	fake := newFakeCompanionAPI()
	blocking := &blockingCompanionAPI{fakeCompanionAPI: fake, gate: gate}
	app.BindCompanion(blocking)

	mainQueue := make(chan func(), 32)
	app.BindEventLoop(func(fn func()) { mainQueue <- fn })

	done := make(chan struct{})
	go func() {
		defer close(done)
		app.importCompanionMobileAPK(`C:\mock\a.apk`)
		app.refreshCompanionMobileAPK()
		app.removeCompanionMobileAPK()
	}()
	select {
	case <-done:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("mobile APK actions blocked the UI main thread")
	}
	if app.hasForegroundPending() {
		t.Fatal("companion-apk-* background actions must not trigger foreground top-bar loading banner")
	}
	closed = true
	close(gate)
	for i := 0; i < 3; i++ {
		select {
		case fn := <-mainQueue:
			fn()
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for APK action callback %d/3", i+1)
		}
	}
	if len(fake.importedPaths) != 1 || fake.refreshAPKCalls != 1 || fake.removeAPKCalls != 1 {
		t.Fatalf("unexpected APK call counts: import=%d refresh=%d remove=%d",
			len(fake.importedPaths), fake.refreshAPKCalls, fake.removeAPKCalls)
	}
}
