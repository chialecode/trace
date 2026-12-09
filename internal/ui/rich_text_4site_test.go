package ui

import (
	"slices"
	"strings"
	"testing"

	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/service"
	"github.com/chialecode/trace/internal/site/bilibili"
	"github.com/egoist/mygo/ui"
)

func collectRichLinkLabelsAndURLs(paras []richParagraph) (labels, urls []string) {
	for _, p := range paras {
		for _, sp := range p.Spans {
			if sp.Kind == richSpanLink {
				labels = append(labels, sp.Label)
				urls = append(urls, sp.URL)
			}
		}
	}
	return labels, urls
}

func TestFourSiteRichTextParsingAndBoundaryRules(t *testing.T) {
	t.Parallel()
	// 1. Weibo: paired #话题# (incl. #名称[超话]# fallback + Pass 2 override), @昵称 (incl. //@昵称:), paired $股票$.
	t.Run("weibo", func(t *testing.T) {
		longTopic := "#" + strings.Repeat("字", 41) + "#"
		longStock := "$" + strings.Repeat("股", 31) + "$"
		text := strings.Join([]string{
			"长微博 #系统工程# #极光[超话]# #话题1##话题2# #摄影[超话]# 结束",
			"转发 //@测试博主:同意 //@技术-频道_2026：附议 感谢@合成作者 分享",
			"关注 $贵州茅台 sh600519$ 和 $英伟达 NVDA$ 以及 $阿里巴巴(BABA)$ 花$10买了$上证指数 sh000001$",
			"反例 C# 编程 # F# 测试 # ##double# #   # " + longTopic + " " + longStock,
			"邮箱反例 a@b.com first.last@example.org a_b@c.cn a-b@d.net 联系@example.com @12345 @___ @@dup @types/node youtube.com/@chan",
			"价格与跨站反例 $10 to $20 $100 $19.99$ $a$ $带逗号，无效$ $foo.bar$ $foo and $bar BV1xx411c7mD av170001 cv12345 $BTC",
			"跨行不配对 #未闭合行首",
			"第二行收尾#",
		}, "\n")
		structured := []service.TextLinkDTO{
			{Label: "摄影超话", URL: "https://weibo.com/p/100808photo01"},
		}
		paras, hasRich := parseRichTextParagraphsForSite("weibo", text, structured)
		if !hasRich {
			t.Fatal("expected Weibo rich text to match links")
		}
		gotLabels, gotURLs := collectRichLinkLabelsAndURLs(paras)
		wantLabels := []string{
			"#系统工程#",
			"极光超话",
			"#话题1#",
			"#话题2#",
			"摄影超话",
			"@测试博主",
			"@技术-频道_2026",
			"@合成作者",
			"$贵州茅台 sh600519$",
			"$英伟达 NVDA$",
			"$阿里巴巴(BABA)$",
			"$上证指数 sh000001$",
			"youtube.com/",
		}
		wantURLs := []string{
			"https://s.weibo.com/weibo?q=%23%E7%B3%BB%E7%BB%9F%E5%B7%A5%E7%A8%8B%23",
			"https://s.weibo.com/weibo?q=%23%E6%9E%81%E5%85%89%23",
			"https://s.weibo.com/weibo?q=%23%E8%AF%9D%E9%A2%981%23",
			"https://s.weibo.com/weibo?q=%23%E8%AF%9D%E9%A2%982%23",
			"https://weibo.com/p/100808photo01",
			"https://weibo.com/n/%E6%B5%8B%E8%AF%95%E5%8D%9A%E4%B8%BB",
			"https://weibo.com/n/%E6%8A%80%E6%9C%AF-%E9%A2%91%E9%81%93_2026",
			"https://weibo.com/n/%E5%90%88%E6%88%90%E4%BD%9C%E8%80%85",
			"https://s.weibo.com/weibo?q=%24%E8%B4%B5%E5%B7%9E%E8%8C%85%E5%8F%B0+sh600519%24",
			"https://s.weibo.com/weibo?q=%24%E8%8B%B1%E4%BC%9F%E8%BE%BE+NVDA%24",
			"https://s.weibo.com/weibo?q=%24%E9%98%BF%E9%87%8C%E5%B7%B4%E5%B7%B4%28BABA%29%24",
			"https://s.weibo.com/weibo?q=%24%E4%B8%8A%E8%AF%81%E6%8C%87%E6%95%B0+sh000001%24",
			"https://youtube.com/",
		}
		if !slices.Equal(gotLabels, wantLabels) || !slices.Equal(gotURLs, wantURLs) {
			t.Fatalf("Weibo rich links mismatch:\ngotLabels = %q\nwantLabels= %q\ngotURLs   = %q\nwantURLs  = %q", gotLabels, wantLabels, gotURLs, wantURLs)
		}
	})

	// 2. Bilibili: BV1, av, cv, paired #话题# (incl. Pass 2 jump_url override) & strict boundary rejections.
	t.Run("bilibili", func(t *testing.T) {
		text := strings.Join([]string{
			"看BV1xx411c7mD不错，转av170001和AV987654321012，专栏cv12345与CV99，支持(BV1xx411c7mD)-P2",
			"参与 #开源工具# 与 #官方活动# 以及 #av170001纪念#",
			"反例 java8 have1 csv1 recv2 opencv4 my_cv1 av123_x av0 cv0 BV10OIl12345 BV1xx411c7m BV1xx411c7mDX av1234567890123 cv12345678901",
			"跨站反例 C# 教程 # 未闭合 #ExampleTag @synth_u $BTC $贵州茅台 sh600519$",
		}, "\n")
		structured := []service.TextLinkDTO{
			{Label: "#官方活动#", URL: "https://www.bilibili.com/blackboard/topic-synth.html"},
		}
		paras, hasRich := parseRichTextParagraphsForSite("bilibili", text, structured)
		if !hasRich {
			t.Fatal("expected Bilibili rich text to match links")
		}
		gotLabels, gotURLs := collectRichLinkLabelsAndURLs(paras)
		wantLabels := []string{
			"BV1xx411c7mD",
			"av170001",
			"AV987654321012",
			"cv12345",
			"CV99",
			"BV1xx411c7mD",
			"#开源工具#",
			"#官方活动#",
			"#av170001纪念#",
		}
		wantURLs := []string{
			"https://www.bilibili.com/video/BV1xx411c7mD",
			"https://www.bilibili.com/video/av170001",
			"https://www.bilibili.com/video/av987654321012",
			"https://www.bilibili.com/read/cv12345",
			"https://www.bilibili.com/read/cv99",
			"https://www.bilibili.com/video/BV1xx411c7mD",
			"https://search.bilibili.com/all?keyword=%E5%BC%80%E6%BA%90%E5%B7%A5%E5%85%B7",
			"https://www.bilibili.com/blackboard/topic-synth.html",
			"https://search.bilibili.com/all?keyword=av170001%E7%BA%AA%E5%BF%B5",
		}
		if !slices.Equal(gotLabels, wantLabels) || !slices.Equal(gotURLs, wantURLs) {
			t.Fatalf("Bilibili rich links mismatch:\ngotLabels = %q\nwantLabels= %q\ngotURLs   = %q\nwantURLs  = %q", gotLabels, wantLabels, gotURLs, wantURLs)
		}
	})

	// 3. Douyin: clickable #话题 (incl. Pass 2 hashtag_id override) & strict boundary rejections.
	t.Run("douyin", func(t *testing.T) {
		longTag := "#" + strings.Repeat("景", 41)
		text := strings.Join([]string{
			"好看#风光摄影#旅行日记 (#outdoor_2026) #结构话题",
			"反例 #123 #1 #___ C# foo#bar foo_#bar ## ##double &#39; " + longTag + " https://example.com/p#frag example.com/#bare",
			"跨站反例 BV1xx411c7mD av170001 @synth_u $BTC",
		}, "\n")
		structured := []service.TextLinkDTO{
			{Label: "#结构话题", URL: "https://www.douyin.com/hashtag/987654321"},
		}
		paras, hasRich := parseRichTextParagraphsForSite("douyin", text, structured)
		if !hasRich {
			t.Fatal("expected Douyin rich text to match links")
		}
		gotLabels, gotURLs := collectRichLinkLabelsAndURLs(paras)
		wantLabels := []string{
			"#风光摄影",
			"#旅行日记",
			"#outdoor_2026",
			"#结构话题",
			"example.com/p",
			"example.com/#bare",
		}
		wantURLs := []string{
			"https://www.douyin.com/search/%E9%A3%8E%E5%85%89%E6%91%84%E5%BD%B1?type=general",
			"https://www.douyin.com/search/%E6%97%85%E8%A1%8C%E6%97%A5%E8%AE%B0?type=general",
			"https://www.douyin.com/search/outdoor_2026?type=general",
			"https://www.douyin.com/hashtag/987654321",
			"https://example.com/p#frag",
			"https://example.com/#bare",
		}
		if !slices.Equal(gotLabels, wantLabels) || !slices.Equal(gotURLs, wantURLs) {
			t.Fatalf("Douyin rich links mismatch:\ngotLabels = %q\nwantLabels= %q\ngotURLs   = %q\nwantURLs  = %q", gotLabels, wantLabels, gotURLs, wantURLs)
		}
	})

	// 4. X: $CASHTAG coexisting with @handle & #hashtag + strict boundary rejections.
	t.Run("x_cashtag", func(t *testing.T) {
		for _, tc := range []struct {
			raw     string
			wantSym string
			wantURL string
		}{
			{raw: "$BTC", wantSym: "BTC", wantURL: "https://x.com/search?q=%24BTC&src=cashtag_click"},
			{raw: "$NVDA", wantSym: "NVDA", wantURL: "https://x.com/search?q=%24NVDA&src=cashtag_click"},
			{raw: "$BRK_B", wantSym: "BRK_B", wantURL: "https://x.com/search?q=%24BRK_B&src=cashtag_click"},
			{raw: "$ABCDEF_GH", wantSym: "ABCDEF_GH", wantURL: "https://x.com/search?q=%24ABCDEF_GH&src=cashtag_click"},
			{raw: "$a", wantSym: "a", wantURL: "https://x.com/search?q=%24a&src=cashtag_click"},
		} {
			gotSym, ok := IsValidXCashtag(tc.raw)
			if !ok || gotSym != tc.wantSym {
				t.Fatalf("IsValidXCashtag(%q) = (%q, %v), want (%q, true)", tc.raw, gotSym, ok, tc.wantSym)
			}
			gotURL, ok := xCashtagURLFromSymbol(tc.raw)
			if !ok || gotURL != tc.wantURL {
				t.Fatalf("xCashtagURLFromSymbol(%q) = (%q, %v), want (%q, true)", tc.raw, gotURL, ok, tc.wantURL)
			}
		}
		for _, bad := range []string{"", "$", "$100", "$19.99", "$PATH_VAR", "$ABCDEFG", "$BRK_", "$BRK_1", "$A_B_C", "$中文"} {
			if sym, ok := IsValidXCashtag(bad); ok {
				t.Fatalf("IsValidXCashtag(%q) = (%q, true), want invalid", bad, sym)
			}
		}

		text := strings.Join([]string{
			"Watch $BTC ($NVDA) 关注$BRK_B财报 and $a. Also @synth_x #SynthTag",
			"Reject $100 $19.99 $PATH_VAR $HOME/bin $obj.prop $fn(x) $var=1 $x$ foo$BTC foo_$BTC \\$BTC $$BTC $ABCDEFG $BRK_1 $a_b_c https://example.com/$BTC",
			"Cross-site reject BV1xx411c7mD av170001 cv12345 $贵州茅台 sh600519$",
		}, "\n")
		paras, hasRich := parseRichTextParagraphsForSite("x", text, nil)
		if !hasRich {
			t.Fatal("expected X rich text to match cashtags/mentions/hashtags")
		}
		gotLabels, gotURLs := collectRichLinkLabelsAndURLs(paras)
		wantLabels := []string{"$BTC", "$NVDA", "$BRK_B", "$a", "@synth_x", "#SynthTag", "example.com/$BTC"}
		wantURLs := []string{
			"https://x.com/search?q=%24BTC&src=cashtag_click",
			"https://x.com/search?q=%24NVDA&src=cashtag_click",
			"https://x.com/search?q=%24BRK_B&src=cashtag_click",
			"https://x.com/search?q=%24a&src=cashtag_click",
			"https://x.com/synth_x",
			"https://x.com/hashtag/SynthTag",
			"https://example.com/$BTC",
		}
		if !slices.Equal(gotLabels, wantLabels) || !slices.Equal(gotURLs, wantURLs) {
			t.Fatalf("X cashtag rich links mismatch:\ngotLabels = %q\nwantLabels= %q\ngotURLs   = %q\nwantURLs  = %q", gotLabels, wantLabels, gotURLs, wantURLs)
		}
	})

	// 5. Generic (no site) must NOT linkify any site-specific inline entities.
	t.Run("generic_isolation", func(t *testing.T) {
		paras, hasRich := parseRichTextParagraphsForSite("", "普通文本 #系统工程# @synth_u $BTC $贵州茅台 sh600519$ BV1xx411c7mD av170001 cv12345 #风光", nil)
		if hasRich || len(paras) != 1 || len(paras[0].Spans) != 1 || paras[0].Spans[0].Kind != richSpanPlain {
			t.Fatalf("generic site must not auto-linkify site entities: hasRich=%v paras=%+v", hasRich, paras)
		}
	})

	// 6. Shared: expanded bare-domain TLDs, shouldShowInlineLinkIcon '$', and Bilibili/Douyin CDN host rejection.
	t.Run("shared_and_security", func(t *testing.T) {
		bareText := "站点 demo.ai tool.sh/docs site.me app.xyz news.tw blog.jp/post radio.fm 结束"
		paras, hasRich := parseRichTextParagraphsForSite("", bareText, nil)
		if !hasRich {
			t.Fatal("expected expanded bare-domain TLDs to linkify")
		}
		_, gotURLs := collectRichLinkLabelsAndURLs(paras)
		wantURLs := []string{
			"https://demo.ai",
			"https://tool.sh/docs",
			"https://site.me",
			"https://app.xyz",
			"https://news.tw",
			"https://blog.jp/post",
			"https://radio.fm",
		}
		if !slices.Equal(gotURLs, wantURLs) {
			t.Fatalf("expanded bare-domain URLs = %q, want %q", gotURLs, wantURLs)
		}

		for _, noIcon := range []string{"$BTC", "$贵州茅台 sh600519$", "＄TEST", "@synth_u", "＠synth_u", "#话题#", "＃话题"} {
			if shouldShowInlineLinkIcon(noIcon) {
				t.Fatalf("shouldShowInlineLinkIcon(%q) = true, want false", noIcon)
			}
		}
		for _, withIcon := range []string{"BV1xx411c7mD", "demo.ai", "网页链接"} {
			if !shouldShowInlineLinkIcon(withIcon) {
				t.Fatalf("shouldShowInlineLinkIcon(%q) = false, want true", withIcon)
			}
		}

		for _, cdnURL := range []string{
			"https://hdslb.com/a.jpg",
			"https://i0.hdslb.com/bfs/archive/synth.jpg",
			"https://bilivideo.com/v.m4s",
			"https://upos-sz-mirror.bilivideo.com/upgcxcode/v.m4s",
			"https://bilivideo.cn/v.m4s",
			"https://xy.bilivideo.cn/v.m4s",
			"https://douyinvod.com/v.mp4",
			"https://v26-web.douyinvod.com/v.mp4",
			"https://douyinpic.com/p.jpeg",
			"https://p3-pc.douyinpic.com/p.jpeg",
			"https://byteimg.com/p.webp",
			"https://p1.byteimg.com/p.webp",
			"https://ibytedtos.com/p.png",
			"https://lf3.ibytedtos.com/p.png",
			"https://snssdk.com/api",
			"https://aweme.snssdk.com/aweme/v1/play/",
		} {
			if clean, ok := ValidateSafeJumpURL(cdnURL); ok {
				t.Fatalf("ValidateSafeJumpURL(%q) = (%q, true), want rejected CDN host", cdnURL, clean)
			}
		}
		for _, safeURL := range []string{
			"https://www.bilibili.com/video/BV1xx411c7mD",
			"https://www.bilibili.com/read/cv12345",
			"https://search.bilibili.com/all?keyword=go",
			"https://www.douyin.com/search/test?type=general",
			"https://s.weibo.com/weibo?q=%23test%23",
			"https://weibo.com/n/synth",
			"https://x.com/search?q=%24NVDA&src=cashtag_click",
		} {
			if _, ok := ValidateSafeJumpURL(safeURL); !ok {
				t.Fatalf("ValidateSafeJumpURL(%q) = false, want true", safeURL)
			}
		}
	})
}

func TestFourSiteBiosAndDouyinHeadlineRichTextUI(t *testing.T) {
	t.Parallel()
	app, stub, cleanup := newXUITestHarness(t)
	defer cleanup()

	desk := stub.raw.Desktop().(*service.MockDesktop)
	app.CompleteLogin()
	tt := newTestTester(app.View, 1280, 1200)

	// 1. Weibo User Bio rich text (#话题#, @昵称, $股票$, bare domain).
	app.CurrentWeiboUser = &service.WeiboUserView{
		UID:         "500000099",
		ScreenName:  "合成微博博主",
		Description: "专栏见 demo.ai 讨论 #系统工程# 联系 @合作账号 关注 $英伟达 NVDA$ 忽略 a@b.com $10 to $20",
	}
	app.CurrentRoute = RouteWeiboUser
	tt.Frame()
	if _, ok := tt.Find("打开链接：@b"); ok {
		t.Fatal("Weibo bio must not linkify email a@b.com")
	}
	for _, lbl := range []string{
		"打开链接：demo.ai",
		"打开链接：#系统工程#",
		"打开链接：@合作账号",
		"打开链接：$英伟达 NVDA$",
	} {
		if err := tt.Click(lbl); err != nil {
			t.Fatalf("Weibo User Bio Click(%q) failed: %v", lbl, err)
		}
	}

	// 2. Bilibili UP主 Bio (RouteUser) + Bilibili Video Detail Desc (RouteVideo).
	app.CurrentUser = &bilibili.UserSpace{
		Mid:  200099,
		Name: "合成UP主",
		Sign: "代表作 BV1xx411c7mD 与 av170001 专栏 cv12345 参与 #开源工具# 忽略 java8 csv1 opencv4",
	}
	app.CurrentRoute = RouteUser
	tt.Frame()
	for _, bad := range []string{"打开链接：java8", "打开链接：av8", "打开链接：csv1", "打开链接：cv1", "打开链接：opencv4", "打开链接：cv4"} {
		if _, ok := tt.Find(bad); ok {
			t.Fatalf("Bilibili bio must not linkify negative boundary %q", bad)
		}
	}
	for _, lbl := range []string{
		"打开链接：BV1xx411c7mD",
		"打开链接：av170001",
		"打开链接：cv12345",
		"打开链接：#开源工具#",
	} {
		if err := tt.Click(lbl); err != nil {
			t.Fatalf("Bilibili User Bio Click(%q) failed: %v", lbl, err)
		}
	}

	app.CurrentVideo = &bilibili.VideoDetail{
		BVID:   "BV1xx411c7mD",
		Title:  "合成视频详情",
		Desc:   "上期看BV1xx411c7mD 专栏见cv54321 话题 #技术实测# 网址 tool.sh/guide",
		Author: bilibili.AuthorInfo{Mid: 200099, Name: "合成UP主"},
	}
	app.CurrentLibraryDetail = nil
	app.CurrentRoute = RouteVideo
	tt.Frame()
	for _, lbl := range []string{"打开链接：BV1xx411c7mD", "打开链接：cv54321", "打开链接：#技术实测#", "打开链接：tool.sh/guide"} {
		if err := tt.Click(lbl); err != nil {
			t.Fatalf("Bilibili Video Desc Click(%q) failed: %v", lbl, err)
		}
	}

	// 3. Douyin User Bio + Single-line Headline Work Detail + Multiline item.Links override.
	app.CurrentDouyinUser = &service.DouyinUserView{
		SecUID:    "MS4wLjABAAAA_synth_bio_01",
		Nickname:  "合成抖音作者",
		Signature: "主页 site.me 聚焦 #风光摄影 忽略 #123 C#",
	}
	app.CurrentRoute = RouteDouyinUser
	tt.Frame()
	if _, ok := tt.Find("打开链接：#123"); ok {
		t.Fatal("Douyin bio must not linkify #123")
	}
	for _, lbl := range []string{"打开链接：site.me", "打开链接：#风光摄影"} {
		if err := tt.Click(lbl); err != nil {
			t.Fatalf("Douyin User Bio Click(%q) failed: %v", lbl, err)
		}
	}

	// Single-line Douyin work caption: headline itself carries URL & #话题 (and structured item.Links override).
	app.CurrentDouyinWork = nil
	app.OpenLibraryItemDetail(library.ItemMetadata{
		ItemKey: "douyin:video:7388009901",
		Site:    "douyin",
		Kind:    "video",
		ID:      "7388009901",
		RawID:   "7388009901",
		Title:   "单行标题看 https://example.org/dy-trip #风光实拍 #结构话题",
		Desc:    "单行标题看 https://example.org/dy-trip #风光实拍 #结构话题",
		Links: []library.ItemLink{
			{Label: "#结构话题", URL: "https://www.douyin.com/hashtag/777888999"},
		},
		URL:    "https://www.douyin.com/video/7388009901",
		PubTs:  1710050000,
		Author: library.ItemAuthor{Site: "douyin", UID: "MS4wLjABAAAA_synth_bio_01", Name: "合成抖音作者"},
	})
	tt.Frame()
	for _, lbl := range []string{"打开链接：example.org/dy-trip", "打开链接：#风光实拍", "打开链接：#结构话题"} {
		if err := tt.Click(lbl); err != nil {
			t.Fatalf("Douyin single-line headline Click(%q) failed: %v", lbl, err)
		}
	}

	// Multiline Douyin work: restBody receives item.Links so structured hashtag_id link overrides search URL!
	app.OpenLibraryItemDetail(library.ItemMetadata{
		ItemKey: "douyin:video:7388009902",
		Site:    "douyin",
		Kind:    "video",
		ID:      "7388009902",
		RawID:   "7388009902",
		Title:   "多行首行纯标题",
		Desc:    "多行首行纯标题\n第二行含 #正文结构话题 与 #普通话题 忽略 foo#bar",
		Links: []library.ItemLink{
			{Label: "#正文结构话题", URL: "https://www.douyin.com/hashtag/111222333"},
		},
		URL:    "https://www.douyin.com/video/7388009902",
		PubTs:  1710050100,
		Author: library.ItemAuthor{Site: "douyin", UID: "MS4wLjABAAAA_synth_bio_01", Name: "合成抖音作者"},
	})
	tt.Frame()
	if _, ok := tt.Find("打开链接：#bar"); ok {
		t.Fatal("Douyin multiline body must not linkify foo#bar")
	}
	for _, lbl := range []string{"打开链接：#正文结构话题", "打开链接：#普通话题"} {
		if err := tt.Click(lbl); err != nil {
			t.Fatalf("Douyin multiline body Click(%q) failed: %v", lbl, err)
		}
	}

	// 4. X List member bio + X User Lists modal desc + $CASHTAG click isolation!
	app.CurrentLibraryDetail = nil
	app.XList.List = &service.XListDTO{
		ID:           "18000000201",
		Name:         "合成列表四站测试",
		Description:  "追踪 $BTC 与 $BRK_B 忽略 $100 $HOME/bin",
		CanonicalURL: "https://x.com/i/lists/18000000201",
	}
	app.XList.Tab = "members"
	app.XList.MembersLoaded = true
	app.XList.Members = []service.XListMemberDTO{{
		RestID:      "900071001",
		ScreenName:  "member_bio_x",
		Name:        "列表成员",
		Description: "研究 $NVDA 与 @partner_x #SynthAI 站点 radio.fm",
	}}
	app.CurrentRoute = RouteXList
	tt.Frame()
	for _, bad := range []string{"打开链接：$100", "打开链接：$HOME"} {
		if _, ok := tt.Find(bad); ok {
			t.Fatalf("X list must not linkify negative cashtag %q", bad)
		}
	}
	for _, lbl := range []string{
		"打开链接：$BTC",
		"打开链接：$BRK_B",
		"打开链接：$NVDA",
		"打开链接：@partner_x",
		"打开链接：#SynthAI",
		"打开链接：radio.fm",
	} {
		if err := tt.Click(lbl); err != nil {
			t.Fatalf("X List & Member Bio Click(%q) failed: %v", lbl, err)
		}
	}

	// X User Lists modal desc: clicking inline link opens browser WITHOUT navigating away to RouteXList!
	app.CurrentRoute = RouteXUser
	app.CurrentXUser = &service.XUserDTO{RestID: "900071001", ScreenName: "member_bio_x", Name: "列表成员"}
	app.XUserLists = XUserListsModalState{
		Open:       true,
		UserRestID: "900071001",
		UserName:   "列表成员",
		Lists: []service.XListDTO{{
			ID:          "18000000202",
			Name:        "公开观察列表",
			MemberCount: 12,
			Description: "关注 $ETH 与 @modal_curator 详见 app.xyz",
		}},
	}
	tt.Frame()
	for _, lbl := range []string{"打开链接：$ETH", "打开链接：@modal_curator", "打开链接：app.xyz"} {
		if err := tt.Click(lbl); err != nil {
			t.Fatalf("X User Lists Modal Desc Click(%q) failed: %v", lbl, err)
		}
		if app.CurrentRoute != RouteXUser {
			t.Fatalf("clicking %q inside X User Lists modal desc navigated away to %v", lbl, app.CurrentRoute)
		}
	}

	// Verify 720 / 1000 / 1280 widths have zero horizontal overflow on X List members + modal.
	for _, w := range []int{720, 1000, 1280} {
		tt.SetSize(w, 1200)
		tt.Frame()
		assertDesktopNoHorizontalOverflow(t, tt, w, "x-user-lists-modal-rich-desc")
	}

	actions := desk.Actions()
	for _, wantURL := range []string{
		"https://demo.ai",
		"https://s.weibo.com/weibo?q=%23%E7%B3%BB%E7%BB%9F%E5%B7%A5%E7%A8%8B%23",
		"https://weibo.com/n/%E5%90%88%E4%BD%9C%E8%B4%A6%E5%8F%B7",
		"https://s.weibo.com/weibo?q=%24%E8%8B%B1%E4%BC%9F%E8%BE%BE+NVDA%24",
		"https://www.bilibili.com/video/BV1xx411c7mD",
		"https://www.bilibili.com/video/av170001",
		"https://www.bilibili.com/read/cv12345",
		"https://search.bilibili.com/all?keyword=%E5%BC%80%E6%BA%90%E5%B7%A5%E5%85%B7",
		"https://www.bilibili.com/read/cv54321",
		"https://search.bilibili.com/all?keyword=%E6%8A%80%E6%9C%AF%E5%AE%9E%E6%B5%8B",
		"https://tool.sh/guide",
		"https://site.me",
		"https://www.douyin.com/search/%E9%A3%8E%E5%85%89%E6%91%84%E5%BD%B1?type=general",
		"https://example.org/dy-trip",
		"https://www.douyin.com/search/%E9%A3%8E%E5%85%89%E5%AE%9E%E6%8B%8D?type=general",
		"https://www.douyin.com/hashtag/777888999",
		"https://www.douyin.com/hashtag/111222333",
		"https://www.douyin.com/search/%E6%99%AE%E9%80%9A%E8%AF%9D%E9%A2%98?type=general",
		"https://x.com/search?q=%24BTC&src=cashtag_click",
		"https://x.com/search?q=%24BRK_B&src=cashtag_click",
		"https://x.com/search?q=%24NVDA&src=cashtag_click",
		"https://x.com/partner_x",
		"https://x.com/hashtag/SynthAI",
		"https://radio.fm",
		"https://x.com/search?q=%24ETH&src=cashtag_click",
		"https://x.com/modal_curator",
		"https://app.xyz",
	} {
		if !slices.Contains(actions, service.RecordedAction{Kind: "url", Target: wantURL}) {
			t.Fatalf("expected MockDesktop url %q, got %+v", wantURL, actions)
		}
	}
}

func TestFourSiteWeiboLongtextEditHistoryAndHomePostCardsUI(t *testing.T) {
	t.Parallel()
	app, stub, cleanup := newWeiboUITestHarness(t)
	defer cleanup()

	desk := stub.raw.Desktop().(*service.MockDesktop)
	app.CompleteLogin()

	// 1. Offline Weibo detail with longtext plain #名称[超话]#, //@昵称:, $股票$, and edit history links.
	app.OpenLibraryItemDetail(library.ItemMetadata{
		ItemKey:   "weibo:dynamic:5000000000009501",
		Site:      "weibo",
		Kind:      "dynamic",
		ID:        "5000000000009501",
		RawID:     "5000000000009501",
		Text:      "长微博末尾 #极光[超话]# //@合成原博:赞同 $贵州茅台 sh600519$ 忽略 $10 to $20 a@b.com",
		URL:       "https://weibo.com/500000001/5000000000009501",
		PubTs:     1710060000,
		EditCount: 1,
		Author:    library.ItemAuthor{Site: "weibo", UID: "500000001", Name: "合成微博博主"},
		EditHistory: []library.ItemEditRevision{
			{
				Version: 1,
				EditTs:  1710059000,
				Text:    "编辑历史第1版 #历史话题# @历史提及 $英伟达 NVDA$",
			},
		},
	})
	tt := newTestTester(app.View, 1280, 1400)
	tt.Frame()
	for _, lbl := range []string{
		"打开链接：极光超话",
		"打开链接：@合成原博",
		"打开链接：$贵州茅台 sh600519$",
		"打开链接：#历史话题#",
		"打开链接：@历史提及",
		"打开链接：$英伟达 NVDA$",
	} {
		if err := tt.Click(lbl); err != nil {
			t.Fatalf("Weibo offline detail/edit-history Click(%q) failed: %v", lbl, err)
		}
	}

	// 2. Render PostCards across all 4 sites (Bilibili dynamic, Weibo, Douyin, X) to verify components.go site dispatch.
	cards := []PostCardData{
		{
			Key:        "bili-card-1",
			Site:       "bilibili",
			Kind:       "dynamic",
			AuthorName: "合成UP主",
			Text:       "动态推荐 BV1xx411c7mD 与 av170001 专栏 cv999 参与 #B站话题# 忽略 opencv4",
			PubTs:      1710061000,
		},
		{
			Key:        "dy-card-1",
			Site:       "douyin",
			Kind:       "dynamic",
			AuthorName: "合成抖音作者",
			Text:       "抖音信息流 #夏日海边 忽略 #123",
			PubTs:      1710061100,
		},
		{
			Key:        "x-card-1",
			Site:       "x",
			Kind:       "dynamic",
			AuthorName: "合成X作者",
			Text:       "X feed $SOL and @synth_feed #FeedTag ignore $HOME/bin",
			PubTs:      1710061200,
		},
	}
	ttCards := newTestTester(func(c *ui.Context) {
		ui.Column(c).FillWidth().Children(func() {
			for _, card := range cards {
				app.renderPostCard(c, card)
			}
		})
	}, 1000, 1200)
	ttCards.Frame()
	for _, lbl := range []string{
		"打开链接：BV1xx411c7mD",
		"打开链接：av170001",
		"打开链接：cv999",
		"打开链接：#B站话题#",
		"打开链接：#夏日海边",
		"打开链接：$SOL",
		"打开链接：@synth_feed",
		"打开链接：#FeedTag",
	} {
		if err := ttCards.Click(lbl); err != nil {
			t.Fatalf("PostCard Click(%q) failed: %v", lbl, err)
		}
	}

	actions := desk.Actions()
	for _, wantURL := range []string{
		"https://s.weibo.com/weibo?q=%23%E6%9E%81%E5%85%89%23",
		"https://weibo.com/n/%E5%90%88%E6%88%90%E5%8E%9F%E5%8D%9A",
		"https://s.weibo.com/weibo?q=%24%E8%B4%B5%E5%B7%9E%E8%8C%85%E5%8F%B0+sh600519%24",
		"https://s.weibo.com/weibo?q=%23%E5%8E%86%E5%8F%B2%E8%AF%9D%E9%A2%98%23",
		"https://weibo.com/n/%E5%8E%86%E5%8F%B2%E6%8F%90%E5%8F%8A",
		"https://s.weibo.com/weibo?q=%24%E8%8B%B1%E4%BC%9F%E8%BE%BE+NVDA%24",
		"https://www.bilibili.com/video/BV1xx411c7mD",
		"https://www.bilibili.com/video/av170001",
		"https://www.bilibili.com/read/cv999",
		"https://search.bilibili.com/all?keyword=B%E7%AB%99%E8%AF%9D%E9%A2%98",
		"https://www.douyin.com/search/%E5%A4%8F%E6%97%A5%E6%B5%B7%E8%BE%B9?type=general",
		"https://x.com/search?q=%24SOL&src=cashtag_click",
		"https://x.com/synth_feed",
		"https://x.com/hashtag/FeedTag",
	} {
		if !slices.Contains(actions, service.RecordedAction{Kind: "url", Target: wantURL}) {
			t.Fatalf("expected MockDesktop url %q, got %+v", wantURL, actions)
		}
	}
}
