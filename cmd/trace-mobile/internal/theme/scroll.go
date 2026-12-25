package theme

import "github.com/egoist/mygo/ui"

// Scroll keeps native focus reveal and keyboard scrolling, but clamps precise
// drags at the viewport boundaries instead of stretching the entire page.
func Scroll(c *ui.Context) ui.Element {
	el := ui.Scroll(c)
	VerticalScroll(c, el, nil)
	return el
}

// VerticalScroll also works on a virtual List. Leave in-bounds movements to
// MyGo so its row anchors and inertia work normally. Only consume the excess
// at either edge, except intentional pulls starting from the top.
func VerticalScroll(c *ui.Context, el ui.Element, refresh *ui.RefreshState) bool {
	st := ui.Local(el, "vertical-scroll", func() ui.ScrollState { return ui.ScrollState{} })
	el.TrackScroll(st)
	type pullState struct {
		distance float32
		canceled bool
	}
	pull := ui.Local(el, "pull-distance", func() pullState { return pullState{} })
	el.HandleInput(func(ev ui.InputEvent) bool {
		if ev.Kind != ui.InputScroll || !ev.Precise {
			return false
		}
		// The first pan after touch slop is a zero step. A short list
		// can undo a pull, but must not stretch on a fresh upward drag.
		if ev.DY == 0 && ev.DX == 0 {
			*pull = pullState{}
		}
		if pull.canceled {
			return true
		}
		// A single reverse step can cross both boundaries on a short page.
		if pull.distance > 0 && ev.DY > pull.distance+st.MaxY {
			pull.canceled = true
			st.Y = st.MaxY
			return true
		}
		if refresh != nil && !refresh.Refreshing && !ev.Momentum && st.Y == 0 && (ev.DY < 0 || pull.distance > 0) {
			pull.distance = max(0, pull.distance-ev.DY)
			return false
		}
		y := st.Y + ev.DY
		if y >= 0 && y <= st.MaxY {
			return false
		}
		st.Y = min(st.MaxY, max(0, y))
		return true
	})
	if refresh == nil || !el.PullToRefresh(refresh) {
		return false
	}
	if pull.canceled {
		refresh.Refreshing = false
		return false
	}
	return true
}
