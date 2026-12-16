package service

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/site/bilibili"
)

func TestProbeBilibiliCachedVideoDoesNotStampQualityRecheckedOnDowngradeOrForbidden(t *testing.T) {
	t.Parallel()
	nowStart := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	pubTs := nowStart.Add(-10 * 24 * time.Hour)
	earlyProbed := pubTs.Add(2 * time.Hour).Format(time.RFC3339)
	lateProbed := pubTs.Add(80 * time.Hour).Format(time.RFC3339)
	clock := newFakeQueueClock(nowStart)

	biliSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/x/web-interface/nav":
			_, _ = fmt.Fprint(w, `{"code":0,"data":{"isLogin":true,"mid":31415,"uname":"合成测试","wbi_img":{"img_url":"https://i0.hdslb.com/bfs/wbi/7cd084941338484aae1ad9425b84077c.png","sub_url":"https://i0.hdslb.com/bfs/wbi/4932caff0ff746eab6f01bf08b70ac45.png"}}}`)
		case "/x/web-interface/wbi/view", "/x/web-interface/view":
			switch bvid := r.URL.Query().Get("bvid"); bvid {
			case "BV1q3downg001", "BV1q3downg006":
				cid := int64(3140101)
				if bvid == "BV1q3downg006" {
					cid = 3140601
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0,
					"data": map[string]any{
						"bvid": bvid, "aid": cid / 100, "title": "降级视频", "desc": "简介",
						"pubdate": pubTs.Unix(), "duration": 10,
						"owner": map[string]any{"mid": 31415, "name": "UP314"},
						"pages": []map[string]any{{"cid": cid, "page": 1, "part": "P1", "duration": 10}},
					},
				})
			case "BV1q3forb0002":
				_, _ = fmt.Fprint(w, `{"code":-403,"message":"访问权限不足"}`)
			case "BV1q3pforb003":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0,
					"data": map[string]any{
						"bvid": bvid, "aid": 31403, "title": "播放受限视频", "desc": "简介",
						"pubdate": pubTs.Unix(), "duration": 10,
						"owner": map[string]any{"mid": 31415, "name": "UP314"},
						"pages": []map[string]any{{"cid": 3140301, "page": 1, "part": "P1", "duration": 10}},
					},
				})
			case "BV1q3upow0004":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0,
					"data": map[string]any{
						"bvid": bvid, "aid": 31404, "title": "充电专属未解锁", "desc": "简介",
						"pubdate": pubTs.Unix(), "duration": 10,
						"is_upower_exclusive": true, "is_upower_play": false, "is_upower_preview": true,
						"owner": map[string]any{"mid": 31415, "name": "UP314"},
						"pages": []map[string]any{{"cid": 3140401, "page": 1, "part": "P1", "duration": 10}},
					},
				})
			case "BV1q3gone0005":
				_, _ = fmt.Fprint(w, `{"code":-404,"message":"啥都木有"}`)
			default:
				http.NotFound(w, r)
			}
		case "/x/player/wbi/playurl":
			cid, _ := strconv.ParseInt(r.URL.Query().Get("cid"), 10, 64)
			switch cid {
			case 3140101, 3140601:
				// Expired VIP: remote only returns 1080P (80) for a locally cached 4K (120) video.
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0,
					"data": map[string]any{
						"accept_quality": []int{120, 116, 80},
						"dash": map[string]any{
							"duration": 10,
							"video":    []map[string]any{{"id": 80, "codecid": 7, "codecs": "avc1", "width": 1920, "height": 1080, "bandwidth": 3000000, "baseUrl": "https://upos-sz-mirrorcos.bilivideo.com/v80.m4s"}},
							"audio":    []map[string]any{{"id": 30280, "codecs": "mp4a.40.2", "bandwidth": 192000, "baseUrl": "https://upos-sz-mirrorcos.bilivideo.com/a192.m4s"}},
						},
					},
				})
			case 3140301:
				_, _ = fmt.Fprint(w, `{"code":-403,"message":"访问权限不足"}`)
			default:
				http.NotFound(w, r)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer biliSrv.Close()

	loc := testLocations(t)
	b, err := NewBackend(Options{
		Locations:        loc,
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
		CacheQueueClock:  clock,
		CacheQueueRand:   func(int) int { return 0 },
		BilibiliOpts: bilibili.ClientOptions{
			Endpoints: bilibili.Endpoints{
				APIBase: biliSrv.URL, PassportBase: biliSrv.URL, WWWBase: biliSrv.URL,
				SpaceBase: biliSrv.URL, DynamicBase: biliSrv.URL, LiveAPIBase: biliSrv.URL, LiveWebBase: biliSrv.URL,
			},
			PacingInterval: -1,
			AllowLocalhost: true,
			NowFunc:        clock.Now,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = b.Close() }()

	ctx := context.Background()
	if _, err := b.ImportCookie(ctx, "SESSDATA=synth_q3; bili_jct=csrf_q3; DedeUserID=31415", ""); err != nil {
		t.Fatal(err)
	}

	seedVideo := func(bvid string, cid int64, qn, w, h int, probedAt string) library.ItemMetadata {
		itemDir := filepath.Join(b.lib.CacheDir(), "bilibili", "31415", "videos", bvid)
		if err := os.MkdirAll(itemDir, 0o700); err != nil {
			t.Fatal(err)
		}
		v1Body := []byte("SYNTH_V1_" + bvid)
		if err := os.WriteFile(filepath.Join(itemDir, "P01.mp4"), v1Body, 0o600); err != nil {
			t.Fatal(err)
		}
		meta := library.ItemMetadata{
			Version:  1,
			Site:     "bilibili",
			Kind:     "video",
			ID:       bvid,
			RawID:    bvid,
			ItemKey:  "bilibili:video:" + bvid,
			Status:   "complete",
			URL:      "https://www.bilibili.com/video/" + bvid,
			Title:    "视频 " + bvid,
			PubTs:    pubTs.Unix(),
			Duration: 10,
			Author:   library.ItemAuthor{Mid: 31415, Name: "UP314"},
			Media:    []library.MediaFile{{Role: "video", Path: "P01.mp4", Bytes: int64(len(v1Body))}},
			Parts: []library.VideoPartRecord{{
				CID: cid, Page: 1, Title: "P1", Duration: 10, File: "P01.mp4",
				Video: library.PartVideoInfo{Quality: qn, Width: w, Height: h},
				Audio: library.PartAudioInfo{Quality: 30280},
				Available: library.PartAvailableInfo{
					BestVideo:     qn,
					Returned:      []int{qn},
					AcceptQuality: []int{127, 120, 116, 80},
					ProbedAt:      probedAt,
				},
			}},
		}
		saved, err := b.lib.SaveItem(itemDir, meta)
		if err != nil {
			t.Fatal(err)
		}
		return saved
	}

	cases := []struct {
		name               string
		bvid               string
		cid                int64
		qn, w, h           int
		probedAt           string
		origin             string
		wantProbeRejected  bool
		wantQualityStamped bool
	}{
		{
			name:               "downgraded_remote_delayed_recheck_keeps_quality_recheck_open",
			bvid:               "BV1q3downg001",
			cid:                3140101,
			qn:                 120,
			w:                  3840,
			h:                  2160,
			probedAt:           earlyProbed,
			origin:             "delayed_recheck",
			wantProbeRejected:  false,
			wantQualityStamped: false,
		},
		{
			name:               "downgraded_remote_full_cache_due_keeps_quality_recheck_open",
			bvid:               "BV1q3downg006",
			cid:                3140601,
			qn:                 120,
			w:                  3840,
			h:                  2160,
			probedAt:           lateProbed,
			origin:             "full_cache",
			wantProbeRejected:  false,
			wantQualityStamped: false,
		},
		{
			name:               "view_forbidden_keeps_quality_recheck_open",
			bvid:               "BV1q3forb0002",
			cid:                3140201,
			qn:                 80,
			w:                  1920,
			h:                  1080,
			probedAt:           earlyProbed,
			origin:             "delayed_recheck",
			wantProbeRejected:  true,
			wantQualityStamped: false,
		},
		{
			name:               "playurl_forbidden_keeps_quality_recheck_open",
			bvid:               "BV1q3pforb003",
			cid:                3140301,
			qn:                 80,
			w:                  1920,
			h:                  1080,
			probedAt:           earlyProbed,
			origin:             "stock_recheck",
			wantProbeRejected:  true,
			wantQualityStamped: false,
		},
		{
			name:               "upower_locked_keeps_quality_recheck_open",
			bvid:               "BV1q3upow0004",
			cid:                3140401,
			qn:                 80,
			w:                  1920,
			h:                  1080,
			probedAt:           earlyProbed,
			origin:             "delayed_recheck",
			wantProbeRejected:  false,
			wantQualityStamped: false,
		},
		{
			name:               "deleted_404_still_stamps_quality_rechecked_at",
			bvid:               "BV1q3gone0005",
			cid:                3140501,
			qn:                 80,
			w:                  1920,
			h:                  1080,
			probedAt:           earlyProbed,
			origin:             "delayed_recheck",
			wantProbeRejected:  false,
			wantQualityStamped: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			meta := seedVideo(tc.bvid, tc.cid, tc.qn, tc.w, tc.h, tc.probedAt)
			enq, err := b.probeBilibiliCachedVideo(ctx, bilibili.UserVideoItem{BVID: tc.bvid}, meta, tc.origin, 31415)
			if err != nil {
				t.Fatalf("probeBilibiliCachedVideo(%s): %v", tc.bvid, err)
			}
			if !enq.probedNoTask || len(enq.taskIDs) != 0 {
				t.Fatalf("probeBilibiliCachedVideo(%s) = %+v, want probedNoTask=true with 0 tasks", tc.bvid, enq)
			}
			if enq.probeRejected != tc.wantProbeRejected {
				t.Fatalf("probeBilibiliCachedVideo(%s).probeRejected = %v, want %v", tc.bvid, enq.probeRejected, tc.wantProbeRejected)
			}
			got, ok, err := b.GetLibraryItem(meta.ItemKey)
			if err != nil || !ok {
				t.Fatalf("GetLibraryItem(%s) = (%v, %v)", meta.ItemKey, ok, err)
			}
			if got.RecheckedAt == "" {
				t.Fatalf("%s must arm Gate C RecheckedAt cooldown", tc.bvid)
			}
			if got.Parts[0].Available.ProbedAt != tc.probedAt {
				t.Fatalf("%s must not overwrite ProbedAt=%q, got %q", tc.bvid, tc.probedAt, got.Parts[0].Available.ProbedAt)
			}
			if tc.wantQualityStamped {
				if got.QualityRecheckedAt == "" {
					t.Fatalf("%s expected QualityRecheckedAt to be stamped on permanent unavailability", tc.bvid)
				}
			} else if got.QualityRecheckedAt != "" {
				t.Fatalf("%s must NOT permanently stamp QualityRecheckedAt=%q on transient downgrade/forbidden/upower", tc.bvid, got.QualityRecheckedAt)
			}
			raw, rErr := os.ReadFile(filepath.Join(got.ItemDir, "P01.mp4"))
			if rErr != nil || string(raw) != "SYNTH_V1_"+tc.bvid {
				t.Fatalf("%s local V1 P01.mp4 altered: err=%v body=%q", tc.bvid, rErr, string(raw))
			}
		})
	}
}
