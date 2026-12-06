package ui

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chialecode/trace/internal/download"
	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/service"
	"github.com/chialecode/trace/internal/subscription"
	"github.com/egoist/mygo/ui"
)

func buildUITestMP4(t *testing.T, frames int) []byte {
	t.Helper()
	dir := t.TempDir()
	vBytes, err := download.BuildSyntheticVideoM4S(frames, 30)
	if err != nil {
		t.Fatalf("BuildSyntheticVideoM4S: %v", err)
	}
	aBytes, err := download.BuildSyntheticAudioM4S(94)
	if err != nil {
		t.Fatalf("BuildSyntheticAudioM4S: %v", err)
	}
	vPath := filepath.Join(dir, "v.m4s")
	aPath := filepath.Join(dir, "a.m4s")
	outPath := filepath.Join(dir, "out.mp4")
	if err := os.WriteFile(vPath, vBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(aPath, aBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := download.MuxDASHFiles(vPath, aPath, outPath); err != nil {
		t.Fatalf("MuxDASHFiles: %v", err)
	}
	raw, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func writeUITestFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func bindTestUIQueue(app *App) (chan func(), func(), func()) {
	queue := make(chan func(), 256)
	app.BindEventLoop(func(fn func()) {
		if fn == nil {
			return
		}
		select {
		case queue <- fn:
		default:
		}
	})
	drain := func() {
		for {
			select {
			case fn := <-queue:
				fn()
			default:
				return
			}
		}
	}
	waitIdle := func() {
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			drain()
			app.bgRefreshMu.Lock()
			busy := app.bgRefreshRunning || app.bgRefreshPending || app.bgRefreshApplyQueued
			app.bgRefreshMu.Unlock()
			if !busy {
				drain()
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	return queue, drain, waitIdle
}

func waitLocalImportJobStatus(t *testing.T, app *App, drain func(), jobID, want string) service.TransferJob {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if drain != nil {
			drain()
		}
		app.refreshTransferJobs()
		if job, ok := app.transferJob(jobID); ok && !job.Active() {
			if drain != nil {
				drain()
			}
			app.onLocalImportTransferUpdated(jobID)
			if job.Status != want {
				t.Fatalf("local import job %s: status=%q want %q, err=%q", jobID, job.Status, want, job.Error)
			}
			return job
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("local import job %s did not reach %q", jobID, want)
	return service.TransferJob{}
}

func TestLocalImportedItemUICompatibility(t *testing.T) {
	t.Parallel()
	app, _, cleanup := newTestUIApp(t)
	defer cleanup()

	// 1. Validate safe local_* / unknown author keys and rejection of unsafe segments.
	if s, uid, ok := parseLocalLibraryAuthorKey("bilibili:local_a1b2c3d4"); !ok || string(s) != "bilibili" || uid != "local_a1b2c3d4" {
		t.Fatalf("expected valid local_* author ref, got site=%q uid=%q ok=%v", s, uid, ok)
	}
	if s, uid, ok := parseLocalLibraryAuthorKey("bilibili:unknown"); !ok || string(s) != "bilibili" || uid != "unknown" {
		t.Fatalf("expected valid unknown author ref, got site=%q uid=%q ok=%v", s, uid, ok)
	}
	if _, _, ok := parseLocalLibraryAuthorKey("bilibili:local_../escape"); ok {
		t.Fatal("unsafe traversal local_* key must be rejected")
	}

	// Sign in with mock cookie so library queries succeed.
	if _, err := app.backend.ImportCookie(context.Background(), "SESSDATA=fixture; DedeUserID=12345", ""); err != nil {
		t.Fatalf("ImportCookie: %v", err)
	}
	app.CompleteLogin()

	// Seed two synthetic local-imported items into the real library:
	// 1) local_* author bucket, Mid == 0, synthetic legacy_* ID, empty URL
	// 2) real BVID item (positive control for 本机详情更多 and UID rendering)
	srcRoot := t.TempDir()
	mp4Bytes := buildUITestMP4(t, 60)
	mp4RealBV := buildUITestMP4(t, 45)
	writeUITestFile(t, filepath.Join(srcRoot, "纯本地测试UP", "2024-08-15 离线合成视频", "1 正片.mp4"), mp4Bytes)
	writeUITestFile(t, filepath.Join(srcRoot, "真实UID作者", "2024-08-16 真实BV视频 BV1xx411c7mD", "1 正片.mp4"), mp4RealBV)

	// Bind a buffered UI dispatch queue before starting async background jobs so
	// all App event mutations execute strictly on the test goroutine (race-safe).
	_, drainUI, waitIdle := bindTestUIQueue(app)
	defer waitIdle()

	scanJob, err := app.backend.StartLocalBilibiliScan(srcRoot, service.LocalBilibiliScanOptions{
		AuthorUIDOverrides: map[string]string{"真实UID作者": "8888"},
	})
	if err != nil {
		t.Fatalf("StartLocalBilibiliScan: %v", err)
	}
	waitLocalImportJobStatus(t, app, drainUI, scanJob.ID, service.TransferReady)
	plan, ok := app.backend.LocalBilibiliScanPlan(scanJob.ID)
	if !ok || len(plan.Candidates) != 2 {
		t.Fatalf("unexpected scan plan: ok=%v len=%d", ok, len(plan.Candidates))
	}
	var cand, realCand service.LocalBilibiliCandidate
	for _, c := range plan.Candidates {
		if strings.HasPrefix(c.RawID, "legacy_") {
			cand = c
		} else if c.RawID == "BV1xx411c7mD" {
			realCand = c
		}
	}
	if !strings.HasPrefix(cand.AuthorUID, "local_") || cand.AuthorMid != 0 || !strings.HasPrefix(cand.RawID, "legacy_") {
		t.Fatalf("expected local_* / Mid=0 / legacy_* candidate, got %+v", cand)
	}
	if realCand.AuthorMid != 8888 || realCand.RawID != "BV1xx411c7mD" {
		t.Fatalf("expected positive-control real BV candidate, got %+v", realCand)
	}

	if _, err := app.backend.StartLocalBilibiliImport(scanJob.ID, service.LocalBilibiliImportOptions{
		AuthorUIDOverrides: map[string]string{"真实UID作者": "8888"},
	}); err != nil {
		t.Fatalf("StartLocalBilibiliImport: %v", err)
	}
	waitLocalImportJobStatus(t, app, drainUI, scanJob.ID, service.TransferDone)
	drainUI()

	// 2. Desktop library filtering with bilibili:local_* must populate AuthorRefs & find ONLY the local_* item.
	app.Navigate(RouteLibrary)
	app.LibraryAuthorKey = "bilibili:" + cand.AuthorUID
	_, authorRefs := app.libraryAuthorFilter()
	if len(authorRefs) != 1 || authorRefs[0].Site != "bilibili" || authorRefs[0].UID != cand.AuthorUID {
		t.Fatalf("libraryAuthorFilter() = %+v, want bilibili:%s", authorRefs, cand.AuthorUID)
	}
	app.reloadLibraryItems()
	if len(app.LibraryItems) != 1 || app.LibraryItems[0].ItemKey != cand.ItemKey {
		t.Fatalf("filtered LibraryItems = %+v, want itemKey=%s", app.LibraryItems, cand.ItemKey)
	}

	// 3. Synthetic legacy_* URL & parse input helpers must NEVER fabricate a fake bilibili.com/video/legacy_* URL,
	//    including when RawID is empty and fallback ID carries the "video:legacy_..." prefix.
	meta := app.LibraryItems[0]
	if got := libraryItemParseInput(meta); got != "" {
		t.Fatalf("libraryItemParseInput(legacy_*) = %q, want empty", got)
	}
	if got := libraryItemParseInput(library.ItemMetadata{Site: "bilibili", Kind: "video", ID: "video:legacy_abcdef123456", RawID: "", URL: ""}); got != "" {
		t.Fatalf("libraryItemParseInput(ID=video:legacy_*, RawID='') = %q, want empty", got)
	}
	if got := postTargetURL(PostCardData{Site: meta.Site, Kind: meta.Kind, RawID: meta.RawID, URL: meta.URL}); got != "" {
		t.Fatalf("postTargetURL(legacy_*) = %q, want empty", got)
	}
	if got := postTargetURL(PostCardData{Site: "bilibili", Kind: "video", RawID: "video:legacy_abcdef123456", URL: ""}); got != "" {
		t.Fatalf("postTargetURL(video:legacy_*) = %q, want empty", got)
	}

	// 4. Offline video detail view must render "· 本地导入" (never "· UID 0"),
	//    render "本地存档: legacy_..." (never "BVID: legacy_..."),
	//    and hide "本机详情更多" ("在解析页打开" / "复制链接" / "在浏览器中打开").
	app.OpenLibraryItemDetail(meta)
	tt := ui.NewTester(app.View, 1280, 860)
	texts := strings.Join(tt.Texts(), "\n")
	if !strings.Contains(texts, "· 本地导入") {
		t.Fatalf("expected '· 本地导入' in offline detail for Mid==0; texts:\n%s", texts)
	}
	if strings.Contains(texts, "UID 0") {
		t.Fatalf("offline detail must NOT show 'UID 0'; texts:\n%s", texts)
	}
	if !strings.Contains(texts, "本地存档:") || strings.Contains(texts, "BVID: legacy_") {
		t.Fatalf("offline detail should label legacy_* as 本地存档; texts:\n%s", texts)
	}
	if strings.Contains(texts, "bilibili.com/video/legacy_") {
		t.Fatalf("offline detail fabricated fake legacy_ URL; texts:\n%s", texts)
	}
	// Detail header more-menu button ("本机详情更多") must be hidden when there are no parse/link actions.
	if _, found := tt.Find("本机详情更多"); found {
		t.Fatal("expected 本机详情更多 to be hidden for legacy_* item without source URL")
	}
	if tt.HasText("在解析页打开") || tt.HasText("复制链接") || tt.HasText("在浏览器中打开") {
		t.Fatalf("legacy_* item must hide parse/copy/browser actions; texts:\n%s", texts)
	}
	// Offline cache decision strip must show quiet offline-archive notice and NEVER expose "恢复自动补全".
	if !strings.Contains(texts, "本地导入的离线归档 · 不参与源站补全") {
		t.Fatalf("expected quiet offline-archive strip for legacy_* item; texts:\n%s", texts)
	}
	if tt.HasText("恢复自动补全") || strings.Contains(texts, "已暂停自动补全") {
		t.Fatalf("legacy_* item must NOT render auto-recheck resume controls; texts:\n%s", texts)
	}

	// 5. Positive control: a real BVID offline video item persisted in library MUST render "本机详情更多" and "· UID 8888".
	realMeta, foundReal, err := app.backend.GetLibraryItem(realCand.ItemKey)
	if err != nil || !foundReal {
		t.Fatalf("GetLibraryItem(%s): found=%v err=%v", realCand.ItemKey, foundReal, err)
	}
	app.OpenLibraryItemDetail(realMeta)
	tt.Frame()
	if _, found := tt.Find("本机详情更多"); !found {
		t.Fatal("expected 本机详情更多 to be present for real BVID offline video item (positive control)")
	}
	if !tt.HasText("· UID 8888") {
		t.Fatalf("expected '· UID 8888' for positive-control real BVID item; texts=%v", tt.Texts())
	}
}

func TestLocalImportModalEndToEndAndPendingAutoCache(t *testing.T) {
	t.Parallel()
	app, _, cleanup := newTestUIApp(t)
	defer cleanup()

	if _, err := app.backend.ImportCookie(context.Background(), "SESSDATA=fixture; DedeUserID=12345", ""); err != nil {
		t.Fatalf("ImportCookie: %v", err)
	}
	app.CompleteLogin()

	// Create a newly subscribed Bilibili UP with fullCache enabled & no completed sweep yet.
	if _, err := app.backend.CreateSubscription("新订阅待缓存", "", []subscription.AccountRef{
		{Site: "bilibili", UID: "77001", Name: "新订阅UP"},
	}, subscription.DefaultSubRules()); err != nil {
		t.Fatalf("CreateSubscription: %v", err)
	}

	// Build a synthetic local directory with:
	// - Regular MP4 (ready)
	// - Video-only .m4s (ready, silent_m4s)
	// - Empty folder (empty_dir)
	// - Pending auto-cache UP folder (pending_auto_cache, unchecked by default!)
	srcRoot := t.TempDir()
	mp4Ready := buildUITestMP4(t, 60)
	mp4Pending := buildUITestMP4(t, 45)
	m4sSilent, err := download.BuildSyntheticVideoM4S(60, 30)
	if err != nil {
		t.Fatalf("BuildSyntheticVideoM4S: %v", err)
	}
	writeUITestFile(t, filepath.Join(srcRoot, "未匹配作者", "2024-09-01 常规视频", "1 正片.mp4"), mp4Ready)
	writeUITestFile(t, filepath.Join(srcRoot, "未匹配作者", "2024-09-02 纯视频流片段", "1 无音频.m4s"), m4sSilent)
	if err := os.MkdirAll(filepath.Join(srcRoot, "未匹配作者", "2024-09-03 空目录"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeUITestFile(t, filepath.Join(srcRoot, "新订阅UP", "2024-09-04 等待自动下载视频", "1 视频.mp4"), mp4Pending)

	// Wire injectable folder picker.
	var mu sync.Mutex
	nextPickPath := srcRoot
	var nextPickErr error
	var blockCh chan struct{}
	app.BindFileDialog(func(opts FileDialogOptions) (string, error) {
		mu.Lock()
		ch := blockCh
		p := nextPickPath
		e := nextPickErr
		mu.Unlock()
		if ch != nil {
			<-ch
		}
		return p, e
	})

	// 1. Open modal from 媒体库 › ⋯ → 导入本地视频….
	app.Navigate(RouteLibrary)
	tt := ui.NewTester(app.View, 1280, 860)
	clickMust(t, tt, "媒体库更多菜单")
	clickMust(t, tt, "导入本地视频…")
	if !app.LocalImport.Open {
		t.Fatal("expected LocalImport modal to be open")
	}
	if _, ok := tt.Find("导入本地视频对话框"); !ok {
		t.Fatal("expected 导入本地视频对话框 to render")
	}

	// 2. Folder picker: success, cancel, error, and stale-generation discard after close.
	clickMust(t, tt, "选择本地视频文件夹")
	if app.LocalImport.Path != srcRoot || app.LocalImport.Err != "" {
		t.Fatalf("picker success: path=%q err=%q, want %q", app.LocalImport.Path, app.LocalImport.Err, srcRoot)
	}
	// Cancel preserves path.
	mu.Lock()
	nextPickPath, nextPickErr = "", nil
	mu.Unlock()
	clickMust(t, tt, "选择本地视频文件夹")
	if app.LocalImport.Path != srcRoot || app.LocalImport.Err != "" {
		t.Fatalf("picker cancel altered state: path=%q err=%q", app.LocalImport.Path, app.LocalImport.Err)
	}
	// Error displays inline & keeps path.
	mu.Lock()
	nextPickPath, nextPickErr = "", errors.New("picker mock error")
	mu.Unlock()
	clickMust(t, tt, "选择本地视频文件夹")
	if app.LocalImport.Path != srcRoot || !strings.Contains(app.LocalImport.Err, "picker mock error") {
		t.Fatalf("picker error: path=%q err=%q", app.LocalImport.Path, app.LocalImport.Err)
	}
	// Stale generation discard: bind a buffered UI dispatch queue (and keep it bound
	// for all subsequent async scan/import jobs so App mutations stay serialized on
	// the test goroutine under -race), start picker, close & reopen modal before result returns.
	uiQueue, drainUI, waitIdle := bindTestUIQueue(app)
	defer waitIdle()
	started := make(chan struct{}, 1)
	ch := make(chan struct{})
	app.BindFileDialog(func(opts FileDialogOptions) (string, error) {
		started <- struct{}{}
		<-ch
		return filepath.Join(t.TempDir(), "stale"), nil
	})
	app.pickLocalImportDir()
	<-started
	app.closeLocalImportDialog()
	app.openLocalImportDialog()
	close(ch)
	pickerDeadline := time.After(2 * time.Second)
	for app.fileDialogBusy() {
		select {
		case fn := <-uiQueue:
			fn()
		case <-pickerDeadline:
			t.Fatal("timed out waiting for stale picker callback")
		}
	}
	drainUI()
	if app.LocalImport.Path != srcRoot {
		t.Fatalf("stale picker result overwrote path: got %q, want %q", app.LocalImport.Path, srcRoot)
	}
	tt.Frame()

	// 3. Scan directory & verify preview state across 720, 1000, 1280 widths!
	clickMust(t, tt, "扫描本地视频文件夹")
	drainUI()
	if app.LocalImport.JobID == "" {
		t.Fatal("expected scan JobID to be assigned")
	}
	waitLocalImportJobStatus(t, app, drainUI, app.LocalImport.JobID, service.TransferReady)
	if app.LocalImport.Plan == nil {
		t.Fatal("expected LocalImport.Plan to be loaded")
	}
	plan := app.LocalImport.Plan
	if plan.ReadyCount != 2 || plan.SilentM4SCount != 1 || plan.PendingAutoCacheCount != 1 || plan.EmptyDirCount != 1 {
		t.Fatalf("unexpected plan counts: ready=%d silent=%d pending=%d empty=%d",
			plan.ReadyCount, plan.SilentM4SCount, plan.PendingAutoCacheCount, plan.EmptyDirCount)
	}

	var pendingCand service.LocalBilibiliCandidate
	for _, c := range plan.Candidates {
		if c.Status == service.LocalImportStatusPendingAutoCache {
			pendingCand = c
		}
	}
	if pendingCand.ID == "" {
		t.Fatal("expected one pending_auto_cache candidate")
	}
	if app.LocalImport.Selected[pendingCand.ID] {
		t.Fatal("pending_auto_cache candidate must start unchecked by default")
	}

	// Render across 1280, 1000, 720 widths without overflow.
	for _, w := range []int{1280, 1000, 720} {
		tw := ui.NewTester(app.View, w, 860)
		dlg, ok := tw.Find("导入本地视频对话框")
		if !ok || dlg.X < -0.5 || dlg.X+dlg.W > float32(w)+0.5 {
			t.Fatalf("width=%d: dialog out of bounds: ok=%v rect=%+v", w, ok, dlg)
		}
		if !tw.HasText("待自动缓存（默认不勾选）") {
			t.Fatalf("width=%d: expected 待自动缓存（默认不勾选） badge in preview", w)
		}
	}

	// Filter chip for pending_auto works and manual checkbox toggle works!
	tt.Frame()
	clickMust(t, tt, "本地导入筛选：待自动缓存 1")
	if app.LocalImport.Filter != "pending_auto" {
		t.Fatalf("Filter = %q, want pending_auto", app.LocalImport.Filter)
	}
	// Manually toggle pending_auto_cache item ON, then OFF again.
	clickMust(t, tt, "选择本地导入条目："+pendingCand.ID)
	if !app.LocalImport.Selected[pendingCand.ID] {
		t.Fatal("expected manual toggle on pending_auto_cache candidate to check it")
	}
	clickMust(t, tt, "选择本地导入条目："+pendingCand.ID)
	if app.LocalImport.Selected[pendingCand.ID] {
		t.Fatal("expected second click on pending_auto_cache candidate to uncheck it")
	}
	clickMust(t, tt, "本地导入筛选：全部 4")

	// 4. Start import -> verify completion summary & library refresh.
	clickMust(t, tt, "开始导入本地视频")
	drainUI()
	waitLocalImportJobStatus(t, app, drainUI, app.LocalImport.JobID, service.TransferDone)
	drainUI()
	tt.Frame()
	if _, ok := tt.Find("本地导入完成摘要"); !ok {
		t.Fatal("expected 本地导入完成摘要 after completion")
	}
	if !tt.HasText("导入完成：新增 2") || !tt.HasText("静音 .m4s 转换 1") {
		t.Fatalf("unexpected completion texts: %v", tt.Texts())
	}
	clickMust(t, tt, "导入后查看媒体库")
	drainUI()
	if app.LocalImport.Open {
		t.Fatal("expected modal to close after clicking 查看媒体库")
	}
	if len(app.LibraryItems) != 2 {
		t.Fatalf("expected 2 imported items in library (excluding unchecked pending_auto_cache), got %d", len(app.LibraryItems))
	}

	// 5. Empty directory state & invalid path error state.
	app.openLocalImportDialog()
	app.LocalImport.Path = t.TempDir()
	tt.Frame()
	clickMust(t, tt, "扫描本地视频文件夹")
	drainUI()
	waitLocalImportJobStatus(t, app, drainUI, app.LocalImport.JobID, service.TransferReady)
	drainUI()
	tt.Frame()
	if _, ok := tt.Find("本地导入空结果"); !ok || !tt.HasText("未发现可导入的本地视频目录") {
		t.Fatalf("expected empty-dir preview message; texts=%v", tt.Texts())
	}

	app.LocalImport.Path = filepath.Join(t.TempDir(), "does-not-exist")
	tt.Frame()
	clickMust(t, tt, "扫描本地视频文件夹")
	drainUI()
	waitLocalImportJobStatus(t, app, drainUI, app.LocalImport.JobID, service.TransferFailed)
	drainUI()
	tt.Frame()
	if _, ok := tt.Find("本地导入错误"); !ok {
		t.Fatalf("expected inline error for non-existent directory; texts=%v", tt.Texts())
	}
}

func TestLocalImportSubscriptionFilterScopedSelectionAndExpandableAuthors(t *testing.T) {
	t.Parallel()
	app, _, cleanup := newTestUIApp(t)
	defer cleanup()

	if _, err := app.backend.ImportCookie(context.Background(), "SESSDATA=fixture; DedeUserID=12345", ""); err != nil {
		t.Fatalf("ImportCookie: %v", err)
	}
	app.CompleteLogin()

	// Create two subscriptions:
	// 1) "科技观察": 2 Bilibili accounts (multi-account), fullCache disabled so candidates are default Ready.
	readyRules := subscription.SubRules{ScheduledCheck: true, FullCache: false}
	subTech, err := app.backend.CreateSubscription("科技观察", "", []subscription.AccountRef{
		{Site: "bilibili", UID: "81001", Name: "科技主号"},
		{Site: "bilibili", UID: "81002", Name: "科技小号"},
	}, readyRules)
	if err != nil {
		t.Fatalf("CreateSubscription(tech): %v", err)
	}
	// 2) "待首扫频道": fullCache enabled and unswept -> pending_auto_cache (unchecked by default).
	subPending, err := app.backend.CreateSubscription("待首扫频道", "", []subscription.AccountRef{
		{Site: "bilibili", UID: "81003", Name: "新订阅作者"},
	}, subscription.DefaultSubRules())
	if err != nil {
		t.Fatalf("CreateSubscription(pending): %v", err)
	}

	srcRoot := t.TempDir()
	mp4Tech1 := buildUITestMP4(t, 60)
	mp4Pend1 := buildUITestMP4(t, 45)
	mp4Pend2 := buildUITestMP4(t, 50)
	mp4Unsub := buildUITestMP4(t, 55)
	m4sTech2, err := download.BuildSyntheticVideoM4S(60, 30)
	if err != nil {
		t.Fatalf("BuildSyntheticVideoM4S: %v", err)
	}

	writeUITestFile(t, filepath.Join(srcRoot, "科技主号", "2024-09-01 科技主号视频", "1 正片.mp4"), mp4Tech1)
	writeUITestFile(t, filepath.Join(srcRoot, "科技小号", "2024-09-02 科技小号静音流", "1 仅视频.m4s"), m4sTech2)
	writeUITestFile(t, filepath.Join(srcRoot, "新订阅作者", "2024-09-03 待自动缓存一", "1 正片.mp4"), mp4Pend1)
	writeUITestFile(t, filepath.Join(srcRoot, "新订阅作者", "2024-09-04 待自动缓存二", "1 正片.mp4"), mp4Pend2)
	writeUITestFile(t, filepath.Join(srcRoot, "未订阅作者", "2024-09-05 未订阅常规视频", "1 正片.mp4"), mp4Unsub)

	// Bind UI dispatch queue BEFORE any async scan/import for -race safety.
	_, drainUI, waitIdle := bindTestUIQueue(app)
	defer waitIdle()

	app.Navigate(RouteLibrary)
	app.openLocalImportDialog()
	app.LocalImport.Path = srcRoot

	tt := ui.NewTester(app.View, 1280, 860)
	clickMust(t, tt, "扫描本地视频文件夹")
	drainUI()
	waitLocalImportJobStatus(t, app, drainUI, app.LocalImport.JobID, service.TransferReady)
	drainUI()
	tt.Frame()

	plan := app.LocalImport.Plan
	if plan == nil || len(plan.Subscriptions) != 3 {
		t.Fatalf("expected 3 subscription groups, got plan=%+v", plan)
	}
	// Collect candidate IDs by title for exact assertions.
	idByTitle := map[string]string{}
	for _, c := range plan.Candidates {
		idByTitle[c.Title] = c.ID
	}
	// Initial selection: tech1, tech2, unsub checked; pend1, pend2 unchecked.
	if !app.LocalImport.Selected[idByTitle["科技主号视频"]] ||
		!app.LocalImport.Selected[idByTitle["科技小号静音流"]] ||
		!app.LocalImport.Selected[idByTitle["未订阅常规视频"]] ||
		app.LocalImport.Selected[idByTitle["待自动缓存一"]] ||
		app.LocalImport.Selected[idByTitle["待自动缓存二"]] {
		t.Fatalf("unexpected initial selection: %+v", app.LocalImport.Selected)
	}

	// Render across 1280, 1000, 720 widths without overflow and verify subscription filter bar & badges.
	for _, w := range []int{1280, 1000, 720} {
		tw := ui.NewTester(app.View, w, 860)
		dlg, ok := tw.Find("导入本地视频对话框")
		if !ok || dlg.X < -0.5 || dlg.X+dlg.W > float32(w)+0.5 {
			t.Fatalf("width=%d: dialog out of bounds: ok=%v rect=%+v", w, ok, dlg)
		}
		if _, ok := tw.Find("本地导入按订阅筛选栏"); !ok {
			t.Fatalf("width=%d: missing 本地导入按订阅筛选栏", w)
		}
		if !tw.HasText("科技观察 2/2") || !tw.HasText("待首扫频道 0/2") || !tw.HasText("未订阅 1/1") {
			t.Fatalf("width=%d: missing expected subscription chips; texts=%v", w, tw.Texts())
		}
		if !tw.HasText("订阅：科技观察") {
			t.Fatalf("width=%d: expected subscription badge '订阅：科技观察' on author row", w)
		}
	}

	// 1. Click subscription filter chip "科技观察" -> narrows candidate list + combines with status filter!
	clickMust(t, tt, "本地导入订阅筛选：科技观察")
	if app.LocalImport.SubFilter != "sub:"+subTech.ID {
		t.Fatalf("SubFilter = %q, want sub:%s", app.LocalImport.SubFilter, subTech.ID)
	}
	if !tt.HasText("科技主号视频") || !tt.HasText("科技小号静音流") {
		t.Fatalf("expected both 科技观察 candidates visible; texts=%v", tt.Texts())
	}
	if tt.HasText("待自动缓存一") || tt.HasText("未订阅常规视频") {
		t.Fatalf("candidates outside 科技观察 should be hidden; texts=%v", tt.Texts())
	}
	// Combine with scoped status chip ("静音 .m4s 转换 1").
	clickMust(t, tt, "本地导入筛选：静音 .m4s 转换 1")
	if !tt.HasText("科技小号静音流") || tt.HasText("科技主号视频") {
		t.Fatalf("combined sub+status filter failed; texts=%v", tt.Texts())
	}
	clickMust(t, tt, "本地导入筛选：全部 2")

	// 2. "取消当前订阅" deselects ONLY 科技观察 while preserving 未订阅 selection!
	clickMust(t, tt, "本地导入取消当前订阅")
	if app.LocalImport.Selected[idByTitle["科技主号视频"]] || app.LocalImport.Selected[idByTitle["科技小号静音流"]] {
		t.Fatalf("expected 科技观察 items to be deselected, got %+v", app.LocalImport.Selected)
	}
	if !app.LocalImport.Selected[idByTitle["未订阅常规视频"]] {
		t.Fatal("deselecting 科技观察 must preserve 未订阅 selection")
	}
	if !tt.HasText("当前订阅已选 0 / 2 项（总计已选 1 项") {
		t.Fatalf("expected scoped selection summary for 科技观察; texts=%v", tt.Texts())
	}

	// Clicking the active subscription chip again toggles back to "" (全部订阅).
	clickMust(t, tt, "本地导入订阅筛选：科技观察")
	if app.LocalImport.SubFilter != "" {
		t.Fatalf("expected toggling active chip to reset SubFilter, got %q", app.LocalImport.SubFilter)
	}

	// 3. Click author row "新订阅作者" to jump straight to 待首扫频道, then 1-click "全选当前订阅"
	//    on a PendingAutoCache-only subscription!
	clickMust(t, tt, "按订阅筛选作者：新订阅作者")
	if app.LocalImport.SubFilter != "sub:"+subPending.ID {
		t.Fatalf("author row click SubFilter = %q, want sub:%s", app.LocalImport.SubFilter, subPending.ID)
	}
	clickMust(t, tt, "本地导入全选当前订阅")
	if !app.LocalImport.Selected[idByTitle["待自动缓存一"]] || !app.LocalImport.Selected[idByTitle["待自动缓存二"]] {
		t.Fatalf("expected 全选当前订阅 to select both pending_auto_cache items in 待首扫频道, got %+v", app.LocalImport.Selected)
	}
	if app.LocalImport.Selected[idByTitle["科技主号视频"]] || app.LocalImport.Selected[idByTitle["科技小号静音流"]] {
		t.Fatal("全选当前订阅 on 待首扫频道 must NOT alter 科技观察 selections")
	}
	if !app.LocalImport.Selected[idByTitle["未订阅常规视频"]] {
		t.Fatal("全选当前订阅 on 待首扫频道 must preserve 未订阅 selection")
	}

	// 4. Starting import passes ONLY the 3 checked items across subscriptions (2 from 待首扫频道 + 1 from 未订阅).
	clickMust(t, tt, "开始导入本地视频")
	drainUI()
	waitLocalImportJobStatus(t, app, drainUI, app.LocalImport.JobID, service.TransferDone)
	drainUI()
	tt.Frame()
	if app.LocalImport.Summary == nil || app.LocalImport.Summary.Imported != 3 || app.LocalImport.Summary.Skipped != 2 {
		t.Fatalf("expected Imported=3 Skipped=2, got %+v", app.LocalImport.Summary)
	}
	if app.LocalImport.SubFilter != "" {
		t.Fatalf("expected SubFilter reset after completion, got %q", app.LocalImport.SubFilter)
	}
	app.reloadLibraryItems()
	gotTitles := map[string]bool{}
	for _, it := range app.LibraryItems {
		gotTitles[it.Title] = true
	}
	for _, want := range []string{"待自动缓存一", "待自动缓存二", "未订阅常规视频"} {
		if !gotTitles[want] {
			t.Fatalf("expected %q to be imported; gotTitles=%v", want, gotTitles)
		}
	}
	for _, excluded := range []string{"科技主号视频", "科技小号静音流"} {
		if gotTitles[excluded] {
			t.Fatalf("deselected item %q must NOT be imported; gotTitles=%v", excluded, gotTitles)
		}
	}

	// 5. Verify SubFilter resets on new scan & abandon, and >12 authors expand/collapse toggle works cleanly.
	manyAuthors := make([]service.LocalBilibiliAuthorSummary, 15)
	for i := range manyAuthors {
		name := "批量作者" + string(rune('A'+i))
		manyAuthors[i] = service.LocalBilibiliAuthorSummary{
			FolderName:   name,
			ResolvedUID:  "local_test_" + string(rune('a'+i)),
			ResolvedName: name,
			UIDSource:    service.LocalUIDSourceSynthetic,
			ReadyCount:   1,
		}
	}
	// Start a real scan so TransferJob is Ready, then swap in our synthetic 15-author plan to test UI expand/collapse & abandon reset.
	app.openLocalImportDialog()
	app.LocalImport.Path = srcRoot
	app.startLocalImportScan()
	waitLocalImportJobStatus(t, app, drainUI, app.LocalImport.JobID, service.TransferReady)
	drainUI()
	app.LocalImport.Plan.Authors = manyAuthors
	app.LocalImport.SubFilter = ""
	app.LocalImport.AuthorsExpanded = false
	tt.Frame()
	if !tt.HasText("展开全部 15 组作者") || tt.HasText("批量作者O") {
		t.Fatalf("expected >12 authors initially collapsed with expand toggle; texts=%v", tt.Texts())
	}
	clickMust(t, tt, "本地导入展开全部作者")
	if !app.LocalImport.AuthorsExpanded || !tt.HasText("批量作者O") || !tt.HasText("收起作者列表") {
		t.Fatalf("expected all 15 authors visible after expanding; expanded=%v texts=%v", app.LocalImport.AuthorsExpanded, tt.Texts())
	}
	clickMust(t, tt, "本地导入收起作者列表")
	if app.LocalImport.AuthorsExpanded || tt.HasText("批量作者O") {
		t.Fatalf("expected authors collapsed again; expanded=%v", app.LocalImport.AuthorsExpanded)
	}
	app.LocalImport.SubFilter = service.LocalImportUnsubscribedFilterKey
	tt.Frame()
	clickMust(t, tt, "放弃本地导入")
	drainUI()
	if app.LocalImport.SubFilter != "" || app.LocalImport.AuthorsExpanded {
		t.Fatalf("expected abandon to reset SubFilter & AuthorsExpanded, got sub=%q exp=%v", app.LocalImport.SubFilter, app.LocalImport.AuthorsExpanded)
	}
}

func TestLocalImportAuthorUIDOverrideAndPossibleDuplicateUI(t *testing.T) {
	t.Parallel()
	app, _, cleanup := newTestUIApp(t)
	defer cleanup()

	if _, err := app.backend.ImportCookie(context.Background(), "SESSDATA=fixture; DedeUserID=12345", ""); err != nil {
		t.Fatalf("ImportCookie: %v", err)
	}
	app.CompleteLogin()

	// Create a subscribed Bilibili account with a new display name (fullCache=false).
	sub, err := app.backend.CreateSubscription("改名订阅", "", []subscription.AccountRef{
		{Site: "bilibili", UID: "82001", Name: "新昵称UP"},
	}, subscription.SubRules{ScheduledCheck: true, FullCache: false})
	if err != nil {
		t.Fatalf("CreateSubscription: %v", err)
	}
	app.RefreshData()

	srcRoot := t.TempDir()
	mp4A := buildUITestMP4(t, 45)
	mp4B := buildUITestMP4(t, 60)
	// Renamed folder "旧昵称目录" (no match -> local_*) with 2P + 1P overlapping subset,
	// plus a second unmatched folder "另一旧目录" to verify multi-folder bindings survive job re-open!
	writeUITestFile(t, filepath.Join(srcRoot, "旧昵称目录", "2025-07-01 A双P合集", "1 第一段.mp4"), mp4A)
	writeUITestFile(t, filepath.Join(srcRoot, "旧昵称目录", "2025-07-01 A双P合集", "2 第二段.mp4"), mp4B)
	writeUITestFile(t, filepath.Join(srcRoot, "旧昵称目录", "2025-07-01 B单P重复", "1 第一段.mp4"), mp4A)
	writeUITestFile(t, filepath.Join(srcRoot, "另一旧目录", "2025-07-02 C独立视频", "1 正片.mp4"), buildUITestMP4(t, 75))

	_, drainUI, waitIdle := bindTestUIQueue(app)
	defer waitIdle()

	app.Navigate(RouteLibrary)
	app.openLocalImportDialog()
	app.LocalImport.Path = srcRoot

	tt := ui.NewTester(app.View, 1280, 860)
	clickMust(t, tt, "扫描本地视频文件夹")
	drainUI()
	waitLocalImportJobStatus(t, app, drainUI, app.LocalImport.JobID, service.TransferReady)
	drainUI()
	tt.Frame()

	plan := app.LocalImport.Plan
	if plan == nil || plan.PossibleDuplicateCount != 1 {
		t.Fatalf("expected PossibleDuplicateCount=1, got %+v", plan)
	}
	if !tt.HasText("疑似重复 1") || !tt.HasText("疑似重复") {
		t.Fatalf("expected 疑似重复 filter chip and badge; texts=%v", tt.Texts())
	}
	// Verify suspected duplicate starts unchecked while non-duplicate starts checked.
	idByTitle := map[string]string{}
	for _, c := range plan.Candidates {
		idByTitle[c.Title] = c.ID
	}
	if !app.LocalImport.Selected[idByTitle["A双P合集"]] || app.LocalImport.Selected[idByTitle["B单P重复"]] {
		t.Fatalf("expected A双P合集 checked and B单P重复 unchecked, got %+v", app.LocalImport.Selected)
	}

	// Open inline UID binding editor for "旧昵称目录".
	clickMust(t, tt, "绑定作者 UID：旧昵称目录")
	if app.LocalImport.EditingAuthor != "旧昵称目录" {
		t.Fatalf("expected EditingAuthor=旧昵称目录, got %q", app.LocalImport.EditingAuthor)
	}

	// Verify 720, 1000, 1280 widths render with zero horizontal overflow while editor is open.
	for _, w := range []int{1280, 1000, 720} {
		tw := ui.NewTester(app.View, w, 860)
		dlg, ok := tw.Find("导入本地视频对话框")
		if !ok || dlg.X < -0.5 || dlg.X+dlg.W > float32(w)+0.5 {
			t.Fatalf("width=%d: dialog out of bounds with override editor open: ok=%v rect=%+v", w, ok, dlg)
		}
		if _, ok := tw.Find("作者 UID 绑定面板：旧昵称目录"); !ok {
			t.Fatalf("width=%d: missing override editor panel", w)
		}
	}

	// Invalid UID input shows inline error and keeps editor open.
	app.LocalImport.EditingUIDInput = "not-a-uid"
	tt.Frame()
	clickMust(t, tt, "确认绑定作者 UID：旧昵称目录")
	if app.LocalImport.EditingErr == "" || app.LocalImport.EditingAuthor != "旧昵称目录" {
		t.Fatalf("expected inline validation error for invalid UID, got err=%q editing=%q", app.LocalImport.EditingErr, app.LocalImport.EditingAuthor)
	}

	// Enter subscribed numeric UID 82001 and confirm binding.
	app.LocalImport.EditingUIDInput = "82001"
	tt.Frame()
	clickMust(t, tt, "确认绑定作者 UID：旧昵称目录")
	drainUI()
	tt.Frame()

	if app.LocalImport.EditingAuthor != "" || app.LocalImport.AuthorUIDOverrides["旧昵称目录"] != "82001" {
		t.Fatalf("expected override committed and editor closed, got editing=%q overrides=%+v", app.LocalImport.EditingAuthor, app.LocalImport.AuthorUIDOverrides)
	}
	if !tt.HasText("UID 82001 · 手动指定") {
		t.Fatalf("expected updated author badge 'UID 82001 · 手动指定'; texts=%v", tt.Texts())
	}
	if len(app.LocalImport.Plan.Subscriptions) != 2 || app.LocalImport.Plan.Subscriptions[0].SubscriptionID != sub.ID {
		t.Fatalf("expected plan linked to subscription %s (+ unsubscribed), got %+v", sub.ID, app.LocalImport.Plan.Subscriptions)
	}

	// Simulate closing and re-opening the ready job from Tasks › 记录 (wipes UI JobID first):
	// loadLocalImportPlan MUST reconstruct AuthorUIDOverrides from plan.Authors so "清除绑定"
	// stays visible and binding a second folder does NOT erase the first folder's binding!
	readyJobID := app.LocalImport.JobID
	app.LocalImport.JobID = ""
	app.LocalImport.Plan = nil
	app.LocalImport.AuthorUIDOverrides = nil
	app.openLocalImportJob(readyJobID)
	tt.Frame()
	if app.LocalImport.AuthorUIDOverrides["旧昵称目录"] != "82001" {
		t.Fatalf("expected re-opened job to restore override for 旧昵称目录, got %+v", app.LocalImport.AuthorUIDOverrides)
	}
	clickMust(t, tt, "绑定作者 UID：旧昵称目录")
	if _, ok := tt.Find("清除作者 UID 绑定：旧昵称目录"); !ok {
		t.Fatalf("expected 清除绑定 button visible after re-opening ready job; texts=%v", tt.Texts())
	}
	// Bind the second folder "另一旧目录" -> must preserve "旧昵称目录": "82001"!
	clickMust(t, tt, "绑定作者 UID：另一旧目录")
	app.LocalImport.EditingUIDInput = "82002"
	tt.Frame()
	clickMust(t, tt, "确认绑定作者 UID：另一旧目录")
	drainUI()
	tt.Frame()
	if app.LocalImport.AuthorUIDOverrides["旧昵称目录"] != "82001" || app.LocalImport.AuthorUIDOverrides["另一旧目录"] != "82002" {
		t.Fatalf("expected both overrides preserved after binding second folder, got %+v", app.LocalImport.AuthorUIDOverrides)
	}
	// Error path: committing an override when backend rejects the job must NOT mutate AuthorUIDOverrides.
	savedJobID := app.LocalImport.JobID
	app.LocalImport.JobID = "nonexistent-job-id"
	app.commitLocalImportAuthorOverride("另一旧目录", "99999")
	if app.LocalImport.AuthorUIDOverrides["另一旧目录"] != "82002" || app.LocalImport.EditingErr == "" {
		t.Fatalf("expected failed override apply to keep old override & report error, got overrides=%+v err=%q", app.LocalImport.AuthorUIDOverrides, app.LocalImport.EditingErr)
	}
	app.LocalImport.JobID = savedJobID
	app.LocalImport.EditingErr = ""
	// Clear override on "旧昵称目录" -> reverts to synthetic local_*, then re-bind and run import.
	clickMust(t, tt, "绑定作者 UID：旧昵称目录")
	clickMust(t, tt, "清除作者 UID 绑定：旧昵称目录")
	drainUI()
	tt.Frame()
	if _, stillHas := app.LocalImport.AuthorUIDOverrides["旧昵称目录"]; stillHas || app.LocalImport.AuthorUIDOverrides["另一旧目录"] != "82002" {
		t.Fatalf("expected only 旧昵称目录 cleared, got overrides=%+v", app.LocalImport.AuthorUIDOverrides)
	}
	for _, au := range app.LocalImport.Plan.Authors {
		if au.FolderName == "旧昵称目录" && au.ResolvedMid != 0 {
			t.Fatalf("expected 旧昵称目录 reverted to synthetic local_*, got %+v", au)
		}
	}

	clickMust(t, tt, "绑定作者 UID：旧昵称目录")
	app.LocalImport.EditingUIDInput = "82001"
	tt.Frame()
	clickMust(t, tt, "确认绑定作者 UID：旧昵称目录")
	drainUI()
	tt.Frame()

	// Run import (A双P合集 -> 82001 and C独立视频 -> 82002 are selected; B单P重复 remains unchecked).
	clickMust(t, tt, "开始导入本地视频")
	drainUI()
	waitLocalImportJobStatus(t, app, drainUI, app.LocalImport.JobID, service.TransferDone)
	drainUI()
	app.reloadLibraryItems()
	if len(app.LibraryItems) != 2 {
		t.Fatalf("expected 2 imported items (excluding unchecked possible dup), got %+v", app.LibraryItems)
	}
	mids := map[int64]bool{}
	for _, it := range app.LibraryItems {
		mids[it.Author.Mid] = true
	}
	if !mids[82001] || !mids[82002] {
		t.Fatalf("expected imported items bound to UIDs 82001 and 82002, got %+v", app.LibraryItems)
	}
}

func TestTransferImportUnrecognizedCrossHintToLocalImport(t *testing.T) {
	t.Parallel()
	app, _, cleanup := newTestUIApp(t)
	defer cleanup()

	if _, err := app.backend.ImportCookie(context.Background(), "SESSDATA=fixture; DedeUserID=12345", ""); err != nil {
		t.Fatalf("ImportCookie: %v", err)
	}
	app.CompleteLogin()

	// Plain third-party local video folder without any item.json.
	srcRoot := t.TempDir()
	writeUITestFile(t, filepath.Join(srcRoot, "普通本地UP", "2025-08-01 无清单视频", "1 正片.mp4"), buildUITestMP4(t, 45))

	_, drainUI, waitIdle := bindTestUIQueue(app)
	defer waitIdle()

	app.openImportPage()
	app.Transfer.ImportPath = srcRoot
	tt := ui.NewTester(app.View, 1280, 860)
	clickMust(t, tt, "扫描导入文件夹")
	drainUI()

	// Wait for transfer scan job to reach TransferReady.
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		drainUI()
		app.refreshTransferJobs()
		if j, ok := app.transferJob(app.Transfer.JobID); ok && !j.Active() {
			if j.Status != service.TransferReady {
				t.Fatalf("transfer scan status=%q err=%q", j.Status, j.Error)
			}
			app.loadImportPlan(j.ID)
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	tt.Frame()

	// Verify cross-hint card renders cleanly across 1280, 1000, and 720 widths.
	for _, w := range []int{1280, 1000, 720} {
		tw := ui.NewTester(app.View, w, 860)
		hint, ok := tw.Find("本地视频目录导入提示")
		if !ok || hint.X < -0.5 || hint.X+hint.W > float32(w)+0.5 {
			t.Fatalf("width=%d: missing or overflowing 本地视频目录导入提示: ok=%v rect=%+v", w, ok, hint)
		}
		if _, ok := tw.Find("切换到导入本地视频"); !ok {
			t.Fatalf("width=%d: missing 切换到导入本地视频 button", w)
		}
	}

	// Click "改用「导入本地视频…」" -> switches directly to local import dialog and scans srcRoot!
	clickMust(t, tt, "切换到导入本地视频")
	drainUI()
	if app.Transfer.ImportPage {
		t.Fatal("expected Transfer.ImportPage to close after switching to local import")
	}
	if !app.LocalImport.Open || app.LocalImport.Path != srcRoot || app.LocalImport.JobID == "" {
		t.Fatalf("expected LocalImport dialog open and scanning %q, got open=%v path=%q jobID=%q",
			srcRoot, app.LocalImport.Open, app.LocalImport.Path, app.LocalImport.JobID)
	}
	waitLocalImportJobStatus(t, app, drainUI, app.LocalImport.JobID, service.TransferReady)
	drainUI()
	if app.LocalImport.Plan == nil || app.LocalImport.Plan.ReadyCount != 1 {
		t.Fatalf("expected local import scan to find 1 ready video, got %+v", app.LocalImport.Plan)
	}

	// Negative control: a TRACE export folder with malformed/newer-version item.json MUST NOT show the missing-item.json cross-hint!
	app.closeLocalImportDialog()
	badExportRoot := t.TempDir()
	writeUITestFile(t, filepath.Join(badExportRoot, "bilibili", "1001_UP", "videos", "BV1bad", "item.json"), []byte("{not-json"))
	app.openImportPage()
	app.Transfer.ImportPath = badExportRoot
	tt.Frame()
	clickMust(t, tt, "扫描导入文件夹")
	drainUI()
	deadline2 := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline2) {
		drainUI()
		app.refreshTransferJobs()
		if j, ok := app.transferJob(app.Transfer.JobID); ok && !j.Active() {
			if j.Status != service.TransferReady {
				t.Fatalf("bad export transfer scan status=%q err=%q", j.Status, j.Error)
			}
			app.loadImportPlan(j.ID)
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	tt.Frame()
	if _, ok := tt.Find("本地视频目录导入提示"); ok {
		t.Fatalf("malformed item.json export must NOT trigger missing-item.json local-import cross-hint")
	}
}
