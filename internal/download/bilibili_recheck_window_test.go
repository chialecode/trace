package download

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/site/bilibili"
)

func TestBilibiliInitialCacheAndSupplementDoNotStampRecheckedAt(t *testing.T) {
	t.Parallel()
	videoM4S, err := BuildSyntheticVideoM4S(60, 30)
	if err != nil {
		t.Fatal(err)
	}
	audioM4S, err := BuildSyntheticAudioM4S(94)
	if err != nil {
		t.Fatal(err)
	}

	var srvURL string
	mux := http.NewServeMux()
	mux.HandleFunc("/x/web-interface/wbi/view", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"bvid":     "BV1noRec29801",
				"aid":      298001,
				"title":    "初次缓存不伪记 RecheckedAt",
				"desc":     "简介",
				"pubdate":  time.Now().UTC().Add(-1 * time.Hour).Unix(),
				"duration": 2,
				"owner":    map[string]any{"mid": 29801, "name": "UP298"},
				"pages": []map[string]any{
					{"cid": 298101, "page": 1, "part": "P1", "duration": 2},
				},
			},
		})
	})
	mux.HandleFunc("/x/player/wbi/playurl", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"accept_quality": []int{80},
				"dash": map[string]any{
					"duration": 2,
					"video": []map[string]any{
						{"id": 80, "codecid": 7, "codecs": "avc1", "width": 1920, "height": 1080, "bandwidth": 3000000, "baseUrl": srvURL + "/stream/v80.m4s"},
					},
					"audio": []map[string]any{
						{"id": 30280, "codecs": "mp4a.40.2", "bandwidth": 192000, "baseUrl": srvURL + "/stream/a192.m4s"},
					},
				},
			},
		})
	})
	mux.HandleFunc("/x/player/wbi/v2", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"bvid":        "BV1noRec29801",
				"cid":         298101,
				"subtitle":    map[string]any{"subtitles": []any{}},
				"view_points": []map[string]any{{"type": 2, "from": 0, "to": 2, "content": "开场"}},
			},
		})
	})
	mux.HandleFunc("/stream/v80.m4s", func(w http.ResponseWriter, r *http.Request) {
		serveRangedBytes(w, r, "video/mp4", videoM4S)
	})
	mux.HandleFunc("/stream/a192.m4s", func(w http.ResponseWriter, r *http.Request) {
		serveRangedBytes(w, r, "audio/mp4", audioM4S)
	})

	mgr, libStore, srv := setupDownloadEnv(t, mux, 2)
	srvURL = srv.URL
	cfg := mgr.dlSettings
	cfg.SaveCover = false
	cfg.SaveDanmaku = false
	cfg.SaveSubtitles = false
	mgr.UpdateSettings(cfg)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := mgr.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer mgr.Stop()

	// Step 1: Initial cache records Available.ProbedAt only, NOT RecheckedAt / UpgradeCheckedAt.
	tasks, err := mgr.EnqueueVideo(ctx, VideoEnqueueRequest{BVID: "BV1noRec29801", Source: "auto"})
	if err != nil {
		t.Fatalf("EnqueueVideo: %v", err)
	}
	if err := mgr.WaitTasks(ctx, tasks[0].TaskID); err != nil {
		t.Fatalf("WaitTasks initial cache: %v", err)
	}

	initial, ok, err := libStore.GetItem("bilibili:video:BV1noRec29801")
	if err != nil || !ok {
		t.Fatalf("GetItem initial: ok=%v err=%v", ok, err)
	}
	if initial.CacheStandardVersion != library.BilibiliVideoStandardVersion {
		t.Fatalf("initial CacheStandardVersion = %d, want %d", initial.CacheStandardVersion, library.BilibiliVideoStandardVersion)
	}
	if initial.RecheckedAt != "" || initial.UpgradeCheckedAt != "" {
		t.Fatalf("initial cache must NOT stamp RecheckedAt/UpgradeCheckedAt, got rechecked=%q upgradeChecked=%q",
			initial.RecheckedAt, initial.UpgradeCheckedAt)
	}
	if len(initial.Parts) != 1 || initial.Parts[0].Available.ProbedAt == "" {
		t.Fatalf("initial cache must record Available.ProbedAt, got parts=%+v", initial.Parts)
	}
	origProbedAt := initial.Parts[0].Available.ProbedAt

	// Step 2: Supplement task (chapters/danmaku/subtitles only) must NOT stamp RecheckedAt or UpgradeCheckedAt.
	initial.CacheStandardVersion = 2
	initial.Parts[0].Chapters = nil
	initial.Parts[0].ChaptersChecked = false
	if _, err := libStore.SaveItem(initial.ItemDir, initial); err != nil {
		t.Fatal(err)
	}
	preDetail := &bilibili.VideoDetail{
		BVID:  "BV1noRec29801",
		AID:   298001,
		Title: "初次缓存不伪记 RecheckedAt",
		Desc:  "简介",
		Pages: []bilibili.VideoPage{{CID: 298101, Page: 1, Title: "P1", Duration: 2}},
	}
	supTask, err := mgr.CacheSupplementWithDetail(ctx, "BV1noRec29801", "queue", preDetail)
	if err != nil {
		t.Fatalf("CacheSupplementWithDetail: %v", err)
	}
	if err := mgr.WaitTasks(ctx, supTask.TaskID); err != nil {
		t.Fatalf("WaitTasks supplement: %v", err)
	}

	afterSup, ok, err := libStore.GetItem("bilibili:video:BV1noRec29801")
	if err != nil || !ok {
		t.Fatalf("GetItem after supplement: ok=%v err=%v", ok, err)
	}
	if afterSup.CacheStandardVersion != library.BilibiliVideoStandardVersion {
		t.Fatalf("after supplement CacheStandardVersion = %d, want %d", afterSup.CacheStandardVersion, library.BilibiliVideoStandardVersion)
	}
	if afterSup.RecheckedAt != "" || afterSup.UpgradeCheckedAt != "" {
		t.Fatalf("executeSupplementTask must NOT stamp RecheckedAt/UpgradeCheckedAt, got rechecked=%q upgradeChecked=%q",
			afterSup.RecheckedAt, afterSup.UpgradeCheckedAt)
	}
	if afterSup.Parts[0].Available.ProbedAt != origProbedAt {
		t.Fatalf("supplement changed ProbedAt from %q to %q", origProbedAt, afterSup.Parts[0].Available.ProbedAt)
	}
}

func serveRangedBytes(w http.ResponseWriter, r *http.Request, contentType string, data []byte) {
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Accept-Ranges", "bytes")
	if r.Header.Get("Range") != "" {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(data)-1, len(data)))
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(data)
		return
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	_, _ = w.Write(data)
}
