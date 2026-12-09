package companion

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/chialecode/trace/internal/appdirs"
	"github.com/chialecode/trace/internal/companionapi"
	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/service"
	"github.com/chialecode/trace/internal/site/bilibili"
)

func TestCompanionDownloadTaskManualActionsAndDTOs(t *testing.T) {
	t.Parallel()
	if companionapi.ProtocolVersion != "1" {
		t.Fatalf("ProtocolVersion = %q, must remain \"1\"", companionapi.ProtocolVersion)
	}

	root := t.TempDir()
	dataDir := filepath.Join(root, "data")
	cacheDir := filepath.Join(root, "cache")
	loc := appdirs.Locations{
		Mode:            "portable",
		Channel:         "dev",
		AppName:         "trace-dev",
		DisplayName:     "TRACE Dev",
		Identifier:      "io.github.chialecode.trace-dev",
		DataDir:         dataDir,
		DefaultCacheDir: cacheDir,
		CredentialsDir:  filepath.Join(dataDir, "credentials"),
		LogsDir:         filepath.Join(dataDir, "logs"),
		TempDir:         filepath.Join(root, "tmp"),
		LockFile:        filepath.Join(dataDir, "app.lock"),
	}
	backend, err := service.NewBackend(service.Options{
		Locations:        loc,
		DisableBgWorkers: true,
		NodeName:         "TaskManualPC",
		BilibiliOpts: bilibili.ClientOptions{
			WrapTransport: func(http.RoundTripper) http.RoundTripper { return synthBiliRT{} },
		},
	})
	if err != nil {
		t.Fatalf("NewBackend: %v", err)
	}
	defer backend.Close()

	if _, err := backend.ImportCookie(context.Background(), "SESSDATA=SYNTH_COMP_MANUAL; bili_jct=csrf_m; DedeUserID=10001", ""); err != nil {
		t.Fatalf("ImportCookie: %v", err)
	}

	// Seed two local items (one degraded complete, one partial with missing items) + 1 uncached failed task.
	saveItem := func(subPath string, meta library.ItemMetadata, fileRel string) library.ItemMetadata {
		t.Helper()
		dir := filepath.Join(cacheDir, subPath)
		full := filepath.Join(dir, filepath.FromSlash(fileRel))
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(full, []byte("synth-companion-img"), 0o600); err != nil {
			t.Fatalf("write: %v", err)
		}
		saved, err := backend.LibraryStore().SaveItem(dir, meta)
		if err != nil {
			t.Fatalf("SaveItem: %v", err)
		}
		return saved
	}

	degItem1 := saveItem("weibo/500000001/posts/5000000000008001", library.ItemMetadata{
		Site: "weibo", Kind: "dynamic", ID: "dynamic:5000000000008001", Status: "complete", Title: "Degraded Single",
		Author: library.ItemAuthor{Site: "weibo", UID: "500000001", Name: "SynthWB"},
		Media:  []library.MediaFile{{Role: "image", Path: "images/01.jpg", Bytes: 19}},
	}, "images/01.jpg")
	degItem2 := saveItem("weibo/500000001/posts/5000000000008002", library.ItemMetadata{
		Site: "weibo", Kind: "dynamic", ID: "dynamic:5000000000008002", Status: "complete", Title: "Degraded Batch",
		Author: library.ItemAuthor{Site: "weibo", UID: "500000001", Name: "SynthWB"},
		Media:  []library.MediaFile{{Role: "image", Path: "images/01.jpg", Bytes: 19}},
	}, "images/01.jpg")
	partialItem := saveItem("weibo/500000001/posts/5000000000008003", library.ItemMetadata{
		Site: "weibo", Kind: "dynamic", ID: "dynamic:5000000000008003", Status: "partial", Title: "Partial Item",
		Author:  library.ItemAuthor{Site: "weibo", UID: "500000001", Name: "SynthWB"},
		Media:   []library.MediaFile{{Role: "image", Path: "images/01.jpg", Bytes: 19}},
		Missing: []library.MissingRecord{{Item: "images/02.jpg", Reason: "图片已在源站失效"}},
	}, "images/01.jpg")
	zeroMP4Video := saveItem("bilibili/20001/videos/BV1CompZero01", library.ItemMetadata{
		Site: "bilibili", Kind: "video", ID: "video:BV1CompZero01", Status: "partial", Title: "Zero MP4 Video",
		Author:        library.ItemAuthor{Site: "bilibili", Mid: 20001, UID: "20001", Name: "SynthUP"},
		ExpectedPages: []int{1},
		Media:         []library.MediaFile{{Role: "cover", Path: "cover.jpg", Bytes: 19}},
		Missing:       []library.MissingRecord{{Item: "P01.media", Reason: "分 P 尚未完成 (schema_changed)"}},
	}, "cover.jpg")

	db, err := sql.Open("sqlite", filepath.Join(dataDir, "library.db"))
	if err != nil {
		t.Fatalf("open library.db: %v", err)
	}
	defer db.Close()
	now := time.Now().UTC().Format(time.RFC3339)
	insertTask := func(id, targetID, status, errKind, errMsg, itemKey, itemDir, filesJSON string) {
		t.Helper()
		_, err := db.Exec(`
			INSERT INTO download_tasks (
				task_id, site, kind, source, target_id, cid, page, title, part_title,
				mid, author_uid, author_name, author_face, cover_url, cache_linked_videos,
				status, pause_reason, error_kind, error_message, quality_hint,
				bytes_downloaded, total_bytes, progress, item_key, item_dir,
				files_json, attempts_json, created_at, updated_at, via_json
			) VALUES (?, 'weibo', 'dynamic', 'queue', ?, 0, 1, ?, '',
				0, '500000001', 'SynthWB', '', '', 0,
				?, '', ?, ?, '',
				0, 0, 0, ?, ?,
				?, '[]', ?, ?, '')
		`, id, targetID, "Task "+id, status, errKind, errMsg, itemKey, itemDir, filesJSON, now, now)
		if err != nil {
			t.Fatalf("insertTask %s: %v", id, err)
		}
	}

	filesWithErr := `[{"role":"image","path":"images/02.jpg","status":"failed","error":"图片已在源站失效"}]`
	insertTask("dl-c-deg-1", "5000000000008001", "failed", "degraded", "远端内容降级", degItem1.ItemKey, degItem1.ItemDir, filesWithErr)
	insertTask("dl-c-deg-2", "5000000000008002", "failed", "degraded", "远端内容降级", degItem2.ItemKey, degItem2.ItemDir, "[]")
	insertTask("dl-c-partial", "5000000000008003", "partial", "", "第 02 张图片下载失败", partialItem.ItemKey, partialItem.ItemDir, filesWithErr)
	insertTask("dl-c-uncached", "5000000000008004", "failed", "forbidden", "权限不足", "weibo:dynamic:5000000000008004", "", "[]")
	if _, err := db.Exec(`
		INSERT INTO download_tasks (
			task_id, site, kind, source, target_id, cid, page, title, part_title,
			mid, author_uid, author_name, author_face, cover_url, cache_linked_videos,
			status, pause_reason, error_kind, error_message, quality_hint,
			bytes_downloaded, total_bytes, progress, item_key, item_dir,
			files_json, attempts_json, created_at, updated_at, via_json
		) VALUES ('dl-c-zero-mp4', 'bilibili', 'video', 'manual', 'BV1CompZero01', 101, 1, 'Zero MP4 Task', '',
			20001, '20001', 'SynthUP', '', '', 0,
			'failed', '', 'schema_changed', 'download: MP4 校验失败', '',
			0, 0, 0, ?, ?,
			'[]', '[]', ?, ?, '')
	`, zeroMP4Video.ItemKey, zeroMP4Video.ItemDir, now, now); err != nil {
		t.Fatalf("insert dl-c-zero-mp4: %v", err)
	}

	store, err := OpenStore(dataDir, "TaskManualPC")
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	_, token, err := store.AddDevice("SynthPhone", "ModelX", "android", companionapi.ChannelDev, "127.0.0.1", time.Now().UTC())
	if err != nil {
		t.Fatalf("AddDevice: %v", err)
	}

	srv := NewServer(ServerOptions{
		Backend:  backend,
		Store:    store,
		NodeName: "TaskManualPC",
		Version:  "0.1.0-test",
		Channel:  companionapi.ChannelDev,
	})
	ts := httptest.NewServer(srv)
	defer ts.Close()

	doReq := func(method, path string) *http.Response {
		t.Helper()
		req, err := http.NewRequest(method, ts.URL+path, nil)
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set(companionapi.HeaderProtocol, companionapi.ProtocolVersion)
		req.Header.Set(companionapi.HeaderChannel, companionapi.ChannelDev)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("Do(%s %s): %v", method, path, err)
		}
		return resp
	}

	// 1. GET /api/v1/tasks/downloads exposes HasLocalItem and MissingCount.
	resp := doReq(http.MethodGet, companionapi.PathTasksDownloads)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET downloads status = %d", resp.StatusCode)
	}
	var listResp companionapi.DownloadTasksResponse
	if err := json.NewDecoder(resp.Body).Decode(&listResp); err != nil {
		t.Fatalf("decode downloads: %v", err)
	}
	byID := map[string]companionapi.DownloadTaskDTO{}
	for _, it := range listResp.Items {
		byID[it.TaskID] = it
	}
	if !byID["dl-c-partial"].HasLocalItem || byID["dl-c-partial"].MissingCount != 1 {
		t.Fatalf("dl-c-partial DTO = %+v, want HasLocalItem=true MissingCount=1", byID["dl-c-partial"])
	}
	if byID["dl-c-uncached"].HasLocalItem {
		t.Fatalf("dl-c-uncached DTO should have HasLocalItem=false")
	}
	if byID["dl-c-zero-mp4"].HasLocalItem {
		t.Fatalf("dl-c-zero-mp4 DTO must have HasLocalItem=false when video has zero verified MP4s, got %+v", byID["dl-c-zero-mp4"])
	}
	if byID["dl-c-zero-mp4"].MissingCount != 1 {
		t.Fatalf("dl-c-zero-mp4 DTO MissingCount = %d, want 1", byID["dl-c-zero-mp4"].MissingCount)
	}

	// 2. GET /api/v1/tasks/downloads/{id} exposes Files[].Error and Missing[].
	respDetail := doReq(http.MethodGet, companionapi.DownloadTaskPath("dl-c-partial"))
	defer respDetail.Body.Close()
	if respDetail.StatusCode != http.StatusOK {
		t.Fatalf("GET detail status = %d", respDetail.StatusCode)
	}
	var detailResp companionapi.DownloadTaskDetailResponse
	if err := json.NewDecoder(respDetail.Body).Decode(&detailResp); err != nil {
		t.Fatalf("decode detail: %v", err)
	}
	if len(detailResp.Files) != 1 || detailResp.Files[0].Error != "图片已在源站失效" {
		t.Fatalf("detail files = %+v, want sanitized Error", detailResp.Files)
	}
	if len(detailResp.Missing) != 1 || detailResp.Missing[0].Item != "images/02.jpg" {
		t.Fatalf("detail missing = %+v, want images/02.jpg", detailResp.Missing)
	}

	// 3. POST keep-local on single degraded task.
	respKL := doReq(http.MethodPost, companionapi.DownloadTaskActionPath("dl-c-deg-1", companionapi.TaskActionKeepLocal))
	defer respKL.Body.Close()
	if respKL.StatusCode != http.StatusOK {
		t.Fatalf("POST keep-local status = %d", respKL.StatusCode)
	}
	if got, ok, _ := backend.GetLibraryItem(degItem1.ItemKey); !ok || !got.SkipAutoRecheck {
		t.Fatalf("degItem1 after keep-local = %+v, want SkipAutoRecheck=true", got)
	}

	// 4. POST keep-local on uncached task returns 404 (ErrKindUnavailable), and on zero-MP4 video returns 400 (ErrKindBadRequest).
	respKLNotFound := doReq(http.MethodPost, companionapi.DownloadTaskActionPath("dl-c-uncached", companionapi.TaskActionKeepLocal))
	defer respKLNotFound.Body.Close()
	if respKLNotFound.StatusCode != http.StatusNotFound {
		t.Fatalf("POST keep-local(uncached) status = %d, want 404", respKLNotFound.StatusCode)
	}
	respKLZeroMP4 := doReq(http.MethodPost, companionapi.DownloadTaskActionPath("dl-c-zero-mp4", companionapi.TaskActionKeepLocal))
	defer respKLZeroMP4.Body.Close()
	if respKLZeroMP4.StatusCode != http.StatusBadRequest {
		t.Fatalf("POST keep-local(zero-MP4 video) status = %d, want 400", respKLZeroMP4.StatusCode)
	}

	// 5. POST keep-local-degraded resolves remaining degraded task (dl-c-deg-2).
	respBatch := doReq(http.MethodPost, companionapi.PathTasksDownloadsKeepLocalDegraded)
	defer respBatch.Body.Close()
	if respBatch.StatusCode != http.StatusOK {
		t.Fatalf("POST keep-local-degraded status = %d", respBatch.StatusCode)
	}
	var batchResp companionapi.ActionResponse
	if err := json.NewDecoder(respBatch.Body).Decode(&batchResp); err != nil {
		t.Fatalf("decode batchResp: %v", err)
	}
	if !batchResp.OK || batchResp.Count != 1 {
		t.Fatalf("keep-local-degraded resp = %+v, want OK=true Count=1", batchResp)
	}

	// 6. POST accept-partial promotes partial item to complete + exposes IgnoredMissing & SkipAutoRecheck on LibraryItemDetail.
	respAP := doReq(http.MethodPost, companionapi.DownloadTaskActionPath("dl-c-partial", companionapi.TaskActionAcceptPartial))
	defer respAP.Body.Close()
	if respAP.StatusCode != http.StatusOK {
		t.Fatalf("POST accept-partial status = %d", respAP.StatusCode)
	}
	respItem := doReq(http.MethodGet, companionapi.LibraryItemPath(partialItem.ItemKey))
	defer respItem.Body.Close()
	if respItem.StatusCode != http.StatusOK {
		t.Fatalf("GET library item status = %d", respItem.StatusCode)
	}
	var itemDetail companionapi.LibraryItemDetail
	if err := json.NewDecoder(respItem.Body).Decode(&itemDetail); err != nil {
		t.Fatalf("decode itemDetail: %v", err)
	}
	if itemDetail.Status != "complete" || !itemDetail.SkipAutoRecheck || len(itemDetail.Missing) != 0 || len(itemDetail.IgnoredMissing) != 1 {
		t.Fatalf("LibraryItemDetail after accept-partial = %+v", itemDetail)
	}

	// 7. POST exclude removes uncached task and writes exclusion.
	respExcl := doReq(http.MethodPost, companionapi.DownloadTaskActionPath("dl-c-uncached", companionapi.TaskActionExclude))
	defer respExcl.Body.Close()
	if respExcl.StatusCode != http.StatusOK {
		t.Fatalf("POST exclude status = %d", respExcl.StatusCode)
	}
	if _, exists, _ := backend.TaskDetail("dl-c-uncached"); exists {
		t.Fatalf("expected dl-c-uncached removed after exclude")
	}
}
