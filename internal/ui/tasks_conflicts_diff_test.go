package ui

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"trace.invalid/trace/internal/appdirs"
	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/player"
	"trace.invalid/trace/internal/service"
	"trace.invalid/trace/internal/site/bilibili"
	"github.com/egoist/mygo/ui"
)

type conflictDiffStub struct {
	*conflictsBackendStub
	diffMu          sync.Mutex
	diffToReturn    service.CacheConflictDiffDTO
	refreshToReturn *service.CacheConflictDiffDTO
	diffErr         error
	diffCalls       int
	refreshCalls    int
	stageMediaPaths map[string]string
}

func (s *conflictDiffStub) InspectCacheConflictDiff(_ context.Context, _ string) (service.CacheConflictDiffDTO, error) {
	s.diffMu.Lock()
	s.diffCalls++
	dto := s.diffToReturn
	err := s.diffErr
	s.diffMu.Unlock()
	if err != nil {
		return service.CacheConflictDiffDTO{}, err
	}
	return dto, nil
}

func (s *conflictDiffStub) RefreshCacheConflictDiff(_ context.Context, _ string) (service.CacheConflictDiffDTO, error) {
	s.diffMu.Lock()
	s.refreshCalls++
	dto := s.diffToReturn
	if s.refreshToReturn != nil {
		dto = *s.refreshToReturn
	}
	err := s.diffErr
	s.diffMu.Unlock()
	if err != nil {
		return service.CacheConflictDiffDTO{}, err
	}
	return dto, nil
}

func (s *conflictDiffStub) ConflictStageMediaPath(conflictID, relPath string) (string, error) {
	s.diffMu.Lock()
	p := s.stageMediaPaths[conflictID+"::"+relPath]
	s.diffMu.Unlock()
	if p != "" {
		return p, nil
	}
	return s.conflictsBackendStub.ConflictStageMediaPath(conflictID, relPath)
}

func TestTasksConflictsDiffModalHighlightsTextAndAlignsMediaSideBySide(t *testing.T) {
	t.Parallel()
	app, _, cleanup := newTestUIApp(t)
	defer cleanup()

	rawBackend := app.backend.(*service.Backend)
	_, _ = rawBackend.ImportCookie(context.Background(), "SESSDATA=synth; bili_jct=csrf; DedeUserID=12345", "")
	saved := seedSyntheticLocalConflictItem(t, rawBackend)

	conflict := service.CacheConflictDTO{
		ID:            "conflict_diff_1",
		ItemKey:       saved.ItemKey,
		Site:          "bilibili",
		Kind:          "video",
		TargetID:      saved.RawID,
		AuthorName:    "测试作者",
		Title:         "视频标题 V1",
		ReasonKind:    service.ConflictReasonParts,
		ReasonLabel:   "分P变更",
		LocalSummary:  "共 1 P（CID 101）",
		RemoteSummary: "共 2 P（CID 209、210）",
		State:         service.ConflictStatePending,
	}
	base := &conflictsBackendStub{
		BackendAPI: rawBackend,
		raw:        rawBackend,
		conflicts:  []service.CacheConflictDTO{conflict},
	}
	_, locTitle, remTitle := service.DiffTextSideBySide("测试视频 V1 初版", "测试视频 V2 重制版")
	_, locText, remText := service.DiffTextSideBySide("旧正文：1080P 单分P", "新正文：4K 双分P")
	stub := &conflictDiffStub{
		conflictsBackendStub: base,
		diffToReturn: service.CacheConflictDiffDTO{
			Conflict: conflict,
			Local: service.ConflictDiffSideDTO{
				Heading: "本地已缓存（旧版 V1）",
				Summary: "共 1 P（CID 101 · 1080P）",
				Title:   "测试视频 V1 初版",
				Text:    "旧正文：1080P 单分P",
			},
			Remote: service.ConflictDiffSideDTO{
				Heading: "源站当前（新版 V2）",
				Summary: "共 2 P（CID 209 重制版 + P2 勘误）",
				Title:   "测试视频 V2 重制版",
				Text:    "新正文：4K 双分P",
			},
			TitleChanged: true,
			LocalTitle:   locTitle,
			RemoteTitle:  remTitle,
			TextChanged:  true,
			LocalText:    locText,
			RemoteText:   remText,
			MediaPairs: []service.ConflictMediaPairDTO{
				{
					Index:      1,
					Kind:       "video",
					Status:     service.ConflictDiffStatusChanged,
					StatusText: "已变更",
					Local:      &service.ConflictMediaSideDTO{Kind: "video", Label: "P01 初版", Sublabel: "1080P · CID 101", LocalItemKey: saved.ItemKey, LocalRelPath: "cover.png", PlayRelPath: "P01.mp4", CID: 101},
					Remote:     &service.ConflictMediaSideDTO{Kind: "video", Label: "P01 重制", Sublabel: "4K · CID 209", CID: 209},
				},
				{
					Index:      2,
					Kind:       "image",
					Status:     service.ConflictDiffStatusRemoteOnly,
					StatusText: "源站新增",
					Remote:     &service.ConflictMediaSideDTO{Kind: "image", Label: "图 2", Sublabel: "1920×1080"},
				},
			},
		},
	}

	app.backend = stub
	posted := make(chan func(), 64)
	app.BindEventLoop(func(fn func()) { posted <- fn })
	app.OpenTasksConflicts()

	tt := newTestTester(app.View, 1280, 860)
	drainPosted(posted)
	tt.Frame()

	if _, ok := tt.Find("对比差异：conflict_diff_1"); !ok {
		t.Fatal("missing 对比差异 button on conflict card")
	}
	tt.Click("对比差异：conflict_diff_1")
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		drainPosted(posted)
		tt.Frame()
		if app.ConflictDiff.Open && !app.ConflictDiff.Loading && app.ConflictDiff.Diff != nil && len(app.ConflictDiff.Diff.MediaPairs) == 2 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	drainPosted(posted)
	tt.Frame()

	if !app.ConflictDiff.Open {
		t.Fatal("expected ConflictDiff modal to open")
	}
	stub.diffMu.Lock()
	calls := stub.diffCalls
	stub.diffMu.Unlock()
	if calls == 0 {
		t.Fatal("expected InspectCacheConflictDiff to be called")
	}
	for _, wantLabel := range []string{
		"内容冲突对比弹窗",
		"内容冲突并列栏头",
		"左侧列头：本地已缓存",
		"右侧列头：源站当前",
		"文字差异对比区",
		"标题文字对比（本地）",
		"标题文字对比（源站）",
		"正文文字对比（本地）",
		"正文文字对比（源站）",
		"图片与视频并行视图区",
		"媒体并列项 1（本地）",
		"媒体并列项 1（源站）",
		"媒体并列项 2（本地）",
		"媒体并列项 2（源站）",
		"对比弹窗保留两版",
	} {
		if _, ok := tt.Find(wantLabel); !ok {
			t.Errorf("missing expected label %q in conflict diff modal", wantLabel)
		}
	}

	// Verify 720px narrow window renders modal cleanly without horizontal overflow.
	ttNarrow := newTestTester(app.View, 720, 860)
	ttNarrow.Frame()
	if rect, ok := ttNarrow.Find("内容冲突对比弹窗"); !ok {
		t.Fatal("expected diff modal to render at 720px width")
	} else if rect.X < -0.5 || rect.X+rect.W > 720.5 {
		t.Fatalf("720px modal overflows horizontally: %+v", rect)
	}

	// Inline confirm for destructive replacement inside modal.
	tt.Click("对比弹窗用新版替换")
	tt.Frame()
	if _, ok := tt.Find("对比弹窗确认替换栏"); !ok {
		t.Fatal("expected inline confirm bar inside diff modal")
	}
	tt.Click("对比弹窗取消替换")
	tt.Frame()
	if _, ok := tt.Find("对比弹窗确认替换栏"); ok {
		t.Fatal("expected inline confirm bar to close on cancel")
	}

	// Archive-first resolution from inside modal dispatches ConflictKeepBoth and closes modal.
	tt.Click("对比弹窗保留两版")
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		drainPosted(posted)
		tt.Frame()
		base.mu.Lock()
		n := len(base.resolveCalls)
		base.mu.Unlock()
		if n > 0 && !app.isPending("conflict-resolve:conflict_diff_1") {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	drainPosted(posted)
	tt.Frame()
	if app.ConflictDiff.Open {
		t.Fatal("expected diff modal to close after clicking 保留两版")
	}
	base.mu.Lock()
	rCalls := append([]conflictResolveCall(nil), base.resolveCalls...)
	base.mu.Unlock()
	if len(rCalls) != 1 || rCalls[0].id != "conflict_diff_1" || rCalls[0].choice != service.ConflictKeepBoth {
		t.Fatalf("resolveCalls = %+v, want keep_both on conflict_diff_1", rCalls)
	}

	longText := strings.Repeat("中文差异测试", 10)
	chunks := chunkDiffDisplayText(longText, 12)
	if strings.Join(chunks, "") != longText {
		t.Fatalf("chunkDiffDisplayText lost characters: got %q", strings.Join(chunks, ""))
	}
	if !isBackgroundPendingKey("conflict-diff:conflict_diff_1") {
		t.Fatal("expected conflict-diff: key to be treated as background pending key")
	}
}

func TestTasksConflictsDiffModalEscapeClosesTopMediaOverlayFirst(t *testing.T) {
	t.Parallel()
	app, _, cleanup := newTestUIApp(t)
	defer cleanup()

	rawBackend := app.backend.(*service.Backend)
	saved := seedSyntheticLocalConflictItem(t, rawBackend)

	conflict := service.CacheConflictDTO{
		ID:          "conflict_esc_1",
		ItemKey:     saved.ItemKey,
		Site:        "weibo",
		Kind:        "dynamic",
		TargetID:    "500001",
		Title:       "图文冲突",
		ReasonKind:  service.ConflictReasonMedia,
		ReasonLabel: "媒体变更",
		State:       service.ConflictStatePending,
	}
	app.OpenTasksConflicts()
	app.OpenConflictDiffModalWithData(service.CacheConflictDiffDTO{
		Conflict: conflict,
		Local:    service.ConflictDiffSideDTO{Heading: "本地已缓存（旧版 V1）", Text: "旧正文"},
		Remote:   service.ConflictDiffSideDTO{Heading: "源站当前（新版 V2）", Text: "新正文"},
		MediaPairs: []service.ConflictMediaPairDTO{
			{
				Index:      1,
				Kind:       "image",
				Status:     service.ConflictDiffStatusChanged,
				StatusText: "已变更",
				Local: &service.ConflictMediaSideDTO{
					Kind:         "image",
					Label:        "图 1",
					Sublabel:     "1080×1080",
					LocalItemKey: saved.ItemKey,
					LocalRelPath: "cover.png",
				},
				Remote: &service.ConflictMediaSideDTO{
					Kind:     "image",
					Label:    "图 1",
					Sublabel: "2160×2160",
				},
			},
		},
	})

	tt := newTestTester(app.View, 1280, 860)
	tt.Frame()
	if !app.ConflictDiff.Open {
		t.Fatal("expected ConflictDiff modal to be open")
	}

	// Open ImageViewer from the left media card inside ConflictDiffModal.
	tt.Click("媒体并列项 1（本地）查看大图")
	tt.Frame()
	if !app.ImageViewer.Open {
		t.Fatal("expected ImageViewer to open when clicking local image in diff modal")
	}
	if !app.ConflictDiff.Open {
		t.Fatal("expected ConflictDiff modal to stay open behind ImageViewer")
	}

	// Verify ImageViewer shortcuts work while stacked above ConflictDiffModal.
	prevZoom := app.ImageViewer.Zoom
	tt.Key(0, ui.KeyEqual)
	tt.Frame()
	if app.ImageViewer.Zoom <= prevZoom {
		t.Fatalf("expected KeyEqual to zoom ImageViewer above diff modal: before=%v after=%v", prevZoom, app.ImageViewer.Zoom)
	}

	// Pressing Escape must close ImageViewer first while keeping ConflictDiffModal open.
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if app.ImageViewer.Open {
		t.Fatal("expected Escape to close ImageViewer")
	}
	if !app.ConflictDiff.Open {
		t.Fatal("expected ConflictDiff modal to remain open after closing ImageViewer with Escape")
	}

	// Opening PlayerOverlay above ConflictDiffModal: Escape closes PlayerOverlay first.
	app.PlayerOverlay.Open = true
	app.PlayerOverlay.Title = "测试视频"
	tt.Frame()
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if app.PlayerOverlay.Open {
		t.Fatal("expected Escape to close PlayerOverlay")
	}
	if !app.ConflictDiff.Open {
		t.Fatal("expected ConflictDiff modal to remain open after closing PlayerOverlay with Escape")
	}

	// Pressing Escape again with no top media overlay closes ConflictDiffModal.
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if app.ConflictDiff.Open {
		t.Fatal("expected second Escape to close ConflictDiff modal")
	}
}

func TestTasksConflictsDiffModalRendersClickableLinksAndAsymmetry(t *testing.T) {
	t.Parallel()
	app, _, cleanup := newTestUIApp(t)
	defer cleanup()

	rawBackend := app.backend.(*service.Backend)
	desk := rawBackend.Desktop().(*service.MockDesktop)
	const cid = "100808c9a1f5c18abbfc31cecd32f45a14ddc1"

	conflict := service.CacheConflictDTO{
		ID:          "conflict_links_1",
		ItemKey:     "weibo:dynamic:5090000000000401",
		Site:        "weibo",
		Kind:        "dynamic",
		TargetID:    "5090000000000401",
		Title:       "超话链接对比",
		ReasonKind:  service.ConflictReasonText,
		ReasonLabel: "正文编辑",
		State:       service.ConflictStatePending,
	}
	_, locSegs, remSegs := service.DiffTextSideBySide("摄影超话 旧正文内容", "摄影超话 新正文内容与 勘误说明")
	app.OpenTasksConflicts()
	app.OpenConflictDiffModalWithData(service.CacheConflictDiffDTO{
		Conflict:    conflict,
		Local:       service.ConflictDiffSideDTO{Heading: "本地已缓存（旧版 V1）", Text: "摄影超话 旧正文内容"},
		Remote:      service.ConflictDiffSideDTO{Heading: "源站当前（新版 V2）", Text: "摄影超话 新正文内容与 勘误说明"},
		TextChanged: true,
		LocalText:   locSegs,
		RemoteText:  remSegs,
		LocalLinks: []service.TextLinkDTO{
			{Label: "摄影超话", URL: "https://weibo.com/p/" + cid},
			{Label: "恶意脚本", URL: "javascript:alert(1)"},
		},
		RemoteLinks: []service.TextLinkDTO{
			{Label: "摄影超话", URL: "https://weibo.com/p/" + cid},
			{Label: "勘误说明", URL: "https://example.com/errata"},
		},
	})

	tt := newTestTester(app.View, 1280, 860)
	tt.Frame()

	for _, want := range []string{"正文超链接（本地）", "正文超链接（源站）", "本地对比超链接：摄影超话", "源站对比超链接：摄影超话", "源站对比超链接：勘误说明"} {
		if _, ok := tt.Find(want); !ok {
			t.Fatalf("missing expected conflict diff link element %q", want)
		}
	}
	if _, ok := tt.Find("本地对比超链接：恶意脚本"); ok {
		t.Fatal("unsafe javascript: link must NEVER render as clickable pill in conflict diff modal")
	}

	if err := tt.Click("本地对比超链接：摄影超话"); err != nil {
		t.Fatalf("Click local link pill failed: %v", err)
	}
	if err := tt.Click("源站对比超链接：勘误说明"); err != nil {
		t.Fatalf("Click remote link pill failed: %v", err)
	}
	actions := desk.Actions()
	if !slices.Contains(actions, service.RecordedAction{Kind: "url", Target: "https://weibo.com/p/" + cid}) ||
		!slices.Contains(actions, service.RecordedAction{Kind: "url", Target: "https://example.com/errata"}) {
		t.Fatalf("expected conflict diff link clicks recorded in MockDesktop, got %+v", actions)
	}

	// Narrow 720px window must render link pills without horizontal overflow.
	ttNarrow := newTestTester(app.View, 720, 860)
	ttNarrow.Frame()
	if rect, ok := ttNarrow.Find("内容冲突对比弹窗"); !ok {
		t.Fatal("expected diff modal to render at 720px")
	} else if rect.X < -0.5 || rect.X+rect.W > 720.5 {
		t.Fatalf("720px diff modal with links overflows horizontally: %+v", rect)
	}

	// Asymmetric links: local has 0 links, remote has 1 link -> local explicitly shows （无超链接）.
	app.OpenConflictDiffModalWithData(service.CacheConflictDiffDTO{
		Conflict:    conflict,
		Local:       service.ConflictDiffSideDTO{Heading: "本地已缓存（旧版 V1）", Text: "纯文字旧版"},
		Remote:      service.ConflictDiffSideDTO{Heading: "源站当前（新版 V2）", Text: "新版补充 摄影超话"},
		TextChanged: true,
		LocalText:   []service.ConflictTextSegment{{Text: "纯文字旧版", Kind: "removed"}},
		RemoteText:  []service.ConflictTextSegment{{Text: "新版补充 摄影超话", Kind: "added"}},
		RemoteLinks: []service.TextLinkDTO{{Label: "摄影超话", URL: "https://weibo.com/p/" + cid}},
	})
	tt.Frame()
	if !tt.HasText("（无超链接）") {
		t.Fatal("expected explicit （无超链接） indicator on side without hyperlinks")
	}
	if _, ok := tt.Find("源站对比超链接：摄影超话"); !ok {
		t.Fatal("expected remote hyperlink pill to remain visible on asymmetric diff")
	}
}

func makeSynthConflictCoverPNG(t *testing.T, r, g, b uint8) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 64, 40))
	for y := 0; y < 40; y++ {
		for x := 0; x < 64; x++ {
			img.SetRGBA(x, y, color.RGBA{R: r, G: g, B: b, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return buf.Bytes()
}

func newConflictDiffPlayerApp(t *testing.T, seedConflictsJSON string) (*App, *service.Backend, chan func()) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/x/web-interface/nav":
			_, _ = fmt.Fprint(w, `{"code":0,"data":{"isLogin":true,"mid":12345,"uname":"UI测试用户","wbi_img":{"img_url":"https://i0.hdslb.com/bfs/wbi/7cd084941338484aae1ad9425b84077c.png","sub_url":"https://i0.hdslb.com/bfs/wbi/4932caff0ff746eab6f01bf08b70ac45.png"}}}`)
		case "/x/polymer/web-dynamic/v1/detail":
			id := r.URL.Query().Get("id")
			_, _ = fmt.Fprintf(w, `{"code":0,"data":{"item":{"id_str":%q,"type":"DYNAMIC_TYPE_FORWARD","modules":{"module_author":{"mid":20091,"name":"转发作者","pub_ts":1763802200},"module_dynamic":{"desc":{"text":"转发关联视频动态"}}}}}}`, id)
		default:
			http.NotFound(w, r)
		}
	}))
	root := t.TempDir()
	loc := appdirs.Locations{
		Channel:         "dev",
		Mode:            "dev",
		AppName:         "trace-dev",
		DisplayName:     "TRACE Dev",
		DataDir:         filepath.Join(root, "data"),
		DefaultCacheDir: filepath.Join(root, "cache"),
		CredentialsDir:  filepath.Join(root, "data", "credentials"),
		LogsDir:         filepath.Join(root, "data", "logs"),
		LockFile:        filepath.Join(root, "data", "app.lock"),
	}
	if seedConflictsJSON != "" {
		if err := os.MkdirAll(loc.DataDir, 0o700); err != nil {
			srv.Close()
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(loc.DataDir, "cache-conflicts.json"), []byte(seedConflictsJSON), 0o600); err != nil {
			srv.Close()
			t.Fatal(err)
		}
	}
	be, err := service.NewBackend(service.Options{
		Locations: loc,
		BilibiliOpts: bilibili.ClientOptions{
			Endpoints: bilibili.Endpoints{
				APIBase:      srv.URL,
				PassportBase: srv.URL,
				WWWBase:      srv.URL,
				SpaceBase:    srv.URL,
				DynamicBase:  srv.URL,
				LiveAPIBase:  srv.URL,
				LiveWebBase:  srv.URL,
			},
			PacingInterval: -1,
			AllowLocalhost: true,
		},
		Desktop:          service.NewMockDesktop(),
		DisableBgWorkers: true,
	})
	if err != nil {
		srv.Close()
		t.Fatalf("NewBackend: %v", err)
	}
	if _, err := be.ImportCookie(context.Background(), "SESSDATA=synth_diff_ui; bili_jct=csrf_ui; DedeUserID=12345", ""); err != nil {
		_ = be.Close()
		srv.Close()
		t.Fatalf("ImportCookie: %v", err)
	}
	sink := player.NewNullAudioSink()
	fixedNow := time.Unix(1_700_000_000, 0)
	sink.NowFunc = func() time.Time { return fixedNow }
	app := NewApp(be, sink)
	app.CompleteLogin()
	posted := make(chan func(), 64)
	app.BindEventLoop(func(fn func()) { posted <- fn })
	t.Cleanup(func() {
		app.Close()
		_ = be.Close()
		srv.Close()
	})
	return app, be, posted
}

func waitConflictPlayerLoaded(t *testing.T, app *App, tt *ui.Tester, posted chan func()) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for app.PlayerOverlay.Loading {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for PlayerOverlay load from ConflictDiff modal")
		}
		select {
		case fn := <-posted:
			fn()
			tt.Frame()
		case <-time.After(15 * time.Millisecond):
			tt.Frame()
		}
	}
	drainPosted(posted)
	tt.Frame()
	if runtime.GOOS != "windows" && app.PlayerOverlay.DecoderMissing {
		// Linux headless CI has no native MP4 decoder; keep focus/metadata established by openPlayerSegmentAt.
		if err := app.player.LoadDecoder(app.PlayerOverlay.MediaPath, player.NewSynthDecoder(320, 180, 30*time.Second, 30)); err != nil {
			t.Fatalf("LoadDecoder fallback: %v", err)
		}
		app.PlayerOverlay.DecoderMissing = false
		app.PlayerOverlay.MissingReason = ""
		app.PlayerOverlay.LoadError = ""
		if app.PlayerOverlay.LoopMuted {
			app.player.SetMuted(true)
		}
		app.player.Play()
		tt.Frame()
	}
}

func TestTasksConflictsDiffModalPlaysLinkedBilibiliVideoFromButtonAndThumbnail(t *testing.T) {
	t.Parallel()
	const (
		dynID  = "9900000008101"
		bvLink = "BV1SYN8101A"
	)
	seedJSON := `{"version":1,"conflicts":[{"id":"cf_bili_link_ui","itemKey":"bilibili:dynamic:` + dynID + `","site":"bilibili","kind":"dynamic","targetId":"` + dynID + `","title":"转发关联视频动态","detectedAt":"2026-06-01T10:00:00Z","reasonKind":"media_changed","localSummary":"动态附件（0 张图片、1 个关联视频）","remoteSummary":"源站动态关联视频变更为 0 个","remoteFingerprint":"fp_ui_link_8101","state":"pending"}]}`
	app, be, posted := newConflictDiffPlayerApp(t, seedJSON)

	mp4Raw := buildSynthPlayerMP4(t)
	coverPNG := makeSynthConflictCoverPNG(t, 44, 128, 212)

	vidDir := filepath.Join(be.LibraryStore().CacheDir(), "bilibili", "20088", "videos", bvLink)
	if err := os.MkdirAll(vidDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vidDir, "P01.mp4"), mp4Raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vidDir, "cover.png"), coverPNG, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := be.LibraryStore().SaveItem(vidDir, library.ItemMetadata{
		Version:  1,
		ID:       "video:" + bvLink,
		RawID:    bvLink,
		Site:     "bilibili",
		Kind:     "video",
		Status:   "complete",
		Title:    "关联缓存正片标题",
		Duration: 125,
		Author:   library.ItemAuthor{Site: "bilibili", Mid: 20088, Name: "原视频作者"},
		Parts: []library.VideoPartRecord{
			{Page: 1, CID: 8101, Title: "正片", Duration: 125, File: "P01.mp4", Video: library.PartVideoInfo{QualityName: "1080P", Codecs: "avc1"}},
		},
		Media: []library.MediaFile{
			{Role: "cover", Path: "cover.png", Width: 64, Height: 40},
			{Role: "video", Path: "P01.mp4", Duration: 125},
		},
	}); err != nil {
		t.Fatal(err)
	}

	dynDir := filepath.Join(be.LibraryStore().CacheDir(), "bilibili", "20091", "forwards", dynID)
	if err := os.MkdirAll(dynDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dynDir, "orig.json"), []byte(`{"id":"1"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := be.LibraryStore().SaveItem(dynDir, library.ItemMetadata{
		Version:     1,
		ID:          "dynamic:" + dynID,
		Site:        "bilibili",
		Kind:        "dynamic",
		DynamicType: "DYNAMIC_TYPE_FORWARD",
		Status:      "complete",
		Title:       "转发关联视频动态",
		Text:        "转发关联视频动态",
		Author:      library.ItemAuthor{Site: "bilibili", Mid: 20091, Name: "转发作者"},
		Media:       []library.MediaFile{{Role: "snapshot", Path: "orig.json"}},
		Videos:      []string{"video:" + bvLink},
	}); err != nil {
		t.Fatal(err)
	}

	// Run real InspectCacheConflictDiff to exercise end-to-end linked video resolution into the modal.
	diff, err := be.InspectCacheConflictDiff(context.Background(), "cf_bili_link_ui")
	if err != nil {
		t.Fatalf("InspectCacheConflictDiff: %v", err)
	}
	if len(diff.MediaPairs) != 1 || diff.MediaPairs[0].Local == nil || diff.MediaPairs[0].Local.LocalItemKey != "bilibili:video:"+bvLink {
		t.Fatalf("expected resolved linked video in MediaPairs, got %+v", diff.MediaPairs)
	}

	app.OpenTasksConflicts()
	app.OpenConflictDiffModalWithData(diff)

	tt := newTestTester(app.View, 1280, 860)
	tt.Frame()
	if _, ok := tt.Find("媒体并列项 1（本地）播放本地"); !ok {
		t.Fatal("expected 播放本地 button for resolved Bilibili dynamic linked video")
	}
	if _, ok := tt.Find("媒体并列项 1（本地）预览"); !ok {
		t.Fatal("expected accessible thumbnail preview button label")
	}

	// 1. Click "播放本地" button -> opens PlayerOverlay directly for bilibili:video:<BVID> / P01.mp4.
	if err := tt.Click("媒体并列项 1（本地）播放本地"); err != nil {
		t.Fatalf("Click 播放本地 failed: %v", err)
	}
	tt.Frame()
	waitConflictPlayerLoaded(t, app, tt, posted)

	if !app.PlayerOverlay.Open {
		t.Fatal("expected PlayerOverlay to open after clicking 播放本地")
	}
	if app.PlayerOverlay.LoadError != "" {
		t.Fatalf("unexpected PlayerOverlay.LoadError: %q", app.PlayerOverlay.LoadError)
	}
	if app.PlayerOverlay.ItemKey != "bilibili:video:"+bvLink {
		t.Fatalf("PlayerOverlay.ItemKey = %q, want %q", app.PlayerOverlay.ItemKey, "bilibili:video:"+bvLink)
	}
	if !strings.HasSuffix(app.PlayerOverlay.MediaPath, "P01.mp4") {
		t.Fatalf("PlayerOverlay.MediaPath = %q, want suffix P01.mp4", app.PlayerOverlay.MediaPath)
	}
	if !app.ConflictDiff.Open {
		t.Fatal("expected ConflictDiff modal to remain open beneath PlayerOverlay")
	}
	if !app.player.IsPlaying() {
		t.Fatal("expected PlayerOverlay to be playing after loading linked video")
	}

	// Space toggles pause without closing PlayerOverlay or re-clicking 播放本地.
	tt.Key(0, ui.KeySpace)
	tt.Frame()
	if !app.PlayerOverlay.Open {
		t.Fatal("pressing Space closed PlayerOverlay unexpectedly")
	}
	if app.player.IsPlaying() {
		t.Fatal("pressing Space did not pause playback")
	}
	if !app.ConflictDiff.Open {
		t.Fatal("expected ConflictDiff modal to stay open after Space")
	}

	// Escape closes PlayerOverlay first while keeping ConflictDiff modal open.
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if app.PlayerOverlay.Open {
		t.Fatal("expected Escape to close PlayerOverlay")
	}
	if !app.ConflictDiff.Open {
		t.Fatal("expected ConflictDiff modal to stay open after closing PlayerOverlay")
	}

	// 2. Click the thumbnail button ("媒体并列项 1（本地）预览") -> opens PlayerOverlay cleanly as well.
	if err := tt.Click("媒体并列项 1（本地）预览"); err != nil {
		t.Fatalf("Click thumbnail preview failed: %v", err)
	}
	tt.Frame()
	waitConflictPlayerLoaded(t, app, tt, posted)

	if !app.PlayerOverlay.Open || app.PlayerOverlay.LoadError != "" ||
		app.PlayerOverlay.ItemKey != "bilibili:video:"+bvLink ||
		!strings.HasSuffix(app.PlayerOverlay.MediaPath, "P01.mp4") {
		t.Fatalf("thumbnail click PlayerOverlay mismatch: open=%v err=%q key=%q path=%q",
			app.PlayerOverlay.Open, app.PlayerOverlay.LoadError, app.PlayerOverlay.ItemKey, app.PlayerOverlay.MediaPath)
	}

	// Escape closes PlayerOverlay, second Escape closes ConflictDiff.
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if app.PlayerOverlay.Open || !app.ConflictDiff.Open {
		t.Fatalf("after first Escape: player=%v diff=%v, want false/true", app.PlayerOverlay.Open, app.ConflictDiff.Open)
	}
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if app.ConflictDiff.Open {
		t.Fatal("expected second Escape to close ConflictDiff modal")
	}
}

type getLibraryItemErrStub struct {
	service.BackendAPI
	itemErr     error
	missFull    bool
	metaOnlyHit bool
	metaItem    library.ItemMetadata
}

func (s *getLibraryItemErrStub) GetLibraryItem(key string) (library.ItemMetadata, bool, error) {
	if s.itemErr != nil {
		return library.ItemMetadata{}, false, s.itemErr
	}
	if s.missFull {
		return library.ItemMetadata{}, false, nil
	}
	return s.BackendAPI.GetLibraryItem(key)
}

func (s *getLibraryItemErrStub) GetLibraryItemMetaOnly(key string) (library.ItemMetadata, bool, error) {
	if s.metaOnlyHit {
		return s.metaItem, true, nil
	}
	return s.BackendAPI.GetLibraryItemMetaOnly(key)
}

func TestTasksConflictsDiffModalPlaysMP4GIFAndNotifiesOnUncachedVideo(t *testing.T) {
	t.Parallel()
	const (
		wbID       = "5090000000008201"
		biliUncID  = "9900000008202"
		bvUncached = "BV1SYN8202U"
	)
	seedJSON := `{"version":1,"conflicts":[` +
		`{"id":"cf_wb_gif_ui","itemKey":"weibo:dynamic:` + wbID + `","site":"weibo","kind":"dynamic","targetId":"` + wbID + `","title":"动图与实况混排","detectedAt":"2026-06-01T10:00:00Z","reasonKind":"media_changed","localSummary":"共 3 项媒体","remoteSummary":"源站媒体已变更","remoteFingerprint":"fp_ui_wb_8201","state":"pending"},` +
		`{"id":"cf_bili_uncached_ui","itemKey":"bilibili:dynamic:` + biliUncID + `","site":"bilibili","kind":"dynamic","targetId":"` + biliUncID + `","title":"未缓存关联视频","detectedAt":"2026-06-01T10:05:00Z","reasonKind":"media_changed","localSummary":"动态附件（0 张图片、1 个关联视频）","remoteSummary":"源站动态关联视频变更为 0 个","remoteFingerprint":"fp_ui_unc_8202","state":"pending"}` +
		`]}`
	app, be, posted := newConflictDiffPlayerApp(t, seedJSON)

	mp4Raw := buildSynthPlayerMP4(t)
	coverPNG := makeSynthConflictCoverPNG(t, 82, 168, 114)

	wbDir := filepath.Join(be.LibraryStore().CacheDir(), "weibo", "51001", "posts", wbID)
	if err := os.MkdirAll(filepath.Join(wbDir, "images"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wbDir, "images", "01.jpg"), coverPNG, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wbDir, "images", "01.mp4"), mp4Raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wbDir, "images", "02.gif"), coverPNG, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wbDir, "images", "03.jpg"), coverPNG, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wbDir, "images", "03_motion.mp4"), mp4Raw, 0o600); err != nil {
		t.Fatal(err)
	}
	wbItem, err := be.LibraryStore().SaveItem(wbDir, library.ItemMetadata{
		Version: 1,
		ID:      "dynamic:" + wbID,
		Site:    "weibo",
		Kind:    "dynamic",
		Status:  "complete",
		Title:   "动图与实况混排",
		Text:    "动图与实况混排",
		Author:  library.ItemAuthor{Site: "weibo", UID: "51001", Name: "合成博主"},
		Media: []library.MediaFile{
			{Role: "cover", Path: "images/01.jpg"},
			{Role: "image", Path: "images/02.gif", GIF: true},
			{Role: "image", Path: "images/03.jpg", Motion: "images/03_motion.mp4"},
			// Note: images/01.mp4 intentionally registered ONLY via NotePages (not Media) to also test collectPlayableSegments!
		},
		NotePages: []library.NotePageRecord{
			{Index: 1, Kind: "video", GIF: true, Cover: "images/01.jpg", Video: "images/01.mp4", Width: 640, Height: 360, Duration: 3},
			{Index: 2, Kind: "image", GIF: true, Image: "images/02.gif", Width: 400, Height: 400},
			{Index: 3, Kind: "motion", Image: "images/03.jpg", Motion: "images/03_motion.mp4", Width: 800, Height: 1000},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	uncDir := filepath.Join(be.LibraryStore().CacheDir(), "bilibili", "20095", "dynamics", biliUncID)
	if err := os.MkdirAll(uncDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := be.LibraryStore().SaveItem(uncDir, library.ItemMetadata{
		Version: 1,
		ID:      "dynamic:" + biliUncID,
		Site:    "bilibili",
		Kind:    "dynamic",
		Status:  "complete",
		Title:   "未缓存关联视频",
		Text:    "未缓存关联视频",
		Author:  library.ItemAuthor{Site: "bilibili", Mid: 20095, Name: "测试作者"},
		Videos:  []string{"video:" + bvUncached},
	}); err != nil {
		t.Fatal(err)
	}

	// 1. Weibo MP4 GIF opens PlayerOverlay with LoopMuted == true; real .gif and live photo keep 查看大图.
	wbDiff, err := be.InspectCacheConflictDiff(context.Background(), "cf_wb_gif_ui")
	if err != nil {
		t.Fatalf("InspectCacheConflictDiff(weibo gif): %v", err)
	}
	app.OpenTasksConflicts()
	app.OpenConflictDiffModalWithData(wbDiff)

	tt := newTestTester(app.View, 1280, 860)
	tt.Frame()
	if _, ok := tt.Find("媒体并列项 1（本地）播放动图"); !ok {
		t.Fatal("expected 播放动图 button for MP4 animated GIF")
	}
	if _, ok := tt.Find("媒体并列项 1（本地）查看大图"); ok {
		t.Fatal("MP4 animated GIF should render 播放动图 instead of 查看大图")
	}
	if _, ok := tt.Find("媒体并列项 2（本地）查看大图"); !ok {
		t.Fatal("expected 查看大图 button for real .gif image")
	}
	if _, ok := tt.Find("媒体并列项 3（本地）查看大图"); !ok {
		t.Fatal("expected 查看大图 button for live photo with still image")
	}

	if err := tt.Click("媒体并列项 1（本地）播放动图"); err != nil {
		t.Fatalf("Click 播放动图 failed: %v", err)
	}
	tt.Frame()
	waitConflictPlayerLoaded(t, app, tt, posted)

	if !app.PlayerOverlay.Open || !app.PlayerOverlay.LoopMuted || app.PlayerOverlay.LoadError != "" ||
		!strings.HasSuffix(app.PlayerOverlay.MediaPath, filepath.FromSlash("images/01.mp4")) {
		t.Fatalf("MP4 GIF PlayerOverlay mismatch: open=%v loopMuted=%v err=%q path=%q",
			app.PlayerOverlay.Open, app.PlayerOverlay.LoopMuted, app.PlayerOverlay.LoadError, app.PlayerOverlay.MediaPath)
	}
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if app.PlayerOverlay.Open || !app.ConflictDiff.Open {
		t.Fatalf("Escape after MP4 GIF: player=%v diff=%v, want false/true", app.PlayerOverlay.Open, app.ConflictDiff.Open)
	}

	// Real .gif image opens ImageViewer, not PlayerOverlay.
	if err := tt.Click("媒体并列项 2（本地）查看大图"); err != nil {
		t.Fatalf("Click real .gif 查看大图 failed: %v", err)
	}
	tt.Frame()
	if !app.ImageViewer.Open || app.PlayerOverlay.Open {
		t.Fatalf("real .gif click: imageViewer=%v player=%v, want true/false", app.ImageViewer.Open, app.PlayerOverlay.Open)
	}
	tt.Key(0, ui.KeyEscape)
	tt.Frame()

	// 2. Uncached Bilibili linked video shows clean notice without opening empty error player.
	uncDiff, err := be.InspectCacheConflictDiff(context.Background(), "cf_bili_uncached_ui")
	if err != nil {
		t.Fatalf("InspectCacheConflictDiff(uncached): %v", err)
	}
	app.BannerInfo = ""
	app.OpenConflictDiffModalWithData(uncDiff)
	tt.Frame()
	if _, ok := tt.Find("媒体并列项 1（本地）播放本地"); ok {
		t.Fatal("uncached linked video must not render 播放本地 button")
	}
	if err := tt.Click("媒体并列项 1（本地）预览"); err != nil {
		t.Fatalf("Click uncached linked video thumbnail failed: %v", err)
	}
	tt.Frame()
	if app.PlayerOverlay.Open {
		t.Fatal("clicking uncached linked video thumbnail must not open broken PlayerOverlay")
	}
	if app.BannerInfo == "" {
		t.Fatal("expected clean info notice when clicking uncached linked video")
	}

	// 3. Fallback GetLibraryItem -> GetLibraryItemMetaOnly and GetLibraryItem error -> showError.
	origBackend := app.backend
	app.backend = &getLibraryItemErrStub{BackendAPI: origBackend, itemErr: errors.New("synthetic library read error")}
	app.BannerError = ""
	app.openConflictMediaPreview(service.ConflictMediaSideDTO{Kind: "video", LocalItemKey: wbItem.ItemKey, PlayRelPath: "images/01.mp4"}, false)
	if app.PlayerOverlay.Open || !strings.Contains(app.BannerError, "synthetic library read error") {
		t.Fatalf("expected showError on GetLibraryItem failure: player=%v bannerErr=%q", app.PlayerOverlay.Open, app.BannerError)
	}

	app.backend = &getLibraryItemErrStub{BackendAPI: origBackend, missFull: true, metaOnlyHit: true, metaItem: wbItem}
	app.openConflictMediaPreview(service.ConflictMediaSideDTO{Kind: "image", GIF: true, LocalItemKey: wbItem.ItemKey, PlayRelPath: "images/01.mp4"}, false)
	tt.Frame()
	waitConflictPlayerLoaded(t, app, tt, posted)
	if !app.PlayerOverlay.Open || !app.PlayerOverlay.LoopMuted || app.PlayerOverlay.LoadError != "" {
		t.Fatalf("expected GetLibraryItemMetaOnly fallback to open MP4 GIF cleanly: open=%v loopMuted=%v err=%q",
			app.PlayerOverlay.Open, app.PlayerOverlay.LoopMuted, app.PlayerOverlay.LoadError)
	}
	app.closePlayerOverlay()
	app.backend = origBackend

	// 4. Unit check: collectPlayableSegments & isGIFLibrarySegment cover NotePages Video, VideoInfo.File, and Motion.
	noteItem := library.ItemMetadata{
		ItemKey: "x:dynamic:8203",
		NotePages: []library.NotePageRecord{
			{Index: 1, Kind: "video", Video: "pages/v1.mp4"},
			{Index: 2, Kind: "video", GIF: true, VideoInfo: &library.DouyinVideoInfo{File: "pages/gif2.mp4"}},
			{Index: 3, Kind: "motion", Motion: "pages/m3.mp4"},
		},
	}
	segs := collectPlayableSegments(noteItem, "pages/v1.mp4")
	if !slices.Equal(segs, []string{"pages/v1.mp4", "pages/gif2.mp4"}) {
		t.Fatalf("collectPlayableSegments(notePages) = %v, want [pages/v1.mp4 pages/gif2.mp4]", segs)
	}
	motionSegs := collectPlayableSegments(noteItem, "pages/m3.mp4")
	if !slices.Equal(motionSegs, []string{"pages/m3.mp4"}) {
		t.Fatalf("collectPlayableSegments(motion selected) = %v, want [pages/m3.mp4]", motionSegs)
	}
	if !isGIFLibrarySegment(noteItem, "pages/gif2.mp4") {
		t.Fatal("expected isGIFLibrarySegment to recognize NotePages[].VideoInfo.File when np.GIF is true")
	}
}

func TestTasksConflictsDiffModalOfflineStagedPreviewRefreshFallbackAndReadOnlyPlayer(t *testing.T) {
	t.Parallel()
	app, _, cleanup := newTestUIApp(t)
	defer cleanup()

	rawBackend := app.backend.(*service.Backend)
	_, _ = rawBackend.ImportCookie(context.Background(), "SESSDATA=synth; bili_jct=csrf; DedeUserID=12345", "")
	saved := seedSyntheticLocalConflictItem(t, rawBackend)
	coverFull, err := rawBackend.MediaPath(saved.ItemKey, "cover.png")
	if err != nil {
		t.Fatal(err)
	}

	conflict := service.CacheConflictDTO{
		ID: "cf_staged_modal", ItemKey: saved.ItemKey, Site: "bilibili", Kind: "video", TargetID: saved.RawID,
		Title: "离线预缓存对比测试", ReasonKind: service.ConflictReasonParts, ReasonLabel: "分P变更",
		LocalSummary: "共 1 P", RemoteSummary: "共 2 P", State: service.ConflictStatePending,
		StageState: service.ConflictStageStatePartial, StageDegraded: true, StageMissingCount: 1,
	}
	stagedDTO := service.CacheConflictDiffDTO{
		Conflict:            conflict,
		UsingStagedSnapshot: true,
		Local:               service.ConflictDiffSideDTO{Heading: "本地已缓存（旧版 V1）", Summary: "共 1 P", Text: "旧版正文"},
		Remote:              service.ConflictDiffSideDTO{Heading: "已预缓存新版（V2）", Summary: "共 2 P", Text: "新版正文", Note: "本地已就绪 · 离线可看"},
		TextChanged:         true,
		LocalText:           []service.ConflictTextSegment{{Text: "旧版正文", Kind: "removed"}},
		RemoteText:          []service.ConflictTextSegment{{Text: "新版正文", Kind: "added"}},
		MediaPairs: []service.ConflictMediaPairDTO{
			{
				Index: 1, Kind: "image", Status: service.ConflictDiffStatusChanged, StatusText: "已变更",
				Local:  &service.ConflictMediaSideDTO{Kind: "image", Label: "图 1", LocalItemKey: saved.ItemKey, LocalRelPath: "cover.png"},
				Remote: &service.ConflictMediaSideDTO{Kind: "image", Label: "图 1 新版", StageConflictID: conflict.ID, StageRelPath: "images/01.png"},
			},
			{
				Index: 2, Kind: "video", Status: service.ConflictDiffStatusChanged, StatusText: "已变更",
				Local:  &service.ConflictMediaSideDTO{Kind: "video", Label: "P01 旧版", LocalItemKey: saved.ItemKey, LocalRelPath: "cover.png", PlayRelPath: "P01.mp4"},
				Remote: &service.ConflictMediaSideDTO{Kind: "video", Label: "P01 新版", StageConflictID: conflict.ID, StageRelPath: "images/01.png", StagePlayRelPath: "P01.mp4"},
			},
		},
	}
	fallbackDTO := stagedDTO
	fallbackDTO.LiveExpiredFallback = true
	fallbackDTO.Remote.Note = "源站当前已失效，以下继续展示冲突发现时已预缓存的新版内容"

	base := &conflictsBackendStub{BackendAPI: rawBackend, raw: rawBackend, conflicts: []service.CacheConflictDTO{conflict}}
	stub := &conflictDiffStub{
		conflictsBackendStub: base,
		diffToReturn:         stagedDTO,
		refreshToReturn:      &fallbackDTO,
		stageMediaPaths: map[string]string{
			conflict.ID + "::images/01.png": coverFull,
			conflict.ID + "::P01.mp4":       coverFull,
		},
	}
	app.backend = stub
	posted := make(chan func(), 64)
	app.BindEventLoop(func(fn func()) { posted <- fn })
	app.OpenConflictDiffModal(conflict)

	tt := newTestTester(app.View, 1280, 860)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		drainPosted(posted)
		tt.Frame()
		if !app.ConflictDiff.Loading && app.ConflictDiff.Diff != nil && len(app.ConflictDiff.Diff.MediaPairs) == 2 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	drainPosted(posted)
	tt.Frame()

	if !tt.HasText("已预缓存新版（V2）") || !tt.HasText("本地已就绪 · 离线可看") {
		t.Fatal("expected offline staged header and readiness note in diff modal")
	}
	// Clicking 用新版替换 inside modal on degraded partial conflict MUST stay disabled!
	tt.Click("对比弹窗用新版替换")
	tt.Frame()
	if app.ConflictDiff.ReplaceConfirm {
		t.Fatal("modal 用新版替换 must remain disabled on degraded partial conflict")
	}

	// Clicking 刷新对比 calls RefreshCacheConflictDiff and displays LiveExpiredFallback banner!
	tt.Click("刷新冲突差异对比")
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		drainPosted(posted)
		tt.Frame()
		if app.ConflictDiff.Diff != nil && app.ConflictDiff.Diff.LiveExpiredFallback {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	tt.Frame()
	if _, ok := tt.Find("源站失效回退预缓存提示"); !ok {
		t.Fatal("expected LiveExpiredFallback banner after RefreshCacheConflictDiff")
	}
	stub.diffMu.Lock()
	rc := stub.refreshCalls
	stub.diffMu.Unlock()
	if rc == 0 {
		t.Fatal("expected RefreshCacheConflictDiff to be called on 刷新对比")
	}

	// Clicking staged V2 image opens offline ImageViewer with zero remote FetchImage calls!
	tt.Click("媒体并列项 1（源站）查看大图")
	tt.Frame()
	if !app.ImageViewer.Open {
		t.Fatal("expected ImageViewer to open for staged V2 image")
	}
	app.closeImageViewer()
	tt.Frame()

	// Clicking staged V2 video opens read-only PreviewMode PlayerOverlay with PreviewOnCache==nil!
	tt.Click("媒体并列项 2（源站）播放新版")
	tt.Frame()
	if !app.PlayerOverlay.Open || !app.PlayerOverlay.PreviewMode || app.PlayerOverlay.PreviewOnCache != nil {
		t.Fatalf("expected read-only PreviewMode PlayerOverlay with nil PreviewOnCache, got open=%v preview=%v onCache=%v",
			app.PlayerOverlay.Open, app.PlayerOverlay.PreviewMode, app.PlayerOverlay.PreviewOnCache != nil)
	}
	base.mu.Lock()
	fetches := base.fetchImageCalls
	base.mu.Unlock()
	if fetches != 0 {
		t.Fatalf("offline staged conflict preview made %d network FetchImage calls, want 0", fetches)
	}
}
