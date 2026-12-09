package weibo

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRewriteSafeSinaWeiboAppURLCardlistAndSafeCardWebURL(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "cardlist containerid rewritten to desktop page",
			in:   "sinaweibo://cardlist?containerid=100808synth_cardlist_01&extparam=test",
			want: "https://weibo.com/p/100808synth_cardlist_01",
		},
		{
			name: "cardlist rejects invalid containerid",
			in:   "sinaweibo://cardlist?containerid=100808../evil",
			want: "",
		},
		{
			name: "cardlist rejects signed query marker",
			in:   "sinaweibo://cardlist?containerid=100808synth_01&ssig=syn_secret&Expires=1800000000",
			want: "",
		},
		{
			name: "cardlist rejects credential query",
			in:   "sinaweibo://cardlist?containerid=100808synth_01&SUB=syn_cookie",
			want: "",
		},
		{
			name: "safeCardWebURL rewrites sinaweibo pageinfo",
			in:   "sinaweibo://pageinfo?containerid=100808c9a1f5c18abbfc31cecd32f45a14ddc1",
			want: "https://weibo.com/p/100808c9a1f5c18abbfc31cecd32f45a14ddc1",
		},
		{
			name: "safeCardWebURL rewrites sinaweibo userinfo",
			in:   "sinaweibo://userinfo?uid=1000000099",
			want: "https://weibo.com/u/1000000099",
		},
		{
			name: "safeCardWebURL unwraps sinaurl redirect",
			in:   "https://weibo.cn/sinaurl?u=https%3A%2F%2Fexample.org%2Farticle%2F42",
			want: "https://example.org/article/42",
		},
		{
			name: "safeCardWebURL unwraps sinaurl wrapping sinaweibo cardlist",
			in:   "https://weibo.cn/sinaurl?u=sinaweibo%3A%2F%2Fcardlist%3Fcontainerid%3D100808synth02",
			want: "https://weibo.com/p/100808synth02",
		},
		{
			name: "safeCardWebURL rejects javascript and credential params",
			in:   "https://weibo.com/p/100808synth01?SUB=syn_cookie",
			want: "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if strings.HasPrefix(tc.name, "cardlist") {
				if got := RewriteSafeSinaWeiboAppURL(tc.in); got != tc.want {
					t.Fatalf("RewriteSafeSinaWeiboAppURL(%q) = %q, want %q", tc.in, got, tc.want)
				}
				return
			}
			if got := safeCardWebURL(tc.in); got != tc.want {
				t.Fatalf("safeCardWebURL(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestParsePageInfoRewritesSinaWeiboAndSinaURLCardURLs(t *testing.T) {
	t.Parallel()
	client := NewClient(ClientOptions{MinInterval: -1})

	t.Run("supertopic sinaweibo pageinfo card", func(t *testing.T) {
		raw := `{
			"idstr": "5000000000009001",
			"mblogid": "O00009001",
			"text_raw": "超话卡片正文",
			"user": {"idstr": "1000000001", "screen_name": "合成作者"},
			"page_info": {
				"object_type": "topic",
				"page_title": "摄影超话",
				"page_url": "sinaweibo://pageinfo?containerid=100808synth_super_01&extparam=%E6%91%84%E5%BD%B1"
			}
		}`
		post, err := client.ParseRawPostJSON([]byte(raw))
		if err != nil {
			t.Fatalf("ParseRawPostJSON: %v", err)
		}
		if post.Card == nil || post.Card.URL != "https://weibo.com/p/100808synth_super_01" {
			t.Fatalf("Card = %+v, want URL https://weibo.com/p/100808synth_super_01", post.Card)
		}
	})

	t.Run("sinaurl wrapped article card classified and unwrapped", func(t *testing.T) {
		raw := `{
			"idstr": "5000000000009002",
			"mblogid": "O00009002",
			"text_raw": "文章卡片正文",
			"user": {"idstr": "1000000001", "screen_name": "合成作者"},
			"page_info": {
				"object_type": "webpage",
				"page_title": "合成长文章",
				"page_url": "https://weibo.cn/sinaurl?u=https%3A%2F%2Fweibo.com%2Fttarticle%2Fp%2Fshow%3Fid%3D2309405000000099"
			}
		}`
		post, err := client.ParseRawPostJSON([]byte(raw))
		if err != nil {
			t.Fatalf("ParseRawPostJSON: %v", err)
		}
		if post.Card == nil || post.Card.Kind != CardKindArticle || post.Card.URL != "https://weibo.com/ttarticle/p/show?id=2309405000000099" {
			t.Fatalf("Card = %+v", post.Card)
		}
	})
}

func TestWeiboTopicStructTagStructAndLongTextTopicLinks(t *testing.T) {
	t.Parallel()
	t.Run("post topic_struct and tag_struct emit exact page links and dedupe", func(t *testing.T) {
		client := NewClient(ClientOptions{MinInterval: -1})
		raw := `{
			"idstr": "5000000000009010",
			"mblogid": "O00009010",
			"text_raw": "#摄影[超话]# 分享 #系统工程# 与 #归档实验#",
			"user": {"idstr": "1000000001", "screen_name": "合成作者"},
			"topic_struct": [
				{
					"topic_title": "系统工程",
					"topic_url": "sinaweibo://cardlist?containerid=231522synth_syseng_01"
				},
				{
					"topic_title": "归档实验",
					"topic_url": "sinaweibo://searchall?containerid=231522&q=%23%E5%BD%92%E6%A1%A3%E5%AE%9E%E9%AA%8C%23",
					"actionlog": {"oid": "1022:231522synth_archive_02"}
				},
				{
					"topic_title": "裸前缀过滤",
					"containerid": "231522"
				},
				{
					"topic_title": "危险链接",
					"topic_url": "javascript:alert(1)"
				}
			],
			"tag_struct": [
				{
					"tag_name": "摄影超话",
					"oid": "1022:100808synth_photo_01",
					"tag_scheme": "sinaweibo://pageinfo?containerid=100808synth_photo_01",
					"tag_hidden": 0
				},
				{
					"tag_name": "底部超话",
					"oid": "1022:100808synth_footer_02",
					"tag_hidden": 0
				},
				{
					"tag_name": "隐藏标签",
					"oid": "1022:100808synth_hidden_03",
					"tag_hidden": 1
				}
			]
		}`

		post, err := client.ParseRawPostJSON([]byte(raw))
		if err != nil {
			t.Fatalf("ParseRawPostJSON: %v", err)
		}
		if post.Text != "摄影超话 分享 #系统工程# 与 #归档实验#" {
			t.Fatalf("post.Text = %q", post.Text)
		}
		want := [][2]string{
			{"摄影超话", "https://weibo.com/p/100808synth_photo_01"},
			{"#系统工程#", "https://weibo.com/p/231522synth_syseng_01"},
			{"#归档实验#", "https://weibo.com/p/231522synth_archive_02"},
			{"底部超话", "https://weibo.com/p/100808synth_footer_02"},
		}
		if len(post.Links) != len(want) {
			t.Fatalf("len(post.Links) = %d, want %d: %+v", len(post.Links), len(want), post.Links)
		}
		for i, w := range want {
			if post.Links[i].Label != w[0] || post.Links[i].URL != w[1] {
				t.Fatalf("Links[%d] = %+v, want %+v", i, post.Links[i], w)
			}
		}
	})

	t.Run("longtext topic_struct merges with outer post and resolves exact links", func(t *testing.T) {
		mid := "5000000000009020"
		mblogID, err := MidToMblogID(mid)
		if err != nil {
			t.Fatalf("MidToMblogID: %v", err)
		}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/ajax/statuses/show":
				_, _ = w.Write([]byte(`{
					"ok": 1,
					"idstr": "` + mid + `",
					"mblogid": "` + mblogID + `",
					"isLongText": true,
					"text_raw": "截断前导...",
					"user": {"idstr": "1000000001", "screen_name": "合成长文作者"},
					"tag_struct": [
						{"tag_name": "外层超话", "oid": "1022:100808synth_outer_01"}
					]
				}`))
			case "/ajax/statuses/longtext":
				_, _ = w.Write([]byte(`{
					"ok": 1,
					"data": {
						"longTextContent": "超过一百四十字的完整长微博正文，后半段包含 #外层[超话]# 以及 #长文话题#",
						"topic_struct": [
							{"topic_title": "长文话题", "topic_url": "https://weibo.com/p/231522synth_long_02"}
						]
					}
				}`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		client := newFastTestClient(t, srv.URL, newTestWeiboStore(t, "SUB=SYNTH_LONG_01"))
		post, err := client.GetPost(context.Background(), mid)
		if err != nil {
			t.Fatalf("GetPost: %v", err)
		}
		if !post.LongTextFetched {
			t.Fatalf("expected LongTextFetched=true")
		}
		if !strings.Contains(post.Text, "外层超话") || !strings.Contains(post.Text, "#长文话题#") {
			t.Fatalf("post.Text = %q", post.Text)
		}
		want := [][2]string{
			{"外层超话", "https://weibo.com/p/100808synth_outer_01"},
			{"#长文话题#", "https://weibo.com/p/231522synth_long_02"},
		}
		if len(post.Links) != len(want) {
			t.Fatalf("len(post.Links) = %d, want %d: %+v", len(post.Links), len(want), post.Links)
		}
		for i, w := range want {
			if post.Links[i].Label != w[0] || post.Links[i].URL != w[1] {
				t.Fatalf("Links[%d] = %+v, want %+v", i, post.Links[i], w)
			}
		}
	})
}
