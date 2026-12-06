package live

import (
	"bytes"
	"context"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/site"
)

func buildSyntheticAVIFHeader() []byte {
	// ISO BMFF ftyp box with major brand "avif" (20 bytes total).
	return []byte{
		0x00, 0x00, 0x00, 0x14, 'f', 't', 'y', 'p',
		'a', 'v', 'i', 'f', 0x00, 0x00, 0x00, 0x00,
		'm', 'i', 'f', '1',
	}
}

func buildSyntheticHEICHeader() []byte {
	return []byte{
		0x00, 0x00, 0x00, 0x14, 'f', 't', 'y', 'p',
		'h', 'e', 'i', 'c', 0x00, 0x00, 0x00, 0x00,
		'm', 'i', 'f', '1',
	}
}

func TestSniffLiveCoverExtSupportsAVIFAndHEIC(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		raw  []byte
		ct   string
		want string
	}{
		{"jpeg magic", []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10}, "", ".jpg"},
		{"png magic", []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1A, '\n', 0, 0, 0, 0}, "", ".png"},
		{"webp magic", []byte("RIFF\x20\x00\x00\x00WEBP\x56\x50\x38\x20"), "", ".webp"},
		{"gif magic", []byte("GIF89a\x01\x00\x01\x00\x00\x00\x00;"), "", ".gif"},
		{"avif magic", buildSyntheticAVIFHeader(), "application/octet-stream", ".avif"},
		{"heic magic", buildSyntheticHEICHeader(), "application/octet-stream", ".heic"},
		{"avif content-type fallback", []byte{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08}, "image/avif", ".avif"},
		{"heif content-type fallback", []byte{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08}, "image/heif", ".heic"},
		{"disguised html rejected", []byte("<!DOCTYPE html><html>404</html>"), "image/png", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := sniffLiveCoverExt(tc.raw, tc.ct); got != tc.want {
				t.Fatalf("sniffLiveCoverExt = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestSaveLiveCoverSniffsRealExtBilibiliAndDouyin(t *testing.T) {
	t.Parallel()
	pngBytes := append([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1A, '\n'}, bytes.Repeat([]byte{0x42}, 32)...)
	webpBytes := append([]byte("RIFF\x20\x00\x00\x00WEBP"), bytes.Repeat([]byte{0x24}, 24)...)
	avifBytes := buildSyntheticAVIFHeader()
	heicBytes := buildSyntheticHEICHeader()

	mux := http.NewServeMux()
	mux.HandleFunc("/bili/cover-png.jpg", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(pngBytes)
	})
	mux.HandleFunc("/bili/cover-webp.jpg", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/webp")
		_, _ = w.Write(webpBytes)
	})
	mux.HandleFunc("/bili/cover-avif.jpg", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/avif")
		_, _ = w.Write(avifBytes)
	})
	mux.HandleFunc("/dy/cover-avif", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/avif")
		_, _ = w.Write(avifBytes)
	})
	mux.HandleFunc("/dy/cover-heic", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/heic")
		_, _ = w.Write(heicBytes)
	})

	mgr, lib, _, srv, _ := setupLiveTestHarness(t, mux)

	// 1. Bilibili PNG/WebP/AVIF covers save under their real sniffed extension, not hardcoded cover.jpg.
	biliCases := []struct {
		urlPath  string
		wantFile string
		wantRaw  []byte
	}{
		{"/bili/cover-png.jpg", "cover.png", pngBytes},
		{"/bili/cover-webp.jpg", "cover.webp", webpBytes},
		{"/bili/cover-avif.jpg", "cover.avif", avifBytes},
	}
	for _, tc := range biliCases {
		sess := regressionLiveSession(t, lib)
		mgr.mu.Lock()
		mgr.states[sess.roomID] = RoomState{RoomID: sess.roomID, Cover: srv.URL + tc.urlPath}
		mgr.mu.Unlock()
		if err := mgr.saveLiveCover(context.Background(), sess); err != nil {
			t.Fatalf("saveLiveCover(%s): %v", tc.urlPath, err)
		}
		got, err := os.ReadFile(filepath.Join(sess.itemDir, tc.wantFile))
		if err != nil || !bytes.Equal(got, tc.wantRaw) {
			t.Fatalf("expected %s with %d bytes, got len=%d err=%v", tc.wantFile, len(tc.wantRaw), len(got), err)
		}
		if _, err := os.Stat(filepath.Join(sess.itemDir, "cover.jpg")); !os.IsNotExist(err) {
			t.Fatalf("unexpected hardcoded cover.jpg written for %s", tc.urlPath)
		}
		var foundCover bool
		for _, mf := range sess.itemMeta.Media {
			if mf.Role == "cover" && mf.Path == tc.wantFile {
				foundCover = true
			}
		}
		if !foundCover {
			t.Fatalf("manifest missing cover entry %q: %+v", tc.wantFile, sess.itemMeta.Media)
		}
	}

	// 2. Bilibili saveLiveCover still protects pre-existing unowned cover.png (INV-09).
	unownedSess := regressionLiveSession(t, lib)
	unownedPath := filepath.Join(unownedSess.itemDir, "cover.png")
	if err := os.WriteFile(unownedPath, []byte("USER_OWNED_PNG"), 0o600); err != nil {
		t.Fatal(err)
	}
	mgr.mu.Lock()
	mgr.states[unownedSess.roomID] = RoomState{RoomID: unownedSess.roomID, Cover: srv.URL + "/bili/cover-png.jpg"}
	mgr.mu.Unlock()
	if err := mgr.saveLiveCover(context.Background(), unownedSess); err == nil {
		t.Fatal("expected storage error when unowned cover.png exists")
	}
	if got, _ := os.ReadFile(unownedPath); string(got) != "USER_OWNED_PNG" {
		t.Fatalf("unowned cover.png was overwritten: %q", string(got))
	}

	// 3. Douyin live cover saves .avif and .heic cleanly via SniffImageMagicBytes.
	transport := site.DouyinLiveTransport("Mozilla/5.0 Test", true)
	dyCases := []struct {
		name     string
		urlPath  string
		wantFile string
		wantRaw  []byte
	}{
		{"avif", "/dy/cover-avif", "cover.avif", avifBytes},
		{"heic", "/dy/cover-heic", "cover.heic", heicBytes},
	}
	for _, tc := range dyCases {
		dir := filepath.Join(lib.CacheDir(), "douyin", "live-cover-"+tc.name)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		meta, err := lib.SaveItem(dir, library.ItemMetadata{
			Site: "douyin", Kind: "live", ID: "live:7500" + tc.name, Status: "recording",
			Live: &library.LiveRecordingInfo{RoomIDStr: "7500" + tc.name},
		})
		if err != nil {
			t.Fatal(err)
		}
		sess := &recordSession{
			siteID:   string(site.Douyin),
			itemDir:  dir,
			itemMeta: meta,
			coverURL: srv.URL + tc.urlPath,
		}
		if err := mgr.saveDouyinLiveCover(context.Background(), sess, transport); err != nil {
			t.Fatalf("saveDouyinLiveCover(%s): %v", tc.name, err)
		}
		got, err := os.ReadFile(filepath.Join(dir, tc.wantFile))
		if err != nil || !bytes.Equal(got, tc.wantRaw) {
			t.Fatalf("expected Douyin %s with %d bytes, got len=%d err=%v", tc.wantFile, len(tc.wantRaw), len(got), err)
		}
	}
}
