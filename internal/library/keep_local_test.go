package library

import (
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestCanKeepLocalMetaAndOnDiskAcrossKindsAndSites(t *testing.T) {
	t.Parallel()

	writeFile := func(dir, rel string, data []byte) {
		t.Helper()
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("BilibiliVideoCoverAndStagingOnlyRejected", func(t *testing.T) {
		dir := t.TempDir()
		writeFile(dir, "cover.jpg", []byte("cover"))
		writeFile(dir, ".trace-P01.video-64-7.m4s", []byte("stream"))
		meta := ItemMetadata{
			Site:          "bilibili",
			Kind:          "video",
			Status:        "partial",
			Title:         "无 MP4 部分视频",
			ItemDir:       dir,
			ExpectedPages: []int{1},
			Media: []MediaFile{
				{Role: "cover", Path: "cover.jpg", Bytes: 5},
				{Role: "video_stream", Path: ".trace-P01.video-64-7.m4s", Bytes: 6},
			},
		}
		if CanKeepLocalMeta(meta, "video") {
			t.Fatal("CanKeepLocalMeta = true for zero-MP4 video with cover + .trace-*.m4s, want false")
		}
		if CanKeepLocalOnDisk(meta, "video") {
			t.Fatal("CanKeepLocalOnDisk = true for zero-MP4 video, want false")
		}
	})

	t.Run("VideoWithTempOrMissingMP4Rejected", func(t *testing.T) {
		dir := t.TempDir()
		writeFile(dir, "P01.mp4.part", []byte("partial-mp4"))
		writeFile(dir, ".trace-stage-1/P01.mp4", []byte("staged-mp4"))
		tempOnly := ItemMetadata{
			Site:    "bilibili",
			Kind:    "video",
			Status:  "partial",
			ItemDir: dir,
			Media: []MediaFile{
				{Role: "video", Path: "P01.mp4.part"},
				{Role: "video", Path: ".trace-stage-1/P01.mp4"},
			},
		}
		if CanKeepLocalMeta(tempOnly, "video") || CanKeepLocalOnDisk(tempOnly, "video") {
			t.Fatal("temp .part/.trace-stage-* paths must not qualify as keepable video")
		}

		missingOnDisk := ItemMetadata{
			Site:    "bilibili",
			Kind:    "video",
			Status:  "partial",
			ItemDir: dir,
			Parts:   []VideoPartRecord{{Page: 1, File: "P01.mp4"}},
			Media:   []MediaFile{{Role: "video", Path: "P01.mp4", Bytes: 100}},
		}
		if !CanKeepLocalMeta(missingOnDisk, "video") {
			t.Fatal("CanKeepLocalMeta should report true when P01.mp4 is registered in metadata")
		}
		if CanKeepLocalOnDisk(missingOnDisk, "video") {
			t.Fatal("CanKeepLocalOnDisk must return false when registered P01.mp4 does not exist on disk")
		}

		// Corrupt/wrong-size file on disk without LocallyModified must also fail CanKeepLocalOnDisk.
		writeFile(dir, "P01.mp4", []byte("short"))
		if CanKeepLocalOnDisk(missingOnDisk, "video") {
			t.Fatal("CanKeepLocalOnDisk must return false on size mismatch without LocallyModified")
		}

		// LocallyModified non-empty file on disk is allowed.
		missingOnDisk.Media[0].LocallyModified = true
		if !CanKeepLocalOnDisk(missingOnDisk, "video") {
			t.Fatal("CanKeepLocalOnDisk should return true for LocallyModified non-empty video on disk")
		}
	})

	t.Run("DouyinAndWeiboZeroMP4VideoRejectedAndVerifiedMP4Accepted", func(t *testing.T) {
		dyDir := t.TempDir()
		writeFile(dyDir, "cover.jpg", []byte("cover"))
		dyStub := ItemMetadata{
			Site:    "douyin",
			Kind:    "video",
			Status:  "partial",
			Title:   "无视频抖音",
			ItemDir: dyDir,
			Media:   []MediaFile{{Role: "cover", Path: "cover.jpg", Bytes: 5}},
		}
		if CanKeepLocalMeta(dyStub, "video") || CanKeepLocalOnDisk(dyStub, "video") {
			t.Fatal("Douyin zero-MP4 partial video must not be keepable")
		}

		writeFile(dyDir, "video.mp4", []byte("verified-mp4"))
		dyReady := dyStub
		dyReady.DouyinVideo = &DouyinVideoInfo{File: "video.mp4"}
		dyReady.Media = append(dyReady.Media, MediaFile{Role: "video", Path: "video.mp4", Bytes: 12})
		if !CanKeepLocalMeta(dyReady, "video") || !CanKeepLocalOnDisk(dyReady, "video") {
			t.Fatal("Douyin video with verified video.mp4 must be keepable")
		}

		wbDir := t.TempDir()
		writeFile(wbDir, "cover.jpg", []byte("cover"))
		wbStub := ItemMetadata{
			Site:    "weibo",
			Kind:    "video",
			Status:  "partial",
			ItemDir: wbDir,
			Media:   []MediaFile{{Role: "cover", Path: "cover.jpg", Bytes: 5}},
		}
		if CanKeepLocalMeta(wbStub, "video") || CanKeepLocalOnDisk(wbStub, "video") {
			t.Fatal("Weibo standalone zero-MP4 video must not be keepable")
		}
	})

	t.Run("LiveRequiresVerifiedSegment", func(t *testing.T) {
		dir := t.TempDir()
		liveEmpty := ItemMetadata{
			Site:    "bilibili",
			Kind:    "live",
			Status:  "partial",
			ItemDir: dir,
			Media:   []MediaFile{{Role: "cover", Path: "cover.jpg"}},
		}
		if CanKeepLocalMeta(liveEmpty, "live") || CanKeepLocalOnDisk(liveEmpty, "live") {
			t.Fatal("zero-segment live recording must not be keepable")
		}
		writeFile(dir, "part-001.mp4", []byte("live-seg"))
		liveReady := liveEmpty
		liveReady.Live = &LiveRecordingInfo{Segments: []LiveSegmentInfo{{File: "part-001.mp4", Bytes: 8}}}
		if !CanKeepLocalMeta(liveReady, "live") || !CanKeepLocalOnDisk(liveReady, "live") {
			t.Fatal("live recording with verified part-001.mp4 must be keepable")
		}
	})

	t.Run("DynamicNotesAndTextPostsRemainKeepableWhileEmptyDynamicRejected", func(t *testing.T) {
		dir := t.TempDir()
		// Douyin photo note matched by video taskKind alias must NOT require a video file.
		writeFile(dir, "images/01.jpg", []byte("photo"))
		dyNote := ItemMetadata{
			Site:      "douyin",
			Kind:      "dynamic",
			Status:    "partial",
			ItemDir:   dir,
			NotePages: []NotePageRecord{{Index: 1, Kind: "image", Image: "images/01.jpg"}},
			Media:     []MediaFile{{Role: "image", Path: "images/01.jpg", Bytes: 5}},
		}
		if ItemTargetsVideo(dyNote, "video") {
			t.Fatal("Douyin dynamic note must not be classified as ItemTargetsVideo")
		}
		if !CanKeepLocalMeta(dyNote, "video") || !CanKeepLocalOnDisk(dyNote, "video") {
			t.Fatal("Douyin partial photo note with verified image must be keepable")
		}

		// Text-only Weibo/X dynamic stub with expired images stays keepable.
		textOnly := ItemMetadata{
			Site:    "weibo",
			Kind:    "dynamic",
			Status:  "partial",
			Text:    "正文保留，图片已失效",
			ItemDir: dir,
		}
		if !CanKeepLocalMeta(textOnly, "dynamic") || !CanKeepLocalOnDisk(textOnly, "dynamic") {
			t.Fatal("text-only partial dynamic must stay keepable")
		}

		// Completely empty dynamic with only cover.jpg and no text is not keepable.
		emptyDyn := ItemMetadata{
			Site:    "x",
			Kind:    "dynamic",
			Status:  "partial",
			ItemDir: dir,
			Media:   []MediaFile{{Role: "cover", Path: "cover.jpg"}},
		}
		if CanKeepLocalMeta(emptyDyn, "dynamic") || CanKeepLocalOnDisk(emptyDyn, "dynamic") {
			t.Fatal("empty cover-only dynamic without text or primary media must not be keepable")
		}
	})
}

func TestCanKeepLocalOnDiskSkipsSHA256AndRejectsInvalidFiles(t *testing.T) {
	// Not t.Parallel(): installs package-level verifySHA256Hook.
	var hashCalls atomic.Int32
	restore := SetVerifySHA256HookForTest(func(string) {
		hashCalls.Add(1)
	})
	defer restore()

	dir := t.TempDir()
	payload := []byte("verified-mp4-bytes!")
	validPath := filepath.Join(dir, "P01.mp4")
	if err := os.WriteFile(validPath, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	validMeta := ItemMetadata{
		Site:    "bilibili",
		Kind:    "video",
		Status:  "partial",
		ItemDir: dir,
		Parts:   []VideoPartRecord{{Page: 1, File: "P01.mp4"}},
		Media: []MediaFile{{
			Role:   "video",
			Path:   "P01.mp4",
			Bytes:  int64(len(payload)),
			SHA256: strings.Repeat("a", 64),
		}},
	}
	if !CanKeepLocalOnDisk(validMeta, "video") {
		t.Fatal("CanKeepLocalOnDisk = false for valid regular MP4 with exact size, want true")
	}
	if got := hashCalls.Load(); got != 0 {
		t.Fatalf("CanKeepLocalOnDisk invoked verifyFileSHA256 %d times, want 0", got)
	}

	// Missing file on disk.
	missingMeta := validMeta
	missingMeta.Parts = []VideoPartRecord{{Page: 1, File: "P02.mp4"}}
	missingMeta.Media = []MediaFile{{Role: "video", Path: "P02.mp4", Bytes: int64(len(payload)), SHA256: strings.Repeat("a", 64)}}
	if CanKeepLocalOnDisk(missingMeta, "video") {
		t.Fatal("CanKeepLocalOnDisk = true for missing video file, want false")
	}

	// Zero-byte file on disk.
	zeroPath := filepath.Join(dir, "P03.mp4")
	if err := os.WriteFile(zeroPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	zeroMeta := validMeta
	zeroMeta.Parts = []VideoPartRecord{{Page: 1, File: "P03.mp4"}}
	zeroMeta.Media = []MediaFile{{Role: "video", Path: "P03.mp4", Bytes: 0}}
	if CanKeepLocalOnDisk(zeroMeta, "video") {
		t.Fatal("CanKeepLocalOnDisk = true for 0-byte video file, want false")
	}

	// Size mismatch without LocallyModified.
	mismatchPath := filepath.Join(dir, "P04.mp4")
	if err := os.WriteFile(mismatchPath, []byte("short"), 0o600); err != nil {
		t.Fatal(err)
	}
	mismatchMeta := validMeta
	mismatchMeta.Parts = []VideoPartRecord{{Page: 1, File: "P04.mp4"}}
	mismatchMeta.Media = []MediaFile{{Role: "video", Path: "P04.mp4", Bytes: int64(len(payload)), SHA256: strings.Repeat("a", 64)}}
	if CanKeepLocalOnDisk(mismatchMeta, "video") {
		t.Fatal("CanKeepLocalOnDisk = true for size-mismatched video without LocallyModified, want false")
	}

	// Temp file names (.part / .trace-*).
	tempPath := filepath.Join(dir, ".trace-P05.mp4")
	if err := os.WriteFile(tempPath, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	tempMeta := validMeta
	tempMeta.Parts = []VideoPartRecord{{Page: 1, File: ".trace-P05.mp4"}}
	tempMeta.Media = []MediaFile{{Role: "video", Path: ".trace-P05.mp4", Bytes: int64(len(payload))}}
	if CanKeepLocalOnDisk(tempMeta, "video") {
		t.Fatal("CanKeepLocalOnDisk = true for .trace-* staging file, want false")
	}

	// Symlink inside itemDir pointing to a valid external file of matching size.
	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "outside.mp4")
	if err := os.WriteFile(outsideFile, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	symlinkPath := filepath.Join(dir, "P06.mp4")
	if err := os.Symlink(outsideFile, symlinkPath); err == nil {
		symMeta := validMeta
		symMeta.Parts = []VideoPartRecord{{Page: 1, File: "P06.mp4"}}
		symMeta.Media = []MediaFile{{Role: "video", Path: "P06.mp4", Bytes: int64(len(payload))}}
		if CanKeepLocalOnDisk(symMeta, "video") {
			t.Fatal("CanKeepLocalOnDisk = true for symlinked video file, want false")
		}
	}

	if got := hashCalls.Load(); got != 0 {
		t.Fatalf("CanKeepLocalOnDisk invoked verifyFileSHA256 %d times across negative checks, want 0", got)
	}
}
