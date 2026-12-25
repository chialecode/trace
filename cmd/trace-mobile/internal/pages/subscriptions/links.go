package subscriptions

import (
	"context"
	"strings"
	"time"

	"trace.invalid/trace/cmd/trace-mobile/internal/pagekit"
	"trace.invalid/trace/cmd/trace-mobile/internal/theme"
	"trace.invalid/trace/internal/companionapi"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/mobile"
)

type linkEditor struct {
	open, saving          bool
	label, draft, message string
	request               *companionapi.CustomLinkDTO
}

func (p *Page) renderLinks(c *ui.Context, h pagekit.Host, sub companionapi.SubscriptionDTO) {
	if !sub.CanAddLink && len(sub.Links) == 0 {
		return
	}
	ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(6).Children(func() {
		if sub.CanAddLink && theme.SecondaryPillButton(c, "添加链接", "添加自定义链接").Disabled(p.linkEditor.saving).Clicked() {
			p.linkEditor = linkEditor{open: true}
		}
		ui.ScrollHorizontal(c).Grow(1).Basis(0).Height(44).Scrollbars(false).Children(func() {
			ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
				for _, link := range sub.Links {
					lbl := firstNonEmpty(link.Label, link.URL)
					btn := ui.ButtonBase(c.Key("link-"+link.URL)).Label("打开外部链接："+lbl).Radius(999).Padding(6, 12).Height(44).MaxWidth(220).ClipX().Background(theme.ColorAccentBg).Center().Shrink(0)
					btn.Children(func() {
						ui.Text(c, "↗ "+lbl).FontSize(12).FontWeight(500).TextColor(theme.ColorAccent).SingleLine().Shrink(1)
					})
					if btn.Clicked() {
						p.openCustomLink(h, link.URL)
					}
				}
			})
		})
	})
}

func (p *Page) openCustomLink(h pagekit.Host, address string) {
	if err := h.OpenExternal(address); err != nil {
		p.actionErr = "无法打开链接：" + err.Error()
	}
}

func (p *Page) renderLinkSheet(c *ui.Context, h pagekit.Host, sub companionapi.SubscriptionDTO) {
	mobile.Sheet(c, &p.linkEditor.open, mobile.SheetOptions{Detents: []float32{0.55, 0.92}, Label: "添加自定义链接"}, func() {
		theme.Scroll(c).Fill().Children(func() {
			ui.Column(c).FillWidth().Padding(14, 16, 28, 16).Gap(12).Children(func() {
				ui.Text(c, "添加链接").FontSize(18).FontWeight(700).TextColor(theme.ColorTextMain)
				ui.TextInput(c, &p.linkEditor.label).Label("链接名称").Placeholder("名称（选填）").FillWidth().MinHeight(44)
				ui.TextInput(c, &p.linkEditor.draft).Label("链接地址").Placeholder("https://…").FillWidth().MinHeight(44)
				if p.linkEditor.message != "" {
					ui.Text(c, p.linkEditor.message).FontSize(13).TextColor(theme.ColorError)
				}
				if theme.PrimaryPillButton(c, "添加", "确认添加链接").Disabled(p.linkEditor.saving).FillWidth().Clicked() {
					p.saveLink(h, sub.ID)
				}
				if theme.SecondaryPillButton(c, "取消", "取消添加链接").FillWidth().Clicked() {
					p.linkEditor.open = false
				}
			})
		})
	})
}

func (p *Page) saveLink(h pagekit.Host, id string) {
	cli := h.Client()
	if cli == nil || p.linkEditor.saving {
		return
	}
	req := &companionapi.CustomLinkDTO{Label: strings.TrimSpace(p.linkEditor.label), URL: strings.TrimSpace(p.linkEditor.draft)}
	if req.URL == "" {
		p.linkEditor.message = "请填写链接地址"
		return
	}
	p.linkEditor.request = req
	gen := p.sessionGen
	p.linkEditor.saving = true
	p.linkEditor.message = ""
	p.actionErr = ""
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		var resp companionapi.SubscriptionDetailResponse
		err := cli.DoJSON(ctx, "POST", companionapi.SubscriptionLinksPath(id), req, &resp)
		h.Update(func() {
			if p.sessionGen != gen || p.detailSubID != id || p.linkEditor.request != req {
				return
			}
			p.linkEditor.saving = false
			if err != nil {
				if p.linkEditor.open {
					p.linkEditor.message = formatActionError(err, "")
				} else {
					p.actionErr = formatActionError(err, "")
				}
				return
			}
			p.linkEditor = linkEditor{}
			if p.detailSub != nil {
				p.detailSub.Links = resp.Subscription.Links
			}
		})
	}()
}
