package live

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chialecode/trace/internal/download"
	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/settings"
	"github.com/chialecode/trace/internal/site"
)

func assertProgressiveMP4(t *testing.T, path string) {
	t.Helper()
	summary, err := download.InspectMP4File(path)
	if err != nil || !summary.MoovBeforeMdat {
		t.Fatalf("expected valid progressive MP4 with moov before mdat at %s: summary=%+v err=%v", path, summary, err)
	}
}

func TestShouldUseLiveStagingDecisionMatrix(t *testing.T) {
	t.Parallel()

	ssdVol := VolumeStorageInfo{
		VolumeID:          "vol:ssd-c",
		DriveType:         DriveTypeFixed,
		SeekPenaltyKnown:  true,
		IncursSeekPenalty: false,
		BusTypeKnown:      true,
		BusType:           BusTypeNvme,
	}
	hddVol := VolumeStorageInfo{
		VolumeID:          "vol:hdd-d",
		DriveType:         DriveTypeFixed,
		SeekPenaltyKnown:  true,
		IncursSeekPenalty: true,
	}
	nvmeOtherVol := VolumeStorageInfo{
		VolumeID:          "vol:ssd-e",
		DriveType:         DriveTypeFixed,
		SeekPenaltyKnown:  true,
		IncursSeekPenalty: false,
		BusTypeKnown:      true,
		BusType:           BusTypeNvme,
	}
	usbNVMeUASP := VolumeStorageInfo{
		VolumeID:          "vol:usb-nvme",
		DriveType:         DriveTypeFixed,
		SeekPenaltyKnown:  true,
		IncursSeekPenalty: false,
		BusTypeKnown:      true,
		BusType:           BusTypeUsb,
	}
	remoteVol := VolumeStorageInfo{
		VolumeID:  "remote://nas/share",
		DriveType: DriveTypeRemote,
	}
	unknownVol := VolumeStorageInfo{
		VolumeID: "vol:unknown",
	}

	const minEnter uint64 = 10 << 30
	const plentyFree uint64 = 20 << 30
	const lowFree uint64 = 9 << 30

	cases := []struct {
		name       string
		mode       string
		staging    VolumeStorageInfo
		target     VolumeStorageInfo
		freeBytes  uint64
		wantUse    bool
		wantReason string
	}{
		{"mode_off", settings.LiveStagingOff, ssdVol, hddVol, plentyFree, false, "mode_off"},
		{"auto_same_volume", settings.LiveStagingAuto, ssdVol, ssdVol, plentyFree, false, "same_volume"},
		{"on_same_volume", settings.LiveStagingOn, ssdVol, ssdVol, plentyFree, false, "same_volume"},
		{"auto_staging_not_ssd_hdd", settings.LiveStagingAuto, hddVol, nvmeOtherVol, plentyFree, false, "staging_not_ssd"},
		{"auto_staging_not_ssd_unknown", settings.LiveStagingAuto, unknownVol, hddVol, plentyFree, false, "staging_not_ssd"},
		{"auto_hdd_enabled", settings.LiveStagingAuto, ssdVol, hddVol, plentyFree, true, "auto_hdd"},
		{"empty_mode_defaults_auto", "", ssdVol, hddVol, plentyFree, true, "auto_hdd"},
		{"auto_usb_sata_bridge", settings.LiveStagingAuto, ssdVol, VolumeStorageInfo{VolumeID: "vol:usb-hdd", BusTypeKnown: true, BusType: BusTypeUsb}, plentyFree, true, "auto_usb_bridge"},
		{"auto_sd_bridge", settings.LiveStagingAuto, ssdVol, VolumeStorageInfo{VolumeID: "vol:sd", BusTypeKnown: true, BusType: BusTypeSd}, plentyFree, true, "auto_usb_bridge"},
		{"auto_mmc_bridge", settings.LiveStagingAuto, ssdVol, VolumeStorageInfo{VolumeID: "vol:mmc", BusTypeKnown: true, BusType: BusTypeMmc}, plentyFree, true, "auto_usb_bridge"},
		{"auto_1394_bridge", settings.LiveStagingAuto, ssdVol, VolumeStorageInfo{VolumeID: "vol:1394", BusTypeKnown: true, BusType: BusType1394}, plentyFree, true, "auto_usb_bridge"},
		{"auto_usb_nvme_uasp_disabled", settings.LiveStagingAuto, ssdVol, usbNVMeUASP, plentyFree, false, "auto_target_fast"},
		{"auto_other_nvme_disabled", settings.LiveStagingAuto, ssdVol, nvmeOtherVol, plentyFree, false, "auto_target_fast"},
		{"auto_remote_enabled", settings.LiveStagingAuto, ssdVol, remoteVol, plentyFree, true, "auto_remote"},
		{"auto_low_space_fallback", settings.LiveStagingAuto, ssdVol, hddVol, lowFree, false, "staging_low_space"},
		{"on_low_space_fallback", settings.LiveStagingOn, ssdVol, hddVol, lowFree, false, "staging_low_space"},
		{"on_cross_volume_enabled", settings.LiveStagingOn, unknownVol, nvmeOtherVol, plentyFree, true, "mode_on"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotUse, gotReason := shouldUseLiveStaging(tc.mode, tc.staging, tc.target, tc.freeBytes, minEnter)
			if gotUse != tc.wantUse || gotReason != tc.wantReason {
				t.Fatalf("shouldUseLiveStaging(%q) = (%v, %q), want (%v, %q)", tc.mode, gotUse, gotReason, tc.wantUse, tc.wantReason)
			}
		})
	}
}

func makeCrossVolumeProbe(stagingRoot, cacheDir string, targetInfo VolumeStorageInfo) func(string) VolumeStorageInfo {
	cleanStaging := cleanLiveDirKey(stagingRoot)
	cleanCache := cleanLiveDirKey(cacheDir)
	return func(dir string) VolumeStorageInfo {
		k := cleanLiveDirKey(dir)
		if cleanStaging != "" && (k == cleanStaging || strings.HasPrefix(k, cleanStaging+string(filepath.Separator))) {
			return VolumeStorageInfo{
				VolumeID:          "vol:ssd-staging",
				DriveType:         DriveTypeFixed,
				SeekPenaltyKnown:  true,
				IncursSeekPenalty: false,
				BusTypeKnown:      true,
				BusType:           BusTypeNvme,
			}
		}
		if cleanCache != "" && (k == cleanCache || strings.HasPrefix(k, cleanCache+string(filepath.Separator))) {
			return targetInfo
		}
		return VolumeStorageInfo{
			VolumeID:          "vol:other",
			DriveType:         DriveTypeFixed,
			SeekPenaltyKnown:  true,
			IncursSeekPenalty: false,
		}
	}
}

func TestLiveStagingCrossVolumeZeroDoubleWriteAndNoPathLeak(t *testing.T) {
	t.Parallel()

	t.Run("HLS", func(t *testing.T) {
		initBytes, frags := buildNumberedHLSFragments(t, 1, 2)
		var srvURL string
		var sawStagedDuringRecord atomic.Bool
		var sawItemPartDuringRecord atomic.Bool
		var stagingRoot string
		var cacheDirRef string

		mux := http.NewServeMux()
		var statusCalls atomic.Int32
		mux.HandleFunc("/room/v1/Room/room_init", func(w http.ResponseWriter, _ *http.Request) {
			st := 1
			if statusCalls.Add(1) >= 2 {
				st = 0
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "data": map[string]any{"room_id": 6001, "uid": 16001, "live_status": st, "live_time": 1794024000},
			})
		})
		mux.HandleFunc("/room/v1/Room/get_status_info_by_uids", func(w http.ResponseWriter, _ *http.Request) {
			st := 1
			if statusCalls.Load() >= 2 {
				st = 0
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"16001": map[string]any{"uid": 16001, "room_id": 6001, "title": "Staging HLS Test", "uname": "StageHostHLS", "live_status": st, "live_time": 1794024000},
				},
			})
		})
		mux.HandleFunc("/xlive/web-room/v2/index/getRoomPlayInfo", func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"room_id": 6001, "uid": 16001, "live_status": 1,
					"playurl_info": map[string]any{"playurl": map[string]any{"stream": []map[string]any{{
						"protocol_name": "http_hls",
						"format": []map[string]any{{
							"format_name": "fmp4",
							"codec": []map[string]any{{
								"codec_name": "avc", "current_qn": 10000, "base_url": "/hls/live.m3u8",
								"url_info": []map[string]string{{"host": srvURL, "extra": ""}},
							}},
						}},
					}}}},
				},
			})
		})
		var pollCalls atomic.Int32
		mux.HandleFunc("/hls/live.m3u8", func(w http.ResponseWriter, _ *http.Request) {
			n := pollCalls.Add(1)
			if n >= 2 {
				// While recording is active on seg 1/2, verify .part is ONLY in stagingRoot and NEVER in itemDir!
				if found, _ := filepath.Glob(filepath.Join(cacheDirRef, "*", "*", "lives", "*", "part-001.mp4.part")); len(found) > 0 {
					sawItemPartDuringRecord.Store(true)
				}
				entries, _ := filepath.Glob(filepath.Join(stagingRoot, "*", "part-001.mp4.part"))
				if len(entries) == 1 {
					sawStagedDuringRecord.Store(true)
				}
			}
			end := ""
			if n >= 2 {
				end = "#EXT-X-ENDLIST\n"
			}
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:1\n#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:1.0,\nseg1.m4s\n#EXTINF:1.0,\nseg2.m4s\n" + end))
		})
		mux.HandleFunc("/hls/init.mp4", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(initBytes) })
		mux.HandleFunc("/hls/seg1.m4s", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(frags[1]) })
		mux.HandleFunc("/hls/seg2.m4s", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(frags[2]) })

		mgr, lib, _, srv, cacheDir := setupLiveTestHarness(t, mux)
		srvURL = srv.URL
		cacheDirRef = cacheDir
		stagingRoot = LiveStagingRoot(filepath.Join(t.TempDir(), "data"))
		mgr.SetStagingRoot(stagingRoot)
		mgr.volumeProbeFunc = makeCrossVolumeProbe(stagingRoot, cacheDir, VolumeStorageInfo{
			VolumeID: "vol:hdd-target", DriveType: DriveTypeFixed, SeekPenaltyKnown: true, IncursSeekPenalty: true,
		})
		mgr.freeBytesFunc = func(string) (uint64, error) { return 20 << 30, nil }

		if _, err := mgr.StartRecording(context.Background(), 6001); err != nil {
			t.Fatalf("StartRecording: %v", err)
		}

		waitUntilRoomIdle(t, mgr, "6001", 8*time.Second)

		if !sawStagedDuringRecord.Load() {
			t.Fatal("expected part-001.mp4.part to exist inside SSD stagingRoot during recording")
		}
		if sawItemPartDuringRecord.Load() {
			t.Fatal("zero-double-write violated: part-001.mp4.part was written to HDD itemDir during staged recording")
		}

		items, err := lib.ListItems(library.FeedFilter{Kind: "live", Limit: 10})
		if err != nil || len(items) != 1 {
			t.Fatalf("ListItems: len=%d err=%v", len(items), err)
		}
		item := items[0]
		finalMP4 := filepath.Join(item.ItemDir, "part-001.mp4")
		assertProgressiveMP4(t, finalMP4)
		// Staging file and empty hash subdir must be deleted after finalize commit.
		hashDir := StagingDirForItem(stagingRoot, item.ItemKey)
		if _, err := os.Stat(hashDir); !os.IsNotExist(err) {
			t.Fatalf("expected staging subdir %s removed after finalize, stat err=%v", hashDir, err)
		}
		// Verify item.json stays schema v1 with strictly relative media/segment filenames
		// and ZERO staging path or hash leaks (on both Windows and Linux).
		rawJSON, err := os.ReadFile(filepath.Join(item.ItemDir, "item.json"))
		if err != nil {
			t.Fatalf("read item.json: %v", err)
		}
		rawStr := string(rawJSON)
		escapedStagingRoot := strings.ReplaceAll(stagingRoot, `\`, `\\`)
		stagingHash := StagingItemHash(item.ItemKey)
		if strings.Contains(rawStr, "live-staging") ||
			strings.Contains(rawStr, stagingRoot) ||
			strings.Contains(rawStr, escapedStagingRoot) ||
			strings.Contains(rawStr, filepath.ToSlash(stagingRoot)) ||
			(stagingHash != "" && strings.Contains(rawStr, stagingHash)) {
			t.Fatalf("item.json leaked staging path or hash:\n%s", rawStr)
		}
		if item.Version != 1 || len(item.PendingParts) != 0 || len(item.Media) != 1 || item.Media[0].Path != "part-001.mp4" {
			t.Fatalf("unexpected finalized item metadata: version=%d pending=%v media=%+v", item.Version, item.PendingParts, item.Media)
		}
		if item.Live == nil || len(item.Live.Segments) != 1 || item.Live.Segments[0].File != "part-001.mp4" {
			t.Fatalf("unexpected finalized live segments: %+v", item.Live)
		}
	})

	t.Run("HTTPFLV", func(t *testing.T) {
		flvBytes := buildSyntheticFLVBytes(t, "avc", 90)
		var stagingRoot string
		var sawStaged atomic.Bool
		var sawItemPart atomic.Bool
		var itemDirVal atomic.Value

		var cacheDirRef string
		mux := http.NewServeMux()
		mux.HandleFunc("/live/staged.flv", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "video/x-flv")
			w.WriteHeader(http.StatusOK)
			// Write in two chunks so we can inspect stagingRoot while the part is live.
			half := len(flvBytes) / 2
			_, _ = w.Write(flvBytes[:half])
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			deadline := time.Now().Add(2 * time.Second)
			for time.Now().Before(deadline) {
				entries, _ := filepath.Glob(filepath.Join(stagingRoot, "*", "part-001.mp4.part"))
				if len(entries) == 1 {
					sawStaged.Store(true)
					break
				}
				time.Sleep(5 * time.Millisecond)
			}
			if found, _ := filepath.Glob(filepath.Join(cacheDirRef, "*", "*", "lives", "*", "part-001.mp4.part")); len(found) > 0 {
				sawItemPart.Store(true)
			}
			_, _ = w.Write(flvBytes[half:])
		})

		mgr, lib, _, srv, cacheDir := setupLiveTestHarness(t, mux)
		cacheDirRef = cacheDir
		_ = itemDirVal
		provider := newFakeDouyinLiveProvider()
		provider.statusFn = func(uid, _ string, call int) (site.LiveStatus, error) {
			st := site.LiveStateLive
			if call >= 2 {
				st = site.LiveStateOffline
			}
			return site.LiveStatus{Site: site.Douyin, AccountUID: uid, RoomID: "7500001", WebRID: "750001", Status: st, Title: "FLV Staged Live", Uname: "FLVStageHost"}, nil
		}
		provider.streamFn = func(_, _ string, _ []string, _ int) (site.LiveStreamPlan, error) {
			return site.LiveStreamPlan{
				Site: site.Douyin, AccountUID: "sec_stage_01", RoomID: "7500001", WebRID: "750001",
				Status: site.LiveStateLive, Transport: site.LiveTransportHTTPFLV,
				Protocol: "http_stream", Format: "flv", Codec: "avc", Quality: 10000, QualityName: "原画",
				URLs:  []string{srv.URL + "/live/staged.flv"},
				Media: site.DouyinLiveTransport("Mozilla/5.0 Test", true),
			}, nil
		}
		mgr.RegisterSiteProvider(provider)

		stagingRoot = LiveStagingRoot(filepath.Join(t.TempDir(), "data"))
		mgr.SetStagingRoot(stagingRoot)
		mgr.volumeProbeFunc = makeCrossVolumeProbe(stagingRoot, cacheDir, VolumeStorageInfo{
			VolumeID: "vol:usb-sata", DriveType: DriveTypeFixed, SeekPenaltyKnown: false, BusTypeKnown: true, BusType: BusTypeUsb,
		})
		mgr.freeBytesFunc = func(string) (uint64, error) { return 20 << 30, nil }

		if _, err := mgr.StartDouyinRecording(context.Background(), "sec_stage_01", "750001"); err != nil {
			t.Fatalf("StartDouyinRecording: %v", err)
		}

		waitUntilRoomIdle(t, mgr, "douyin:live:7500001", 8*time.Second)

		if !sawStaged.Load() {
			t.Fatal("expected HTTP-FLV part-001.mp4.part inside SSD stagingRoot during recording")
		}
		if sawItemPart.Load() {
			t.Fatal("zero-double-write violated: HTTP-FLV part-001.mp4.part existed in target itemDir")
		}
		items, err := lib.ListItems(library.FeedFilter{Kind: "live", Limit: 10})
		if err != nil || len(items) != 1 {
			t.Fatalf("ListItems: len=%d err=%v", len(items), err)
		}
		finalMP4 := filepath.Join(items[0].ItemDir, "part-001.mp4")
		assertProgressiveMP4(t, finalMP4)
		if _, err := os.Stat(StagingDirForItem(stagingRoot, items[0].ItemKey)); !os.IsNotExist(err) {
			t.Fatalf("expected staging dir cleaned after FLV finalize, err=%v", err)
		}
	})
}

func TestLiveStagingMidPartLowWaterRolloverZeroLoss(t *testing.T) {
	t.Parallel()

	t.Run("HLS", func(t *testing.T) {
		initBytes, frags := buildNumberedHLSFragments(t, 1, 2, 3, 4)
		var srvURL string
		var stagingFree atomic.Uint64
		stagingFree.Store(12 << 30) // >= 10 GiB enter

		var part1StagedSeen atomic.Bool
		var part2DirectSeen atomic.Bool
		var seg2Sent atomic.Bool
		var part2FallbackSeen atomic.Bool
		var seg4Sent atomic.Bool
		var stagingRoot string
		var cacheDirRef string

		mux := http.NewServeMux()
		var statusCalls atomic.Int32
		mux.HandleFunc("/room/v1/Room/room_init", func(w http.ResponseWriter, _ *http.Request) {
			st := 1
			if seg4Sent.Load() {
				st = 0
			}
			statusCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "data": map[string]any{"room_id": 6002, "uid": 16002, "live_status": st, "live_time": 1794024001},
			})
		})
		mux.HandleFunc("/room/v1/Room/get_status_info_by_uids", func(w http.ResponseWriter, _ *http.Request) {
			st := 1
			if seg4Sent.Load() {
				st = 0
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"16002": map[string]any{"uid": 16002, "room_id": 6002, "title": "LowWater HLS", "uname": "LowWaterHost", "live_status": st, "live_time": 1794024001},
				},
			})
		})
		mux.HandleFunc("/xlive/web-room/v2/index/getRoomPlayInfo", func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"room_id": 6002, "uid": 16002, "live_status": 1,
					"playurl_info": map[string]any{"playurl": map[string]any{"stream": []map[string]any{{
						"protocol_name": "http_hls",
						"format": []map[string]any{{
							"format_name": "fmp4",
							"codec": []map[string]any{{
								"codec_name": "avc", "current_qn": 10000, "base_url": "/hls/live.m3u8",
								"url_info": []map[string]string{{"host": srvURL, "extra": ""}},
							}},
						}},
					}}}},
				},
			})
		})
		mux.HandleFunc("/hls/live.m3u8", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			// Hold seg3/seg4 until part-001 has deterministically observed staging_low_space,
			// rolled over, and part-002 has fallen back to direct target itemDir writing.
			if !seg2Sent.Load() || !part2FallbackSeen.Load() {
				_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:1\n#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:1.0,\nseg1.m4s\n#EXTINF:1.0,\nseg2.m4s\n"))
				return
			}
			end := ""
			if seg4Sent.Load() {
				end = "#EXT-X-ENDLIST\n"
			}
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:1\n#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:1.0,\nseg1.m4s\n#EXTINF:1.0,\nseg2.m4s\n#EXTINF:1.0,\nseg3.m4s\n#EXTINF:1.0,\nseg4.m4s\n" + end))
		})
		mux.HandleFunc("/hls/init.mp4", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(initBytes) })
		mux.HandleFunc("/hls/seg1.m4s", func(w http.ResponseWriter, _ *http.Request) {
			if entries, _ := filepath.Glob(filepath.Join(stagingRoot, "*", "part-001.mp4.part")); len(entries) == 1 {
				part1StagedSeen.Store(true)
			}
			_, _ = w.Write(frags[1])
		})
		mux.HandleFunc("/hls/seg2.m4s", func(w http.ResponseWriter, _ *http.Request) {
			// Trigger mid-part staging low-water (< 8 GiB, >= 1 GiB) before responding so
			// part-001 observes the low-water threshold deterministically once seg2 flushes.
			stagingFree.Store(7 << 30)
			seg2Sent.Store(true)
			_, _ = w.Write(frags[2])
		})
		mux.HandleFunc("/hls/seg3.m4s", func(w http.ResponseWriter, _ *http.Request) {
			if found, _ := filepath.Glob(filepath.Join(cacheDirRef, "*", "*", "lives", "*", "part-002.mp4.part")); len(found) == 1 {
				part2DirectSeen.Store(true)
			}
			_, _ = w.Write(frags[3])
		})
		mux.HandleFunc("/hls/seg4.m4s", func(w http.ResponseWriter, _ *http.Request) {
			seg4Sent.Store(true)
			_, _ = w.Write(frags[4])
		})

		mgr, lib, _, srv, cacheDir := setupLiveTestHarness(t, mux)
		mgr.SetLogFunc(func(_, msg string) {
			if strings.Contains(msg, "live staging fallback:") &&
				strings.Contains(msg, "part=part-002.mp4.part") &&
				strings.Contains(msg, "reason=staging_low_space") {
				part2FallbackSeen.Store(true)
			}
		})
		srvURL = srv.URL
		cacheDirRef = cacheDir
		stagingRoot = LiveStagingRoot(filepath.Join(t.TempDir(), "data"))
		mgr.SetStagingRoot(stagingRoot)
		mgr.diskCheckInterval = 20 * time.Millisecond
		mgr.volumeProbeFunc = makeCrossVolumeProbe(stagingRoot, cacheDir, VolumeStorageInfo{
			VolumeID: "vol:hdd-lw", DriveType: DriveTypeFixed, SeekPenaltyKnown: true, IncursSeekPenalty: true,
		})
		cleanStaging := cleanLiveDirKey(stagingRoot)
		mgr.freeBytesFunc = func(dir string) (uint64, error) {
			k := cleanLiveDirKey(dir)
			if k == cleanStaging || strings.HasPrefix(k, cleanStaging+string(filepath.Separator)) {
				return stagingFree.Load(), nil
			}
			return 20 << 30, nil
		}

		if _, err := mgr.StartRecording(context.Background(), 6002); err != nil {
			t.Fatalf("StartRecording: %v", err)
		}

		waitUntilRoomIdle(t, mgr, "6002", 8*time.Second)

		if !part1StagedSeen.Load() {
			t.Fatal("expected part-001 to start staged on SSD")
		}
		if !part2DirectSeen.Load() {
			t.Fatal("expected part-002 after low-water rollover to write directly to target itemDir")
		}
		items, err := lib.ListItems(library.FeedFilter{Kind: "live", Limit: 10})
		if err != nil || len(items) != 1 {
			t.Fatalf("ListItems: len=%d err=%v", len(items), err)
		}
		item := items[0]
		if len(item.Media) != 2 || item.Media[0].Path != "part-001.mp4" || item.Media[1].Path != "part-002.mp4" {
			t.Fatalf("expected 2 finalized parts after low-water rollover, got %+v", item.Media)
		}
		for _, inc := range item.Live.Incidents {
			if inc.Kind == library.LiveIncidentLostSegments {
				t.Fatalf("expected ZERO lost segments across low-water rollover, got incident %+v", inc)
			}
		}
		if _, err := os.Stat(StagingDirForItem(stagingRoot, item.ItemKey)); !os.IsNotExist(err) {
			t.Fatalf("expected staging subdir pruned after rollover finalize, err=%v", err)
		}
	})

	t.Run("HTTPFLV", func(t *testing.T) {
		// 180 frames (~6s = 6 GOPs) streamed in 2 paced halves over ONE HTTP-FLV connection.
		flvBytes := buildSyntheticFLVBytes(t, "avc", 180)
		var stagingFree atomic.Uint64
		stagingFree.Store(12 << 30)

		var logMu sync.Mutex
		var logs []string
		var connCount atomic.Int32
		var rolloverSeen = make(chan struct{})
		var rolloverOnce sync.Once

		mux := http.NewServeMux()
		mux.HandleFunc("/live/lowwater.flv", func(w http.ResponseWriter, _ *http.Request) {
			connCount.Add(1)
			w.Header().Set("Content-Type", "video/x-flv")
			w.WriteHeader(http.StatusOK)
			half := len(flvBytes) / 2
			_, _ = w.Write(flvBytes[:half])
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			// Drop staging free space below 8 GiB mid-part and wait for rollover detection.
			stagingFree.Store(7 << 30)
			select {
			case <-rolloverSeen:
			case <-time.After(2 * time.Second):
			}
			// Stream second half on the SAME TCP connection; remuxer cuts cleanly at next keyframe.
			_, _ = w.Write(flvBytes[half:])
		})

		mgr, lib, _, srv, cacheDir := setupLiveTestHarness(t, mux)
		mgr.SetLogFunc(func(level, msg string) {
			logMu.Lock()
			logs = append(logs, level+": "+msg)
			logMu.Unlock()
			if strings.Contains(msg, "live staging rollover:") && strings.Contains(msg, "reason=staging_low_space") {
				rolloverOnce.Do(func() { close(rolloverSeen) })
			}
		})
		provider := newFakeDouyinLiveProvider()
		provider.statusFn = func(uid, _ string, call int) (site.LiveStatus, error) {
			st := site.LiveStateLive
			if call >= 2 {
				st = site.LiveStateOffline
			}
			return site.LiveStatus{Site: site.Douyin, AccountUID: uid, RoomID: "7500002", WebRID: "750002", Status: st, Title: "FLV LowWater", Uname: "FLVLowHost"}, nil
		}
		provider.streamFn = func(_, _ string, _ []string, _ int) (site.LiveStreamPlan, error) {
			return site.LiveStreamPlan{
				Site: site.Douyin, AccountUID: "sec_lw_02", RoomID: "7500002", WebRID: "750002",
				Status: site.LiveStateLive, Transport: site.LiveTransportHTTPFLV,
				Protocol: "http_stream", Format: "flv", Codec: "avc", Quality: 10000, QualityName: "原画",
				URLs:  []string{srv.URL + "/live/lowwater.flv"},
				Media: site.DouyinLiveTransport("Mozilla/5.0 Test", true),
			}, nil
		}
		mgr.RegisterSiteProvider(provider)

		stagingRoot := LiveStagingRoot(filepath.Join(t.TempDir(), "data"))
		mgr.SetStagingRoot(stagingRoot)
		mgr.minFreeBytes = defaultMinFreeBytes
		mgr.diskCheckInterval = 20 * time.Millisecond
		mgr.volumeProbeFunc = makeCrossVolumeProbe(stagingRoot, cacheDir, VolumeStorageInfo{
			VolumeID: "vol:hdd-flv-lw", DriveType: DriveTypeFixed, SeekPenaltyKnown: true, IncursSeekPenalty: true,
		})
		cleanStaging := cleanLiveDirKey(stagingRoot)
		mgr.freeBytesFunc = func(dir string) (uint64, error) {
			k := cleanLiveDirKey(dir)
			if k == cleanStaging || strings.HasPrefix(k, cleanStaging+string(filepath.Separator)) {
				return stagingFree.Load(), nil
			}
			return 20 << 30, nil
		}

		if _, err := mgr.StartDouyinRecording(context.Background(), "sec_lw_02", "750002"); err != nil {
			t.Fatalf("StartDouyinRecording: %v", err)
		}
		waitUntilRoomIdle(t, mgr, "douyin:live:7500002", 8*time.Second)

		if got := connCount.Load(); got != 1 {
			t.Fatalf("expected single persistent HTTP-FLV connection reused across staging rollover, got %d connections", got)
		}
		items, err := lib.ListItems(library.FeedFilter{Kind: "live", Limit: 10})
		if err != nil || len(items) != 1 {
			t.Fatalf("ListItems: len=%d err=%v", len(items), err)
		}
		if len(items[0].Media) != 2 || items[0].Media[0].Path != "part-001.mp4" || items[0].Media[1].Path != "part-002.mp4" {
			t.Fatalf("expected 2 parts after FLV low-water rollover, got %+v", items[0].Media)
		}
		logMu.Lock()
		allLogs := strings.Join(logs, "\n")
		logMu.Unlock()
		if !strings.Contains(allLogs, "live flv rollover:") || !strings.Contains(allLogs, "reason=staging_low_space") {
			t.Fatalf("expected live flv rollover log with reason=staging_low_space, got:\n%s", allLogs)
		}
		if !strings.Contains(allLogs, "live staging fallback:") || !strings.Contains(allLogs, "reason=staging_low_space") {
			t.Fatalf("expected part-002 staging fallback log, got:\n%s", allLogs)
		}
	})
}

func TestLiveStagingDestFreeSpaceAccounting(t *testing.T) {
	t.Parallel()
	mgr, _, _, _, cacheDir := setupLiveTestHarness(t, http.NotFoundHandler())
	stagingRoot := LiveStagingRoot(filepath.Join(t.TempDir(), "data"))
	mgr.SetStagingRoot(stagingRoot)

	hddDirA := filepath.Join(cacheDir, "hdd-a")
	hddDirB := filepath.Join(cacheDir, "hdd-b")
	otherVolDir := filepath.Join(t.TempDir(), "other-hdd")
	for _, d := range []string{hddDirA, hddDirB, otherVolDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	cleanOther := cleanLiveDirKey(otherVolDir)
	mgr.volumeProbeFunc = func(dir string) VolumeStorageInfo {
		k := cleanLiveDirKey(dir)
		if k == cleanOther || strings.HasPrefix(k, cleanOther+string(filepath.Separator)) {
			return VolumeStorageInfo{VolumeID: "vol:hdd-2", DriveType: DriveTypeFixed, SeekPenaltyKnown: true, IncursSeekPenalty: true}
		}
		return VolumeStorageInfo{VolumeID: "vol:hdd-1", DriveType: DriveTypeFixed, SeekPenaltyKnown: true, IncursSeekPenalty: true}
	}
	// Destination volumes each report 1.2 GiB free; minFreeBytes is 1 GiB.
	mgr.freeBytesFunc = func(string) (uint64, error) { return 1200 << 20, nil }

	if err := mgr.checkDiskSpace(hddDirA, site.Bilibili); err != nil {
		t.Fatalf("expected 1.2 GiB free with 0 staged bytes to pass, got %v", err)
	}

	// Register 300 MiB of in-flight staged data targeting vol:hdd-1 -> effective free = 900 MiB < 1 GiB.
	stagedPath := filepath.Join(stagingRoot, "0123456789abcdef", "part-001.mp4.part")
	mgr.registerStagedPart(stagedPath, hddDirA, "vol:hdd-1")
	mgr.updateStagedPartBytes(stagedPath, 300<<20)

	// Same destination volume (even a different room directory on vol:hdd-1) must fail with storage error!
	if err := mgr.checkDiskSpace(hddDirB, site.Bilibili); err == nil || site.KindOf(err) != site.ErrKindStorage {
		t.Fatalf("expected storage error when destFree - stagedBytes < 1 GiB, got %v", err)
	}
	if err := mgr.checkStartDiskSpace(hddDirB, site.Bilibili); err == nil || site.KindOf(err) != site.ErrKindStorage {
		t.Fatalf("expected checkStartDiskSpace to account for staged bytes on cache volume, got %v", err)
	}
	// Different destination volume vol:hdd-2 is unaffected by staged bytes targeting vol:hdd-1.
	if err := mgr.checkDiskSpace(otherVolDir, site.Bilibili); err != nil {
		t.Fatalf("expected unrelated volume vol:hdd-2 to pass, got %v", err)
	}

	// Unregistering staged part restores effective free space immediately.
	mgr.unregisterStagedPart(stagedPath)
	if err := mgr.checkDiskSpace(hddDirB, site.Bilibili); err != nil {
		t.Fatalf("expected checkDiskSpace to pass after unregistering staged part, got %v", err)
	}
}

func TestLiveStagingCrashRecoveryLegacySameVolumeAndCollisionGuard(t *testing.T) {
	t.Parallel()
	mgr, lib, _, _, cacheDir := setupLiveTestHarness(t, http.NotFoundHandler())
	stagingRoot := LiveStagingRoot(filepath.Join(t.TempDir(), "data"))
	mgr.SetStagingRoot(stagingRoot)

	initBytes, frags := buildNumberedHLSFragments(t, 1, 2)
	validFMP4 := append(append(append([]byte(nil), initBytes...), frags[1]...), frags[2]...)

	// 1. Crash recovery from SSD staging directory with trailing uncommitted bytes past PendingBytes.
	itemDir := filepath.Join(cacheDir, "bilibili", "17001", "lives", "live_staged_crash")
	if err := os.MkdirAll(itemDir, 0o700); err != nil {
		t.Fatal(err)
	}
	meta := library.ItemMetadata{
		Version:      1,
		Site:         "bilibili",
		Kind:         "live",
		ID:           "7001:1794024000",
		Status:       "recording",
		Title:        "Staged Crash Recovery",
		Author:       library.ItemAuthor{Site: "bilibili", Mid: 17001, Name: "CrashHost"},
		PendingParts: []string{"part-001.mp4.part"},
		Live: &library.LiveRecordingInfo{
			RoomID:       7001,
			PendingFile:  "part-001.mp4.part",
			PendingBytes: int64(len(validFMP4)),
		},
	}
	saved, err := lib.SaveLiveItem(itemDir, meta)
	if err != nil {
		t.Fatalf("SaveLiveItem: %v", err)
	}
	stagedPart := StagingPartPath(stagingRoot, saved.ItemKey, "part-001.mp4.part")
	if err := os.MkdirAll(filepath.Dir(stagedPart), 0o700); err != nil {
		t.Fatal(err)
	}
	corruptTail := append(append([]byte(nil), validFMP4...), []byte("UNCOMMITTED_TRAILING_GARBAGE")...)
	if err := os.WriteFile(stagedPart, corruptTail, 0o600); err != nil {
		t.Fatal(err)
	}

	// 2. Legacy same-volume recovery: fragmented part-001.mp4 in itemDir with PendingParts=["part-001.mp4.part"]
	// (no .part in staging or itemDir) must rename strictly within itemDir and never cross-volume into stagingRoot!
	legacyDir := filepath.Join(cacheDir, "bilibili", "17002", "lives", "live_legacy_samevol")
	if err := os.MkdirAll(legacyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	legacyFinal := filepath.Join(legacyDir, "part-001.mp4")
	if err := os.WriteFile(legacyFinal, validFMP4, 0o600); err != nil {
		t.Fatal(err)
	}
	legacySaved, err := lib.SaveLiveItem(legacyDir, library.ItemMetadata{
		Version:      1,
		Site:         "bilibili",
		Kind:         "live",
		ID:           "7002:1794024001",
		Status:       "recording",
		Title:        "Legacy Same-Volume Rename",
		Author:       library.ItemAuthor{Site: "bilibili", Mid: 17002, Name: "LegacyHost"},
		PendingParts: []string{"part-001.mp4.part"},
		Live:         &library.LiveRecordingInfo{RoomID: 7002},
	})
	if err != nil {
		t.Fatalf("SaveLiveItem legacy: %v", err)
	}

	mgr.RecoverOrphanParts()

	got, ok, err := lib.GetItem(saved.ItemKey)
	if err != nil || !ok {
		t.Fatalf("GetItem staged recovered: ok=%v err=%v", ok, err)
	}
	if len(got.PendingParts) != 0 || len(got.Media) != 1 || got.Media[0].Path != "part-001.mp4" {
		t.Fatalf("unexpected recovered staged item: pending=%v media=%+v", got.PendingParts, got.Media)
	}
	assertProgressiveMP4(t, filepath.Join(itemDir, "part-001.mp4"))
	if _, err := os.Stat(StagingDirForItem(stagingRoot, saved.ItemKey)); !os.IsNotExist(err) {
		t.Fatalf("expected recovered staging subdir pruned, stat err=%v", err)
	}

	gotLegacy, ok, err := lib.GetItem(legacySaved.ItemKey)
	if err != nil || !ok {
		t.Fatalf("GetItem legacy recovered: ok=%v err=%v", ok, err)
	}
	if len(gotLegacy.PendingParts) != 0 || len(gotLegacy.Media) != 1 {
		t.Fatalf("unexpected legacy recovered item: pending=%v media=%+v", gotLegacy.PendingParts, gotLegacy.Media)
	}
	assertProgressiveMP4(t, legacyFinal)
	if _, err := os.Stat(StagingDirForItem(stagingRoot, legacySaved.ItemKey)); !os.IsNotExist(err) {
		t.Fatalf("legacy rename must never touch stagingRoot, stat err=%v", err)
	}

	// 3. Pre-O_EXCL 3-candidate collision check: an unregistered file in stagingRoot blocks overwrite!
	collisionDir := filepath.Join(cacheDir, "bilibili", "17003", "lives", "live_collision")
	if err := os.MkdirAll(collisionDir, 0o700); err != nil {
		t.Fatal(err)
	}
	collisionSaved, err := lib.SaveLiveItem(collisionDir, library.ItemMetadata{
		Version: 1,
		Site:    "bilibili",
		Kind:    "live",
		ID:      "7003:1794024002",
		Status:  "recording",
		Title:   "Collision Guard",
		Author:  library.ItemAuthor{Site: "bilibili", Mid: 17003, Name: "CollisionHost"},
		Live:    &library.LiveRecordingInfo{RoomID: 7003},
	})
	if err != nil {
		t.Fatal(err)
	}
	preExisting := StagingPartPath(stagingRoot, collisionSaved.ItemKey, "part-001.mp4.part")
	if err := os.MkdirAll(filepath.Dir(preExisting), 0o700); err != nil {
		t.Fatal(err)
	}
	sentinel := []byte("DO-NOT-OVERWRITE-STAGED-PART")
	if err := os.WriteFile(preExisting, sentinel, 0o600); err != nil {
		t.Fatal(err)
	}

	sess := &recordSession{
		siteID:    string(site.Bilibili),
		roomID:    7003,
		uid:       17003,
		itemDir:   collisionDir,
		itemMeta:  collisionSaved,
		nextPart:  1,
		startedAt: time.Now(),
		doneCh:    make(chan struct{}),
	}
	mgr.wg.Add(1)
	mgr.runSessionLoop(context.Background(), sess, sessionDriver{
		siteID:          site.Bilibili,
		saveCover:       func(context.Context) error { return nil },
		currentMeta:     func() partStreamMeta { return partStreamMeta{codec: "avc", quality: 10000, qualityName: "原画"} },
		updateStateMeta: func(partStreamMeta) {},
		recordPart: func(context.Context, **activeFLVConn, string, func() error) (int64, error) {
			t.Fatal("recordPart must not be invoked when staged candidate already exists")
			return 0, nil
		},
		reportStopError: func(context.Context, error, string) {},
		reconnect:       func(context.Context) (reconnectOutcome, error) { return reconnectStop, nil },
		finalizeState:   func(string, time.Time) RoomState { return RoomState{} },
		saveStateLocked: func(RoomState) {},
	})
	if sess.stopReason != "storage" {
		t.Fatalf("expected stopReason=storage on staged collision, got %q (lastErr=%q)", sess.stopReason, sess.lastErr)
	}
	gotSentinel, err := os.ReadFile(preExisting)
	if err != nil || !bytes.Equal(gotSentinel, sentinel) {
		t.Fatalf("expected existing staged file preserved untouched, got %q err=%v", string(gotSentinel), err)
	}
}

func TestLiveStagingCleanupOnDeleteAndStartupSweep(t *testing.T) {
	t.Parallel()
	mgr, lib, _, _, cacheDir := setupLiveTestHarness(t, http.NotFoundHandler())
	stagingRoot := LiveStagingRoot(filepath.Join(t.TempDir(), "data"))
	mgr.SetStagingRoot(stagingRoot)

	lib.OnDeleted(func(meta library.ItemMetadata, deleteFiles bool) {
		if deleteFiles && meta.Kind == "live" {
			mgr.CleanupStagingForItem(meta.ItemKey)
		}
	})

	createLiveItem := func(id, status string, pending []string) library.ItemMetadata {
		dir := filepath.Join(cacheDir, "bilibili", "18001", "lives", "live_"+strings.ReplaceAll(id, ":", "_"))
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		saved, err := lib.SaveLiveItem(dir, library.ItemMetadata{
			Version:      1,
			Site:         "bilibili",
			Kind:         "live",
			ID:           id,
			Status:       status,
			Title:        "Sweep " + id,
			Author:       library.ItemAuthor{Site: "bilibili", Mid: 18001, Name: "SweepHost"},
			PendingParts: pending,
			Live:         &library.LiveRecordingInfo{RoomID: 8001},
		})
		if err != nil {
			t.Fatal(err)
		}
		return saved
	}

	writeStaged := func(itemKey, rel string) string {
		p := StagingPartPath(stagingRoot, itemKey, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("staged-part-data"), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}

	// 1. library.DeleteItem(..., true) triggers OnDeleted -> CleanupStagingForItem;
	// library.DeleteItem(..., false) leaves staged files untouched.
	delItemA := createLiveItem("8001:delA", "complete", []string{"part-001.mp4.part"})
	delItemB := createLiveItem("8001:delB", "complete", []string{"part-001.mp4.part"})
	stagedA := writeStaged(delItemA.ItemKey, "part-001.mp4.part")
	stagedB := writeStaged(delItemB.ItemKey, "part-001.mp4.part")

	if err := lib.DeleteItem(delItemA.ItemKey, true); err != nil {
		t.Fatalf("DeleteItem(delItemA, true): %v", err)
	}
	if _, err := os.Stat(stagedA); !os.IsNotExist(err) {
		t.Fatalf("expected stagedA deleted when item deleted with deleteFiles=true, stat err=%v", err)
	}
	if err := lib.DeleteItem(delItemB.ItemKey, false); err != nil {
		t.Fatalf("DeleteItem(delItemB, false): %v", err)
	}
	if _, err := os.Stat(stagedB); err != nil {
		t.Fatalf("expected stagedB preserved when deleteFiles=false, stat err=%v", err)
	}

	// 2. Startup orphan sweep safety:
	// - dead orphan (delItemB is no longer in library.db) -> MUST be swept when allowed
	// - referenced live item with PendingParts -> MUST be preserved
	// - active recording session -> MUST be preserved
	refItem := createLiveItem("8001:ref", "recording", []string{"part-001.mp4.part"})
	stagedRef := writeStaged(refItem.ItemKey, "part-001.mp4.part")

	activeItem := createLiveItem("8001:active", "recording", nil)
	stagedActive := writeStaged(activeItem.ItemKey, "part-002.mp4.part")
	activeSess := &recordSession{siteID: string(site.Bilibili), roomID: 80099, itemMeta: activeItem}
	mgr.mu.Lock()
	mgr.registerSessionLocked(activeSess)
	mgr.mu.Unlock()
	t.Cleanup(func() {
		mgr.mu.Lock()
		mgr.unregisterSessionLocked(activeSess)
		mgr.mu.Unlock()
	})

	// When stagingSweepAllowed == false (unhealthy DB), nothing is deleted.
	mgr.SetStagingSweepAllowed(false)
	mgr.sweepOrphanStaging(context.Background())
	if _, err := os.Stat(stagedB); err != nil {
		t.Fatalf("sweep must skip when stagingSweepAllowed=false, stat err=%v", err)
	}

	// When stagingSweepAllowed == true, ONLY dead orphan stagedB is removed.
	mgr.SetStagingSweepAllowed(true)
	mgr.sweepOrphanStaging(context.Background())
	if _, err := os.Stat(stagedB); !os.IsNotExist(err) {
		t.Fatalf("expected unreferenced orphan stagedB removed, stat err=%v", err)
	}
	if _, err := os.Stat(stagedRef); err != nil {
		t.Fatalf("referenced pending part stagedRef must NEVER be swept, stat err=%v", err)
	}
	if _, err := os.Stat(stagedActive); err != nil {
		t.Fatalf("active session part stagedActive must NEVER be swept, stat err=%v", err)
	}
}

func TestFLVAsyncWriterBackpressureThrottledDiskCheckAndRolloverReasons(t *testing.T) {
	t.Parallel()

	// 1. Default async queue capacities are 64 MiB for both HLS and FLV.
	mgr0, _, _, _, _ := setupLiveTestHarness(t, http.NotFoundHandler())
	if mgr0.hlsWriteQueueMaxBytes != 64<<20 {
		t.Fatalf("default hlsWriteQueueMaxBytes = %d, want 64 MiB", mgr0.hlsWriteQueueMaxBytes)
	}
	if mgr0.flvWriteQueueMaxBytes != 64<<20 {
		t.Fatalf("default flvWriteQueueMaxBytes = %d, want 64 MiB", mgr0.flvWriteQueueMaxBytes)
	}

	// 2. FLV rollover reason logging for codec_cfg & ts_jump & seq_end & late_audio,
	// plus throttled diskCheck (NOT called on every GOP!).
	t.Run("RolloverReasonLoggingAndThrottledDiskCheck", func(t *testing.T) {
		paramChangeBytes := buildSyntheticParamChangeFLVBytes(t)
		mgr, lib, base := regressionRecorder(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "video/x-flv")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(paramChangeBytes)
		}))
		mgr.diskCheckInterval = 10 * time.Second
		var freeCalls atomic.Int32
		mgr.freeBytesFunc = func(string) (uint64, error) {
			freeCalls.Add(1)
			return 20 << 30, nil
		}
		var logMu sync.Mutex
		var logs []string
		mgr.SetLogFunc(func(level, msg string) {
			logMu.Lock()
			logs = append(logs, level+": "+msg)
			logMu.Unlock()
		})

		sess := regressionLiveSession(t, lib)
		spec := site.BilibiliLiveTransport(true)
		var conn *activeFLVConn
		defer func() {
			if conn != nil {
				_ = conn.Close()
			}
		}()

		partPath := filepath.Join(sess.itemDir, "part-001.mp4.part")
		_, err := mgr.recordFLVPartWithTransport(context.Background(), sess, spec, []string{base + "/live.flv"}, &conn, partPath)
		if !errors.Is(err, errSegmentRollover) {
			t.Fatalf("expected errSegmentRollover on codec change, got %v", err)
		}
		if got := segmentRolloverReason(err); got != "codec_cfg" {
			t.Fatalf("segmentRolloverReason = %q, want codec_cfg", got)
		}
		logMu.Lock()
		allLogs := strings.Join(logs, "\n")
		logMu.Unlock()
		if !strings.Contains(allLogs, "live flv rollover:") || !strings.Contains(allLogs, "reason=codec_cfg") {
			t.Fatalf("expected live flv rollover log with reason=codec_cfg, got:\n%s", allLogs)
		}
		if got := freeCalls.Load(); got > 1 {
			t.Fatalf("expected freeBytesFunc throttled (<=1 call within 10s interval), got %d calls", got)
		}
	})

	// 3. Direct remuxer rollover reason tags: ts_jump, late_audio, seq_end.
	t.Run("RemuxerRolloverReasons", func(t *testing.T) {
		sps := mustHex(t, testAVCSPSHex)
		pps := mustHex(t, testAVCPPSHex)
		idr := mustHex(t, testAVCSliceHex)
		pSlice := mustHex(t, testAVCPSlice)
		avcConf := buildAVCDecConfBytes(t, sps, pps, 4)

		// ts_jump: keyframe with +120s timestamp jump after first GOP.
		fb := newFLVBuilder(0x01)
		fb.writeClassicVideoConfig(0, flvVideoCodecAVC, avcConf)
		for i := 0; i < 30; i++ {
			nalu := pSlice
			if i == 0 {
				nalu = idr
			}
			fb.writeClassicVideoFrame(uint32(i*33), flvVideoCodecAVC, i == 0, 0, packLengthPrefixedNALUs(4, nalu))
		}
		fb.writeClassicVideoFrame(120_000, flvVideoCodecAVC, true, 0, packLengthPrefixedNALUs(4, idr))
		remux := NewFLVRemuxer(bytes.NewReader(fb.buf.Bytes()), FLVRemuxOptions{})
		_, err := remux.WritePart(context.Background(), &countingPartTarget{}, nil)
		if !errors.Is(err, errSegmentRollover) || segmentRolloverReason(err) != "ts_jump" {
			t.Fatalf("ts_jump: got err=%v reason=%q", err, segmentRolloverReason(err))
		}

		// seq_end: AVC end-of-sequence tag followed by more data triggers clean rollover.
		fbEnd := newFLVBuilder(0x01)
		fbEnd.writeClassicVideoConfig(0, flvVideoCodecAVC, avcConf)
		for i := 0; i < 31; i++ {
			nalu := pSlice
			if i == 0 || i == 30 {
				nalu = idr
			}
			fbEnd.writeClassicVideoFrame(uint32(i*33), flvVideoCodecAVC, i == 0 || i == 30, 0, packLengthPrefixedNALUs(4, nalu))
		}
		fbEnd.writeTag(9, 1050, []byte{0x17, 0x02, 0x00, 0x00, 0x00})  // FLV video tag: AVC end of sequence
		fbEnd.writeClassicVideoConfig(1083, flvVideoCodecAVC, avcConf) // Next stream begins after seq_end
		remuxEnd := NewFLVRemuxer(bytes.NewReader(fbEnd.buf.Bytes()), FLVRemuxOptions{})
		_, err = remuxEnd.WritePart(context.Background(), &countingPartTarget{}, nil)
		if !errors.Is(err, errSegmentRollover) || segmentRolloverReason(err) != "seq_end" {
			t.Fatalf("seq_end: got err=%v reason=%q", err, segmentRolloverReason(err))
		}

		// late_audio: video-only init written after 3s wait, then AAC arrives and next keyframe triggers rollover.
		fbLate := newFLVBuilder(0x01)
		fbLate.writeClassicVideoConfig(0, flvVideoCodecAVC, avcConf)
		for i := 0; i < 110; i++ {
			nalu := pSlice
			if i%30 == 0 {
				nalu = idr
			}
			fbLate.writeClassicVideoFrame(uint32(i*33), flvVideoCodecAVC, i%30 == 0, 0, packLengthPrefixedNALUs(4, nalu))
		}
		fbLate.writeAACConfig(3650, testAACConfig48kStereo)
		fbLate.writeAACFrame(3660, testAACSilentFrame)
		fbLate.writeClassicVideoFrame(4000, flvVideoCodecAVC, true, 0, packLengthPrefixedNALUs(4, idr))
		remuxLate := NewFLVRemuxer(bytes.NewReader(fbLate.buf.Bytes()), FLVRemuxOptions{})
		_, err = remuxLate.WritePart(context.Background(), &countingPartTarget{}, nil)
		if !errors.Is(err, errSegmentRollover) || segmentRolloverReason(err) != "late_audio" {
			t.Fatalf("late_audio: got err=%v reason=%q", err, segmentRolloverReason(err))
		}
	})

	// 4. FLV async writer backpressure respects small flvWriteQueueMaxBytes cleanly without deadlock.
	t.Run("FLVAsyncWriterBackpressure", func(t *testing.T) {
		flvBytes := buildSyntheticFLVBytes(t, "avc", 180)
		mgr, lib, base := regressionRecorder(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "video/x-flv")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(flvBytes)
		}))
		// Force tiny queue cap so EnqueueCheckpoint exercises backpressure wakeSender path cleanly.
		mgr.flvWriteQueueMaxBytes = 512
		mgr.checkpointInterval = 5 * time.Second

		sess := regressionLiveSession(t, lib)
		spec := site.BilibiliLiveTransport(true)
		var conn *activeFLVConn
		defer func() {
			if conn != nil {
				_ = conn.Close()
			}
		}()

		partPath := filepath.Join(sess.itemDir, "part-001.mp4.part")
		written, err := mgr.recordFLVPartWithTransport(context.Background(), sess, spec, []string{base + "/live.flv"}, &conn, partPath)
		if err != nil || written <= 0 {
			t.Fatalf("recordFLVPartWithTransport with small queue: written=%d err=%v", written, err)
		}
	})
}

func TestHLSThrottledDiskCheckNotCalledPerPoll(t *testing.T) {
	t.Parallel()
	initBytes, frags := buildNumberedHLSFragments(t, 1, 2, 3, 4, 5, 6)
	var polls atomic.Int32
	mgr, lib, base := regressionRecorder(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/hls/index.m3u8":
			n := polls.Add(1)
			seq := n
			if seq > 6 {
				seq = 6
			}
			end := ""
			if n >= 8 {
				end = "#EXT-X-ENDLIST\n"
			}
			_, _ = fmt.Fprintf(w, "#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:%d\n#EXT-X-MAP:URI=\"/hls/init.mp4\"\n#EXTINF:1.0,\n/hls/seg%d.m4s\n%s", seq, seq, end)
		case "/hls/init.mp4":
			_, _ = w.Write(initBytes)
		default:
			var seq uint32
			if _, err := fmt.Sscanf(r.URL.Path, "/hls/seg%d.m4s", &seq); err == nil {
				if data, ok := frags[seq]; ok {
					_, _ = w.Write(data)
					return
				}
			}
			http.NotFound(w, r)
		}
	}))
	mgr.hlsPollInterval = 5 * time.Millisecond
	mgr.diskCheckInterval = 10 * time.Second
	var freeCalls atomic.Int32
	mgr.freeBytesFunc = func(string) (uint64, error) {
		freeCalls.Add(1)
		return 20 << 30, nil
	}

	sess := regressionLiveSession(t, lib)
	partPath := filepath.Join(sess.itemDir, "part-001.mp4.part")
	written, err := mgr.recordHLSSegment(context.Background(), sess, []string{base + "/hls/index.m3u8"}, partPath, true)
	if err != nil || written <= 0 {
		t.Fatalf("recordHLSPart: written=%d err=%v", written, err)
	}
	if polls.Load() < 6 {
		t.Fatalf("expected >=6 M3U8 polls, got %d", polls.Load())
	}
	if got := freeCalls.Load(); got > 1 {
		t.Fatalf("expected freeBytesFunc throttled (<=1 call across %d polls within 10s interval), got %d", polls.Load(), got)
	}
}

func TestLiveStagingRestartDeferAndConcurrentActiveSessionRecovery(t *testing.T) {
	t.Parallel()
	initBytes, frags := buildNumberedHLSFragments(t, 1, 2, 3, 4)

	var (
		srvURL      string
		phase       atomic.Int32 // 1 = pre-restart part-001, 2 = post-restart part-002 active, 3 = end stream
		seg1Written = make(chan struct{})
		seg1Once    sync.Once
		seg3Written = make(chan struct{})
		seg3Once    sync.Once
		allowEnd    = make(chan struct{})
		allowEndMu  sync.Once
	)
	phase.Store(1)

	mux := http.NewServeMux()
	mux.HandleFunc("/room/v1/Room/room_init", func(w http.ResponseWriter, _ *http.Request) {
		st := 1
		if phase.Load() >= 3 {
			st = 0
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0, "data": map[string]any{"room_id": 6099, "uid": 16099, "live_status": st, "live_time": 1794024099},
		})
	})
	mux.HandleFunc("/room/v1/Room/get_status_info_by_uids", func(w http.ResponseWriter, _ *http.Request) {
		st := 1
		if phase.Load() >= 3 {
			st = 0
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"16099": map[string]any{"uid": 16099, "room_id": 6099, "title": "Restart Staging Test", "uname": "RestartStageHost", "live_status": st, "live_time": 1794024099},
			},
		})
	})
	mux.HandleFunc("/xlive/web-room/v2/index/getRoomPlayInfo", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"room_id": 6099, "uid": 16099, "live_status": 1,
				"playurl_info": map[string]any{"playurl": map[string]any{"stream": []map[string]any{{
					"protocol_name": "http_hls",
					"format": []map[string]any{{
						"format_name": "fmp4",
						"codec": []map[string]any{{
							"codec_name": "avc", "current_qn": 10000, "base_url": "/hls/live.m3u8",
							"url_info": []map[string]string{{"host": srvURL, "extra": ""}},
						}},
					}},
				}}}},
			},
		})
	})
	mux.HandleFunc("/hls/live.m3u8", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		switch phase.Load() {
		case 1:
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:1\n#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:1.0,\nseg1.m4s\n#EXTINF:1.0,\nseg2.m4s\n"))
		case 2:
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:1\n#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:1.0,\nseg1.m4s\n#EXTINF:1.0,\nseg2.m4s\n#EXTINF:1.0,\nseg3.m4s\n"))
		default:
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:1\n#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:1.0,\nseg1.m4s\n#EXTINF:1.0,\nseg2.m4s\n#EXTINF:1.0,\nseg3.m4s\n#EXTINF:1.0,\nseg4.m4s\n#EXT-X-ENDLIST\n"))
		}
	})
	mux.HandleFunc("/hls/init.mp4", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(initBytes) })
	mux.HandleFunc("/hls/seg1.m4s", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(frags[1]) })
	mux.HandleFunc("/hls/seg2.m4s", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(frags[2])
		seg1Once.Do(func() { close(seg1Written) })
	})
	mux.HandleFunc("/hls/seg3.m4s", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(frags[3])
		seg3Once.Do(func() { close(seg3Written) })
	})
	mux.HandleFunc("/hls/seg4.m4s", func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-allowEnd:
		case <-r.Context().Done():
			return
		}
		_, _ = w.Write(frags[4])
	})

	mgr1, lib, subMgr, srv, cacheDir := setupLiveTestHarness(t, mux)
	t.Cleanup(func() {
		allowEndMu.Do(func() { close(allowEnd) })
	})
	srvURL = srv.URL
	stagingRoot := LiveStagingRoot(filepath.Join(t.TempDir(), "data"))
	probe := makeCrossVolumeProbe(stagingRoot, cacheDir, VolumeStorageInfo{
		VolumeID: "vol:hdd-restart", DriveType: DriveTypeFixed, SeekPenaltyKnown: true, IncursSeekPenalty: true,
	})
	configureStaging := func(m *Manager) {
		m.SetStagingRoot(stagingRoot)
		m.SetStagingSweepAllowed(true)
		m.volumeProbeFunc = probe
		m.freeBytesFunc = func(string) (uint64, error) { return 20 << 30, nil }
		m.hlsPollInterval = 15 * time.Millisecond
		m.diskCheckInterval = 50 * time.Millisecond
		m.reconnectWait = 20 * time.Millisecond
	}
	configureStaging(mgr1)

	// Phase 1: record staged part-001, then invoke fast restart handoff (StopRecordingsForRestart).
	if _, err := mgr1.StartRecording(context.Background(), 6099); err != nil {
		t.Fatalf("mgr1.StartRecording: %v", err)
	}
	select {
	case <-seg1Written:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for pre-restart seg2 fetch")
	}
	// Wait briefly until part-001.mp4.part is non-empty on SSD staging.
	itemKey := "bilibili:live:6099:1794024099"
	stagedPart1 := StagingPartPath(stagingRoot, itemKey, "part-001.mp4.part")
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if fi, err := os.Stat(stagedPart1); err == nil && fi.Size() > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := mgr1.StopRecordingsForRestart(5 * time.Second); err != nil {
		t.Fatalf("StopRecordingsForRestart: %v", err)
	}
	waitUntilRoomIdle(t, mgr1, "6099", 5*time.Second)

	// Verify deferred restart handoff kept staged part-001 intact on SSD, unregistered in-memory
	// tracking, persisted PendingParts without convert_failed, and did NOT convert part-001 yet.
	if fi, err := os.Stat(stagedPart1); err != nil || fi.Size() == 0 {
		t.Fatalf("expected deferred staged part-001.mp4.part preserved on SSD, stat err=%v", err)
	}
	mgr1.mu.Lock()
	leftoverTracked := mgr1.trackedStagedPartCountLocked()
	mgr1.mu.Unlock()
	if leftoverTracked != 0 {
		t.Fatalf("expected stagedParts unregistered after StopRecordingsForRestart, got %d", leftoverTracked)
	}
	preItem, ok, err := lib.GetItem(itemKey)
	if err != nil || !ok {
		t.Fatalf("GetItem after restart stop: ok=%v err=%v", ok, err)
	}
	if len(preItem.PendingParts) != 1 || preItem.PendingParts[0] != "part-001.mp4.part" || len(preItem.Media) != 0 {
		t.Fatalf("unexpected pre-restart item state: pending=%v media=%+v", preItem.PendingParts, preItem.Media)
	}
	if preItem.Live == nil || preItem.Live.StopReason != "app_closed" {
		t.Fatalf("expected StopReason=app_closed, got %+v", preItem.Live)
	}
	for _, inc := range preItem.Live.Incidents {
		if inc.Kind == library.LiveIncidentConvertFailed {
			t.Fatalf("unexpected convert_failed on fast restart handoff: %+v", inc)
		}
	}

	// Phase 2: simulate restart with fresh Manager; start resumed active session (staged part-002)
	// FIRST, then run RecoverOrphanParts + sweepOrphanStaging concurrently while part-002 is live!
	phase.Store(2)
	client2 := newTestLiveHTTPClient(srv.URL)
	liveCfg := settings.Default(cacheDir).Live
	mgr2 := NewManager(lib, subMgr, client2, liveCfg, nil, nil)
	configureStaging(mgr2)
	t.Cleanup(mgr2.Stop)

	if _, err := mgr2.StartRecording(context.Background(), 6099); err != nil {
		t.Fatalf("mgr2.StartRecording (resumed): %v", err)
	}
	select {
	case <-seg3Written:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for resumed session seg3 fetch")
	}
	stagedPart2 := StagingPartPath(stagingRoot, itemKey, "part-002.mp4.part")
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if fi, err := os.Stat(stagedPart2); err == nil && fi.Size() > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if fi, err := os.Stat(stagedPart2); err != nil || fi.Size() == 0 {
		t.Fatalf("expected resumed part-002.mp4.part staged on SSD, err=%v", err)
	}

	// Run orphan recovery + orphan staging sweep WHILE resumed session owns part-002.mp4.part!
	mgr2.RecoverOrphanParts()
	mgr2.sweepOrphanStaging(context.Background())

	// part-001 must already be finalized on HDD and removed from SSD; part-002 must still be intact on SSD!
	assertProgressiveMP4(t, filepath.Join(preItem.ItemDir, "part-001.mp4"))
	if _, err := os.Stat(stagedPart1); !os.IsNotExist(err) {
		t.Fatalf("expected recovered staged part-001.mp4.part removed, stat err=%v", err)
	}
	if fi, err := os.Stat(stagedPart2); err != nil || fi.Size() == 0 {
		t.Fatalf("active staged part-002.mp4.part must NOT be touched by recovery or sweep, err=%v", err)
	}

	// Phase 3: finish resumed stream cleanly and assert complete ordered [part-001.mp4, part-002.mp4].
	phase.Store(3)
	allowEndMu.Do(func() { close(allowEnd) })
	waitUntilRoomIdle(t, mgr2, "6099", 8*time.Second)

	finalItem, ok, err := lib.GetItem(itemKey)
	if err != nil || !ok {
		t.Fatalf("GetItem final: ok=%v err=%v", ok, err)
	}
	if finalItem.Status != "complete" || len(finalItem.PendingParts) != 0 {
		t.Fatalf("expected complete item with empty PendingParts, got status=%q pending=%v", finalItem.Status, finalItem.PendingParts)
	}
	if len(finalItem.Media) != 2 || finalItem.Media[0].Path != "part-001.mp4" || finalItem.Media[1].Path != "part-002.mp4" {
		t.Fatalf("expected ordered [part-001.mp4 part-002.mp4], got %+v", finalItem.Media)
	}
	assertProgressiveMP4(t, filepath.Join(finalItem.ItemDir, "part-002.mp4"))
	if _, err := os.Stat(StagingDirForItem(stagingRoot, itemKey)); !os.IsNotExist(err) {
		t.Fatalf("expected staging hash subdir pruned after finalization, stat err=%v", err)
	}
}

func TestSweepOrphanStagingProtectsPostScanCreationRecoveringDirsAndOver200LiveItems(t *testing.T) {
	t.Parallel()
	mgr, lib, _, _, cacheDir := setupLiveTestHarness(t, http.NotFoundHandler())
	stagingRoot := LiveStagingRoot(filepath.Join(t.TempDir(), "data"))
	mgr.SetStagingRoot(stagingRoot)
	mgr.SetStagingSweepAllowed(true)

	createLive := func(idx int, pending []string) library.ItemMetadata {
		id := fmt.Sprintf("9001:%04d", idx)
		dir := filepath.Join(cacheDir, "bilibili", "19001", "lives", fmt.Sprintf("live_%04d", idx))
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		saved, err := lib.SaveLiveItem(dir, library.ItemMetadata{
			Version:      1,
			Site:         "bilibili",
			Kind:         "live",
			ID:           id,
			Status:       "partial",
			Title:        fmt.Sprintf("Bulk Live %04d", idx),
			Author:       library.ItemAuthor{Site: "bilibili", Mid: 19001, Name: "BulkHost"},
			PendingParts: pending,
			Live:         &library.LiveRecordingInfo{RoomID: 9001},
		})
		if err != nil {
			t.Fatalf("SaveLiveItem(%d): %v", idx, err)
		}
		return saved
	}
	writeStaged := func(itemKey, rel string) string {
		p := StagingPartPath(stagingRoot, itemKey, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("staged-payload"), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}

	// (a) Over 200 live items: item #205 has a valid staged PendingPart and must NEVER
	// be skipped by OFFSET pagination drift even when earlier items exist/are deleted.
	var item205 library.ItemMetadata
	for i := 1; i <= 210; i++ {
		var pending []string
		if i == 205 {
			pending = []string{"part-001.mp4.part"}
		}
		saved := createLive(i, pending)
		if i == 205 {
			item205 = saved
		}
	}
	staged205 := writeStaged(item205.ItemKey, "part-001.mp4.part")

	// (b) Existing hash subdir with a dead orphan part-001.mp4.part, AND during sweep
	// (after disk candidate scan, before ListLiveStagingRefs) a new session writes a
	// convert_failed PendingPart part-002.mp4.part into that SAME hash subdir and exits.
	// Neither part-002.mp4.part nor its parent dir may be deleted; ONLY dead part-001 is swept.
	raceItem := createLive(999, nil)
	deadOrphanInSameDir := writeStaged(raceItem.ItemKey, "part-001.mp4.part")
	var postScanPart string

	// (c) Recovering dir whose DB PendingParts was already cleared by commitRecoveredPart
	// while its itemDir is still marked recovering in liveDirCoord.
	recItem := createLive(998, nil)
	stagedRec := writeStaged(recItem.ItemKey, "part-001.mp4.part")
	releaseRec, ok := mgr.acquireRecoverDir(recItem.ItemDir)
	if !ok {
		t.Fatal("acquireRecoverDir failed unexpectedly")
	}
	mgr.mu.Lock()
	mgr.testAfterSweepDiskScan = func() {
		// Simulate a session creating part-002.mp4.part after disk scan and ending with convert_failed.
		_, err := lib.SaveLiveItem(raceItem.ItemDir, library.ItemMetadata{
			Version:      1,
			Site:         "bilibili",
			Kind:         "live",
			ID:           raceItem.ID,
			Status:       "partial",
			Title:        raceItem.Title,
			Author:       raceItem.Author,
			PendingParts: []string{"part-002.mp4.part"},
			Live:         &library.LiveRecordingInfo{RoomID: 9001},
		})
		if err != nil {
			t.Errorf("SaveLiveItem post-scan: %v", err)
		}
		postScanPart = writeStaged(raceItem.ItemKey, "part-002.mp4.part")
	}
	mgr.mu.Unlock()
	t.Cleanup(func() {
		releaseRec()
		mgr.mu.Lock()
		mgr.testAfterSweepDiskScan = nil
		mgr.mu.Unlock()
	})

	mgr.sweepOrphanStaging(context.Background())

	if _, err := os.Stat(deadOrphanInSameDir); !os.IsNotExist(err) {
		t.Fatalf("expected unreferenced dead orphan part-001 removed, stat err=%v", err)
	}
	if _, err := os.Stat(postScanPart); err != nil {
		t.Fatalf("post-scan PendingPart part-002 in same hash dir was wrongly deleted: err=%v", err)
	}
	if _, err := os.Stat(staged205); err != nil {
		t.Fatalf("live item #205 (>200 items) staged PendingPart was wrongly deleted: err=%v", err)
	}
	if _, err := os.Stat(stagedRec); err != nil {
		t.Fatalf("recoveringDirs staged file was wrongly deleted: err=%v", err)
	}
}

func TestFLVAsyncWriterFatalDiskAndHardFloorErrorsOverrideStreamCloseAndRollover(t *testing.T) {
	t.Parallel()

	t.Run("MidStreamStagingHardFloorReturnsStorageAndDoesNotBlacklistHost", func(t *testing.T) {
		// Stream 1 GOP (~35 frames) then hold the TCP connection open until client closes it.
		flvBytes := buildSyntheticFLVBytes(t, "avc", 40)
		var stagingFree atomic.Uint64
		stagingFree.Store(12 << 30)
		firstChunkSent := make(chan struct{})
		var sentOnce sync.Once

		mgr, lib, base := regressionRecorder(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "video/x-flv")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(flvBytes)
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			sentOnce.Do(func() { close(firstChunkSent) })
			// Hold connection open while client is blocked reading next FLV tag.
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
			}
		}))

		stagingRoot := LiveStagingRoot(filepath.Join(t.TempDir(), "data"))
		mgr.SetStagingRoot(stagingRoot)
		mgr.minFreeBytes = defaultMinFreeBytes
		mgr.diskCheckInterval = 20 * time.Millisecond
		cleanStaging := cleanLiveDirKey(stagingRoot)
		mgr.freeBytesFunc = func(dir string) (uint64, error) {
			k := cleanLiveDirKey(dir)
			if k == cleanStaging || strings.HasPrefix(k, cleanStaging+string(filepath.Separator)) {
				return stagingFree.Load(), nil
			}
			return 20 << 30, nil
		}

		sess := regressionLiveSession(t, lib)
		spec := site.BilibiliLiveTransport(true)
		var conn *activeFLVConn
		defer func() {
			if conn != nil {
				_ = conn.Close()
			}
		}()

		partPath := StagingPartPath(stagingRoot, sess.itemMeta.ItemKey, "part-001.mp4.part")
		mgr.registerStagedPart(partPath, sess.itemDir, "vol:hdd-test")
		defer mgr.unregisterStagedPart(partPath)

		go func() {
			select {
			case <-firstChunkSent:
			case <-time.After(3 * time.Second):
				return
			}
			// Wait a moment so WritePart is blocked reading TCP, then drop staging free < 1 GiB hard floor.
			time.Sleep(40 * time.Millisecond)
			stagingFree.Store(512 << 20)
		}()

		_, err := mgr.recordFLVPartWithTransport(context.Background(), sess, spec, []string{base + "/live.flv"}, &conn, partPath)
		if err == nil || site.KindOf(err) != site.ErrKindStorage {
			t.Fatalf("expected ErrKindStorage when staging hits <1 GiB hard floor mid-stream, got %v (kind=%q)", err, site.KindOf(err))
		}
		mgr.mu.Lock()
		failedCount := len(sess.failedHosts) + len(mgr.failedHosts)
		mgr.mu.Unlock()
		if failedCount > 0 {
			t.Fatalf("healthy CDN host must NOT be blacklisted on local storage hard-floor stop: sess=%v mgr=%v", sess.failedHosts, mgr.failedHosts)
		}
	})

	t.Run("CloseAndWaitFsyncErrorOverridesSegmentRollover", func(t *testing.T) {
		// Construct exact 2-chunk FLV: chunk1 triggers initial GOP sync #1 (succeeds),
		// chunk2 triggers codec_cfg rollover + CloseAndWait sync #2 (fails with injectedErr).
		vps := mustHex(t, testHEVCVPSHex)
		sps1 := mustHex(t, testHEVCSPS1Hex)
		sps2 := mustHex(t, testHEVCSPS2Hex)
		pps := mustHex(t, testHEVCPPSHex)
		idr := mustHex(t, testHEVCIDRHex)
		trail := mustHex(t, testHEVCTrailHex)

		fb1 := newFLVBuilder(0x05)
		fb1.writeAACConfig(0, testAACConfig48kStereo)
		fb1.writeClassicVideoConfig(0, flvVideoCodecHEVC, buildHEVCDecConfBytes(t, vps, sps1, pps, 4))
		audioTS := uint32(0)
		for i := 0; i <= 31; i++ {
			vTS := uint32(i * 33)
			for audioTS <= vTS {
				fb1.writeAACFrame(audioTS, testAACSilentFrame)
				audioTS += 21
			}
			key := i == 0 || i == 31
			nalu := trail
			if key {
				nalu = idr
			}
			fb1.writeClassicVideoFrame(vTS, flvVideoCodecHEVC, key, 0, packLengthPrefixedNALUs(4, nalu))
		}
		chunk1 := append([]byte(nil), fb1.buf.Bytes()...)

		fb2 := &flvBuilder{}
		for i := 32; i < 45; i++ {
			vTS := uint32(i * 33)
			for audioTS <= vTS {
				fb2.writeAACFrame(audioTS, testAACSilentFrame)
				audioTS += 21
			}
			fb2.writeClassicVideoFrame(vTS, flvVideoCodecHEVC, false, 0, packLengthPrefixedNALUs(4, trail))
		}
		fb2.writeClassicVideoConfig(45*33, flvVideoCodecHEVC, buildHEVCDecConfBytes(t, vps, sps2, pps, 4))
		fb2.writeClassicVideoFrame(45*33, flvVideoCodecHEVC, true, 0, packLengthPrefixedNALUs(4, idr))
		chunk2 := append([]byte(nil), fb2.buf.Bytes()...)

		firstSyncDone := make(chan struct{})
		var firstSyncOnce sync.Once
		mgr, lib, base := regressionRecorder(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "video/x-flv")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(chunk1)
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			select {
			case <-firstSyncDone:
			case <-time.After(2 * time.Second):
			}
			_, _ = w.Write(chunk2)
		}))
		mgr.checkpointInterval = 5 * time.Second

		injectedErr := errors.New("simulated fsync failure on rollover flush")
		var syncCount atomic.Int32
		mgr.flvSyncFunc = func(target PartTarget) error {
			n := syncCount.Add(1)
			if n == 1 {
				err := target.Sync()
				firstSyncOnce.Do(func() { close(firstSyncDone) })
				return err
			}
			return injectedErr
		}

		sess := regressionLiveSession(t, lib)
		spec := site.BilibiliLiveTransport(true)
		var conn *activeFLVConn
		defer func() {
			if conn != nil {
				_ = conn.Close()
			}
		}()

		partPath := filepath.Join(sess.itemDir, "part-001.mp4.part")
		_, err := mgr.recordFLVPartWithTransport(context.Background(), sess, spec, []string{base + "/live.flv"}, &conn, partPath)
		if !errors.Is(err, injectedErr) {
			t.Fatalf("expected CloseAndWait fsync error to override errSegmentRollover, got %v", err)
		}
		if errors.Is(err, errSegmentRollover) {
			t.Fatalf("failed rollover flush must NOT return errSegmentRollover: %v", err)
		}
		mgr.mu.Lock()
		failedCount := len(sess.failedHosts) + len(mgr.failedHosts)
		mgr.mu.Unlock()
		if failedCount > 0 {
			t.Fatalf("healthy CDN host must NOT be blacklisted on local fsync error: sess=%v mgr=%v", sess.failedHosts, mgr.failedHosts)
		}
	})
}
