package theme

import (
	"github.com/egoist/mygo/plugins/glass"
	"github.com/egoist/mygo/ui"
)

// Concentric radii and floating chrome spacing tokens following iOS 26 Liquid Glass HIG.
const (
	CardRadius              = float32(18)
	InnerRadius             = float32(12)
	ThumbRadius             = float32(14)
	FloatingTabBarClearance = float32(94)

	keyboardInsetThreshold = float32(120)
)

// FloatingTabItem configures one tab inside GlassFloatingTabBar.
type FloatingTabItem struct {
	Label    string
	IconName string
	Badge    string
	Dot      bool
}

// GlassFloatingTabBar renders the iOS 26 style floating Liquid Glass capsule
// bottom tab bar above a progressive ScrollEdge, automatically hiding when the
// on-screen IME keyboard is open.
func GlassFloatingTabBar(c *ui.Context, selected *int, opaque bool, items ...FloatingTabItem) ui.Element {
	_, _, bottom, _ := c.SafeArea()
	if bottom > keyboardInsetThreshold {
		return ui.Box(c).Hidden(true)
	}

	if !opaque {
		// Soft bottom scroll-edge pocket so scrolled cards and thumbnails glide
		// smoothly beneath the floating capsule dock and refract through it.
		ui.Box(c).
			Absolute().Bottom(0).Left(0).Right(0).Height(96).ZIndex(24).
			PassThrough().
			Material(glass.ScrollEdge{Bottom: true, Background: ColorCanvas})
	}

	dock := ui.Row(c).
		Absolute().Bottom(10).Left(12).Right(12).ZIndex(30).
		Padding(5, 6).
		Gap(2).
		Radius(32).
		Shadow(0, 10, 28, -4, ColorShadowFloat).
		AlignItems(ui.Center).
		Role(ui.RoleTabList).
		Label("底部导航栏")

	if opaque {
		dock.Background(ColorBgMain)
	} else {
		dock.Material(glass.Glass{Style: glass.Regular, Tint: ColorGlassTintChrome}).Border(1, ColorGlassRim)
	}
	dock.Children(func() {
		for i, it := range items {
			on := i == *selected
			col := ColorTextMuted
			stroke := float32(1.75)
			weight := 500
			if on {
				col = ColorAccent
				stroke = 2.1
				weight = 600
			}

			tab := ui.Column(c.Key(i)).
				Grow(1).Basis(0).
				Height(54).
				Radius(27).
				AlignItems(ui.Center).
				Justify(ui.Center).
				Gap(2).
				ClipX().
				Role(ui.RoleTab).
				Label(it.Label).
				Checked(on)

			if on {
				tab.Background(ColorAccent.Alpha(0.13)).
					Border(1, ColorAccent.Alpha(0.20))
			} else if tab.Pressed() {
				tab.Background(ColorPressed)
			} else if tab.Hovered() {
				tab.Background(ColorHover)
			}

			iconName := it.IconName
			badge := it.Badge
			showDot := it.Dot
			tab.Children(func() {
				iconWrap := ui.Box(c).Size(28, 22).Center()
				iconWrap.Children(func() {
					ui.Box(c).Size(21, 21).Draw(func(p *ui.Painter, r ui.Rect) {
						PaintIcon(p, r, iconName, col, stroke)
					})
					if badge != "" {
						ui.Box(c).
							Absolute().Top(-4).Right(-8).ZIndex(2).
							MinWidth(17).Height(17).
							Padding(0, 4).
							Radius(999).
							Background(ColorError).
							Border(1.5, ColorWhite).
							Center().
							Children(func() {
								ui.Text(c, badge).FontSize(9.5).FontWeight(700).TextColor(ColorWhite).SingleLine()
							})
					} else if showDot {
						ui.Box(c).
							Absolute().Top(-2).Right(-4).ZIndex(2).
							Size(9, 9).
							Radius(4.5).
							Background(ColorAccent).
							Border(1.5, ColorWhite)
					}
				})
				ui.Text(c, it.Label).FontSize(10.5).FontWeight(weight).TextColor(col).SingleLine()
			})

			if tab.Clicked() && !on {
				*selected = i
				dock.SetChanged()
			}
		}
	})
	return dock
}

// GlassTopBarOptions configures the translucent Liquid Glass top navigation header.
type GlassTopBarOptions struct {
	Title     string
	Subtitle  string
	Leading   func()
	Trailing  func()
	SubHeader func()
}

// GlassTopBar renders a crisp iOS 26 Liquid Glass navigation header with
// optional circular leading/trailing glass controls and unified frosted
// sub-header area (segmented switcher, filter bar, or action strip).
func GlassTopBar(c *ui.Context, o GlassTopBarOptions) ui.Element {
	isSubPage := o.Leading != nil
	titleSize := float32(23)
	titleWeight := 700
	topPad := float32(10)
	botPad := float32(10)
	if isSubPage {
		titleSize = 17
		titleWeight = 600
		topPad = 8
		botPad = 8
	}
	if o.SubHeader != nil {
		botPad = 10
	}

	bar := ui.Column(c).
		FillWidth().
		Shrink(0).
		Material(glass.Glass{Style: glass.Regular, Tint: ColorGlassTintHeader}).
		ClipX().
		Role(ui.RoleGroup)

	bar.Children(func() {
		ui.Row(c).
			FillWidth().
			Padding(topPad, 16, botPad, 16).
			Gap(10).
			AlignItems(ui.Center).
			ClipX().
			Children(func() {
				if o.Leading != nil {
					ui.Row(c).AlignItems(ui.Center).Shrink(0).Children(o.Leading)
				}
				ui.Column(c).Grow(1).Basis(0).Gap(1).ClipX().Children(func() {
					ui.Text(c, o.Title).
						FontSize(titleSize).
						FontWeight(titleWeight).
						TextColor(ColorTextMain).
						SingleLine().
						Role(ui.RoleHeading).
						Level(1)
					if o.Subtitle != "" {
						ui.Text(c, o.Subtitle).
							FontSize(12).
							TextColor(ColorTextMuted).
							SingleLine()
					}
				})
				if o.Trailing != nil {
					ui.Row(c).AlignItems(ui.Center).Justify(ui.End).Gap(8).Shrink(0).Children(o.Trailing)
				}
			})

		if o.SubHeader != nil {
			ui.Column(c).FillWidth().Padding(0, 14, 10, 14).Gap(8).ClipX().Children(o.SubHeader)
		}
	})
	return bar
}

// GlassBackButton renders a tactile 44dp circular Liquid Glass back control.
func GlassBackButton(c *ui.Context, label string) ui.Element {
	if label == "" {
		label = "返回"
	}
	btn := ui.ButtonBase(c).
		Label(label).
		Size(44, 44).
		Radius(22).
		Material(glass.Glass{Style: glass.Regular, Tint: ColorGlassTintPill, Interactive: true}).
		Shadow(0, 2, 8, -2, ColorShadowSoft).
		Center().
		Shrink(0)
	btn.Children(func() {
		DrawIcon(c, "arrow-left", 19, ColorTextMain, 2.0)
	})
	return btn
}

// GlassIconCircle renders a circular interactive Liquid Glass icon button.
func GlassIconCircle(c *ui.Context, label string, size float32, icon func()) ui.Element {
	if size <= 0 {
		size = 44
	}
	btn := ui.ButtonBase(c).
		Label(label).
		Size(size, size).
		Radius(size/2).
		Material(glass.Glass{Style: glass.Regular, Tint: ColorGlassTintPill, Interactive: true}).
		Shadow(0, 2, 8, -2, ColorShadowSoft).
		Center().
		Shrink(0)
	btn.Children(icon)
	return btn
}

// GlassSegmented renders an equal-width full-bleed iOS 26 Liquid Glass capsule
// segmented control where every segment shares width evenly and the active
// segment floats inside an elevated specular glass pill.
func GlassSegmented(c *ui.Context, selected *int, label string, options ...string) ui.Element {
	track := ui.Row(c).
		FillWidth().
		Padding(4).
		Gap(4).
		Radius(999).
		Background(ui.RGBA(15, 23, 42, 0.06)).
		AlignItems(ui.Center).
		ClipX().
		Role(ui.RoleTabList).
		Label(label)

	track.Children(func() {
		for i, opt := range options {
			on := i == *selected
			txtCol := ColorTextMuted
			weight := 500
			if on {
				txtCol = ColorTextMain
				weight = 600
			}
			seg := ui.ButtonBase(c.Key(i)).
				Grow(1).Basis(0).
				MinHeight(36).
				Padding(6, 4).
				Radius(999).
				Center().
				ClipX().
				Role(ui.RoleTab).
				Label(opt).
				Checked(on)
			if on {
				seg.Material(glass.Glass{Style: glass.Regular, Tint: ui.RGBA(255, 255, 255, 0.90), Interactive: true}).
					Border(1, ColorGlassRim).
					Shadow(0, 2, 8, -1, ui.RGBA(15, 23, 42, 0.10))
			} else if seg.Pressed() {
				seg.Background(ColorPressed)
			} else if seg.Hovered() {
				seg.Background(ColorHover)
			}
			seg.Children(func() {
				ui.Text(c, opt).FontSize(13).FontWeight(weight).TextColor(txtCol).SingleLine()
			})
			if seg.Clicked() && !on {
				*selected = i
				track.SetChanged()
			}
		}
	})
	return track
}

// GlassCard returns an elevated, crisp rounded content card for placement on ColorCanvas.
func GlassCard(c *ui.Context) ui.Element {
	return ui.Column(c).
		FillWidth().
		Radius(CardRadius).
		Background(ColorBgMain).
		Shadow(0, 3, 14, -2, ColorShadowSoft).
		ClipX()
}

// QuoteSection keeps a whole chain on one surface, with a common text inset.
func QuoteSection(c *ui.Context, label string, nested bool) ui.Element {
	section := ui.Column(c).Label(label).FillWidth().Gap(6).ClipX()
	if nested {
		return section.Padding(8, 0, 0, 0)
	}
	return section.Padding(12).Radius(ThumbRadius).Background(ColorBgPanel)
}

// GlassSectionTitle renders a clean inset-grouped section header.
func GlassSectionTitle(c *ui.Context, title string) ui.Element {
	return ui.Text(c, title).
		FontSize(13).
		FontWeight(600).
		TextColor(ColorTextMuted).
		Padding(0, 6)
}

// GlassInsetDivider renders a delicate iOS-style inset hairline divider inside cards.
func GlassInsetDivider(c *ui.Context) {
	ui.Box(c).FillWidth().Padding(0, 16).Children(func() {
		ui.Box(c).FillWidth().Height(1).Background(ColorBorder)
	})
}

// MediaGlassBadge renders a crisp dark translucent Liquid Glass capsule overlaid
// on video thumbnails or images (duration, photo count, Live Photo, GIF, quality).
func MediaGlassBadge(c *ui.Context, text string) ui.Element {
	return ui.Box(c).
		Padding(3, 8).
		Radius(999).
		Material(glass.Glass{Style: glass.Clear, Tint: ui.RGBA(12, 16, 24, 0.58)}).
		Border(1, ColorGlassRimDark).
		Children(func() {
			ui.Text(c, text).FontSize(10.5).FontWeight(600).TextColor(ColorWhite).SingleLine()
		})
}

// MediaGlassPlayBadge renders a circular translucent Liquid Glass play lens over video covers.
func MediaGlassPlayBadge(c *ui.Context, size float32, icon func()) ui.Element {
	return ui.Box(c).
		Size(size, size).
		Radius(size/2).
		Material(glass.Glass{Style: glass.Clear, Tint: ui.RGBA(12, 16, 24, 0.44)}).
		Border(1, ui.RGBA(255, 255, 255, 0.36)).
		Shadow(0, 4, 14, 0, ui.RGBA(0, 0, 0, 0.28)).
		Center().
		Children(icon)
}

// DarkGlassCircleButton renders an interactive dark Liquid Glass circular overlay
// button for full-screen media viewers and video players.
func DarkGlassCircleButton(c *ui.Context, label string, size float32) ui.Element {
	if size <= 0 {
		size = 44
	}
	return ui.ButtonBase(c).
		Label(label).
		Size(size, size).
		Radius(size/2).
		Material(glass.Glass{Style: glass.Clear, Tint: ColorGlassTintDark, Interactive: true}).
		Border(1, ColorGlassRimDark).
		Shadow(0, 4, 14, 0, ui.RGBA(0, 0, 0, 0.28)).
		Center().
		Shrink(0)
}

// DarkGlassPillButton renders an interactive dark Liquid Glass capsule overlay
// button for full-screen media viewers and video players.
func DarkGlassPillButton(c *ui.Context, label string, minH float32, tint ui.Color) ui.Element {
	if minH <= 0 {
		minH = 40
	}
	if tint.A == 0 {
		tint = ColorGlassTintDark
	}
	return ui.ButtonBase(c).
		Label(label).
		MinHeight(minH).
		Padding(7, 14).
		Radius(999).
		Material(glass.Glass{Style: glass.Clear, Tint: tint, Interactive: true}).
		Border(1, ColorGlassRimDark).
		Shadow(0, 4, 14, 0, ui.RGBA(0, 0, 0, 0.26)).
		Center().
		Shrink(0)
}

// DarkGlassBar returns a floating dark Liquid Glass container bar for video/image overlays.
func DarkGlassBar(c *ui.Context, radius float32) ui.Element {
	if radius <= 0 {
		radius = 26
	}
	return ui.Column(c).
		Radius(radius).
		Material(glass.Glass{Style: glass.Clear, Tint: ui.RGBA(14, 18, 26, 0.62)}).
		Border(1, ColorGlassRimDark).
		Shadow(0, 8, 24, -2, ui.RGBA(0, 0, 0, 0.34)).
		ClipX()
}

// CompactGlassPillButton renders a compact 36dp interactive frosted glass pill button
// (used for top-bar filter buttons, section clear/action pills, etc.).
func CompactGlassPillButton(c *ui.Context, label string, active bool) ui.Element {
	tint := ColorGlassTintPill
	if active {
		tint = ColorAccentGlassTint(0.90)
	}
	return ui.ButtonBase(c).
		Label(label).
		MinHeight(36).
		Padding(6, 13).
		Radius(999).
		Material(glass.Glass{Style: glass.Regular, Tint: tint, Interactive: true}).
		Shadow(0, 2, 8, -2, ColorShadowSoft).
		Center().
		Shrink(0)
}
