package subscriptions

import (
	"context"
	"strings"
	"time"

	"trace.invalid/trace/cmd/trace-mobile/internal/pagekit"
	"trace.invalid/trace/cmd/trace-mobile/internal/theme"
	"trace.invalid/trace/internal/companionapi"
	"trace.invalid/trace/internal/social"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/mobile"
)

type profileEditor struct {
	open, saving   bool
	draft, message string
}

var profileIcons = social.Icons(ui.MustParseSVG)

func (p *Page) renderProfiles(c *ui.Context, h pagekit.Host, sub companionapi.SubscriptionDTO) {
	if sub.ProfileStatus == "" && len(sub.Profiles) == 0 {
		return
	}
	ui.ScrollHorizontal(c).FillWidth().Height(44).Scrollbars(false).Children(func() {
		ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
			for _, link := range sub.Profiles {
				name, address := social.Profile(link.URL)
				icon := profileIcons[name]
				if icon == nil {
					continue
				}
				btn := ui.ButtonBase(c.Key("profile-"+address)).Label("打开社交主页："+name+" · "+strings.TrimPrefix(address, "https://")).Size(44, 44).Center().Radius(22).Background(theme.ColorBgSecondary).Shrink(0)
				btn.Children(func() { ui.Image(c, icon).Size(24, 24) })
				if btn.Clicked() {
					p.openProfile(h, address)
				}
			}

		})
	})
	if sub.ProfileStatus != "" {
		ui.Text(c, sub.ProfileStatus).FontSize(12).TextColor(theme.ColorTextMuted).SingleLine()
	}
}

func (p *Page) openProfile(h pagekit.Host, address string) {
	if err := h.OpenExternal(address); err != nil {
		p.actionErr = "无法打开链接：" + err.Error()
	}
}

func (p *Page) renderProfileSheet(c *ui.Context, h pagekit.Host, sub companionapi.SubscriptionDTO) {
	mobile.Sheet(c, &p.profile.open, mobile.SheetOptions{Detents: []float32{0.55, 0.92}, Label: "添加社交主页"}, func() {
		ui.Scroll(c).Fill().Children(func() {
			ui.Column(c).FillWidth().Padding(14, 16, 28, 16).Gap(12).Children(func() {
				ui.Text(c, "添加主页或聚合页").FontSize(18).FontWeight(700).TextColor(theme.ColorTextMain)
				ui.Text(c, "电脑会每天同步 lit.link、Linktree、Link3 等 HTTPS 聚合页。").FontSize(13).TextColor(theme.ColorTextMuted)
				ui.TextInput(c, &p.profile.draft).Label("主页地址").Placeholder("https://…").FillWidth().MinHeight(44)
				if p.profile.message != "" {
					ui.Text(c, p.profile.message).FontSize(13).TextColor(theme.ColorError)
				}
				if theme.PrimaryPillButton(c, "添加", "确认添加主页").FillWidth().Clicked() {
					p.saveProfile(h, sub.ID, false)
				}
				if theme.SecondaryPillButton(c, "取消", "取消添加主页").FillWidth().Clicked() {
					p.profile.open = false
				}
			})
		})
	})
}

func (p *Page) saveProfile(h pagekit.Host, id string, refresh bool) {
	cli := h.Client()
	if cli == nil || p.profile.saving {
		return
	}
	req := companionapi.SubscriptionLinkRequest{Refresh: refresh}
	if !refresh {
		req.URL = strings.TrimSpace(p.profile.draft)
		if req.URL == "" {
			p.profile.message = "请填写主页地址"
			return
		}
	}
	gen := p.sessionGen
	p.profile.saving = true
	p.profile.message = ""
	p.actionErr = ""
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		var resp companionapi.SubscriptionDetailResponse
		err := cli.DoJSON(ctx, "POST", companionapi.SubscriptionLinksPath(id), req, &resp)
		h.Update(func() {
			if p.sessionGen != gen || p.detailSubID != id {
				return
			}
			p.profile.saving = false
			if err != nil {
				if p.profile.open {
					p.profile.message = formatActionError(err, "")
				} else {
					p.actionErr = formatActionError(err, "")
				}
				return
			}
			p.profile = profileEditor{}
			p.detailSub = &resp.Subscription
		})
	}()
}
