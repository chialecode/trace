package library

import "testing"

func TestComputeDotStateBilibiliPixelTierComparison(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		site      string
		video     PartVideoInfo
		available PartAvailableInfo
		wantDot   string
		wantLabel string
	}{
		{
			name:      "1080p_hdr_below_4k_sdr_best",
			site:      "bilibili",
			video:     PartVideoInfo{Quality: 125, Width: 1920, Height: 1080},
			available: PartAvailableInfo{BestVideo: 120, Returned: []int{125, 120, 116, 80}},
			wantDot:   "yellow",
			wantLabel: "非最高画质",
		},
		{
			name:      "1080p_dovi_below_4k_sdr_best",
			site:      "bilibili",
			video:     PartVideoInfo{Quality: 126, Width: 1920, Height: 1080},
			available: PartAvailableInfo{BestVideo: 120, Returned: []int{126, 120, 116, 80}},
			wantDot:   "yellow",
			wantLabel: "非最高画质",
		},
		{
			name:      "1080p_dovi_below_4k_hdr_best",
			site:      "bilibili",
			video:     PartVideoInfo{Quality: 126, Width: 1920, Height: 1080},
			available: PartAvailableInfo{BestVideo: 125, Returned: []int{126, 125, 120, 80}},
			wantDot:   "yellow",
			wantLabel: "非最高画质",
		},
		{
			name:      "4k_sdr_at_best_when_1080p_hdr_also_returned",
			site:      "bilibili",
			video:     PartVideoInfo{Quality: 120, Width: 3840, Height: 2160},
			available: PartAvailableInfo{BestVideo: 120, Returned: []int{125, 120, 116, 80}},
			wantDot:   "green",
			wantLabel: "已缓存",
		},
		{
			name:      "4k_dovi_above_4k_hdr_best",
			site:      "bilibili",
			video:     PartVideoInfo{Quality: 126, Width: 3840, Height: 2160},
			available: PartAvailableInfo{BestVideo: 125, Returned: []int{126, 125, 120, 80}},
			wantDot:   "green",
			wantLabel: "已缓存",
		},
		{
			name:      "non_bilibili_numeric_fallback_below_best",
			site:      "douyin",
			video:     PartVideoInfo{Quality: 720, Width: 720, Height: 1280},
			available: PartAvailableInfo{BestVideo: 1080},
			wantDot:   "yellow",
			wantLabel: "非最高画质",
		},
		{
			name:      "non_bilibili_numeric_fallback_at_best",
			site:      "douyin",
			video:     PartVideoInfo{Quality: 1080, Width: 1080, Height: 1920},
			available: PartAvailableInfo{BestVideo: 1080},
			wantDot:   "green",
			wantLabel: "已缓存",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			meta := ItemMetadata{
				Version: 1,
				Site:    tc.site,
				Kind:    "video",
				Status:  "complete",
				Parts: []VideoPartRecord{{
					CID:       1001,
					Page:      1,
					File:      "P01.mp4",
					Video:     tc.video,
					Audio:     PartAudioInfo{Quality: 30280},
					Available: tc.available,
				}},
			}
			got := ComputeDotState(meta)
			if got.Dot != tc.wantDot || got.Label != tc.wantLabel {
				t.Fatalf("ComputeDotState = %+v, want dot=%q label=%q", got, tc.wantDot, tc.wantLabel)
			}
		})
	}
}
