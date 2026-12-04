package live

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/subscription"
)

func TestBilibiliLiveMultiAccountSubFallbackAndEmptyUpstream(t *testing.T) {
	const (
		uidA      = int64(410001)
		uidB      = int64(410002)
		uidNoName = int64(410003)
		roomA     = int64(94101)
		roomB     = int64(94102)
		liveSince = int64(1794030000)
	)
	initBytes, fragBytes := splitSyntheticHLSInitAndFrag(t)
	var srvURL string
	mux := http.NewServeMux()
	mux.HandleFunc("/room/v1/Room/get_status_info_by_uids", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				strconv.FormatInt(uidA, 10): map[string]any{
					"uid": uidA, "room_id": roomA, "live_status": 1, "live_time": liveSince,
					"title": "合成直播甲", "uname": "", "face": "",
				},
				strconv.FormatInt(uidB, 10): map[string]any{
					"uid": uidB, "room_id": roomB, "live_status": 1, "live_time": liveSince,
					"title": "合成直播乙", "uname": "", "face": "",
				},
				strconv.FormatInt(uidNoName, 10): map[string]any{
					"uid": uidNoName, "room_id": 94103, "live_status": 0, "live_time": 0,
					"title": "未开播", "uname": "", "face": "",
				},
			},
		})
	})
	mux.HandleFunc("/room/v1/Room/room_init", func(w http.ResponseWriter, r *http.Request) {
		id, _ := strconv.ParseInt(r.URL.Query().Get("id"), 10, 64)
		uid := uidA
		if id == roomB {
			uid = uidB
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{"room_id": id, "uid": uid, "live_status": 1, "live_time": liveSince},
		})
	})
	mux.HandleFunc("/xlive/web-room/v2/index/getRoomPlayInfo", func(w http.ResponseWriter, r *http.Request) {
		id, _ := strconv.ParseInt(r.URL.Query().Get("room_id"), 10, 64)
		uid := uidA
		if id == roomB {
			uid = uidB
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"room_id": id, "uid": uid, "live_status": 1,
				"playurl_info": map[string]any{"playurl": map[string]any{"stream": []map[string]any{{
					"protocol_name": "http_hls",
					"format": []map[string]any{{"format_name": "fmp4", "codec": []map[string]any{{
						"codec_name": "avc", "current_qn": 10000, "base_url": "/hls/index.m3u8",
						"url_info": []map[string]any{{"host": srvURL, "extra": ""}},
					}}}},
				}}}},
			},
		})
	})
	mux.HandleFunc("/hls/", func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, ".mp4"):
			_, _ = w.Write(initBytes)
		case strings.HasSuffix(r.URL.Path, ".m4s"):
			_, _ = w.Write(fragBytes)
		default:
			_, _ = fmt.Fprint(w, "#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:1\n#EXT-X-MAP:URI=\"/hls/init.mp4\"\n#EXTINF:1.0,\n/hls/seg1.m4s\n")
		}
	})

	mgr, lib, subMgr, srv, _ := setupLiveTestHarness(t, mux)
	srvURL = srv.URL

	// Single multi-account subscription with distinct per-account names/faces, plus a 3rd account with blank acc.Name.
	if _, err := subMgr.Create("合成创作者分组", "", []subscription.AccountRef{
		{Site: "bilibili", UID: strconv.FormatInt(uidA, 10), Name: "合成主播甲", Face: "https://i0.hdslb.com/bfs/face/synth_a.jpg"},
		{Site: "bilibili", UID: strconv.FormatInt(uidB, 10), Name: "合成主播乙", Face: "https://i0.hdslb.com/bfs/face/synth_b.jpg"},
		{Site: "bilibili", UID: strconv.FormatInt(uidNoName, 10), Name: "", Face: ""},
	}, subscription.SubRules{AutoRecord: true}); err != nil {
		t.Fatalf("create subscription: %v", err)
	}

	// Verify collectBilibiliRefreshTargets assigns per-account identity without leaking sibling names.
	subs, err := subMgr.List()
	if err != nil {
		t.Fatalf("list subs: %v", err)
	}
	_, subByUID, _ := collectBilibiliRefreshTargets(subs, nil, false)
	if subByUID[uidA].Uname != "合成主播甲" || subByUID[uidA].Face != "https://i0.hdslb.com/bfs/face/synth_a.jpg" {
		t.Fatalf("subByUID[uidA] = (%q, %q), want (合成主播甲, synth_a)", subByUID[uidA].Uname, subByUID[uidA].Face)
	}
	if subByUID[uidB].Uname != "合成主播乙" || subByUID[uidB].Face != "https://i0.hdslb.com/bfs/face/synth_b.jpg" {
		t.Fatalf("subByUID[uidB] = (%q, %q), want (合成主播乙, synth_b)", subByUID[uidB].Uname, subByUID[uidB].Face)
	}
	if subByUID[uidNoName].Uname != "" || subByUID[uidNoName].Face != "" {
		t.Fatalf("subByUID[uidNoName] leaked sibling/group identity: (%q, %q)", subByUID[uidNoName].Uname, subByUID[uidNoName].Face)
	}

	ctx := context.Background()
	rooms, err := mgr.RefreshForAccounts(ctx, []int64{uidA, uidB})
	if err != nil {
		t.Fatalf("RefreshForAccounts: %v", err)
	}
	defer func() {
		_, _ = mgr.StopRecording(roomA)
		_, _ = mgr.StopRecording(roomB)
	}()

	gotRooms := make(map[int64]RoomState, len(rooms))
	for _, r := range rooms {
		gotRooms[r.UID] = r
	}
	if gotRooms[uidA].Uname != "合成主播甲" || gotRooms[uidA].Face != "https://i0.hdslb.com/bfs/face/synth_a.jpg" {
		t.Fatalf("roomA state = (%q, %q), want (合成主播甲, synth_a)", gotRooms[uidA].Uname, gotRooms[uidA].Face)
	}
	if gotRooms[uidB].Uname != "合成主播乙" || gotRooms[uidB].Face != "https://i0.hdslb.com/bfs/face/synth_b.jpg" {
		t.Fatalf("roomB state = (%q, %q), want (合成主播乙, synth_b)", gotRooms[uidB].Uname, gotRooms[uidB].Face)
	}

	// Verify persisted library items and feed rows have each account's real name and face.
	for _, tc := range []struct {
		roomID int64
		name   string
		face   string
	}{
		{roomA, "合成主播甲", "https://i0.hdslb.com/bfs/face/synth_a.jpg"},
		{roomB, "合成主播乙", "https://i0.hdslb.com/bfs/face/synth_b.jpg"},
	} {
		key := library.CanonicalItemKey("bilibili", "live", fmt.Sprintf("%d:%d", tc.roomID, liveSince))
		meta, ok, gErr := lib.GetItemMetaOnly(key)
		if gErr != nil || !ok {
			t.Fatalf("GetItemMetaOnly(%s): ok=%v err=%v", key, ok, gErr)
		}
		if meta.Author.Name != tc.name || meta.Author.Face != tc.face {
			t.Fatalf("library item %s author = (%q, %q), want (%q, %q)", key, meta.Author.Name, meta.Author.Face, tc.name, tc.face)
		}
		page, fErr := lib.FeedPage(library.FeedPageRequest{Site: "bilibili", Kind: "live", Limit: 20})
		if fErr != nil {
			t.Fatalf("FeedPage: %v", fErr)
		}
		foundFeed := false
		for _, fe := range page.Items {
			if fe.FeedKey == key {
				foundFeed = true
				if fe.AuthorName != tc.name || fe.AuthorFace != tc.face {
					t.Fatalf("feed_items %s author = (%q, %q), want (%q, %q)", key, fe.AuthorName, fe.AuthorFace, tc.name, tc.face)
				}
			}
		}
		if !foundFeed {
			t.Fatalf("feed entry missing for %s", key)
		}
	}
}

func TestBilibiliLiveStatusWithTTLPreservesNonPlaceholderAuthor(t *testing.T) {
	const uid = int64(410010)
	var callCount atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/room/v1/Room/get_status_info_by_uids", func(w http.ResponseWriter, r *http.Request) {
		n := callCount.Add(1)
		uname, face := "合成主播丙", "https://i0.hdslb.com/bfs/face/synth_c.jpg"
		if n >= 2 {
			uname, face = "", ""
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				strconv.FormatInt(uid, 10): map[string]any{
					"uid": uid, "room_id": 94110, "live_status": 1, "live_time": 1794031000,
					"title": "缓存保底测试", "uname": uname, "face": face,
				},
			},
		})
	})

	mgr, _, _, _, _ := setupLiveTestHarness(t, mux)
	curTime := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	mgr.SetNowFunc(func() time.Time { return curTime })

	ctx := context.Background()
	st1, err := mgr.Status(ctx, []int64{uid})
	if err != nil {
		t.Fatalf("Status #1: %v", err)
	}
	if st1[uid].Uname != "合成主播丙" || st1[uid].Face != "https://i0.hdslb.com/bfs/face/synth_c.jpg" {
		t.Fatalf("Status #1 = (%q, %q), want (合成主播丙, synth_c)", st1[uid].Uname, st1[uid].Face)
	}

	// Expire TTL and verify blank upstream response preserves cached real name and face.
	curTime = curTime.Add(statusCacheTTL + 5*time.Second)
	st2, err := mgr.Status(ctx, []int64{uid})
	if err != nil {
		t.Fatalf("Status #2: %v", err)
	}
	if st2[uid].Uname != "合成主播丙" || st2[uid].Face != "https://i0.hdslb.com/bfs/face/synth_c.jpg" {
		t.Fatalf("Status #2 clobbered cached identity: got (%q, %q), want (合成主播丙, synth_c)", st2[uid].Uname, st2[uid].Face)
	}
}

func TestBilibiliLiveOpenRoomFallbackChainAndResumedRecordingRepair(t *testing.T) {
	const (
		uidLib      = int64(410020)
		roomLib     = int64(94120)
		uidUnknown  = int64(410021)
		roomUnknown = int64(94121)
		uidResume   = int64(410022)
		roomResume  = int64(94122)
		liveSince   = int64(1794032000)
	)
	initBytes, fragBytes := splitSyntheticHLSInitAndFrag(t)
	var srvURL string
	mux := http.NewServeMux()
	mux.HandleFunc("/room/v1/Room/get_status_info_by_uids", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				strconv.FormatInt(uidLib, 10): map[string]any{
					"uid": uidLib, "room_id": roomLib, "live_status": 1, "live_time": liveSince,
					"title": "库内回退直播", "uname": "", "face": "",
				},
				strconv.FormatInt(uidUnknown, 10): map[string]any{
					"uid": uidUnknown, "room_id": roomUnknown, "live_status": 1, "live_time": liveSince,
					"title": "未知主播直播", "uname": "", "face": "",
				},
				strconv.FormatInt(uidResume, 10): map[string]any{
					"uid": uidResume, "room_id": roomResume, "live_status": 1, "live_time": liveSince,
					"title": "续录修复直播", "uname": "", "face": "",
				},
			},
		})
	})
	mux.HandleFunc("/room/v1/Room/room_init", func(w http.ResponseWriter, r *http.Request) {
		id, _ := strconv.ParseInt(r.URL.Query().Get("id"), 10, 64)
		var uid int64
		switch id {
		case roomLib:
			uid = uidLib
		case roomUnknown:
			uid = uidUnknown
		case roomResume:
			uid = uidResume
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{"room_id": id, "uid": uid, "live_status": 1, "live_time": liveSince},
		})
	})
	mux.HandleFunc("/xlive/web-room/v2/index/getRoomPlayInfo", func(w http.ResponseWriter, r *http.Request) {
		id, _ := strconv.ParseInt(r.URL.Query().Get("room_id"), 10, 64)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"room_id": id, "uid": uidResume, "live_status": 1,
				"playurl_info": map[string]any{"playurl": map[string]any{"stream": []map[string]any{{
					"protocol_name": "http_hls",
					"format": []map[string]any{{"format_name": "fmp4", "codec": []map[string]any{{
						"codec_name": "avc", "current_qn": 10000, "base_url": "/hls/index.m3u8",
						"url_info": []map[string]any{{"host": srvURL, "extra": ""}},
					}}}},
				}}}},
			},
		})
	})
	mux.HandleFunc("/hls/", func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, ".mp4"):
			_, _ = w.Write(initBytes)
		case strings.HasSuffix(r.URL.Path, ".m4s"):
			_, _ = w.Write(fragBytes)
		default:
			_, _ = fmt.Fprint(w, "#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:1\n#EXT-X-MAP:URI=\"/hls/init.mp4\"\n#EXTINF:1.0,\n/hls/seg1.m4s\n")
		}
	})

	mgr, lib, subMgr, srv, _ := setupLiveTestHarness(t, mux)
	srvURL = srv.URL
	ctx := context.Background()

	// Seed a cached video for unsubscribed uidLib so OpenRoom can recover its author from the library.
	vidDir := filepath.Join(lib.CacheDir(), "bilibili", strconv.FormatInt(uidLib, 10), "video_BV1synth0001")
	if err := os.MkdirAll(vidDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vidDir, "P01.mp4"), []byte("synth-mp4"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := lib.SaveItem(vidDir, library.ItemMetadata{
		Version: 1, ID: "BV1synth0001", Site: "bilibili", Kind: "video", Status: "complete",
		Title: "历史视频", PubTs: liveSince - 3600,
		Author: library.ItemAuthor{Mid: uidLib, Name: "合成库内主播", Face: "https://i0.hdslb.com/bfs/face/synth_lib.jpg"},
		Media:  []library.MediaFile{{Path: "P01.mp4", Role: "video", Bytes: int64(len("synth-mp4"))}},
	}); err != nil {
		t.Fatalf("SaveItem: %v", err)
	}

	stLib, err := mgr.OpenRoom(ctx, roomLib)
	if err != nil {
		t.Fatalf("OpenRoom(roomLib): %v", err)
	}
	if stLib.Uname != "合成库内主播" || stLib.Face != "https://i0.hdslb.com/bfs/face/synth_lib.jpg" {
		t.Fatalf("OpenRoom(roomLib) = (%q, %q), want (合成库内主播, synth_lib)", stLib.Uname, stLib.Face)
	}

	// Completely unknown unsubscribed creator still falls back to "UID <uid>" as last resort.
	stUnknown, err := mgr.OpenRoom(ctx, roomUnknown)
	if err != nil {
		t.Fatalf("OpenRoom(roomUnknown): %v", err)
	}
	if stUnknown.Uname != fmt.Sprintf("UID %d", uidUnknown) {
		t.Fatalf("OpenRoom(roomUnknown).Uname = %q, want UID %d", stUnknown.Uname, uidUnknown)
	}

	// Seed an existing placeholder live item for uidResume, subscribe with real name, then resume recording.
	resumeDir := filepath.Join(lib.CacheDir(), "bilibili", strconv.FormatInt(uidResume, 10), "lives", fmt.Sprintf("%d-%d", roomResume, liveSince))
	if err := os.MkdirAll(resumeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(resumeDir, "part-001.mp4"), []byte("synth-live"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := lib.SaveLiveItem(resumeDir, library.ItemMetadata{
		Version: 1, ID: fmt.Sprintf("live:%d:%d", roomResume, liveSince), Site: "bilibili", Kind: "live", Status: "partial",
		Title: "续录修复直播", PubTs: liveSince,
		Author: library.ItemAuthor{Mid: uidResume, Name: fmt.Sprintf("UID %d", uidResume), Face: ""},
		Media:  []library.MediaFile{{Path: "part-001.mp4", Role: "live_segment", Bytes: int64(len("synth-live"))}},
		Live:   &library.LiveRecordingInfo{RoomID: roomResume, LiveSince: liveSince, StartedAt: "2026-12-01T10:00:00Z"},
	}); err != nil {
		t.Fatalf("seed placeholder live item: %v", err)
	}
	if _, err := subMgr.Create("续录订阅", "", []subscription.AccountRef{
		{Site: "bilibili", UID: strconv.FormatInt(uidResume, 10), Name: "合成续录主播", Face: "https://i0.hdslb.com/bfs/face/synth_resume.jpg"},
	}, subscription.SubRules{}); err != nil {
		t.Fatalf("create sub for resume: %v", err)
	}

	resumedState, err := mgr.StartRecording(ctx, roomResume)
	if err != nil {
		t.Fatalf("StartRecording(roomResume): %v", err)
	}
	defer func() { _, _ = mgr.StopRecording(roomResume) }()

	if resumedState.Uname != "合成续录主播" || resumedState.Face != "https://i0.hdslb.com/bfs/face/synth_resume.jpg" {
		t.Fatalf("resumed RoomState = (%q, %q), want (合成续录主播, synth_resume)", resumedState.Uname, resumedState.Face)
	}
	resumeKey := library.CanonicalItemKey("bilibili", "live", fmt.Sprintf("%d:%d", roomResume, liveSince))
	savedMeta, ok, err := lib.GetItemMetaOnly(resumeKey)
	if err != nil || !ok {
		t.Fatalf("GetItemMetaOnly(resume): ok=%v err=%v", ok, err)
	}
	if savedMeta.Author.Name != "合成续录主播" || savedMeta.Author.Face != "https://i0.hdslb.com/bfs/face/synth_resume.jpg" {
		t.Fatalf("resumed library item author = (%q, %q), want (合成续录主播, synth_resume)", savedMeta.Author.Name, savedMeta.Author.Face)
	}
	page, err := lib.FeedPage(library.FeedPageRequest{Site: "bilibili", Kind: "live", Limit: 20})
	if err != nil {
		t.Fatalf("FeedPage: %v", err)
	}
	found := false
	for _, fe := range page.Items {
		if fe.FeedKey == resumeKey {
			found = true
			if fe.AuthorName != "合成续录主播" || fe.AuthorFace != "https://i0.hdslb.com/bfs/face/synth_resume.jpg" {
				t.Fatalf("resumed feed row author = (%q, %q), want (合成续录主播, synth_resume)", fe.AuthorName, fe.AuthorFace)
			}
		}
	}
	if !found {
		t.Fatalf("resumed feed row missing for %s", resumeKey)
	}
}
