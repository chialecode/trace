package library

import (
	"slices"
	"testing"
)

func TestIsSyntheticPlaceholderTextAndEffectiveBodyText(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		site   string
		rawID  string
		text   string
		expect bool
	}{
		{name: "x post exact", site: "x", rawID: "1900000000000000001", text: "X 帖子 1900000000000000001", expect: true},
		{name: "x post trimmed", site: "X", rawID: "1900000000000000001", text: "  X 帖子 1900000000000000001 \n", expect: true},
		{name: "x video exact", site: "x", rawID: "1900000000000000002", text: "X 视频 1900000000000000002", expect: true},
		{name: "x wrong id", site: "x", rawID: "1900000000000000001", text: "X 帖子 1900000000000000999", expect: false},
		{name: "x prose containing prefix", site: "x", rawID: "1900000000000000001", text: "X 帖子 1900000000000000001 附补充说明", expect: false},
		{name: "weibo post exact", site: "weibo", rawID: "5090000000000101", text: "微博 5090000000000101", expect: true},
		{name: "weibo video underscore vs colon", site: "weibo", rawID: "1034_5090000000000101", text: "微博视频 1034:5090000000000101", expect: true},
		{name: "weibo video colon vs underscore", site: "weibo", rawID: "1034:5090000000000101", text: "微博视频 1034_5090000000000101", expect: true},
		{name: "douyin work exact", site: "douyin", rawID: "7500000000000101", text: "抖音作品 7500000000000101", expect: true},
		{name: "douyin note exact", site: "douyin", rawID: "7500000000000101", text: "抖音图文 7500000000000101", expect: true},
		{name: "douyin video exact", site: "douyin", rawID: "7500000000000101", text: "抖音视频 7500000000000101", expect: true},
		{name: "bilibili not matched", site: "bilibili", rawID: "1234567890", text: "X 帖子 1234567890", expect: false},
		{name: "empty rawID", site: "x", rawID: "", text: "X 帖子 ", expect: false},
		{name: "empty text", site: "x", rawID: "1900000000000000001", text: "", expect: false},
	}
	for _, tc := range cases {
		if got := IsSyntheticPlaceholderText(tc.site, tc.rawID, tc.text); got != tc.expect {
			t.Errorf("%s: IsSyntheticPlaceholderText(%q, %q, %q) = %v, want %v", tc.name, tc.site, tc.rawID, tc.text, got, tc.expect)
		}
	}

	// EffectiveBodyText treats synthetic placeholder meta.Text as "" when Desc is empty,
	// falls back to ID/ItemKey when RawID is unset, and preserves genuine body text.
	legacyX := ItemMetadata{
		Site:  "x",
		ID:    "dynamic:1900000000000000010",
		Title: "X 帖子 1900000000000000010",
		Text:  "X 帖子 1900000000000000010",
		Desc:  "",
	}
	if got := EffectiveBodyText(legacyX); got != "" {
		t.Fatalf("EffectiveBodyText(legacyX) = %q, want empty", got)
	}
	cleaned, changed := StripSyntheticPlaceholderBody(legacyX)
	if !changed || cleaned.Text != "" || cleaned.Title != legacyX.Title {
		t.Fatalf("StripSyntheticPlaceholderBody(legacyX) = (%+v, %v), want cleared Text & intact Title", cleaned, changed)
	}

	realX := ItemMetadata{
		Site:  "x",
		RawID: "1900000000000000011",
		Title: "真实推文正文",
		Text:  "真实推文正文",
		Desc:  "真实推文正文",
	}
	if got := EffectiveBodyText(realX); got != "真实推文正文" {
		t.Fatalf("EffectiveBodyText(realX) = %q, want %q", got, "真实推文正文")
	}
	if _, changed := StripSyntheticPlaceholderBody(realX); changed {
		t.Fatal("StripSyntheticPlaceholderBody must not modify non-empty Desc / real text")
	}

	// When Desc holds genuine prose while Text was somehow placeholder, prefer Desc.
	withDesc := ItemMetadata{
		Site:  "x",
		RawID: "1900000000000000012",
		Text:  "X 帖子 1900000000000000012",
		Desc:  "真实说明文案",
	}
	if got := EffectiveBodyText(withDesc); got != "真实说明文案" {
		t.Fatalf("EffectiveBodyText(withDesc) = %q, want %q", got, "真实说明文案")
	}
}

func TestDedupeVideoRefs(t *testing.T) {
	t.Parallel()
	if got, changed := DedupeVideoRefs(nil); got != nil || changed {
		t.Fatalf("DedupeVideoRefs(nil) = (%v, %v), want (nil, false)", got, changed)
	}
	if got, changed := DedupeVideoRefs([]string{"video:BV1syn00001", "video:BV1syn00002"}); changed || !slices.Equal(got, []string{"video:BV1syn00001", "video:BV1syn00002"}) {
		t.Fatalf("DedupeVideoRefs(unique) = (%v, %v), want unchanged", got, changed)
	}
	got, changed := DedupeVideoRefs([]string{"video:BV1syn00001", "video:BV1syn00001", " video:BV1syn00002 ", "", "BV1syn00001"})
	want := []string{"video:BV1syn00001", "video:BV1syn00002"}
	if !changed || !slices.Equal(got, want) {
		t.Fatalf("DedupeVideoRefs(dups) = (%v, %v), want (%v, true)", got, changed, want)
	}
}
