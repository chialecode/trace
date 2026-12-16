package download

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/storage"
)

func TestTaskFileLedgerOwnsRelAndBaseMatrix(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dynDir := filepath.Join(root, "bilibili", "1001", "dynamics", "55001")
	vidDir := filepath.Join(root, "bilibili", "1001", "videos", "BV1ledger001")
	otherDir := filepath.Join(root, "bilibili", "1001", "videos", "BV1other002")

	var nilTask *Task
	if nilTask.fileLedger().ownsRel(vidDir, "P01.mp4") {
		t.Fatal("nil task must never report ownership")
	}
	if nilTask.fileLedger().ownsFileOrBase(vidDir, "P01.mp4", "P01.mp4") {
		t.Fatal("nil task must never report ownsFileOrBase")
	}

	// Self task with Owned flag, legacy hash/checkpoint ownership, and unowned waiting row.
	self := &Task{
		ItemDir: vidDir,
		Files: []TaskFileProgress{
			{Path: "P01.mp4.part", Status: "waiting", Owned: true},
			{Path: "P02.mp4", Status: "completed", SHA256: "abc123"},
			{Path: "P03.mp4", Status: "downloading", DownloadedBytes: 64, TotalBytes: 128},
			{Path: "P04.mp4", Status: "waiting", Owned: false},
			{Path: "cross.mp4", Status: "waiting", Owned: true, ItemDir: otherDir},
		},
	}
	if !self.fileLedger().ownsRel(vidDir, "P01.mp4") {
		t.Fatal("expected .part identity match for owned P01.mp4")
	}
	if !self.fileLedger().ownsRel(vidDir+string(filepath.Separator)+".", "P02.mp4") {
		t.Fatal("expected legacy SHA256 row to grant ownership with cleaned dir")
	}
	if !self.fileLedger().ownsRel(vidDir, "P03.mp4") {
		t.Fatal("expected legacy downloaded checkpoint row to grant ownership")
	}
	if self.fileLedger().ownsRel(vidDir, "P04.mp4") {
		t.Fatal("unowned waiting row must not grant ownership")
	}
	if self.fileLedger().ownsRel(vidDir, "cross.mp4") {
		t.Fatal("entry scoped to otherDir must not grant ownership in vidDir")
	}
	if !self.fileLedger().ownsRel(otherDir, "cross.mp4") {
		t.Fatal("entry scoped to otherDir should grant ownership in otherDir")
	}
	if self.fileLedger().ownsRel(otherDir, "P01.mp4") {
		t.Fatal("entry inheriting vidDir must not grant ownership in otherDir")
	}
	if !self.fileLedger().ownsFileOrBase(vidDir, "P01.mp4"+stageSuffix, "P01.mp4") {
		t.Fatal("expected staging file to inherit ownership from owned baseRel")
	}
	if self.fileLedger().ownsRel("", "P01.mp4") {
		t.Fatal("non-empty task ItemDir must not match empty targetDir")
	}

	// Empty task ItemDir + empty file ItemDir allows direct self match (unit/early claim path).
	unrooted := &Task{
		Files: []TaskFileProgress{{Path: "cover.jpg", Status: "waiting", Owned: true}},
	}
	if !unrooted.fileLedger().ownsRel(vidDir, "cover.jpg") {
		t.Fatal("expected unrooted self entry to match targetDir")
	}

	// Linked-video subtask consulting ProgressOwner with ProgressPrefix and explicit ItemDir.
	owner := &Task{
		TaskID:  "dl-dyn-1",
		ItemDir: dynDir,
		Files: []TaskFileProgress{
			{Path: "cover.jpg", Status: "completed", Owned: true},
			{Path: "videos/BV1ledger001/.trace-P01.video-80-7.m4s.part", ItemDir: vidDir, Status: "downloading", Owned: true},
			{Path: "videos/BV1ledger001/.trace-P01.audio-30280.m4s", ItemDir: otherDir, Status: "downloading", Owned: true},
			{Path: "videos/BV1ledger001/unowned.m4s", ItemDir: vidDir, Status: "waiting", Owned: false},
			{Path: "videos/BV1other002/.trace-P01.video-80-7.m4s", ItemDir: vidDir, Status: "downloading", Owned: true},
		},
	}
	linkedChild := &Task{
		ItemDir:        vidDir,
		ProgressOwner:  owner,
		ProgressPrefix: "videos/BV1ledger001/",
	}
	if !linkedChild.fileLedger().ownsRel(vidDir, ".trace-P01.video-80-7.m4s") {
		t.Fatal("expected linked subtask to recognize prefixed owned file on ProgressOwner")
	}
	if linkedChild.fileLedger().ownsRel(vidDir, ".trace-P01.audio-30280.m4s") {
		t.Fatal("ProgressOwner row with mismatched ItemDir must not match vidDir")
	}
	if linkedChild.fileLedger().ownsRel(vidDir, "unowned.m4s") {
		t.Fatal("unowned ProgressOwner row must not grant ownership")
	}
	if linkedChild.fileLedger().ownsRel(vidDir, "cover.jpg") {
		t.Fatal("unprefixed dynamic cover.jpg must not match linked-video child")
	}

	// Upgrade child subtask (empty ProgressPrefix) inherits ProgressOwner.ItemDir when file.ItemDir == "".
	upgradeOwner := &Task{
		TaskID:  "dl-upg-1",
		ItemDir: vidDir,
		Files:   []TaskFileProgress{{Path: "cover.jpg", Status: "completed", Owned: true}},
	}
	upgradeChild := &Task{
		ItemDir:       vidDir,
		ProgressOwner: upgradeOwner,
	}
	if !upgradeChild.fileLedger().ownsRel(vidDir, "cover.jpg") {
		t.Fatal("expected upgrade child to inherit ProgressOwner.ItemDir ownership")
	}

	// isOwnedImageCandidate uses the same unified ledger rules (owner ItemDir fallback & cross-dir guard).
	var diskMedia []library.MediaFile
	diskLoaded := true
	if !isOwnedImageCandidate(upgradeChild, vidDir, library.ItemMetadata{}, false, "cover.jpg", &diskMedia, &diskLoaded) {
		t.Fatal("isOwnedImageCandidate must recognize ProgressOwner.ItemDir fallback")
	}
	if isOwnedImageCandidate(self, otherDir, library.ItemMetadata{}, false, "P01.mp4", &diskMedia, &diskLoaded) {
		t.Fatal("isOwnedImageCandidate must reject task file belonging to a different ItemDir")
	}

	// Self-referential ProgressOwner cycle guard must not hang.
	cyclic := &Task{ItemDir: vidDir, Files: []TaskFileProgress{{Path: "x.mp4", Owned: false}}}
	cyclic.ProgressOwner = cyclic
	if cyclic.fileLedger().ownsRel(vidDir, "x.mp4") {
		t.Fatal("cyclic unowned task must return false without hanging")
	}
}

func TestTaskFileLedgerOwnedMatchingRelsDeduplicatesAndRequiresDir(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	vidDir := filepath.Join(root, "bilibili", "1001", "videos", "BV1match001")
	otherDir := filepath.Join(root, "bilibili", "1001", "videos", "BV1match002")

	owner := &Task{
		TaskID:  "dl-owner",
		ItemDir: filepath.Join(root, "bilibili", "1001", "dynamics", "88001"),
		Files: []TaskFileProgress{
			{Path: "videos/BV1match001/" + storage.TempPrefix + "P01.video-80-7.m4s.part", ItemDir: vidDir, Owned: true},
			{Path: "videos/BV1match001/" + storage.TempPrefix + "P01.audio-30280.m4s", ItemDir: vidDir, Owned: true},
			{Path: "videos/BV1match001/" + storage.TempPrefix + "P01.other-dir.m4s", ItemDir: otherDir, Owned: true},
			{Path: "videos/BV1match001/" + storage.TempPrefix + "P01.unowned.m4s", ItemDir: vidDir, Owned: false},
			{Path: "videos/BV1match002/" + storage.TempPrefix + "P01.wrong-prefix.m4s", ItemDir: vidDir, Owned: true},
		},
	}
	child := &Task{
		ItemDir:        vidDir,
		ProgressOwner:  owner,
		ProgressPrefix: "videos/BV1match001/",
		Files: []TaskFileProgress{
			{Path: storage.TempPrefix + "P01.video-80-7.m4s", Owned: true},
			{Path: storage.TempPrefix + "P02.video-80-7.m4s", Owned: true},
			{Path: "P01.mp4", Owned: true},
		},
	}

	page1Prefix := storage.TempPrefix + "P01."
	got := child.fileLedger().ownedMatchingRels(vidDir, func(rel string) bool {
		return isTempStagingPath(rel) && strings.HasPrefix(rel, page1Prefix)
	})
	want := []string{
		storage.TempPrefix + "P01.video-80-7.m4s",
		storage.TempPrefix + "P01.audio-30280.m4s",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ownedMatchingRels = %v, want %v", got, want)
	}

	// Empty task ItemDir + empty file ItemDir must NEVER match strict ownedMatchingRels.
	unrooted := &Task{Files: []TaskFileProgress{{Path: storage.TempPrefix + "P01.video-80-7.m4s", Owned: true}}}
	if gotUnrooted := unrooted.fileLedger().ownedMatchingRels(vidDir, nil); len(gotUnrooted) != 0 {
		t.Fatalf("strict ownedMatchingRels must skip empty effective dirs, got %v", gotUnrooted)
	}
	if gotEmptyTarget := child.fileLedger().ownedMatchingRels("", nil); len(gotEmptyTarget) != 0 {
		t.Fatalf("ownedMatchingRels with empty itemDir must return nil, got %v", gotEmptyTarget)
	}
}

func TestTaskFileLedgerSiblingOwnershipAndPrefixGuard(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dynDir := filepath.Join(root, "bilibili", "1001", "dynamics", "77001")
	vidDir := filepath.Join(root, "bilibili", "1001", "videos", "BV1sib001")
	fwdDir := filepath.Join(root, "bilibili", "2002", "forwards", "BV1sib001-fwd")

	sibDyn := Task{
		TaskID:  "dl-sib-dyn",
		Kind:    "dynamic",
		ItemDir: dynDir,
		Files: []TaskFileProgress{
			{Path: "videos/BV1sib001/P01.mp4.part", ItemDir: vidDir, Owned: true},
			{Path: "videos/BV1sib001/P02.mp4", ItemDir: fwdDir, Owned: true},
			{Path: "videos/../P03.mp4", ItemDir: vidDir, Owned: true},
			{Path: "videos/BV1sib001/P04.mp4", ItemDir: vidDir, Owned: false},
		},
	}

	if !sibDyn.fileLedger().hasOwnedPrefix("videos/BV1sib001/") {
		t.Fatal("expected hasOwnedPrefix to match owned linked video prefix")
	}
	if sibDyn.fileLedger().hasOwnedPrefix("videos/BV1other/") {
		t.Fatal("hasOwnedPrefix must not match absent prefix")
	}
	if !siblingTaskOwnsFile(sibDyn, vidDir, "P01.mp4", "") {
		t.Fatal("expected sibling dynamic to own P01.mp4 via videos/BV1sib001/ prefix")
	}
	if !siblingTaskOwnsFile(sibDyn, vidDir, "P01.mp4"+stageSuffix, "P01.mp4") {
		t.Fatal("expected sibling dynamic to match staging baseRel P01.mp4")
	}
	if !siblingTaskOwnsFile(sibDyn, fwdDir, "P02.mp4", "") {
		t.Fatal("expected sibling dynamic to match forwarded dir via stripLinkedTaskProgressPrefix")
	}
	if siblingTaskOwnsFile(sibDyn, vidDir, "P03.mp4", "") {
		t.Fatal("traversal segment videos/../ must never match sibling ownership")
	}
	if siblingTaskOwnsFile(sibDyn, vidDir, "P04.mp4", "") {
		t.Fatal("unowned row must never match sibling ownership")
	}

	emptyDirSib := Task{
		TaskID: "dl-sib-empty",
		Files:  []TaskFileProgress{{Path: "P01.mp4", Owned: true}},
	}
	if siblingTaskOwnsFile(emptyDirSib, vidDir, "P01.mp4", "") {
		t.Fatal("sibling row without ItemDir must never claim ownership of another directory")
	}
}

func TestTaskFileLedgerProgressMutationsAndMergeIntoOwner(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	itemDir := filepath.Join(root, "weibo", "1001", "posts", "50001")
	stageDir := filepath.Join(itemDir, library.SwapStageDirPrefix+"abc123")
	vidDir := filepath.Join(root, "bilibili", "1001", "videos", "BV1merge001")

	// 1. resetFile & removeTemp propagate across ProgressOwner with ProgressPrefix and sync stage totals.
	owner := &Task{
		TaskID:  "dl-parent",
		ItemDir: itemDir,
		Files: []TaskFileProgress{
			{Role: "image", Path: "images/01.jpg", Status: "completed", DownloadedBytes: 100, TotalBytes: 100},
			{Role: "image", Path: "images/02.img", Status: "downloading", DownloadedBytes: 50, TotalBytes: 200, SpeedBps: 1024},
			{Role: "image", Path: library.SwapStageDirPrefix + "old/junk.jpg", Status: "waiting"},
		},
	}
	stageSub := &Task{
		ItemDir:       stageDir,
		ProgressOwner: owner,
		Files: []TaskFileProgress{
			{Role: "image", Path: "images/01.jpg", Status: "completed", DownloadedBytes: 100, TotalBytes: 100},
			{Role: "image", Path: "images/02.img", Status: "downloading", DownloadedBytes: 50, TotalBytes: 200, SpeedBps: 1024},
		},
	}
	stageSub.fileLedger().resetFile("images/02.img")
	if stageSub.Files[1].Status != "waiting" || stageSub.Files[1].DownloadedBytes != 0 || stageSub.Files[1].SpeedBps != 0 {
		t.Fatalf("resetFile did not reset stageSub row: %+v", stageSub.Files[1])
	}
	if owner.Files[1].Status != "waiting" || owner.Files[1].DownloadedBytes != 0 || owner.Files[1].SpeedBps != 0 {
		t.Fatalf("resetFile did not reset owner row: %+v", owner.Files[1])
	}
	if owner.BytesDownloaded != stageSub.BytesDownloaded || owner.Progress != stageSub.Progress {
		t.Fatalf("resetFile did not sync stage totals to owner: owner=(%d,%.2f) sub=(%d,%.2f)",
			owner.BytesDownloaded, owner.Progress, stageSub.BytesDownloaded, stageSub.Progress)
	}

	stageSub.fileLedger().setError("image", "images/02.jpg", "failed https://wx1.sinaimg.cn/secret?token=abc")
	if stageSub.Files[len(stageSub.Files)-1].Status != "failed" || strings.Contains(stageSub.Files[len(stageSub.Files)-1].Error, "token=abc") {
		t.Fatalf("setError did not sanitize error: %+v", stageSub.Files[len(stageSub.Files)-1])
	}
	if owner.Progress != stageSub.Progress {
		t.Fatalf("setError did not sync stage progress to owner: owner=%.2f sub=%.2f", owner.Progress, stageSub.Progress)
	}

	stageSub.fileLedger().removeTemp("images/02.img")
	for _, f := range owner.Files {
		if f.Path == "images/02.img" || isStageSubpath(f.Path) {
			t.Fatalf("removeTemp left stale temp or stage row on owner: %+v", f)
		}
	}

	// 2. mergeIntoOwner for stage subtask strips temp/stage rows and cleans logical paths.
	stageSub.Files = append(stageSub.Files,
		TaskFileProgress{Role: "video", Path: "video.mp4.part", Status: "waiting"},
		TaskFileProgress{Role: "video", Path: "video.mp4" + stageSuffix, Status: "downloading", Owned: true},
		TaskFileProgress{Role: "cover", Path: "cover.jpg.part", Status: "completed", DownloadedBytes: 300, TotalBytes: 300, Owned: true},
	)
	stageSub.Attempts = []TaskAttempt{{File: "cover.jpg", Attempt: 1}}
	mergedOwner := stageSub.fileLedger().mergeIntoOwner()
	if mergedOwner != owner {
		t.Fatalf("mergeIntoOwner returned %v, want owner", mergedOwner)
	}
	var sawCleanCover bool
	for _, f := range owner.Files {
		if isTempStagingPath(f.Path) || isStageSubpath(f.Path) || strings.HasSuffix(f.Path, storage.TempSuffix) {
			t.Fatalf("stage mergeIntoOwner leaked temp/stage row onto owner: %+v", f)
		}
		if f.Path == "cover.jpg" {
			sawCleanCover = true
			if f.ItemDir != "" || f.Owned {
				t.Fatalf("stage mergeIntoOwner must clear ItemDir/Owned on merged row: %+v", f)
			}
		}
	}
	if !sawCleanCover {
		t.Fatalf("stage mergeIntoOwner missing logical cover.jpg row: %+v", owner.Files)
	}
	if len(owner.Attempts) != 1 || owner.Attempts[0].File != "cover.jpg" {
		t.Fatalf("mergeIntoOwner did not copy Attempts: %+v", owner.Attempts)
	}

	// 3. mergeIntoOwner for live linked-video subtask preserves ProgressPrefix, ItemDir, and Owned flag (#466).
	dynOwner := &Task{TaskID: "dl-dyn-merge", ItemDir: filepath.Join(root, "bilibili", "1001", "dynamics", "99001")}
	linkedSub := &Task{
		ItemDir:         vidDir,
		ProgressOwner:   dynOwner,
		ProgressPrefix:  "videos/BV1merge001/",
		BytesDownloaded: 512,
		TotalBytes:      1024,
		Progress:        0.5,
		Files: []TaskFileProgress{
			{Role: "video_stream", Path: storage.TempPrefix + "P01.video-80-7.m4s", Status: "downloading", DownloadedBytes: 512, TotalBytes: 1024, Owned: true},
		},
	}
	if got := linkedSub.fileLedger().mergeIntoOwner(); got != dynOwner {
		t.Fatalf("linked mergeIntoOwner returned %v, want dynOwner", got)
	}
	if len(dynOwner.Files) != 1 {
		t.Fatalf("expected 1 merged file on dynOwner, got %+v", dynOwner.Files)
	}
	gotFile := dynOwner.Files[0]
	if gotFile.Path != "videos/BV1merge001/"+storage.TempPrefix+"P01.video-80-7.m4s" || gotFile.ItemDir != vidDir || !gotFile.Owned {
		t.Fatalf("linked mergeIntoOwner lost prefix/ItemDir/Owned: %+v", gotFile)
	}
	if dynOwner.BytesDownloaded != 512 || dynOwner.TotalBytes != 1024 || dynOwner.Progress != 0.5 {
		t.Fatalf("linked mergeIntoOwner did not propagate progress: %+v", dynOwner)
	}
}

func TestTaskFileLedgerInheritRetryableFiles(t *testing.T) {
	t.Parallel()
	dirA := t.TempDir()
	dirB := t.TempDir()

	ownedRel := storage.TempPrefix + "P01.video-80-7.m4s"
	if err := os.WriteFile(filepath.Join(dirA, ownedRel+".part"), []byte("partial"), 0o600); err != nil {
		t.Fatal(err)
	}
	otherRel := storage.TempPrefix + "P01.video-64-7.m4s"
	if err := os.WriteFile(filepath.Join(dirB, otherRel+".part"), []byte("other"), 0o600); err != nil {
		t.Fatal(err)
	}

	prior := []Task{
		{
			Status:  "failed",
			ItemDir: dirA,
			Files: []TaskFileProgress{
				{Path: ownedRel, Status: "downloading", Owned: true},
				{Path: "missing.mp4", Status: "downloading", Owned: true},
				{Path: "unowned.mp4", Status: "waiting", Owned: false},
			},
		},
		{
			Status:  "failed",
			ItemDir: dirB,
			Files:   []TaskFileProgress{{Path: otherRel, Status: "downloading", Owned: true}},
		},
	}

	next := Task{}
	kept, inherited := next.fileLedger().inheritRetryableFiles(prior)
	if !inherited {
		t.Fatal("expected inheritRetryableFiles to inherit owned on-disk checkpoint")
	}
	if !sameTaskDir(next.ItemDir, dirA) {
		t.Fatalf("expected next.ItemDir = %q, got %q", dirA, next.ItemDir)
	}
	if len(next.Files) != 1 || next.Files[0].Path != ownedRel || !kept[taskFileIdentity(ownedRel)] {
		t.Fatalf("unexpected inherited files=%+v kept=%+v", next.Files, kept)
	}
}

func TestAdoptLegacyNamePreservesRunningStatusAndSupplementStatusGuard(t *testing.T) {
	t.Parallel()
	mgr, lib, _ := setupDownloadEnv(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}), 1)

	// 1. adoptLegacyName uses saveRunningTaskProgress so premature in-memory Status="partial"
	// never flips download_tasks out of "running" (#443 invariant).
	itemDir := t.TempDir()
	oldRel := "P01.video-80-7.m4s"
	newRel := storage.TempPrefix + oldRel
	if err := os.WriteFile(filepath.Join(itemDir, oldRel+".part"), []byte("resume-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	task, err := mgr.enqueueSingleTask(Task{
		Site:     "bilibili",
		Kind:     "video",
		TargetID: "BV1adopt001",
		ItemDir:  itemDir,
		Files:    []TaskFileProgress{{Path: oldRel, Status: "downloading", Owned: true}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.db.Exec(`UPDATE download_tasks SET status = 'running' WHERE task_id = ?`, task.TaskID); err != nil {
		t.Fatal(err)
	}
	task.Status = "partial"
	task.ErrorMessage = "premature status"
	mgr.adoptLegacyName(&task, itemDir, oldRel, newRel)

	if _, statErr := os.Stat(filepath.Join(itemDir, newRel+".part")); statErr != nil {
		t.Fatalf("adoptLegacyName did not rename legacy .part file: %v", statErr)
	}
	if task.Files[0].Path != newRel {
		t.Fatalf("adoptLegacyName did not update task.Files path: %+v", task.Files)
	}
	if task.Status != "partial" {
		t.Fatalf("adoptLegacyName unexpectedly mutated caller in-memory status to %q", task.Status)
	}
	row, ok, err := mgr.GetTask(task.TaskID)
	if err != nil || !ok {
		t.Fatalf("GetTask after adoptLegacyName: ok=%v err=%v", ok, err)
	}
	if row.Status != "running" {
		t.Fatalf("adoptLegacyName flipped SQLite status to %q, want running", row.Status)
	}
	if len(row.Files) != 1 || row.Files[0].Path != newRel {
		t.Fatalf("adoptLegacyName did not persist renamed path: %+v", row.Files)
	}

	// 2. executeSupplementTask leaves t.Status untouched when canceled/errored even if meta.Missing is non-empty.
	vidDir := filepath.Join(lib.CacheDir(), "bilibili", "1001", "videos", "BV1supp001")
	if err := os.MkdirAll(vidDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vidDir, "P01.mp4"), []byte("mp4"), 0o600); err != nil {
		t.Fatal(err)
	}
	item, err := lib.SaveItem(vidDir, library.ItemMetadata{
		Site:    "bilibili",
		Kind:    "video",
		ID:      "BV1supp001",
		Status:  "partial",
		Parts:   []library.VideoPartRecord{{CID: 11, Page: 1, Duration: 1, File: "P01.mp4"}},
		Media:   []library.MediaFile{{Role: "video", Path: "P01.mp4"}},
		Missing: []library.MissingRecord{{Item: "P01.danmaku.xml", Reason: "network"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	suppTask := Task{TaskID: "supp-cancel", Site: "bilibili", Kind: "supplement", TargetID: item.RawID, Status: "running"}
	if err := mgr.executeSupplementTask(canceledCtx, &suppTask); err == nil {
		t.Fatal("expected canceled executeSupplementTask to return error")
	}
	if suppTask.Status != "running" {
		t.Fatalf("canceled executeSupplementTask mutated in-memory Status to %q, want running", suppTask.Status)
	}
}

func TestRecalculateTaskProgressUnknownSizeActiveFileNotClampedTo99(t *testing.T) {
	t.Parallel()
	// Regression: completed cover.jpg (67 KB) + active video.mp4 (0/0 before first
	// segment arrives) must NOT jump to 99%; once video bytes & total arrive it
	// tracks the true combined byte ratio smoothly.
	tk := Task{
		Files: []TaskFileProgress{
			{Role: "cover", Path: "cover.jpg", Status: "completed", DownloadedBytes: 67305, TotalBytes: 67305},
			{Role: "video", Path: "video.mp4", Status: "downloading", DownloadedBytes: 0, TotalBytes: 0},
		},
	}
	recalculateTaskProgress(&tk)
	if tk.Progress > 0.5001 {
		t.Fatalf("unknown-size active video alongside completed cover jumped to %.4f, want <= 0.50", tk.Progress)
	}

	tk.Files[1].DownloadedBytes = 10 << 20
	tk.Files[1].TotalBytes = 100 << 20
	recalculateTaskProgress(&tk)
	if tk.Progress < 0.09 || tk.Progress > 0.12 {
		t.Fatalf("known-size active video progress = %.4f, want ~0.10", tk.Progress)
	}

	// Stage subtask live SpeedBps and PhaseHint sync to owner and clear on terminal sanitize.
	owner := &Task{TaskID: "dl-live-owner", ItemDir: t.TempDir()}
	stageSub := &Task{
		ItemDir:       filepath.Join(owner.ItemDir, library.SwapStageDirPrefix+"live1"),
		ProgressOwner: owner,
		SpeedBps:      4_500_000,
		PhaseHint:     "正在缓存 (12/616 片)",
		Files: []TaskFileProgress{
			{Role: "video", Path: "video.mp4", Status: "downloading", DownloadedBytes: 10 << 20, TotalBytes: 100 << 20, SpeedBps: 4_500_000},
		},
	}
	recalculateTaskProgress(stageSub)
	stageSub.fileLedger().syncStageProgressToOwner()
	if owner.SpeedBps != 4_500_000 || owner.PhaseHint != "正在缓存 (12/616 片)" {
		t.Fatalf("syncStageProgressToOwner missed live telemetry: speed=%d phase=%q", owner.SpeedBps, owner.PhaseHint)
	}
	merged := stageSub.fileLedger().mergeIntoOwner()
	if merged != owner || owner.SpeedBps != 4_500_000 || owner.PhaseHint != "正在缓存 (12/616 片)" {
		t.Fatalf("mergeIntoOwner missed live telemetry: speed=%d phase=%q", owner.SpeedBps, owner.PhaseHint)
	}
	sanitizeAndRecomputeTerminalTask(owner)
	if owner.SpeedBps != 0 || owner.PhaseHint != "" {
		t.Fatalf("sanitizeAndRecomputeTerminalTask did not clear live telemetry: speed=%d phase=%q", owner.SpeedBps, owner.PhaseHint)
	}
}
