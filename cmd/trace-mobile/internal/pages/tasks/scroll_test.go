package tasks

import (
	"fmt"
	"testing"
	"time"

	"trace.invalid/trace/cmd/trace-mobile/internal/theme"
	"trace.invalid/trace/internal/companionapi"
	"github.com/egoist/mygo/ui"
)

func scrollFixture(n int) *ui.Tester {
	p := New()
	h := newFakeHost(nil)
	for i := range n {
		id := fmt.Sprint(i)
		p.downloads = append(p.downloads, companionapi.DownloadTaskDTO{TaskID: id, Title: "下载任务 " + id, Status: "running", Progress: 0.4, Site: "bilibili"})
	}
	return ui.NewTester(func(c *ui.Context) { c.SetTheme(theme.TraceTheme()); p.View(c, h) }, 360, 680)
}

func TestTaskReverseAtBottom(t *testing.T) {
	tt := scrollFixture(12)
	tt.Scroll(180, 450, 0, 8000)
	tt.Frame()
	row := func() ui.Rect {
		b, ok := tt.Find("下载任务卡片：11")
		if !ok || b.Y < 150 || b.Y+b.H > 680 {
			t.Fatalf("cannot see last card: %+v", b)
		}
		return b
	}
	move := func(y float32) { tt.Advance(time.Second / 120); tt.FingerMove(180, y) }
	before := row()
	tt.FingerDown(180, 460)
	move(440)
	move(240)
	move(264)
	if after := row(); after.H != before.H || after.Y != before.Y+24 {
		t.Fatalf("reverse drag did not move 24dp immediately: %+v -> %+v", before, after)
	}
	tt.FingerCancel()
}

func BenchmarkTaskScroll(b *testing.B) {
	for _, count := range []int{10, 200} {
		b.Run(fmt.Sprint(count), func(b *testing.B) {
			tt := scrollFixture(count)
			tt.Frame()
			b.ReportAllocs()
			for i := 0; b.Loop(); i++ {
				dy := float32(9)
				if i%60 >= 30 {
					dy = -dy
				}
				tt.Scroll(180, 450, 0, dy)
			}
		})
	}
}
