package companion

import (
	"bytes"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chialecode/trace/internal/companionapi"
	"github.com/chialecode/trace/internal/service"
)

func TestSafeLivePartPathAllowsStagingRootAndBlocksTraversal(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	itemDir := filepath.Join(root, "hdd-cache", "bilibili", "1001", "lives", "session1")
	stagingRoot := filepath.Join(root, "data", "cache", "live-staging")
	stagedItemDir := filepath.Join(stagingRoot, "0123456789abcdef")
	outsideDir := filepath.Join(root, "outside")
	for _, d := range []string{itemDir, stagedItemDir, outsideDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	itemPart := filepath.Join(itemDir, "part-001.mp4.part")
	stagedPart := filepath.Join(stagedItemDir, "part-001.mp4.part")
	outsidePart := filepath.Join(outsideDir, "part-001.mp4.part")
	nonPart := filepath.Join(stagedItemDir, "part-001.mp4")
	for _, p := range []string{itemPart, stagedPart, outsidePart, nonPart} {
		if err := os.WriteFile(p, []byte("synthetic"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// 1. ItemDir .part allowed.
	if got, ok := safeLivePartPath(service.LiveRecordingPreviewInfo{ItemDir: itemDir, PartPath: itemPart}, stagingRoot); !ok || got != filepath.Clean(itemPart) {
		t.Fatalf("expected itemDir part allowed, got ok=%v path=%q", ok, got)
	}
	// 2. Staged .part under liveStagingRoot allowed even though outside ItemDir.
	if got, ok := safeLivePartPath(service.LiveRecordingPreviewInfo{ItemDir: itemDir, PartPath: stagedPart}, stagingRoot); !ok || got != filepath.Clean(stagedPart) {
		t.Fatalf("expected staged part allowed, got ok=%v path=%q", ok, got)
	}
	// 3. Traversal out of stagingRoot rejected.
	traversal := filepath.Join(stagedItemDir, "..", "..", "..", "outside", "part-001.mp4.part")
	if _, ok := safeLivePartPath(service.LiveRecordingPreviewInfo{ItemDir: itemDir, PartPath: traversal}, stagingRoot); ok {
		t.Fatalf("expected traversal path %q rejected", traversal)
	}
	// 4. Sibling directory outside both ItemDir and stagingRoot rejected.
	if _, ok := safeLivePartPath(service.LiveRecordingPreviewInfo{ItemDir: itemDir, PartPath: outsidePart}, stagingRoot); ok {
		t.Fatalf("expected outside path %q rejected", outsidePart)
	}
	// 5. Non-.part file inside stagingRoot rejected.
	if _, ok := safeLivePartPath(service.LiveRecordingPreviewInfo{ItemDir: itemDir, PartPath: nonPart}, stagingRoot); ok {
		t.Fatalf("expected non-.part file %q rejected", nonPart)
	}
	// 6. Root directories themselves rejected.
	if _, ok := safeLivePartPath(service.LiveRecordingPreviewInfo{ItemDir: itemDir, PartPath: stagingRoot}, stagingRoot); ok {
		t.Fatal("expected stagingRoot itself rejected")
	}
	// 7. Empty roots rejected.
	if _, ok := safeLivePartPath(service.LiveRecordingPreviewInfo{PartPath: stagedPart}, ""); ok {
		t.Fatal("expected empty roots rejected")
	}
}

func TestLiveRecordingPreviewServesStagedPartWithoutPathLeak(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	base := newTestCompanionBackend(t, true)
	defer base.Close()
	wrapped := &livePreviewBackendWrapper{BackendAPI: base}

	dataDir := filepath.Join(root, "data")
	itemDir := filepath.Join(root, "hdd-cache", "bilibili", "1001", "lives", "staged_room")
	stagedDir := filepath.Join(dataDir, "cache", "live-staging", "abcdef0123456789")
	if err := os.MkdirAll(itemDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(stagedDir, 0o700); err != nil {
		t.Fatal(err)
	}

	initB, frags := buildSyntheticFMP4(2)
	payload := append(append(append([]byte(nil), initB...), frags[0]...), frags[1]...)
	stagedPartPath := filepath.Join(stagedDir, "part-001.mp4.part")
	if err := os.WriteFile(stagedPartPath, payload, 0o600); err != nil {
		t.Fatal(err)
	}

	const recKey = "bilibili:1001:334455"
	wrapped.setPreview(recKey, service.LiveAccountState{
		AccountKey:   "bilibili:1001",
		Site:         "bilibili",
		UID:          "1001",
		RoomID:       "334455",
		Uname:        "StagedHost",
		Title:        "SSD 暂存实时预览测试",
		Recording:    true,
		RecordingKey: recKey,
		RecordBytes:  int64(len(payload)),
	}, service.LiveRecordingPreviewInfo{
		RecordingKey:     recKey,
		Site:             "bilibili",
		AccountUID:       "1001",
		RoomID:           "334455",
		Uname:            "StagedHost",
		Title:            "SSD 暂存实时预览测试",
		Recording:        true,
		PartPath:         stagedPartPath,
		PartIndex:        1,
		PartBytes:        int64(len(payload)),
		PartDurationSec:  4.0,
		PartReady:        true,
		PreviewSupported: true,
		ItemDir:          itemDir,
	})

	mgr, err := NewManager(ManagerOptions{
		DataDir:            dataDir,
		Channel:            companionapi.ChannelDev,
		NodeName:           "StagingPreviewPC",
		Version:            "0.2.0-dev",
		Backend:            wrapped,
		ListenOverrides:    []string{"127.0.0.1"},
		AdvertiseOverrides: []string{"127.0.0.1"},
		SleepInhibitor:     &mockSleepInhibitor{},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Shutdown(companionapi.ByeReasonExit)

	port := pickFreeLoopbackPort(t)
	if err := mgr.ApplySettings(true, port); err != nil {
		t.Fatal(err)
	}
	_, token, err := mgr.Store().AddDevice("StagingPhone", "Pixel", "android", companionapi.ChannelDev, "127.0.0.1", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	phone := newPinnedPhoneClient(mgr.Status().Fingerprint, fmt.Sprintf("https://127.0.0.1:%d", port))

	// Direct fMP4 preview endpoint serves staged .part cleanly.
	resp, body := phone.doRaw(t, http.MethodGet, companionapi.LiveRecordingPreviewPath(recKey), token, nil)
	if resp.StatusCode != http.StatusOK || !bytes.Equal(body, payload) {
		t.Fatalf("staged preview status=%d len=%d want 200 len=%d", resp.StatusCode, len(body), len(payload))
	}
	// HLS live playlist endpoint serves staged .part cleanly without leaking local paths.
	respHLS, bodyHLS := phone.doRaw(t, http.MethodGet, companionapi.LiveRecordingPreviewHLSPath(recKey), token, nil)
	if respHLS.StatusCode != http.StatusOK {
		t.Fatalf("staged preview.m3u8 status=%d body=%s", respHLS.StatusCode, string(bodyHLS))
	}
	hlsText := string(bodyHLS)
	if !strings.Contains(hlsText, "#EXT-X-MAP:") || !strings.Contains(hlsText, "#EXT-X-BYTERANGE:") {
		t.Fatalf("unexpected staged preview.m3u8:\n%s", hlsText)
	}
	if strings.Contains(hlsText, "live-staging") || strings.Contains(hlsText, root) {
		t.Fatalf("staged preview.m3u8 leaked local path:\n%s", hlsText)
	}
}
