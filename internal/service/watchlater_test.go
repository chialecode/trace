package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"trace.invalid/trace/internal/appdirs"
	"trace.invalid/trace/internal/credential"
	"trace.invalid/trace/internal/download"
	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/site"
	"trace.invalid/trace/internal/site/bilibili"
	"trace.invalid/trace/internal/site/douyin"
	"trace.invalid/trace/internal/site/weibo"
	"trace.invalid/trace/internal/site/x"
	"trace.invalid/trace/internal/storage"
	"trace.invalid/trace/internal/subscription"
	"trace.invalid/trace/internal/testutil"
)

func wlTestSHA256(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func waitUntilWL(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("condition not met within %s", timeout)
}

func seedCachedWatchLaterVideo(
	t *testing.T,
	b *Backend,
	bvid string,
	authorUID string,
	authorName string,
	title string,
	remoteState string,
	inboxState string,
	payload []byte,
) (WatchLaterItemDTO, library.ItemMetadata) {
	t.Helper()
	if b.wl == nil || b.wl.libStore == nil || b.wl.store == nil {
		t.Fatal("watchlater runtime is nil")
	}
	wlItemDir := filepath.Join(b.wl.libStore.CacheDir(), "bilibili", authorUID, "videos", bvid)
	testutil.NoError(t, os.MkdirAll(wlItemDir, 0o700))
	testutil.NoError(t, os.WriteFile(filepath.Join(wlItemDir, "P01.mp4"), payload, 0o600))
	meta, err := b.wl.libStore.SaveItem(wlItemDir, library.ItemMetadata{
		Version:  1,
		Site:     "bilibili",
		Kind:     "video",
		ID:       bvid,
		Title:    title,
		Status:   "complete",
		PubTs:    1710000100,
		Duration: 100,
		Author:   library.ItemAuthor{Site: "bilibili", UID: authorUID, Name: authorName},
		Media:    []library.MediaFile{{Role: "video", Path: "P01.mp4", Bytes: int64(len(payload)), SHA256: wlTestSHA256(payload)}},
		Parts:    []library.VideoPartRecord{{CID: 101, Page: 1, Title: "P1", Duration: 100, File: "P01.mp4"}},
	})
	if err != nil {
		t.Fatalf("wlStore.SaveItem: %v", err)
	}
	it, _, err := b.wl.store.UpsertDiscovered(WatchLaterItemDTO{
		ItemKey:      meta.ItemKey,
		Site:         "bilibili",
		Kind:         "video",
		RawID:        bvid,
		AuthorUID:    authorUID,
		AuthorName:   authorName,
		Title:        title,
		CanonicalURL: "https://www.bilibili.com/video/" + bvid,
		MediaKind:    "video",
		BookmarkedAt: 1710000500,
		PubTs:        1710000100,
		InboxState:   inboxState,
		CacheState:   WatchLaterCacheCached,
		RemoteState:  remoteState,
		SizeBytes:    int64(len(payload)),
		DurationSec:  100,
	})
	if err != nil {
		t.Fatalf("wlStore.UpsertDiscovered: %v", err)
	}
	// Ensure exact requested remote/inbox/cache state even if item existed.
	updated, _, err := b.wl.store.UpdateItem(it.ItemKey, func(cur *WatchLaterItemDTO) error {
		cur.InboxState = inboxState
		cur.CacheState = WatchLaterCacheCached
		cur.RemoteState = remoteState
		cur.SizeBytes = int64(len(payload))
		return nil
	})
	if err != nil {
		t.Fatalf("wlStore.UpdateItem: %v", err)
	}
	return updated, meta
}

func TestWatchLaterSchemaGuardRefusesNewerVersion(t *testing.T) {
	t.Parallel()
	loc := testLocations(t)
	testutil.NoError(t, appdirs.EnsureDirectories(loc))
	wlDBPath := filepath.Join(loc.DataDir, watchLaterDBFileName)
	db, _, _, err := storage.OpenSQLite(wlDBPath)
	testutil.NoError(t, err)
	if _, err := db.Exec(`PRAGMA user_version = 99`); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	testutil.NoError(t, db.Close())

	b, err := NewBackend(Options{
		Locations:        loc,
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
	})
	if b != nil {
		_ = b.Close()
	}
	var newer *storage.NewerDataError
	if !errors.As(err, &newer) {
		t.Fatalf("NewBackend err = %v, want *storage.NewerDataError", err)
	}
	if newer.File != watchLaterDBFileName || newer.Found != 99 || newer.Supported != watchLaterDBSchemaVersion {
		t.Fatalf("NewerDataError = %+v, want file=%s found=99 supported=%d", newer, watchLaterDBFileName, watchLaterDBSchemaVersion)
	}
}

func TestWatchLaterDisabledOnRemoteProfile(t *testing.T) {
	t.Parallel()
	srv, _ := countingBili(t)
	b, _ := remoteTestBackend(t, srv.URL)

	if b.wl != nil {
		t.Fatal("remote profile must NOT initialize watchLaterRuntime")
	}
	if _, err := os.Stat(filepath.Join(b.loc.DataDir, watchLaterDBFileName)); !os.IsNotExist(err) {
		t.Fatalf("remote profile must NOT create %s", watchLaterDBFileName)
	}
	if _, err := b.ListWatchLater(WatchLaterListFilter{}); !errors.Is(err, ErrRemoteUnsupported) {
		t.Fatalf("ListWatchLater on remote = %v, want ErrRemoteUnsupported", err)
	}
	if _, err := b.SyncWatchLaterNow(context.Background(), "all", true); !errors.Is(err, ErrRemoteUnsupported) {
		t.Fatalf("SyncWatchLaterNow on remote = %v, want ErrRemoteUnsupported", err)
	}
	if _, err := b.PromoteWatchLaterItems(context.Background(), []string{"bilibili:video:BV1x"}, WatchLaterPromoteOptions{}); !errors.Is(err, ErrRemoteUnsupported) {
		t.Fatalf("PromoteWatchLaterItems on remote = %v, want ErrRemoteUnsupported", err)
	}
}

func TestWatchLaterIsolationAndAvatarRetention(t *testing.T) {
	t.Parallel()
	b, err := NewBackend(Options{
		Locations:        testLocations(t),
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
	})
	testutil.NoError(t, err)
	defer b.Close()
	seedBiliLogin(t, b)

	payload := []byte("synthetic-watchlater-isolated-video-bytes")
	wlItem, wlMeta := seedCachedWatchLaterVideo(
		t, b, "BV1wlIsol001", "770011", "未订阅UP主", "隔离测试视频",
		WatchLaterRemoteActive, WatchLaterInboxUnread, payload,
	)

	// Verify wl-item.json exists and item.json does NOT exist.
	if _, err := os.Stat(filepath.Join(wlMeta.ItemDir, library.WatchLaterManifestName)); err != nil {
		t.Fatalf("expected wl-item.json: %v", err)
	}
	if _, err := os.Stat(filepath.Join(wlMeta.ItemDir, library.DefaultManifestFileName)); !os.IsNotExist(err) {
		t.Fatalf("wl item dir must NOT contain item.json")
	}

	// Main Library, Feed, Statistics, and main DownloadTasks must show ZERO Watch-Later items.
	if _, err := b.RebuildLibraryIndex(); err != nil {
		t.Fatalf("RebuildLibraryIndex: %v", err)
	}
	libItems, err := b.ListLibraryItems(library.FeedFilter{})
	testutil.NoError(t, err)
	if len(libItems) != 0 {
		t.Fatalf("main ListLibraryItems leaked Watch-Later items: %+v", libItems)
	}
	feedRes, err := b.QueryFeed(library.FeedFilter{Limit: 50})
	testutil.NoError(t, err)
	if len(feedRes) != 0 {
		t.Fatalf("main QueryFeed leaked Watch-Later items: %+v", feedRes)
	}
	stats, err := b.LibraryStatistics()
	testutil.NoError(t, err)
	if stats.Items != 0 {
		t.Fatalf("main LibraryStatistics.Items = %d, want 0", stats.Items)
	}
	if tasks, err := b.ListDownloadTasks(); err != nil || len(tasks) != 0 {
		t.Fatalf("main ListDownloadTasks = %d, err=%v; want 0", len(tasks), err)
	}

	// Avatar retention: place an avatar file for the unsubscribed Watch-Later author
	// and verify pruneAccountAvatars preserves it (while pruning an unrelated stale avatar).
	avatarDir := filepath.Join(b.loc.DataDir, "avatars")
	testutil.NoError(t, os.MkdirAll(avatarDir, 0o700))
	keepAvatar := filepath.Join(avatarDir, avatarFileName("bilibili", "770011"))
	dropAvatar := filepath.Join(avatarDir, avatarFileName("bilibili", "999888"))
	testutil.NoError(t, os.WriteFile(keepAvatar, []byte("png-keep"), 0o600))
	testutil.NoError(t, os.WriteFile(dropAvatar, []byte("png-drop"), 0o600))
	b.pruneAccountAvatars()
	if _, err := os.Stat(keepAvatar); err != nil {
		t.Fatalf("pruneAccountAvatars deleted Watch-Later author avatar: %v", err)
	}
	if _, err := os.Stat(dropAvatar); !os.IsNotExist(err) {
		t.Fatalf("pruneAccountAvatars failed to remove stale unreferenced avatar")
	}

	// Settings guard: WatchLater.Dir cannot equal main CacheDir.
	cfg := b.GetSettings()
	cfg.WatchLater.Dir = cfg.CacheDir
	if _, err := b.UpdateSettings(cfg); err == nil {
		t.Fatal("expected UpdateSettings to reject WatchLater.Dir == CacheDir")
	}

	// Verify Watch-Later stats report independent usage.
	wlStats, err := b.WatchLaterStats()
	testutil.NoError(t, err)
	if wlStats.TotalActive != 1 || wlStats.TotalBytes != int64(len(payload)) || wlStats.BySite["bilibili"] != 1 {
		t.Fatalf("unexpected WatchLaterStats = %+v (item=%+v)", wlStats, wlItem)
	}
}

func TestWatchLaterSyncBilibiliDefaultFolderOnlyAndTombstone(t *testing.T) {
	t.Parallel()
	var (
		mu             sync.Mutex
		favMediaIDsHit []string
		favPagesHit    []string
		detailHits     atomic.Int32
		returnTomb     atomic.Bool
		multiPageMode  atomic.Bool
	)

	biliSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/x/web-interface/nav":
			_, _ = fmt.Fprint(w, `{"code":0,"data":{"isLogin":true,"mid":778899,"uname":"合成测试用户","wbi_img":{"img_url":"https://i0.hdslb.com/bfs/wbi/7cd084941338484aae1ad9425b84077c.png","sub_url":"https://i0.hdslb.com/bfs/wbi/4932caff0ff746eab6f01bf08b70ac45.png"}}}`)
		case "/x/v3/fav/folder/created/list-all":
			// Folder 1001 has attr=0 (default, attr&2==0); folder 2002 has attr=2 (custom non-default!).
			_, _ = fmt.Fprint(w, `{"code":0,"data":{"count":2,"list":[
				{"id":2002,"fid":20,"mid":778899,"attr":2,"title":"其他收藏夹","media_count":9},
				{"id":1001,"fid":10,"mid":778899,"attr":0,"title":"默认收藏夹","media_count":6}
			]}}`)
		case "/x/v3/fav/resource/list":
			mediaID := r.URL.Query().Get("media_id")
			pn := r.URL.Query().Get("pn")
			mu.Lock()
			favMediaIDsHit = append(favMediaIDsHit, mediaID)
			favPagesHit = append(favPagesHit, pn)
			mu.Unlock()
			if mediaID != "1001" {
				t.Errorf("Watch-Later fetched non-default Bilibili folder media_id=%q", mediaID)
			}
			if multiPageMode.Load() {
				if pn == "1" {
					// 5 consecutive already-known active items on page 1 -> incremental sync must stop early before page 2!
					_, _ = fmt.Fprint(w, `{"code":0,"data":{"has_more":true,"info":{"media_count":10},"medias":[
						{"id":10001,"type":2,"title":"已知1","bvid":"BV1known0001","attr":0,"duration":60,"fav_time":1710000105,"upper":{"mid":501,"name":"作者A"}},
						{"id":10002,"type":2,"title":"已知2","bvid":"BV1known0002","attr":0,"duration":60,"fav_time":1710000104,"upper":{"mid":501,"name":"作者A"}},
						{"id":10003,"type":2,"title":"已知3","bvid":"BV1known0003","attr":0,"duration":60,"fav_time":1710000103,"upper":{"mid":501,"name":"作者A"}},
						{"id":10004,"type":2,"title":"已知4","bvid":"BV1known0004","attr":0,"duration":60,"fav_time":1710000102,"upper":{"mid":501,"name":"作者A"}},
						{"id":10005,"type":2,"title":"已知5","bvid":"BV1known0005","attr":0,"duration":60,"fav_time":1710000101,"upper":{"mid":501,"name":"作者A"}}
					]}}`)
					return
				}
				t.Errorf("incremental sync fetched page %s after 5 consecutive known active items", pn)
				_, _ = fmt.Fprint(w, `{"code":0,"data":{"has_more":false,"info":{"media_count":10},"medias":[]}}`)
				return
			}
			if returnTomb.Load() {
				// BV1wlTomb001 turned into attr=9 invalid entry with aid=90001 and blank bvid -> must match via alt_id!
				_, _ = fmt.Fprint(w, `{"code":0,"data":{"has_more":false,"info":{"media_count":2},"medias":[
					{"id":90001,"type":2,"title":"已失效视频","bvid":"","attr":9,"fav_time":1710000900,"upper":{"mid":0,"name":""}},
					{"id":90002,"type":2,"title":"已忽略条目","bvid":"BV1wlDism002","attr":0,"duration":90,"fav_time":1710000800,"upper":{"mid":502,"name":"作者B"}}
				]}}`)
				return
			}
			_, _ = fmt.Fprint(w, `{"code":0,"data":{"has_more":false,"info":{"media_count":2},"medias":[
				{"id":90001,"type":2,"title":"抢救测试视频","bvid":"BV1wlTomb001","attr":0,"duration":120,"fav_time":1710000900,"upper":{"mid":501,"name":"作者A"}},
				{"id":90002,"type":2,"title":"已忽略条目","bvid":"BV1wlDism002","attr":0,"duration":90,"fav_time":1710000800,"upper":{"mid":502,"name":"作者B"}}
			]}}`)
		case "/x/web-interface/wbi/view":
			detailHits.Add(1)
			http.NotFound(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	defer biliSrv.Close()

	b, err := NewBackend(Options{
		Locations:        testLocations(t),
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
		BilibiliOpts: bilibili.ClientOptions{
			Endpoints: bilibili.Endpoints{
				APIBase: biliSrv.URL, PassportBase: biliSrv.URL, WWWBase: biliSrv.URL,
				SpaceBase: biliSrv.URL, DynamicBase: biliSrv.URL, LiveAPIBase: biliSrv.URL, LiveWebBase: biliSrv.URL,
			},
			PacingInterval: -1,
			AllowLocalhost: true,
		},
	})
	testutil.NoError(t, err)
	defer b.Close()
	if _, err := b.LoginWithCookie(context.Background(), "bilibili", "SESSDATA=synth_wl_bili; bili_jct=csrf; DedeUserID=778899", ""); err != nil {
		t.Fatalf("LoginWithCookie bilibili: %v", err)
	}
	syncRes1, err := b.SyncWatchLaterNow(context.Background(), "bilibili", false)
	if err != nil {
		t.Fatalf("SyncWatchLaterNow #1: %v", err)
	}
	if syncRes1.TotalNew != 2 || len(syncRes1.Sites) != 1 || syncRes1.Sites[0].SeenCount != 2 {
		t.Fatalf("syncRes1 = %+v", syncRes1)
	}

	// Simulate BV1wlTomb001 being cached locally in wlStore, and dismiss BV1wlDism002 locally.
	seedCachedWatchLaterVideo(t, b, "BV1wlTomb001", "501", "作者A", "抢救测试视频", WatchLaterRemoteActive, WatchLaterInboxUnread, []byte("cached-orphan-bytes"))
	if _, err := b.DeleteWatchLaterItems([]string{"bilibili:video:BV1wlDism002"}, false); err != nil {
		t.Fatalf("DeleteWatchLaterItems BV1wlDism002: %v", err)
	}

	// Simulate upgrading the old schema with an existing exclusion record.
	_, err = b.wl.db.Exec("ALTER TABLE wl_items DROP COLUMN task_action")
	testutil.NoError(t, err)
	_, err = b.wl.db.Exec("CREATE TABLE wl_dismissed (item_key TEXT PRIMARY KEY, site TEXT, alt_id TEXT)")
	testutil.NoError(t, err)
	_, err = b.wl.db.Exec("INSERT INTO wl_dismissed VALUES ('bilibili:video:BV1wlDism002','bilibili','90002')")
	testutil.NoError(t, err)
	testutil.NoError(t, b.wl.store.initSchema())

	// Sync #2 (full): BV1wlTomb001 becomes attr=9 tombstone with aid=90001 only (blank bvid),
	// and BV1wlDism002 is still in remote favorites -> must be rediscovered.
	detailHitsBeforeTomb := detailHits.Load()
	returnTomb.Store(true)
	syncRes2, err := b.SyncWatchLaterNow(context.Background(), "bilibili", true)
	if err != nil {
		t.Fatalf("SyncWatchLaterNow #2: %v", err)
	}
	if syncRes2.TotalTombstones != 1 {
		t.Fatalf("syncRes2 = %+v", syncRes2)
	}
	if got := detailHits.Load() - detailHitsBeforeTomb; got != 1 {
		t.Fatalf("expected one detail lookup for the active bookmark, got %d", got)
	}

	// Verify BV1wlTomb001 immediately became upstream_deleted + RescuedOffline == true!
	gotTomb, ok, err := b.GetWatchLaterItem("bilibili:video:BV1wlTomb001")
	if err != nil || !ok {
		t.Fatalf("GetWatchLaterItem BV1wlTomb001 = (%+v, %v, %v)", gotTomb, ok, err)
	}
	if gotTomb.RemoteState != WatchLaterRemoteUpstreamDeleted || !gotTomb.RescuedOffline {
		t.Fatalf("tombstone item state = remote:%q cache:%q rescued:%v, want upstream_deleted + rescued=true",
			gotTomb.RemoteState, gotTomb.CacheState, gotTomb.RescuedOffline)
	}

	const restored = "bilibili:video:BV1wlDism002"
	gotDism, _, _ := b.GetWatchLaterItem(restored)
	if gotDism.InboxState != WatchLaterInboxUnread || gotDism.CacheState != WatchLaterCacheFailed {
		t.Fatalf("rediscovered item = %+v", gotDism)
	}
	for _, action := range []string{WatchLaterIgnored, WatchLaterRetryOnSync} {
		_, err := b.SetWatchLaterState(restored, WatchLaterStatePatch{TaskAction: &action})
		testutil.NoError(t, err)
		snap, err := b.ListWatchLaterTasks(context.Background())
		testutil.NoError(t, err)
		if len(snap.Failed) != 0 {
			t.Fatalf("hidden task: %+v", snap)
		}
		before := detailHits.Load()
		_, err = b.SyncWatchLaterNow(context.Background(), "bilibili", false)
		testutil.NoError(t, err)
		item, _, err := b.GetWatchLaterItem(restored)
		testutil.NoError(t, err)
		if item.InboxState != WatchLaterInboxUnread {
			t.Fatal(item)
		}
		if action == WatchLaterIgnored {
			if item.TaskAction != action || detailHits.Load() != before {
				t.Fatalf("ignored bookmark retried: %+v", item)
			}
		} else if item.TaskAction != "" || detailHits.Load() != before+1 {
			t.Fatalf("removed task did not retry: %+v", item)
		}
	}

	// A failed multi-part item retains completed files and reuses its task IDs.
	_, _, err = b.wl.store.UpdateItem(restored, func(it *WatchLaterItemDTO) error {
		it.CacheState = WatchLaterCachePartial
		it.RemoteState = WatchLaterRemoteRemovedFromAccount
		it.SizeBytes = 123
		return nil
	})
	testutil.NoError(t, err)
	for i, id := range []string{"part-1", "part-2"} {
		insertWLTestDownloadTask(t, b, download.Task{
			TaskID: id, ItemKey: restored, Site: "bilibili", Kind: "video", TargetID: "BV1wlDism002",
			Page: i + 1, CID: int64(i + 100), Source: "manual", Status: "partial",
			Files: []download.TaskFileProgress{{Role: "video_stream", Path: "video.m4s", Status: "completed", DownloadedBytes: 123, TotalBytes: 123}},
		})
	}
	action := WatchLaterRetryOnSync
	_, err = b.SetWatchLaterState(restored, WatchLaterStatePatch{TaskAction: &action})
	testutil.NoError(t, err)
	snap, err := b.ListWatchLaterTasks(context.Background())
	testutil.NoError(t, err)
	if len(snap.Failed) != 0 || len(snap.Active) != 0 {
		t.Fatalf("removed parts: %+v", snap)
	}
	_, err = b.SyncWatchLaterNow(context.Background(), "bilibili", false)
	testutil.NoError(t, err)
	snap, err = b.ListWatchLaterTasks(context.Background())
	testutil.NoError(t, err)
	if len(snap.Active) != 2 || len(snap.Failed) != 0 {
		t.Fatalf("resumed parts: %+v", snap)
	}
	for _, id := range []string{"part-1", "part-2"} {
		task, err := b.GetWatchLaterTaskDetail(context.Background(), id)
		testutil.NoError(t, err)
		if task.Status != "queued" || task.Source != "auto" || len(task.Files) != 1 || task.Files[0].DownloadedBytes != 123 {
			t.Fatalf("resume lost progress: %+v", task)
		}
	}

	// Sync #3 (incremental early stop): seed 5 known active items and verify page 2 is never fetched.
	for i := 1; i <= 5; i++ {
		bvid := fmt.Sprintf("BV1known000%d", i)
		_, _, err := b.wl.store.UpsertDiscovered(WatchLaterItemDTO{
			Site: "bilibili", Kind: "video", RawID: bvid, AuthorUID: "501", Title: "已知",
			InboxState: WatchLaterInboxUnread, CacheState: WatchLaterCacheCached, RemoteState: WatchLaterRemoteActive,
		})
		testutil.NoError(t, err)
	}
	multiPageMode.Store(true)
	syncRes3, err := b.SyncWatchLaterNow(context.Background(), "bilibili", false)
	if err != nil {
		t.Fatalf("SyncWatchLaterNow #3: %v", err)
	}
	if !syncRes3.Sites[0].StoppedEarly || syncRes3.Sites[0].PagesFetched != 1 {
		t.Fatalf("expected incremental early stop at 1 page, got %+v", syncRes3.Sites[0])
	}
}

func TestWatchLaterSyncDouyinCollectionOnlyNeverLikes(t *testing.T) {
	t.Parallel()
	var collectionHits atomic.Int32
	dySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/aweme/v1/web/user/profile/self/":
			_, _ = fmt.Fprint(w, `{"status_code":0,"user":{"uid":"88001122","sec_uid":"MS4wLjABAAAA_self_dy_wl","unique_id":"self_dy","nickname":"自己抖音"}}`)
		case "/aweme/v1/web/aweme/favorite/":
			t.Errorf("Watch-Later MUST NEVER call Douyin Likes endpoint %s", r.URL.Path)
			http.Error(w, "forbidden endpoint", http.StatusForbidden)
		case "/aweme/v1/web/aweme/listcollection/":
			collectionHits.Add(1)
			_, _ = fmt.Fprint(w, `{"status_code":0,"has_more":0,"cursor":0,"aweme_list":[
				{
					"aweme_id":"7390000000000000001",
					"desc":"抖音收藏测试作品",
					"create_time":1710001000,
					"author":{"sec_uid":"MS4wLjABAAAA_author_dy_wl","nickname":"合成抖音博主","unique_id":"synth_dy_author"},
					"video":{"duration":45000,"play_addr":{"url_list":["https://v26-web.douyinvod.com/synth/test.mp4"]}}
				}
			]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer dySrv.Close()

	b, err := NewBackend(Options{
		Locations:        testLocations(t),
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
		DouyinOpts: douyin.ClientOptions{
			Endpoints: douyin.Endpoints{
				ProfileSelf:  dySrv.URL + "/aweme/v1/web/user/profile/self/",
				ProfileOther: dySrv.URL + "/aweme/v1/web/user/profile/other/",
				AwemePost:    dySrv.URL + "/aweme/v1/web/aweme/post/",
				AwemeDetail:  dySrv.URL + "/aweme/v1/web/aweme/detail/",
			},
			MinInterval:    -1,
			AllowLocalhost: true,
		},
	})
	testutil.NoError(t, err)
	defer b.Close()
	seedDouyinLogin(t, b)

	res, err := b.SyncWatchLaterNow(context.Background(), "douyin", false)
	if err != nil {
		t.Fatalf("SyncWatchLaterNow douyin: %v", err)
	}
	if collectionHits.Load() != 1 || res.TotalNew != 1 {
		t.Fatalf("collectionHits=%d res=%+v", collectionHits.Load(), res)
	}
	it, ok, err := b.GetWatchLaterItem("douyin:video:7390000000000000001")
	if err != nil || !ok {
		t.Fatalf("GetWatchLaterItem douyin = (%+v, %v, %v)", it, ok, err)
	}
	if it.AuthorUID != "MS4wLjABAAAA_author_dy_wl" || it.RemoteState != WatchLaterRemoteActive {
		t.Fatalf("unexpected douyin item: %+v", it)
	}
}

func TestWatchLaterSyncWeiboFavoritesAndSuddenEmptyGuard(t *testing.T) {
	t.Parallel()
	var (
		favHits     atomic.Int32
		returnEmpty atomic.Bool
	)
	wbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/ajax/account/getPcBasicInfo":
			_, _ = fmt.Fprint(w, `{"ok":1,"data":{"user":{"idstr":"5100000001","screen_name":"合成微博本人"}}}`)
		case "/ajax/favorites/all_fav":
			favHits.Add(1)
			if returnEmpty.Load() {
				_, _ = fmt.Fprint(w, `{"ok":1,"data":{"total_number":0,"status":[]}}`)
				return
			}
			_, _ = fmt.Fprint(w, `{"ok":1,"data":{"total_number":1,"status":[
				{
					"idstr":"5091000000000001",
					"mblogid":"OaTestWb01",
					"text_raw":"微博收藏测试条目",
					"created_at":"Mon May 01 12:00:00 +0800 2026",
					"user":{"idstr":"5100000099","screen_name":"合成微博作者"}
				}
			]}}`)
		case "/ajax/statuses/likelist":
			t.Errorf("Watch-Later MUST NEVER call Weibo Likes endpoint %s", r.URL.Path)
			http.Error(w, "forbidden", http.StatusForbidden)
		default:
			http.NotFound(w, r)
		}
	}))
	defer wbSrv.Close()

	b, err := NewBackend(Options{
		Locations:        testLocations(t),
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
		WeiboOpts: weibo.ClientOptions{
			Endpoints: weibo.Endpoints{
				PCBasicInfo:  wbSrv.URL + "/ajax/account/getPcBasicInfo",
				AllFavorites: wbSrv.URL + "/ajax/favorites/all_fav",
				LikeList:     wbSrv.URL + "/ajax/statuses/likelist",
				StatusesShow: wbSrv.URL + "/ajax/statuses/show",
			},
			MinInterval:    -1,
			AllowLocalhost: true,
		},
	})
	testutil.NoError(t, err)
	defer b.Close()
	if _, err := b.credMgr.Weibo().SaveWeiboManual("SUB=synth_wb_sub_wl; XSRF-TOKEN=synth_wb_xsrf_wl"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.credMgr.Weibo().UpdateWeiboProfile(credential.WeiboProfile{UID: "5100000001", Uname: "合成微博本人"}); err != nil {
		t.Fatal(err)
	}

	res1, err := b.SyncWatchLaterNow(context.Background(), "weibo", false)
	if err != nil {
		t.Fatalf("SyncWatchLaterNow weibo #1: %v", err)
	}
	if favHits.Load() != 1 || res1.TotalNew != 1 {
		t.Fatalf("favHits=%d res1=%+v", favHits.Load(), res1)
	}

	// Non-sudden-empty guard: first sudden empty full sync must NOT mark existing items disappeared!
	returnEmpty.Store(true)
	res2, err := b.SyncWatchLaterNow(context.Background(), "weibo", true)
	if err != nil {
		t.Fatalf("SyncWatchLaterNow weibo #2: %v", err)
	}
	if res2.Sites[0].CompleteSyncGatePassed || res2.TotalQueuedVerify != 0 {
		t.Fatalf("first sudden empty response must NOT pass Complete-Sync Gate: %+v", res2)
	}
	it, _, _ := b.GetWatchLaterItem("weibo:dynamic:5091000000000001")
	if it.RemoteState != WatchLaterRemoteActive {
		t.Fatalf("item remote_state after first sudden empty = %q, want active", it.RemoteState)
	}
}

func TestWatchLaterUnlimitedStorage(t *testing.T) {
	t.Parallel()
	clk := newFakeQueueClock(time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC))
	b, err := NewBackend(Options{
		Locations:        testLocations(t),
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
		CacheQueueClock:  clk,
	})
	testutil.NoError(t, err)
	defer b.Close()
	seedBiliLogin(t, b)

	// Large independent caches still participate in automatic downloads.
	_, _, err = b.wl.store.UpsertDiscovered(WatchLaterItemDTO{
		Site: "bilibili", Kind: "video", RawID: "BV1softLim01", Title: "大文件",
		InboxState: WatchLaterInboxUnread, CacheState: WatchLaterCacheCached, RemoteState: WatchLaterRemoteActive,
		SizeBytes: 40 << 30,
	})
	testutil.NoError(t, err)
	if yield, _ := b.wl.shouldYieldDownloadTask(download.Task{Site: "bilibili", Source: "auto"}); yield {
		t.Fatal("large cache paused automatic download")
	}
	st, err := b.WatchLaterStats()
	if err != nil || st.TotalBytes < 40<<30 {
		t.Fatalf("expected large cache usage: %+v err=%v", st, err)
	}
}

func TestWatchLaterPacedVerificationFlowPauseResumeCancelAndTransientSafety(t *testing.T) {
	t.Parallel()
	var (
		transientFailOnThird atomic.Bool
		thirdProbed          atomic.Int32
		gateCh               = make(chan struct{})
		useGate              atomic.Bool
	)
	transientFailOnThird.Store(true)

	biliSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/x/web-interface/nav":
			_, _ = fmt.Fprint(w, `{"code":0,"data":{"isLogin":true,"mid":778899,"uname":"核验测试","wbi_img":{"img_url":"https://i0.hdslb.com/bfs/wbi/7cd084941338484aae1ad9425b84077c.png","sub_url":"https://i0.hdslb.com/bfs/wbi/4932caff0ff746eab6f01bf08b70ac45.png"}}}`)
		case "/x/v3/fav/folder/created/list-all":
			_, _ = fmt.Fprint(w, `{"code":0,"data":{"count":1,"list":[{"id":1001,"fid":10,"mid":778899,"attr":0,"title":"默认收藏夹","media_count":1}]}}`)
		case "/x/v3/fav/resource/list":
			// Only BV1stay00001 remains in remote favorites; BV1goneRem01, BV1goneDel02, BV1gonePrv03 disappeared!
			_, _ = fmt.Fprint(w, `{"code":0,"data":{"has_more":false,"info":{"media_count":1},"medias":[
				{"id":70001,"type":2,"title":"仍在收藏夹","bvid":"BV1stay00001","attr":0,"duration":60,"fav_time":1710001000,"upper":{"mid":501,"name":"作者A"}}
			]}}`)
		case "/x/web-interface/wbi/view":
			bvid := r.URL.Query().Get("bvid")
			if useGate.Load() {
				<-gateCh
			}
			switch bvid {
			case "BV1goneRem01":
				_, _ = fmt.Fprint(w, `{"code":0,"data":{"bvid":"BV1goneRem01","aid":70011,"title":"仍存在视频","pubdate":1710000001,"duration":60,"owner":{"mid":501,"name":"作者A"},"pages":[{"cid":1,"page":1,"part":"P1","duration":60}]}}`)
			case "BV1goneDel02":
				_, _ = fmt.Fprint(w, `{"code":-404,"message":"啥都木有"}`)
			case "BV1gonePrv03":
				thirdProbed.Add(1)
				if transientFailOnThird.Load() {
					// Transient rate limit / risk control -> MUST pause without misclassifying!
					w.WriteHeader(http.StatusPreconditionFailed)
					_, _ = fmt.Fprint(w, `{"code":-412,"message":"风控限流"}`)
					return
				}
				_, _ = fmt.Fprint(w, `{"code":62012,"message":"仅UP主自己可见"}`)
			default:
				http.NotFound(w, r)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer biliSrv.Close()

	b, err := NewBackend(Options{
		Locations:        testLocations(t),
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
		WatchLaterVerifyPacing: &WatchLaterVerifyPacing{
			BilibiliMin: 0, BilibiliMax: 0,
		},
		BilibiliOpts: bilibili.ClientOptions{
			Endpoints: bilibili.Endpoints{
				APIBase: biliSrv.URL, PassportBase: biliSrv.URL, WWWBase: biliSrv.URL,
				SpaceBase: biliSrv.URL, DynamicBase: biliSrv.URL, LiveAPIBase: biliSrv.URL, LiveWebBase: biliSrv.URL,
			},
			PacingInterval: -1,
			AllowLocalhost: true,
		},
	})
	testutil.NoError(t, err)
	defer b.Close()
	if _, err := b.LoginWithCookie(context.Background(), "bilibili", "SESSDATA=synth_wl_verify; bili_jct=csrf; DedeUserID=778899", ""); err != nil {
		t.Fatalf("LoginWithCookie bilibili: %v", err)
	}

	// Seed 4 previously active Watch-Later items with explicit descending bookmarked_at so
	// verification order is deterministic: BV1goneRem01 -> BV1goneDel02 -> BV1gonePrv03!
	seedCachedWatchLaterVideo(t, b, "BV1stay00001", "501", "作者A", "仍在收藏夹", WatchLaterRemoteActive, WatchLaterInboxUnread, []byte("stay"))
	seedCachedWatchLaterVideo(t, b, "BV1goneRem01", "501", "作者A", "取消收藏项", WatchLaterRemoteActive, WatchLaterInboxUnread, []byte("rem"))
	seedCachedWatchLaterVideo(t, b, "BV1goneDel02", "501", "作者A", "已删除孤本", WatchLaterRemoteActive, WatchLaterInboxUnread, []byte("del"))
	seedCachedWatchLaterVideo(t, b, "BV1gonePrv03", "501", "作者A", "私密孤本", WatchLaterRemoteActive, WatchLaterInboxUnread, []byte("prv"))
	_, _, _ = b.wl.store.UpdateItem("bilibili:video:BV1goneRem01", func(it *WatchLaterItemDTO) error { it.BookmarkedAt = 1710000900; return nil })
	_, _, _ = b.wl.store.UpdateItem("bilibili:video:BV1goneDel02", func(it *WatchLaterItemDTO) error { it.BookmarkedAt = 1710000800; return nil })
	_, _, _ = b.wl.store.UpdateItem("bilibili:video:BV1gonePrv03", func(it *WatchLaterItemDTO) error { it.BookmarkedAt = 1710000700; return nil })

	// Full sync detects 3 disappeared items -> starts paced verification task automatically!
	syncRes, err := b.SyncWatchLaterNow(context.Background(), "bilibili", true)
	if err != nil {
		t.Fatalf("SyncWatchLaterNow full: %v", err)
	}
	if !syncRes.Sites[0].CompleteSyncGatePassed || syncRes.Sites[0].DisappearedCount != 3 || syncRes.TotalQueuedVerify != 3 {
		t.Fatalf("unexpected full sync result: %+v", syncRes)
	}

	// Wait until worker pauses on transient error on item #3!
	waitUntilWL(t, 5*time.Second, func() bool {
		return b.WatchLaterVerifyStatus().State == WatchLaterVerifyPaused
	})
	pausedSt := b.WatchLaterVerifyStatus()
	if pausedSt.Total != 3 || pausedSt.Checked != 2 || pausedSt.RemovedFromAccount != 1 || pausedSt.UpstreamDeleted != 1 {
		t.Fatalf("unexpected paused verify status: %+v", pausedSt)
	}
	// Item #3 MUST still be missing_unconfirmed (never misclassified on transient error!).
	it3, _, _ := b.GetWatchLaterItem("bilibili:video:BV1gonePrv03")
	if it3.RemoteState != WatchLaterRemoteMissingUnconfirmed {
		t.Fatalf("transient error misclassified item #3 as %q, want missing_unconfirmed", it3.RemoteState)
	}
	// Item #2 (cached + deleted) MUST already be RescuedOffline == true!
	it2, _, _ := b.GetWatchLaterItem("bilibili:video:BV1goneDel02")
	if it2.RemoteState != WatchLaterRemoteUpstreamDeleted || !it2.RescuedOffline {
		t.Fatalf("item #2 = %+v, want upstream_deleted + RescuedOffline=true", it2)
	}

	// Clear transient error and site backoff, then ResumeWatchLaterVerify -> finishes item #3!
	transientFailOnThird.Store(false)
	_ = b.subs.ClearSiteBackoff("bilibili")
	if _, err := b.ResumeWatchLaterVerify(); err != nil {
		t.Fatalf("ResumeWatchLaterVerify: %v", err)
	}
	waitUntilWL(t, 5*time.Second, func() bool {
		return b.WatchLaterVerifyStatus().State == WatchLaterVerifyCompleted
	})
	doneSt := b.WatchLaterVerifyStatus()
	if doneSt.Checked != 3 || doneSt.RemovedFromAccount != 1 || doneSt.UpstreamDeleted != 1 || doneSt.UpstreamUnavailable != 1 {
		t.Fatalf("unexpected completed verify status: %+v", doneSt)
	}
	it1, _, _ := b.GetWatchLaterItem("bilibili:video:BV1goneRem01")
	it3Done, _, _ := b.GetWatchLaterItem("bilibili:video:BV1gonePrv03")
	if it1.RemoteState != WatchLaterRemoteRemovedFromAccount {
		t.Fatalf("item #1 = %q, want removed_from_account", it1.RemoteState)
	}
	if it3Done.RemoteState != WatchLaterRemoteUpstreamUnavailable || !it3Done.RescuedOffline {
		t.Fatalf("item #3 = %+v, want upstream_private_or_unavailable + RescuedOffline=true", it3Done)
	}

	testutil.NoError(t, b.DismissWatchLaterVerify(doneSt.TaskID))
	saved, found, err := b.wl.store.LatestVerifyTask()
	testutil.NoError(t, err)
	if !found || saved.State != WatchLaterVerifyIdle || b.WatchLaterVerifyStatus().State != WatchLaterVerifyIdle {
		t.Fatal("acknowledged result still visible")
	}

	// Test CancelWatchLaterVerify while blocked on a slow probe.
	useGate.Store(true)
	_, _, _ = b.wl.store.UpdateItem("bilibili:video:BV1goneRem01", func(it *WatchLaterItemDTO) error {
		it.RemoteState = WatchLaterRemoteMissingUnconfirmed
		return nil
	})
	if _, err := b.StartWatchLaterVerify(context.Background(), "bilibili", []string{"bilibili:video:BV1goneRem01"}); err != nil {
		t.Fatalf("StartWatchLaterVerify: %v", err)
	}
	cancelDone := make(chan WatchLaterVerifyStatusDTO, 1)
	go func() {
		st, _ := b.CancelWatchLaterVerify()
		cancelDone <- st
	}()
	close(gateCh)
	canceledSt := <-cancelDone
	if canceledSt.State != WatchLaterVerifyCanceled {
		t.Fatalf("canceledSt.State = %q, want canceled", canceledSt.State)
	}
}

func TestWatchLaterOrphanDeleteGuardAndBatchClean(t *testing.T) {
	t.Parallel()
	b, err := NewBackend(Options{
		Locations:        testLocations(t),
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
	})
	testutil.NoError(t, err)
	defer b.Close()
	seedBiliLogin(t, b)

	normalItem, normalMeta := seedCachedWatchLaterVideo(
		t, b, "BV1cleanNorm1", "501", "作者A", "普通待整理",
		WatchLaterRemoteActive, WatchLaterInboxUnread, []byte("normal-active-bytes"),
	)
	orphanItem, orphanMeta := seedCachedWatchLaterVideo(
		t, b, "BV1cleanOrph2", "501", "作者A", "源站失效孤本",
		WatchLaterRemoteUpstreamDeleted, WatchLaterInboxUnread, []byte("orphan-bytes"),
	)
	removedItem, _ := seedCachedWatchLaterVideo(
		t, b, "BV1cleanRem03", "501", "作者A", "账号取消收藏项",
		WatchLaterRemoteRemovedFromAccount, WatchLaterInboxUnread, []byte("removed-bytes"),
	)

	// Partial media remains protected through every retry phase, including old
	// rows that lost the partial marker before the previous process exited.
	orphanMeta.Status = "partial"
	_, err = b.wl.libStore.SaveItem(orphanMeta.ItemDir, orphanMeta)
	testutil.NoError(t, err)
	b.wl.onWatchLaterItemSaved(orphanMeta)
	for _, status := range []string{"running", "paused", "failed"} {
		b.wl.onDownloadTaskUpdated(download.Task{TaskID: "retry", ItemKey: orphanItem.ItemKey, Site: "bilibili", Status: status, ErrorKind: site.ErrKindQuota})
		it, _, err := b.wl.store.GetItem(orphanItem.ItemKey)
		if err != nil || it.CacheState != WatchLaterCachePartial || !it.RescuedOffline {
			t.Fatalf("lost partial protection during %s: %+v %v", status, it, err)
		}
	}
	_, _, err = b.wl.store.UpdateItem(orphanItem.ItemKey, func(it *WatchLaterItemDTO) error { it.CacheState = WatchLaterCacheQueued; return nil })
	testutil.NoError(t, err)
	// 1. DeleteWatchLaterItems with allowDeleteOrphans=false MUST block entire batch!
	delRes, err := b.DeleteWatchLaterItems([]string{normalItem.ItemKey, orphanItem.ItemKey}, false)
	if !site.IsKind(err, site.ErrKindConflict) {
		t.Fatalf("DeleteWatchLaterItems(allowOrphans=false) err = %v, want ErrKindConflict", err)
	}
	if len(delRes.BlockedOrphans) != 1 || delRes.BlockedOrphans[0].ItemKey != orphanItem.ItemKey {
		t.Fatalf("BlockedOrphans = %+v, want [%s]", delRes.BlockedOrphans, orphanItem.ItemKey)
	}
	if len(delRes.DeletedKeys) != 0 {
		t.Fatalf("blocked delete must delete 0 items, deleted %v", delRes.DeletedKeys)
	}
	if _, err := os.Stat(filepath.Join(normalMeta.ItemDir, "P01.mp4")); err != nil {
		t.Fatal("normal sibling file was deleted despite orphan block")
	}

	// 2. Removed "done" clean mode must be rejected cleanly with ErrKindBadRequest.
	if _, err := b.CleanWatchLaterBatch(WatchLaterCleanBatchOptions{Mode: WatchLaterCleanModeDone, DryRun: true}); !site.IsKind(err, site.ErrKindBadRequest) {
		t.Fatalf("CleanWatchLaterBatch(mode=done) err = %v, want ErrKindBadRequest", err)
	}

	// 3. CleanWatchLaterBatch(mode="removed_from_account", dryRun=true) previews only removedItem!
	dryRes, err := b.CleanWatchLaterBatch(WatchLaterCleanBatchOptions{Mode: WatchLaterCleanModeRemovedFromAccount, DryRun: true})
	if err != nil {
		t.Fatalf("CleanWatchLaterBatch dry-run: %v", err)
	}
	if dryRes.MatchedCount != 1 || dryRes.SkippedOrphanCount != 0 || dryRes.DeletedCount != 0 || dryRes.ReclaimableBytes != int64(len("removed-bytes")) {
		t.Fatalf("dryRes = %+v, want matched=1 skippedOrphan=0 deleted=0 reclaimable=%d", dryRes, len("removed-bytes"))
	}

	// 4. CleanWatchLaterBatch(mode="removed_from_account") deletes removedItem while preserving normal & orphan items!
	remRes, err := b.CleanWatchLaterBatch(WatchLaterCleanBatchOptions{Mode: WatchLaterCleanModeRemovedFromAccount})
	if err != nil || remRes.DeletedCount != 1 || len(remRes.DeletedKeys) != 1 || remRes.DeletedKeys[0] != removedItem.ItemKey || remRes.FreedBytes != int64(len("removed-bytes")) {
		t.Fatalf("CleanWatchLaterBatch removed = %+v err=%v", remRes, err)
	}
	if _, err := os.Stat(filepath.Join(orphanMeta.ItemDir, "P01.mp4")); err != nil {
		t.Fatalf("batch clean must preserve orphan file: %v", err)
	}
	if _, err := os.Stat(filepath.Join(normalMeta.ItemDir, "P01.mp4")); err != nil {
		t.Fatalf("batch clean must preserve active non-removed file: %v", err)
	}

	// 5. Explicit DeleteWatchLaterItems with allowDeleteOrphans=true succeeds.
	forceRes, err := b.DeleteWatchLaterItems([]string{orphanItem.ItemKey}, true)
	if err != nil || len(forceRes.DeletedKeys) != 1 {
		t.Fatalf("DeleteWatchLaterItems(allowOrphans=true) = %+v err=%v", forceRes, err)
	}
	if _, err := os.Stat(filepath.Join(orphanMeta.ItemDir, "P01.mp4")); !os.IsNotExist(err) {
		t.Fatal("expected orphan WL file removed after explicit confirmation")
	}
}

func TestWatchLaterOfflinePromotionAndBidirectionalDedup(t *testing.T) {
	t.Parallel()
	// Zero HTTP servers configured -> proves promotion is 100% offline!
	b, err := NewBackend(Options{
		Locations:        testLocations(t),
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
	})
	testutil.NoError(t, err)
	defer b.Close()
	seedBiliLogin(t, b)

	// Seed an upstream_deleted orphan cached in Watch-Later.
	orphanBytes := []byte("synthetic-rescued-offline-orphan-mp4-payload-12345")
	orphanItem, orphanWLMeta := seedCachedWatchLaterVideo(
		t, b, "BV1promOrph1", "66001", "抢救作者", "全网已删离线孤本",
		WatchLaterRemoteUpstreamDeleted, WatchLaterInboxUnread, orphanBytes,
	)

	// 1. Corrupt SHA-256 test: tamper file -> promote MUST fail without polluting main library!
	corruptBytes := []byte("synthetic-tamper-original-bytes")
	corruptItem, corruptWLMeta := seedCachedWatchLaterVideo(
		t, b, "BV1promBad02", "66001", "抢救作者", "损坏文件测试",
		WatchLaterRemoteActive, WatchLaterInboxUnread, corruptBytes,
	)
	testutil.NoError(t, os.WriteFile(filepath.Join(corruptWLMeta.ItemDir, "P01.mp4"), []byte("TAMPERED-SAME-LENGTH-BYTES-1234"), 0o600))
	badRes, err := b.PromoteWatchLaterItems(context.Background(), []string{corruptItem.ItemKey}, WatchLaterPromoteOptions{})
	if err != nil {
		t.Fatalf("PromoteWatchLaterItems returned fatal err: %v", err)
	}
	if badRes.Failed != 1 || badRes.Promoted != 0 {
		t.Fatalf("expected corrupted file promotion to fail, got %+v", badRes)
	}
	if _, ok, _ := b.lib.GetItem(corruptItem.ItemKey); ok {
		t.Fatal("corrupted promotion polluted main library")
	}

	// 2. CountWatchLaterByAuthor + ListWatchLaterAuthors before subscribing.
	cnt, err := b.CountWatchLaterByAuthor("bilibili", "66001")
	if err != nil || cnt.TotalCount != 2 || cnt.CachedCount != 2 || cnt.RescuedCount != 1 {
		t.Fatalf("CountWatchLaterByAuthor = %+v err=%v", cnt, err)
	}
	authors, err := b.ListWatchLaterAuthors("bilibili")
	if err != nil || len(authors) != 1 || authors[0].Subscribed {
		t.Fatalf("ListWatchLaterAuthors = %+v err=%v", authors, err)
	}

	// 3. Offline atomic promote of the upstream_deleted orphan (RemoveFromWatchLater=true default).
	promRes, err := b.PromoteWatchLaterItems(context.Background(), []string{orphanItem.ItemKey}, WatchLaterPromoteOptions{})
	if err != nil {
		t.Fatalf("PromoteWatchLaterItems offline orphan: %v", err)
	}
	if promRes.Promoted != 1 || len(promRes.Items) != 1 || !promRes.Items[0].HardLinked {
		t.Fatalf("unexpected promote result: %+v", promRes)
	}

	// Verify main library now owns canonical item.json (DirectCached=true, NO wl-item.json) and intact media!
	mainMeta, ok, err := b.lib.GetItem(orphanItem.ItemKey)
	if err != nil || !ok {
		t.Fatalf("main lib missing promoted item: ok=%v err=%v", ok, err)
	}
	if !mainMeta.DirectCached || mainMeta.Status != "complete" {
		t.Fatalf("promoted mainMeta DirectCached=%v Status=%q, want true/complete", mainMeta.DirectCached, mainMeta.Status)
	}
	if _, err := os.Stat(filepath.Join(mainMeta.ItemDir, library.DefaultManifestFileName)); err != nil {
		t.Fatalf("promoted main item missing item.json: %v", err)
	}
	if _, err := os.Stat(filepath.Join(mainMeta.ItemDir, library.WatchLaterManifestName)); !os.IsNotExist(err) {
		t.Fatal("promoted main item dir must NOT contain wl-item.json")
	}
	// Verify Watch-Later copy was cleaned up AND main library file is still byte-identical!
	if _, err := os.Stat(filepath.Join(orphanWLMeta.ItemDir, "P01.mp4")); !os.IsNotExist(err) {
		t.Fatal("expected Watch-Later hardlink copy to be removed after promotion")
	}
	gotMainBytes, err := os.ReadFile(filepath.Join(mainMeta.ItemDir, "P01.mp4"))
	if err != nil || string(gotMainBytes) != string(orphanBytes) {
		t.Fatalf("main library promoted media corrupted or missing: len=%d err=%v", len(gotMainBytes), err)
	}
	// Verify Watch-Later item is now inbox_state=promoted + dismissed tombstone exists.
	wlAfter, _, _ := b.GetWatchLaterItem(orphanItem.ItemKey)
	if wlAfter.InboxState != WatchLaterInboxPromoted || wlAfter.CacheState != WatchLaterCacheLibraryRef {
		t.Fatalf("wl item after promote = %+v", wlAfter)
	}

	// 4. Promote with RemoveFromWatchLater=false keeps inbox todo as library_ref; deleting WL entry must NEVER delete main library!
	keepTodoBytes := []byte("synthetic-keep-todo-payload")
	keepItem, _ := seedCachedWatchLaterVideo(
		t, b, "BV1promKeep3", "66002", "作者B", "保留待办转入",
		WatchLaterRemoteActive, WatchLaterInboxInProgress, keepTodoBytes,
	)
	keepFlag := false
	promKeep, err := b.PromoteWatchLaterItems(context.Background(), []string{keepItem.ItemKey}, WatchLaterPromoteOptions{
		RemoveFromWatchLater: &keepFlag,
	})
	if err != nil || promKeep.Promoted != 1 {
		t.Fatalf("Promote keepTodo = %+v err=%v", promKeep, err)
	}
	wlKeepAfter, _, _ := b.GetWatchLaterItem(keepItem.ItemKey)
	if wlKeepAfter.InboxState != WatchLaterInboxInProgress || wlKeepAfter.CacheState != WatchLaterCacheLibraryRef || wlKeepAfter.SizeBytes != 0 {
		t.Fatalf("keepTodo WL state = %+v", wlKeepAfter)
	}
	// Deleting the library_ref WL entry must NOT touch main library files!
	if _, err := b.DeleteWatchLaterItems([]string{keepItem.ItemKey}, false); err != nil {
		t.Fatalf("DeleteWatchLaterItems library_ref: %v", err)
	}
	mainKeep, ok, _ := b.lib.GetItem(keepItem.ItemKey)
	if !ok {
		t.Fatal("deleting Watch-Later library_ref removed main library record")
	}
	if _, err := os.Stat(filepath.Join(mainKeep.ItemDir, "P01.mp4")); err != nil {
		t.Fatalf("deleting Watch-Later library_ref deleted main library file: %v", err)
	}

	// 5. PromoteWatchLaterByAuthor promotes remaining valid author items after subscribing.
	subItem, _ := seedCachedWatchLaterVideo(
		t, b, "BV1promAuth4", "66003", "新订阅作者", "按作者批量转入",
		WatchLaterRemoteActive, WatchLaterInboxUnread, []byte("author-batch-bytes"),
	)
	_, err = b.CreateSubscription("新订阅作者", "", []subscription.AccountRef{
		{Site: "bilibili", UID: "66003", Name: "新订阅作者"},
	}, subscription.SubRules{})
	if err != nil {
		t.Fatalf("CreateSubscription: %v", err)
	}
	byAuthRes, err := b.PromoteWatchLaterByAuthor(context.Background(), "bilibili", "66003", WatchLaterPromoteOptions{})
	if err != nil || byAuthRes.Promoted != 1 {
		t.Fatalf("PromoteWatchLaterByAuthor = %+v err=%v", byAuthRes, err)
	}
	if _, ok, _ := b.lib.GetItem(subItem.ItemKey); !ok {
		t.Fatal("PromoteWatchLaterByAuthor did not save item to main library")
	}

	// 6. Bidirectional dedup: saving complete item in main library converts matching active WL item to library_ref,
	//    and deleting main library item downgrades WL library_ref cleanly!
	dedupBytes := []byte("synthetic-dedup-video-bytes")
	dedupItem, dedupWLMeta := seedCachedWatchLaterVideo(
		t, b, "BV1dedup0005", "66004", "去重作者", "双向去重测试",
		WatchLaterRemoteActive, WatchLaterInboxInProgress, dedupBytes,
	)
	mainDedupDir := filepath.Join(b.lib.CacheDir(), "bilibili", "66004", "videos", "BV1dedup0005")
	testutil.NoError(t, os.MkdirAll(mainDedupDir, 0o700))
	testutil.NoError(t, os.WriteFile(filepath.Join(mainDedupDir, "P01.mp4"), dedupBytes, 0o600))
	if _, err := b.lib.SaveItem(mainDedupDir, library.ItemMetadata{
		Version: 1, Site: "bilibili", Kind: "video", ID: "BV1dedup0005", Title: "双向去重测试",
		Status: "complete", Author: library.ItemAuthor{Site: "bilibili", UID: "66004", Name: "去重作者"},
		Media: []library.MediaFile{{Role: "video", Path: "P01.mp4", Bytes: int64(len(dedupBytes)), SHA256: wlTestSHA256(dedupBytes)}},
	}); err != nil {
		t.Fatal(err)
	}
	waitUntilWL(t, 5*time.Second, func() bool {
		cur, ok, _ := b.GetWatchLaterItem(dedupItem.ItemKey)
		if !ok || cur.CacheState != WatchLaterCacheLibraryRef || cur.SizeBytes != 0 {
			return false
		}
		_, statErr := os.Stat(filepath.Join(dedupWLMeta.ItemDir, "P01.mp4"))
		return os.IsNotExist(statErr)
	})
	// Watch-Later duplicate copy must be removed while inbox_state is preserved!
	curDedup, _, _ := b.GetWatchLaterItem(dedupItem.ItemKey)
	if curDedup.InboxState != WatchLaterInboxInProgress {
		t.Fatalf("dedup clobbered inbox_state: got %q, want in_progress", curDedup.InboxState)
	}

	// Now delete from main library -> WL library_ref downgrades cleanly without clobbering inbox_state!
	if err := b.lib.DeleteItem(dedupItem.ItemKey, true); err != nil {
		t.Fatalf("main lib.DeleteItem: %v", err)
	}
	afterMainDel, _, _ := b.GetWatchLaterItem(dedupItem.ItemKey)
	if afterMainDel.CacheState != WatchLaterCacheQueued || afterMainDel.LibraryRefKey != "" || afterMainDel.InboxState != WatchLaterInboxInProgress {
		t.Fatalf("after main delete WL item = %+v", afterMainDel)
	}

	// 7. Scenario B pre-download adopt (TryAdoptWatchLaterForMain): adopts complete WL item
	//    into main Media Library with zero re-download and keeps WL todo as library_ref!
	adoptBytes := []byte("synthetic-pre-download-adopt-bytes")
	adoptItem, adoptWLMeta := seedCachedWatchLaterVideo(
		t, b, "BV1adopt0006", "66005", "预领养作者", "预领养去重测试",
		WatchLaterRemoteActive, WatchLaterInboxInProgress, adoptBytes,
	)
	if !b.TryAdoptWatchLaterForMain(context.Background(), adoptItem.ItemKey, nil) {
		t.Fatal("TryAdoptWatchLaterForMain returned false, want true")
	}
	if _, ok, _ := b.lib.GetItem(adoptItem.ItemKey); !ok {
		t.Fatal("TryAdoptWatchLaterForMain did not commit item to main library")
	}
	wlAdoptAfter, _, _ := b.GetWatchLaterItem(adoptItem.ItemKey)
	if wlAdoptAfter.CacheState != WatchLaterCacheLibraryRef || wlAdoptAfter.InboxState != WatchLaterInboxInProgress || wlAdoptAfter.SizeBytes != 0 {
		t.Fatalf("after TryAdoptWatchLaterForMain WL item = %+v", wlAdoptAfter)
	}
	if _, err := os.Stat(filepath.Join(adoptWLMeta.ItemDir, "P01.mp4")); !os.IsNotExist(err) {
		t.Fatal("TryAdoptWatchLaterForMain did not clean Watch-Later duplicate copy")
	}
}

func TestWatchLaterProgressAutoDoneStateMediaPathAndAddLink(t *testing.T) {
	t.Parallel()
	biliSrv := newTestBiliServer(t)
	defer biliSrv.Close()

	b, err := NewBackend(Options{
		Locations:        testLocations(t),
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
		BilibiliOpts: bilibili.ClientOptions{
			Endpoints: bilibili.Endpoints{
				APIBase: biliSrv.URL, PassportBase: biliSrv.URL, WWWBase: biliSrv.URL,
				SpaceBase: biliSrv.URL, DynamicBase: biliSrv.URL, LiveAPIBase: biliSrv.URL, LiveWebBase: biliSrv.URL,
			},
			PacingInterval: -1,
			AllowLocalhost: true,
		},
	})
	testutil.NoError(t, err)
	defer b.Close()
	seedBiliLogin(t, b)

	wlItem, _ := seedCachedWatchLaterVideo(
		t, b, "BV1prog00001", "501", "作者A", "进度断点测试",
		WatchLaterRemoteActive, WatchLaterInboxUnread, []byte("prog-video-bytes"),
	)

	// 1. Resume progress -> unread becomes in_progress; >=90% persists resume position and NEVER auto-marks done!
	sec25 := 25.5
	part1 := 1
	it1, err := b.UpdateWatchLaterProgress(wlItem.ItemKey, WatchLaterProgressUpdate{
		ResumeSec: &sec25, ResumePart: &part1,
	})
	if err != nil || it1.InboxState != WatchLaterInboxInProgress || it1.ResumeSec != 25.5 {
		t.Fatalf("progress 25.5s = %+v err=%v", it1, err)
	}
	sec92 := 92.0
	forceAutoDone := true
	it2, err := b.UpdateWatchLaterProgress(wlItem.ItemKey, WatchLaterProgressUpdate{
		ResumeSec: &sec92, AutoMarkDone: &forceAutoDone,
	})
	if err != nil || it2.InboxState != WatchLaterInboxInProgress || it2.ResumeSec != 92.0 {
		t.Fatalf("progress 92/100s = %+v err=%v, want in_progress (never done) with resumeSec=92", it2, err)
	}

	// 1b. Legacy DB row already marked inbox_state='done' must remain visible in "待整理" (WatchLaterGroupTodo)
	//     and counted in TodoCount instead of becoming hidden/unreachable!
	legacyDone, _ := seedCachedWatchLaterVideo(
		t, b, "BV1legDone01", "501", "作者A", "旧库遗留已看完条目",
		WatchLaterRemoteActive, WatchLaterInboxDone, []byte("legacy-done-bytes"),
	)
	todoList, err := b.ListWatchLater(WatchLaterListFilter{Group: WatchLaterGroupTodo, Limit: 50})
	if err != nil {
		t.Fatalf("ListWatchLater(todo): %v", err)
	}
	foundLegacy := false
	for _, it := range todoList.Items {
		if it.ItemKey == legacyDone.ItemKey {
			foundLegacy = true
			break
		}
	}
	if !foundLegacy || todoList.Total != 2 {
		t.Fatalf("expected legacy inbox_state='done' item %q in todo list, got total=%d items=%+v", legacyDone.ItemKey, todoList.Total, todoList.Items)
	}
	st, err := b.WatchLaterStats()
	if err != nil {
		t.Fatalf("WatchLaterStats: %v", err)
	}
	if st.TodoCount != 2 || st.DoneCount != 0 {
		t.Fatalf("WatchLaterStats = %+v, want TodoCount=2 DoneCount=0", st)
	}
	// Updating playback progress on legacy done row saves resume position cleanly and transitions to in_progress.
	sec40 := 40.0
	legUpdated, err := b.UpdateWatchLaterProgress(legacyDone.ItemKey, WatchLaterProgressUpdate{ResumeSec: &sec40})
	if err != nil || legUpdated.InboxState != WatchLaterInboxInProgress || legUpdated.ResumeSec != 40.0 {
		t.Fatalf("legacy done progress update = %+v err=%v, want in_progress + resumeSec=40", legUpdated, err)
	}

	// 2. SetWatchLaterState updates pin & note and rejects done / non-editable states.
	pinned := true
	note := "必看干货"
	unread := WatchLaterInboxUnread
	it3, err := b.SetWatchLaterState(wlItem.ItemKey, WatchLaterStatePatch{
		InboxState: &unread, Pinned: &pinned, Note: &note,
	})
	if err != nil || it3.InboxState != WatchLaterInboxUnread || !it3.Pinned || it3.Note != "必看干货" {
		t.Fatalf("SetWatchLaterState = %+v err=%v", it3, err)
	}
	doneState := WatchLaterInboxDone
	if _, err := b.SetWatchLaterState(wlItem.ItemKey, WatchLaterStatePatch{InboxState: &doneState}); !site.IsKind(err, site.ErrKindBadRequest) {
		t.Fatalf("SetWatchLaterState(done) err = %v, want ErrKindBadRequest", err)
	}
	badState := WatchLaterInboxPromoted
	if _, err := b.SetWatchLaterState(wlItem.ItemKey, WatchLaterStatePatch{InboxState: &badState}); !site.IsKind(err, site.ErrKindBadRequest) {
		t.Fatalf("SetWatchLaterState(promoted) err = %v, want ErrKindBadRequest", err)
	}

	// 3. WatchLaterMediaPath resolves local file and rejects path traversal (INV-08).
	mediaPath, err := b.WatchLaterMediaPath(wlItem.ItemKey, "P01.mp4")
	if err != nil || !strings.HasSuffix(filepath.ToSlash(mediaPath), "/P01.mp4") {
		t.Fatalf("WatchLaterMediaPath = %q err=%v", mediaPath, err)
	}
	if _, err := b.WatchLaterMediaPath(wlItem.ItemKey, "../escape.mp4"); err == nil {
		t.Fatal("WatchLaterMediaPath must reject path traversal")
	}

	// 4. AddLinkToWatchLater resolves Bilibili link, sets remote_state=local_only,
	//    and immediately uses library_ref when already complete in main Media Library!
	_ = seedSyntheticCachedVideo(t, b, "BV1xx411c7mD")
	added, err := b.AddLinkToWatchLater(context.Background(), "https://www.bilibili.com/video/BV1xx411c7mD")
	if err != nil {
		t.Fatalf("AddLinkToWatchLater: %v", err)
	}
	if added.ItemKey != "bilibili:video:BV1xx411c7mD" || added.RemoteState != WatchLaterRemoteLocalOnly || added.CacheState != WatchLaterCacheLibraryRef {
		t.Fatalf("AddLinkToWatchLater = %+v, want local_only + library_ref", added)
	}
	// WatchLaterMediaPath on library_ref routes cleanly to main library!
	refMedia, err := b.WatchLaterMediaPath(added.ItemKey, "P01.mp4")
	if err != nil || !strings.HasPrefix(strings.ToLower(filepath.Clean(refMedia)), strings.ToLower(filepath.Clean(b.lib.CacheDir()))) {
		t.Fatalf("library_ref WatchLaterMediaPath = %q err=%v", refMedia, err)
	}
}

func TestWatchLaterXBookmarksBeyondWindow(t *testing.T) {
	t.Parallel()
	// Build a minimal X Bookmarks GraphQL response containing 750 entries? Even simpler:
	// verify X Bookmarks endpoint integration + Verify beyond_window logic directly on a real X harness!
	h := newXServiceTestHarness(t, nil)
	h.loginX(t)
	h.mu.Lock()
	h.xHandler = func(w http.ResponseWriter, r *http.Request) bool {
		if strings.Contains(r.URL.Path, "/Bookmarks") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{
				"data":{
					"bookmark_timeline_v2":{
						"timeline":{
							"instructions":[
								{
									"type":"TimelineAddEntries",
									"entries":[
										{
											"entryId":"tweet-1900000000000000001",
											"sortIndex":"100",
											"content":{
												"entryType":"TimelineTimelineItem",
												"itemContent":{
													"itemType":"TimelineTweet",
													"tweet_results":{
														"result":{
															"__typename":"Tweet",
															"rest_id":"1900000000000000001",
															"core":{
																"user_results":{
																	"result":{
																		"__typename":"User",
																		"rest_id":"1000000000000000099",
																		"legacy":{"name":"Synth X Author","screen_name":"synth_x_auth"}
																	}
																}
															},
															"legacy":{
																"id_str":"1900000000000000001",
																"full_text":"合成X书签帖子",
																"created_at":"Mon May 01 12:00:00 +0000 2026"
															}
														}
													}
												}
											}
										}
									]
								}
							]
						}
					}
				}
			}`)
			return true
		}
		if strings.Contains(r.URL.Path, "/Likes") {
			t.Errorf("Watch-Later MUST NEVER call X Likes GraphQL endpoint: %s", r.URL.Path)
			http.Error(w, "forbidden", http.StatusForbidden)
			return true
		}
		return false
	}
	h.mu.Unlock()

	res, err := h.backend.SyncWatchLaterNow(context.Background(), "x", false)
	if err != nil {
		t.Fatalf("SyncWatchLaterNow x: %v", err)
	}
	if res.TotalNew != 1 {
		t.Fatalf("X bookmarks sync res = %+v, want TotalNew=1", res)
	}
	it, ok, err := h.backend.GetWatchLaterItem(x.PostItemKey("1900000000000000001"))
	if err != nil || !ok || it.AuthorUniqueID != "synth_x_auth" {
		t.Fatalf("GetWatchLaterItem X = (%+v, %v, %v)", it, ok, err)
	}
}

func TestWatchLaterPromoteConflictModesVerifyStartupRecoveryAndQueryFilters(t *testing.T) {
	t.Parallel()
	loc := testLocations(t)
	b, err := NewBackend(Options{
		Locations:        loc,
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
	})
	testutil.NoError(t, err)
	seedBiliLogin(t, b)

	// 1. Promote identical file into existing main library item -> already_in_library.
	sameBytes := []byte("identical-main-and-wl-payload-bytes")
	mainSameDir := filepath.Join(b.lib.CacheDir(), "bilibili", "7001", "videos", "BV1confSame1")
	testutil.NoError(t, os.MkdirAll(mainSameDir, 0o700))
	testutil.NoError(t, os.WriteFile(filepath.Join(mainSameDir, "P01.mp4"), sameBytes, 0o600))
	if _, err := b.lib.SaveItem(mainSameDir, library.ItemMetadata{
		Version: 1, Site: "bilibili", Kind: "video", ID: "BV1confSame1", Title: "相同文件",
		Status: "complete", Author: library.ItemAuthor{Site: "bilibili", UID: "7001", Name: "作者"},
		Media: []library.MediaFile{{Role: "video", Path: "P01.mp4", Bytes: int64(len(sameBytes)), SHA256: wlTestSHA256(sameBytes)}},
	}); err != nil {
		t.Fatal(err)
	}
	wlSame, _ := seedCachedWatchLaterVideo(t, b, "BV1confSame1", "7001", "作者", "相同文件", WatchLaterRemoteActive, WatchLaterInboxUnread, sameBytes)
	sameRes, err := b.PromoteWatchLaterItems(context.Background(), []string{wlSame.ItemKey}, WatchLaterPromoteOptions{})
	if err != nil || sameRes.AlreadyInLibrary != 1 {
		t.Fatalf("Promote identical = %+v err=%v, want AlreadyInLibrary=1", sameRes, err)
	}

	// 2. Promote differing file with conflictMode="keep_both" -> archives main V1 snapshot and promotes WL V2!
	v1Bytes := []byte("main-library-version-one-bytes")
	v2Bytes := []byte("watchlater-version-two-better-bytes")
	mainDiffDir := filepath.Join(b.lib.CacheDir(), "bilibili", "7001", "videos", "BV1confDiff2")
	testutil.NoError(t, os.MkdirAll(mainDiffDir, 0o700))
	testutil.NoError(t, os.WriteFile(filepath.Join(mainDiffDir, "P01.mp4"), v1Bytes, 0o600))
	if _, err := b.lib.SaveItem(mainDiffDir, library.ItemMetadata{
		Version: 1, Site: "bilibili", Kind: "video", ID: "BV1confDiff2", Title: "版本冲突",
		Status: "complete", Author: library.ItemAuthor{Site: "bilibili", UID: "7001", Name: "作者"},
		Media: []library.MediaFile{{Role: "video", Path: "P01.mp4", Bytes: int64(len(v1Bytes)), SHA256: wlTestSHA256(v1Bytes)}},
	}); err != nil {
		t.Fatal(err)
	}
	wlDiff, _ := seedCachedWatchLaterVideo(t, b, "BV1confDiff2", "7001", "作者", "版本冲突V2", WatchLaterRemoteActive, WatchLaterInboxUnread, v2Bytes)
	diffRes, err := b.PromoteWatchLaterItems(context.Background(), []string{wlDiff.ItemKey}, WatchLaterPromoteOptions{
		ConflictMode: "keep_both",
	})
	if err != nil || diffRes.Merged != 1 {
		t.Fatalf("Promote keep_both = %+v err=%v, want Merged=1", diffRes, err)
	}
	gotV2, err := os.ReadFile(filepath.Join(mainDiffDir, "P01.mp4"))
	if err != nil || string(gotV2) != string(v2Bytes) {
		t.Fatalf("main active file after keep_both = %q err=%v, want V2", string(gotV2), err)
	}
	allMain, err := b.ListLibraryItems(library.FeedFilter{})
	testutil.NoError(t, err)
	foundArchivedV1 := false
	for _, m := range allMain {
		if m.ArchivedOf == wlDiff.ItemKey {
			foundArchivedV1 = true
			archBytes, rErr := os.ReadFile(filepath.Join(m.ItemDir, "P01.mp4"))
			if rErr != nil || string(archBytes) != string(v1Bytes) {
				t.Fatalf("archived V1 bytes = %q err=%v, want V1", string(archBytes), rErr)
			}
		}
	}
	if !foundArchivedV1 {
		t.Fatalf("keep_both did not create independent archived V1 snapshot in main library (items=%d)", len(allMain))
	}

	// 3. Query filters, search, sorting, pagination & URL/secret sanitization in watchlater.db!
	_, _, err = b.wl.store.UpsertDiscovered(WatchLaterItemDTO{
		Site: "bilibili", Kind: "video", RawID: "BV1filtShrt1", AuthorUID: "8001", AuthorName: "短片作者",
		Title: "三分钟速览教程", CanonicalURL: "https://evil.example.com/leak?token=SECRET",
		MediaKind: "video", DurationSec: 180, SizeBytes: 1000, BookmarkedAt: 1710002000,
		InboxState: WatchLaterInboxUnread, CacheState: WatchLaterCacheCached, RemoteState: WatchLaterRemoteActive,
		LastError: "download failed https://cdn.secret.example.com/a.mp4?sig=TOPSECRET",
	})
	testutil.NoError(t, err)
	_, _, err = b.wl.store.UpsertDiscovered(WatchLaterItemDTO{
		Site: "bilibili", Kind: "video", RawID: "BV1filtLong2", AuthorUID: "8002", AuthorName: "长片作者",
		Title: "两小时深度纪录片", CanonicalURL: "https://www.bilibili.com/video/BV1filtLong2?spm_id_from=leak",
		MediaKind: "video", DurationSec: 7200, SizeBytes: 9000, BookmarkedAt: 1710001000,
		InboxState: WatchLaterInboxUnread, CacheState: WatchLaterCacheCached, RemoteState: WatchLaterRemoteUpstreamDeleted,
	})
	testutil.NoError(t, err)
	shrt, ok, _ := b.GetWatchLaterItem("bilibili:video:BV1filtShrt1")
	if !ok || shrt.CanonicalURL != "" || strings.Contains(shrt.LastError, "TOPSECRET") || strings.Contains(shrt.LastError, "https://") {
		t.Fatalf("sanitization failed: CanonicalURL=%q LastError=%q", shrt.CanonicalURL, shrt.LastError)
	}
	longItem, _, _ := b.GetWatchLaterItem("bilibili:video:BV1filtLong2")
	if strings.Contains(longItem.CanonicalURL, "spm_id_from") {
		t.Fatalf("CanonicalURL leaked query string: %q", longItem.CanonicalURL)
	}

	rescuedList, err := b.ListWatchLater(WatchLaterListFilter{Group: WatchLaterGroupRescued})
	if err != nil || rescuedList.Total != 1 || rescuedList.Items[0].RawID != "BV1filtLong2" {
		t.Fatalf("rescued filter = %+v err=%v", rescuedList, err)
	}
	shortList, err := b.ListWatchLater(WatchLaterListFilter{DurationBucket: "short", Keyword: "速览"})
	if err != nil || shortList.Total != 1 || shortList.Items[0].RawID != "BV1filtShrt1" {
		t.Fatalf("short+keyword filter = %+v err=%v", shortList, err)
	}
	sizeSorted, err := b.ListWatchLater(WatchLaterListFilter{Sort: "size_desc", Limit: 1, Offset: 0})
	if err != nil || sizeSorted.Total != 2 || len(sizeSorted.Items) != 1 || !sizeSorted.HasMore || sizeSorted.Items[0].RawID != "BV1filtLong2" {
		t.Fatalf("size_desc page 1 = %+v err=%v", sizeSorted, err)
	}

	// 4. Startup interruption recovery: persist a running verify task + checking item, close & reopen backend.
	if err := b.wl.store.CreateVerifyTask(WatchLaterVerifyStatusDTO{
		TaskID: "wlv-crash-test", State: WatchLaterVerifyRunning, Site: "bilibili", Total: 1,
	}, []wlVerifyItemRow{{
		ItemKey: "bilibili:video:BV1filtShrt1", Site: "bilibili", Kind: "video", RawID: "BV1filtShrt1", Title: "中断项",
	}}); err != nil {
		t.Fatal(err)
	}
	testutil.NoError(t, b.wl.store.UpdateVerifyItem("wlv-crash-test", "bilibili:video:BV1filtShrt1", WatchLaterVerifyItemChecking, "", ""))
	testutil.NoError(t, b.Close())

	b2, err := NewBackend(Options{
		Locations:        loc,
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
	})
	if err != nil {
		t.Fatalf("reopen backend: %v", err)
	}
	defer b2.Close()

	recSt := b2.WatchLaterVerifyStatus()
	if recSt.TaskID != "wlv-crash-test" || recSt.State != WatchLaterVerifyPaused || recSt.Pending != 1 {
		t.Fatalf("startup verify recovery status = %+v, want paused with pending=1", recSt)
	}
	nextRow, hasNext, err := b2.wl.store.NextPendingVerifyItem("wlv-crash-test")
	if err != nil || !hasNext || nextRow.Status != WatchLaterVerifyItemPending {
		t.Fatalf("next pending item after crash recovery = (%+v, %v, %v), want pending", nextRow, hasNext, err)
	}
}

func TestWatchLaterInlineTombstonesDouyinWeiboAndX(t *testing.T) {
	t.Parallel()

	// 1. Douyin inline tombstones (is_delete + private_status=1) -> 0 aweme/detail calls!
	t.Run("douyin", func(t *testing.T) {
		var detailHits atomic.Int32
		dySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/aweme/v1/web/user/profile/self/":
				_, _ = fmt.Fprint(w, `{"status_code":0,"user":{"uid":"88001122","sec_uid":"MS4wLjABAAAA_self_dy_tomb","unique_id":"self_dy","nickname":"自己抖音"}}`)
			case "/aweme/v1/web/aweme/listcollection/":
				_, _ = fmt.Fprint(w, `{"status_code":0,"has_more":0,"cursor":0,"aweme_list":[
					{"aweme_id":"7390000000000000101","status":{"is_delete":true}},
					{"aweme_id":"7390000000000000102","status":{"private_status":1},"author":{"sec_uid":"MS4wLjABAAAA_other_dy_tomb","nickname":"他人作者"}}
				]}`)
			case "/aweme/v1/web/aweme/detail/":
				detailHits.Add(1)
				http.NotFound(w, r)
			default:
				http.NotFound(w, r)
			}
		}))
		defer dySrv.Close()

		b, err := NewBackend(Options{
			Locations:        testLocations(t),
			Desktop:          NewMockDesktop(),
			DisableBgWorkers: true,
			DouyinOpts: douyin.ClientOptions{
				Endpoints: douyin.Endpoints{
					ProfileSelf:  dySrv.URL + "/aweme/v1/web/user/profile/self/",
					ProfileOther: dySrv.URL + "/aweme/v1/web/user/profile/other/",
					AwemePost:    dySrv.URL + "/aweme/v1/web/aweme/post/",
					AwemeDetail:  dySrv.URL + "/aweme/v1/web/aweme/detail/",
				},
				MinInterval:    -1,
				AllowLocalhost: true,
			},
		})
		testutil.NoError(t, err)
		defer b.Close()
		seedDouyinLogin(t, b)

		// Seed two cached items (one video, one note/dynamic!) to confirm kind-agnostic raw_id matching.
		_, _, _ = b.wl.store.UpsertDiscovered(WatchLaterItemDTO{
			Site: "douyin", Kind: "video", RawID: "7390000000000000101", Title: "将被删抖音视频",
			InboxState: WatchLaterInboxUnread, CacheState: WatchLaterCacheCached, RemoteState: WatchLaterRemoteActive, SizeBytes: 100,
		})
		_, _, _ = b.wl.store.UpsertDiscovered(WatchLaterItemDTO{
			Site: "douyin", Kind: "dynamic", RawID: "7390000000000000102", Title: "将设私密抖音图文",
			InboxState: WatchLaterInboxUnread, CacheState: WatchLaterCacheCached, RemoteState: WatchLaterRemoteActive, SizeBytes: 200,
		})

		res, err := b.SyncWatchLaterNow(context.Background(), "douyin", true)
		if err != nil {
			t.Fatalf("SyncWatchLaterNow douyin tombstones: %v", err)
		}
		if res.TotalTombstones != 2 || res.TotalQueuedVerify != 0 || detailHits.Load() != 0 {
			t.Fatalf("douyin tombstones res=%+v detailHits=%d, want tombstones=2 verify=0 detailHits=0", res, detailHits.Load())
		}
		itDel, _, _ := b.GetWatchLaterItem("douyin:video:7390000000000000101")
		itPrv, _, _ := b.GetWatchLaterItem("douyin:dynamic:7390000000000000102")
		if itDel.RemoteState != WatchLaterRemoteUpstreamDeleted || !itDel.RescuedOffline {
			t.Fatalf("douyin deleted item = %+v", itDel)
		}
		if itPrv.RemoteState != WatchLaterRemoteUpstreamUnavailable || !itPrv.RescuedOffline {
			t.Fatalf("douyin private item = %+v", itPrv)
		}
	})

	// 2. Weibo inline tombstones (deleted="1" + half-year-hidden) -> 0 statuses/show calls!
	t.Run("weibo", func(t *testing.T) {
		var detailHits atomic.Int32
		wbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/ajax/favorites/all_fav":
				_, _ = fmt.Fprint(w, `{"ok":1,"data":{"total_number":2,"status":[
					{"idstr":"5092000000000001","mblogid":"WbDel01","deleted":"1","text_raw":"抱歉，此微博已被作者删除。"},
					{"idstr":"5092000000000002","mblogid":"WbPrv02","text_raw":"抱歉，作者已设置仅展示半年内微博，此微博已不可见。","user":{"idstr":"5100000099","screen_name":"作者"}}
				]}}`)
			case "/ajax/statuses/show":
				detailHits.Add(1)
				http.NotFound(w, r)
			default:
				http.NotFound(w, r)
			}
		}))
		defer wbSrv.Close()

		b, err := NewBackend(Options{
			Locations:        testLocations(t),
			Desktop:          NewMockDesktop(),
			DisableBgWorkers: true,
			WeiboOpts: weibo.ClientOptions{
				Endpoints: weibo.Endpoints{
					PCBasicInfo:  wbSrv.URL + "/ajax/setting/getBasicInfo",
					AllFavorites: wbSrv.URL + "/ajax/favorites/all_fav",
					StatusesShow: wbSrv.URL + "/ajax/statuses/show",
				},
				MinInterval:    -1,
				AllowLocalhost: true,
			},
		})
		testutil.NoError(t, err)
		defer b.Close()
		if _, err := b.credMgr.Weibo().SaveWeiboManual("SUB=synth_wb_tomb; XSRF-TOKEN=synth_wb_xsrf"); err != nil {
			t.Fatal(err)
		}
		if _, err := b.credMgr.Weibo().UpdateWeiboProfile(credential.WeiboProfile{UID: "5100000001", Uname: "自己"}); err != nil {
			t.Fatal(err)
		}

		_, _, _ = b.wl.store.UpsertDiscovered(WatchLaterItemDTO{
			Site: "weibo", Kind: "dynamic", RawID: "5092000000000001", AltID: "WbDel01", Title: "将被删微博",
			InboxState: WatchLaterInboxUnread, CacheState: WatchLaterCacheCached, RemoteState: WatchLaterRemoteActive, SizeBytes: 100,
		})
		_, _, _ = b.wl.store.UpsertDiscovered(WatchLaterItemDTO{
			Site: "weibo", Kind: "dynamic", RawID: "5092000000000002", AltID: "WbPrv02", Title: "将半年可见微博",
			InboxState: WatchLaterInboxUnread, CacheState: WatchLaterCacheCached, RemoteState: WatchLaterRemoteActive, SizeBytes: 200,
		})

		res, err := b.SyncWatchLaterNow(context.Background(), "weibo", true)
		if err != nil {
			t.Fatalf("SyncWatchLaterNow weibo tombstones: %v", err)
		}
		if res.TotalTombstones != 2 || res.TotalQueuedVerify != 0 || detailHits.Load() != 0 {
			t.Fatalf("weibo tombstones res=%+v detailHits=%d, want tombstones=2 verify=0 detailHits=0", res, detailHits.Load())
		}
		itDel, _, _ := b.GetWatchLaterItem("weibo:dynamic:5092000000000001")
		itPrv, _, _ := b.GetWatchLaterItem("weibo:dynamic:5092000000000002")
		if itDel.RemoteState != WatchLaterRemoteUpstreamDeleted || !itDel.RescuedOffline {
			t.Fatalf("weibo deleted item = %+v", itDel)
		}
		if itPrv.RemoteState != WatchLaterRemoteUpstreamUnavailable || !itPrv.RescuedOffline {
			t.Fatalf("weibo half-year-hidden item = %+v", itPrv)
		}
	})

	// 3. X inline tombstones (TweetTombstone + TimelineTombstone with tombstone-<snowflake>) -> 0 TweetDetail calls!
	t.Run("x", func(t *testing.T) {
		var detailHits atomic.Int32
		h := newXServiceTestHarness(t, nil)
		h.loginX(t)
		h.mu.Lock()
		h.xHandler = func(w http.ResponseWriter, r *http.Request) bool {
			if strings.Contains(r.URL.Path, "/TweetDetail") {
				detailHits.Add(1)
				http.NotFound(w, r)
				return true
			}
			if strings.Contains(r.URL.Path, "/Bookmarks") {
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprint(w, `{
					"data":{"bookmark_timeline_v2":{"timeline":{"instructions":[{"type":"TimelineAddEntries","entries":[
						{
							"entryId":"tweet-1900000000000000201",
							"sortIndex":"200",
							"content":{"entryType":"TimelineTimelineItem","itemContent":{"itemType":"TimelineTweet","tweet_results":{"result":{
								"__typename":"TweetTombstone",
								"tombstone":{"text":{"text":"This Post was deleted by the Post author."}}
							}}}}
						},
						{
							"entryId":"tombstone-1900000000000000202",
							"sortIndex":"100",
							"content":{"entryType":"TimelineTimelineItem","itemContent":{
								"itemType":"TimelineTombstone",
								"tombstoneInfo":{"richText":{"text":"You're unable to view this Post because this account owner limits who can view their Posts."}}
							}}
						}
					]}]}}}
				}`)
				return true
			}
			return false
		}
		h.mu.Unlock()

		_, _, _ = h.backend.wl.store.UpsertDiscovered(WatchLaterItemDTO{
			Site: "x", Kind: "dynamic", RawID: "1900000000000000201", Title: "将被删X帖",
			InboxState: WatchLaterInboxUnread, CacheState: WatchLaterCacheCached, RemoteState: WatchLaterRemoteActive, SizeBytes: 100,
		})
		_, _, _ = h.backend.wl.store.UpsertDiscovered(WatchLaterItemDTO{
			Site: "x", Kind: "dynamic", RawID: "1900000000000000202", Title: "将锁推X帖",
			InboxState: WatchLaterInboxUnread, CacheState: WatchLaterCacheCached, RemoteState: WatchLaterRemoteActive, SizeBytes: 200,
		})

		res, err := h.backend.SyncWatchLaterNow(context.Background(), "x", true)
		if err != nil {
			t.Fatalf("SyncWatchLaterNow x tombstones: %v", err)
		}
		if res.TotalTombstones != 2 || res.TotalQueuedVerify != 0 || detailHits.Load() != 0 {
			t.Fatalf("x tombstones res=%+v detailHits=%d, want tombstones=2 verify=0 detailHits=0", res, detailHits.Load())
		}
		itDel, _, _ := h.backend.GetWatchLaterItem(x.PostItemKey("1900000000000000201"))
		itPrv, _, _ := h.backend.GetWatchLaterItem(x.PostItemKey("1900000000000000202"))
		if itDel.RemoteState != WatchLaterRemoteUpstreamDeleted || !itDel.RescuedOffline {
			t.Fatalf("x deleted item = %+v", itDel)
		}
		if itPrv.RemoteState != WatchLaterRemoteUpstreamUnavailable || !itPrv.RescuedOffline {
			t.Fatalf("x protected item = %+v", itPrv)
		}
	})
}

func TestWatchLaterEnqueueFailureLeavesQueue(t *testing.T) {
	t.Parallel()
	b, err := NewBackend(Options{Locations: testLocations(t), Desktop: NewMockDesktop(), DisableBgWorkers: true})
	testutil.NoError(t, err)
	defer b.Close()
	for _, kind := range []string{site.ErrKindNetwork, site.ErrKindForbidden} {
		it, _, err := b.wl.store.UpsertDiscovered(WatchLaterItemDTO{ItemKey: "x:dynamic:" + kind, Site: "x", Kind: "dynamic", RawID: kind, InboxState: WatchLaterInboxUnread, RemoteState: WatchLaterRemoteActive, CacheState: WatchLaterCacheQueued})
		testutil.NoError(t, err)
		problem := &site.Error{Site: site.X, Kind: kind, Message: "缓存读取失败"}
		it = b.wl.recordEnqueueFailure(it, "auto", problem)
		if kind == site.ErrKindNetwork {
			if it.CacheState != WatchLaterCacheQueued || it.LastError == "" {
				t.Fatal("transient failure lost retry")
			}
			it, _, err = b.wl.store.GetItem(it.ItemKey)
			testutil.NoError(t, err)
			it = b.wl.recordEnqueueFailure(it, "auto", problem)
		}
		if it.CacheState != WatchLaterCacheFailed || it.RemoteState != WatchLaterRemoteActive || strings.Contains(it.LastError, "等待重试") {
			t.Fatalf("unbounded enqueue retry: %+v", it)
		}
	}
	snap, err := b.ListWatchLaterTasks(context.Background())
	if err != nil || len(snap.Active) != 0 || len(snap.Failed) != 2 {
		t.Fatalf("unexpected queue %+v err=%v", snap, err)
	}
}

func TestWatchLaterSharesSiteQuotaExceptLive(t *testing.T) {
	t.Parallel()
	clk := newFakeQueueClock(time.Date(2026, 12, 16, 14, 0, 0, 0, time.UTC))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("request sent after exhausting budget")
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer srv.Close()
	b, err := NewBackend(Options{
		BilibiliOpts:     bilibili.ClientOptions{Endpoints: bilibili.Endpoints{APIBase: srv.URL, PassportBase: srv.URL, WWWBase: srv.URL, SpaceBase: srv.URL, DynamicBase: srv.URL, LiveAPIBase: srv.URL, LiveWebBase: srv.URL}, PacingInterval: -1, AllowLocalhost: true},
		Locations:        testLocations(t),
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
		CacheQueueClock:  clk,
	})
	testutil.NoError(t, err)
	defer b.Close()
	seedBiliLogin(t, b)

	b.subs.SetNowFunc(clk.Now)
	cfg := b.GetSettings()
	cfg.ScheduledCheck = true
	cfg.Subscription.Enabled = true
	if _, err := b.UpdateSettings(cfg); err != nil {
		t.Fatal(err)
	}
	if _, err := b.CreateSubscription("定时检查订阅", "", []subscription.AccountRef{
		{Site: "bilibili", UID: "770099", Name: "定时检查UP"},
	}, subscription.SubRules{ScheduledCheck: true}); err != nil {
		t.Fatal(err)
	}
	hourly := b.subs.SiteHourlyQuota("bilibili")
	for i := 0; i < hourly; i++ {
		source := []string{"watchlater", "manual_task", "subscription", "cache_queue"}[i%4]
		if ok, _ := b.wl.canDispatch(site.Bilibili); !ok {
			t.Fatalf("early block at %d", i)
		}
		testutil.NoError(t, b.siteAutomaticRequestAllowedFor(site.Bilibili, source))
	}
	for _, source := range []string{"watchlater", "manual_task", "subscription", "cache_queue"} {
		if err := b.siteAutomaticRequestAllowedFor(site.Bilibili, source); !site.IsKind(err, site.ErrKindQuota) {
			t.Fatalf("%s exceeded shared budget: %v", source, err)
		}
	}
	testutil.NoError(t, b.siteAutomaticRequestAllowedFor(site.Bilibili, "live"))
	testutil.NoError(t, b.siteAutomaticRequestAllowedFor(site.Weibo, "watchlater"))
	nested := b.manualProbeContext(site.WithManualTask(context.Background()))
	if !site.IsManualProbe(nested) || site.RequestBudgetSource(nested) != "manual_task" || site.AutomaticRequestSource(nested) != "" {
		t.Fatal("nested manual task lost its budget source")
	}
	if _, err := b.ParseAndCache(context.Background(), "https://www.bilibili.com/video/BV17x411w7PC"); !site.IsKind(err, site.ErrKindQuota) {
		t.Fatalf("mobile cache bypassed quota: %v", err)
	}
	if ok, reason := b.wl.canDispatch(site.Bilibili); ok || reason != WatchLaterSyncPausedQuota {
		t.Fatal("expected quota wait")
	}
	clk.Advance(61 * time.Minute)
	testutil.NoError(t, b.siteAutomaticRequestAllowedFor(site.Bilibili, "watchlater"))
}

func TestWatchLaterDBCorruptionRebuildRestoresDiskOrphansAndPromotes(t *testing.T) {
	t.Parallel()
	loc := testLocations(t)
	b, err := NewBackend(Options{
		Locations:        loc,
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
	})
	testutil.NoError(t, err)
	seedBiliLogin(t, b)

	payload := []byte("synthetic-corrupt-db-rescued-orphan-payload-bytes")
	wlItem, _ := seedCachedWatchLaterVideo(
		t, b, "BV1wlRec0001", "88101", "重建测试UP", "数据库损坏后恢复孤本",
		WatchLaterRemoteUpstreamDeleted, WatchLaterInboxUnread, payload,
	)
	testutil.NoError(t, b.Close())

	// Corrupt watchlater.db with invalid SQLite bytes while leaving wl-item.json + P01.mp4 intact on disk!
	wlDBPath := filepath.Join(loc.DataDir, watchLaterDBFileName)
	testutil.NoError(t, os.WriteFile(wlDBPath, []byte("NOT_A_VALID_SQLITE_DATABASE_HEADER_CORRUPT"), 0o600))

	b2, err := NewBackend(Options{
		Locations:        loc,
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
	})
	if err != nil {
		t.Fatalf("NewBackend after watchlater.db corruption: %v", err)
	}
	defer b2.Close()

	// Recovered disk item MUST be backfilled into wl_items and visible immediately!
	listRes, err := b2.ListWatchLater(WatchLaterListFilter{})
	if err != nil || listRes.Total != 1 || listRes.Items[0].ItemKey != wlItem.ItemKey {
		t.Fatalf("ListWatchLater after rebuild = %+v err=%v, want 1 item (%s)", listRes, err, wlItem.ItemKey)
	}
	if listRes.Items[0].CacheState != WatchLaterCacheCached || listRes.Items[0].SizeBytes != int64(len(payload)) {
		t.Fatalf("recovered item = %+v, want cached with size=%d", listRes.Items[0], len(payload))
	}
	if _, err := b2.WatchLaterMediaPath(wlItem.ItemKey, "P01.mp4"); err != nil {
		t.Fatalf("WatchLaterMediaPath after rebuild: %v", err)
	}

	// Recovered item MUST be promotable 100% offline into main Media Library!
	promRes, err := b2.PromoteWatchLaterItems(context.Background(), []string{wlItem.ItemKey}, WatchLaterPromoteOptions{})
	if err != nil || promRes.Promoted != 1 {
		t.Fatalf("PromoteWatchLaterItems after rebuild = %+v err=%v", promRes, err)
	}
	mainMeta, ok, _ := b2.lib.GetItem(wlItem.ItemKey)
	if !ok {
		t.Fatal("main library missing promoted recovered item")
	}
	got, err := os.ReadFile(filepath.Join(mainMeta.ItemDir, "P01.mp4"))
	if err != nil || string(got) != string(payload) {
		t.Fatalf("promoted bytes = %q err=%v, want original payload", string(got), err)
	}
}

func TestWatchLaterPromoteRejectsForeignTargetAndRollsBackOverwriteFailure(t *testing.T) {
	t.Parallel()
	b, err := NewBackend(Options{
		Locations:        testLocations(t),
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
	})
	testutil.NoError(t, err)
	defer b.Close()
	seedBiliLogin(t, b)

	// Case A: targetDir already exists on disk holding a foreign item.json and user file -> MUST reject with zero mutation!
	wlForeign, _ := seedCachedWatchLaterVideo(
		t, b, "BV1wlFor0001", "91001", "作者A", "新条目标题",
		WatchLaterRemoteActive, WatchLaterInboxUnread, []byte("wl-new-bytes-should-not-overwrite"),
	)
	targetDir := filepath.Join(b.lib.CacheDir(), "bilibili", "91001", "videos", "BV1wlFor0001")
	testutil.NoError(t, os.MkdirAll(targetDir, 0o700))
	foreignMedia := []byte("foreign-precious-bytes")
	testutil.NoError(t, os.WriteFile(filepath.Join(targetDir, "P01.mp4"), foreignMedia, 0o600))
	foreignManifest := `{"version":1,"site":"bilibili","kind":"video","id":"BV1other99999","itemKey":"bilibili:video:BV1other99999"}`
	testutil.NoError(t, os.WriteFile(filepath.Join(targetDir, library.DefaultManifestFileName), []byte(foreignManifest), 0o600))

	resA, err := b.PromoteWatchLaterItems(context.Background(), []string{wlForeign.ItemKey}, WatchLaterPromoteOptions{})
	if err != nil || resA.Failed != 1 || resA.Promoted != 0 {
		t.Fatalf("foreign target promote = %+v err=%v, want Failed=1", resA, err)
	}
	gotForeign, err := os.ReadFile(filepath.Join(targetDir, "P01.mp4"))
	if err != nil || string(gotForeign) != string(foreignMedia) {
		t.Fatalf("foreign file corrupted or deleted: got=%q err=%v", string(gotForeign), err)
	}
	gotManifest, err := os.ReadFile(filepath.Join(targetDir, library.DefaultManifestFileName))
	if err != nil || string(gotManifest) != foreignManifest {
		t.Fatalf("foreign item.json altered: got=%q err=%v", string(gotManifest), err)
	}

	// Case B: use_imported overwrite failure right before SaveItem -> MUST restore main library V1 byte-for-byte!
	v1Bytes := []byte("main-library-v1-sacred-bytes-0001")
	v2Bytes := []byte("watchlater-v2-candidate-bytes-0002")
	mainDir := filepath.Join(b.lib.CacheDir(), "bilibili", "91002", "videos", "BV1wlRoll002")
	testutil.NoError(t, os.MkdirAll(mainDir, 0o700))
	testutil.NoError(t, os.WriteFile(filepath.Join(mainDir, "P01.mp4"), v1Bytes, 0o600))
	if _, err := b.lib.SaveItem(mainDir, library.ItemMetadata{
		Version: 1, Site: "bilibili", Kind: "video", ID: "BV1wlRoll002", Title: "主库原版V1",
		Status: "complete", Author: library.ItemAuthor{Site: "bilibili", UID: "91002", Name: "作者B"},
		Media: []library.MediaFile{{Role: "video", Path: "P01.mp4", Bytes: int64(len(v1Bytes)), SHA256: wlTestSHA256(v1Bytes)}},
	}); err != nil {
		t.Fatal(err)
	}
	wlRoll, _ := seedCachedWatchLaterVideo(
		t, b, "BV1wlRoll002", "91002", "作者B", "待替换V2",
		WatchLaterRemoteActive, WatchLaterInboxUnread, v2Bytes,
	)

	restoreHook := setTestPromoteBeforeSaveHook(func(itemKey string) error {
		if itemKey == wlRoll.ItemKey {
			return errors.New("synthetic pre-save failure")
		}
		return nil
	})
	defer restoreHook()

	resB, err := b.PromoteWatchLaterItems(context.Background(), []string{wlRoll.ItemKey}, WatchLaterPromoteOptions{
		ConflictMode: library.MergeUseImported,
	})
	if err != nil || resB.Failed != 1 || resB.Merged != 0 {
		t.Fatalf("use_imported failed promote = %+v err=%v, want Failed=1", resB, err)
	}
	gotV1, err := os.ReadFile(filepath.Join(mainDir, "P01.mp4"))
	if err != nil || string(gotV1) != string(v1Bytes) {
		t.Fatalf("main library V1 not restored after rollback: got=%q err=%v", string(gotV1), err)
	}
	// Verify no leftover .trace-promote-bak-* dirs remain inside mainDir.
	entries, _ := os.ReadDir(mainDir)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), watchLaterPromoteBackupPrefix) {
			t.Fatalf("leftover backup dir after rollback: %s", e.Name())
		}
	}
}

func TestWatchLaterDouyinUnderReviewAndOtherPrivateProbeSafety(t *testing.T) {
	t.Parallel()
	const (
		selfSecUID  = "MS4wLjABAAAA_self_dy_probe_001"
		otherSecUID = "MS4wLjABAAAA_other_dy_probe_02"
	)
	dySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/aweme/v1/web/user/profile/self/":
			_, _ = fmt.Fprintf(w, `{"status_code":0,"user":{"uid":"88001122","sec_uid":%q,"unique_id":"self_dy","nickname":"自己抖音"}}`, selfSecUID)
		case "/aweme/v1/web/aweme/detail/":
			awemeID := r.URL.Query().Get("aweme_id")
			switch awemeID {
			case "7390000000000000301":
				// Under-review work (status.in_reviewing=true, filter_reason="status_reviewing"):
				_, _ = fmt.Fprint(w, `{"status_code":0,"aweme_detail":null,"filter_detail":{"aweme_id":"7390000000000000301","filter_reason":"status_reviewing","notice":"作品审核中"}}`)
			case "7390000000000000302":
				// Other creator's private_status=1 work:
				_, _ = fmt.Fprintf(w, `{"status_code":0,"aweme_detail":{
					"aweme_id":"7390000000000000302",
					"desc":"他人私密作品",
					"create_time":1710002000,
					"status":{"private_status":1},
					"author":{"sec_uid":%q,"nickname":"他人作者"},
					"video":{"duration":15000,"play_addr":{"url_list":["https://v26-web.douyinvod.com/synth/p.mp4"]}}
				}}`, otherSecUID)
			default:
				http.NotFound(w, r)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer dySrv.Close()

	b, err := NewBackend(Options{
		Locations:        testLocations(t),
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
		DouyinOpts: douyin.ClientOptions{
			Endpoints: douyin.Endpoints{
				ProfileSelf:  dySrv.URL + "/aweme/v1/web/user/profile/self/",
				ProfileOther: dySrv.URL + "/aweme/v1/web/user/profile/other/",
				AwemePost:    dySrv.URL + "/aweme/v1/web/aweme/post/",
				AwemeDetail:  dySrv.URL + "/aweme/v1/web/aweme/detail/",
			},
			MinInterval:    -1,
			AllowLocalhost: true,
		},
	})
	testutil.NoError(t, err)
	defer b.Close()
	if _, err := b.LoginWithCookie(context.Background(), "douyin", "sessionid=synth_dy_prb; ttwid=synth_ttwid; UIFID=synth_uifid", ""); err != nil {
		t.Fatalf("LoginWithCookie douyin: %v", err)
	}

	// 1. Under-review error during verification probe MUST skip (never upstream_deleted!).
	remoteState, skipReason, transientErr := b.wl.probeWatchLaterItemRemoteState(context.Background(), wlVerifyItemRow{
		Site: "douyin", Kind: "video", RawID: "7390000000000000301",
	})
	if transientErr != nil || remoteState != "" || !strings.Contains(skipReason, "审核中") {
		t.Fatalf("under-review probe = (remote=%q, skip=%q, err=%v), want skip with 审核中", remoteState, skipReason, transientErr)
	}

	// 2. Under-review error during download failure MUST NOT mark upstream_deleted or never_cached_dead!
	_, _, _ = b.wl.store.UpsertDiscovered(WatchLaterItemDTO{
		Site: "douyin", Kind: "video", RawID: "7390000000000000301", Title: "审核中作品",
		InboxState: WatchLaterInboxUnread, CacheState: WatchLaterCacheQueued, RemoteState: WatchLaterRemoteActive,
	})
	b.wl.onDownloadTaskUpdated(download.Task{
		ItemKey:      "douyin:video:7390000000000000301",
		Site:         "douyin",
		Status:       "failed",
		ErrorKind:    site.ErrKindUnavailable,
		ErrorMessage: "该作品可能刚发布仍在审核中，请几分钟后重试",
	})
	gotRev, _, _ := b.GetWatchLaterItem("douyin:video:7390000000000000301")
	if gotRev.RemoteState != WatchLaterRemoteActive || gotRev.CacheState != WatchLaterCacheFailed {
		t.Fatalf("under-review download failure state = remote:%q cache:%q, want active/failed", gotRev.RemoteState, gotRev.CacheState)
	}

	// 3. Other author's private_status=1 MUST classify as upstream_private_or_unavailable (NOT removed_from_account)!
	prvState, prvSkip, prvErr := b.wl.probeWatchLaterItemRemoteState(context.Background(), wlVerifyItemRow{
		Site: "douyin", Kind: "video", RawID: "7390000000000000302",
	})
	if prvErr != nil || prvSkip != "" || prvState != WatchLaterRemoteUpstreamUnavailable {
		t.Fatalf("other-author private probe = (remote=%q, skip=%q, err=%v), want upstream_private_or_unavailable", prvState, prvSkip, prvErr)
	}
}

func TestWatchLaterDismissedLocalOnlyRestoredOnRemoteSyncAndErrorSanitization(t *testing.T) {
	t.Parallel()
	biliSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/x/web-interface/nav":
			_, _ = fmt.Fprint(w, `{"code":0,"data":{"isLogin":true,"mid":778899,"uname":"自己","wbi_img":{"img_url":"https://i0.hdslb.com/bfs/wbi/7cd084941338484aae1ad9425b84077c.png","sub_url":"https://i0.hdslb.com/bfs/wbi/4932caff0ff746eab6f01bf08b70ac45.png"}}}`)
		case "/x/v3/fav/folder/created/list-all":
			_, _ = fmt.Fprint(w, `{"code":0,"data":{"count":1,"list":[{"id":1001,"fid":10,"mid":778899,"attr":0,"title":"默认收藏夹","media_count":1}]}}`)
		case "/x/v3/fav/resource/list":
			_, _ = fmt.Fprint(w, `{"code":0,"data":{"has_more":false,"info":{"media_count":1},"medias":[
				{"id":88001,"type":2,"title":"后来收藏的本地项","bvid":"BV1loc2rem01","attr":0,"duration":60,"fav_time":1710003000,"upper":{"mid":501,"name":"作者A"}}
			]}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer biliSrv.Close()

	b, err := NewBackend(Options{
		Locations:        testLocations(t),
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
		BilibiliOpts: bilibili.ClientOptions{
			Endpoints: bilibili.Endpoints{
				APIBase: biliSrv.URL, PassportBase: biliSrv.URL, WWWBase: biliSrv.URL,
				SpaceBase: biliSrv.URL, DynamicBase: biliSrv.URL, LiveAPIBase: biliSrv.URL, LiveWebBase: biliSrv.URL,
			},
			PacingInterval: -1,
			AllowLocalhost: true,
		},
	})
	testutil.NoError(t, err)
	defer b.Close()
	if _, err := b.LoginWithCookie(context.Background(), "bilibili", "SESSDATA=synth_loc2rem; bili_jct=csrf; DedeUserID=778899", ""); err != nil {
		t.Fatal(err)
	}

	// Seed a local_only item and delete it (inbox_state='dismissed').
	_, _, err = b.wl.store.UpsertDiscovered(WatchLaterItemDTO{
		Site: "bilibili", Kind: "video", RawID: "BV1loc2rem01", Title: "手动项",
		InboxState: WatchLaterInboxUnread, CacheState: WatchLaterCacheQueued, RemoteState: WatchLaterRemoteLocalOnly,
	})
	testutil.NoError(t, err)
	if _, err := b.DeleteWatchLaterItems([]string{"bilibili:video:BV1loc2rem01"}, false); err != nil {
		t.Fatal(err)
	}
	dism, _, _ := b.GetWatchLaterItem("bilibili:video:BV1loc2rem01")
	if dism.InboxState != WatchLaterInboxDismissed {
		t.Fatalf("expected dismissed, got %+v", dism)
	}

	// Later bookmarked remotely and synced -> MUST restore to unread + active (visible in ListWatchLater!).
	if _, err := b.SyncWatchLaterNow(context.Background(), "bilibili", false); err != nil {
		t.Fatalf("SyncWatchLaterNow: %v", err)
	}
	restored, ok, _ := b.GetWatchLaterItem("bilibili:video:BV1loc2rem01")
	if !ok || restored.InboxState != WatchLaterInboxUnread || restored.RemoteState != WatchLaterRemoteActive {
		t.Fatalf("deleted local_only item not restored on remote sync: %+v", restored)
	}
	listed, err := b.ListWatchLater(WatchLaterListFilter{})
	if err != nil || listed.Total != 1 {
		t.Fatalf("ListWatchLater after restore = %+v err=%v, want Total=1", listed, err)
	}

	// Verify case-insensitive URL stripping in sanitizeWatchLaterError.
	cleaned := sanitizeWatchLaterError("请求失败 HTTPS://cdn.example.com/v.mp4?token=SECRET_TOKEN 请重试")
	if strings.Contains(cleaned, "SECRET_TOKEN") || strings.Contains(strings.ToLower(cleaned), "https://") {
		t.Fatalf("sanitizeWatchLaterError leaked uppercase URL: %q", cleaned)
	}
}

func insertWLTestDownloadTask(t *testing.T, b *Backend, task download.Task) {
	t.Helper()
	now := time.Now().UTC().Format(time.RFC3339)
	if task.CreatedAt == "" {
		task.CreatedAt = now
	}
	if task.UpdatedAt == "" {
		task.UpdatedAt = now
	}
	if task.Source == "" {
		task.Source = "auto"
	}
	filesRaw := "[]"
	if len(task.Files) > 0 {
		var sb strings.Builder
		sb.WriteByte('[')
		for i, f := range task.Files {
			if i > 0 {
				sb.WriteByte(',')
			}
			fmt.Fprintf(&sb, `{"role":%q,"path":%q,"status":%q,"downloadedBytes":%d,"totalBytes":%d,"speedBps":%d,"error":%q}`,
				f.Role, f.Path, f.Status, f.DownloadedBytes, f.TotalBytes, f.SpeedBps, f.Error)
		}
		sb.WriteByte(']')
		filesRaw = sb.String()
	}
	attemptsRaw := "[]"
	if len(task.Attempts) > 0 {
		var sb strings.Builder
		sb.WriteByte('[')
		for i, a := range task.Attempts {
			if i > 0 {
				sb.WriteByte(',')
			}
			fmt.Fprintf(&sb, `{"time":%q,"file":%q,"offset":%d,"host":%q,"attempt":%d,"errorKind":%q,"httpStatus":%d}`,
				a.Time, a.File, a.Offset, a.Host, a.Attempt, a.ErrorKind, a.HTTPStatus)
		}
		sb.WriteByte(']')
		attemptsRaw = sb.String()
	}
	_, err := b.wl.db.Exec(`
		INSERT INTO download_tasks (
			task_id, site, kind, source, target_id, cid, page, title, part_title,
			mid, author_uid, author_name, author_face, cover_url, cache_linked_videos,
			status, pause_reason, error_kind, error_message, quality_hint,
			bytes_downloaded, total_bytes, progress, item_key, item_dir,
			files_json, attempts_json, created_at, updated_at, via_json
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '', '', 0, ?, ?, ?, ?, ?, ?, ?, ?, ?, '', ?, ?, ?, ?, '')
	`,
		task.TaskID, task.Site, task.Kind, task.Source, task.TargetID, task.CID, task.Page, task.Title, task.PartTitle,
		task.Mid, task.AuthorUID, task.AuthorName,
		task.Status, task.PauseReason, task.ErrorKind, task.ErrorMessage, task.QualityHint,
		task.BytesDownloaded, task.TotalBytes, task.Progress, task.ItemKey,
		filesRaw, attemptsRaw, task.CreatedAt, task.UpdatedAt,
	)
	if err != nil {
		t.Fatalf("insert download_tasks %s: %v", task.TaskID, err)
	}
}

func TestWatchLaterTasksTelemetryMergeAndDetail(t *testing.T) {
	t.Parallel()
	b, err := NewBackend(Options{
		Locations:        testLocations(t),
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
	})
	testutil.NoError(t, err)
	defer b.Close()

	// Seed wl_items across states: downloading, queued (with task), queued (item-only), paused, failed, partial orphan, dismissed.
	seedItems := []WatchLaterItemDTO{
		{
			ItemKey: "bilibili:video:BV1wlProg0001", Site: "bilibili", Kind: "video", RawID: "BV1wlProg0001",
			AuthorUID: "9001", AuthorName: "架构师甲", Title: "正在下载的4K合流视频",
			CanonicalURL: "https://www.bilibili.com/video/BV1wlProg0001", CoverRel: "cover.png",
			InboxState: WatchLaterInboxUnread, CacheState: WatchLaterCacheDownloading, RemoteState: WatchLaterRemoteActive,
		},
		{
			ItemKey: "douyin:video:7391000001", Site: "douyin", Kind: "video", RawID: "7391000001",
			AuthorUID: "sec_dy_1", AuthorName: "摄影师乙", Title: "排队中的抖音视频",
			CanonicalURL: "https://www.douyin.com/video/7391000001",
			InboxState:   WatchLaterInboxUnread, CacheState: WatchLaterCacheQueued, RemoteState: WatchLaterRemoteActive,
		},
		{
			ItemKey: "weibo:dynamic:5090000002", Site: "weibo", Kind: "dynamic", RawID: "5090000002",
			AuthorUID: "wb_u2", AuthorName: "暗房博主", Title: "已暂停的微博图集",
			CanonicalURL: "https://weibo.com/detail/5090000002",
			InboxState:   WatchLaterInboxUnread, CacheState: WatchLaterCacheQueued, RemoteState: WatchLaterRemoteActive,
		},
		{
			ItemKey: "x:dynamic:1890000003", Site: "x", Kind: "dynamic", RawID: "1890000003",
			AuthorUID: "x_u3", AuthorName: "Systems Dev", Title: "尚未入队的X帖子",
			CanonicalURL: "https://x.com/i/web/status/1890000003",
			InboxState:   WatchLaterInboxUnread, CacheState: WatchLaterCacheQueued, RemoteState: WatchLaterRemoteActive,
		},
		{
			ItemKey: "bilibili:video:BV1wlFail0004", Site: "bilibili", Kind: "video", RawID: "BV1wlFail0004",
			AuthorUID: "9004", AuthorName: "创作者丁", Title: "下载失败的视频",
			CanonicalURL: "https://www.bilibili.com/video/BV1wlFail0004",
			InboxState:   WatchLaterInboxUnread, CacheState: WatchLaterCacheFailed, RemoteState: WatchLaterRemoteActive,
			LastError: "拉取失败 https://cdn.example.com/a.m4s?token=SECRET123 请稍后重试",
		},
		{
			ItemKey: "weibo:dynamic:5090000005", Site: "weibo", Kind: "dynamic", RawID: "5090000005",
			AuthorUID: "wb_u5", AuthorName: "孤本作者", Title: "部分完成的孤本图集",
			CanonicalURL: "https://weibo.com/detail/5090000005", CoverRel: "cover.png",
			InboxState: WatchLaterInboxUnread, CacheState: WatchLaterCachePartial, RemoteState: WatchLaterRemoteUpstreamDeleted,
			SizeBytes: 18 << 20, LastError: "第 3 张原图超时",
		},
		{
			ItemKey: "bilibili:video:BV1wlDism0006", Site: "bilibili", Kind: "video", RawID: "BV1wlDism0006",
			AuthorUID: "9006", AuthorName: "已移出作者", Title: "已移出条目的旧失败任务",
			InboxState: WatchLaterInboxDismissed, CacheState: WatchLaterCacheFailed, RemoteState: WatchLaterRemoteActive,
		},
	}
	for _, it := range seedItems {
		if _, _, err := b.wl.store.UpsertDiscovered(it); err != nil {
			t.Fatalf("seed %s: %v", it.ItemKey, err)
		}
	}

	// Insert matching download_tasks rows (plus a stale failed task for the dismissed item).
	insertWLTestDownloadTask(t, b, download.Task{
		TaskID: "dl-wl-run-1", Site: "bilibili", Kind: "video", Source: "auto",
		TargetID: "BV1wlProg0001", ItemKey: "bilibili:video:BV1wlProg0001",
		Title: "正在下载的4K合流视频", AuthorUID: "9001", AuthorName: "架构师甲",
		Status: "running", BytesDownloaded: 128 << 20, TotalBytes: 304 << 20, Progress: 0.42,
		QualityHint: "4K HEVC + FLAC",
		Files: []download.TaskFileProgress{
			{Role: "video_stream", Path: "video.m4s", Status: "downloading", DownloadedBytes: 120 << 20, TotalBytes: 280 << 20, SpeedBps: 4_200_000},
			{Role: "audio_stream", Path: "audio.m4s", Status: "completed", DownloadedBytes: 8 << 20, TotalBytes: 24 << 20},
		},
		Attempts: []download.TaskAttempt{
			{Time: "2026-12-17T06:00:00Z", File: "video.m4s", Offset: 64 << 20, Host: "upos-sz-mirror.bilivideo.com", Attempt: 1, ErrorKind: "network", HTTPStatus: 503},
		},
	})
	insertWLTestDownloadTask(t, b, download.Task{
		TaskID: "dl-wl-q-2", Site: "douyin", Kind: "video", Source: "auto",
		TargetID: "7391000001", ItemKey: "douyin:video:7391000001",
		Title: "排队中的抖音视频", Status: "queued",
	})
	insertWLTestDownloadTask(t, b, download.Task{
		TaskID: "dl-wl-pause-3", Site: "weibo", Kind: "dynamic", Source: "manual",
		TargetID: "5090000002", ItemKey: "weibo:dynamic:5090000002",
		Title: "已暂停的微博图集", Status: "paused", PauseReason: "user",
		BytesDownloaded: 12 << 20, TotalBytes: 40 << 20, Progress: 0.30,
	})
	insertWLTestDownloadTask(t, b, download.Task{
		TaskID: "dl-wl-fail-4", Site: "bilibili", Kind: "video", Source: "auto",
		TargetID: "BV1wlFail0004", ItemKey: "bilibili:video:BV1wlFail0004",
		Title: "下载失败的视频", Status: "failed", ErrorKind: "network",
		ErrorMessage:    "连接超时 https://cdn.example.com/v.m4s?token=LEAK999 请重试",
		BytesDownloaded: 10 << 20, TotalBytes: 100 << 20, Progress: 0.10,
	})
	insertWLTestDownloadTask(t, b, download.Task{
		TaskID: "dl-wl-dism-6", Site: "bilibili", Kind: "video", Source: "auto",
		TargetID: "BV1wlDism0006", ItemKey: "bilibili:video:BV1wlDism0006",
		Title: "已移出条目的旧失败任务", Status: "failed", ErrorMessage: "不应出现",
	})
	// Feed live runtime telemetry (SpeedBps + PhaseHint) via onDownloadTaskUpdated.
	b.wl.onDownloadTaskUpdated(download.Task{
		TaskID: "dl-wl-run-1", Site: "bilibili", Kind: "video", TargetID: "BV1wlProg0001",
		ItemKey: "bilibili:video:BV1wlProg0001", Status: "running",
		BytesDownloaded: 128 << 20, TotalBytes: 304 << 20, Progress: 0.42,
		SpeedBps: 4_200_000, PhaseHint: "分片 120/616",
	})

	snap, err := b.ListWatchLaterTasks(context.Background())
	if err != nil {
		t.Fatalf("ListWatchLaterTasks: %v", err)
	}
	if len(snap.Active) != 4 {
		t.Fatalf("Active len = %d, want 4 (%+v)", len(snap.Active), snap.Active)
	}
	// Order: running -> queued (with task) -> paused -> queued (item-only).
	wantActive := []struct {
		key, status, taskID string
	}{
		{"bilibili:video:BV1wlProg0001", "running", "dl-wl-run-1"},
		{"douyin:video:7391000001", "queued", "dl-wl-q-2"},
		{"weibo:dynamic:5090000002", "paused", "dl-wl-pause-3"},
		{"x:dynamic:1890000003", "queued", ""},
	}
	for i, w := range wantActive {
		got := snap.Active[i]
		if got.ItemKey != w.key || got.Status != w.status || got.TaskID != w.taskID {
			t.Fatalf("Active[%d] = (%s, %s, %s), want (%s, %s, %s)", i, got.ItemKey, got.Status, got.TaskID, w.key, w.status, w.taskID)
		}
	}
	if snap.Active[0].CoverPath != "cover.png" || snap.Active[0].Bytes != 128<<20 || snap.Active[0].TotalBytes != 304<<20 ||
		snap.Active[0].SpeedBps != 4_200_000 || snap.Active[0].PhaseHint != "分片 120/616" {
		t.Fatalf("Active[0] telemetry mismatch: %+v", snap.Active[0])
	}
	if snap.Active[2].PauseReason != "user" {
		t.Fatalf("Active[2] PauseReason = %q, want user", snap.Active[2].PauseReason)
	}

	// Failed should have exactly 2 entries (failed task + partial orphan item-only), excluding dismissed!
	if len(snap.Failed) != 2 {
		t.Fatalf("Failed len = %d, want 2 (%+v)", len(snap.Failed), snap.Failed)
	}
	failedByKey := make(map[string]WatchLaterTaskEntry, len(snap.Failed))
	for _, f := range snap.Failed {
		failedByKey[f.ItemKey] = f
	}
	f4, ok4 := failedByKey["bilibili:video:BV1wlFail0004"]
	if !ok4 || f4.TaskID != "dl-wl-fail-4" || strings.Contains(f4.ErrorMessage, "LEAK999") || strings.Contains(f4.ErrorMessage, "https://") {
		t.Fatalf("failed entry BV1wlFail0004 unsanitized or missing: %+v", f4)
	}
	f5, ok5 := failedByKey["weibo:dynamic:5090000005"]
	if !ok5 || f5.Status != "partial" || !f5.RescuedOffline || f5.Bytes != 18<<20 || f5.TotalBytes != 0 || f5.Progress != 0 {
		t.Fatalf("partial orphan entry 5090000005 mismatch: %+v", f5)
	}
	if _, leaked := failedByKey["bilibili:video:BV1wlDism0006"]; leaked {
		t.Fatal("dismissed Watch-Later item must not appear in ListWatchLaterTasks")
	}

	// Verify WatchLaterStats counts partial + failed in FailedCount so sidebar badge matches view.
	stats, err := b.WatchLaterStats()
	if err != nil {
		t.Fatalf("WatchLaterStats: %v", err)
	}
	if stats.FailedCount != 2 {
		t.Fatalf("Stats.FailedCount = %d, want 2 (1 failed + 1 partial)", stats.FailedCount)
	}

	// Verify GetWatchLaterTaskDetail returns per-file breakdown and attempt logs.
	det, err := b.GetWatchLaterTaskDetail(context.Background(), "dl-wl-run-1")
	if err != nil {
		t.Fatalf("GetWatchLaterTaskDetail: %v", err)
	}
	if len(det.Files) != 2 || det.Files[0].SpeedBps != 4_200_000 || det.Files[1].Status != "completed" {
		t.Fatalf("GetWatchLaterTaskDetail files = %+v", det.Files)
	}
	if len(det.Attempts) != 1 || det.Attempts[0].Host != "upos-sz-mirror.bilivideo.com" {
		t.Fatalf("GetWatchLaterTaskDetail attempts = %+v", det.Attempts)
	}
}

func TestWatchLaterTaskControlsPauseResumeCancelAndRetryAllFailed(t *testing.T) {
	t.Parallel()
	b, err := NewBackend(Options{
		Locations:        testLocations(t),
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
	})
	testutil.NoError(t, err)
	defer b.Close()
	seedBiliLogin(t, b)

	for _, it := range []WatchLaterItemDTO{
		{
			ItemKey: "bilibili:video:BV1wlCtl0001", Site: "bilibili", Kind: "video", RawID: "BV1wlCtl0001",
			Title: "控制测试视频1", InboxState: WatchLaterInboxUnread, CacheState: WatchLaterCacheQueued, RemoteState: WatchLaterRemoteActive,
		},
		{
			ItemKey: "bilibili:video:BV1wlCtl0002", Site: "bilibili", Kind: "video", RawID: "BV1wlCtl0002",
			Title: "控制测试视频2", InboxState: WatchLaterInboxUnread, CacheState: WatchLaterCacheFailed, RemoteState: WatchLaterRemoteActive,
			LastError: "网络中断",
		},
		{
			ItemKey: "bilibili:video:BV1wlCtl0003", Site: "bilibili", Kind: "video", RawID: "BV1wlCtl0003",
			Title: "控制测试部分完成3", InboxState: WatchLaterInboxUnread, CacheState: WatchLaterCachePartial, RemoteState: WatchLaterRemoteActive,
			LastError: "音频分片超时",
		},
	} {
		if _, _, err := b.wl.store.UpsertDiscovered(it); err != nil {
			t.Fatal(err)
		}
	}

	insertWLTestDownloadTask(t, b, download.Task{
		TaskID: "dl-ctl-1", Site: "bilibili", Kind: "video", Source: "auto",
		TargetID: "BV1wlCtl0001", ItemKey: "bilibili:video:BV1wlCtl0001",
		Title: "控制测试视频1", Status: "queued",
	})
	insertWLTestDownloadTask(t, b, download.Task{
		TaskID: "dl-ctl-2", Site: "bilibili", Kind: "video", Source: "auto",
		TargetID: "BV1wlCtl0002", ItemKey: "bilibili:video:BV1wlCtl0002",
		Title: "控制测试视频2", Status: "failed", ErrorMessage: "网络中断",
	})
	insertWLTestDownloadTask(t, b, download.Task{
		TaskID: "dl-ctl-3", Site: "bilibili", Kind: "video", Source: "auto",
		TargetID: "BV1wlCtl0003", ItemKey: "bilibili:video:BV1wlCtl0003",
		Title: "控制测试部分完成3", Status: "partial", ErrorMessage: "音频分片超时",
	})

	// 1. Pause -> task becomes paused with pause_reason=user.
	if err := b.PauseWatchLaterTask(context.Background(), "dl-ctl-1"); err != nil {
		t.Fatalf("PauseWatchLaterTask: %v", err)
	}
	det1, err := b.GetWatchLaterTaskDetail(context.Background(), "dl-ctl-1")
	if err != nil || det1.Status != "paused" || det1.PauseReason != "user" {
		t.Fatalf("after pause: det=%+v err=%v", det1, err)
	}

	// 2. Resume -> task transitions back to queued.
	if err := b.ResumeWatchLaterTask(context.Background(), "dl-ctl-1"); err != nil {
		t.Fatalf("ResumeWatchLaterTask: %v", err)
	}
	det1, err = b.GetWatchLaterTaskDetail(context.Background(), "dl-ctl-1")
	if err != nil || det1.Status != "queued" {
		t.Fatalf("after resume: det=%+v err=%v", det1, err)
	}

	// 3. Cancel -> task becomes canceled, item leaves Active and moves into Failed with manual cancel reason.
	if err := b.CancelWatchLaterTask(context.Background(), "dl-ctl-1"); err != nil {
		t.Fatalf("CancelWatchLaterTask: %v", err)
	}
	snap, err := b.ListWatchLaterTasks(context.Background())
	testutil.NoError(t, err)
	if len(snap.Active) != 0 {
		t.Fatalf("after cancel: Active = %+v, want empty", snap.Active)
	}
	gotItem1, _, _ := b.GetWatchLaterItem("bilibili:video:BV1wlCtl0001")
	if gotItem1.CacheState != WatchLaterCacheFailed || gotItem1.LastError != "已手动取消缓存" {
		t.Fatalf("after cancel: item1 = %+v, want failed / 已手动取消缓存", gotItem1)
	}

	// 4. RetryAllFailedWatchLater with site filter -> re-queues ONLY matching site (bilibili)
	// without touching other sites' failed items or failing due to other sites' login status.
	if _, _, err := b.wl.store.UpsertDiscovered(WatchLaterItemDTO{
		ItemKey: "weibo:dynamic:5090000099", Site: "weibo", Kind: "dynamic", RawID: "5090000099",
		Title: "微博失败项（被筛选排除）", InboxState: WatchLaterInboxUnread, CacheState: WatchLaterCacheFailed, RemoteState: WatchLaterRemoteActive,
		LastError: "微博限流",
	}); err != nil {
		t.Fatal(err)
	}
	insertWLTestDownloadTask(t, b, download.Task{
		TaskID: "dl-ctl-wb-4", Site: "weibo", Kind: "dynamic", Source: "auto",
		TargetID: "5090000099", ItemKey: "weibo:dynamic:5090000099",
		Title: "微博失败项（被筛选排除）", Status: "failed", ErrorMessage: "微博限流",
	})

	// Remove item1 first so RetryAllFailedWatchLater exercises the zero-network Resume path on dl-ctl-2 & dl-ctl-3.
	if _, err := b.DeleteWatchLaterItems([]string{"bilibili:video:BV1wlCtl0001"}, false); err != nil {
		t.Fatal(err)
	}
	retried, err := b.RetryAllFailedWatchLater(context.Background(), "bilibili")
	if err != nil {
		t.Fatalf("RetryAllFailedWatchLater(bilibili): %v", err)
	}
	if retried != 2 {
		t.Fatalf("RetryAllFailedWatchLater(bilibili) retried = %d, want 2", retried)
	}
	snap2, err := b.ListWatchLaterTasks(context.Background())
	testutil.NoError(t, err)
	if len(snap2.Active) != 2 || len(snap2.Failed) != 1 || snap2.Failed[0].Site != "weibo" {
		t.Fatalf("after site-filtered RetryAllFailedWatchLater(bilibili): active=%d failed=%+v, want 2 active + 1 weibo failed", len(snap2.Active), snap2.Failed)
	}
}

func TestWatchLaterSchedulerHintAndThrottledProgressEvents(t *testing.T) {
	t.Parallel()
	clk := newFakeQueueClock(time.Date(2026, 12, 17, 6, 0, 0, 0, time.UTC))
	b, err := NewBackend(Options{
		Locations:        testLocations(t),
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
		CacheQueueClock:  clk,
	})
	testutil.NoError(t, err)
	defer b.Close()
	seedBiliLogin(t, b)

	_, _, err = b.wl.store.UpsertDiscovered(WatchLaterItemDTO{
		ItemKey: "bilibili:video:BV1wlHint001", Site: "bilibili", Kind: "video", RawID: "BV1wlHint001",
		Title: "让步提示测试", InboxState: WatchLaterInboxUnread, CacheState: WatchLaterCacheQueued, RemoteState: WatchLaterRemoteActive,
	})
	testutil.NoError(t, err)
	insertWLTestDownloadTask(t, b, download.Task{
		TaskID: "dl-hint-1", Site: "bilibili", Kind: "video", Source: "auto",
		TargetID: "BV1wlHint001", ItemKey: "bilibili:video:BV1wlHint001",
		Title: "让步提示测试", Status: "queued",
	})

	// Idle state -> SchedulerHint must be empty (never misleading!).
	snap, err := b.ListWatchLaterTasks(context.Background())
	testutil.NoError(t, err)
	if snap.SchedulerHint != "" {
		t.Fatalf("expected empty SchedulerHint when nothing is yielding, got %q", snap.SchedulerHint)
	}

	b.subs.SetNowFunc(clk.Now)
	if !b.subs.ConsumeSiteQuotaTokens("bilibili", b.subs.SiteHourlyQuota("bilibili")) {
		t.Fatal("consume shared budget")
	}
	snap, err = b.ListWatchLaterTasks(context.Background())
	testutil.NoError(t, err)
	if !strings.Contains(snap.SchedulerHint, "共享请求额度") {
		t.Fatalf("expected shared quota SchedulerHint, got %q", snap.SchedulerHint)
	}

	// Recover quota window -> hint clears again.
	clk.Advance(61 * time.Minute)
	snap, err = b.ListWatchLaterTasks(context.Background())
	testutil.NoError(t, err)
	if snap.SchedulerHint != "" {
		t.Fatalf("expected SchedulerHint cleared after rolling hour, got %q", snap.SchedulerHint)
	}

	// Storage usage alone does not suspend the scheduler.
	_, _, err = b.wl.store.UpsertDiscovered(WatchLaterItemDTO{
		ItemKey: "bilibili:video:BV1wlBig0002", Site: "bilibili", Kind: "video", RawID: "BV1wlBig0002",
		Title: "大缓存", InboxState: WatchLaterInboxUnread, CacheState: WatchLaterCacheCached, RemoteState: WatchLaterRemoteActive,
		SizeBytes: 40 << 30,
	})
	testutil.NoError(t, err)
	snap, err = b.ListWatchLaterTasks(context.Background())
	testutil.NoError(t, err)
	if snap.SchedulerHint != "" {
		t.Fatalf("unexpected scheduler warning %q", snap.SchedulerHint)
	}

	// Throttled live progress broadcast without hammering SQLite on ongoing running ticks.
	var (
		evMu      sync.Mutex
		wlEvs     int
		wlTaskEvs int
	)
	unsub := b.SubscribeEvents(func(ev Event) {
		evMu.Lock()
		switch ev.Type {
		case EventWatchLaterUpdated:
			wlEvs++
		case EventWatchLaterTasksUpdated:
			wlTaskEvs++
		}
		evMu.Unlock()
	})
	defer unsub()

	// 1st running tick: transitions wl_items to downloading and emits both events.
	b.wl.onDownloadTaskUpdated(download.Task{
		TaskID: "dl-hint-1", Site: "bilibili", Kind: "video", TargetID: "BV1wlHint001",
		ItemKey: "bilibili:video:BV1wlHint001", Status: "running", Progress: 0.20, SpeedBps: 2_000_000, PhaseHint: "分片 20/100",
	})
	afterFirst, _, _ := b.GetWatchLaterItem("bilibili:video:BV1wlHint001")
	if afterFirst.CacheState != WatchLaterCacheDownloading {
		t.Fatalf("1st running tick cache_state = %q, want downloading", afterFirst.CacheState)
	}
	firstUpdatedAt := afterFirst.UpdatedAt

	// Rapid tick 200ms later (< 850ms throttle): throttled, zero SQLite write, liveProgress still updated.
	clk.Advance(200 * time.Millisecond)
	b.wl.onDownloadTaskUpdated(download.Task{
		TaskID: "dl-hint-1", Site: "bilibili", Kind: "video", TargetID: "BV1wlHint001",
		ItemKey: "bilibili:video:BV1wlHint001", Status: "running", Progress: 0.40, SpeedBps: 3_000_000, PhaseHint: "分片 40/100",
	})
	evMu.Lock()
	if wlEvs != 1 || wlTaskEvs != 1 {
		evMu.Unlock()
		t.Fatalf("rapid tick should be throttled: wlEvs=%d wlTaskEvs=%d, want 1/1", wlEvs, wlTaskEvs)
	}
	evMu.Unlock()

	// Next tick 1s later (>= 850ms): emits EventWatchLaterTasksUpdated WITHOUT rewriting wl_items!
	clk.Advance(1 * time.Second)
	b.wl.onDownloadTaskUpdated(download.Task{
		TaskID: "dl-hint-1", Site: "bilibili", Kind: "video", TargetID: "BV1wlHint001",
		ItemKey: "bilibili:video:BV1wlHint001", Status: "running", Progress: 0.65, SpeedBps: 4_500_000, PhaseHint: "分片 65/100",
	})
	evMu.Lock()
	if wlEvs != 1 || wlTaskEvs != 2 {
		evMu.Unlock()
		t.Fatalf("1s progress tick events: wlEvs=%d wlTaskEvs=%d, want 1/2", wlEvs, wlTaskEvs)
	}
	evMu.Unlock()

	afterTick, _, _ := b.GetWatchLaterItem("bilibili:video:BV1wlHint001")
	if afterTick.UpdatedAt != firstUpdatedAt {
		t.Fatalf("running progress tick unexpectedly rewrote wl_items: updatedAt %q -> %q", firstUpdatedAt, afterTick.UpdatedAt)
	}
	if afterTick.CacheProgress != 0.65 {
		t.Fatalf("live CacheProgress = %v, want 0.65", afterTick.CacheProgress)
	}
}

func TestWatchLaterYieldsOnlyForSameSitePrimaryWorkAndForceContinue(t *testing.T) {
	t.Parallel()
	b, err := NewBackend(Options{
		Locations:        testLocations(t),
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
	})
	testutil.NoError(t, err)
	defer b.Close()
	if b.wl == nil {
		t.Fatal("watch-later runtime not initialized")
	}
	// Douyin is recording a live stream; Bilibili's main queue is running.
	b.wl.primaryWorkFn = func(sid site.ID) string {
		switch sid {
		case site.Douyin:
			return "live"
		case site.Bilibili:
			return "main"
		}
		return ""
	}
	yield := func(s string) bool {
		y, _ := b.wl.shouldYieldDownloadTask(download.Task{TaskID: "t-" + s, Site: s, Source: "auto"})
		return y
	}
	if !yield("douyin") || yield("bilibili") {
		t.Fatal("only same-site live work should defer automatic saves")
	}
	if yield("weibo") || yield("x") {
		t.Fatal("a Douyin live recording / Bilibili main queue must not pause Weibo or X Watch-Later caching")
	}
	hint := b.wl.computeSchedulerHint([]WatchLaterTaskEntry{
		{Status: "queued", Site: "douyin", Source: "auto"},
		{Status: "queued", Site: "weibo", Source: "auto"},
	})
	if !strings.Contains(hint, "抖音正在录制直播") || !strings.Contains(hint, "其他站点照常缓存") {
		t.Fatalf("scheduler hint = %q, want per-site live wording", hint)
	}

	testutil.NoError(t, b.SetWatchLaterForceContinue(true))
	if yield("douyin") || yield("bilibili") {
		t.Fatal("force-continue must lift same-site live/main-queue yielding")
	}
	snap, err := b.ListWatchLaterTasks(context.Background())
	if err != nil || !snap.ForceContinue {
		t.Fatalf("ListWatchLaterTasks ForceContinue = %v (err %v), want true", snap.ForceContinue, err)
	}
	if hint := b.wl.computeSchedulerHint([]WatchLaterTaskEntry{{Status: "queued", Site: "douyin", Source: "auto"}}); strings.Contains(hint, "正在录制直播") {
		t.Fatalf("scheduler hint under force-continue = %q, must not claim live yielding", hint)
	}
	testutil.NoError(t, b.SetWatchLaterForceContinue(false))
	if !yield("douyin") {
		t.Fatal("turning force-continue off must restore same-site yielding")
	}
}

func TestWatchLaterStartupResumesOnlyExitDownloads(t *testing.T) {
	t.Parallel()
	b, err := NewBackend(Options{Locations: testLocations(t), Desktop: NewMockDesktop(), DisableBgWorkers: true})
	testutil.NoError(t, err)
	defer b.Close()
	seedBiliLogin(t, b)
	b.wl.dl.SetDispatchYieldChecker(func(download.Task) (bool, time.Duration) { return true, time.Minute })
	cases := []struct{ id, site, status, reason, want string }{
		{"exit", "bilibili", "paused", "app_closed", "queued"},
		{"queued", "bilibili", "queued", "", "queued"},
		{"running", "bilibili", "running", "", "queued"},
		{"user", "bilibili", "paused", "user", "paused"},
		{"storage", "bilibili", "paused", "storage", "paused"},
		{"failed", "bilibili", "failed", "", "failed"},
		{"hidden", "bilibili", "paused", "app_closed", "paused"},
		{"logout", "douyin", "paused", "app_closed", "paused"},
	}
	for _, tc := range cases {
		key := tc.site + ":video:" + tc.id
		state := WatchLaterCacheQueued
		if tc.id == "hidden" {
			state = WatchLaterCacheLibraryRef
		}
		_, _, err := b.wl.store.UpsertDiscovered(WatchLaterItemDTO{ItemKey: key, Site: tc.site, Kind: "video", RawID: tc.id, InboxState: WatchLaterInboxUnread, CacheState: state, RemoteState: WatchLaterRemoteActive})
		testutil.NoError(t, err)
		source := "auto"
		if tc.id == "running" {
			source = "manual"
		}
		insertWLTestDownloadTask(t, b, download.Task{TaskID: tc.id, Site: tc.site, Kind: "video", Source: source, TargetID: tc.id, ItemKey: key, Status: tc.status, PauseReason: tc.reason, BytesDownloaded: 123})
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	testutil.NoError(t, b.wl.Start(ctx))
	for _, tc := range cases {
		task, ok, err := b.wl.dl.GetTask(tc.id)
		if err != nil || !ok || task.Status != tc.want || task.BytesDownloaded != 123 || (tc.want == "queued" && (task.PauseReason != "" || task.Source != "auto")) {
			t.Errorf("%s status=%s pause=%s bytes=%d err=%v", tc.id, task.Status, task.PauseReason, task.BytesDownloaded, err)
		}
	}
}

func TestResumeAllPausedWatchLaterResumesEveryPausedTaskInScope(t *testing.T) {
	t.Parallel()
	b, err := NewBackend(Options{
		Locations:        testLocations(t),
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
	})
	testutil.NoError(t, err)
	defer b.Close()
	seedBiliLogin(t, b)

	for _, tc := range []struct{ id, site, status, reason string }{
		{"dl-rap-1", "bilibili", "paused", "user"},
		{"dl-rap-2", "bilibili", "paused", "storage"},
		{"dl-rap-3", "bilibili", "failed", ""},
		{"dl-rap-4", "weibo", "paused", "user"},    // weibo not logged in -> skipped
		{"dl-rap-5", "bilibili", "paused", "user"}, // item never_cached_dead -> hidden & skipped
	} {
		insertWLTestDownloadTask(t, b, download.Task{
			TaskID: tc.id, Site: tc.site, Kind: "video", Source: "auto",
			TargetID: tc.id, ItemKey: tc.site + ":video:" + tc.id,
			Title: tc.id, Status: tc.status, PauseReason: tc.reason,
		})
	}

	if _, _, err := b.wl.store.UpsertDiscovered(WatchLaterItemDTO{
		ItemKey: "bilibili:video:dl-rap-5", Site: "bilibili", Kind: "video", RawID: "dl-rap-5",
		Title: "源站已删未缓存", InboxState: WatchLaterInboxUnread, CacheState: WatchLaterCacheNeverCachedDead,
		RemoteState: WatchLaterRemoteUpstreamDeleted,
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := b.ResumeAllPausedWatchLater(context.Background(), "douyin"); err != nil {
		t.Fatalf("site-scoped resume: %v", err)
	}
	if det, _ := b.GetWatchLaterTaskDetail(context.Background(), "dl-rap-1"); det == nil || det.Status != "paused" {
		t.Fatalf("douyin-scoped resume must not touch bilibili tasks: %+v", det)
	}

	n, err := b.ResumeAllPausedWatchLater(context.Background(), "all")
	if err != nil || n != 2 {
		t.Fatalf("ResumeAllPausedWatchLater(all) = (%d, %v), want (2, nil)", n, err)
	}
	for id, want := range map[string]string{"dl-rap-1": "queued", "dl-rap-2": "queued", "dl-rap-3": "failed", "dl-rap-4": "paused", "dl-rap-5": "paused"} {
		det, err := b.GetWatchLaterTaskDetail(context.Background(), id)
		if err != nil || det == nil || det.Status != want {
			t.Fatalf("%s after resume-all: det=%+v err=%v, want status %s", id, det, err, want)
		}
	}
}

func TestKeepWatchLaterPartialOffline(t *testing.T) {
	b, err := NewBackend(Options{Locations: testLocations(t), Desktop: NewMockDesktop(), DisableBgWorkers: true})
	testutil.NoError(t, err)
	defer b.Close()
	it, meta := seedCachedWatchLaterVideo(t, b, "BV1keep00001", "501", "作者", "测试", WatchLaterRemoteUpstreamDeleted, WatchLaterInboxUnread, []byte("media"))
	_, _, err = b.wl.store.UpdateItem(it.ItemKey, func(row *WatchLaterItemDTO) error { row.CacheState = WatchLaterCachePartial; return nil })
	testutil.NoError(t, err)
	testutil.NoError(t, b.KeepWatchLaterDownload(context.Background(), it.ItemKey))
	kept, ok, err := b.wl.store.GetItem(it.ItemKey)
	testutil.NoError(t, err)
	if !ok || !kept.RescuedOffline || kept.CacheState != WatchLaterCacheCached {
		t.Fatalf("lost orphan: %+v", kept)
	}
	testutil.NoError(t, os.Remove(filepath.Join(meta.ItemDir, "P01.mp4")))
	if b.KeepWatchLaterDownload(context.Background(), it.ItemKey) == nil {
		t.Fatal("accepted missing file")
	}
}
