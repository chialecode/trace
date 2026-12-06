package ui

import (
	"testing"

	"github.com/egoist/mygo/ui"
)

func TestSettingsMultiPartOptionRemovedAcrossWidths(t *testing.T) {
	app, _, cleanup := newTestUIApp(t)
	defer cleanup()

	app.DraftSettings = app.backend.GetSettings()
	app.Navigate(RouteSettings)

	for _, cat := range []struct {
		key           string
		requiredText  string
		requiredLabel string
	}{
		{key: "download", requiredText: "同时下载数", requiredLabel: "选择并发任务数"},
		{key: "quality", requiredText: "视频清晰度", requiredLabel: "选择首选画质"},
	} {
		app.SettingsCategory = cat.key
		for _, w := range []int{1280, 1000, 720} {
			tt := ui.NewTester(app.View, w, 860)
			tt.Frame()

			if !tt.HasText(cat.requiredText) {
				t.Fatalf("category=%s width=%d: missing expected setting text %q", cat.key, w, cat.requiredText)
			}
			r, ok := tt.Find(cat.requiredLabel)
			if !ok || r.W <= 0 || r.H <= 0 || r.X < -0.5 || r.X+r.W > float32(w)+0.5 {
				t.Fatalf("category=%s width=%d: control %q missing or overflows viewport: ok=%v rect=%+v",
					cat.key, w, cat.requiredLabel, ok, r)
			}

			for _, forbiddenText := range []string{"多 P 视频", "只缓存第 1 P", "缓存全部分 P"} {
				if tt.HasText(forbiddenText) {
					t.Fatalf("category=%s width=%d: removed multi-P setting text %q still rendered", cat.key, w, forbiddenText)
				}
			}
			if _, found := tt.Find("选择多P策略"); found {
				t.Fatalf("category=%s width=%d: removed multi-P setting label 选择多P策略 still rendered", cat.key, w)
			}
		}
	}
}
