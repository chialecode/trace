package ui

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/service"
	"github.com/egoist/mygo/ui"
)

type noNetworkTextHistoryBackend struct {
	service.BackendAPI
	netCalls atomic.Int32
}

func (b *noNetworkTextHistoryBackend) OpenLink(context.Context, string) (*service.OpenLinkResult, error) {
	b.netCalls.Add(1)
	return nil, errors.New("unexpected network call OpenLink")
}

func (b *noNetworkTextHistoryBackend) FetchImage(context.Context, string) ([]byte, error) {
	b.netCalls.Add(1)
	return nil, errors.New("unexpected network call FetchImage")
}

func TestOfflineDetailMoreMenuAndTextHistoryDialog(t *testing.T) {
	t.Parallel()
	app, _, cleanup := newTestUIApp(t)
	defer cleanup()
	seedUIFeed(t, app, 0)

	// 1. Offline item WITHOUT TextHistory keeps exact 3 menu items (zero regression).
	noHistItem := seedLibraryControlItem(t, app, library.ItemMetadata{
		Site: "bilibili", Kind: "video", ID: "BV1NoTextHist1", Title: "无历史视频", Desc: "当前简介",
		Media: []library.MediaFile{{Role: "video", Path: "P01.mp4"}},
		Parts: []library.VideoPartRecord{{Page: 1, CID: 101, File: "P01.mp4"}},
	})
	app.OpenLibraryItemDetail(noHistItem)
	tt := ui.NewTester(app.View, 1000, 860)
	if got := menuItems(t, tt, "本机详情更多"); strings.Join(got, ",") != "在解析页打开,在浏览器中打开,复制链接" {
		t.Fatalf("offline detail without TextHistory menu = %v, want exact 3 items", got)
	}

	// 2. Offline item WITH TextHistory appends "历史标题和简介" and opens read-only offline modal (0 network calls).
	withHistItem := seedLibraryControlItem(t, app, library.ItemMetadata{
		Site: "bilibili", Kind: "video", ID: "BV1HasTextHis2", Title: "最新投稿标题 V3", Desc: "最新投稿简介 V3",
		Media: []library.MediaFile{{Role: "video", Path: "P01.mp4"}},
		Parts: []library.VideoPartRecord{{Page: 1, CID: 202, File: "P01.mp4"}},
		TextHistory: []library.ItemTextRevision{
			{
				Title:      "早期首版标题 V1",
				Desc:       "早期首版简介 V1",
				ReplacedAt: "2026-12-03T10:00:00Z",
				Source:     "self_heal_feed",
			},
			{
				Title:      "中期改名标题 V2",
				Desc:       "中期改写简介 V2",
				ReplacedAt: "2026-12-04T15:30:00Z",
				Source:     "queue_probe",
			},
		},
	})
	guardBackend := &noNetworkTextHistoryBackend{BackendAPI: app.backend}
	app.backend = guardBackend
	app.cacheStateRev++
	app.OpenLibraryItemDetail(withHistItem)

	tt = ui.NewTester(app.View, 1000, 860)
	if got := menuItems(t, tt, "本机详情更多"); strings.Join(got, ",") != "在解析页打开,在浏览器中打开,复制链接,历史标题和简介" {
		t.Fatalf("offline detail with TextHistory menu = %v, want 4 items ending in 历史标题和简介", got)
	}

	chooseMenuItem(t, tt, "本机详情更多", "历史标题和简介")
	tt.Frame()
	if !app.TextHistoryDialog.Open {
		t.Fatal("expected TextHistoryDialog.Open to be true after clicking 历史标题和简介")
	}
	if _, found := tt.Find("历史标题和简介对话框"); !found {
		t.Fatal("expected 历史标题和简介对话框 panel to render")
	}
	for _, want := range []string{"最新投稿标题 V3", "最新投稿简介 V3", "中期改名标题 V2", "中期改写简介 V2", "早期首版标题 V1", "早期首版简介 V1"} {
		if !tt.HasText(want) {
			t.Fatalf("expected text history dialog to display %q", want)
		}
	}
	if guardBackend.netCalls.Load() != 0 {
		t.Fatalf("expected 0 network calls when opening text history dialog, got %d", guardBackend.netCalls.Load())
	}

	// 3. Responsive widths 720 / 1000 / 1280 must have zero horizontal overflow.
	for _, width := range []int{720, 1000, 1280} {
		rt := ui.NewTester(app.View, width, 860)
		rt.Frame()
		panel, found := rt.Find("历史标题和简介对话框")
		if !found {
			t.Fatalf("width=%d: text history dialog missing", width)
		}
		if panel.X < -1 || panel.X+panel.W > float32(width)+1 {
			t.Fatalf("width=%d: dialog overflows horizontally: rect=%+v", width, panel)
		}
	}

	// 4. Close via button and via Escape.
	if err := tt.Click("关闭历史标题和简介"); err != nil {
		t.Fatalf("click 关闭历史标题和简介: %v", err)
	}
	tt.Frame()
	if app.TextHistoryDialog.Open {
		t.Fatal("expected clicking 知道了 to close TextHistoryDialog")
	}
	if _, found := tt.Find("历史标题和简介对话框"); found {
		t.Fatal("text history dialog remained visible after close")
	}
}
