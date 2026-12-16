package bilibili

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"trace.invalid/trace/internal/site"
)

func TestPixelTierAndWideAspectHandling(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		w, h   int
		expect int
	}{
		{"8k_landscape", 7680, 4320, 4320},
		{"8k_portrait", 4320, 7680, 4320},
		{"8k_cinema_widescreen", 7680, 3200, 4320},
		{"4k_landscape", 3840, 2160, 2160},
		{"4k_portrait", 2160, 3840, 2160},
		{"4k_3x4_portrait", 2160, 2880, 2160},
		{"4k_dci", 4096, 2082, 2160},
		{"4k_cinema_widescreen", 3840, 1600, 2160},
		{"2k_landscape", 2560, 1440, 1440},
		{"2k_portrait", 1440, 2560, 1440},
		{"2k_ultrawide_21x9", 3440, 1440, 1440},
		{"2k_cinema_2_2x1", 2560, 1152, 1440},
		{"1080p_ultrawide_21x9", 2560, 1080, 1080},
		{"1080p_landscape", 1920, 1080, 1080},
		{"1080p_portrait", 1080, 1920, 1080},
		{"1080p_4x3", 1440, 1080, 1080},
		{"1080p_3x4", 1080, 1440, 1080},
		{"1080p_cinema_widescreen", 1920, 816, 1080},
		{"720p_landscape", 1280, 720, 720},
		{"720p_portrait", 720, 1280, 720},
		{"720p_cinema_widescreen", 1280, 540, 720},
		{"540p", 960, 540, 540},
		{"480p", 852, 480, 480},
		{"360p", 640, 360, 360},
		{"zero_both", 0, 0, 0},
		{"zero_width", 0, 1080, 0},
		{"zero_height", 1920, 0, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := PixelTier(tc.w, tc.h); got != tc.expect {
				t.Fatalf("PixelTier(%d, %d) = %d, want %d", tc.w, tc.h, got, tc.expect)
			}
		})
	}
}

func TestPlayURLResolutionAwareCapsAndPixelTierRanking(t *testing.T) {
	t.Parallel()
	t.Run("2160_cap_keeps_4k_dovi_and_hdr_excludes_8k", func(t *testing.T) {
		client, _, _ := newTestLoggedClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"accept_quality": []int{127, 126, 125, 120, 116, 80},
					"dash": map[string]any{
						"duration": 120,
						"video": []map[string]any{
							{"id": 127, "codecid": 13, "codecs": "av01.0.12M.10", "width": 7680, "height": 4320, "bandwidth": 35000000, "baseUrl": "https://upos-sz-mirrorcos.bilivideo.com/v8k.m4s"},
							{"id": 126, "codecid": 12, "codecs": "dvh1.08.07", "width": 2160, "height": 3840, "bandwidth": 23500000, "baseUrl": "https://upos-sz-mirrorcos.bilivideo.com/v4k_dovi.m4s"},
							{"id": 125, "codecid": 12, "codecs": "hev1.2.4.L153.B0", "width": 2160, "height": 3840, "bandwidth": 18000000, "baseUrl": "https://upos-sz-mirrorcos.bilivideo.com/v4k_hdr.m4s"},
							{"id": 120, "codecid": 7, "codecs": "avc1.640033", "width": 2160, "height": 3840, "bandwidth": 16000000, "baseUrl": "https://upos-sz-mirrorcos.bilivideo.com/v4k_sdr.m4s"},
							{"id": 116, "codecid": 7, "codecs": "avc1.64002a", "width": 1080, "height": 1920, "bandwidth": 6000000, "baseUrl": "https://upos-sz-mirrorcos.bilivideo.com/v1080p60.m4s"},
						},
						"audio": []map[string]any{
							{"id": 30280, "codecs": "mp4a.40.2", "bandwidth": 192000, "baseUrl": "https://upos-sz-mirrorcos.bilivideo.com/a192.m4s"},
						},
					},
				},
			})
		}), -1)

		plan2160, err := client.PlayURL(context.Background(), "BV17x411w7KC", 1001, PlaySelectionOptions{
			TargetQn:   TargetQnForSetting("2160"),
			CodecOrder: []string{"avc", "av1", "hevc"},
		})
		if err != nil {
			t.Fatalf("PlayURL(2160): %v", err)
		}
		if plan2160.Video.Quality != 126 || plan2160.Video.Width != 2160 || plan2160.Video.Height != 3840 {
			t.Fatalf("expected 4K Dolby Vision (126) under videoQuality=2160, got %+v", plan2160.Video)
		}
		if plan2160.Available.Downgraded {
			t.Fatalf("expected Downgraded=false when capped at 2160, got %+v", plan2160.Available)
		}
		if plan2160.Available.BestVideo != 127 {
			t.Fatalf("expected uncapped BestVideo=127, got %d", plan2160.Available.BestVideo)
		}

		// Under 1080 cap, 4K DoVi/HDR/SDR are excluded and 1080P60 (116) is chosen.
		plan1080, err := client.PlayURL(context.Background(), "BV17x411w7KC", 1001, PlaySelectionOptions{
			TargetQn: TargetQnForSetting("1080"),
		})
		if err != nil {
			t.Fatalf("PlayURL(1080): %v", err)
		}
		if plan1080.Video.Quality != 116 {
			t.Fatalf("expected 1080P60 (116) under videoQuality=1080 when DoVi/HDR are 4K, got %+v", plan1080.Video)
		}
		if plan1080.Available.Downgraded {
			t.Fatalf("expected Downgraded=false under 1080 cap, got %+v", plan1080.Available)
		}
	})

	t.Run("1080_cap_keeps_1080p_hdr_and_dovi_and_cinema_4k_excluded", func(t *testing.T) {
		client, _, _ := newTestLoggedClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"accept_quality": []int{126, 125, 116, 112, 80, 64},
					"dash": map[string]any{
						"duration": 90,
						"video": []map[string]any{
							{"id": 126, "codecid": 12, "codecs": "dvh1", "width": 3840, "height": 1600, "bandwidth": 15000000, "baseUrl": "https://upos-sz-mirrorcos.bilivideo.com/v4k_cinema_dovi.m4s"},
							{"id": 125, "codecid": 12, "codecs": "hev1", "width": 1080, "height": 1920, "bandwidth": 5500000, "baseUrl": "https://upos-sz-mirrorcos.bilivideo.com/v1080_hdr.m4s"},
							{"id": 116, "codecid": 7, "codecs": "avc1", "width": 1080, "height": 1920, "bandwidth": 4500000, "baseUrl": "https://upos-sz-mirrorcos.bilivideo.com/v1080p60.m4s"},
							{"id": 64, "codecid": 7, "codecs": "avc1", "width": 720, "height": 1280, "bandwidth": 2000000, "baseUrl": "https://upos-sz-mirrorcos.bilivideo.com/v720.m4s"},
						},
					},
				},
			})
		}), -1)

		plan1080, err := client.PlayURL(context.Background(), "BV17x411w7KC", 1002, PlaySelectionOptions{
			TargetQn: TargetQnForSetting("1080"),
		})
		if err != nil {
			t.Fatalf("PlayURL(1080): %v", err)
		}
		if plan1080.Video.Quality != 125 || plan1080.Video.Width != 1080 || plan1080.Video.Height != 1920 {
			t.Fatalf("expected 1080p HDR (125) under videoQuality=1080 (excluding cinema 4K DoVi), got %+v", plan1080.Video)
		}

		// Under 720 cap, 1080p HDR and 1080P60 are excluded and 720p (64) is selected.
		plan720, err := client.PlayURL(context.Background(), "BV17x411w7KC", 1002, PlaySelectionOptions{
			TargetQn: TargetQnForSetting("720"),
		})
		if err != nil {
			t.Fatalf("PlayURL(720): %v", err)
		}
		if plan720.Video.Quality != 64 {
			t.Fatalf("expected 720P (64) under videoQuality=720, got %+v", plan720.Video)
		}
	})

	t.Run("1080_cap_keeps_2560x1080_ultrawide_1080p_and_excludes_2560x1440", func(t *testing.T) {
		client, _, _ := newTestLoggedClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"accept_quality": []int{120, 116, 80, 64},
					"dash": map[string]any{
						"duration": 90,
						"video": []map[string]any{
							{"id": 120, "codecid": 12, "codecs": "hev1", "width": 2560, "height": 1440, "bandwidth": 12000000, "baseUrl": "https://upos-sz-mirrorcos.bilivideo.com/v2k.m4s"},
							{"id": 116, "codecid": 7, "codecs": "avc1", "width": 2560, "height": 1080, "bandwidth": 5500000, "baseUrl": "https://upos-sz-mirrorcos.bilivideo.com/v1080_uw60.m4s"},
							{"id": 80, "codecid": 7, "codecs": "avc1", "width": 2560, "height": 1080, "bandwidth": 3500000, "baseUrl": "https://upos-sz-mirrorcos.bilivideo.com/v1080_uw.m4s"},
							{"id": 64, "codecid": 7, "codecs": "avc1", "width": 1706, "height": 720, "bandwidth": 1800000, "baseUrl": "https://upos-sz-mirrorcos.bilivideo.com/v720_uw.m4s"},
						},
					},
				},
			})
		}), -1)

		plan1080, err := client.PlayURL(context.Background(), "BV17x411w7KC", 1009, PlaySelectionOptions{
			TargetQn: TargetQnForSetting("1080"),
		})
		if err != nil {
			t.Fatalf("PlayURL(1080): %v", err)
		}
		if plan1080.Video.Quality != 116 || plan1080.Video.Width != 2560 || plan1080.Video.Height != 1080 {
			t.Fatalf("expected 2560x1080 ultrawide 1080P60 (116) under videoQuality=1080, got %+v", plan1080.Video)
		}
		if !site.BilibiliVideoAllowedByTargetQn(80, 2560, 1080, 116) {
			t.Fatal("BilibiliVideoAllowedByTargetQn must allow 2560x1080 under 1080 cap")
		}
		if site.BilibiliVideoAllowedByTargetQn(120, 2560, 1440, 116) {
			t.Fatal("BilibiliVideoAllowedByTargetQn must still exclude 2560x1440 under 1080 cap")
		}
		if got := site.BilibiliTargetQnForVideo(0, 2560, 1080); got != 116 {
			t.Fatalf("BilibiliTargetQnForVideo(0, 2560, 1080) = %d, want 116", got)
		}
	})

	t.Run("best_prefers_4k_sdr_over_1080p_dovi_and_hdr_with_codec_and_bw_tiebreakers", func(t *testing.T) {
		client, _, _ := newTestLoggedClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"accept_quality": []int{126, 125, 120, 116, 80},
					"dash": map[string]any{
						"duration": 100,
						"video": []map[string]any{
							{"id": 126, "codecid": 12, "codecs": "dvh1", "width": 1920, "height": 1080, "bandwidth": 6000000, "baseUrl": "https://upos-sz-mirrorcos.bilivideo.com/v1080_dovi.m4s"},
							{"id": 125, "codecid": 12, "codecs": "hev1", "width": 1920, "height": 1080, "bandwidth": 5000000, "baseUrl": "https://upos-sz-mirrorcos.bilivideo.com/v1080_hdr.m4s"},
							{"id": 120, "codecid": 12, "codecs": "hev1", "width": 3840, "height": 2160, "bandwidth": 10000000, "baseUrl": "https://upos-sz-mirrorcos.bilivideo.com/v4k_hevc.m4s"},
							{"id": 120, "codecid": 7, "codecs": "avc1", "width": 3840, "height": 2160, "bandwidth": 12000000, "baseUrl": "https://upos-sz-mirrorcos.bilivideo.com/v4k_avc_low.m4s"},
							{"id": 120, "codecid": 7, "codecs": "avc1", "width": 3840, "height": 2160, "bandwidth": 15000000, "baseUrl": "https://upos-sz-mirrorcos.bilivideo.com/v4k_avc_high.m4s"},
						},
					},
				},
			})
		}), -1)

		plan, err := client.PlayURL(context.Background(), "BV17x411w7KC", 1003, PlaySelectionOptions{
			TargetQn:   TargetQnForSetting("best"),
			CodecOrder: []string{"avc", "av1", "hevc"},
		})
		if err != nil {
			t.Fatalf("PlayURL(best): %v", err)
		}
		if plan.Video.Quality != 120 || plan.Video.CodecName != "avc" || plan.Video.Bandwidth != 15000000 {
			t.Fatalf("expected 4K SDR AVC highest-bandwidth (120) to beat 1080p DoVi/HDR, got %+v", plan.Video)
		}
		if plan.Available.BestVideo != 120 {
			t.Fatalf("expected BestVideo=120 (4K SDR beats 1080p DoVi/HDR), got %d", plan.Available.BestVideo)
		}
		if plan.Available.Downgraded {
			t.Fatalf("expected Downgraded=false when 126/125 were returned at lower resolution, got %+v", plan.Available)
		}
	})

	t.Run("unknown_dimensions_fallback_to_quality_rank", func(t *testing.T) {
		client, _, _ := newTestLoggedClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"accept_quality": []int{126, 125, 120, 116},
					"dash": map[string]any{
						"duration": 60,
						"video": []map[string]any{
							{"id": 126, "codecid": 12, "codecs": "dvh1", "baseUrl": "https://upos-sz-mirrorcos.bilivideo.com/v126.m4s"},
							{"id": 125, "codecid": 12, "codecs": "hev1", "baseUrl": "https://upos-sz-mirrorcos.bilivideo.com/v125.m4s"},
							{"id": 120, "codecid": 7, "codecs": "avc1", "baseUrl": "https://upos-sz-mirrorcos.bilivideo.com/v120.m4s"},
							{"id": 116, "codecid": 7, "codecs": "avc1", "baseUrl": "https://upos-sz-mirrorcos.bilivideo.com/v116.m4s"},
						},
					},
				},
			})
		}), -1)

		planBest, err := client.PlayURL(context.Background(), "BV17x411w7KC", 1004, PlaySelectionOptions{
			TargetQn: TargetQnForSetting("best"),
		})
		if err != nil {
			t.Fatalf("PlayURL(best, no dims): %v", err)
		}
		if planBest.Video.Quality != 126 {
			t.Fatalf("expected fallback to QualityRank picking 126 under best, got %+v", planBest.Video)
		}

		plan2160, err := client.PlayURL(context.Background(), "BV17x411w7KC", 1004, PlaySelectionOptions{
			TargetQn: TargetQnForSetting("2160"),
		})
		if err != nil {
			t.Fatalf("PlayURL(2160, no dims): %v", err)
		}
		if plan2160.Video.Quality != 120 {
			t.Fatalf("expected fallback to QualityRank <= 120 when dimensions are 0, got %+v", plan2160.Video)
		}
	})

	t.Run("comparison_and_ceiling_helpers_consistent", func(t *testing.T) {
		// Strict ordering chain: 4K DoVi > 4K HDR > 4K SDR > 1080p DoVi > 1080p HDR > 1080P60 > 1080P+ > 1080P
		chain := []struct {
			name     string
			qn, w, h int
		}{
			{"4k_dovi", 126, 3840, 2160},
			{"4k_hdr", 125, 3840, 2160},
			{"4k_sdr", 120, 3840, 2160},
			{"1080p_dovi", 126, 1920, 1080},
			{"1080p_hdr", 125, 1920, 1080},
			{"1080p60", 116, 1920, 1080},
			{"1080p_plus", 112, 1920, 1080},
			{"1080p", 80, 1920, 1080},
		}
		for i := 0; i < len(chain); i++ {
			for j := i + 1; j < len(chain); j++ {
				if cmp := CompareVideoQuality(chain[i].qn, chain[i].w, chain[i].h, chain[j].qn, chain[j].w, chain[j].h); cmp <= 0 {
					t.Fatalf("expected %s > %s, got %d", chain[i].name, chain[j].name, cmp)
				}
				if cmp := CompareVideoQuality(chain[j].qn, chain[j].w, chain[j].h, chain[i].qn, chain[i].w, chain[i].h); cmp >= 0 {
					t.Fatalf("expected %s < %s, got %d", chain[j].name, chain[i].name, cmp)
				}
			}
		}

		// Unknown local dims vs known remote dims at same qn must compare equal (no false downgrade).
		if cmp := CompareVideoQuality(126, 0, 0, 126, 1920, 1080); cmp != 0 {
			t.Fatalf("expected 0 when comparing same qn with missing dims, got %d", cmp)
		}

		// BestReturnedQnForCap:
		// 1. 4K DoVi video ([126,120,116,80]) under 2160 cap allows 126; under 1080 cap clamps to 116.
		if got := BestReturnedQnForCap(126, []int{126, 120, 116, 80}, TargetQnForSetting("2160")); got != 126 {
			t.Fatalf("BestReturnedQnForCap(4K DoVi, 2160) = %d, want 126", got)
		}
		if got := BestReturnedQnForCap(126, []int{126, 120, 116, 80}, TargetQnForSetting("1080")); got != 116 {
			t.Fatalf("BestReturnedQnForCap(4K DoVi, 1080) = %d, want 116", got)
		}
		// 2. 1080p DoVi video ([126,116,80]) under 1080 cap allows 126.
		if got := BestReturnedQnForCap(126, []int{126, 116, 80}, TargetQnForSetting("1080")); got != 126 {
			t.Fatalf("BestReturnedQnForCap(1080p DoVi, 1080) = %d, want 126", got)
		}
		// 3. 30fps 4K video ([120,112,80], no 116) under 1080 cap returns 112 (no false upgrade to nonexistent 116).
		if got := BestReturnedQnForCap(120, []int{120, 112, 80}, TargetQnForSetting("1080")); got != 112 {
			t.Fatalf("BestReturnedQnForCap(30fps 4K, 1080) = %d, want 112", got)
		}
		// 4. Unprobed ceiling: 1080p DoVi must NOT count as 2160 ceiling; 4K DoVi DOES.
		if VideoAtUnprobedCapCeiling(126, 1920, 1080, TargetQnForSetting("2160")) {
			t.Fatal("1080p DoVi must NOT satisfy unprobed 2160 ceiling")
		}
		if !VideoAtUnprobedCapCeiling(126, 3840, 2160, TargetQnForSetting("2160")) {
			t.Fatal("4K DoVi MUST satisfy unprobed 2160 ceiling")
		}

		// 5. CompareVideoQualityToTarget: 1080p DoVi (126) < 4K HDR (125) when returned includes 120.
		if cmp := CompareVideoQualityToTarget(126, 1920, 1080, 125, []int{126, 125, 120, 80}); cmp >= 0 {
			t.Fatalf("expected 1080p DoVi (126) < 4K HDR (125), got %d", cmp)
		}
		if cmp := CompareVideoQualityToTarget(126, 3840, 2160, 125, []int{126, 125, 120, 80}); cmp <= 0 {
			t.Fatalf("expected 4K DoVi (126) > 4K HDR (125), got %d", cmp)
		}

		// 6. TargetQnForVideo preserves exact known qn without widening 80 -> 116.
		if got := TargetQnForVideo(80, 1920, 1080); got != 80 {
			t.Fatalf("TargetQnForVideo(80, 1920, 1080) = %d, want 80", got)
		}
		if got := TargetQnForVideo(112, 1920, 1080); got != 112 {
			t.Fatalf("TargetQnForVideo(112, 1920, 1080) = %d, want 112", got)
		}
		if got := TargetQnForVideo(64, 1280, 720); got != 64 {
			t.Fatalf("TargetQnForVideo(64, 1280, 720) = %d, want 64", got)
		}
		if got := TargetQnForVideo(120, 3840, 2160); got != 120 {
			t.Fatalf("TargetQnForVideo(120, 3840, 2160) = %d, want 120", got)
		}
	})

	t.Run("non_standard_dimensions_not_falsely_downgraded", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			w, h int
		}{
			{"small_4_3_640x480", 640, 480},
			{"ultrawide_1920x600", 1920, 600},
		} {
			t.Run(tc.name, func(t *testing.T) {
				client, _, _ := newTestLoggedClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					_ = json.NewEncoder(w).Encode(map[string]any{
						"code": 0,
						"data": map[string]any{
							"accept_quality": []int{80, 64, 32},
							"dash": map[string]any{
								"duration": 60,
								"video": []map[string]any{
									{"id": 80, "codecid": 7, "codecs": "avc1", "width": tc.w, "height": tc.h, "bandwidth": 2000000, "baseUrl": "https://upos-sz-mirrorcos.bilivideo.com/v80.m4s"},
								},
							},
						},
					})
				}), -1)

				plan, err := client.PlayURL(context.Background(), "BV17x411w7KC", 1005, PlaySelectionOptions{
					TargetQn: TargetQnForSetting("best"),
				})
				if err != nil {
					t.Fatalf("PlayURL: %v", err)
				}
				if plan.Video.Quality != 80 {
					t.Fatalf("expected qn=80, got %+v", plan.Video)
				}
				if plan.Available.Downgraded || plan.Available.DowngradeHint != "" {
					t.Fatalf("expected Downgraded=false and empty DowngradeHint for %dx%d qn=80, got %+v", tc.w, tc.h, plan.Available)
				}
			})
		}
	})

	t.Run("preserve_video_ceiling_keeps_exact_local_tier", func(t *testing.T) {
		client, _, _ := newTestLoggedClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"accept_quality": []int{127, 126, 120, 116, 80, 64},
					"dash": map[string]any{
						"duration": 60,
						"video": []map[string]any{
							{"id": 126, "codecid": 12, "codecs": "dvh1", "width": 3840, "height": 2160, "bandwidth": 22000000, "baseUrl": "https://upos-sz-mirrorcos.bilivideo.com/v126.m4s"},
							{"id": 120, "codecid": 7, "codecs": "avc1", "width": 3840, "height": 2160, "bandwidth": 15000000, "baseUrl": "https://upos-sz-mirrorcos.bilivideo.com/v120.m4s"},
							{"id": 116, "codecid": 7, "codecs": "avc1", "width": 1920, "height": 1080, "bandwidth": 6000000, "baseUrl": "https://upos-sz-mirrorcos.bilivideo.com/v116.m4s"},
							{"id": 80, "codecid": 7, "codecs": "avc1", "width": 1920, "height": 1080, "bandwidth": 3000000, "baseUrl": "https://upos-sz-mirrorcos.bilivideo.com/v80.m4s"},
							{"id": 64, "codecid": 7, "codecs": "avc1", "width": 1280, "height": 720, "bandwidth": 1500000, "baseUrl": "https://upos-sz-mirrorcos.bilivideo.com/v64.m4s"},
						},
					},
				},
			})
		}), -1)

		// Preserve 4K SDR (120) without upgrading to 4K DoVi (126).
		plan120, err := client.PlayURL(context.Background(), "BV17x411w7KC", 1006, PlaySelectionOptions{
			TargetQn:             TargetQnForVideo(120, 3840, 2160),
			PreserveVideoCeiling: &VideoQualityCeiling{Quality: 120, Width: 3840, Height: 2160},
		})
		if err != nil {
			t.Fatalf("PlayURL(preserve 120): %v", err)
		}
		if plan120.Video.Quality != 120 || plan120.Available.Downgraded {
			t.Fatalf("expected qn=120 with Downgraded=false, got video=%+v avail=%+v", plan120.Video, plan120.Available)
		}

		// Preserve 1080P (80) without upgrading to 1080P60 (116).
		plan80, err := client.PlayURL(context.Background(), "BV17x411w7KC", 1006, PlaySelectionOptions{
			TargetQn:             TargetQnForVideo(80, 1920, 1080),
			PreserveVideoCeiling: &VideoQualityCeiling{Quality: 80, Width: 1920, Height: 1080},
		})
		if err != nil {
			t.Fatalf("PlayURL(preserve 80): %v", err)
		}
		if plan80.Video.Quality != 80 || plan80.Available.Downgraded {
			t.Fatalf("expected qn=80 with Downgraded=false, got video=%+v avail=%+v", plan80.Video, plan80.Available)
		}
	})
}

func TestPlayURLPreviewDurationGuard(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name        string
		mode        string
		timelength  int64
		dashDur     int
		durlLen     int
		expectedSec int
		wantReject  bool
	}{
		{"dash_60s_preview_of_600s_video", "dash", 60000, 60, 0, 600, true},
		{"dash_360s_vip_preview_of_1800s_video", "dash", 360000, 360, 0, 1800, true},
		{"dash_390s_boundary_preview", "dash", 390000, 390, 0, 1800, true},
		{"dash_391s_above_preview_cap", "dash", 391000, 391, 0, 1800, false},
		{"dash_duration_only_without_timelength", "dash", 0, 60, 0, 600, true},
		{"dash_short_video_60s_not_rejected", "dash", 20000, 20, 0, 60, false},
		{"dash_normal_video_not_rejected", "dash", 590000, 590, 0, 600, false},
		{"dash_half_duration_exact_not_rejected", "dash", 300000, 300, 0, 600, false},
		{"dash_no_expected_duration_not_rejected", "dash", 60000, 60, 0, 0, false},
		{"durl_60s_preview_of_600s_video", "durl", 60000, 0, 60000, 600, true},
		{"durl_length_fallback_preview", "durl", 0, 0, 60000, 600, true},
		{"durl_normal_video_not_rejected", "durl", 595000, 0, 595000, 600, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client, _, _ := newTestLoggedClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				data := map[string]any{
					"is_preview":     false,
					"timelength":     tc.timelength,
					"quality":        80,
					"accept_quality": []int{80},
				}
				if tc.mode == "dash" {
					data["dash"] = map[string]any{
						"duration": tc.dashDur,
						"video": []map[string]any{
							{"id": 80, "codecid": 7, "codecs": "avc1", "width": 1920, "height": 1080, "baseUrl": "https://upos-sz-mirrorcos.bilivideo.com/v80.m4s"},
						},
						"audio": []map[string]any{
							{"id": 30280, "codecs": "mp4a.40.2", "baseUrl": "https://upos-sz-mirrorcos.bilivideo.com/a192.m4s"},
						},
					}
				} else {
					data["durl"] = []map[string]any{
						{"order": 1, "length": tc.durlLen, "size": 1024, "url": "https://upos-sz-mirrorcos.bilivideo.com/v.mp4"},
					}
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": data})
			}), -1)

			plan, err := client.PlayURL(context.Background(), "BV17x411w7KC", 2001, PlaySelectionOptions{
				ExpectedDurationSec: tc.expectedSec,
			})
			if tc.wantReject {
				if !IsKind(err, ErrKindUnavailable) {
					t.Fatalf("expected ErrKindUnavailable for preview stream, got plan=%+v err=%v", plan, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error for non-preview case: %v", err)
			}
			if len(plan.Video.URLs) == 0 {
				t.Fatalf("expected playable video URLs, got %+v", plan)
			}
		})
	}
}

func TestPlayURLSupportFormatsDowngradeHint(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name           string
		acceptQuality  []int
		supportFormats []map[string]any
		returnedQn     int
		returnedW      int
		returnedH      int
		targetQn       int
		wantSubstrings []string
	}{
		{
			name:          "need_vip_bool",
			acceptQuality: []int{126, 120, 80},
			supportFormats: []map[string]any{
				{"quality": 126, "format": "hdflv2_dolby", "new_description": "杜比视界", "need_login": true, "need_vip": true},
				{"quality": 120, "format": "hdflv2_4k", "new_description": "4K 超清", "need_login": true, "need_vip": true},
				{"quality": 80, "format": "flv", "new_description": "1080P 高清", "need_login": true, "need_vip": false},
			},
			returnedQn:     80,
			returnedW:      1920,
			returnedH:      1080,
			targetQn:       127,
			wantSubstrings: []string{"杜比视界 (126)", "需要大会员"},
		},
		{
			name:          "need_vip_numeric_flexbool",
			acceptQuality: []int{120, 80},
			supportFormats: []map[string]any{
				{"quality": 120, "format": "hdflv2_4k", "new_description": "4K 超清", "need_login": 1, "need_vip": 1},
				{"quality": 80, "format": "flv", "new_description": "1080P 高清", "need_login": 1, "need_vip": 0},
			},
			returnedQn:     80,
			returnedW:      1920,
			returnedH:      1080,
			targetQn:       127,
			wantSubstrings: []string{"4K 超清 (120)", "需要大会员"},
		},
		{
			name:          "need_login_only",
			acceptQuality: []int{80, 64},
			supportFormats: []map[string]any{
				{"quality": 80, "format": "flv", "new_description": "1080P 高清", "need_login": true, "need_vip": false},
				{"quality": 64, "format": "flv720", "new_description": "720P 高清", "need_login": false, "need_vip": false},
			},
			returnedQn:     64,
			returnedW:      1280,
			returnedH:      720,
			targetQn:       127,
			wantSubstrings: []string{"1080P 高清 (80)", "需要登录"},
		},
		{
			name:          "unavailable_without_vip_or_login_flag",
			acceptQuality: []int{120, 80},
			supportFormats: []map[string]any{
				{"quality": 120, "format": "hdflv2_4k", "new_description": "4K 超清", "need_login": false, "need_vip": false},
				{"quality": 80, "format": "flv", "new_description": "1080P 高清", "need_login": false, "need_vip": false},
			},
			returnedQn:     80,
			returnedW:      1920,
			returnedH:      1080,
			targetQn:       127,
			wantSubstrings: []string{"4K 超清 (120)", "当前账号暂不可获取"},
		},
		{
			name:          "1080p_dovi_need_vip_under_1080_cap",
			acceptQuality: []int{126, 116, 80},
			supportFormats: []map[string]any{
				{"quality": 126, "format": "hdflv2_dolby", "new_description": "杜比视界", "need_login": true, "need_vip": true},
				{"quality": 116, "format": "hdflv2", "new_description": "1080P 60帧", "need_login": true, "need_vip": true},
				{"quality": 80, "format": "flv", "new_description": "1080P 高清", "need_login": true, "need_vip": false},
			},
			returnedQn:     116,
			returnedW:      1920,
			returnedH:      1080,
			targetQn:       TargetQnForSetting("1080"),
			wantSubstrings: []string{"杜比视界 (126)", "需要大会员"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client, _, _ := newTestLoggedClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0,
					"data": map[string]any{
						"accept_quality":  tc.acceptQuality,
						"support_formats": tc.supportFormats,
						"dash": map[string]any{
							"duration": 100,
							"video": []map[string]any{
								{"id": tc.returnedQn, "codecid": 7, "codecs": "avc1", "width": tc.returnedW, "height": tc.returnedH, "baseUrl": "https://upos-sz-mirrorcos.bilivideo.com/v.m4s"},
							},
						},
					},
				})
			}), -1)

			plan, err := client.PlayURL(context.Background(), "BV17x411w7KC", 3001, PlaySelectionOptions{
				TargetQn: tc.targetQn,
			})
			if err != nil {
				t.Fatalf("PlayURL: %v", err)
			}
			if !plan.Available.Downgraded {
				t.Fatalf("expected Downgraded=true, got %+v", plan.Available)
			}
			for _, sub := range tc.wantSubstrings {
				if !strings.Contains(plan.Available.DowngradeHint, sub) {
					t.Fatalf("DowngradeHint = %q, want substring %q", plan.Available.DowngradeHint, sub)
				}
			}
		})
	}
}

func TestDanmakuXMLOptionalPIDAndWBI352Fallback(t *testing.T) {
	t.Parallel()
	t.Run("pid_passed_and_minus_352_falls_back_to_wbi_for_all_remaining_segments", func(t *testing.T) {
		var unsignedCalls atomic.Int32
		var wbiCalls atomic.Int32
		var breakerReports atomic.Int32

		mux := http.NewServeMux()
		mux.HandleFunc("/x/web-interface/nav", func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"isLogin": true,
					"mid":     10001,
					"wbi_img": map[string]any{
						"img_url": "https://i0.hdslb.com/bfs/wbi/7cd084941338484aae1ad9425b84077c.png",
						"sub_url": "https://i0.hdslb.com/bfs/wbi/4932caff0ff746eab6f01bf08b70ac45.png",
					},
				},
			})
		})
		mux.HandleFunc("/x/v2/dm/web/seg.so", func(w http.ResponseWriter, r *http.Request) {
			unsignedCalls.Add(1)
			if r.URL.Query().Get("pid") != "170001" {
				t.Errorf("unsigned seg.so pid = %q, want 170001", r.URL.Query().Get("pid"))
			}
			_, _ = w.Write([]byte(`{"code":-352,"message":"风控校验失败"}`))
		})
		mux.HandleFunc("/x/v2/dm/wbi/web/seg.so", func(w http.ResponseWriter, r *http.Request) {
			wbiCalls.Add(1)
			q := r.URL.Query()
			if q.Get("pid") != "170001" {
				t.Errorf("wbi seg.so pid = %q, want 170001", q.Get("pid"))
			}
			if q.Get("web_location") != "1315873" {
				t.Errorf("wbi seg.so web_location = %q, want 1315873", q.Get("web_location"))
			}
			if q.Get("w_rid") == "" || q.Get("wts") == "" {
				t.Errorf("wbi seg.so missing signature params: %s", r.URL.RawQuery)
			}
			if r.Header.Get("Referer") != "https://www.bilibili.com/video/BV17x411w7KC/" {
				t.Errorf("wbi seg.so Referer = %q", r.Header.Get("Referer"))
			}
			switch q.Get("segment_index") {
			case "1":
				_, _ = w.Write(EncodeDmSegMobileReply([]DanmakuElem{
					{ID: 1, IDStr: "1", Progress: 2000, Content: "seg1-wbi"},
				}))
			case "2":
				_, _ = w.Write(EncodeDmSegMobileReply([]DanmakuElem{
					{ID: 2, IDStr: "2", Progress: 380000, Content: "seg2-wbi"},
				}))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})

		client, _, _ := newTestLoggedClient(t, mux, -1)
		client.SetAutomaticRequestHandlers(nil, func(string) { breakerReports.Add(1) })

		ctx := site.WithAutomaticRequests(context.Background(), "auto-cache")
		rawXML, err := client.DanmakuXMLWithOptions(ctx, 9001, 400, DanmakuOptions{
			BVID: "BV17x411w7KC",
			AID:  170001,
		})
		if err != nil {
			t.Fatalf("DanmakuXMLWithOptions: %v", err)
		}
		if unsignedCalls.Load() != 1 {
			t.Fatalf("expected unsigned endpoint called once before switching to WBI, got %d", unsignedCalls.Load())
		}
		if wbiCalls.Load() != 2 {
			t.Fatalf("expected WBI endpoint called twice (seg 1 + seg 2), got %d", wbiCalls.Load())
		}
		if breakerReports.Load() != 0 {
			t.Fatalf("expected 0 automatic breaker reports on recovered -352 fallback, got %d", breakerReports.Load())
		}
		if bytes.Count(rawXML, []byte("<d p=")) != 2 || !strings.Contains(string(rawXML), "seg1-wbi") || !strings.Contains(string(rawXML), "seg2-wbi") {
			t.Fatalf("unexpected XML output:\n%s", string(rawXML))
		}
	})

	t.Run("wbi_stale_key_refreshes_once_on_minus_352", func(t *testing.T) {
		var navCalls atomic.Int32
		var wbiCalls atomic.Int32

		mux := http.NewServeMux()
		mux.HandleFunc("/x/web-interface/nav", func(w http.ResponseWriter, r *http.Request) {
			navCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"isLogin": true,
					"mid":     10001,
					"wbi_img": map[string]any{
						"img_url": "https://i0.hdslb.com/bfs/wbi/7cd084941338484aae1ad9425b84077c.png",
						"sub_url": "https://i0.hdslb.com/bfs/wbi/4932caff0ff746eab6f01bf08b70ac45.png",
					},
				},
			})
		})
		mux.HandleFunc("/x/v2/dm/web/seg.so", func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"code":-352,"message":"风控校验失败"}`))
		})
		mux.HandleFunc("/x/v2/dm/wbi/web/seg.so", func(w http.ResponseWriter, r *http.Request) {
			if wbiCalls.Add(1) == 1 {
				_, _ = w.Write([]byte(`{"code":-352,"message":"风控校验失败"}`))
				return
			}
			_, _ = w.Write(EncodeDmSegMobileReply([]DanmakuElem{
				{ID: 9, IDStr: "9", Progress: 1500, Content: "refreshed-wbi"},
			}))
		})

		client, _, _ := newTestLoggedClient(t, mux, -1)
		rawXML, err := client.DanmakuXMLWithOptions(context.Background(), 9002, 120, DanmakuOptions{BVID: "BV17x411w7KC"})
		if err != nil {
			t.Fatalf("DanmakuXMLWithOptions stale WBI retry: %v", err)
		}
		if navCalls.Load() != 1 || wbiCalls.Load() != 2 {
			t.Fatalf("expected 1 nav refresh + 2 wbi calls, got nav=%d wbi=%d", navCalls.Load(), wbiCalls.Load())
		}
		if !strings.Contains(string(rawXML), "refreshed-wbi") {
			t.Fatalf("unexpected XML:\n%s", string(rawXML))
		}
	})

	t.Run("minus_352_with_v_voucher_never_retries_wbi", func(t *testing.T) {
		var wbiCalls atomic.Int32
		var breakerReports atomic.Int32

		mux := http.NewServeMux()
		mux.HandleFunc("/x/v2/dm/web/seg.so", func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"code":-352,"message":"风控校验失败","data":{"v_voucher":"voucher_synth_1"}}`))
		})
		mux.HandleFunc("/x/v2/dm/wbi/web/seg.so", func(w http.ResponseWriter, r *http.Request) {
			wbiCalls.Add(1)
			t.Error("must NOT retry WBI when v_voucher challenge is returned")
		})

		client, _, _ := newTestLoggedClient(t, mux, -1)
		client.SetAutomaticRequestHandlers(nil, func(string) { breakerReports.Add(1) })
		ctx := site.WithAutomaticRequests(context.Background(), "auto-cache")
		if _, err := client.DanmakuXML(ctx, 9003, 120, "BV17x411w7KC"); !IsKind(err, ErrKindRiskControl) {
			t.Fatalf("expected ErrKindRiskControl on v_voucher, got %v", err)
		}
		if wbiCalls.Load() != 0 {
			t.Fatalf("expected 0 WBI retries on v_voucher, got %d", wbiCalls.Load())
		}
		if breakerReports.Load() != 1 {
			t.Fatalf("expected 1 automatic breaker report on v_voucher, got %d", breakerReports.Load())
		}
	})

	t.Run("nav_minus_352_stops_immediately_without_retry_or_double_breaker", func(t *testing.T) {
		var navCalls atomic.Int32
		var wbiCalls atomic.Int32
		var breakerReports atomic.Int32

		mux := http.NewServeMux()
		mux.HandleFunc("/x/v2/dm/web/seg.so", func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"code":-352,"message":"风控校验失败"}`))
		})
		mux.HandleFunc("/x/web-interface/nav", func(w http.ResponseWriter, r *http.Request) {
			navCalls.Add(1)
			_, _ = w.Write([]byte(`{"code":-352,"message":"风控校验失败"}`))
		})
		mux.HandleFunc("/x/v2/dm/wbi/web/seg.so", func(w http.ResponseWriter, r *http.Request) {
			wbiCalls.Add(1)
			t.Error("must NOT call WBI seg.so when nav fails")
		})

		client, _, _ := newTestLoggedClient(t, mux, -1)
		client.ClearCaches()
		client.SetAutomaticRequestHandlers(nil, func(string) { breakerReports.Add(1) })
		ctx := site.WithAutomaticRequests(context.Background(), "auto-cache")
		if _, err := client.DanmakuXMLWithOptions(ctx, 9004, 120, DanmakuOptions{BVID: "BV17x411w7KC", AID: 170004}); !IsKind(err, ErrKindRiskControl) {
			t.Fatalf("expected ErrKindRiskControl on nav -352, got %v", err)
		}
		if navCalls.Load() != 1 {
			t.Fatalf("expected 1 nav call without retry, got %d", navCalls.Load())
		}
		if wbiCalls.Load() != 0 {
			t.Fatalf("expected 0 WBI calls when nav fails, got %d", wbiCalls.Load())
		}
		if breakerReports.Load() != 1 {
			t.Fatalf("expected 1 automatic breaker report (no double reporting), got %d", breakerReports.Load())
		}
	})

	t.Run("cold_cache_wbi_minus_352_does_not_refresh_nav_twice", func(t *testing.T) {
		var navCalls atomic.Int32
		var wbiCalls atomic.Int32
		var breakerReports atomic.Int32

		mux := http.NewServeMux()
		mux.HandleFunc("/x/v2/dm/web/seg.so", func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"code":-352,"message":"风控校验失败"}`))
		})
		mux.HandleFunc("/x/web-interface/nav", func(w http.ResponseWriter, r *http.Request) {
			navCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"isLogin": true,
					"mid":     10001,
					"wbi_img": map[string]any{
						"img_url": "https://i0.hdslb.com/bfs/wbi/7cd084941338484aae1ad9425b84077c.png",
						"sub_url": "https://i0.hdslb.com/bfs/wbi/4932caff0ff746eab6f01bf08b70ac45.png",
					},
				},
			})
		})
		mux.HandleFunc("/x/v2/dm/wbi/web/seg.so", func(w http.ResponseWriter, r *http.Request) {
			wbiCalls.Add(1)
			_, _ = w.Write([]byte(`{"code":-352,"message":"风控校验失败"}`))
		})

		client, _, _ := newTestLoggedClient(t, mux, -1)
		client.ClearCaches()
		client.SetAutomaticRequestHandlers(nil, func(string) { breakerReports.Add(1) })
		ctx := site.WithAutomaticRequests(context.Background(), "auto-cache")
		if _, err := client.DanmakuXMLWithOptions(ctx, 9005, 120, DanmakuOptions{BVID: "BV17x411w7KC"}); !IsKind(err, ErrKindRiskControl) {
			t.Fatalf("expected ErrKindRiskControl on cold-cache wbi -352, got %v", err)
		}
		if navCalls.Load() != 1 || wbiCalls.Load() != 1 {
			t.Fatalf("expected 1 nav + 1 wbi call on cold cache -352, got nav=%d wbi=%d", navCalls.Load(), wbiCalls.Load())
		}
		if breakerReports.Load() != 1 {
			t.Fatalf("expected 1 automatic breaker report, got %d", breakerReports.Load())
		}
	})

	t.Run("unsigned_http_412_never_retries_wbi", func(t *testing.T) {
		var wbiCalls atomic.Int32
		var breakerReports atomic.Int32

		mux := http.NewServeMux()
		mux.HandleFunc("/x/v2/dm/web/seg.so", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusPreconditionFailed)
		})
		mux.HandleFunc("/x/v2/dm/wbi/web/seg.so", func(w http.ResponseWriter, r *http.Request) {
			wbiCalls.Add(1)
			t.Error("must NOT retry WBI on HTTP 412")
		})

		client, _, _ := newTestLoggedClient(t, mux, -1)
		client.SetAutomaticRequestHandlers(nil, func(string) { breakerReports.Add(1) })
		ctx := site.WithAutomaticRequests(context.Background(), "auto-cache")
		if _, err := client.DanmakuXMLWithOptions(ctx, 9006, 120, DanmakuOptions{BVID: "BV17x411w7KC"}); !IsKind(err, ErrKindRiskControl) {
			t.Fatalf("expected ErrKindRiskControl on HTTP 412, got %v", err)
		}
		if wbiCalls.Load() != 0 {
			t.Fatalf("expected 0 WBI calls on HTTP 412, got %d", wbiCalls.Load())
		}
		if breakerReports.Load() != 1 {
			t.Fatalf("expected 1 automatic breaker report on HTTP 412, got %d", breakerReports.Load())
		}
	})

	t.Run("warm_cache_wbi_352_refresh_nav_412_reports_breaker_once", func(t *testing.T) {
		var navCalls atomic.Int32
		var wbiCalls atomic.Int32
		var breakerReports atomic.Int32

		mux := http.NewServeMux()
		mux.HandleFunc("/x/v2/dm/web/seg.so", func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"code":-352,"message":"风控校验失败"}`))
		})
		mux.HandleFunc("/x/v2/dm/wbi/web/seg.so", func(w http.ResponseWriter, r *http.Request) {
			wbiCalls.Add(1)
			_, _ = w.Write([]byte(`{"code":-352,"message":"风控校验失败"}`))
		})
		mux.HandleFunc("/x/web-interface/nav", func(w http.ResponseWriter, r *http.Request) {
			navCalls.Add(1)
			w.WriteHeader(http.StatusPreconditionFailed)
		})

		client, _, _ := newTestLoggedClient(t, mux, -1)
		client.SetAutomaticRequestHandlers(nil, func(string) { breakerReports.Add(1) })
		ctx := site.WithAutomaticRequests(context.Background(), "auto-cache")
		if _, err := client.DanmakuXMLWithOptions(ctx, 9007, 120, DanmakuOptions{BVID: "BV17x411w7KC"}); !IsKind(err, ErrKindRiskControl) {
			t.Fatalf("expected ErrKindRiskControl when refresh nav returns 412, got %v", err)
		}
		if navCalls.Load() != 1 || wbiCalls.Load() != 1 {
			t.Fatalf("expected 1 wbi + 1 refresh nav, got nav=%d wbi=%d", navCalls.Load(), wbiCalls.Load())
		}
		if breakerReports.Load() != 1 {
			t.Fatalf("expected 1 automatic breaker report (no double reporting), got %d", breakerReports.Load())
		}
	})
}
