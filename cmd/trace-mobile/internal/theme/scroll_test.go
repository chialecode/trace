package theme

import (
	"github.com/egoist/mygo/ui"
	"testing"
)

func TestVerticalPullAndReverse(t *testing.T) {
	for _, n := range []int{1, 20} {
		var refresh ui.RefreshState
		var list ui.ListState
		calls := 0
		tt := ui.NewTester(func(c *ui.Context) {
			el := ui.List(c, &list, n, func(i int) { ui.Text(c, "卡片").Label("row").Height(60) }).FillWidth().Height(500)

			if VerticalScroll(c, el, &refresh) {
				calls++
			}
		}, 360, 500)
		tt.Frame()
		if n == 1 {
			before, ok := tt.Find("row")
			tt.FingerDown(160, 420)
			tt.FingerMove(160, 400)
			tt.FingerMove(160, 180)
			if after, _ := tt.Find("row"); !ok || after.H != before.H {
				t.Fatalf("short list stretched: %v -> %v", before, after)
			}
			tt.FingerCancel()
		}
		tt.FingerDown(160, 80)
		tt.FingerMove(160, 100)
		tt.FingerMove(160, 385)
		tt.FingerMove(160, 20)
		if row, ok := tt.Find("row"); n == 1 && (!ok || row.H != 60) {
			t.Fatalf("reversed pull stretched row: %v", row)
		}
		tt.FingerUp(160, 20)
		if calls != 0 {
			t.Fatal("canceled pull triggered refresh")
		}
		tt.Scroll(160, 140, 0, -4000)
		tt.Frame()
		tt.FingerDown(160, 80)
		tt.FingerMove(160, 100)
		tt.FingerMove(160, 385)
		tt.FingerUp(160, 385)
		tt.Frame()
		if n == 1 && calls == 0 {
			// Desktop MyGo disables touch overscroll. Compare with its native pull gesture.
			var native ui.RefreshState
			probe := ui.NewTester(func(c *ui.Context) { ui.Scroll(c).Fill().PullToRefresh(&native) }, 360, 500)
			probe.Frame()
			probe.FingerDown(160, 80)
			probe.FingerMove(160, 100)
			probe.FingerMove(160, 385)
			probe.FingerUp(160, 385)
			if !native.Refreshing {
				t.Skip("native pull disabled by platform")
			}
		}
		if calls != 1 || !refresh.Refreshing {
			t.Fatalf("%d rows, refresh count %d", n, calls)
		}
	}
}
