package library

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRecordTextHistoryOnUpdateMonotonicRules(t *testing.T) {
	t.Parallel()
	t1 := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	t2 := t1.Add(1 * time.Hour)
	t3 := t1.Add(2 * time.Hour)

	meta := ItemMetadata{
		Version: 1,
		Site:    "bilibili",
		Kind:    "video",
		ID:      "video:BV1HistTest01",
		RawID:   "BV1HistTest01",
		Title:   "第一版视频标题",
		Desc:    "第一版完整简介：包含详细背景说明与章节介绍",
	}

	// 1. Empty and placeholder incoming values must neither overwrite current nor enter TextHistory.
	for _, tc := range []struct {
		name  string
		title string
		desc  string
	}{
		{name: "empty both", title: "", desc: ""},
		{name: "whitespace both", title: "   ", desc: "\t\n"},
		{name: "placeholder bvid and dash", title: "BV1HistTest01", desc: "-"},
		{name: "placeholder prefixed and empty desc label", title: "video:BV1HistTest01", desc: "暂无简介"},
		{name: "redacted placeholder", title: "[redacted]", desc: "无简介"},
	} {
		if changed := RecordTextHistoryOnUpdate(&meta, tc.title, tc.desc, "queue_probe", t1); changed {
			t.Fatalf("%s: expected no change, got meta=%+v", tc.name, meta)
		}
		if meta.Title != "第一版视频标题" || meta.Desc != "第一版完整简介：包含详细背景说明与章节介绍" || len(meta.TextHistory) != 0 {
			t.Fatalf("%s: unexpected mutation meta=%+v", tc.name, meta)
		}
	}

	// 2. Truncated incoming prefix must neither overwrite fuller current text nor enter TextHistory.
	if changed := RecordTextHistoryOnUpdate(&meta, "第一版视频...", "第一版完整简介：包含详细背景...", "queue_probe", t1); changed {
		t.Fatalf("truncated incoming prefix must not mutate meta: %+v", meta)
	}
	if changed := RecordTextHistoryOnUpdate(&meta, "第一版视频", "第一版完整简介：包含详细背景", "queue_probe", t1); changed {
		t.Fatalf("plain truncated incoming prefix must not mutate meta: %+v", meta)
	}
	if len(meta.TextHistory) != 0 {
		t.Fatalf("truncated prefix entered TextHistory: %+v", meta.TextHistory)
	}

	// 3. Whitespace-only difference is a no-op.
	if changed := RecordTextHistoryOnUpdate(&meta, "  第一版视频标题  ", "第一版完整简介：包含详细背景说明与章节介绍\n", "queue_probe", t1); changed || len(meta.TextHistory) != 0 {
		t.Fatalf("whitespace-only diff should be no-op, got changed=%v hist=%+v", changed, meta.TextHistory)
	}

	// 4. Genuine title + desc change appends replaced old values and updates current.
	if changed := RecordTextHistoryOnUpdate(&meta, "第二版改名后标题", "第二版全新的视频简介内容", "queue_probe", t1); !changed {
		t.Fatal("expected genuine title+desc change to return changed=true")
	}
	if meta.Title != "第二版改名后标题" || meta.Desc != "第二版全新的视频简介内容" {
		t.Fatalf("current fields not updated: title=%q desc=%q", meta.Title, meta.Desc)
	}
	if len(meta.TextHistory) != 1 {
		t.Fatalf("expected 1 revision in TextHistory, got %+v", meta.TextHistory)
	}
	if meta.TextHistory[0].Title != "第一版视频标题" ||
		meta.TextHistory[0].Desc != "第一版完整简介：包含详细背景说明与章节介绍" ||
		meta.TextHistory[0].ReplacedAt != "2026-12-05T10:00:00Z" ||
		meta.TextHistory[0].Source != "queue_probe" {
		t.Fatalf("unexpected first revision: %+v", meta.TextHistory[0])
	}

	// 5. Title-only change records ONLY replaced title (desc omitted so unchanged desc is not duplicated).
	if changed := RecordTextHistoryOnUpdate(&meta, "第三版标题", "第二版全新的视频简介内容", "video_cache", t2); !changed {
		t.Fatal("expected title-only change to return true")
	}
	if len(meta.TextHistory) != 2 || meta.TextHistory[1].Title != "第二版改名后标题" || meta.TextHistory[1].Desc != "" {
		t.Fatalf("unexpected title-only revision: %+v", meta.TextHistory)
	}

	// 6. Desc-only change records ONLY replaced desc.
	if changed := RecordTextHistoryOnUpdate(&meta, "第三版标题", "第三版完全不同的说明", "video_supplement", t3); !changed {
		t.Fatal("expected desc-only change to return true")
	}
	if len(meta.TextHistory) != 3 || meta.TextHistory[2].Title != "" || meta.TextHistory[2].Desc != "第二版全新的视频简介内容" {
		t.Fatalf("unexpected desc-only revision: %+v", meta.TextHistory)
	}

	// 7. Upgrading truncated/placeholder current text to fuller text updates current WITHOUT pushing junk into TextHistory.
	truncMeta := ItemMetadata{
		Version: 1,
		Site:    "bilibili",
		Kind:    "video",
		ID:      "video:BV1TruncCur01",
		RawID:   "BV1TruncCur01",
		Title:   "BV1TruncCur01",
		Desc:    "这是早期列表截断的简介内容...",
	}
	if changed := RecordTextHistoryOnUpdate(&truncMeta, "正式补全后的完整标题", "这是早期列表截断的简介内容，现在拿到了完整全文！", "queue_probe", t1); !changed {
		t.Fatal("expected upgrade from placeholder+truncated current to return true")
	}
	if truncMeta.Title != "正式补全后的完整标题" || truncMeta.Desc != "这是早期列表截断的简介内容，现在拿到了完整全文！" {
		t.Fatalf("failed to upgrade placeholder/truncated current: %+v", truncMeta)
	}
	if len(truncMeta.TextHistory) != 0 {
		t.Fatalf("placeholder or truncated prefix must NEVER enter TextHistory, got %+v", truncMeta.TextHistory)
	}

	// 8. Cap at MaxTextHistoryRevisions (20) and deduplicate repeated revisions.
	capMeta := ItemMetadata{
		Version: 1, Site: "bilibili", Kind: "video", ID: "video:BV1CapTest01", RawID: "BV1CapTest01",
		Title: "初始版本00", Desc: "初始简介00",
	}
	for i := 1; i <= 25; i++ {
		RecordTextHistoryOnUpdate(&capMeta, fmt.Sprintf("改名版本%02d", i), fmt.Sprintf("改写简介%02d", i), "queue_probe", t1.Add(time.Duration(i)*time.Minute))
	}
	if len(capMeta.TextHistory) != MaxTextHistoryRevisions {
		t.Fatalf("expected TextHistory capped at %d, got %d", MaxTextHistoryRevisions, len(capMeta.TextHistory))
	}
	if capMeta.TextHistory[0].Title != "改名版本05" || capMeta.TextHistory[MaxTextHistoryRevisions-1].Title != "改名版本24" {
		t.Fatalf("expected cap to keep most recent %d revisions, got first=%+v last=%+v", MaxTextHistoryRevisions, capMeta.TextHistory[0], capMeta.TextHistory[MaxTextHistoryRevisions-1])
	}
}

func TestTextHistorySanitizeMergeArchiveAndPortableRoundTrip(t *testing.T) {
	t.Parallel()
	store, cacheDir := openTestLibraryStore(t)
	dir := filepath.Join(cacheDir, "bilibili", "1001", "videos", "BV1RoundTrip1")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	mp4Bytes := []byte("synthetic-mp4-data")
	if err := os.WriteFile(filepath.Join(dir, "P01.mp4"), mp4Bytes, 0o600); err != nil {
		t.Fatal(err)
	}

	rawMeta := ItemMetadata{
		Version: 1,
		Site:    "bilibili",
		Kind:    "video",
		ID:      "video:BV1RoundTrip1",
		Status:  "complete",
		Title:   "当前视频标题",
		Desc:    "当前视频简介",
		Author:  ItemAuthor{Site: "bilibili", Mid: 1001, UID: "1001", Name: "UP1001"},
		Media:   []MediaFile{{Role: "video", Path: "P01.mp4", Bytes: int64(len(mp4Bytes))}},
		Parts:   []VideoPartRecord{{Page: 1, CID: 101, Duration: 30, File: "P01.mp4"}},
		TextHistory: []ItemTextRevision{
			{
				Title:      "旧标题含外链 https://upos-sz.bilivideo.com/v.m4s?sign=secret SESSDATA=topsecret123",
				Desc:       "第一行说明\n参考 http://example.com/path?token=abc i0.hdslb.com/bfs/pic.jpg\n第二行干净文案",
				ReplacedAt: "2026-12-05T08:30:00+08:00",
				Source:     "queue_probe",
			},
			{
				// Duplicate after sanitization should collapse to 1.
				Title:      "旧标题含外链",
				Desc:       "第一行说明\n参考\n第二行干净文案",
				ReplacedAt: "not-a-timestamp-https://evil.example",
				Source:     "bad source/with?query",
			},
			{
				// Pure secret/URL entry must be dropped entirely.
				Title:      "https://example.com/only-url?SESSDATA=abc",
				Desc:       "Authorization: Bearer tok12345",
				ReplacedAt: "2026-12-05T09:00:00Z",
				Source:     "video_cache",
			},
		},
	}

	saved, err := store.SaveItem(dir, rawMeta)
	if err != nil {
		t.Fatalf("SaveItem: %v", err)
	}
	if saved.Version != 1 {
		t.Fatalf("expected item.json to stay version 1, got %d", saved.Version)
	}
	if len(saved.TextHistory) != 1 {
		t.Fatalf("expected sanitized+deduped TextHistory len=1, got %+v", saved.TextHistory)
	}
	rev := saved.TextHistory[0]
	if rev.Title != "旧标题含外链" {
		t.Fatalf("unexpected sanitized title: %q", rev.Title)
	}
	if !strings.Contains(rev.Desc, "第一行说明") || !strings.Contains(rev.Desc, "第二行干净文案") {
		t.Fatalf("multiline desc prose was damaged: %q", rev.Desc)
	}
	if rev.ReplacedAt != "2026-12-05T00:30:00Z" || rev.Source != "queue_probe" {
		t.Fatalf("unexpected ReplacedAt/Source: %+v", rev)
	}
	rawJSON, err := PortableManifest(saved)
	if err != nil {
		t.Fatalf("PortableManifest: %v", err)
	}
	for _, forbidden := range []string{"http://", "https://", "bilivideo.com", "hdslb.com", "SESSDATA", "topsecret123", "Bearer", "tok12345"} {
		if strings.Contains(string(rawJSON), forbidden) {
			t.Fatalf("PortableManifest leaked forbidden marker %q:\n%s", forbidden, string(rawJSON))
		}
	}
	var parsed map[string]any
	if err := json.Unmarshal(rawJSON, &parsed); err != nil {
		t.Fatalf("json.Unmarshal PortableManifest: %v", err)
	}
	if v, _ := parsed["version"].(float64); v != 1 {
		t.Fatalf("expected portable manifest version=1, got %v", parsed["version"])
	}

	// MergeItemMetadata merges and deduplicates TextHistory in both default & MergeUseImported modes.
	imported := saved
	imported.TextHistory = []ItemTextRevision{
		{Title: "更早导入标题", Desc: "更早导入简介", ReplacedAt: "2026-12-04T00:00:00Z", Source: "self_heal_feed"},
		saved.TextHistory[0],
	}
	merged, _ := MergeItemMetadata(saved, imported, MergeKeepLocal, nil)
	if len(merged.TextHistory) != 2 {
		t.Fatalf("expected merged TextHistory len=2, got %+v", merged.TextHistory)
	}
	mergedImp, _ := MergeItemMetadata(saved, imported, MergeUseImported, nil)
	if len(mergedImp.TextHistory) != 2 {
		t.Fatalf("expected MergeUseImported TextHistory len=2, got %+v", mergedImp.TextHistory)
	}

	// ArchiveItemSnapshot preserves deep-copied TextHistory on the archived snapshot.
	arch, err := store.ArchiveItemSnapshot(saved.ItemKey, time.Date(2026, 12, 5, 11, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("ArchiveItemSnapshot: %v", err)
	}
	if len(arch.TextHistory) != 1 || arch.TextHistory[0].Title != "旧标题含外链" {
		t.Fatalf("archived snapshot lost TextHistory: %+v", arch.TextHistory)
	}

	// FeedTextSnapshotsBySiteKind returns feed_items snapshot for bilibili:video.
	snaps, err := store.FeedTextSnapshotsBySiteKind("bilibili", "video")
	if err != nil {
		t.Fatalf("FeedTextSnapshotsBySiteKind: %v", err)
	}
	if snap, ok := snaps[saved.ItemKey]; !ok || snap.Title != "当前视频标题" || snap.Summary != "当前视频简介" {
		t.Fatalf("unexpected feed text snapshot: ok=%v snap=%+v", ok, snap)
	}
}

func TestAppendBackfilledTextRevisionPublicURLAndCap(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 5, 16, 0, 0, 0, time.UTC)

	// 1. Unchanged desc containing public https:// URL + trailing prose must NOT fabricate history.
	metaWithURL := ItemMetadata{
		Site:  "bilibili",
		Kind:  "video",
		RawID: "BV1URLSame001",
		Title: "开源项目实战教程 https://example.com/demo 完整版",
		Desc:  "项目源码：https://github.com/example/repo\n感谢观看",
	}
	if AppendBackfilledTextRevision(&metaWithURL, metaWithURL.Title, metaWithURL.Desc, "self_heal_feed", now) {
		t.Fatalf("unchanged text with public URL must NOT fabricate TextHistory: %+v", metaWithURL.TextHistory)
	}
	if len(metaWithURL.TextHistory) != 0 {
		t.Fatalf("expected 0 TextHistory entries, got %+v", metaWithURL.TextHistory)
	}

	// 2. Unchanged desc with < 4 chars before URL must NOT fabricate history.
	metaShortPrefix := ItemMetadata{
		Site:  "bilibili",
		Kind:  "video",
		RawID: "BV1URLSame002",
		Title: "简短标题",
		Desc:  "见 https://example.com",
	}
	if AppendBackfilledTextRevision(&metaShortPrefix, metaShortPrefix.Title, metaShortPrefix.Desc, "self_heal_feed", now) {
		t.Fatalf("unchanged short-prefix URL desc must NOT fabricate TextHistory: %+v", metaShortPrefix.TextHistory)
	}
	if len(metaShortPrefix.TextHistory) != 0 {
		t.Fatalf("expected 0 TextHistory entries, got %+v", metaShortPrefix.TextHistory)
	}

	// 3. Raw truncated prefix containing a URL must NOT enter TextHistory.
	metaTruncURL := ItemMetadata{
		Site:  "bilibili",
		Kind:  "video",
		RawID: "BV1URLTrunc03",
		Title: "完整标题",
		Desc:  "项目源码：https://github.com/example/repo 完整安装步骤与常见问题说明",
	}
	if AppendBackfilledTextRevision(&metaTruncURL, "完整标题", "项目源码：https://github.com/example/repo 完整安装...", "self_heal_feed", now) {
		t.Fatalf("raw truncated prefix with URL must NOT enter TextHistory: %+v", metaTruncURL.TextHistory)
	}
	if len(metaTruncURL.TextHistory) != 0 {
		t.Fatalf("expected 0 TextHistory entries, got %+v", metaTruncURL.TextHistory)
	}

	// 4. Genuine change where both old and current contain URLs MUST backfill sanitized old prose.
	metaChangedURL := ItemMetadata{
		Site:  "bilibili",
		Kind:  "video",
		RawID: "BV1URLDiff004",
		Title: "新版标题",
		Desc:  "第二版源码：https://github.com/example/v2\n新增功能说明",
	}
	if !AppendBackfilledTextRevision(&metaChangedURL, "旧版标题", "第一版源码：https://github.com/example/v1\n初始版本说明", "self_heal_feed", now) {
		t.Fatalf("expected genuine change with URLs to backfill")
	}
	if len(metaChangedURL.TextHistory) != 1 ||
		metaChangedURL.TextHistory[0].Title != "旧版标题" ||
		strings.Contains(metaChangedURL.TextHistory[0].Desc, "https://") ||
		!strings.Contains(metaChangedURL.TextHistory[0].Desc, "初始版本说明") {
		t.Fatalf("unexpected backfilled URL-sanitized revision: %+v", metaChangedURL.TextHistory)
	}

	// 5. At cap (MaxTextHistoryRevisions == 20), appending a new revision rotates out oldest and returns true.
	metaAtCap := ItemMetadata{
		Site:  "bilibili",
		Kind:  "video",
		RawID: "BV1CapRotate5",
		Title: "当前最终标题",
		Desc:  "当前最终简介",
	}
	for i := 0; i < MaxTextHistoryRevisions; i++ {
		metaAtCap.TextHistory = append(metaAtCap.TextHistory, ItemTextRevision{
			Title:      fmt.Sprintf("历史标题-%02d", i),
			ReplacedAt: now.Add(time.Duration(i) * time.Minute).Format(time.RFC3339),
			Source:     "queue_probe",
		})
	}
	if !AppendBackfilledTextRevision(&metaAtCap, "第21条新回填标题", "", "self_heal_history", now.Add(time.Hour)) {
		t.Fatalf("expected AppendBackfilledTextRevision to return true when rotating at cap %d", MaxTextHistoryRevisions)
	}
	if len(metaAtCap.TextHistory) != MaxTextHistoryRevisions {
		t.Fatalf("expected cap=%d, got %d", MaxTextHistoryRevisions, len(metaAtCap.TextHistory))
	}
	if metaAtCap.TextHistory[0].Title != "历史标题-01" || metaAtCap.TextHistory[MaxTextHistoryRevisions-1].Title != "第21条新回填标题" {
		t.Fatalf("unexpected rotated TextHistory boundaries: first=%+v last=%+v", metaAtCap.TextHistory[0], metaAtCap.TextHistory[MaxTextHistoryRevisions-1])
	}
}
