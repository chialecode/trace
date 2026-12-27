package ui

import (
	"context"
	"testing"

	"trace.invalid/trace/internal/service"
)

type quarantineStubBackend struct {
	service.BackendAPI
	notices     []service.QuarantineNoticeDTO
	dismissed   []string
	revealedIDs []string
}

func (s *quarantineStubBackend) ListQuarantineNotices() ([]service.QuarantineNoticeDTO, error) {
	out := make([]service.QuarantineNoticeDTO, len(s.notices))
	copy(out, s.notices)
	return out, nil
}

func (s *quarantineStubBackend) PendingQuarantineNoticeCount() int {
	return len(s.notices)
}

func (s *quarantineStubBackend) DismissQuarantineNotice(id string) error {
	s.dismissed = append(s.dismissed, id)
	kept := s.notices[:0]
	for _, n := range s.notices {
		if n.ID != id {
			kept = append(kept, n)
		}
	}
	s.notices = kept
	return nil
}

func (s *quarantineStubBackend) RevealQuarantineNoticeDir(id string) error {
	s.revealedIDs = append(s.revealedIDs, id)
	return nil
}

func TestTasksAttentionQuarantineNoticesRenderDismissAndResponsiveLayout(t *testing.T) {
	t.Parallel()
	app, _, cleanup := newTestUIApp(t)
	defer cleanup()

	rawBackend := app.backend.(*service.Backend)
	_, _ = rawBackend.ImportCookie(context.Background(), "SESSDATA=synth; bili_jct=csrf; DedeUserID=12345", "")
	app.RefreshData()

	stub := &quarantineStubBackend{
		BackendAPI: app.backend,
		notices: []service.QuarantineNoticeDTO{
			{
				ID:            "qn_0123456789abcdef0123",
				ItemKey:       "bilibili:dynamic:910999",
				Site:          "bilibili",
				Kind:          "dynamic",
				Title:         "中断替换隔离文件测试条目",
				QuarantineDir: ".trace-quarantine-20261205-120000-deadbeef",
				Files:         []string{"images/01.jpg", "images/02.jpg"},
				Reason:        "检测到上次替换中断残留的未匹配文件，已原样移入条目隔离目录（未删除）",
				Source:        service.QuarantineNoticeSourceSwapRecovery,
				DetectedAt:    "2026-12-05T12:00:00Z",
			},
		},
	}
	app.backend = stub
	app.Navigate(RouteTasks)
	app.selectTasksAttention()

	if got := app.attentionItemCount(); got != 1 {
		t.Fatalf("attentionItemCount() = %d, want 1", got)
	}

	// Quarantine notices remain actionable even if Watch Later could not load.
	app.WatchLater.TasksLoadError = "测试错误"
	ttErr := newTestTester(app.View, 1000, 760)
	ttErr.Frame()
	if _, ok := ttErr.Find("待处理分节：已隔离文件提醒"); !ok || !ttErr.HasText("重新加载") {
		t.Fatal("missing quarantine notice or retry after task loading error")
	}
	app.WatchLater.TasksLoadError = ""

	// Render at 720, 1000, and 1280 widths and assert quarantine section is present with zero overflow.
	for _, w := range []int{720, 1000, 1280} {
		tt := newTestTester(app.View, w, 760)
		tt.Frame()
		if _, ok := tt.Find("待处理分节：已隔离文件提醒"); !ok {
			t.Fatalf("width=%d: missing quarantine notice section", w)
		}
		if _, ok := tt.Find("隔离文件卡片：qn_0123456789abcdef0123"); !ok {
			t.Fatalf("width=%d: missing quarantine notice card", w)
		}
		if _, ok := tt.Find("待处理空状态"); ok {
			t.Fatalf("width=%d: unexpected empty state while quarantine notice is present", w)
		}
		if _, ok := tt.Find("待处理子标签栏"); !ok {
			t.Fatalf("width=%d: missing 3-tab attention bar", w)
		}
		// Ensure all quarantine card controls stay within viewport width (zero horizontal overflow).
		for _, lbl := range []string{
			"隔离提醒查看本地：qn_0123456789abcdef0123",
			"隔离提醒显示目录：qn_0123456789abcdef0123",
			"关闭隔离提醒：qn_0123456789abcdef0123",
		} {
			r, ok := tt.Find(lbl)
			if !ok {
				t.Fatalf("width=%d: missing button %q", w, lbl)
			}
			if r.X < -0.5 || r.X+r.W > float32(w)+0.5 || r.W <= 0 || r.H <= 0 {
				t.Fatalf("width=%d: button %q overflows viewport: %+v", w, lbl, r)
			}
		}
	}

	// Clicking "查看本地" when the local item is missing writes to QuarantineActionError,
	// NEVER polluting ConflictActionError.
	tt := newTestTester(app.View, 1280, 760)
	tt.Frame()
	if err := tt.Click("隔离提醒查看本地：qn_0123456789abcdef0123"); err != nil {
		t.Fatalf("failed to click open-local button: %v", err)
	}
	if app.QuarantineActionError == "" {
		t.Fatal("expected missing local item error in QuarantineActionError")
	}
	if app.ConflictActionError != "" {
		t.Fatalf("ConflictActionError polluted by quarantine open-local action: %q", app.ConflictActionError)
	}

	// Clicking reveal calls RevealQuarantineNoticeDir.
	if err := tt.Click("隔离提醒显示目录：qn_0123456789abcdef0123"); err != nil {
		t.Fatalf("failed to click reveal button: %v", err)
	}
	if len(stub.revealedIDs) != 1 || stub.revealedIDs[0] != "qn_0123456789abcdef0123" {
		t.Fatalf("revealedIDs = %+v, want [qn_0123456789abcdef0123]", stub.revealedIDs)
	}

	// Clicking "知道了" dismisses notice and returns to standard empty state cleanly.
	if err := tt.Click("关闭隔离提醒：qn_0123456789abcdef0123"); err != nil {
		t.Fatalf("failed to click dismiss button: %v", err)
	}
	tt.Frame()
	if len(stub.dismissed) != 1 || stub.dismissed[0] != "qn_0123456789abcdef0123" {
		t.Fatalf("dismissed = %+v, want [qn_0123456789abcdef0123]", stub.dismissed)
	}
	if app.attentionItemCount() != 0 {
		t.Fatalf("attentionItemCount() = %d after dismiss, want 0", app.attentionItemCount())
	}
	if _, ok := tt.Find("待处理分节：已隔离文件提醒"); ok {
		t.Fatal("quarantine notice section still rendered after dismissal")
	}
	if _, ok := tt.Find("待处理空状态"); !ok {
		t.Fatal("expected empty state after dismissing the only quarantine notice")
	}
}
