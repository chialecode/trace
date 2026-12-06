package download

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/site"
	"github.com/chialecode/trace/internal/site/bilibili"
)

func TestEmptyBodyPlaceholderTitleNotCopiedToItemText(t *testing.T) {
	t.Parallel()
	jpegPayload := syntheticJPEGMini()
	mp4Payload := buildProgressiveWithoutElst(t, true, true, 12*1024)

	mux := http.NewServeMux()
	mux.HandleFunc("/media/img.jpg", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg")
		w.Header().Set("Content-Length", strconv.Itoa(len(jpegPayload)))
		_, _ = w.Write(jpegPayload)
	})
	mux.HandleFunc("/media/video.mp4", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp4")
		w.Header().Set("Content-Length", strconv.Itoa(len(mp4Payload)))
		_, _ = w.Write(mp4Payload)
	})

	mgr, libStore, srv, _, _ := setupDouyinDownloadTestEnv(t, mux, 2)
	xPlanner := newFakeGenericWorkPlanner(site.X)
	wbPlanner := newFakeGenericWorkPlanner(site.Weibo)
	dyPlanner := newFakeGenericWorkPlanner(site.Douyin)
	mgr.RegisterWorkPlanner(xPlanner)
	mgr.RegisterWorkPlanner(wbPlanner)
	mgr.RegisterWorkPlanner(dyPlanner)

	imgURL := srv.URL + "/media/img.jpg"
	vidURL := srv.URL + "/media/video.mp4"

	// 1. X media-only photo post: fallback Title="X 帖子 <id>", Desc="" -> Text must remain "".
	const xPhotoID = "1000000000000009001"
	xPhotoTitle := "X 帖子 " + xPhotoID
	xPlanner.setPlan(xPhotoID, func(_ context.Context, _ int) (WorkDownloadPlan, error) {
		return WorkDownloadPlan{
			Site:         site.X,
			ItemKey:      "x:dynamic:" + xPhotoID,
			TargetID:     xPhotoID,
			Kind:         "note",
			CanonicalURL: "https://x.com/synth_creator/status/" + xPhotoID,
			AuthorUID:    "1000000000000009099",
			AuthorName:   "合成X作者",
			Title:        xPhotoTitle,
			Desc:         "",
			PubTs:        1763800100,
			AssetIDs:     []string{"3_synth_img01", "3_synth_img02"},
			Pages: []PlannedNotePage{
				{Index: 1, Kind: "image", MediaID: "3_synth_img01", ImageURLs: []string{imgURL}, Width: 800, Height: 600},
				{Index: 2, Kind: "image", MediaID: "3_synth_img02", ImageURLs: []string{imgURL}, Width: 800, Height: 600},
			},
			Transport: localhostTransport(site.X),
		}, nil
	})
	tkXPhoto, err := mgr.EnqueueXWork(context.Background(), XWorkEnqueueRequest{TargetID: xPhotoID})
	if err != nil {
		t.Fatalf("EnqueueXWork(photo): %v", err)
	}
	if done := waitForTaskTerminal(t, mgr, tkXPhoto.TaskID, 30*time.Second); done.Status != "completed" {
		t.Fatalf("X photo task status=%s err=%s", done.Status, done.ErrorMessage)
	}
	metaXPhoto, ok, err := libStore.GetItem("x:dynamic:" + xPhotoID)
	if err != nil || !ok {
		t.Fatalf("GetItem(x photo): ok=%v err=%v", ok, err)
	}
	if metaXPhoto.Text != "" || metaXPhoto.Desc != "" {
		t.Fatalf("X empty-body photo post polluted Text/Desc: text=%q desc=%q", metaXPhoto.Text, metaXPhoto.Desc)
	}
	if metaXPhoto.Title != xPhotoTitle {
		t.Fatalf("X empty-body photo post Title = %q, want %q", metaXPhoto.Title, xPhotoTitle)
	}

	// 2. X media-only single video post: fallback Title="X 视频 <id>", Desc="" -> Text must remain "".
	const xVidID = "1000000000000009002"
	xVidTitle := "X 视频 " + xVidID
	xPlanner.setPlan(xVidID, func(_ context.Context, _ int) (WorkDownloadPlan, error) {
		return WorkDownloadPlan{
			Site:         site.X,
			ItemKey:      "x:dynamic:" + xVidID,
			TargetID:     xVidID,
			Kind:         "single_mp4",
			CanonicalURL: "https://x.com/synth_creator/status/" + xVidID,
			AuthorUID:    "1000000000000009099",
			AuthorName:   "合成X作者",
			Title:        xVidTitle,
			Desc:         "",
			PubTs:        1763800200,
			DurationSec:  2,
			Width:        640,
			Height:       360,
			MediaID:      "7_synth_vid01",
			AssetIDs:     []string{"7_synth_vid01"},
			VideoURLs:    []string{vidURL},
			CoverURLs:    []string{imgURL},
			Transport:    localhostTransport(site.X),
		}, nil
	})
	tkXVid, err := mgr.EnqueueXWork(context.Background(), XWorkEnqueueRequest{TargetID: xVidID})
	if err != nil {
		t.Fatalf("EnqueueXWork(video): %v", err)
	}
	if done := waitForTaskTerminal(t, mgr, tkXVid.TaskID, 30*time.Second); done.Status != "completed" {
		t.Fatalf("X video task status=%s err=%s", done.Status, done.ErrorMessage)
	}
	metaXVid, ok, err := libStore.GetItem("x:dynamic:" + xVidID)
	if err != nil || !ok {
		t.Fatalf("GetItem(x video): ok=%v err=%v", ok, err)
	}
	if metaXVid.Text != "" || metaXVid.Desc != "" {
		t.Fatalf("X empty-body video post polluted Text/Desc: text=%q desc=%q", metaXVid.Text, metaXVid.Desc)
	}
	if metaXVid.Title != xVidTitle {
		t.Fatalf("X empty-body video post Title = %q, want %q", metaXVid.Title, xVidTitle)
	}

	// 3. Weibo media-only photo post: fallback Title="微博 <id>", Desc="" -> Text must remain "".
	const wbID = "5090000000009003"
	wbTitle := "微博 " + wbID
	wbPlanner.setPlan(wbID, func(_ context.Context, _ int) (WorkDownloadPlan, error) {
		return WorkDownloadPlan{
			Site:         site.Weibo,
			ItemKey:      "weibo:dynamic:" + wbID,
			TargetID:     wbID,
			Kind:         "note",
			CanonicalURL: "https://weibo.com/510099/" + wbID,
			AuthorUID:    "510099",
			AuthorName:   "合成微博作者",
			Title:        wbTitle,
			Desc:         "",
			PubTs:        1763800300,
			AssetIDs:     []string{"005XsynthImg01"},
			Pages: []PlannedNotePage{
				{Index: 1, Kind: "image", MediaID: "005XsynthImg01", ImageURLs: []string{imgURL}, Width: 800, Height: 600},
			},
			Transport: localhostTransport(site.Weibo),
		}, nil
	})
	tkWB, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{TargetID: wbID, Kind: "dynamic"})
	if err != nil {
		t.Fatalf("EnqueueWeiboWork: %v", err)
	}
	if done := waitForTaskTerminal(t, mgr, tkWB.TaskID, 30*time.Second); done.Status != "completed" {
		t.Fatalf("Weibo photo task status=%s err=%s", done.Status, done.ErrorMessage)
	}
	metaWB, ok, err := libStore.GetItem("weibo:dynamic:" + wbID)
	if err != nil || !ok {
		t.Fatalf("GetItem(weibo): ok=%v err=%v", ok, err)
	}
	if metaWB.Text != "" || metaWB.Desc != "" {
		t.Fatalf("Weibo empty-body post polluted Text/Desc: text=%q desc=%q", metaWB.Text, metaWB.Desc)
	}
	if metaWB.Title != wbTitle {
		t.Fatalf("Weibo empty-body post Title = %q, want %q", metaWB.Title, wbTitle)
	}

	// 4. Douyin media-only note: fallback Title="抖音图文 <id>", Desc="" -> Text must remain "".
	const dyID = "7320000000009004"
	dyTitle := "抖音图文 " + dyID
	dyPlanner.setPlan(dyID, func(_ context.Context, _ int) (WorkDownloadPlan, error) {
		return WorkDownloadPlan{
			Site:         site.Douyin,
			ItemKey:      "douyin:dynamic:" + dyID,
			TargetID:     dyID,
			Kind:         "note",
			CanonicalURL: "https://www.douyin.com/note/" + dyID,
			AuthorUID:    "MS4wLjABAAAA_synth_dy9004",
			AuthorName:   "合成抖音作者",
			Title:        dyTitle,
			Desc:         "",
			PubTs:        1763800400,
			AssetIDs:     []string{"dy_synth_uri_01"},
			Pages: []PlannedNotePage{
				{Index: 1, Kind: "image", MediaID: "dy_synth_uri_01", ImageURLs: []string{imgURL}, Width: 800, Height: 600},
			},
			Transport: localhostTransport(site.Douyin),
		}, nil
	})
	tkDY, err := mgr.EnqueueDouyinWork(context.Background(), DouyinWorkEnqueueRequest{AwemeID: dyID})
	if err != nil {
		t.Fatalf("EnqueueDouyinWork: %v", err)
	}
	if done := waitForTaskTerminal(t, mgr, tkDY.TaskID, 30*time.Second); done.Status != "completed" {
		t.Fatalf("Douyin note task status=%s err=%s", done.Status, done.ErrorMessage)
	}
	metaDY, ok, err := libStore.GetItem("douyin:dynamic:" + dyID)
	if err != nil || !ok {
		t.Fatalf("GetItem(douyin): ok=%v err=%v", ok, err)
	}
	if metaDY.Text != "" || metaDY.Desc != "" {
		t.Fatalf("Douyin empty-body note polluted Text/Desc: text=%q desc=%q", metaDY.Text, metaDY.Desc)
	}
	if metaDY.Title != dyTitle {
		t.Fatalf("Douyin empty-body note Title = %q, want %q", metaDY.Title, dyTitle)
	}
}

func TestRecacheStripsLegacySyntheticPlaceholderTextAndPreservesRealText(t *testing.T) {
	t.Parallel()
	jpegPayload := syntheticJPEGMini()
	mux := http.NewServeMux()
	mux.HandleFunc("/media/img.jpg", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg")
		w.Header().Set("Content-Length", strconv.Itoa(len(jpegPayload)))
		_, _ = w.Write(jpegPayload)
	})
	mgr, libStore, srv, _, _ := setupDouyinDownloadTestEnv(t, mux, 2)
	xPlanner := newFakeGenericWorkPlanner(site.X)
	mgr.RegisterWorkPlanner(xPlanner)
	imgURL := srv.URL + "/media/img.jpg"

	// 1. Legacy cached X photo item with synthetic placeholder Text="X 帖子 <id>", Desc="".
	const legacyID = "1000000000000009010"
	legacyDir := filepath.Join(libStore.CacheDir(), "x", "1000000000000009099", "posts", legacyID)
	if err := os.MkdirAll(filepath.Join(legacyDir, "images"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(legacyDir, "images", "01.jpg"), jpegPayload, 0o600); err != nil {
		t.Fatal(err)
	}
	legacyMeta, err := libStore.SaveItem(legacyDir, library.ItemMetadata{
		Version:              1,
		ID:                   "dynamic:" + legacyID,
		Site:                 "x",
		Kind:                 "dynamic",
		Status:               "complete",
		Title:                "X 帖子 " + legacyID,
		Desc:                 "",
		Text:                 "X 帖子 " + legacyID,
		URL:                  "https://x.com/synth_creator/status/" + legacyID,
		PubTs:                1763801000,
		CacheStandardVersion: 0,
		Author:               library.ItemAuthor{Site: "x", UID: "1000000000000009099", Name: "合成X作者"},
		Media: []library.MediaFile{
			{Role: "image", Path: "images/01.jpg", Bytes: int64(len(jpegPayload)), Width: 1, Height: 1},
		},
		NotePages: []library.NotePageRecord{
			{Index: 1, Kind: "image", Image: "images/01.jpg", Width: 1, Height: 1},
		},
	})
	if err != nil {
		t.Fatalf("SaveItem(legacy X): %v", err)
	}

	planEmpty := WorkDownloadPlan{
		Site:         site.X,
		ItemKey:      "x:dynamic:" + legacyID,
		TargetID:     legacyID,
		Kind:         "dynamic",
		CanonicalURL: "https://x.com/synth_creator/status/" + legacyID,
		AuthorUID:    "1000000000000009099",
		AuthorName:   "合成X作者",
		Title:        "X 帖子 " + legacyID,
		Desc:         "",
		PubTs:        1763801000,
		AssetIDs:     []string{"3_synth_legacy01"},
		Pages: []PlannedNotePage{
			{Index: 1, Kind: "image", MediaID: "3_synth_legacy01", ImageURLs: []string{imgURL}, Width: 1, Height: 1},
		},
		Transport: localhostTransport(site.X),
	}

	// classifyWorkPlanVsLocal must treat synthetic placeholder local text as "" and NOT flag a conflict.
	if notice, isConflict, degErr := classifyWorkPlanVsLocal(legacyMeta, planEmpty, legacyMeta.ItemKey, legacyID, nil); degErr != nil || isConflict {
		t.Fatalf("classifyWorkPlanVsLocal(legacy placeholder vs empty): isConflict=%v notice=%+v err=%v", isConflict, notice, degErr)
	}

	// Re-caching via EnqueueXWork (standard non-force path) must NOT trigger conflict AND must clear meta.Text -> "".
	var conflicts []ConflictNotice
	mgr.SetConflictHandler(func(n ConflictNotice) {
		conflicts = append(conflicts, n)
	})
	xPlanner.setPlan(legacyID, func(_ context.Context, _ int) (WorkDownloadPlan, error) {
		return planEmpty, nil
	})
	tkClean, err := mgr.EnqueueXWork(context.Background(), XWorkEnqueueRequest{TargetID: legacyID, Source: "queue"})
	if err != nil {
		t.Fatalf("EnqueueXWork(recache legacy): %v", err)
	}
	if done := waitForTaskTerminal(t, mgr, tkClean.TaskID, 30*time.Second); done.Status != "completed" {
		t.Fatalf("recache legacy status=%s err=%s", done.Status, done.ErrorMessage)
	}
	if len(conflicts) != 0 {
		t.Fatalf("expected 0 conflicts recaching legacy placeholder item, got %+v", conflicts)
	}
	cleaned, ok, err := libStore.GetItem(legacyMeta.ItemKey)
	if err != nil || !ok {
		t.Fatalf("GetItem(cleaned): ok=%v err=%v", ok, err)
	}
	if cleaned.Text != "" || cleaned.Desc != "" {
		t.Fatalf("recache preserved synthetic placeholder instead of clearing: text=%q desc=%q", cleaned.Text, cleaned.Desc)
	}

	// 2. Real non-placeholder previous.Text must still be monotonically preserved by preserveMonotonicText.
	const realID = "1000000000000009011"
	realPrev := library.ItemMetadata{
		Site:  "x",
		Kind:  "dynamic",
		RawID: realID,
		Title: "真实原创正文",
		Text:  "真实原创正文",
		Desc:  "",
	}
	if got := preserveMonotonicText(library.EffectiveBodyText(realPrev), "", false); got != "真实原创正文" {
		t.Fatalf("preserveMonotonicText lost real body text: got %q", got)
	}
	fakePrev := library.ItemMetadata{
		Site:  "x",
		Kind:  "dynamic",
		RawID: realID,
		Title: "X 帖子 " + realID,
		Text:  "X 帖子 " + realID,
		Desc:  "",
	}
	if got := preserveMonotonicText(library.EffectiveBodyText(fakePrev), "", false); got != "" {
		t.Fatalf("preserveMonotonicText kept synthetic placeholder: got %q", got)
	}
}

func TestBilibiliDynamicDuplicateLocalVideosDeduplicatedInConflictCheck(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "item.json"), []byte(`{"version":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	localDyn := library.ItemMetadata{
		Site:                 "bilibili",
		Kind:                 "dynamic",
		ID:                   "dynamic:9900000001",
		RawID:                "9900000001",
		ItemKey:              "bilibili:dynamic:9900000001",
		Status:               "complete",
		Title:                "转发动态标题",
		Text:                 "转发动态正文",
		ItemDir:              dir,
		CacheStandardVersion: library.BilibiliDynamicStandardVersion,
		Videos:               []string{"video:BV1SYN900001", "video:BV1SYN900001"},
	}
	dynSame := bilibili.DynamicItem{
		ID:     "9900000001",
		Title:  "转发动态标题",
		Text:   "转发动态正文",
		Videos: []bilibili.DynamicVideoRef{{BVID: "BV1SYN900001"}},
	}

	// 1. Legacy duplicate local.Videos ["video:BV1SYN900001", "video:BV1SYN900001"] vs deduplicated remote ["video:BV1SYN900001"] -> NO conflict.
	if notice, isConflict, err := classifyBilibiliDynamicVsLocal(localDyn, dynSame, []string{"video:BV1SYN900001"}, nil); err != nil || isConflict {
		t.Fatalf("duplicate local.Videos triggered false conflict: isConflict=%v notice=%+v err=%v", isConflict, notice, err)
	}

	// 2. Below standard version: adding a 2nd distinct remote video is recognized as safe superset enrichment.
	localLegacyStd := localDyn
	localLegacyStd.CacheStandardVersion = 1
	if !isSafeBilibiliDynamicSupersetEnrichment(localLegacyStd, nil, nil, []string{"video:BV1SYN900001", "video:BV1SYN900002"}) {
		t.Fatal("expected safe superset enrichment when adding 2nd unique video over deduplicated legacy local.Videos")
	}

	// 3. Genuine video replacement still triggers ConflictReasonMedia with deduplicated LocalSummary count (1 video, not 2).
	dynChanged := dynSame
	dynChanged.Videos = []bilibili.DynamicVideoRef{{BVID: "BV1SYN900002"}}
	notice, isConflict, err := classifyBilibiliDynamicVsLocal(localDyn, dynChanged, []string{"video:BV1SYN900002"}, nil)
	if err != nil || !isConflict || notice.ReasonKind != ConflictReasonMedia {
		t.Fatalf("genuine video replacement must conflict: isConflict=%v notice=%+v err=%v", isConflict, notice, err)
	}
	if notice.LocalSummary != "已缓存 0 张图、1 个视频" {
		t.Fatalf("LocalSummary = %q, want deduplicated 1 video count", notice.LocalSummary)
	}
}
