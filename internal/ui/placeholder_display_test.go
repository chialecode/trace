package ui

import (
	"path/filepath"
	"testing"

	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/service"
)

func TestBuildFeedPostCardSuppressesSyntheticPlaceholderTitlesAndLegacyText(t *testing.T) {
	t.Parallel()
	app, _, cleanup := newTestUIApp(t)
	defer cleanup()

	raw := app.backend.(*service.Backend)
	lib := raw.LibraryStore()

	cases := []struct {
		name      string
		site      string
		rawID     string
		title     string
		text      string
		desc      string
		wantTitle string
		wantText  string
	}{
		{
			name:      "X empty body suppresses synthetic title",
			site:      "x",
			rawID:     "1000000000000009401",
			title:     "X 帖子 1000000000000009401",
			text:      "",
			desc:      "",
			wantTitle: "",
			wantText:  "",
		},
		{
			name:      "X legacy placeholder text suppressed in Home feed",
			site:      "x",
			rawID:     "1000000000000009402",
			title:     "X 帖子 1000000000000009402",
			text:      "X 帖子 1000000000000009402",
			desc:      "",
			wantTitle: "",
			wantText:  "",
		},
		{
			name:      "Weibo legacy placeholder title and text suppressed",
			site:      "weibo",
			rawID:     "5090000000009403",
			title:     "微博 5090000000009403",
			text:      "微博 5090000000009403",
			desc:      "",
			wantTitle: "",
			wantText:  "",
		},
		{
			name:      "Douyin legacy placeholder title and text suppressed",
			site:      "douyin",
			rawID:     "7320000000009404",
			title:     "抖音图文 7320000000009404",
			text:      "抖音图文 7320000000009404",
			desc:      "",
			wantTitle: "",
			wantText:  "",
		},
		{
			name:      "Real non-placeholder X text preserved",
			site:      "x",
			rawID:     "1000000000000009405",
			title:     "真实配图说明",
			text:      "真实配图说明，附带两张照片。",
			desc:      "真实配图说明，附带两张照片。",
			wantTitle: "", // title prefix of text is naturally deduplicated for X dynamic cards
			wantText:  "真实配图说明，附带两张照片。",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			itemDir := filepath.Join(lib.CacheDir(), tc.site, "synth_author", "posts", tc.rawID)
			saved, err := lib.SaveItem(itemDir, library.ItemMetadata{
				Version: 1,
				ID:      "dynamic:" + tc.rawID,
				Site:    tc.site,
				Kind:    "dynamic",
				Status:  "complete",
				Title:   tc.title,
				Text:    tc.text,
				Desc:    tc.desc,
				PubTs:   1763804000,
				Author:  library.ItemAuthor{Site: tc.site, UID: "synth_author", Name: "合成作者"},
			})
			if err != nil {
				t.Fatalf("SaveItem: %v", err)
			}

			card := app.buildFeedPostCard(library.FeedEntry{
				FeedKey:    saved.ItemKey,
				ItemKey:    saved.ItemKey,
				Site:       tc.site,
				Kind:       "dynamic",
				RawID:      tc.rawID,
				Title:      tc.title,
				Summary:    tc.text,
				AuthorUID:  "synth_author",
				AuthorName: "合成作者",
				PubTs:      1763804000,
				Cached:     true,
			})
			if card.Title != tc.wantTitle || card.Text != tc.wantText {
				t.Fatalf("buildFeedPostCard = (title=%q, text=%q), want (title=%q, text=%q)", card.Title, card.Text, tc.wantTitle, tc.wantText)
			}
		})
	}
}

func TestXOfflineItemBodyTextSuppressesSyntheticPlaceholder(t *testing.T) {
	t.Parallel()
	const id = "1000000000000009410"

	if got := xOfflineItemBodyText(library.ItemMetadata{
		Site:  "x",
		Kind:  "dynamic",
		RawID: id,
		Title: "X 帖子 " + id,
		Text:  "",
		Desc:  "",
	}); got != "" {
		t.Fatalf("empty body with synthetic title = %q, want empty", got)
	}

	if got := xOfflineItemBodyText(library.ItemMetadata{
		Site:  "x",
		Kind:  "dynamic",
		RawID: id,
		Title: "X 视频 " + id,
		Text:  "X 视频 " + id,
		Desc:  "",
	}); got != "" {
		t.Fatalf("legacy placeholder text = %q, want empty", got)
	}

	if got := xOfflineItemBodyText(library.ItemMetadata{
		Site:  "x",
		Kind:  "dynamic",
		RawID: id,
		Title: "X 帖子 " + id,
		Text:  "真实正文内容",
		Desc:  "真实正文内容",
	}); got != "真实正文内容" {
		t.Fatalf("real body text = %q, want 真实正文内容", got)
	}

	if got := xOfflineItemBodyText(library.ItemMetadata{
		Site:  "x",
		Kind:  "dynamic",
		RawID: id,
		Title: "独立文章标题",
		Text:  "",
		Desc:  "",
	}); got != "独立文章标题" {
		t.Fatalf("non-synthetic title fallback = %q, want 独立文章标题", got)
	}
}
