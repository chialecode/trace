package service

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/chialecode/trace/internal/download"
	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/settings"
	"github.com/chialecode/trace/internal/site"
	"github.com/chialecode/trace/internal/site/douyin"
	"github.com/chialecode/trace/internal/site/x"
)

func TestStructuredLinksDTOMappingAndDouyinPlanPropagation(t *testing.T) {
	t.Parallel()
	// 1. XUserDTO maps WebsiteURL and WebsiteDisplayURL.
	xProf := &x.UserProfile{
		RestID:            "1000000000000000901",
		ScreenName:        "synth_x_web",
		Name:              "合成X作者",
		WebsiteURL:        "https://example.org/blog",
		WebsiteDisplayURL: "example.org/blog",
		CanonicalURL:      "https://x.com/i/user/1000000000000000901",
	}
	xDTO := mapXUserDTO(xProf, "", "")
	if xDTO == nil || xDTO.WebsiteURL != "https://example.org/blog" || xDTO.WebsiteDisplayURL != "example.org/blog" {
		t.Fatalf("mapXUserDTO = %+v", xDTO)
	}

	// 2. DouyinWorkView maps online Links and falls back to cached ItemMetadata.Links.
	const secUID = "MS4wLjABAAAA_SYNTHETIC_DTO_01"
	work := &douyin.WorkDetail{
		ID:           "7300000000000009901",
		Kind:         douyin.WorkKindVideo,
		Title:        "合成视频",
		Desc:         "合作 @测试用户 #测试话题",
		Author:       douyin.AuthorSummary{SecUID: secUID, Nickname: "合成作者"},
		Video:        &douyin.SelectedVODStream{URLs: []string{"https://v26-web.douyinvod.com/synth.mp4"}, Codec: "avc", QualityLabel: "1080P"},
		Links:        []site.TextLink{{Label: "@测试用户", URL: "https://www.douyin.com/user/" + secUID}, {Label: "#测试话题", URL: "https://www.douyin.com/hashtag/1600000000000555"}},
		CanonicalURL: "https://www.douyin.com/video/7300000000000009901",
	}
	view := mapDouyinWorkView(work, nil)
	if len(view.Links) != 2 || view.Links[0].URL != "https://www.douyin.com/user/"+secUID || view.Links[1].URL != "https://www.douyin.com/hashtag/1600000000000555" {
		t.Fatalf("mapDouyinWorkView(online) Links = %+v", view.Links)
	}

	// Cached fallback when online Links are empty.
	workNoLinks := *work
	workNoLinks.Links = nil
	cached := &library.ItemMetadata{
		Links: []library.ItemLink{{Label: "#离线话题", URL: "https://www.douyin.com/hashtag/1600000000000666"}},
	}
	viewCached := mapDouyinWorkView(&workNoLinks, cached)
	if len(viewCached.Links) != 1 || viewCached.Links[0].URL != "https://www.douyin.com/hashtag/1600000000000666" {
		t.Fatalf("mapDouyinWorkView(cached fallback) Links = %+v", viewCached.Links)
	}

	// 3. cloneDouyinWorkDetail and buildDouyinWorkPlanFromDetail preserve Links independently.
	cloned := cloneDouyinWorkDetail(work)
	if len(cloned.Links) != 2 {
		t.Fatalf("cloneDouyinWorkDetail lost Links: %+v", cloned.Links)
	}
	cloned.Links[0].Label = "mutated"
	if work.Links[0].Label != "@测试用户" {
		t.Fatalf("cloneDouyinWorkDetail aliased Links slice")
	}

	tmpDir := t.TempDir()
	stStore, _, _, err := settings.Open(filepath.Join(tmpDir, "settings.json"), filepath.Join(tmpDir, "cache"))
	if err != nil {
		t.Fatalf("settings.Open: %v", err)
	}
	b := Backend{settings: stStore}
	plan, err := b.buildDouyinWorkPlanFromDetail(context.Background(), work, download.WorkPlanOptions{VideoQuality: "best"})
	if err != nil {
		t.Fatalf("buildDouyinWorkPlanFromDetail: %v", err)
	}
	if len(plan.Links) != 2 || plan.Links[0].URL != "https://www.douyin.com/user/"+secUID || plan.Links[1].URL != "https://www.douyin.com/hashtag/1600000000000555" {
		t.Fatalf("plan.Links = %+v", plan.Links)
	}
}
