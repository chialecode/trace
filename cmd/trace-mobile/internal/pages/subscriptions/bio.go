package subscriptions

import (
	"context"
	"fmt"
	"time"

	"trace.invalid/trace/cmd/trace-mobile/internal/mediaview"
	"trace.invalid/trace/cmd/trace-mobile/internal/pagekit"
	"trace.invalid/trace/cmd/trace-mobile/internal/theme"
	"trace.invalid/trace/internal/companionapi"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/mobile"
)

type bioSheet struct {
	open, loading            bool
	key, name, site, message string
	row                      companionapi.AccountBioDTO
}

func (p *Page) loadBio(h pagekit.Host, version int) {
	st, cli, gen, id := p.bio, h.Client(), p.sessionGen, p.detailSubID
	if st.loading {
		return
	}
	if cli == nil {
		st.message = "请先连接电脑"
		return
	}
	st.loading = true
	st.message = ""
	path := companionapi.AccountBioPath(id, st.key, version)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
		defer cancel()
		var row companionapi.AccountBioDTO
		err := cli.DoJSON(ctx, "GET", path, nil, &row)
		h.Update(func() {
			if gen != p.sessionGen || id != p.detailSubID || p.bio != st || !st.open {
				return
			}
			st.loading = false
			if err != nil {
				st.message = formatActionError(err, st.site)
				return
			}
			st.row = row
		})
	}()
}

func (p *Page) renderBio(c *ui.Context, h pagekit.Host) {
	st := p.bio
	if st == nil {
		return
	}
	mobile.Sheet(c, &st.open, mobile.SheetOptions{Detents: []float32{0.62, 0.94}, Label: "账号简介"}, func() {
		ui.Column(c).FillWidth().Grow(1).Basis(0).Padding(14, 18, 24, 18).Gap(12).Children(func() {
			ui.Text(c, "账号简介 · "+st.name).FontSize(18).FontWeight(600).SingleLine().TextColor(theme.ColorTextMain)
			row := st.row
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
				if row.Latest > 1 {
					if theme.SecondaryPillButton(c, "上一版", "查看上一版简介").Disabled(st.loading || row.Version <= 1).Clicked() {
						p.loadBio(h, row.Version-1)
					}
					if theme.SecondaryPillButton(c, "下一版", "查看下一版简介").Disabled(st.loading || row.Version >= row.Latest).Clicked() {
						p.loadBio(h, row.Version+1)
					}
				}
				ui.Box(c).Grow(1)
				if theme.SecondaryPillButton(c, "关闭", "关闭账号简介").Clicked() {
					st.open = false
				}
			})
			switch {
			case st.loading:
				ui.Text(c, "正在读取简介…").TextColor(theme.ColorTextMuted)
			case st.message != "":
				ui.Text(c, st.message).TextColor(theme.ColorError)
			case row.Version == 0:
				ui.Text(c, "暂无简介记录，全部缓存时会自动保存。").TextColor(theme.ColorTextMuted)
			default:
				at, _ := time.Parse(time.RFC3339, row.ObservedAt)
				ui.Text(c, fmt.Sprintf("版本 %d / %d · %s 采集", row.Version, row.Latest, at.Local().Format("2006-01-02 15:04"))).FontSize(12).TextColor(theme.ColorTextMuted)
				theme.Scroll(c.Key(row.Version)).FillWidth().Grow(1).Basis(0).Children(func() {
					ui.Column(c).FillWidth().Gap(12).Children(func() {
						if row.Text == "" {
							ui.Text(c, "简介为空").TextColor(theme.ColorTextMuted)
						} else {
							mediaview.LinkedText(c, h, st.site, row.Text, nil, "").FontSize(15).LineHeight(theme.LineHeightBody).TextColor(theme.ColorTextMain)
						}
						if row.Website != "" {
							mediaview.LinkedText(c, h, st.site, row.Website, nil, "").FontSize(14).TextColor(theme.ColorTextMain)
						}
					})
				})
			}

		})
	})
}
