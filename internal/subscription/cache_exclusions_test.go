package subscription

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chialecode/trace/internal/settings"
	"github.com/chialecode/trace/internal/site"
)

func TestCacheExclusionsSchemaCRUDAndSanitization(t *testing.T) {
	t.Parallel()
	mgr := regressionSubscriptions(t)

	// Verify updates.db schema version stayed unchanged at UpdatesDBSchemaVersion (2).
	var userVer int
	if err := mgr.updatesDB.QueryRow(`PRAGMA user_version`).Scan(&userVer); err != nil {
		t.Fatalf("PRAGMA user_version: %v", err)
	}
	if userVer != UpdatesDBSchemaVersion {
		t.Fatalf("updates.db user_version = %d, want %d", userVer, UpdatesDBSchemaVersion)
	}

	// Verify Add / Is / List / Remove across canonical keys, legacy 2-part keys, and Douyin video/dynamic alias.
	rawReason := "图片下载失败 https://wx1.sinaimg.cn/large/synth.jpg?token=SECRET_TOK SESSDATA=secret_val (forbidden)"
	if err := mgr.AddCacheExclusion("weibo:dynamic:5000000000000099", "weibo", rawReason); err != nil {
		t.Fatalf("AddCacheExclusion(weibo): %v", err)
	}
	if err := mgr.AddCacheExclusion("douyin:video:7300000000000001", "", "作品不可用"); err != nil {
		t.Fatalf("AddCacheExclusion(douyin): %v", err)
	}
	if err := mgr.AddCacheExclusion("video:BV1SynthExcl01", "", "视频失效"); err != nil {
		t.Fatalf("AddCacheExclusion(legacy bili): %v", err)
	}

	// Verify reason was sanitized before storage (zero URLs/hosts/secrets).
	var storedSite, storedReason, createdAt string
	if err := mgr.updatesDB.QueryRow(`SELECT site, reason, created_at FROM cache_exclusions WHERE item_key = ?`, "weibo:dynamic:5000000000000099").Scan(&storedSite, &storedReason, &createdAt); err != nil {
		t.Fatalf("query stored exclusion: %v", err)
	}
	if storedSite != "weibo" || createdAt == "" {
		t.Fatalf("stored row site=%q createdAt=%q, want site=weibo non-empty createdAt", storedSite, createdAt)
	}
	for _, forbidden := range []string{"https://", "sinaimg.cn", "SECRET_TOK", "SESSDATA", "secret_val"} {
		if strings.Contains(strings.ToLower(storedReason), strings.ToLower(forbidden)) {
			t.Fatalf("stored exclusion reason leaked %q: %q", forbidden, storedReason)
		}
	}

	// IsCacheExcluded checks exact key, Douyin alias, and canonicalized legacy key.
	for _, key := range []string{
		"weibo:dynamic:5000000000000099",
		"douyin:video:7300000000000001",
		"douyin:dynamic:7300000000000001",
		"bilibili:video:BV1SynthExcl01",
		"video:BV1SynthExcl01",
	} {
		excluded, err := mgr.IsCacheExcluded(key)
		if err != nil {
			t.Fatalf("IsCacheExcluded(%q) err = %v", key, err)
		}
		if !excluded {
			t.Fatalf("IsCacheExcluded(%q) = false, want true", key)
		}
	}

	// Non-excluded key returns false.
	if excluded, err := mgr.IsCacheExcluded("x:dynamic:1900000000000000001"); err != nil || excluded {
		t.Fatalf("IsCacheExcluded(unexcluded) = (%v, %v), want (false, nil)", excluded, err)
	}

	// Batch ListCacheExcludedKeys maps back to caller-supplied keys including Douyin alias.
	batch, err := mgr.ListCacheExcludedKeys([]string{
		"weibo:dynamic:5000000000000099",
		"douyin:dynamic:7300000000000001",
		"x:dynamic:1900000000000000001",
	})
	if err != nil {
		t.Fatalf("ListCacheExcludedKeys: %v", err)
	}
	if !batch["weibo:dynamic:5000000000000099"] || !batch["douyin:dynamic:7300000000000001"] || batch["x:dynamic:1900000000000000001"] {
		t.Fatalf("unexpected ListCacheExcludedKeys result: %+v", batch)
	}

	// RemoveCacheExclusion removes both Douyin video and dynamic aliases.
	if err := mgr.RemoveCacheExclusion("douyin:dynamic:7300000000000001"); err != nil {
		t.Fatalf("RemoveCacheExclusion(douyin): %v", err)
	}
	if excluded, err := mgr.IsCacheExcluded("douyin:video:7300000000000001"); err != nil || excluded {
		t.Fatalf("after removal IsCacheExcluded(douyin) = (%v, %v), want (false, nil)", excluded, err)
	}
}

func TestAutoCacheSkipsExcludedItemsAndResumesAfterRemoval(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	db, err := sql.Open("sqlite", filepath.Join(dir, "library.db"))
	if err != nil {
		t.Fatalf("open library.db: %v", err)
	}
	defer db.Close()
	updatesDB, err := sql.Open("sqlite", filepath.Join(dir, "updates.db"))
	if err != nil {
		t.Fatalf("open updates.db: %v", err)
	}
	defer updatesDB.Close()

	now := time.Now().UTC().Truncate(time.Second)
	mgr, err := NewManagerWithUpdatesDB(db, updatesDB, filepath.Join(dir, "subscriptions.json"), nil, nil, nil, settings.Default(dir).Subscription, nil)
	if err != nil {
		t.Fatalf("NewManagerWithUpdatesDB: %v", err)
	}
	mgr.SetNowFunc(func() time.Time { return now })

	_, err = mgr.Create("SynthWeibo", "", []AccountRef{{
		Site: "weibo",
		UID:  "500000001",
		Name: "SynthWeibo",
	}}, SubRules{
		ScheduledCheck: true,
		AutoCache: AutoCacheRule{
			Enabled: true,
			Types:   []string{"draw", "word", "video"},
			Since:   now.Add(-24 * time.Hour).Format(time.RFC3339),
		},
	})
	if err != nil {
		t.Fatalf("Create subscription: %v", err)
	}

	// Seed two pending update_item rows.
	for _, id := range []string{"5100000000000001", "5100000000000002"} {
		if _, err := updatesDB.Exec(`
			INSERT INTO update_item (site, uid, dyn_id, pub_ts, type, snapshot, discovered_at, seen_at, baseline_snapshot, auto_task_id)
			VALUES ('weibo', '500000001', ?, ?, 'draw', '{}', ?, '', 0, '')
		`, id, now.Unix(), now.Format(time.RFC3339)); err != nil {
			t.Fatalf("insert update_item %s: %v", id, err)
		}
	}

	// Exclude the first post.
	if err := mgr.AddCacheExclusion("weibo:dynamic:5100000000000001", "weibo", "图片失效"); err != nil {
		t.Fatalf("AddCacheExclusion: %v", err)
	}

	var enqueued []string
	mgr.RegisterAutoCacheEnqueuer(site.Weibo, func(_ context.Context, item UpdateItem) (string, error) {
		enqueued = append(enqueued, item.DynID)
		return "task-" + item.DynID, nil
	})

	created, backlog, err := mgr.evaluateAutoCacheRulesForSites(context.Background(), nil)
	if err != nil {
		t.Fatalf("evaluateAutoCacheRulesForSites: %v", err)
	}
	if created != 1 || backlog != 0 {
		t.Fatalf("created=%d backlog=%d, want 1, 0", created, backlog)
	}
	if len(enqueued) != 1 || enqueued[0] != "5100000000000002" {
		t.Fatalf("enqueued = %v, want [5100000000000002]", enqueued)
	}

	// Removing exclusion re-enables the item if still pending.
	if err := mgr.RemoveCacheExclusion("weibo:dynamic:5100000000000001"); err != nil {
		t.Fatalf("RemoveCacheExclusion: %v", err)
	}
	created2, backlog2, err := mgr.evaluateAutoCacheRulesForSites(context.Background(), nil)
	if err != nil {
		t.Fatalf("evaluateAutoCacheRulesForSites(2): %v", err)
	}
	if created2 != 1 || backlog2 != 0 || len(enqueued) != 2 || enqueued[1] != "5100000000000001" {
		t.Fatalf("second run created=%d backlog=%d enqueued=%v, want 1, 0, [..., 5100000000000001]", created2, backlog2, enqueued)
	}
}
