package ui

import (
	"fmt"
	"trace.invalid/trace/internal/subscription"
	"github.com/egoist/mygo/ui"
)

type bioDialog struct {
	open                   bool
	subID, site, uid, name string
	row                    subscription.BioVersion
	message                string
}

func (a *App) loadBio(version int) {
	st := &a.bio
	row, err := a.backend.AccountBio(st.subID, st.site+":"+st.uid, version)
	if err != nil {
		st.message = "读取账号简介失败"
		return
	}
	st.row = row
	st.message = ""
}

func (a *App) renderBioDialog(c *ui.Context, w, h float32) {
	st := &a.bio
	closeDialog := func() { a.bio = bioDialog{} }
	renderDialog(c, &st.open, "关闭账号简介（点击空白处）", "账号简介对话框", min(530, w-40), 0, closeDialog, func() {
		ui.Text(c, "账号简介").FontSize(18).FontWeight(600).TextColor(ColorTextMain)
		ui.Text(c, st.name+" · "+siteDisplayName(st.site)).FontSize(13).TextColor(ColorTextMuted).SingleLine()
		row := st.row
		switch {
		case st.message != "":
			renderErrorBanner(c, "账号简介错误", st.message, nil)
		case row.Version == 0:
			ui.Text(c, "暂无简介记录，全部缓存时会自动保存。").FontSize(14).TextColor(ColorTextMuted)
		default:
			ui.Text(c, fmt.Sprintf("版本 %d / %d · %s 采集", row.Version, row.Latest, formatUpdateHistoryTime(row.ObservedAt))).FontSize(12).TextColor(ColorTextMuted)
			ui.Scroll(c.Key(row.Version)).FillWidth().MaxHeight(max(100, min(340, h-275))).Children(func() {
				ui.Column(c).FillWidth().Gap(10).ClipX().Children(func() {
					if row.Text == "" {
						ui.Text(c, "简介为空").TextColor(ColorTextMuted)
					} else {
						a.renderRichText(c, row.Text, nil, richTextOptions{Site: st.site, Label: "账号简介正文", LocalOnly: true})
					}
					if row.Website != "" {
						a.renderRichText(c, row.Website, nil, richTextOptions{Site: st.site, Label: "账号主页链接", LocalOnly: true})
					}
				})
			})
		}
		ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
			if row.Latest > 1 {
				if OutlinePillButton(c, "上一版", "查看上一版简介").Disabled(row.Version <= 1).Clicked() {
					a.loadBio(row.Version - 1)
				}
				if OutlinePillButton(c, "下一版", "查看下一版简介").Disabled(row.Version >= row.Latest).Clicked() {
					a.loadBio(row.Version + 1)
				}
			}
			ui.Box(c).Grow(1)
			if OutlinePillButton(c, "关闭", "关闭账号简介").Clicked() {
				closeDialog()
			}
		})
	})
}
