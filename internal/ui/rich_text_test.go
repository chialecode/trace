package ui

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode"

	"github.com/chialecode/trace/internal/credential"
	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/service"
	"github.com/chialecode/trace/internal/site"
	"github.com/chialecode/trace/internal/subscription"
	"github.com/egoist/mygo/ui"
)

func TestClickableHyperlinksAcrossViewsAndCachedItems(t *testing.T) {
	t.Parallel()
	app, stub, cleanup := newWeiboUITestHarness(t)
	defer cleanup()

	desk := stub.raw.Desktop().(*service.MockDesktop)
	if _, err := stub.raw.ImportCookie(context.Background(), "SESSDATA=synth_bili; bili_jct=csrf; DedeUserID=12345", ""); err != nil {
		t.Fatalf("ImportCookie: %v", err)
	}
	stub.mu.Lock()
	stub.wbStatus = credential.Status{Site: string(site.Weibo), LoggedIn: true, State: "logged_in", UID: "100000001", Uname: "测试账号"}
	stub.mu.Unlock()

	// 1. Weibo online post detail: structured links (including duplicate "网页链接" labels and retweet links)
	// render as clickable labels without exposing raw URLs, and clicking opens the exact target URL.
	app.CurrentWeiboPost = &service.WeiboPostView{
		Mid:       "5000000000009101",
		Author:    service.WeiboAuthorDTO{UID: "500000001", ScreenName: "技术频道_微博"},
		CreatedAt: 1710005000,
		Text:      "发布归档说明 #系统工程# 第一篇 网页链接 第二篇 网页链接 欢迎查阅。",
		Links: []service.TextLinkDTO{
			{Label: "#系统工程#", URL: "https://s.weibo.com/weibo?q=%23%E7%B3%BB%E7%BB%9F%E5%B7%A5%E7%A8%8B%23"},
			{Label: "网页链接", URL: "https://example.com/first-doc"},
			{Label: "网页链接", URL: "https://example.com/second-doc"},
		},
		IsRetweet: true,
		Retweeted: &service.WeiboPostView{
			Mid:       "5000000000009100",
			Author:    service.WeiboAuthorDTO{UID: "500000002", ScreenName: "原博主"},
			CreatedAt: 1710004000,
			Text:      "原博附架构参考 规范指南 供对照。",
			Links: []service.TextLinkDTO{
				{Label: "规范指南", URL: "https://example.org/architecture-spec"},
			},
			CanonicalURL: "https://weibo.com/500000002/5000000000009100",
		},
		CanonicalURL: "https://weibo.com/500000001/5000000000009101",
		CacheKey:     "weibo:dynamic:5000000000009101",
	}
	app.CurrentLibraryDetail = nil
	app.CurrentRoute = RouteWeiboPost

	tt := ui.NewTester(app.View, 1280, 960)
	tt.Frame()

	for _, rawAddr := range []string{"https://example.com/first-doc", "https://example.com/second-doc", "https://example.org/architecture-spec"} {
		if tt.HasText(rawAddr) {
			t.Fatalf("Weibo post detail should render concise link labels instead of raw URL %q", rawAddr)
		}
	}
	if err := tt.Click("打开链接：网页链接"); err != nil {
		t.Fatalf("Click first 网页链接 failed: %v", err)
	}
	if err := tt.Click("打开链接：网页链接 (2)"); err != nil {
		t.Fatalf("Click second 网页链接 failed: %v", err)
	}
	if err := tt.Click("打开链接：规范指南"); err != nil {
		t.Fatalf("Click retweet 规范指南 failed: %v", err)
	}
	actions := desk.Actions()
	for _, wantURL := range []string{
		"https://example.com/first-doc",
		"https://example.com/second-doc",
		"https://example.org/architecture-spec",
	} {
		if !slices.Contains(actions, service.RecordedAction{Kind: "url", Target: wantURL}) {
			t.Fatalf("expected MockDesktop url %q, got %+v", wantURL, actions)
		}
	}

	// 2. Cached items (both new structured item.Links AND legacy already-cached "标题 (https://...)" / raw URLs)
	// work in Home feed AND offline /library/item view!
	legacyDir := filepath.Join(stub.raw.LibraryStore().CacheDir(), "weibo", "500000001_技术频道_微博", "posts", "5000000000009102")
	savedLegacy, err := stub.raw.LibraryStore().SaveItem(legacyDir, library.ItemMetadata{
		Version:   1,
		ID:        "dynamic:5000000000009102",
		RawID:     "5000000000009102",
		Site:      "weibo",
		Kind:      "dynamic",
		TypeLabel: "微博",
		Status:    "complete",
		Title:     "既有缓存微博兼容测试",
		Text:      "历史缓存条目：参考 合成主页 (https://weibo.com/u/1000000001) 以及裸链接 https://docs.example.com/2026/handbook/intro?from=feed 结束。",
		URL:       "https://weibo.com/500000001/5000000000009102",
		PubTs:     1710006000,
		CachedAt:  "2026-03-03T10:00:00Z",
		Author:    library.ItemAuthor{Site: "weibo", UID: "500000001", Name: "技术频道_微博"},
	})
	if err != nil {
		t.Fatalf("SaveItem(legacy): %v", err)
	}

	app.OpenLibraryItemDetail(savedLegacy)
	tt.Frame()
	if tt.HasText("https://weibo.com/u/1000000001") || tt.HasText("https://docs.example.com") {
		t.Fatal("legacy cached item still rendered raw https:// URL text instead of concise hyperlink label")
	}
	if err := tt.Click("打开链接：合成主页"); err != nil {
		t.Fatalf("Click legacy 合成主页 failed: %v", err)
	}
	conciseLabel := FormatConciseLinkLabel("https://docs.example.com/2026/handbook/intro?from=feed")
	if err := tt.Click("打开链接：" + conciseLabel); err != nil {
		t.Fatalf("Click concise bare URL label %q failed: %v", conciseLabel, err)
	}
	actions = desk.Actions()
	if !slices.Contains(actions, service.RecordedAction{Kind: "url", Target: "https://weibo.com/u/1000000001"}) ||
		!slices.Contains(actions, service.RecordedAction{Kind: "url", Target: "https://docs.example.com/2026/handbook/intro?from=feed"}) {
		t.Fatalf("expected legacy & bare URL clicks recorded in MockDesktop, got %+v", actions)
	}

	// Verify Home feed PostCard also renders clickable links on cached entries.
	if _, err := stub.raw.CreateSubscription("技术频道_微博", "", []subscription.AccountRef{
		{Site: "weibo", UID: "500000001", Name: "技术频道_微博"},
	}, subscription.SubRules{ScheduledCheck: true}); err != nil {
		t.Fatalf("CreateSubscription: %v", err)
	}
	app.CompleteLogin()
	app.Navigate(RouteHome)
	tt.Frame()
	if err := tt.Click("主页站点筛选：微博"); err != nil {
		t.Fatalf("Click Home Weibo filter: %v", err)
	}
	tt.Frame()
	if _, ok := tt.Find("打开链接：合成主页"); !ok {
		t.Fatal("expected clickable link 打开链接：合成主页 in Home feed PostCard")
	}

	// 3. X post detail: URLEntity DisplayURL -> ExpandedURL + self-reply thread inline URL.
	app.CurrentXPost = &service.XPostDTO{
		ID:        "1900000000000000901",
		Author:    service.XAuthorDTO{RestID: "900004004", ScreenName: "synth_x", Name: "合成X作者"},
		CreatedAt: 1710007000,
		Text:      "发布新版本说明 https://github.com/org/project/releases/tag/v2.0.0 欢迎体验。",
		URLs: []service.XURLEntityDTO{
			{
				ShortURL:    "https://t.co/synthrel",
				ExpandedURL: "https://github.com/org/project/releases/tag/v2.0.0",
				DisplayURL:  "github.com/org/project/re…",
			},
		},
		Thread: []service.XPostDTO{
			{
				ID:        "1900000000000000902",
				Author:    service.XAuthorDTO{RestID: "900004004", ScreenName: "synth_x", Name: "合成X作者"},
				CreatedAt: 1710007060,
				Text:      "补充基准测试报告 https://bench.example.dev/report",
			},
		},
		CanonicalURL: "https://x.com/synth_x/status/1900000000000000901",
	}
	app.CurrentLibraryDetail = nil
	app.CurrentRoute = RouteXPost
	tt.Frame()

	if tt.HasText("https://github.com/org/project/releases/tag/v2.0.0") {
		t.Fatal("X post detail rendered raw expanded URL instead of DisplayURL")
	}
	if err := tt.Click("打开链接：github.com/org/project/re…"); err != nil {
		t.Fatalf("Click X DisplayURL link failed: %v", err)
	}
	if err := tt.Click("打开链接：bench.example.dev/report"); err != nil {
		t.Fatalf("Click X thread link failed: %v", err)
	}
	actions = desk.Actions()
	if !slices.Contains(actions, service.RecordedAction{Kind: "url", Target: "https://github.com/org/project/releases/tag/v2.0.0"}) ||
		!slices.Contains(actions, service.RecordedAction{Kind: "url", Target: "https://bench.example.dev/report"}) {
		t.Fatalf("expected X post & thread clicks recorded, got %+v", actions)
	}

	// 3b. Cached offline X thread detail: clickable links in both focal and continuation parts.
	app.OpenLibraryItemDetail(library.ItemMetadata{
		ItemKey: "x:dynamic:1900000000000000905",
		Site:    "x",
		Kind:    "dynamic",
		ID:      "1900000000000000905",
		RawID:   "1900000000000000905",
		Text:    "离线串首条 架构设计\n\n离线串续条 性能报告",
		PubTs:   1710007100,
		Author:  library.ItemAuthor{Site: "x", UID: "900004004", UniqueID: "synth_x", Name: "合成X作者"},
		Thread: []library.ItemThreadPart{
			{
				ID:    "1900000000000000905",
				PubTs: 1710007100,
				Text:  "离线串首条 架构设计",
				Links: []library.ItemLink{{Label: "架构设计", URL: "https://docs.example.dev/arch"}},
			},
			{
				ID:    "1900000000000000906",
				PubTs: 1710007160,
				Text:  "离线串续条 性能报告",
				Links: []library.ItemLink{{Label: "性能报告", URL: "https://docs.example.dev/perf"}},
			},
		},
	})
	tt.Frame()
	if err := tt.Click("打开链接：架构设计"); err != nil {
		t.Fatalf("Click offline X thread focal link failed: %v", err)
	}
	if err := tt.Click("打开链接：性能报告"); err != nil {
		t.Fatalf("Click offline X thread continuation link failed: %v", err)
	}
	actions = desk.Actions()
	if !slices.Contains(actions, service.RecordedAction{Kind: "url", Target: "https://docs.example.dev/arch"}) ||
		!slices.Contains(actions, service.RecordedAction{Kind: "url", Target: "https://docs.example.dev/perf"}) {
		t.Fatalf("expected offline X thread link clicks recorded, got %+v", actions)
	}

	// 4. Security check: non-HTTP(S) schemes (javascript:, file:, data:, userinfo) are strictly rejected
	// both in rich-text parsing (never clickable) and in openExternalURL!
	beforeCount := len(desk.Actions())
	app.CurrentWeiboPost = &service.WeiboPostView{
		Mid:          "5000000000009199",
		Author:       service.WeiboAuthorDTO{UID: "500000001", ScreenName: "安全测试"},
		CreatedAt:    1710008000,
		Text:         "恶意协议测试 javascript:alert(1) 与 file:///C:/Windows/win.ini 结束",
		Links:        []service.TextLinkDTO{{Label: "恶意脚本", URL: "javascript:alert(1)"}, {Label: "本地文件", URL: "file:///C:/Windows/win.ini"}},
		CanonicalURL: "https://weibo.com/500000001/5000000000009199",
	}
	app.CurrentRoute = RouteWeiboPost
	tt.Frame()

	if _, ok := tt.Find("打开链接：恶意脚本"); ok {
		t.Fatal("javascript: link must NEVER be rendered as clickable")
	}
	if _, ok := tt.Find("打开链接：本地文件"); ok {
		t.Fatal("file: link must NEVER be rendered as clickable")
	}
	app.openExternalURL("javascript:alert(1)")
	app.openExternalURL("file:///etc/passwd")
	app.openExternalURL("https://user:pass@example.com/secret")
	app.openExternalURL("http://:8080/path")
	if _, ok := ValidateSafeJumpURL("http://:8080/path"); ok {
		t.Fatal("ValidateSafeJumpURL must reject port-only host without hostname")
	}
	if got := len(desk.Actions()); got != beforeCount {
		t.Fatalf("unsafe schemes reached Desktop! before=%d after=%d actions=%v", beforeCount, got, desk.Actions())
	}
	if app.BannerError == "" {
		t.Fatal("expected BannerError when rejecting unsafe scheme in openExternalURL")
	}
}

func TestMinePostRowHyperlinkJumpWithoutNavigatingAway(t *testing.T) {
	t.Parallel()
	app, stub, cleanup := newMineApp(t)
	defer cleanup()

	desk := stub.BackendAPI.Desktop().(*service.MockDesktop)
	stub.logged["weibo"] = true
	wbPost := service.WeiboPostView{
		Mid:          "5000000000009105",
		Author:       service.WeiboAuthorDTO{UID: "500000008", ScreenName: "收藏博主"},
		CreatedAt:    1710006500,
		Text:         "收藏条目整理：参考 收藏链接地址 查看详情。",
		Links:        []service.TextLinkDTO{{Label: "收藏链接地址", URL: "https://example.com/fav-jump"}},
		CanonicalURL: "https://weibo.com/500000008/5000000000009105",
	}
	stub.pages["weibo/collection//"] = service.AccountPage{
		Items: []service.AccountItem{
			{
				Kind:   service.AccountItemPost,
				Site:   "weibo",
				ID:     wbPost.Mid,
				Author: "收藏博主",
				Post:   &wbPost,
			},
		},
	}

	app.Navigate(RouteMine)
	app.mineSelect("weibo", service.AccountCollection)
	tt := ui.NewTester(app.View, 1280, 860)
	tt.Frame()
	tt.Frame()

	if err := tt.Click("打开链接：收藏链接地址"); err != nil {
		t.Fatalf("Click Mine Weibo row hyperlink failed: %v", err)
	}
	if app.CurrentRoute != RouteMine {
		t.Fatalf("clicking hyperlink inside Mine row navigated away to %v, want RouteMine", app.CurrentRoute)
	}
	if !slices.Contains(desk.Actions(), service.RecordedAction{Kind: "url", Target: "https://example.com/fav-jump"}) {
		t.Fatalf("expected Mine hyperlink click recorded in MockDesktop, got %+v", desk.Actions())
	}
}

func TestLegacyCachedSinaWeiboAppLinksFallbackOffline(t *testing.T) {
	t.Parallel()
	app, stub, cleanup := newWeiboUITestHarness(t)
	defer cleanup()

	desk := stub.raw.Desktop().(*service.MockDesktop)
	const cid = "100808c9a1f5c18abbfc31cecd32f45a14ddc1"
	legacyDir := filepath.Join(stub.raw.LibraryStore().CacheDir(), "weibo", "500000001_技术频道_微博", "posts", "5000000000009188")
	savedLegacy, err := stub.raw.LibraryStore().SaveItem(legacyDir, library.ItemMetadata{
		Version:   1,
		ID:        "dynamic:5000000000009188",
		RawID:     "5000000000009188",
		Site:      "weibo",
		Kind:      "dynamic",
		TypeLabel: "微博",
		Status:    "complete",
		Title:     "旧缓存超话链接离线展示",
		Text: "合成超话 (sinaweibo://pageinfo?containerid=" + cid + "&extparam=合成超话)\n" +
			"查看 主页入口 (sinaweibo://userinfo?uid=1000000001) 与 危险入口 (sinaweibo://browser?url=javascript:alert(1)) 结束。",
		URL:      "https://weibo.com/500000001/5000000000009188",
		PubTs:    1710006800,
		CachedAt: "2026-03-04T10:00:00Z",
		Author:   library.ItemAuthor{Site: "weibo", UID: "500000001", Name: "技术频道_微博"},
	})
	if err != nil {
		t.Fatalf("SaveItem(legacy sinaweibo): %v", err)
	}

	app.OpenLibraryItemDetail(savedLegacy)
	tt := ui.NewTester(app.View, 1280, 900)
	tt.Frame()

	if tt.HasText("sinaweibo://pageinfo") || tt.HasText("sinaweibo://userinfo") {
		t.Fatal("legacy cached sinaweibo://pageinfo or userinfo URL must render as clean clickable label")
	}
	if _, ok := tt.Find("打开链接：危险入口"); ok {
		t.Fatal("unknown sinaweibo://browser link must NEVER render as clickable")
	}
	if err := tt.Click("打开链接：合成超话"); err != nil {
		t.Fatalf("Click legacy supertopic link failed: %v", err)
	}
	if err := tt.Click("打开链接：主页入口"); err != nil {
		t.Fatalf("Click legacy userinfo link failed: %v", err)
	}
	actions := desk.Actions()
	if !slices.Contains(actions, service.RecordedAction{Kind: "url", Target: "https://weibo.com/p/" + cid}) {
		t.Fatalf("expected converted supertopic URL in MockDesktop, got %+v", actions)
	}
	if !slices.Contains(actions, service.RecordedAction{Kind: "url", Target: "https://weibo.com/u/1000000001"}) {
		t.Fatalf("expected converted userinfo URL in MockDesktop, got %+v", actions)
	}
}

func TestXHyperlinksEndToEndEdgeCasesAndSecurity(t *testing.T) {
	t.Parallel()
	// 1. Unit assertions for ValidateSafeJumpURL security boundary (rejects signed/CDN/unsafe, keeps clean web URLs).
	for _, bad := range []string{
		"",
		"javascript:alert(1)",
		"file:///C:/Windows/win.ini",
		"https://user:pass@example.com/secret",
		"http://:8080/path",
		`https://example.com/a\b`,
		"https://video.twimg.com/ext_tw_video/1/pu/vid/a.mp4",
		"https://video-s.twimg.com/ext_tw_video/1/a.mp4",
		"https://ton.x.com/i/ton/data/dm/123",
		"https://pbs.twimg.com/media/synth.jpg?format=jpg&name=orig",
		"https://prod.pscp.tv/live/1.m3u8",
		"https://f.video.weibocdn.com/a.mp4?Expires=1800000000&ssig=abc",
		"https://example.com/page?auth_token=SECRET&ct0=CSRF",
		"https://example.com/page?X-Amz-Signature=deadbeef",
		"https://example.com/page?token=ephemeral",
	} {
		if got, ok := ValidateSafeJumpURL(bad); ok {
			t.Fatalf("ValidateSafeJumpURL(%q) = (%q, true), want rejected", bad, got)
		}
	}
	for _, good := range []string{
		"https://example.com/docs/subpage",
		"https://example.com/blog/token-bucket",
		"https://example.com/articles/policy-guide",
		"https://example.com/page?a=1&copy=2&reg=us#sec-1",
		"HTTPS://Example.COM/path",
	} {
		if got, ok := ValidateSafeJumpURL(good); !ok || got == "" {
			t.Fatalf("ValidateSafeJumpURL(%q) = (%q, %v), want allowed", good, got, ok)
		}
	}

	// 2. Parser edge cases: CJK punctuation, non-ASCII IRI, parenthesized English prose,
	// cached fragment mismatch, legacy t.co pairing, display_url case/www/... mismatch, bare domains.
	t.Run("non-ASCII IRI, CJK punctuation, and parenthesized English prose", func(t *testing.T) {
		paras, hasRich := parseRichTextParagraphs(
			"参考 https://zh.wikipedia.org/wiki/人工智能，以及 https://example.com/docs很赞。\n"+
				"Check the release (https://github.com/org/repo/releases/v2) and (https://example.org/notes)!",
			[]service.TextLinkDTO{
				{Label: "github.com/org/repo/rel…", URL: "https://github.com/org/repo/releases/v2"},
			},
			false,
		)
		if !hasRich || len(paras) != 2 {
			t.Fatalf("unexpected paragraphs: hasRich=%v paras=%+v", hasRich, paras)
		}
		var gotLinks []richSpan
		for _, p := range paras {
			for _, sp := range p.Spans {
				if sp.Kind == richSpanLink {
					gotLinks = append(gotLinks, sp)
				}
			}
		}
		if len(gotLinks) != 4 {
			t.Fatalf("expected 4 links, got %+v", gotLinks)
		}
		if gotLinks[0].URL != "https://zh.wikipedia.org/wiki/%E4%BA%BA%E5%B7%A5%E6%99%BA%E8%83%BD" {
			t.Fatalf("IRI link corrupted: %+v", gotLinks[0])
		}
		if gotLinks[1].URL != "https://example.com/docs" {
			t.Fatalf("CJK-adjacent ASCII URL over-consumed: %+v", gotLinks[1])
		}
		if gotLinks[2].Label != "github.com/org/repo/rel…" || gotLinks[2].URL != "https://github.com/org/repo/releases/v2" {
			t.Fatalf("parenthesized English prose mangled structured X link: %+v", gotLinks[2])
		}
		if gotLinks[3].Label == "and" || gotLinks[3].URL != "https://example.org/notes" {
			t.Fatalf("parenthesized English word 'and' must not be swallowed as link label: %+v", gotLinks[3])
		}
	})

	t.Run("historical cached X compatibility: fragment-stripped Links, raw t.co, display_url variants, bare domains", func(t *testing.T) {
		// 2a. item.Links stripped #sec-1 while item.Text kept #sec-1.
		parasFrag, _ := parseRichTextParagraphs(
			"详见 https://example.com/docs/spec#sec-1 结尾。",
			[]service.TextLinkDTO{{Label: "example.com/docs/spec…", URL: "https://example.com/docs/spec"}},
			false,
		)
		if len(parasFrag) != 1 || len(parasFrag[0].Spans) != 3 ||
			parasFrag[0].Spans[1].Label != "example.com/docs/spec…" ||
			parasFrag[0].Spans[1].URL != "https://example.com/docs/spec#sec-1" {
			t.Fatalf("cached fragment mismatch failed: %+v", parasFrag)
		}

		// 2b. Historical item.Text still has raw t.co while item.Links holds expanded URL.
		parasTCo, _ := parseRichTextParagraphs(
			"旧缓存帖子 https://t.co/LegacyShort1 说明",
			[]service.TextLinkDTO{{Label: "docs.example.dev/guide", URL: "https://docs.example.dev/guide"}},
			false,
		)
		if len(parasTCo) != 1 || len(parasTCo[0].Spans) != 3 ||
			parasTCo[0].Spans[1].Label != "docs.example.dev/guide" ||
			parasTCo[0].Spans[1].URL != "https://docs.example.dev/guide" {
			t.Fatalf("legacy t.co pairing failed: %+v", parasTCo)
		}

		// 2c. Historical display_url case / www. / ASCII "..." mismatch.
		parasDisp, _ := parseRichTextParagraphs(
			"查看 WWW.Example.com/very/long... 完毕",
			[]service.TextLinkDTO{{Label: "example.com/very/long…", URL: "https://example.com/very/long/full-path"}},
			false,
		)
		if len(parasDisp) != 1 || len(parasDisp[0].Spans) != 3 ||
			parasDisp[0].Spans[1].URL != "https://example.com/very/long/full-path" {
			t.Fatalf("display_url variant matching failed: %+v", parasDisp)
		}

		// 2d. Historical item with empty Links + bare domains (and non-link exclusions).
		parasBare, hasRich := parseRichTextParagraphs(
			"仓库 github.com/org/repo 和 www.example.org/docs 忽略 item.json v2.0.0 dev@example.com 以及截断 example.com/cut… 结束",
			nil,
			false,
		)
		if !hasRich {
			t.Fatal("expected bare domains to be parsed as rich links")
		}
		var bareLinks []richSpan
		for _, sp := range parasBare[0].Spans {
			if sp.Kind == richSpanLink {
				bareLinks = append(bareLinks, sp)
			}
		}
		if len(bareLinks) != 2 ||
			bareLinks[0].URL != "https://github.com/org/repo" ||
			bareLinks[1].URL != "https://www.example.org/docs" {
			t.Fatalf("unexpected bare domain links: %+v", bareLinks)
		}
	})

	// 3. End-to-end UI click tests across Home multiline cached X post, Online X Detail
	// (t.co DTO hydration, nested depth>0 quote, X Article header + repeated link),
	// Offline X Detail (card + nested quote), X User bio, X List description, and Mine › X.
	app, stub, cleanup := newXUITestHarness(t)
	defer cleanup()
	desk := stub.raw.Desktop().(*service.MockDesktop)

	// 3a. Multiline cached X post in Home feed: no raw URL in duplicate plain Title, clicking link jumps cleanly.
	xDir := filepath.Join(stub.raw.LibraryStore().CacheDir(), "x", "900004004", "posts", "1900000000000099501")
	savedX, err := stub.raw.LibraryStore().SaveItem(xDir, library.ItemMetadata{
		Version:   1,
		ID:        "dynamic:1900000000000099501",
		RawID:     "1900000000000099501",
		Site:      "x",
		Kind:      "dynamic",
		TypeLabel: "帖子",
		Status:    "complete",
		Title:     "多行X帖子标题 https://github.com/org/repo/releases/tag/v3.0.0#changelog",
		Text:      "多行X帖子标题\nhttps://github.com/org/repo/releases/tag/v3.0.0#changelog",
		Links: []library.ItemLink{
			{Label: "github.com/org/repo/rel…", URL: "https://github.com/org/repo/releases/tag/v3.0.0#changelog"},
		},
		Card: &library.ItemRichCard{
			Kind:  "webpage",
			Label: "网页链接",
			Title: "离线卡片标题",
			Desc:  "离线卡片摘要",
			URL:   "https://cards.example.dev/offline-article",
		},
		Origin: &library.ItemOrigin{
			Site:   "x",
			ID:     "1900000000000099500",
			Author: library.ItemAuthor{Site: "x", UID: "900005005", UniqueID: "mid_x", Name: "中层作者"},
			Text:   "中层引用 https://mid.example.dev/post",
			Links:  []library.ItemLink{{Label: "mid.example.dev/post", URL: "https://mid.example.dev/post"}},
			Origin: &library.ItemOrigin{
				Site:   "x",
				ID:     "1900000000000099499",
				Author: library.ItemAuthor{Site: "x", UID: "900006006", UniqueID: "inner_x", Name: "内层作者"},
				Text:   "内层引用 https://inner.example.dev/deep",
				Links:  []library.ItemLink{{Label: "inner.example.dev/deep", URL: "https://inner.example.dev/deep"}},
			},
		},
		URL:      "https://x.com/synth_writer/status/1900000000000099501",
		PubTs:    1710020000,
		CachedAt: "2026-03-05T10:00:00Z",
		Author:   library.ItemAuthor{Site: "x", UID: "900004004", UniqueID: "synth_writer", Name: "合成作者"},
	})
	if err != nil {
		t.Fatalf("SaveItem(x multiline): %v", err)
	}
	if _, err := stub.raw.CreateSubscription("合成作者", "", []subscription.AccountRef{
		{Site: "x", UID: "900004004", UniqueID: "synth_writer", Name: "合成作者"},
	}, subscription.SubRules{ScheduledCheck: true}); err != nil {
		t.Fatalf("CreateSubscription: %v", err)
	}
	app.CompleteLogin()
	app.Navigate(RouteHome)
	tt := ui.NewTester(app.View, 1280, 1200)
	tt.Frame()
	if tt.HasText("https://github.com/org/repo/releases/tag/v3.0.0#changelog") {
		t.Fatal("multiline cached X post in Home feed exposed raw URL via duplicate plain Title")
	}
	if err := tt.Click("打开链接：github.com/org/repo/rel…"); err != nil {
		t.Fatalf("Click Home X multiline link failed: %v", err)
	}
	if err := tt.Click("打开链接：inner.example.dev/deep"); err != nil {
		t.Fatalf("Click Home nested depth>0 X origin link failed: %v", err)
	}

	// 3b. Offline X detail: card button + nested depth>0 origin link clickable with 0 network calls.
	callsBefore := stub.xCalls.Load()
	app.OpenLibraryItemDetail(savedX)
	tt.Frame()
	if err := tt.Click("X卡片浏览器打开：webpage"); err != nil {
		t.Fatalf("Click offline X rich card open button failed: %v", err)
	}
	if err := tt.Click("打开链接：inner.example.dev/deep"); err != nil {
		t.Fatalf("Click offline X nested depth>0 origin link failed: %v", err)
	}
	if stub.xCalls.Load() != callsBefore {
		t.Fatalf("offline X detail issued %d unexpected network calls", stub.xCalls.Load()-callsBefore)
	}

	// 3c. Online X detail: unexpanded t.co in DTO + clamped 6-line expand + X Article heading & repeated links.
	app.CurrentLibraryDetail = nil
	app.CurrentXPost = &service.XPostDTO{
		ID:        "1900000000000099502",
		Author:    service.XAuthorDTO{RestID: "900004004", ScreenName: "synth_writer", Name: "合成作者"},
		CreatedAt: 1710021000,
		Text:      "含未展开短链 https://t.co/RawDto01 结束。",
		URLs: []service.XURLEntityDTO{{
			ShortURL:    "https://t.co/RawDto01",
			ExpandedURL: "https://expanded.example.dev/from-dto?a=1&copy=2",
			DisplayURL:  "expanded.example.dev/from-dto",
		}},
		Article: &service.XArticleDTO{
			Title: "文章标题测试",
			Blocks: []service.XArticleBlockDTO{
				{
					Type:  "header-one",
					Text:  "第一章 规范入口",
					Links: []service.TextLinkDTO{{Label: "规范入口", URL: "https://art.example.dev/h1"}},
				},
				{
					Type: "unstyled",
					Text: "参考 入口甲 以及 入口乙 结束。",
					Links: []service.TextLinkDTO{
						{Label: "入口甲", URL: "https://art.example.dev/shared"},
						{Label: "入口乙", URL: "https://art.example.dev/shared"},
					},
				},
			},
		},
		CanonicalURL: "https://x.com/synth_writer/status/1900000000000099502",
	}
	app.CurrentRoute = RouteXPost
	tt.Frame()
	if tt.HasText("https://t.co/RawDto01") {
		t.Fatal("online X detail leaked raw t.co when URLs entity had ExpandedURL")
	}
	if err := tt.Click("打开链接：expanded.example.dev/from-dto"); err != nil {
		t.Fatalf("Click hydrated DTO link failed: %v", err)
	}
	if err := tt.Click("打开链接：规范入口"); err != nil {
		t.Fatalf("Click X Article header-one link failed: %v", err)
	}
	if err := tt.Click("打开链接：入口乙"); err != nil {
		t.Fatalf("Click X Article second repeated-URL anchor failed: %v", err)
	}

	// 3d. X User bio & X List description clickable links, plus clamped 6-line X post expand & click.
	app.CurrentXUser = &service.XUserDTO{
		RestID:      "900004004",
		ScreenName:  "synth_writer",
		Name:        "合成作者",
		Description: "主页链接 https://bio.example.dev/me 欢迎访问",
	}
	app.CurrentXPosts = []service.XPostDTO{{
		ID:           "1900000000000099508",
		Author:       service.XAuthorDTO{RestID: "900004004", ScreenName: "synth_writer", Name: "合成作者"},
		CreatedAt:    1710021500,
		Text:         "第一行含顶链 https://top.example.dev/above\n第二行内容\n第三行内容\n第四行内容\n第五行内容\n第六行内容\n第七行折叠链接 https://bottom.example.dev/below",
		CanonicalURL: "https://x.com/synth_writer/status/1900000000000099508",
	}}
	app.CurrentRoute = RouteXUser
	tt.Frame()
	if err := tt.Click("打开链接：bio.example.dev/me"); err != nil {
		t.Fatalf("Click X user bio link failed: %v", err)
	}
	if err := tt.Click("打开链接：top.example.dev/above"); err != nil {
		t.Fatalf("Click visible link on clamped 6-line X post failed: %v", err)
	}
	if _, ok := tt.Find("打开链接：bottom.example.dev/below"); ok {
		t.Fatal("line-7 link should be hidden before expanding clamped X post")
	}
	if err := tt.Click("正文展开收起：x:1900000000000099508"); err != nil {
		t.Fatalf("Click expand on clamped X post failed: %v", err)
	}
	tt.Frame()
	if err := tt.Click("打开链接：bottom.example.dev/below"); err != nil {
		t.Fatalf("Click revealed link after expanding clamped X post failed: %v", err)
	}

	app.XList.List = &service.XListDTO{
		ID:           "18000000099",
		Name:         "合成列表",
		Description:  "列表说明 https://list.example.dev/about",
		CanonicalURL: "https://x.com/i/lists/18000000099",
	}
	app.XList.Tab = "posts"
	app.XList.Posts = nil
	app.CurrentRoute = RouteXList
	tt.Frame()
	if err := tt.Click("打开链接：list.example.dev/about"); err != nil {
		t.Fatalf("Click X list description link failed: %v", err)
	}

	// 3e. Mine › X bookmark row hyperlink click must NOT navigate away from RouteMine.
	stub.mu.Lock()
	stub.xStatus = credential.Status{Site: string(site.X), LoggedIn: true, State: "logged_in", UID: "900001001", UniqueID: "me_x", Uname: "我的X号"}
	stub.mineSections["x"] = []service.AccountSection{{Site: "x", Kind: service.AccountBookmarks, Label: "书签", Available: true}}
	stub.minePages["x/bookmarks|"] = service.AccountPage{
		Items: []service.AccountItem{{
			Kind:   service.AccountItemPost,
			Site:   "x",
			ID:     "1900000000000099509",
			Author: "书签作者",
			XPost: &service.XPostDTO{
				ID:        "1900000000000099509",
				Author:    service.XAuthorDTO{RestID: "900004004", ScreenName: "synth_writer", Name: "书签作者"},
				CreatedAt: 1710022000,
				Text:      "书签正文 https://t.co/MineX01",
				URLs: []service.XURLEntityDTO{{
					ShortURL:    "https://t.co/MineX01",
					ExpandedURL: "https://mine.example.dev/bookmark-target",
					DisplayURL:  "mine.example.dev/bookmark…",
				}},
				CanonicalURL: "https://x.com/synth_writer/status/1900000000000099509",
			},
		}},
	}
	stub.mu.Unlock()
	app.OpenMine("x", service.AccountBookmarks)
	tt.Frame()
	tt.Frame()
	if err := tt.Click("打开链接：mine.example.dev/bookmark…"); err != nil {
		t.Fatalf("Click Mine X bookmark link failed: %v", err)
	}
	if app.CurrentRoute != RouteMine {
		t.Fatalf("clicking hyperlink in Mine X row navigated away to %v", app.CurrentRoute)
	}

	// Verify MockDesktop received EVERY exact safe expanded target URL.
	actions := desk.Actions()
	for _, wantURL := range []string{
		"https://github.com/org/repo/releases/tag/v3.0.0#changelog",
		"https://inner.example.dev/deep",
		"https://cards.example.dev/offline-article",
		"https://expanded.example.dev/from-dto?a=1&copy=2",
		"https://art.example.dev/h1",
		"https://art.example.dev/shared",
		"https://bio.example.dev/me",
		"https://top.example.dev/above",
		"https://bottom.example.dev/below",
		"https://list.example.dev/about",
		"https://mine.example.dev/bookmark-target",
	} {
		if !slices.Contains(actions, service.RecordedAction{Kind: "url", Target: wantURL}) {
			t.Fatalf("expected MockDesktop url %q, got %+v", wantURL, actions)
		}
	}
}

func TestXHyperlinkUnicodeLowercaseAndSelfStatusFilterRegression(t *testing.T) {
	t.Parallel()
	// P1a: indexInlineLinkPrefix mixed-case scheme fallback after variable-width Unicode 'İ' (U+0130).
	paras1, ok1 := parseRichTextParagraphs("İstanbul Http://Example.com/istanbul-ok 结束", nil, false)
	if !ok1 || len(paras1) != 1 {
		t.Fatalf("parseRichTextParagraphs(İstanbul mixed-case Http://) failed: ok=%v paras=%+v", ok1, paras1)
	}
	var links1 []richSpan
	for _, sp := range paras1[0].Spans {
		if sp.Kind == richSpanLink {
			links1 = append(links1, sp)
		}
	}
	if len(links1) != 1 || links1[0].URL != "http://Example.com/istanbul-ok" {
		t.Fatalf("mixed-case Http:// after İ parsed wrong: %+v", links1)
	}

	paras2, ok2 := parseRichTextParagraphs("İİİİİİİİİİİİİİİHttp://a.co", nil, false)
	if !ok2 || len(paras2) != 1 {
		t.Fatalf("parseRichTextParagraphs(repeated İ + Http://a.co) failed: ok=%v paras=%+v", ok2, paras2)
	}
	var links2 []richSpan
	for _, sp := range paras2[0].Spans {
		if sp.Kind == richSpanLink {
			links2 = append(links2, sp)
		}
	}
	if len(links2) != 1 || links2[0].URL != "http://a.co" {
		t.Fatalf("repeated İ + Http://a.co parsed wrong: %+v", links2)
	}

	// P1b: replaceShortURLVariantsUI / xPostTextAndLinksUI with 'İ' before t.co at end of string.
	postIst := &service.XPostDTO{
		ID:   "1900000000000099701",
		Text: "İstanbul https://t.co/ab",
		URLs: []service.XURLEntityDTO{{
			ShortURL:    "https://t.co/ab",
			ExpandedURL: "https://example.com/istanbul-ok",
			DisplayURL:  "example.com/istanbul-ok",
		}},
	}
	gotIstText, gotIstLinks := xPostTextAndLinksUI(postIst, nil, false)
	if gotIstText != "İstanbul https://example.com/istanbul-ok" {
		t.Fatalf("xPostTextAndLinksUI(İstanbul + t.co) text = %q", gotIstText)
	}
	if len(gotIstLinks) != 1 || gotIstLinks[0].URL != "https://example.com/istanbul-ok" {
		t.Fatalf("xPostTextAndLinksUI(İstanbul + t.co) links = %+v", gotIstLinks)
	}

	postRepIst := &service.XPostDTO{
		ID:   "1900000000000099702",
		Text: "İİİİİİİİİİİİİİİHTTP://T.CO/ab",
		URLs: []service.XURLEntityDTO{{
			ShortURL:    "https://t.co/ab",
			ExpandedURL: "https://example.com/istanbul-ok",
			DisplayURL:  "example.com/istanbul-ok",
		}},
	}
	gotRepText, _ := xPostTextAndLinksUI(postRepIst, nil, false)
	if gotRepText != "İİİİİİİİİİİİİİİhttps://example.com/istanbul-ok" {
		t.Fatalf("xPostTextAndLinksUI(repeated İ + HTTP://T.CO/ab) text = %q", gotRepText)
	}

	// P1c: case-insensitive display_url matching after 'İ' via asciiEqualFold.
	parasDisp, okDisp := parseRichTextParagraphs("İstanbul Example.COM/docs… 结束", []service.TextLinkDTO{
		{Label: "example.com/docs…", URL: "https://example.com/docs/full"},
	}, false)
	if !okDisp || len(parasDisp) != 1 {
		t.Fatalf("display_url after İ failed: ok=%v paras=%+v", okDisp, parasDisp)
	}
	var dispLinks []richSpan
	for _, sp := range parasDisp[0].Spans {
		if sp.Kind == richSpanLink {
			dispLinks = append(dispLinks, sp)
		}
	}
	if len(dispLinks) != 1 || dispLinks[0].URL != "https://example.com/docs/full" {
		t.Fatalf("display_url after İ parsed wrong: %+v", dispLinks)
	}

	// P2a: When p.Links is already populated (self-truncation link stripped by BuildPostLinks),
	// xPostLinksUI must NOT re-add the self-status link from p.URLs or mis-pair an unrelated t.co.
	postWithLinks := &service.XPostDTO{
		ID:   "1900000000000099777",
		Text: "正文 https://docs.example.dev/a 以及未知短链 https://t.co/Unmapped99",
		Links: []service.TextLinkDTO{
			{Label: "docs.example.dev/a", URL: "https://docs.example.dev/a"},
		},
		URLs: []service.XURLEntityDTO{
			{
				ShortURL:    "https://t.co/self777",
				ExpandedURL: "https://x.com/synth_writer/status/1900000000000099777",
				DisplayURL:  "x.com/i/web/status/1…",
			},
			{
				ShortURL:    "https://t.co/docsA",
				ExpandedURL: "https://docs.example.dev/a",
				DisplayURL:  "docs.example.dev/a",
			},
		},
	}
	gotTextA, gotLinksA := xPostTextAndLinksUI(postWithLinks, nil, false)
	if len(gotLinksA) != 1 || gotLinksA[0].URL != "https://docs.example.dev/a" {
		t.Fatalf("xPostLinksUI re-added self-status link when p.Links populated: %+v", gotLinksA)
	}
	parasA, okA := parseRichTextParagraphs(gotTextA, gotLinksA, false)
	if !okA || len(parasA) != 1 {
		t.Fatalf("parseRichTextParagraphs P2a failed: ok=%v paras=%+v", okA, parasA)
	}
	var spanURLsA []string
	for _, sp := range parasA[0].Spans {
		if sp.Kind == richSpanLink {
			spanURLsA = append(spanURLsA, sp.URL)
		}
	}
	wantURLsA := []string{"https://docs.example.dev/a", "https://t.co/Unmapped99"}
	if !slices.Equal(spanURLsA, wantURLsA) {
		t.Fatalf("P2a span URLs = %v, want %v (must not mis-pair unmapped t.co to self-status)", spanURLsA, wantURLsA)
	}

	// P2b: When p.Links is empty, xPostLinksUI falls back to p.URLs while STILL filtering
	// self-status links for p.ID (preserving other-tweet status links), and xPostTextAndLinksUI
	// strips unexpanded self-status t.co instead of expanding it.
	postOnlyURLs := &service.XPostDTO{
		ID:   "1900000000000099777",
		Text: "摘要 https://t.co/self777 另见 https://t.co/other888 和 https://t.co/Unmapped99",
		URLs: []service.XURLEntityDTO{
			{
				ShortURL:    "https://t.co/self777",
				ExpandedURL: "https://x.com/synth_writer/status/1900000000000099777/photo/1",
				DisplayURL:  "pic.x.com/self777",
			},
			{
				ShortURL:    "https://t.co/other888",
				ExpandedURL: "https://x.com/other_user/status/1900000000000099888",
				DisplayURL:  "x.com/other_user/sta…",
			},
		},
	}
	gotTextB, gotLinksB := xPostTextAndLinksUI(postOnlyURLs, nil, false)
	if strings.Contains(gotTextB, "self777") || strings.Contains(gotTextB, "1900000000000099777") {
		t.Fatalf("xPostTextAndLinksUI failed to strip self-status t.co: %q", gotTextB)
	}
	if !strings.Contains(gotTextB, "https://x.com/other_user/status/1900000000000099888") {
		t.Fatalf("xPostTextAndLinksUI failed to expand other-tweet status URL: %q", gotTextB)
	}
	if len(gotLinksB) != 1 || gotLinksB[0].URL != "https://x.com/other_user/status/1900000000000099888" {
		t.Fatalf("xPostLinksUI fallback from p.URLs did not filter self-status properly: %+v", gotLinksB)
	}
	parasB, okB := parseRichTextParagraphs(gotTextB, gotLinksB, false)
	if !okB || len(parasB) != 1 {
		t.Fatalf("parseRichTextParagraphs P2b failed: ok=%v paras=%+v", okB, parasB)
	}
	var spanURLsB []string
	for _, sp := range parasB[0].Spans {
		if sp.Kind == richSpanLink {
			spanURLsB = append(spanURLsB, sp.URL)
		}
	}
	wantURLsB := []string{"https://x.com/other_user/status/1900000000000099888", "https://t.co/Unmapped99"}
	if !slices.Equal(spanURLsB, wantURLsB) {
		t.Fatalf("P2b span URLs = %v, want %v", spanURLsB, wantURLsB)
	}
}

func TestXMentionParsingAndBoundaryRules(t *testing.T) {
	t.Parallel()
	// 1. IsValidXHandle validation rules.
	for _, valid := range []string{"a", "x", "user_1", "@alice_99", "＠full_width_1", "abcde12345_6789", "12345"} {
		if h, ok := IsValidXHandle(valid); !ok || h == "" {
			t.Fatalf("IsValidXHandle(%q) = (%q, %v), want valid", valid, h, ok)
		}
	}
	for _, invalid := range []string{"", "@", "_", "___", "@_", "abcdefghijklmnop", "bad-dash", "bad.dot", "user/name", "中文句柄"} {
		if h, ok := IsValidXHandle(invalid); ok {
			t.Fatalf("IsValidXHandle(%q) = (%q, true), want invalid", invalid, h)
		}
	}

	// 2. Valid mentions + boundary rejections when linkifyXMentions is true.
	text := strings.Join([]string{
		"@alpha_start 感谢@cjk_user_1分享 (@beta_2) （@gamma_3） 【@delta_4】",
		"摄影：@photo_a / 出镜/@model_b 以及 @pair_a/@pair_b 联动＠fullwidth_u说明",
		"Thanks @zeta_5. And @eta_6's work with @abcde12345_6789 and @alpha_start again!",
		"Non-mentions: foo@bar.com dev@example.com first.last@example.org a_b@sub.net a+tag@example.com café@example.com 联系@example.com",
		"More rejects: @abcdefghijklmnop @_ @___ @@double @fed@mastodon.example @types/node https://youtube.com/@chan_one youtube.com/@chan_two",
	}, "\n")

	paras, hasRich := parseRichTextParagraphsWithOptions(text, nil, false, true)
	if !hasRich || len(paras) != 5 {
		t.Fatalf("unexpected rich paragraphs: hasRich=%v len=%d", hasRich, len(paras))
	}

	var gotLabels, gotURLs []string
	for _, p := range paras {
		for _, sp := range p.Spans {
			if sp.Kind == richSpanLink {
				gotLabels = append(gotLabels, sp.Label)
				gotURLs = append(gotURLs, sp.URL)
			}
		}
	}
	wantLabels := []string{
		"@alpha_start", "@cjk_user_1", "@beta_2", "@gamma_3", "@delta_4",
		"@photo_a", "@model_b", "@pair_a", "@pair_b", "＠fullwidth_u",
		"@zeta_5", "@eta_6", "@abcde12345_6789", "@alpha_start",
		"youtube.com/@chan_one", "youtube.com/",
	}
	wantURLs := []string{
		"https://x.com/alpha_start", "https://x.com/cjk_user_1", "https://x.com/beta_2", "https://x.com/gamma_3", "https://x.com/delta_4",
		"https://x.com/photo_a", "https://x.com/model_b", "https://x.com/pair_a", "https://x.com/pair_b", "https://x.com/fullwidth_u",
		"https://x.com/zeta_5", "https://x.com/eta_6", "https://x.com/abcde12345_6789", "https://x.com/alpha_start",
		"https://youtube.com/@chan_one", "https://youtube.com/",
	}
	if !slices.Equal(gotLabels, wantLabels) || !slices.Equal(gotURLs, wantURLs) {
		t.Fatalf("X mention links mismatch:\ngotLabels = %q\nwantLabels= %q\ngotURLs   = %q\nwantURLs  = %q", gotLabels, wantLabels, gotURLs, wantURLs)
	}
	for _, u := range gotURLs {
		for _, forbidden := range []string{"bar", "example", "sub", "abcdefghijklmnop", "double", "fed", "mastodon", "types", "chan_one", "chan_two"} {
			if u == "https://x.com/"+forbidden {
				t.Fatalf("false-positive X mention URL %q generated", u)
			}
		}
	}

	// 3. Non-X contexts (linkifyXMentions == false) must NOT auto-linkify bare @mentions.
	nonXParas, nonXRich := parseRichTextParagraphsWithOptions("普通文本 @alpha_start 不自动转 X 链接", nil, false, false)
	if nonXRich || len(nonXParas) != 1 || len(nonXParas[0].Spans) != 1 || nonXParas[0].Spans[0].Kind != richSpanPlain {
		t.Fatalf("non-X text should not auto-linkify @mentions: rich=%v paras=%+v", nonXRich, nonXParas)
	}
}

func TestXMentionAndHeaderHyperlinksAcrossAllViews(t *testing.T) {
	t.Parallel()
	app, stub, cleanup := newXUITestHarness(t)
	defer cleanup()

	desk := stub.raw.Desktop().(*service.MockDesktop)
	const (
		outerUID    = "900051001"
		outerHandle = "outer_x"
		quotedUID   = "900051002"
		quotedHdl   = "quoted_x"
		innerUID    = "900051003"
		innerHdl    = "inner_x"
	)

	// Configure stub X user lookup for in-app navigation assertions (zero live network).
	stub.mu.Lock()
	stub.xUsers[quotedUID] = &service.XUserDTO{
		RestID:      quotedUID,
		ScreenName:  quotedHdl,
		Name:        "被引用作者",
		Description: "联合项目见 @bio_partner 以及 https://bio.example.dev/x",
	}
	stub.mu.Unlock()

	sub, err := stub.raw.CreateSubscription("外层X订阅", "", []subscription.AccountRef{
		{Site: "x", UID: outerUID, UniqueID: outerHandle, Name: "外层X作者"},
	}, subscription.SubRules{ScheduledCheck: true})
	if err != nil {
		t.Fatalf("CreateSubscription: %v", err)
	}

	cacheDir := stub.raw.LibraryStore().CacheDir()
	// 1. Regular (non-retweeted) cached X post with inline @mentions + email non-mention + URL.
	regDir := filepath.Join(cacheDir, "x", outerUID, "posts", "1900000000000099801")
	savedReg, err := stub.raw.LibraryStore().SaveItem(regDir, library.ItemMetadata{
		Version:   1,
		ID:        "1900000000000099801",
		RawID:     "1900000000000099801",
		Site:      "x",
		Kind:      "dynamic",
		TypeLabel: "帖子",
		Status:    "complete",
		Title:     "常规帖子感谢@cjk_mention分享",
		Text:      "常规帖子感谢@cjk_mention分享，欢迎关注 @regular_mention，邮箱 foo@bar.com 不是提及，详见 https://docs.example.dev/guide",
		Links: []library.ItemLink{
			{Label: "docs.example.dev/guide", URL: "https://docs.example.dev/guide"},
		},
		URL:      "https://x.com/" + outerHandle + "/status/1900000000000099801",
		PubTs:    1710030100,
		CachedAt: "2026-03-06T10:00:00Z",
		Author:   library.ItemAuthor{Site: "x", UID: outerUID, UniqueID: outerHandle, Name: "外层X作者"},
	})
	if err != nil {
		t.Fatalf("SaveItem(regular X): %v", err)
	}

	// 2. Cached X Quote Tweet with reply context, outer @mention, quoted @mentions + URL, and nested depth-1 quote @mention.
	quoteDir := filepath.Join(cacheDir, "x", outerUID, "forwards", "1900000000000099802")
	savedQuote, err := stub.raw.LibraryStore().SaveItem(quoteDir, library.ItemMetadata{
		Version:     1,
		ID:          "1900000000000099802",
		RawID:       "1900000000000099802",
		Site:        "x",
		Kind:        "dynamic",
		DynamicType: "forward",
		TypeLabel:   "引用帖子",
		Status:      "complete",
		Title:       "外层引用评语 @outer_body_u",
		Text:        "外层引用评语 @outer_body_u",
		URL:         "https://x.com/" + outerHandle + "/status/1900000000000099802",
		PubTs:       1710030200,
		CachedAt:    "2026-03-06T10:05:00Z",
		Author:      library.ItemAuthor{Site: "x", UID: outerUID, UniqueID: outerHandle, Name: "外层X作者"},
		InReplyTo:   &library.ItemReplyTarget{StatusID: "1900000000000099700", ScreenName: "reply_target_x"},
		Origin: &library.ItemOrigin{
			Site:   "x",
			ID:     "1900000000000099800",
			Author: library.ItemAuthor{Site: "x", UID: quotedUID, UniqueID: quotedHdl, Name: "被引用作者"},
			PubTs:  1710029000,
			Text:   "引用原帖正文 #SampleTag 出镜 @quote_mention_1 摄影/@quote_mention_2 参考 https://quote.example.dev/ref",
			Links:  []library.ItemLink{{Label: "quote.example.dev/ref", URL: "https://quote.example.dev/ref"}},
			Origin: &library.ItemOrigin{
				Site:   "x",
				ID:     "1900000000000099799",
				Author: library.ItemAuthor{Site: "x", UID: innerUID, UniqueID: innerHdl, Name: "内层作者"},
				PubTs:  1710028000,
				Title:  "内层引用致谢 @inner_quote_u 完毕",
				Text:   "内层引用致谢 @inner_quote_u 完毕",
			},
		},
	})
	if err != nil {
		t.Fatalf("SaveItem(quote X): %v", err)
	}

	app.CompleteLogin()
	app.Navigate(RouteHome)
	tt := ui.NewTester(app.View, 1280, 1500)
	tt.Frame()

	// A1. Home feed: regular X post mentions & URL clickable; email NOT clickable.
	if _, ok := tt.Find("打开链接：@bar"); ok {
		t.Fatal("email address foo@bar.com must NEVER render as an X @mention link")
	}
	for _, lbl := range []string{
		"打开链接：@cjk_mention",
		"打开链接：@regular_mention",
		"打开链接：docs.example.dev/guide",
		"回复目标：@reply_target_x",
		"打开链接：@outer_body_u",
		"打开链接：@quote_mention_1",
		"打开链接：@quote_mention_2",
		"打开链接：quote.example.dev/ref",
		"打开链接：@inner_quote_u",
	} {
		if err := tt.Click(lbl); err != nil {
			t.Fatalf("Home feed Click(%q) failed: %v", lbl, err)
		}
	}

	// Verify 720 / 1000 / 1280 widths have zero horizontal overflow on Home with X mentions & clickable headers.
	for _, w := range []int{720, 1000, 1280} {
		tt.SetSize(w, 1500)
		tt.Frame()
		assertDesktopNoHorizontalOverflow(t, tt, w, "home-x-mentions")
	}

	// A2. Home feed: clicking subscribed outer @handle navigates to Subscription Detail;
	// clicking unsubscribed quoted @handle navigates in-app to X User page.
	if err := tt.Click("作者用户名：" + savedQuote.ItemKey); err != nil {
		t.Fatalf("Click outer @handle on Home failed: %v", err)
	}
	tt.Frame()
	if app.CurrentRoute != RouteSubscriptions || !app.SubDetailOpen || app.SelectedSubID != sub.ID {
		t.Fatalf("clicking subscribed outer @handle on Home navigated to route=%v subOpen=%v subID=%q, want sub %q",
			app.CurrentRoute, app.SubDetailOpen, app.SelectedSubID, sub.ID)
	}

	// B. Subscription Detail › Content: inline quoted @mention works AND quoted @handle opens X User page.
	tt.Frame()
	if err := tt.Click("打开链接：@quote_mention_1"); err != nil {
		t.Fatalf("Subscription Detail Content Click(@quote_mention_1) failed: %v", err)
	}
	if err := tt.Click("原帖用户名：" + savedQuote.ItemKey); err != nil {
		t.Fatalf("Subscription Detail Content Click(quoted @handle) failed: %v", err)
	}
	tt.Frame()
	if app.CurrentRoute != RouteXUser {
		t.Fatalf("clicking unsubscribed quoted @handle should navigate to RouteXUser, got %v", app.CurrentRoute)
	}

	// C. Offline Library Detail (/library/item): quote + thread + X Article all support clickable @mentions
	// and clickable header @handles with strictly ZERO TRACE site API network calls.
	callsBeforeOffline := stub.xCalls.Load()
	app.OpenLibraryItemDetail(savedQuote)
	tt.SetSize(1280, 1400)
	tt.Frame()
	for _, lbl := range []string{
		"X离线用户名：" + outerHandle,
		"X离线原帖用户名：1900000000000099800",
		"X离线内层原帖用户名：1900000000000099799",
		"回复目标：@reply_target_x",
		"打开链接：@outer_body_u",
		"打开链接：@quote_mention_1",
		"打开链接：@quote_mention_2",
		"打开链接：@inner_quote_u",
	} {
		if err := tt.Click(lbl); err != nil {
			t.Fatalf("Offline /library/item quote Click(%q) failed: %v", lbl, err)
		}
	}

	// Offline X Article & Thread mentions.
	app.OpenLibraryItemDetail(library.ItemMetadata{
		ItemKey: "x:dynamic:1900000000000099805",
		Site:    "x",
		Kind:    "dynamic",
		ID:      "1900000000000099805",
		RawID:   "1900000000000099805",
		PubTs:   1710030500,
		Author:  library.ItemAuthor{Site: "x", UID: outerUID, UniqueID: outerHandle, Name: "外层X作者"},
		Article: &library.ItemArticle{
			Title: "离线长文提及测试",
			Blocks: []library.ItemArticleBlock{
				{Type: "header-one", Text: "致谢 @art_h1_user"},
				{Type: "blockquote", Text: "引用自 @art_bq_user"},
				{Type: "unordered-list-item", Text: "列表项 @art_ul_user"},
				{Type: "unstyled", Text: "正文段落 @art_body_user 完成。"},
			},
		},
	})
	tt.Frame()
	for _, lbl := range []string{
		"打开链接：@art_h1_user",
		"打开链接：@art_bq_user",
		"打开链接：@art_ul_user",
		"打开链接：@art_body_user",
	} {
		if err := tt.Click(lbl); err != nil {
			t.Fatalf("Offline X Article Click(%q) failed: %v", lbl, err)
		}
	}

	app.OpenLibraryItemDetail(library.ItemMetadata{
		ItemKey: "x:dynamic:1900000000000099806",
		Site:    "x",
		Kind:    "dynamic",
		ID:      "1900000000000099806",
		RawID:   "1900000000000099806",
		PubTs:   1710030600,
		Text:    "串首 @th_off_1\n\n串续 @th_off_2",
		Author:  library.ItemAuthor{Site: "x", UID: outerUID, UniqueID: outerHandle, Name: "外层X作者"},
		Thread: []library.ItemThreadPart{
			{ID: "1900000000000099806", PubTs: 1710030600, Text: "串首 @th_off_1"},
			{ID: "1900000000000099807", PubTs: 1710030660, Text: "串续 @th_off_2"},
		},
	})
	tt.Frame()
	for _, lbl := range []string{"打开链接：@th_off_1", "打开链接：@th_off_2"} {
		if err := tt.Click(lbl); err != nil {
			t.Fatalf("Offline X Thread Click(%q) failed: %v", lbl, err)
		}
	}
	if stub.xCalls.Load() != callsBeforeOffline {
		t.Fatalf("offline /library/item X mention & header clicks issued %d unexpected network calls", stub.xCalls.Load()-callsBeforeOffline)
	}

	// D. Online X Post Detail: main body, thread continuation, quoted & nested quote mentions + clickable quote header.
	app.CurrentLibraryDetail = nil
	app.CurrentXPost = &service.XPostDTO{
		ID:                  "1900000000000099810",
		Author:              service.XAuthorDTO{RestID: outerUID, ScreenName: outerHandle, Name: "外层X作者"},
		CreatedAt:           1710031000,
		InReplyToStatusID:   "1900000000000099800",
		InReplyToScreenName: "online_reply_u",
		Text:                "在线主帖提及 @online_main_u 完毕。",
		IsQuote:             true,
		Quoted: &service.XPostDTO{
			ID:        "1900000000000099811",
			Author:    service.XAuthorDTO{RestID: quotedUID, ScreenName: quotedHdl, Name: "被引用作者"},
			CreatedAt: 1710030900,
			Text:      "在线引用正文提及 @online_quote_u 完毕。",
			Quoted: &service.XPostDTO{
				ID:        "1900000000000099812",
				Author:    service.XAuthorDTO{RestID: innerUID, ScreenName: innerHdl, Name: "内层作者"},
				CreatedAt: 1710030800,
				Text:      "在线内层提及 @online_inner_u 完毕。",
			},
		},
		Thread: []service.XPostDTO{{
			ID:        "1900000000000099813",
			Author:    service.XAuthorDTO{RestID: outerUID, ScreenName: outerHandle, Name: "外层X作者"},
			CreatedAt: 1710031060,
			Text:      "在线续帖提及 @online_thread_u 完毕。",
		}},
		CanonicalURL: "https://x.com/" + outerHandle + "/status/1900000000000099810",
	}
	app.CurrentRoute = RouteXPost
	tt.Frame()
	for _, lbl := range []string{
		"回复目标：@online_reply_u",
		"打开链接：@online_main_u",
		"打开链接：@online_quote_u",
		"打开链接：@online_inner_u",
		"打开链接：@online_thread_u",
	} {
		if err := tt.Click(lbl); err != nil {
			t.Fatalf("Online X Post Detail Click(%q) failed: %v", lbl, err)
		}
	}
	if err := tt.Click("X原帖用户名：1900000000000099811"); err != nil {
		t.Fatalf("Online X Post Detail Click(quoted @handle) failed: %v", err)
	}
	tt.Frame()
	if app.CurrentRoute != RouteXUser {
		t.Fatalf("clicking quoted @handle on online X post detail did not open RouteXUser: got %v", app.CurrentRoute)
	}

	// E. X User Bio + X List Description + X List Member @handle.
	app.CurrentXUser = &service.XUserDTO{
		RestID:      quotedUID,
		ScreenName:  quotedHdl,
		Name:        "被引用作者",
		Description: "联合项目见 @bio_partner 欢迎关注",
	}
	app.CurrentXPosts = nil
	app.CurrentRoute = RouteXUser
	tt.Frame()
	if err := tt.Click("打开链接：@bio_partner"); err != nil {
		t.Fatalf("X User bio Click(@bio_partner) failed: %v", err)
	}

	app.XList.List = &service.XListDTO{
		ID:           "18000000101",
		Name:         "合成列表提及测试",
		Description:  "由 @list_curator 维护",
		CanonicalURL: "https://x.com/i/lists/18000000101",
	}
	app.XList.Tab = "members"
	app.XList.MembersLoaded = true
	app.XList.Members = []service.XListMemberDTO{{
		RestID:     quotedUID,
		ScreenName: quotedHdl,
		Name:       "被引用作者",
	}}
	app.CurrentRoute = RouteXList
	tt.Frame()
	if err := tt.Click("打开链接：@list_curator"); err != nil {
		t.Fatalf("X List description Click(@list_curator) failed: %v", err)
	}
	if err := tt.Click("X列表成员用户名：" + quotedUID); err != nil {
		t.Fatalf("X List member @handle click failed: %v", err)
	}
	tt.Frame()
	if app.CurrentRoute != RouteXUser {
		t.Fatalf("clicking X List member @handle did not open RouteXUser: got %v", app.CurrentRoute)
	}

	// F. Mine › X Bookmarks: clicking outer & quoted @mentions MUST open external URL
	// WITHOUT being swallowed by outer row buttons or navigating away from RouteMine.
	stub.mu.Lock()
	stub.xStatus = credential.Status{Site: string(site.X), LoggedIn: true, State: "logged_in", UID: "900001001", UniqueID: "me_x", Uname: "我的X号"}
	stub.mineSections["x"] = []service.AccountSection{{Site: "x", Kind: service.AccountBookmarks, Label: "书签", Available: true}}
	stub.minePages["x/bookmarks|"] = service.AccountPage{
		Items: []service.AccountItem{{
			Kind:   service.AccountItemPost,
			Site:   "x",
			ID:     "1900000000000099820",
			Author: "外层X作者",
			XPost: &service.XPostDTO{
				ID:        "1900000000000099820",
				Author:    service.XAuthorDTO{RestID: outerUID, ScreenName: outerHandle, Name: "外层X作者"},
				CreatedAt: 1710032000,
				Text:      "书签外层 @mine_body_u",
				IsQuote:   true,
				Quoted: &service.XPostDTO{
					ID:        "1900000000000099821",
					Author:    service.XAuthorDTO{RestID: quotedUID, ScreenName: quotedHdl, Name: "被引用作者"},
					CreatedAt: 1710031900,
					Text:      "书签引用 @mine_quote_u",
				},
				CanonicalURL: "https://x.com/" + outerHandle + "/status/1900000000000099820",
			},
		}},
	}
	stub.mu.Unlock()
	app.OpenMine("x", service.AccountBookmarks)
	tt.Frame()
	tt.Frame()
	for _, lbl := range []string{"打开链接：@mine_body_u", "打开链接：@mine_quote_u"} {
		if err := tt.Click(lbl); err != nil {
			t.Fatalf("Mine X Click(%q) failed: %v", lbl, err)
		}
		if app.CurrentRoute != RouteMine {
			t.Fatalf("clicking %q inside Mine X row navigated away to %v", lbl, app.CurrentRoute)
		}
	}

	// Verify MockDesktop recorded every single expected profile & web URL.
	actions := desk.Actions()
	for _, wantURL := range []string{
		"https://x.com/cjk_mention",
		"https://x.com/regular_mention",
		"https://docs.example.dev/guide",
		"https://x.com/reply_target_x",
		"https://x.com/outer_body_u",
		"https://x.com/quote_mention_1",
		"https://x.com/quote_mention_2",
		"https://quote.example.dev/ref",
		"https://x.com/inner_quote_u",
		"https://x.com/" + outerHandle,
		"https://x.com/" + quotedHdl,
		"https://x.com/" + innerHdl,
		"https://x.com/art_h1_user",
		"https://x.com/art_bq_user",
		"https://x.com/art_ul_user",
		"https://x.com/art_body_user",
		"https://x.com/th_off_1",
		"https://x.com/th_off_2",
		"https://x.com/online_reply_u",
		"https://x.com/online_main_u",
		"https://x.com/online_quote_u",
		"https://x.com/online_inner_u",
		"https://x.com/online_thread_u",
		"https://x.com/bio_partner",
		"https://x.com/list_curator",
		"https://x.com/mine_body_u",
		"https://x.com/mine_quote_u",
	} {
		if !slices.Contains(actions, service.RecordedAction{Kind: "url", Target: wantURL}) {
			t.Fatalf("expected MockDesktop url %q, got %+v", wantURL, actions)
		}
	}
	_ = savedReg
}

func TestXHashtagParsingAndBoundaryRules(t *testing.T) {
	t.Parallel()
	// Verify Japanese katakana prolonged sound mark 'ー' (U+30FC, category Lm) counts as a letter
	// while katakana middle dot '・' (U+30FB, category Po) terminates hashtags cleanly.
	if !unicode.IsLetter('ー') {
		t.Fatal("expected unicode.IsLetter('ー') == true")
	}
	if isXHashtagBodyRune('・') {
		t.Fatal("expected katakana middle dot '・' to stop hashtags")
	}

	// 1. IsValidXHashtag & xHashtagURLFromTag validation and percent-encoding.
	for _, tc := range []struct {
		raw     string
		wantTag string
		wantURL string
	}{
		{raw: "#ExampleTag", wantTag: "ExampleTag", wantURL: "https://x.com/hashtag/ExampleTag"},
		{raw: "ExampleTag", wantTag: "ExampleTag", wantURL: "https://x.com/hashtag/ExampleTag"},
		{raw: "#tag_2026", wantTag: "tag_2026", wantURL: "https://x.com/hashtag/tag_2026"},
		{raw: "#2026_tag", wantTag: "2026_tag", wantURL: "https://x.com/hashtag/2026_tag"},
		{raw: "#_tag", wantTag: "_tag", wantURL: "https://x.com/hashtag/_tag"},
		{raw: "#C", wantTag: "C", wantURL: "https://x.com/hashtag/C"},
		{raw: "#コスプレ", wantTag: "コスプレ", wantURL: "https://x.com/hashtag/%E3%82%B3%E3%82%B9%E3%83%97%E3%83%AC"},
		{raw: "#アニメー", wantTag: "アニメー", wantURL: "https://x.com/hashtag/%E3%82%A2%E3%83%8B%E3%83%A1%E3%83%BC"},
		{raw: "#中文话题", wantTag: "中文话题", wantURL: "https://x.com/hashtag/%E4%B8%AD%E6%96%87%E8%AF%9D%E9%A2%98"},
		{raw: "＃话题", wantTag: "话题", wantURL: "https://x.com/hashtag/%E8%AF%9D%E9%A2%98"},
		{raw: "#한국어", wantTag: "한국어", wantURL: "https://x.com/hashtag/%ED%95%9C%EA%B5%AD%EC%96%B4"},
		{raw: "#cafe\u0301", wantTag: "cafe\u0301", wantURL: "https://x.com/hashtag/cafe%CC%81"},
	} {
		gotTag, ok := IsValidXHashtag(tc.raw)
		if !ok || gotTag != tc.wantTag {
			t.Fatalf("IsValidXHashtag(%q) = (%q, %v), want (%q, true)", tc.raw, gotTag, ok, tc.wantTag)
		}
		gotURL, ok := xHashtagURLFromTag(tc.raw)
		if !ok || gotURL != tc.wantURL {
			t.Fatalf("xHashtagURLFromTag(%q) = (%q, %v), want (%q, true)", tc.raw, gotURL, ok, tc.wantURL)
		}
	}
	for _, invalid := range []string{"", "#", "＃", "#123", "#2026", "#___", "#1_2", "#a-b", "#a.b", "#a/b", "#a b", "#\uFE0F\u20E3", "#\uFE0F\u20E3tag"} {
		if tag, ok := IsValidXHashtag(invalid); ok {
			t.Fatalf("IsValidXHashtag(%q) = (%q, true), want invalid", invalid, tag)
		}
	}

	// Verify inline link icon is suppressed for both ASCII '#' and fullwidth '＃' hashtags.
	for _, noIcon := range []string{"#ExampleTag", "＃话题", "@synth_u", "＠synth_u"} {
		if shouldShowInlineLinkIcon(noIcon) {
			t.Fatalf("shouldShowInlineLinkIcon(%q) = true, want false", noIcon)
		}
	}
	if !shouldShowInlineLinkIcon("example.com/docs") {
		t.Fatal("shouldShowInlineLinkIcon(example.com/docs) = false, want true")
	}

	// 2. Full rich-line parsing: ASCII, Japanese, Chinese, fullwidth, mixed @handle + URLs, and strict boundaries.
	text := strings.Join([]string{
		"#ExampleTag #tag_2026 (#_lead) （#2026_event） 【#中文话题】 ＃全角话题",
		"日文：#コスプレ #アニメー #アニメ・漫画 および #ひらがな #漢字話題。",
		"相邻：#tag1 #tag2 以及 #slash1/#slash2 和 #comma1、#comma2 与 #first#second ❤️#heart_tag #tail_emoji😀",
		"混排：#MixTag 感谢 @synth_partner 查阅 https://docs.example.dev/p#section 与 example.com/a#bare_frag 结束",
		"负例：#123 #2026 #___ #1_2 foo#bar 中文#紧邻 C# F# cafe\u0301#accent &#39; &#x27; ##double ###triple ＃＃full #\uFE0F\u20E3tag #ftp://bad @user_ok#not_tag https://example.com/#top example.com/#root https://video.twimg.com/a/#blocked_frag",
	}, "\n")

	paras, hasRich := parseRichTextParagraphsWithOptions(text, nil, false, true)
	if !hasRich || len(paras) != 5 {
		t.Fatalf("unexpected rich paragraphs: hasRich=%v len=%d", hasRich, len(paras))
	}
	var gotLabels, gotURLs []string
	for _, p := range paras {
		for _, sp := range p.Spans {
			if sp.Kind == richSpanLink {
				gotLabels = append(gotLabels, sp.Label)
				gotURLs = append(gotURLs, sp.URL)
			}
		}
	}
	wantLabels := []string{
		"#ExampleTag", "#tag_2026", "#_lead", "#2026_event", "#中文话题", "＃全角话题",
		"#コスプレ", "#アニメー", "#アニメ", "#ひらがな", "#漢字話題",
		"#tag1", "#tag2", "#slash1", "#slash2", "#comma1", "#comma2", "#first", "#heart_tag", "#tail_emoji",
		"#MixTag", "@synth_partner", "docs.example.dev/p", "example.com/a#bare_frag",
		"@user_ok", "example.com", "example.com/#root",
	}
	wantURLs := []string{
		"https://x.com/hashtag/ExampleTag",
		"https://x.com/hashtag/tag_2026",
		"https://x.com/hashtag/_lead",
		"https://x.com/hashtag/2026_event",
		"https://x.com/hashtag/%E4%B8%AD%E6%96%87%E8%AF%9D%E9%A2%98",
		"https://x.com/hashtag/%E5%85%A8%E8%A7%92%E8%AF%9D%E9%A2%98",
		"https://x.com/hashtag/%E3%82%B3%E3%82%B9%E3%83%97%E3%83%AC",
		"https://x.com/hashtag/%E3%82%A2%E3%83%8B%E3%83%A1%E3%83%BC",
		"https://x.com/hashtag/%E3%82%A2%E3%83%8B%E3%83%A1",
		"https://x.com/hashtag/%E3%81%B2%E3%82%89%E3%81%8C%E3%81%AA",
		"https://x.com/hashtag/%E6%BC%A2%E5%AD%97%E8%A9%B1%E9%A1%8C",
		"https://x.com/hashtag/tag1",
		"https://x.com/hashtag/tag2",
		"https://x.com/hashtag/slash1",
		"https://x.com/hashtag/slash2",
		"https://x.com/hashtag/comma1",
		"https://x.com/hashtag/comma2",
		"https://x.com/hashtag/first",
		"https://x.com/hashtag/heart_tag",
		"https://x.com/hashtag/tail_emoji",
		"https://x.com/hashtag/MixTag",
		"https://x.com/synth_partner",
		"https://docs.example.dev/p#section",
		"https://example.com/a#bare_frag",
		"https://x.com/user_ok",
		"https://example.com/#top",
		"https://example.com/#root",
	}
	if !slices.Equal(gotLabels, wantLabels) || !slices.Equal(gotURLs, wantURLs) {
		t.Fatalf("X hashtag links mismatch:\ngotLabels = %q\nwantLabels= %q\ngotURLs   = %q\nwantURLs  = %q", gotLabels, wantLabels, gotURLs, wantURLs)
	}
	for _, u := range gotURLs {
		for _, forbidden := range []string{"123", "2026", "___", "1_2", "bar", "second", "accent", "x27", "double", "triple", "full", "ftp", "not_tag", "section", "bare_frag", "top", "root", "blocked_frag"} {
			if u == "https://x.com/hashtag/"+forbidden {
				t.Fatalf("false-positive X hashtag URL %q generated", u)
			}
		}
	}

	// 3. Non-X sites MUST NOT be affected (Bilibili plain, Douyin highlight-only, Weibo structured link).
	biliParas, biliRich := parseRichTextParagraphsWithOptions("B站动态 #ExampleTag #中文话题 ＃全角话题", nil, false, false)
	if biliRich || len(biliParas) != 1 || len(biliParas[0].Spans) != 1 || biliParas[0].Spans[0].Kind != richSpanPlain {
		t.Fatalf("non-X Bilibili text must not auto-linkify hashtags: rich=%v paras=%+v", biliRich, biliParas)
	}

	dyParas, dyRich := parseRichTextParagraphsWithOptions("抖音图文 #风光 #ExampleTag 结束", nil, true, false)
	if !dyRich {
		t.Fatal("expected Douyin rich text to linkify #hashtags")
	}
	var dyURLs []string
	for _, sp := range dyParas[0].Spans {
		if sp.Kind == richSpanLink {
			if strings.HasPrefix(sp.URL, "https://x.com/hashtag/") {
				t.Fatalf("Douyin #hashtag must NEVER generate X hashtag URL: %+v", sp)
			}
			dyURLs = append(dyURLs, sp.URL)
		}
	}
	wantDyURLs := []string{
		"https://www.douyin.com/search/%E9%A3%8E%E5%85%89?type=general",
		"https://www.douyin.com/search/ExampleTag?type=general",
	}
	if !slices.Equal(dyURLs, wantDyURLs) {
		t.Fatalf("Douyin #hashtag URLs = %q, want %q", dyURLs, wantDyURLs)
	}

	wbParas, wbRich := parseRichTextParagraphsWithOptions(
		"微博正文 #系统工程# 与未标话题 #ExampleTag 结束",
		[]service.TextLinkDTO{{Label: "#系统工程#", URL: "https://s.weibo.com/weibo?q=%23%E7%B3%BB%E7%BB%9F%E5%B7%A5%E7%A8%8B%23"}},
		false,
		false,
	)
	if !wbRich {
		t.Fatal("expected Weibo structured hashtag link to remain active")
	}
	for _, sp := range wbParas[0].Spans {
		if sp.Kind == richSpanLink && strings.HasPrefix(sp.URL, "https://x.com/hashtag/") {
			t.Fatalf("Weibo post must NEVER generate X hashtag URL: %+v", sp)
		}
	}
}

func TestXHashtagHyperlinksAcrossRegularAndQuotedPosts(t *testing.T) {
	t.Parallel()
	app, stub, cleanup := newXUITestHarness(t)
	defer cleanup()

	desk := stub.raw.Desktop().(*service.MockDesktop)
	const (
		outerUID    = "900061001"
		outerHandle = "hash_outer_x"
		quotedUID   = "900061002"
		quotedHdl   = "hash_quoted_x"
		innerUID    = "900061003"
		innerHdl    = "hash_inner_x"
	)

	if _, err := stub.raw.CreateSubscription("话题外层订阅", "", []subscription.AccountRef{
		{Site: "x", UID: outerUID, UniqueID: outerHandle, Name: "话题外层作者"},
	}, subscription.SubRules{ScheduledCheck: true}); err != nil {
		t.Fatalf("CreateSubscription: %v", err)
	}

	cacheDir := stub.raw.LibraryStore().CacheDir()

	// 1. Regular cached X post with ASCII, Japanese, Chinese, fullwidth hashtags + negative cases.
	regDir := filepath.Join(cacheDir, "x", outerUID, "posts", "1900000000000099901")
	savedReg, err := stub.raw.LibraryStore().SaveItem(regDir, library.ItemMetadata{
		Version:   1,
		ID:        "1900000000000099901",
		RawID:     "1900000000000099901",
		Site:      "x",
		Kind:      "dynamic",
		TypeLabel: "帖子",
		Status:    "complete",
		Title:     "常规帖 #ExampleTag #tag_2026",
		Text:      "常规帖 #ExampleTag #tag_2026 #コスプレ #アニメー #中文话题 ＃全角话题，忽略 #123 foo#bar C# &#39; ##double 与 https://docs.example.dev/p#frag",
		URL:       "https://x.com/" + outerHandle + "/status/1900000000000099901",
		PubTs:     1710040100,
		CachedAt:  "2026-03-07T10:00:00Z",
		Author:    library.ItemAuthor{Site: "x", UID: outerUID, UniqueID: outerHandle, Name: "话题外层作者"},
	})
	if err != nil {
		t.Fatalf("SaveItem(regular X hashtags): %v", err)
	}

	// 2. Quoted cached X post with outer, depth-0 quoted, and depth-1 nested quote hashtags.
	quoteDir := filepath.Join(cacheDir, "x", outerUID, "forwards", "1900000000000099902")
	savedQuote, err := stub.raw.LibraryStore().SaveItem(quoteDir, library.ItemMetadata{
		Version:     1,
		ID:          "1900000000000099902",
		RawID:       "1900000000000099902",
		Site:        "x",
		Kind:        "dynamic",
		DynamicType: "forward",
		TypeLabel:   "引用帖子",
		Status:      "complete",
		Title:       "外层引用 #OuterTag",
		Text:        "外层引用 #OuterTag 与 ＃外层全角",
		URL:         "https://x.com/" + outerHandle + "/status/1900000000000099902",
		PubTs:       1710040200,
		CachedAt:    "2026-03-07T10:05:00Z",
		Author:      library.ItemAuthor{Site: "x", UID: outerUID, UniqueID: outerHandle, Name: "话题外层作者"},
		Origin: &library.ItemOrigin{
			Site:   "x",
			ID:     "1900000000000099900",
			Author: library.ItemAuthor{Site: "x", UID: quotedUID, UniqueID: quotedHdl, Name: "引用原作者"},
			PubTs:  1710039000,
			Text:   "引用原帖 #QuoteASCII #引用话题 #コスプレ撮影 @synth_partner",
			Origin: &library.ItemOrigin{
				Site:   "x",
				ID:     "1900000000000099899",
				Author: library.ItemAuthor{Site: "x", UID: innerUID, UniqueID: innerHdl, Name: "内层作者"},
				PubTs:  1710038000,
				Title:  "内层引用 #InnerTag",
				Text:   "内层引用 #InnerTag",
			},
		},
	})
	if err != nil {
		t.Fatalf("SaveItem(quote X hashtags): %v", err)
	}

	app.CompleteLogin()
	app.Navigate(RouteHome)
	tt := ui.NewTester(app.View, 1280, 1600)
	tt.Frame()

	// A. Home feed: regular X post & quoted X post hashtags clickable, negative cases NOT links, zero API calls!
	callsBefore := stub.xCalls.Load()
	for _, forbiddenLbl := range []string{
		"打开链接：#123",
		"打开链接：#bar",
		"打开链接：#39",
		"打开链接：#double",
		"打开链接：#frag",
	} {
		if _, ok := tt.Find(forbiddenLbl); ok {
			t.Fatalf("Home feed must NOT render negative boundary case %q as clickable link", forbiddenLbl)
		}
	}
	for _, lbl := range []string{
		"打开链接：#ExampleTag",
		"打开链接：#tag_2026",
		"打开链接：#コスプレ",
		"打开链接：#アニメー",
		"打开链接：#中文话题",
		"打开链接：＃全角话题",
		"打开链接：#OuterTag",
		"打开链接：＃外层全角",
		"打开链接：#QuoteASCII",
		"打开链接：#引用话题",
		"打开链接：#コスプレ撮影",
		"打开链接：#InnerTag",
	} {
		if err := tt.Click(lbl); err != nil {
			t.Fatalf("Home feed Click(%q) failed: %v", lbl, err)
		}
	}
	if stub.xCalls.Load() != callsBefore {
		t.Fatalf("Home feed hashtag clicks issued %d unexpected API calls", stub.xCalls.Load()-callsBefore)
	}

	// Verify 720 / 1000 / 1280 widths have zero horizontal overflow on Home with X hashtags.
	for _, w := range []int{720, 1000, 1280} {
		tt.SetSize(w, 1600)
		tt.Frame()
		assertDesktopNoHorizontalOverflow(t, tt, w, "home-x-hashtags")
	}

	// B. Offline /library/item: regular post, quoted post, thread, and X Article hashtags with zero API calls.
	tt.SetSize(1280, 1400)
	callsBeforeOffline := stub.xCalls.Load()
	app.OpenLibraryItemDetail(savedReg)
	tt.Frame()
	for _, lbl := range []string{"打开链接：#ExampleTag", "打开链接：#コスプレ", "打开链接：#中文话题", "打开链接：＃全角话题"} {
		if err := tt.Click(lbl); err != nil {
			t.Fatalf("Offline regular X Click(%q) failed: %v", lbl, err)
		}
	}

	app.OpenLibraryItemDetail(savedQuote)
	tt.Frame()
	for _, lbl := range []string{"打开链接：#OuterTag", "打开链接：#QuoteASCII", "打开链接：#引用话题", "打开链接：#InnerTag"} {
		if err := tt.Click(lbl); err != nil {
			t.Fatalf("Offline quote X Click(%q) failed: %v", lbl, err)
		}
	}

	app.OpenLibraryItemDetail(library.ItemMetadata{
		ItemKey: "x:dynamic:1900000000000099905",
		Site:    "x",
		Kind:    "dynamic",
		ID:      "1900000000000099905",
		RawID:   "1900000000000099905",
		PubTs:   1710040500,
		Author:  library.ItemAuthor{Site: "x", UID: outerUID, UniqueID: outerHandle, Name: "话题外层作者"},
		Article: &library.ItemArticle{
			Title: "离线文章话题测试",
			Blocks: []library.ItemArticleBlock{
				{Type: "header-one", Text: "章节 #ArtHeaderTag"},
				{Type: "unstyled", Text: "正文 #文章话题 完成。"},
			},
		},
	})
	tt.Frame()
	for _, lbl := range []string{"打开链接：#ArtHeaderTag", "打开链接：#文章话题"} {
		if err := tt.Click(lbl); err != nil {
			t.Fatalf("Offline X Article Click(%q) failed: %v", lbl, err)
		}
	}
	if stub.xCalls.Load() != callsBeforeOffline {
		t.Fatalf("offline /library/item X hashtag clicks issued %d unexpected API calls", stub.xCalls.Load()-callsBeforeOffline)
	}

	// C. Online X Post Detail: main body, quoted body, nested quote body, and thread continuation (zero API calls).
	callsBeforeOnline := stub.xCalls.Load()
	app.CurrentLibraryDetail = nil
	app.CurrentXPost = &service.XPostDTO{
		ID:        "1900000000000099910",
		Author:    service.XAuthorDTO{RestID: outerUID, ScreenName: outerHandle, Name: "话题外层作者"},
		CreatedAt: 1710041000,
		Text:      "在线主帖 #OnlineMain #主帖中文",
		IsQuote:   true,
		Quoted: &service.XPostDTO{
			ID:        "1900000000000099911",
			Author:    service.XAuthorDTO{RestID: quotedUID, ScreenName: quotedHdl, Name: "引用原作者"},
			CreatedAt: 1710040900,
			Text:      "在线引用 #OnlineQuote #オンライン",
			Quoted: &service.XPostDTO{
				ID:        "1900000000000099912",
				Author:    service.XAuthorDTO{RestID: innerUID, ScreenName: innerHdl, Name: "内层作者"},
				CreatedAt: 1710040800,
				Text:      "在线内层 #OnlineInner",
			},
		},
		Thread: []service.XPostDTO{{
			ID:        "1900000000000099913",
			Author:    service.XAuthorDTO{RestID: outerUID, ScreenName: outerHandle, Name: "话题外层作者"},
			CreatedAt: 1710041060,
			Text:      "在线续帖 #ThreadTopic",
		}},
		CanonicalURL: "https://x.com/" + outerHandle + "/status/1900000000000099910",
	}
	app.CurrentRoute = RouteXPost
	tt.Frame()
	for _, lbl := range []string{
		"打开链接：#OnlineMain",
		"打开链接：#主帖中文",
		"打开链接：#OnlineQuote",
		"打开链接：#オンライン",
		"打开链接：#OnlineInner",
		"打开链接：#ThreadTopic",
	} {
		if err := tt.Click(lbl); err != nil {
			t.Fatalf("Online X Post Detail Click(%q) failed: %v", lbl, err)
		}
	}
	if stub.xCalls.Load() != callsBeforeOnline {
		t.Fatalf("Online X Post Detail hashtag clicks issued %d unexpected API calls", stub.xCalls.Load()-callsBeforeOnline)
	}

	// D. X User bio + X List description hashtags.
	app.CurrentXUser = &service.XUserDTO{
		RestID:      quotedUID,
		ScreenName:  quotedHdl,
		Name:        "引用原作者",
		Description: "关注 #BioTopic 分享",
	}
	app.CurrentXPosts = nil
	app.CurrentRoute = RouteXUser
	tt.Frame()
	if err := tt.Click("打开链接：#BioTopic"); err != nil {
		t.Fatalf("X User bio Click(#BioTopic) failed: %v", err)
	}

	app.XList.List = &service.XListDTO{
		ID:           "18000000102",
		Name:         "合成话题列表",
		Description:  "整理 #ListTopic 归档",
		CanonicalURL: "https://x.com/i/lists/18000000102",
	}
	app.XList.Tab = "posts"
	app.XList.Posts = nil
	app.CurrentRoute = RouteXList
	tt.Frame()
	if err := tt.Click("打开链接：#ListTopic"); err != nil {
		t.Fatalf("X List description Click(#ListTopic) failed: %v", err)
	}

	// E. Mine › X Bookmarks: outer & quoted hashtags open external URL WITHOUT click-swallowing or leaving RouteMine.
	stub.mu.Lock()
	stub.xStatus = credential.Status{Site: string(site.X), LoggedIn: true, State: "logged_in", UID: "900001001", UniqueID: "me_x", Uname: "我的X号"}
	stub.mineSections["x"] = []service.AccountSection{{Site: "x", Kind: service.AccountBookmarks, Label: "书签", Available: true}}
	stub.minePages["x/bookmarks|"] = service.AccountPage{
		Items: []service.AccountItem{{
			Kind:   service.AccountItemPost,
			Site:   "x",
			ID:     "1900000000000099920",
			Author: "话题外层作者",
			XPost: &service.XPostDTO{
				ID:        "1900000000000099920",
				Author:    service.XAuthorDTO{RestID: outerUID, ScreenName: outerHandle, Name: "话题外层作者"},
				CreatedAt: 1710042000,
				Text:      "书签外层 #MineBodyTag",
				IsQuote:   true,
				Quoted: &service.XPostDTO{
					ID:        "1900000000000099921",
					Author:    service.XAuthorDTO{RestID: quotedUID, ScreenName: quotedHdl, Name: "引用原作者"},
					CreatedAt: 1710041900,
					Text:      "书签引用 #MineQuoteTag #書籤話題",
				},
				CanonicalURL: "https://x.com/" + outerHandle + "/status/1900000000000099920",
			},
		}},
	}
	stub.mu.Unlock()
	app.OpenMine("x", service.AccountBookmarks)
	tt.Frame()
	tt.Frame()
	callsBeforeMineClicks := stub.xCalls.Load()
	for _, lbl := range []string{"打开链接：#MineBodyTag", "打开链接：#MineQuoteTag", "打开链接：#書籤話題"} {
		if err := tt.Click(lbl); err != nil {
			t.Fatalf("Mine X Click(%q) failed: %v", lbl, err)
		}
		if app.CurrentRoute != RouteMine {
			t.Fatalf("clicking %q inside Mine X row navigated away to %v", lbl, app.CurrentRoute)
		}
	}
	if stub.xCalls.Load() != callsBeforeMineClicks {
		t.Fatalf("Mine X hashtag clicks issued %d unexpected API calls", stub.xCalls.Load()-callsBeforeMineClicks)
	}

	// Verify MockDesktop recorded every single exact https://x.com/hashtag/... URL!
	actions := desk.Actions()
	for _, wantURL := range []string{
		"https://x.com/hashtag/ExampleTag",
		"https://x.com/hashtag/tag_2026",
		"https://x.com/hashtag/%E3%82%B3%E3%82%B9%E3%83%97%E3%83%AC",
		"https://x.com/hashtag/%E3%82%A2%E3%83%8B%E3%83%A1%E3%83%BC",
		"https://x.com/hashtag/%E4%B8%AD%E6%96%87%E8%AF%9D%E9%A2%98",
		"https://x.com/hashtag/%E5%85%A8%E8%A7%92%E8%AF%9D%E9%A2%98",
		"https://x.com/hashtag/OuterTag",
		"https://x.com/hashtag/%E5%A4%96%E5%B1%82%E5%85%A8%E8%A7%92",
		"https://x.com/hashtag/QuoteASCII",
		"https://x.com/hashtag/%E5%BC%95%E7%94%A8%E8%AF%9D%E9%A2%98",
		"https://x.com/hashtag/%E3%82%B3%E3%82%B9%E3%83%97%E3%83%AC%E6%92%AE%E5%BD%B1",
		"https://x.com/hashtag/InnerTag",
		"https://x.com/hashtag/ArtHeaderTag",
		"https://x.com/hashtag/%E6%96%87%E7%AB%A0%E8%AF%9D%E9%A2%98",
		"https://x.com/hashtag/OnlineMain",
		"https://x.com/hashtag/%E4%B8%BB%E5%B8%96%E4%B8%AD%E6%96%87",
		"https://x.com/hashtag/OnlineQuote",
		"https://x.com/hashtag/%E3%82%AA%E3%83%B3%E3%83%A9%E3%82%A4%E3%83%B3",
		"https://x.com/hashtag/OnlineInner",
		"https://x.com/hashtag/ThreadTopic",
		"https://x.com/hashtag/BioTopic",
		"https://x.com/hashtag/ListTopic",
		"https://x.com/hashtag/MineBodyTag",
		"https://x.com/hashtag/MineQuoteTag",
		"https://x.com/hashtag/%E6%9B%B8%E7%B1%A4%E8%A9%B1%E9%A1%8C",
	} {
		if !slices.Contains(actions, service.RecordedAction{Kind: "url", Target: wantURL}) {
			t.Fatalf("expected MockDesktop url %q, got %+v", wantURL, actions)
		}
	}
}
