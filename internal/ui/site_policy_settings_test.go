package ui

import (
	"context"
	"strings"
	"testing"

	"github.com/chialecode/trace/internal/settings"
	"github.com/chialecode/trace/internal/site"
	"github.com/egoist/mygo/ui"
)

func TestNetworkSettingsSitePolicies(t *testing.T) {
	t.Parallel()
	app, _, cleanup := newTestUIApp(t)
	defer cleanup()
	if _, err := app.backend.ImportCookie(context.Background(), "SESSDATA=fixture; DedeUserID=12345", ""); err != nil {
		t.Fatal(err)
	}
	app.CompleteLogin()

	// 1. Settings › 订阅与直播 summarizes per-site hourly quotas (including X 150) and jumps to 网络.
	app.SettingsCategory = "subscription"
	app.Navigate(RouteSettings)
	tt := ui.NewTester(app.View, 1280, 1400)
	settle(tt, 2)
	if !tt.HasText("每小时自动额度：B 站 200 · 抖音 120 · 微博 180 · X 150 次") {
		t.Fatalf("subscription settings missing per-site hourly quota summary: %v", tt.Texts())
	}
	if err := tt.Click("跳转站点请求策略"); err != nil {
		t.Fatal(err)
	}
	settle(tt, 2)
	if app.SettingsCategory != "network" {
		t.Fatalf("clicking jump button went to %q, want network", app.SettingsCategory)
	}

	// 2. Switch active site to X and verify default 150/hr quota is displayed.
	if err := tt.Click("请求策略站点：x"); err != nil {
		t.Fatal(err)
	}
	settle(tt, 2)
	if app.SitePolicy.Site != "x" || app.SitePolicy.HourlyQuota != "150" {
		t.Fatalf("expected X default draft 150, got site=%q quota=%q", app.SitePolicy.Site, app.SitePolicy.HourlyQuota)
	}
	if !tt.HasText("X 当前自动请求额度：已用 0 / 150 次（滚动 1 小时） · 当前策略：平衡（默认）") {
		t.Fatalf("missing X live quota summary in %v", tt.Texts())
	}

	// 3. Switch X to "积极（更快同步）" preset: saves immediately and updates inputs.
	if err := tt.Click("请求策略预设选择：x"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if err := tt.Click("积极（更快同步）"); err != nil {
		t.Fatal(err)
	}
	settle(tt, 2)
	gotX := app.backend.GetSettings().SitePolicy(site.X)
	if gotX.Preset != settings.SitePolicyPresetFast || gotX.HourlyQuota != 240 || gotX.RoundAccountCap != 30 || gotX.BackoffStrategy != settings.BackoffStrategyGentle {
		t.Fatalf("fast preset not applied: %+v", gotX)
	}
	if app.SitePolicy.HourlyQuota != "240" || app.SitePolicy.RoundAccountCap != "30" {
		t.Fatalf("draft inputs did not sync after preset switch: quota=%q cap=%q", app.SitePolicy.HourlyQuota, app.SitePolicy.RoundAccountCap)
	}

	// 4. Switch backoff strategy when inputs are clean: saves immediately and marks preset custom.
	if err := tt.Click("退避策略选择：x"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if err := tt.Click("紧凑阶梯（15 分起，上限 1 小时）"); err != nil {
		t.Fatal(err)
	}
	settle(tt, 2)
	gotX = app.backend.GetSettings().SitePolicy(site.X)
	if gotX.BackoffStrategy != settings.BackoffStrategyShort || gotX.Preset != settings.SitePolicyPresetCustom {
		t.Fatalf("backoff strategy update failed: %+v", gotX)
	}

	// 5. Clearing an input must NOT snap back across frames, and invalid values show inline error without saving.
	app.SitePolicy.HourlyQuota = ""
	tt.Frame()
	tt.Frame()
	if app.SitePolicy.HourlyQuota != "" {
		t.Fatalf("clearing HourlyQuota snapped back to %q", app.SitePolicy.HourlyQuota)
	}
	app.SitePolicy.HourlyQuota = "0"
	tt.Frame()
	if err := tt.Click("保存站点策略：x"); err != nil {
		t.Fatal(err)
	}
	settle(tt, 2)
	if _, ok := tt.Find("站点策略错误"); !ok {
		t.Fatalf("expected inline error for hourly quota 0, got error=%q", app.SitePolicy.Error)
	}
	if app.backend.GetSettings().SitePolicy(site.X).HourlyQuota != 240 {
		t.Fatalf("invalid save corrupted backend hourly quota: %d", app.backend.GetSettings().SitePolicy(site.X).HourlyQuota)
	}

	// 6. Save valid custom values + advanced queue pacing, and verify Check Plan reflects new round cap.
	app.SitePolicy.HourlyQuota = "320"
	app.SitePolicy.RoundAccountCap = "28"
	if err := tt.Click("展开队列节奏高级设置：x"); err != nil {
		t.Fatal(err)
	}
	settle(tt, 2)
	if !app.SitePolicy.AdvancedOpen {
		t.Fatal("advanced queue pacing did not expand")
	}
	if _, ok := tt.Find("站点队列最小间隔输入：x"); !ok {
		t.Fatal("missing queue item min input when advanced is open")
	}
	app.SitePolicy.QueueItemMinSec = "25"
	app.SitePolicy.QueueItemMaxSec = "60"
	tt.Frame()
	if err := tt.Click("保存站点策略：x"); err != nil {
		t.Fatal(err)
	}
	settle(tt, 2)
	if app.SitePolicy.Error != "" {
		t.Fatalf("unexpected validation error on valid save: %q", app.SitePolicy.Error)
	}
	gotX = app.backend.GetSettings().SitePolicy(site.X)
	if gotX.HourlyQuota != 320 || gotX.RoundAccountCap != 28 || gotX.QueueItemMinSec != 25 || gotX.QueueItemMaxSec != 60 {
		t.Fatalf("custom site policy not saved: %+v", gotX)
	}

	// Verify 订阅 › 检查计划 displays live round cap 28 for X.
	app.Navigate(RouteSubscriptions + "/checks")
	settle(tt, 2)
	foundCap := false
	for _, txt := range tt.Texts() {
		if strings.Contains(txt, "X 28 个账号") {
			foundCap = true
			break
		}
	}
	if !foundCap {
		t.Fatalf("check plan head did not reflect custom X round cap 28: %v", tt.Texts())
	}

	// 7. Reset single site (X) and reset all sites.
	app.Navigate(RouteSettings)
	app.SettingsCategory = "network"
	settle(tt, 2)
	if err := tt.Click("恢复站点默认策略：x"); err != nil {
		t.Fatal(err)
	}
	settle(tt, 2)
	gotX = app.backend.GetSettings().SitePolicy(site.X)
	if gotX.Preset != settings.SitePolicyPresetBalanced || gotX.HourlyQuota != 150 || gotX.RoundAccountCap != 15 {
		t.Fatalf("single site reset failed: %+v", gotX)
	}

	// Customize Weibo, then reset all sites.
	if err := tt.Click("请求策略站点：weibo"); err != nil {
		t.Fatal(err)
	}
	settle(tt, 2)
	if err := tt.Click("请求策略预设选择：weibo"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if err := tt.Click("保守（护号优先）"); err != nil {
		t.Fatal(err)
	}
	settle(tt, 2)
	if app.backend.GetSettings().AllSitePoliciesDefault() {
		t.Fatal("expected AllSitePoliciesDefault=false after customizing weibo")
	}
	if err := tt.Click("恢复全部站点默认策略"); err != nil {
		t.Fatal(err)
	}
	settle(tt, 2)
	if !app.backend.GetSettings().AllSitePoliciesDefault() {
		t.Fatalf("reset all sites failed: %+v", app.backend.GetSettings().SitePolicies)
	}
}

func TestNetworkSettingsSitePoliciesResponsiveWidths(t *testing.T) {
	t.Parallel()
	app, _, cleanup := newTestUIApp(t)
	defer cleanup()
	if _, err := app.backend.ImportCookie(context.Background(), "SESSDATA=fixture; DedeUserID=12345", ""); err != nil {
		t.Fatal(err)
	}
	app.CompleteLogin()
	app.Navigate(RouteSettings)
	app.SettingsCategory = "network"
	app.SitePolicy.Site = "x"
	app.SitePolicy.AdvancedOpen = true

	labels := []string{
		"请求策略站点：bilibili",
		"请求策略站点：douyin",
		"请求策略站点：weibo",
		"请求策略站点：x",
		"站点当前额度状态：x",
		"请求策略预设选择：x",
		"退避策略选择：x",
		"站点每小时额度输入：x",
		"站点单轮上限输入：x",
		"站点账号间隔输入：x",
		"站点API间隔输入：x",
		"站点API抖动输入：x",
		"展开队列节奏高级设置：x",
		"站点队列最小间隔输入：x",
		"站点队列最大间隔输入：x",
		"站点队列0API最小间隔输入：x",
		"站点队列0API最大间隔输入：x",
		"站点队列长歇最小条数输入：x",
		"站点队列长歇最大条数输入：x",
		"站点队列长歇最小时长输入：x",
		"站点队列长歇最大时长输入：x",
		"站点队列退避冷却最小输入：x",
		"站点队列退避冷却最大输入：x",
		"恢复站点默认策略：x",
		"保存站点策略：x",
		"恢复全部站点默认策略",
	}

	for _, w := range []int{720, 1000, 1280} {
		tt := ui.NewTester(app.View, w, 1600)
		settle(tt, 2)
		wf := float32(w)
		for _, lbl := range labels {
			r, ok := tt.Find(lbl)
			if !ok {
				t.Fatalf("width %d missing label %q", w, lbl)
			}
			if r.X < -0.5 || r.X+r.W > wf+0.5 || r.W <= 0 || r.H <= 0 {
				t.Fatalf("width %d label %q overflowed or collapsed: %+v", w, lbl, r)
			}
		}
	}
}
