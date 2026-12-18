package theme

import (
	"testing"

	"github.com/egoist/mygo/ui"
)

func TestGlassPrimitivesRenderAndInteractAcrossPreferences(t *testing.T) {
	prefs := []struct {
		name string
		pref ui.Preferences
	}{
		{name: "standard", pref: ui.Preferences{ReduceMotion: true}},
		{name: "reduce_transparency", pref: ui.Preferences{ReduceMotion: true, ReduceTransparency: true}},
		{name: "high_contrast", pref: ui.Preferences{ReduceMotion: true, HighContrast: true}},
	}

	for _, tc := range prefs {
		t.Run(tc.name, func(t *testing.T) {
			selTab := 0
			selSeg := 0
			backTapped := false

			view := func(c *ui.Context) {
				c.SetTheme(TraceTheme())
				ui.Box(c).Fill().Background(ColorCanvas).Children(func() {
					ui.Column(c).Fill().Children(func() {
						GlassTopBar(c, GlassTopBarOptions{
							Title: "测试标题",
							Leading: func() {
								if GlassBackButton(c, "返回测试").Clicked() {
									backTapped = true
								}
							},
							SubHeader: func() {
								GlassSegmented(c, &selSeg, "分段切换", "全部", "视频", "图文")
							},
						})
						ui.Column(c).FillWidth().Padding(14).Gap(12).Children(func() {
							GlassCard(c).Padding(14).Gap(8).Children(func() {
								ui.Text(c, "玻璃卡片内容").FontSize(14).TextColor(ColorTextMain)
								MediaGlassBadge(c, "01:23")
							})
							PrimaryPillButton(c, "主按钮", "主按钮").FillWidth()
							SecondaryPillButton(c, "次按钮", "次按钮").FillWidth()
							DangerOutlinePillButton(c, "危险按钮", "危险按钮").FillWidth()
						})
					})
					GlassFloatingTabBar(c, &selTab, false,
						FloatingTabItem{Label: "主页", IconName: "home"},
						FloatingTabItem{Label: "媒体库", IconName: "library"},
						FloatingTabItem{Label: "订阅", IconName: "subscriptions"},
						FloatingTabItem{Label: "任务", IconName: "tasks", Badge: "3"},
						FloatingTabItem{Label: "我的电脑", IconName: "computer"},
					)
				})
			}

			for _, sz := range [][2]int{{360, 800}, {412, 915}} {
				tt := ui.NewTesterWith(view, sz[0], sz[1], ui.TesterOptions{Preferences: tc.pref})
				tt.Frame()
				for _, info := range tt.AccessAll() {
					if info.Bounds.W <= 0 || info.Bounds.H <= 0 || info.Offscreen {
						continue
					}
					if info.Bounds.X < -1 || info.Bounds.X+info.Bounds.W > float32(sz[0])+1 {
						t.Fatalf("%s (%dx%d): horizontal overflow on %q: %+v", tc.name, sz[0], sz[1], info.Name, info.Bounds)
					}
				}
				if sz[0] == 360 {
					if err := tt.Click("视频"); err != nil {
						t.Fatalf("%s: click segment 视频 failed: %v", tc.name, err)
					}
					tt.Frame()
					if selSeg != 1 {
						t.Fatalf("%s: expected selSeg=1, got %d", tc.name, selSeg)
					}
					if err := tt.Click("任务"); err != nil {
						t.Fatalf("%s: click tab 任务 failed: %v", tc.name, err)
					}
					tt.Frame()
					if selTab != 3 {
						t.Fatalf("%s: expected selTab=3, got %d", tc.name, selTab)
					}
					if err := tt.Click("返回测试"); err != nil {
						t.Fatalf("%s: click back failed: %v", tc.name, err)
					}
					tt.Frame()
					if !backTapped {
						t.Fatalf("%s: expected backTapped=true", tc.name)
					}
					selSeg = 0
					selTab = 0
					backTapped = false
				}
			}
		})
	}
}

func TestPaintIconDrawsCloseAndAllNamedIcons(t *testing.T) {
	countBrightPixels := func(iconName string) int {
		tt := ui.NewTesterWith(func(c *ui.Context) {
			c.SetTheme(TraceTheme())
			ui.Box(c).Fill().Background(ui.Hex("#000000")).Center().Children(func() {
				DrawIcon(c, iconName, 24, ColorWhite, 2.0)
			})
		}, 32, 32, ui.TesterOptions{Preferences: ui.Preferences{ReduceMotion: true}})
		tt.Frame()
		img := tt.Image()
		b := img.Bounds()
		bright := 0
		for y := b.Min.Y; y < b.Max.Y; y++ {
			for x := b.Min.X; x < b.Max.X; x++ {
				r, g, bl, _ := img.At(x, y).RGBA()
				if r>>8 > 160 && g>>8 > 160 && bl>>8 > 160 {
					bright++
				}
			}
		}
		return bright
	}

	if got := countBrightPixels("nonexistent-icon"); got != 0 {
		t.Fatalf("expected 0 bright pixels for unknown icon, got %d", got)
	}
	for _, name := range []string{
		"home", "library", "subscriptions", "tasks", "computer",
		"qr", "alert-circle", "arrow-left", "close", "x", "shield-check",
	} {
		if got := countBrightPixels(name); got < 12 {
			t.Fatalf("PaintIcon(%q) rendered too few bright pixels (%d); expected visible vector icon", name, got)
		}
	}
}

func TestColorAccentGlassTintFollowsAccent(t *testing.T) {
	orig := ColorAccent
	defer func() { ColorAccent = orig }()

	ColorAccent = ui.Hex("#1a73e8")
	blue := ColorAccentGlassTint(0.88)
	if !(blue.B > blue.G && blue.G > blue.R) {
		t.Fatalf("expected blue-tinted glass for stable accent, got %+v", blue)
	}

	ColorAccent = ui.Hex("#0a8754")
	green := ColorAccentGlassTint(0.88)
	if !(green.G > green.B && green.B > green.R) {
		t.Fatalf("expected green-tinted glass for dev accent, got %+v", green)
	}
}
