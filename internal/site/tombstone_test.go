package site

import (
	"strings"
	"testing"
)

func TestSanitizeTombstoneReason(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "plain_chinese",
			in:   "已失效视频",
			want: "已失效视频",
		},
		{
			name: "plain_english",
			in:   "This Post was deleted by the Post author.",
			want: "This Post was deleted by the Post author.",
		},
		{
			name: "strips_http_url_and_query_params",
			in:   "抱歉，此微博已被作者删除。查看帮助：https://help.weibo.com/faq/q/358?token=SYNTH&sig=abc",
			want: "抱歉，此微博已被作者删除。查看帮助",
		},
		{
			name: "strips_control_chars_and_collapses_spaces",
			in:   "  该微博已被删除\r\n\t 请核对  ",
			want: "该微博已被删除 请核对",
		},
		{
			name: "truncates_long_utf8_on_rune_boundary",
			in:   strings.Repeat("删", 300),
			want: strings.Repeat("删", 240),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := SanitizeTombstoneReason(tc.in)
			if got != tc.want {
				t.Fatalf("SanitizeTombstoneReason(%q) = %q, want %q", tc.in, got, tc.want)
			}
			if strings.Contains(strings.ToLower(got), "http://") || strings.Contains(strings.ToLower(got), "https://") {
				t.Fatalf("sanitized reason still contains URL: %q", got)
			}
		})
	}
}
