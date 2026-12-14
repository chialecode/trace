package download

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"trace.invalid/trace/internal/site"
)

func syntheticPayload(prefix []byte, size int, fill byte) []byte {
	out := make([]byte, size)
	for i := range out {
		out[i] = fill ^ byte(i%251)
	}
	copy(out, prefix)
	return out
}

func syntheticWebPHeader() []byte {
	return []byte{'R', 'I', 'F', 'F', 0x24, 0x00, 0x00, 0x00, 'W', 'E', 'B', 'P', 'V', 'P', '8', ' '}
}

func isMediaHostCooledDown(m *Manager, sid site.ID, rawURL string) bool {
	host := canonicalMediaHostKey(rawURL)
	if host == "" {
		return false
	}
	m.hostCooldownMu.Lock()
	defer m.hostCooldownMu.Unlock()
	entry, ok := m.hostCooldowns[mediaHostCooldownKey{site: normalizeDownloadSite(string(sid)), host: host}]
	return ok && entry.expiresAt.After(m.nowUTC())
}

func TestRangeMidStreamErrorRetriesActiveURLFirstBeforeRotating(t *testing.T) {
	t.Parallel()
	jpegData := syntheticPayload(syntheticJPEGMini(), 64<<10, 0x3A)
	webpData := syntheticPayload(syntheticWebPHeader(), 40<<10, 0x7C)
	wantSHA := sha256.Sum256(jpegData)

	var (
		cand0FailOnce atomic.Bool
		cand0Hits     atomic.Int32
		cand1Hits     atomic.Int32
		rangeMu       sync.Mutex
		cand0Ranges   []string
	)
	cand0FailOnce.Store(true)

	cand0Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cand0Hits.Add(1)
		rng := strings.TrimSpace(r.Header.Get("Range"))
		rangeMu.Lock()
		cand0Ranges = append(cand0Ranges, rng)
		rangeMu.Unlock()
		if strings.HasPrefix(rng, "bytes=16384-") && cand0FailOnce.CompareAndSwap(true, false) {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		serveRangeBytes(w, r, jpegData, "image/jpeg", 0, nil)
	}))
	defer cand0Srv.Close()

	cand1Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cand1Hits.Add(1)
		serveRangeBytes(w, r, webpData, "image/webp", 0, nil)
	}))
	defer cand1Srv.Close()

	mgr, _, _ := setupDownloadEnv(t, http.NotFoundHandler(), 1)
	mgr.SetChunkSize(16 << 10)
	mgr.SetBackoffScale(time.Millisecond)

	dir := t.TempDir()
	dest := filepath.Join(dir, "images", "02.img.part")
	task := Task{TaskID: "dl-retry-active", Site: string(site.Douyin), ItemDir: dir}
	spec := mgr.transportRangeSpec(localhostTransport(site.Douyin), "image", false)

	n, sha, ct, failedHosts, err := mgr.downloadRangeAttempt(
		context.Background(),
		spec,
		[]string{cand0Srv.URL + "/img.jpeg", cand1Srv.URL + "/img.webp"},
		dest,
		&task,
	)
	if err != nil {
		t.Fatalf("downloadRangeAttempt failed: %v", err)
	}
	if n != int64(len(jpegData)) || sha != hex.EncodeToString(wantSHA[:]) || ct != "image/jpeg" {
		t.Fatalf("got (n=%d, sha=%s, ct=%q), want (%d, %s, image/jpeg)", n, sha, ct, len(jpegData), hex.EncodeToString(wantSHA[:]))
	}
	if got := cand1Hits.Load(); got != 0 {
		t.Fatalf("cand1Hits = %d, want 0 (must retry active URL before rotating across representations)", got)
	}
	if isMediaHostCooledDown(mgr, site.Douyin, cand0Srv.URL+"/img.jpeg") {
		t.Fatalf("healthy cand0 host was cooled down despite recovering on first retry")
	}
	if len(failedHosts) != 0 {
		t.Fatalf("expected empty failedHosts on single transient retry recovery, got %v", failedHosts)
	}
	rangeMu.Lock()
	gotRanges := append([]string(nil), cand0Ranges...)
	rangeMu.Unlock()
	if len(gotRanges) < 5 || gotRanges[1] != "bytes=16384-32767" || gotRanges[2] != "bytes=16384-32767" {
		t.Fatalf("expected clean retry at offset 16384 without resetting to 0, got ranges=%v", gotRanges)
	}
}

func TestRangeRotationAcrossDifferentSizeCandidatesResetsCleanlyWithoutHostCooldown(t *testing.T) {
	t.Parallel()

	t.Run("SmallerCandidate206TotalMismatchWithFiveCandidates", func(t *testing.T) {
		jpegData := syntheticPayload(syntheticJPEGMini(), 64<<10, 0x21)
		webpData := syntheticPayload(syntheticWebPHeader(), 40<<10, 0x65)
		wantWebPSHA := sha256.Sum256(webpData)

		var cand0Hits, cand1Hits, unusedHits atomic.Int32
		var cand1Mu sync.Mutex
		var cand1Ranges []string

		cand0Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			cand0Hits.Add(1)
			if strings.HasPrefix(r.Header.Get("Range"), "bytes=0-") {
				serveRangeBytes(w, r, jpegData, "image/jpeg", 0, nil)
				return
			}
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		defer cand0Srv.Close()

		cand1Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			cand1Hits.Add(1)
			cand1Mu.Lock()
			cand1Ranges = append(cand1Ranges, strings.TrimSpace(r.Header.Get("Range")))
			cand1Mu.Unlock()
			serveRangeBytes(w, r, webpData, "image/webp", 0, nil)
		}))
		defer cand1Srv.Close()

		unusedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			unusedHits.Add(1)
			serveRangeBytes(w, r, webpData, "image/webp", 0, nil)
		}))
		defer unusedSrv.Close()

		mgr, _, _ := setupDownloadEnv(t, http.NotFoundHandler(), 1)
		mgr.SetChunkSize(16 << 10)
		mgr.SetBackoffScale(time.Millisecond)

		dir := t.TempDir()
		dest := filepath.Join(dir, "images", "02.img.part")
		task := Task{TaskID: "dl-multi-rep-small", Site: string(site.Douyin), ItemDir: dir}
		spec := mgr.transportRangeSpec(localhostTransport(site.Douyin), "image", false)

		urls := []string{
			cand0Srv.URL + "/0.jpeg",
			cand1Srv.URL + "/1.webp",
			unusedSrv.URL + "/2.webp",
			unusedSrv.URL + "/3.webp",
			unusedSrv.URL + "/4.webp",
		}
		n, sha, ct, failedHosts, err := mgr.downloadRangeAttempt(context.Background(), spec, urls, dest, &task)
		if err != nil {
			t.Fatalf("downloadRangeAttempt failed: %v", err)
		}
		if n != int64(len(webpData)) || sha != hex.EncodeToString(wantWebPSHA[:]) {
			t.Fatalf("got (n=%d, sha=%s), want (%d, %s)", n, sha, len(webpData), hex.EncodeToString(wantWebPSHA[:]))
		}
		if ct != "image/webp" {
			t.Fatalf("returned contentType = %q, want image/webp (stale image/jpeg must be cleared)", ct)
		}
		// cand0: chunk 0 OK + chunk 1 fail + 1 same-URL retry fail = 3 hits.
		if cand0Hits.Load() != 3 {
			t.Fatalf("cand0Hits = %d, want 3 (chunk 0 + fail + 1 active-URL retry)", cand0Hits.Load())
		}
		if unusedHits.Load() != 0 {
			t.Fatalf("unusedHits = %d, want 0 (must stay on healthy cand1 after reset)", unusedHits.Load())
		}
		if isMediaHostCooledDown(mgr, site.Douyin, cand1Srv.URL+"/1.webp") {
			t.Fatalf("healthy cand1 host was poisoned in hostCooldowns")
		}
		if urlMatchesFailedHost(cand1Srv.URL+"/1.webp", failedHosts) {
			t.Fatalf("healthy cand1 host was recorded in failedHosts: %v", failedHosts)
		}
		if !isMediaHostCooledDown(mgr, site.Douyin, cand0Srv.URL+"/0.jpeg") {
			t.Fatalf("failing cand0 host was not recorded in hostCooldowns")
		}
		cand1Mu.Lock()
		gotCand1Ranges := append([]string(nil), cand1Ranges...)
		cand1Mu.Unlock()
		// Probe at offset 16384 sees total=40960 != 65536 -> clean restart at bytes=0-16383.
		if len(gotCand1Ranges) < 4 || !strings.HasPrefix(gotCand1Ranges[0], "bytes=16384-") || gotCand1Ranges[1] != "bytes=0-16383" {
			t.Fatalf("unexpected cand1 Range sequence: %v", gotCand1Ranges)
		}
	})

	t.Run("LargerCandidate206TotalMismatch", func(t *testing.T) {
		smallData := syntheticPayload(syntheticWebPHeader(), 40<<10, 0x19)
		largeData := syntheticPayload(syntheticJPEGMini(), 72<<10, 0x42)
		wantLargeSHA := sha256.Sum256(largeData)

		cand0Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasPrefix(r.Header.Get("Range"), "bytes=0-") {
				serveRangeBytes(w, r, smallData, "image/webp", 0, nil)
				return
			}
			w.WriteHeader(http.StatusBadGateway)
		}))
		defer cand0Srv.Close()

		cand1Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			serveRangeBytes(w, r, largeData, "image/jpeg", 0, nil)
		}))
		defer cand1Srv.Close()

		mgr, _, _ := setupDownloadEnv(t, http.NotFoundHandler(), 1)
		mgr.SetChunkSize(16 << 10)
		mgr.SetBackoffScale(time.Millisecond)

		dir := t.TempDir()
		dest := filepath.Join(dir, "images", "03.img.part")
		task := Task{TaskID: "dl-multi-rep-large", Site: string(site.Douyin), ItemDir: dir}
		spec := mgr.transportRangeSpec(localhostTransport(site.Douyin), "image", false)

		n, sha, ct, failedHosts, err := mgr.downloadRangeAttempt(
			context.Background(),
			spec,
			[]string{cand0Srv.URL + "/0.webp", cand1Srv.URL + "/1.jpeg"},
			dest,
			&task,
		)
		if err != nil {
			t.Fatalf("downloadRangeAttempt failed: %v", err)
		}
		if n != int64(len(largeData)) || sha != hex.EncodeToString(wantLargeSHA[:]) || ct != "image/jpeg" {
			t.Fatalf("got (n=%d, sha=%s, ct=%q), want (%d, %s, image/jpeg)", n, sha, ct, len(largeData), hex.EncodeToString(wantLargeSHA[:]))
		}
		if isMediaHostCooledDown(mgr, site.Douyin, cand1Srv.URL+"/1.jpeg") || urlMatchesFailedHost(cand1Srv.URL+"/1.jpeg", failedHosts) {
			t.Fatalf("healthy larger cand1 was cooled down or added to failedHosts: %v", failedHosts)
		}
	})

	t.Run("ShorterCandidate416PastEOFRestartsOnSameHealthyCandidate", func(t *testing.T) {
		jpegData := syntheticPayload(syntheticJPEGMini(), 64<<10, 0x51)
		shortWebP := syntheticPayload(syntheticWebPHeader(), 24<<10, 0x88) // smaller than 32 KiB offset
		wantShortSHA := sha256.Sum256(shortWebP)

		var unusedHits atomic.Int32
		cand0Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rng := strings.TrimSpace(r.Header.Get("Range"))
			if strings.HasPrefix(rng, "bytes=0-") || strings.HasPrefix(rng, "bytes=16384-") {
				serveRangeBytes(w, r, jpegData, "image/jpeg", 0, nil)
				return
			}
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		defer cand0Srv.Close()

		cand1Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "image/webp")
			http.ServeContent(w, r, "1.webp", time.Unix(0, 0), bytes.NewReader(shortWebP))
		}))
		defer cand1Srv.Close()

		unusedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			unusedHits.Add(1)
			serveRangeBytes(w, r, shortWebP, "image/webp", 0, nil)
		}))
		defer unusedSrv.Close()

		mgr, _, _ := setupDownloadEnv(t, http.NotFoundHandler(), 1)
		mgr.SetChunkSize(16 << 10)
		mgr.SetBackoffScale(time.Millisecond)

		dir := t.TempDir()
		dest := filepath.Join(dir, "images", "04.img.part")
		task := Task{TaskID: "dl-multi-rep-416", Site: string(site.Douyin), ItemDir: dir}
		spec := mgr.transportRangeSpec(localhostTransport(site.Douyin), "image", false)

		n, sha, ct, failedHosts, err := mgr.downloadRangeAttempt(
			context.Background(),
			spec,
			[]string{cand0Srv.URL + "/0.jpeg", cand1Srv.URL + "/1.webp", unusedSrv.URL + "/2.webp"},
			dest,
			&task,
		)
		if err != nil {
			t.Fatalf("downloadRangeAttempt failed: %v", err)
		}
		if n != int64(len(shortWebP)) || sha != hex.EncodeToString(wantShortSHA[:]) || ct != "image/webp" {
			t.Fatalf("got (n=%d, sha=%s, ct=%q), want (%d, %s, image/webp)", n, sha, ct, len(shortWebP), hex.EncodeToString(wantShortSHA[:]))
		}
		if unusedHits.Load() != 0 {
			t.Fatalf("unusedHits = %d, want 0 (416 on rotated shorter candidate must stay on cand1)", unusedHits.Load())
		}
		if isMediaHostCooledDown(mgr, site.Douyin, cand1Srv.URL+"/1.webp") || urlMatchesFailedHost(cand1Srv.URL+"/1.webp", failedHosts) {
			t.Fatalf("healthy shorter cand1 was poisoned after 416 reset: failedHosts=%v", failedHosts)
		}
	})
}

func TestRangeMidBodyReadDropInSingleChunkRetriesThenFallsBackCleanly(t *testing.T) {
	t.Parallel()
	jpegData := syntheticPayload(syntheticJPEGMini(), 64<<10, 0x33)
	webpData := syntheticPayload(syntheticWebPHeader(), 40<<10, 0x99)
	wantJPEGSHA := sha256.Sum256(jpegData)
	wantWebPSHA := sha256.Sum256(webpData)

	runSub := func(t *testing.T, cand0StaysDown bool) {
		var cand0Hits, cand1Hits atomic.Int32
		cand0Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hit := cand0Hits.Add(1)
			if hit == 1 {
				// Simulate mid-stream TCP drop after delivering 16 KiB of a 64 KiB single chunk.
				hj, ok := w.(http.Hijacker)
				if !ok {
					t.Errorf("ResponseWriter does not support Hijacker")
					return
				}
				conn, rw, err := hj.Hijack()
				if err != nil {
					return
				}
				defer conn.Close()
				_, _ = fmt.Fprintf(rw,
					"HTTP/1.1 206 Partial Content\r\nContent-Type: image/jpeg\r\nContent-Range: bytes 0-%d/%d\r\nContent-Length: %d\r\nConnection: close\r\n\r\n",
					len(jpegData)-1, len(jpegData), len(jpegData),
				)
				_, _ = rw.Write(jpegData[:16<<10])
				_ = rw.Flush()
				return
			}
			if cand0StaysDown {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			serveRangeBytes(w, r, jpegData, "image/jpeg", 0, nil)
		}))
		defer cand0Srv.Close()

		cand1Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			cand1Hits.Add(1)
			serveRangeBytes(w, r, webpData, "image/webp", 0, nil)
		}))
		defer cand1Srv.Close()

		mgr, _, _ := setupDownloadEnv(t, http.NotFoundHandler(), 1)
		mgr.SetChunkSize(1 << 20) // 1 MiB > 64 KiB, mirroring 8 MiB default chunk on ~1.4 MB image
		mgr.SetBackoffScale(time.Millisecond)

		dir := t.TempDir()
		dest := filepath.Join(dir, "images", "02.img.part")
		task := Task{TaskID: "dl-midbody", Site: string(site.Douyin), ItemDir: dir}
		spec := mgr.transportRangeSpec(localhostTransport(site.Douyin), "image", false)

		n, sha, ct, failedHosts, err := mgr.downloadRangeAttempt(
			context.Background(),
			spec,
			[]string{cand0Srv.URL + "/img.jpeg", cand1Srv.URL + "/img.webp"},
			dest,
			&task,
		)
		if err != nil {
			t.Fatalf("downloadRangeAttempt failed: %v", err)
		}
		if !cand0StaysDown {
			if n != int64(len(jpegData)) || sha != hex.EncodeToString(wantJPEGSHA[:]) || ct != "image/jpeg" {
				t.Fatalf("got (%d, %s, %q), want JPEG (%d, %s)", n, sha, ct, len(jpegData), hex.EncodeToString(wantJPEGSHA[:]))
			}
			if cand1Hits.Load() != 0 {
				t.Fatalf("cand1Hits = %d, want 0 when cand0 recovers on retry", cand1Hits.Load())
			}
			if cand0Hits.Load() != 2 {
				t.Fatalf("cand0Hits = %d, want 2", cand0Hits.Load())
			}
			return
		}
		if n != int64(len(webpData)) || sha != hex.EncodeToString(wantWebPSHA[:]) || ct != "image/webp" {
			t.Fatalf("got (%d, %s, %q), want WebP (%d, %s)", n, sha, ct, len(webpData), hex.EncodeToString(wantWebPSHA[:]))
		}
		if cand0Hits.Load() != 2 {
			t.Fatalf("cand0Hits = %d, want 2 (initial mid-body drop + 1 active-URL retry)", cand0Hits.Load())
		}
		if isMediaHostCooledDown(mgr, site.Douyin, cand1Srv.URL+"/img.webp") || urlMatchesFailedHost(cand1Srv.URL+"/img.webp", failedHosts) {
			t.Fatalf("healthy cand1 host was cooled down or marked failed: %v", failedHosts)
		}
	}

	t.Run("Cand0RecoversOnSameURLRetry", func(t *testing.T) {
		runSub(t, false)
	})
	t.Run("Cand0StaysDownRotatesToWebPAndResetsToZero", func(t *testing.T) {
		runSub(t, true)
	})
}

func TestRangeResumeExistingPartAgainstDifferentSizeCandidateResetsWithoutPoisoning(t *testing.T) {
	t.Parallel()
	jpegPrefix := syntheticPayload(syntheticJPEGMini(), 16<<10, 0x44)
	webpData := syntheticPayload(syntheticWebPHeader(), 40<<10, 0xAA)
	wantWebPSHA := sha256.Sum256(webpData)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serveRangeBytes(w, r, webpData, "image/webp", 0, nil)
	}))
	defer srv.Close()

	mgr, _, _ := setupDownloadEnv(t, http.NotFoundHandler(), 1)
	mgr.SetChunkSize(16 << 10)
	mgr.SetBackoffScale(time.Millisecond)

	dir := t.TempDir()
	dest := filepath.Join(dir, "images", "05.img.part")
	if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dest+".part", jpegPrefix, 0o600); err != nil {
		t.Fatal(err)
	}
	task := Task{
		TaskID:  "dl-stale-part",
		Site:    string(site.Douyin),
		ItemDir: dir,
		Files: []TaskFileProgress{
			{Owned: true, Role: "image", Path: "images/05.img.part", Status: "waiting", DownloadedBytes: int64(len(jpegPrefix)), TotalBytes: 64 << 10},
		},
	}
	spec := mgr.transportRangeSpec(localhostTransport(site.Douyin), "image", false)

	n, sha, ct, failedHosts, err := mgr.downloadRangeAttempt(
		context.Background(),
		spec,
		[]string{srv.URL + "/fallback.webp"},
		dest,
		&task,
	)
	if err != nil {
		t.Fatalf("downloadRangeAttempt failed: %v", err)
	}
	if n != int64(len(webpData)) || sha != hex.EncodeToString(wantWebPSHA[:]) || ct != "image/webp" {
		t.Fatalf("got (%d, %s, %q), want (%d, %s, image/webp)", n, sha, ct, len(webpData), hex.EncodeToString(wantWebPSHA[:]))
	}
	if isMediaHostCooledDown(mgr, site.Douyin, srv.URL+"/fallback.webp") || len(failedHosts) != 0 {
		t.Fatalf("healthy fallback host was poisoned: cooled=%v failedHosts=%v", isMediaHostCooledDown(mgr, site.Douyin, srv.URL+"/fallback.webp"), failedHosts)
	}
}

func TestRangeSameActiveURLFlappingTotalSizeRotatesAndBoundsResets(t *testing.T) {
	t.Parallel()
	var reqNum atomic.Int32
	flappingSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rng := strings.TrimSpace(r.Header.Get("Range"))
		n := reqNum.Add(1)
		if strings.HasPrefix(rng, "bytes=0-") {
			body := bytes.Repeat([]byte("A"), 4096)
			w.Header().Set("Content-Type", "image/jpeg")
			w.Header().Set("Content-Range", "bytes 0-4095/8192")
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(body)
			return
		}
		// Change declared total on every subsequent segment from the exact same URL.
		fakeTotal := 12288 + int(n)*1024
		body := bytes.Repeat([]byte("B"), 4096)
		w.Header().Set("Content-Type", "image/jpeg")
		w.Header().Set("Content-Range", fmt.Sprintf("bytes 4096-8191/%d", fakeTotal))
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(body)
	}))
	defer flappingSrv.Close()

	mgr, _, _ := setupDownloadEnv(t, http.NotFoundHandler(), 1)
	mgr.SetChunkSize(4096)
	mgr.SetBackoffScale(time.Millisecond)

	dir := t.TempDir()
	dest := filepath.Join(dir, "flap.jpg")
	task := Task{TaskID: "dl-flap", Site: string(site.Douyin), ItemDir: dir}
	spec := mgr.transportRangeSpec(localhostTransport(site.Douyin), "image", false)

	_, _, _, failedHosts, err := mgr.downloadRangeAttempt(
		context.Background(),
		spec,
		[]string{flappingSrv.URL + "/flap.jpg"},
		dest,
		&task,
	)
	var np *networkPauseError
	if !errors.As(err, &np) {
		t.Fatalf("err = %v, want *networkPauseError after bounded flapping resets", err)
	}
	if !isMediaHostCooledDown(mgr, site.Douyin, flappingSrv.URL+"/flap.jpg") || !urlMatchesFailedHost(flappingSrv.URL+"/flap.jpg", failedHosts) {
		t.Fatalf("same-URL flapping server should be cooled down and marked failed: failedHosts=%v", failedHosts)
	}
	if got := reqNum.Load(); got != 10 {
		t.Fatalf("reqNum = %d, want 10 (5 rounds of chunk0 + flapping chunk1 before fullResets==5)", got)
	}
}

func TestRangeMalformedContentRangeAndOversizedImageStillRejected(t *testing.T) {
	t.Parallel()

	t.Run("OversizedRotatedImageRejectedWithoutTruncatingPart", func(t *testing.T) {
		jpegPrefix := syntheticPayload(syntheticJPEGMini(), 8192, 0x11)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "image/webp")
			w.Header().Set("Content-Range", fmt.Sprintf("bytes 8192-16383/%d", MaxImageFileBytes+4096))
			w.Header().Set("Content-Length", "8192")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(bytes.Repeat([]byte("X"), 8192))
		}))
		defer srv.Close()

		mgr, _, _ := setupDownloadEnv(t, http.NotFoundHandler(), 1)
		mgr.SetChunkSize(8192)
		dir := t.TempDir()
		dest := filepath.Join(dir, "huge.jpg")
		if err := os.WriteFile(dest+".part", jpegPrefix, 0o600); err != nil {
			t.Fatal(err)
		}
		task := Task{
			TaskID:  "dl-huge-rot",
			Site:    string(site.Douyin),
			ItemDir: dir,
			Files:   []TaskFileProgress{{Owned: true, Role: "image", Path: "huge.jpg", TotalBytes: 32768}},
		}
		spec := mgr.transportRangeSpec(localhostTransport(site.Douyin), "image", false)

		_, _, _, _, err := mgr.downloadRangeAttempt(context.Background(), spec, []string{srv.URL + "/huge.webp"}, dest, &task)
		if !site.IsKind(err, site.ErrKindSchemaChanged) {
			t.Fatalf("err = %v, want ErrKindSchemaChanged for >128 MiB image", err)
		}
		if st, sErr := os.Stat(dest + ".part"); sErr != nil || st.Size() != int64(len(jpegPrefix)) {
			t.Fatalf("expected existing .part preserved untouched on oversized image rejection, stat=(%v, %v)", st, sErr)
		}
	})

	t.Run("MalformedStartOffsetDoesNotTriggerRepresentationReset", func(t *testing.T) {
		jpegPrefix := syntheticPayload(syntheticJPEGMini(), 8192, 0x22)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Wrong start offset (0 instead of 8192) despite different total.
			w.Header().Set("Content-Type", "image/webp")
			w.Header().Set("Content-Range", "bytes 0-8191/40960")
			w.Header().Set("Content-Length", "8192")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(bytes.Repeat([]byte("Y"), 8192))
		}))
		defer srv.Close()

		mgr, _, _ := setupDownloadEnv(t, http.NotFoundHandler(), 1)
		mgr.SetChunkSize(8192)
		mgr.SetBackoffScale(time.Millisecond)
		dir := t.TempDir()
		dest := filepath.Join(dir, "badstart.jpg")
		if err := os.WriteFile(dest+".part", jpegPrefix, 0o600); err != nil {
			t.Fatal(err)
		}
		task := Task{
			TaskID:  "dl-bad-start",
			Site:    string(site.Douyin),
			ItemDir: dir,
			Files:   []TaskFileProgress{{Owned: true, Role: "image", Path: "badstart.jpg", TotalBytes: 32768}},
		}
		spec := mgr.transportRangeSpec(localhostTransport(site.Douyin), "image", false)

		_, _, _, _, err := mgr.downloadRangeAttempt(context.Background(), spec, []string{srv.URL + "/bad.webp"}, dest, &task)
		var np *networkPauseError
		if !errors.As(err, &np) {
			t.Fatalf("err = %v, want *networkPauseError on malformed Content-Range start", err)
		}
		if st, sErr := os.Stat(dest + ".part"); sErr != nil || st.Size() != int64(len(jpegPrefix)) {
			t.Fatalf("malformed Content-Range must not truncate .part, stat=(%v, %v)", st, sErr)
		}
	})
}
