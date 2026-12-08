package service

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Eyevinn/mp4ff/mp4"
	"github.com/chialecode/trace/internal/appdirs"
	"github.com/chialecode/trace/internal/download"
	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/site/bilibili"
	"github.com/chialecode/trace/internal/storage"
)

func testLocations(t *testing.T) appdirs.Locations {
	t.Helper()
	tmp := t.TempDir()
	loc, err := appdirs.ResolveWithOptions(appdirs.Options{
		Channel:   "dev",
		ForceMode: "portable",
		DataDir:   filepath.Join(tmp, "trace-data"),
		CacheDir:  filepath.Join(tmp, "trace-cache"),
	})
	if err != nil {
		t.Fatal(err)
	}
	return loc
}

func TestBackendRefusesDataOfNewerTrace(t *testing.T) {
	t.Parallel()
	loc := testLocations(t)
	if err := appdirs.EnsureDirectories(loc); err != nil {
		t.Fatal(err)
	}
	settingsPath := filepath.Join(loc.DataDir, "settings.json")
	newer := []byte(`{"version": 2, "videoQuality": "a value this build does not know"}`)
	if err := os.WriteFile(settingsPath, newer, 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := NewBackend(Options{Locations: loc, Desktop: NewMockDesktop(), DisableBgWorkers: true})
	if !storage.IsNewerData(err) {
		t.Fatalf("expected the newer-data refusal, got %v", err)
	}
	got, _ := os.ReadFile(settingsPath)
	if string(got) != string(newer) {
		t.Fatal("settings.json of a newer TRACE was rewritten")
	}
	for _, name := range []string{"library.db", "updates.db", "ui-state.json"} {
		if _, err := os.Stat(filepath.Join(loc.DataDir, name)); !os.IsNotExist(err) {
			t.Fatalf("%s was created although the start was refused", name)
		}
	}
}

func TestBackendStampsAndRefusesNewerDatabase(t *testing.T) {
	t.Parallel()
	loc := testLocations(t)
	b, err := NewBackend(Options{Locations: loc, Desktop: NewMockDesktop(), DisableBgWorkers: true})
	if err != nil {
		t.Fatal(err)
	}
	b.Close()
	dbPath := filepath.Join(loc.DataDir, "library.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	var v int
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil || v != 2 {
		t.Fatalf("library.db user_version = %d (%v), want 2", v, err)
	}
	if _, err := db.Exec(`PRAGMA user_version = 9`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	if _, err := NewBackend(Options{Locations: loc, Desktop: NewMockDesktop(), DisableBgWorkers: true}); !storage.IsNewerData(err) {
		t.Fatalf("library.db of a newer TRACE: %v", err)
	}
}

func TestPauseForExitKeepsTasksPausedForRestart(t *testing.T) {
	t.Parallel()
	loc := testLocations(t)
	b, err := NewBackend(Options{Locations: loc, Desktop: NewMockDesktop(), DisableBgWorkers: true})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	db, err := sql.Open("sqlite", filepath.Join(loc.DataDir, "library.db"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Format(time.RFC3339)
	for _, row := range []struct{ id, status string }{{"t-run", "running"}, {"t-queue", "queued"}, {"t-done", "completed"}, {"t-user", "paused"}} {
		if _, err := db.Exec(`INSERT INTO download_tasks (task_id, site, kind, target_id, status, created_at, updated_at) VALUES (?, 'bilibili', 'video', ?, ?, ?, ?)`, row.id, row.id, row.status, now, now); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()

	if tasks, recs := b.ActiveWork(); tasks != 2 || recs != 0 {
		t.Fatalf("ActiveWork = %d, %d", tasks, recs)
	}
	b.PauseForExit()
	list, err := b.DownloadManager().ListTasks()
	if err != nil {
		t.Fatal(err)
	}
	for _, task := range list {
		switch task.TaskID {
		case "t-run", "t-queue":
			if task.Status != "paused" || task.PauseReason != "app_closed" || task.ErrorMessage != "已暂停（应用关闭）" {
				t.Fatalf("%s after exit: %+v", task.TaskID, task)
			}
		case "t-done":
			if task.Status != "completed" {
				t.Fatalf("completed task changed: %+v", task)
			}
		case "t-user":
			if task.Status != "paused" {
				t.Fatalf("paused task changed: %+v", task)
			}
		}
	}
	if tasks, _ := b.ActiveWork(); tasks != 0 {
		t.Fatalf("active tasks after exit: %d", tasks)
	}
}

func TestPauseForExitStopsLiveRecordingsWithAppClosed(t *testing.T) {
	t.Parallel()
	const (
		roomID    int64 = 93001
		uid       int64 = 23001
		liveSince int64 = 1796521000
	)
	vM4S, err := download.BuildSyntheticVideoM4S(30, 30)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := mp4.DecodeFile(bytes.NewReader(vM4S), mp4.WithDecodeFlags(mp4.DecStartOnMoof))
	if err != nil {
		t.Fatal(err)
	}
	var initBuf, fragBuf bytes.Buffer
	_ = parsed.Init.Encode(&initBuf)
	_ = parsed.Segments[0].Fragments[0].Encode(&fragBuf)
	initBytes := initBuf.Bytes()
	fragBytes := fragBuf.Bytes()

	var srvURL string
	var segHits atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/room/v1/Room/room_init", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{"room_id": roomID, "uid": uid, "live_status": 1, "live_time": liveSince},
		})
	})
	mux.HandleFunc("/room/v1/Room/get_status_info_by_uids", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				fmt.Sprint(uid): map[string]any{
					"uid":         uid,
					"room_id":     roomID,
					"uname":       "SynthExitService",
					"title":       "SynthExitServiceRoom",
					"live_status": 1,
					"live_time":   liveSince,
				},
			},
		})
	})
	mux.HandleFunc("/xlive/web-room/v2/index/getRoomPlayInfo", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"room_id":     roomID,
				"uid":         uid,
				"live_status": 1,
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
	mux.HandleFunc("/hls/index.m3u8", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:1\n#EXT-X-MAP:URI=\"/hls/init.mp4\"\n#EXTINF:1.0,\n/hls/seg1.m4s\n"))
	})
	mux.HandleFunc("/hls/init.mp4", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(initBytes) })
	mux.HandleFunc("/hls/seg1.m4s", func(w http.ResponseWriter, r *http.Request) {
		segHits.Add(1)
		_, _ = w.Write(fragBytes)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	srvURL = srv.URL

	loc := testLocations(t)
	b, err := NewBackend(Options{
		Locations:        loc,
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
		BilibiliOpts: bilibili.ClientOptions{
			Endpoints: bilibili.Endpoints{
				APIBase:     srv.URL,
				LiveAPIBase: srv.URL,
				LiveWebBase: srv.URL,
			},
			PacingInterval: -1,
			AllowLocalhost: true,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()

	seedBiliLogin(t, b)
	if _, err := b.live.StartRecording(context.Background(), roomID); err != nil {
		t.Fatalf("StartRecording: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if segHits.Load() > 0 {
			if pv, ok := b.live.RecordingPreview(fmt.Sprint(roomID)); ok && pv.PartReady {
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	if _, recs := b.ActiveWork(); recs != 1 {
		t.Fatalf("ActiveWork recordings = %d, want 1", recs)
	}

	if !b.ExitGracefully(5 * time.Second) {
		t.Fatal("ExitGracefully returned false")
	}
	if _, recs := b.ActiveWork(); recs != 0 {
		t.Fatalf("ActiveWork recordings after exit = %d, want 0", recs)
	}

	itemKey := library.CanonicalItemKey("bilibili", "live", fmt.Sprintf("%d:%d", roomID, liveSince))
	meta, ok, err := b.lib.GetItem(itemKey)
	if err != nil || !ok || meta.Live == nil {
		t.Fatalf("GetItem after exit: ok=%v err=%v", ok, err)
	}
	if meta.Live.StopReason != "app_closed" {
		t.Fatalf("StopReason after PauseForExit/ExitGracefully = %q, want app_closed", meta.Live.StopReason)
	}
	if len(meta.Live.Segments) != 1 || meta.Live.Segments[0].File != "part-001.mp4" {
		t.Fatalf("segments after exit = %+v, want [part-001.mp4]", meta.Live.Segments)
	}
}

func TestExitForRestartPausesTasksAndDefersLivePartFinalize(t *testing.T) {
	t.Parallel()
	const (
		roomID    int64 = 93002
		uid       int64 = 23002
		liveSince int64 = 1796522000
	)
	vM4S, err := download.BuildSyntheticVideoM4S(30, 30)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := mp4.DecodeFile(bytes.NewReader(vM4S), mp4.WithDecodeFlags(mp4.DecStartOnMoof))
	if err != nil {
		t.Fatal(err)
	}
	var initBuf, fragBuf bytes.Buffer
	_ = parsed.Init.Encode(&initBuf)
	_ = parsed.Segments[0].Fragments[0].Encode(&fragBuf)
	initBytes := initBuf.Bytes()
	fragBytes := fragBuf.Bytes()

	var srvURL string
	var segHits atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/room/v1/Room/room_init", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{"room_id": roomID, "uid": uid, "live_status": 1, "live_time": liveSince},
		})
	})
	mux.HandleFunc("/room/v1/Room/get_status_info_by_uids", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				fmt.Sprint(uid): map[string]any{
					"uid":         uid,
					"room_id":     roomID,
					"uname":       "SynthRestartService",
					"title":       "SynthRestartServiceRoom",
					"live_status": 1,
					"live_time":   liveSince,
				},
			},
		})
	})
	mux.HandleFunc("/xlive/web-room/v2/index/getRoomPlayInfo", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"room_id":     roomID,
				"uid":         uid,
				"live_status": 1,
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
	mux.HandleFunc("/hls/index.m3u8", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:77\n#EXT-X-MAP:URI=\"/hls/init.mp4\"\n#EXTINF:1.0,\n/hls/seg77.m4s\n"))
	})
	mux.HandleFunc("/hls/init.mp4", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(initBytes) })
	mux.HandleFunc("/hls/seg77.m4s", func(w http.ResponseWriter, r *http.Request) {
		segHits.Add(1)
		_, _ = w.Write(fragBytes)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	srvURL = srv.URL

	loc := testLocations(t)
	b, err := NewBackend(Options{
		Locations:        loc,
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
		BilibiliOpts: bilibili.ClientOptions{
			Endpoints: bilibili.Endpoints{
				APIBase:     srv.URL,
				LiveAPIBase: srv.URL,
				LiveWebBase: srv.URL,
			},
			PacingInterval: -1,
			AllowLocalhost: true,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()

	now := time.Now().UTC().Format(time.RFC3339)
	if _, err := b.db.Exec(`INSERT INTO download_tasks (task_id, site, kind, target_id, status, created_at, updated_at) VALUES ('t-restart-1', 'bilibili', 'video', 'BV1restart01', 'running', ?, ?)`, now, now); err != nil {
		t.Fatal(err)
	}

	seedBiliLogin(t, b)
	if _, err := b.live.StartRecording(context.Background(), roomID); err != nil {
		t.Fatalf("StartRecording: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if segHits.Load() > 0 {
			if pv, ok := b.live.RecordingPreview(fmt.Sprint(roomID)); ok && pv.PartReady {
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	if tasks, recs := b.ActiveWork(); tasks != 1 || recs != 1 {
		t.Fatalf("ActiveWork before ExitForRestart = (%d, %d), want (1, 1)", tasks, recs)
	}

	if !b.ExitForRestart(5 * time.Second) {
		t.Fatal("ExitForRestart returned false")
	}
	if tasks, recs := b.ActiveWork(); tasks != 0 || recs != 0 {
		t.Fatalf("ActiveWork after ExitForRestart = (%d, %d), want (0, 0)", tasks, recs)
	}

	tk, ok, err := b.DownloadManager().GetTask("t-restart-1")
	if err != nil || !ok || tk.Status != "paused" || tk.PauseReason != "app_closed" {
		t.Fatalf("download task after ExitForRestart = ok=%v err=%v task=%+v", ok, err, tk)
	}

	itemKey := library.CanonicalItemKey("bilibili", "live", fmt.Sprintf("%d:%d", roomID, liveSince))
	meta, ok, err := b.lib.GetItem(itemKey)
	if err != nil || !ok || meta.Live == nil {
		t.Fatalf("GetItem after ExitForRestart: ok=%v err=%v", ok, err)
	}
	if meta.Live.StopReason != "app_closed" || meta.Status != "partial" {
		t.Fatalf("live item after ExitForRestart = status=%q stop=%q, want partial/app_closed", meta.Status, meta.Live.StopReason)
	}
	if len(meta.PendingParts) != 1 || meta.PendingParts[0] != "part-001.mp4.part" {
		t.Fatalf("PendingParts after ExitForRestart = %v, want [part-001.mp4.part]", meta.PendingParts)
	}
	if !meta.Live.HasSequence || meta.Live.LastSequence != 77 || meta.Live.LastSequenceAt == "" || meta.Live.PendingBytes <= 0 {
		t.Fatalf("live checkpoint after ExitForRestart = %+v", meta.Live)
	}
	for _, inc := range meta.Live.Incidents {
		if inc.Kind == library.LiveIncidentConvertFailed {
			t.Fatalf("ExitForRestart must not record convert_failed: %+v", inc)
		}
	}
}
