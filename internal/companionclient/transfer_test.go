package companionclient

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"trace.invalid/trace/internal/companionapi"
	"trace.invalid/trace/internal/testutil"
)

func TestPinnedTLS13SessionResumptionPreservesPinning(t *testing.T) {
	t.Parallel()
	cert1, fp1 := generateTestCert(t)
	cert2, _ := generateTestCert(t)

	srv1 := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	srv1.TLS = &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{cert1},
	}
	srv1.StartTLS()
	defer srv1.Close()

	srv2 := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	srv2.TLS = &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{cert2},
	}
	srv2.StartTLS()
	defer srv2.Close()

	tlsCfg, err := PinnedTLSConfig(fp1)
	testutil.NoError(t, err)
	if tlsCfg.ClientSessionCache == nil {
		t.Fatal("expected ClientSessionCache to be enabled")
	}

	addr1 := strings.TrimPrefix(srv1.URL, "https://")
	dialer := &tls.Dialer{NetDialer: &net.Dialer{Timeout: 3 * time.Second}, Config: tlsCfg}

	// First handshake establishes TLS 1.3 session ticket.
	c1, err := dialer.DialContext(context.Background(), "tcp", addr1)
	if err != nil {
		t.Fatalf("first TLS dial failed: %v", err)
	}
	// Trigger a minimal HTTP request so TLS 1.3 NewSessionTicket post-handshake message arrives.
	_, _ = io.WriteString(c1, "GET / HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\n\r\n")
	_, _ = io.ReadAll(c1)
	_ = c1.Close()

	// Second handshake against the same pinned server should succeed (and resume when ticket cached).
	c2, err := dialer.DialContext(context.Background(), "tcp", addr1)
	if err != nil {
		t.Fatalf("second TLS dial failed: %v", err)
	}
	if !c2.(*tls.Conn).ConnectionState().DidResume {
		t.Log("note: server did not resume session ticket in this handshake, pinning still verified")
	}
	_ = c2.Close()

	// Connecting with the same config/session cache to a different cert MUST still be rejected.
	addr2 := strings.TrimPrefix(srv2.URL, "https://")
	if c3, err := dialer.DialContext(context.Background(), "tcp", addr2); err == nil {
		_ = c3.Close()
		t.Fatal("expected mismatched cert to be rejected even with session cache enabled")
	} else if ClassifyTransportError(err).Kind != KindCertChanged {
		t.Fatalf("Kind = %q, want %q (err=%v)", ClassifyTransportError(err).Kind, KindCertChanged, err)
	}
}

func TestConnectStatusStaggeredRaceBeatsSlowPrimaryAddr(t *testing.T) {
	t.Parallel()
	cert, fp := generateTestCert(t)

	// Slow/stalled server that holds connections open until canceled.
	slowRelease := make(chan struct{})
	t.Cleanup(func() { close(slowRelease) })
	slowSrv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-slowRelease:
		}
	}))
	slowSrv.TLS = &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{cert}}
	slowSrv.StartTLS()
	defer slowSrv.Close()

	// Fast healthy server.
	fastSrv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(companionapi.StatusResponse{
			Node:     "node-race",
			Name:     "FastPC",
			Version:  "0.2.0-dev",
			Protocol: companionapi.ProtocolVersion,
			Channel:  "stable",
			LoggedIn: true,
		})
	}))
	fastSrv.TLS = &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{cert}}
	fastSrv.StartTLS()
	defer fastSrv.Close()

	slowAddr := strings.TrimPrefix(slowSrv.URL, "https://")
	fastAddr := strings.TrimPrefix(fastSrv.URL, "https://")

	cli, err := NewClient(PairingRecord{
		Node:     "node-race",
		Name:     "FastPC",
		Channel:  "stable",
		FP:       fp,
		Addrs:    []string{slowAddr, fastAddr},
		LastAddr: slowAddr,
	}, "tok-race", "0.2.0-dev", "stable")
	testutil.NoError(t, err)
	defer cli.Close()

	start := time.Now()
	st, winAddr, err := cli.ConnectStatus(context.Background())
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("ConnectStatus failed: %v", err)
	}
	if winAddr != fastAddr || st.Name != "FastPC" {
		t.Fatalf("got addr=%q name=%q, want %q FastPC", winAddr, st.Name, fastAddr)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("staggered race took %v, expected <2s despite stalled primary", elapsed)
	}
}

func TestFetchBytesSingleflightCoalescingAndCancellation(t *testing.T) {
	t.Parallel()
	cert, fp := generateTestCert(t)
	payload := bytes.Repeat([]byte("THUMB-BYTES-"), 512)

	var hits atomic.Int32
	gate := make(chan struct{})
	started := make(chan struct{}, 4)
	t.Cleanup(func() {
		select {
		case <-gate:
		default:
			close(gate)
		}
	})

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		select {
		case started <- struct{}{}:
		default:
		}
		select {
		case <-gate:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "image/jpeg")
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(payload)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(payload)
	}))
	srv.TLS = &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{cert}}
	srv.StartTLS()
	defer srv.Close()

	addr := strings.TrimPrefix(srv.URL, "https://")
	cli, err := NewClient(PairingRecord{
		Node:     "n1",
		Channel:  "stable",
		FP:       fp,
		Addrs:    []string{addr},
		LastAddr: addr,
	}, "tok-sf", "0.2.0-dev", "stable")
	testutil.NoError(t, err)
	defer cli.Close()

	// 1. 6 concurrent callers for the same path -> exactly 1 upstream hit; partial cancel does not break peers.
	const nCallers = 6
	var wg sync.WaitGroup
	errs := make([]error, nCallers)
	results := make([][]byte, nCallers)
	ctx0, cancel0 := context.WithCancel(context.Background())
	defer cancel0()

	for i := 0; i < nCallers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			ctx := context.Background()
			if idx == 0 {
				ctx = ctx0
			}
			b, err := cli.FetchBytes(ctx, "/api/v1/media/item1/cover.jpg?w=480")
			results[idx] = b
			errs[idx] = err
		}(i)
	}

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for upstream request")
	}
	// Wait briefly until all 5 peers join the singleflight.
	deadline := time.Now().Add(time.Second)
	for cli.TransferSnapshot().CoalescedRequests < nCallers-1 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	// Cancel caller 0 while callers 1..5 stay waiting.
	cancel0()
	time.Sleep(20 * time.Millisecond)
	close(gate)
	wg.Wait()

	if hits.Load() != 1 {
		t.Fatalf("upstream hits = %d, want 1", hits.Load())
	}
	if KindOf(errs[0]) != KindCanceled {
		t.Fatalf("caller 0 err = %v, want KindCanceled", errs[0])
	}
	for i := 1; i < nCallers; i++ {
		if errs[i] != nil || !bytes.Equal(results[i], payload) {
			t.Fatalf("caller %d got err=%v len=%d, want payload len=%d", i, errs[i], len(results[i]), len(payload))
		}
	}
	snap := cli.TransferSnapshot()
	if snap.CoalescedRequests < nCallers-1 {
		t.Fatalf("CoalescedRequests = %d, want >= %d", snap.CoalescedRequests, nCallers-1)
	}

	// 2. When ALL waiters cancel, the upstream request context is canceled promptly.
	canceledCh := make(chan struct{}, 1)
	started2 := make(chan struct{}, 1)
	srv2 := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case started2 <- struct{}{}:
		default:
		}
		<-r.Context().Done()
		select {
		case canceledCh <- struct{}{}:
		default:
		}
	}))
	srv2.TLS = &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{cert}}
	srv2.StartTLS()
	defer srv2.Close()

	addr2 := strings.TrimPrefix(srv2.URL, "https://")
	cli2, err := NewClient(PairingRecord{Node: "n2", Channel: "stable", FP: fp, Addrs: []string{addr2}, LastAddr: addr2}, "tok", "0.2.0-dev", "stable")
	testutil.NoError(t, err)
	defer cli2.Close()

	cctx, ccancel := context.WithCancel(context.Background())
	doneCh := make(chan error, 1)
	go func() {
		_, err := cli2.FetchBytes(cctx, "/api/v1/media/item2/huge.jpg")
		doneCh <- err
	}()
	select {
	case <-started2:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for srv2 hit")
	}
	ccancel()
	select {
	case <-canceledCh:
	case <-time.After(2 * time.Second):
		t.Fatal("upstream request was not canceled when sole waiter canceled")
	}
	if err := <-doneCh; KindOf(err) != KindCanceled {
		t.Fatalf("canceled FetchBytes err = %v, want KindCanceled", err)
	}
}

func TestFetchBytesAndDoJSONRetryTransientJitterNotAuthOrPost(t *testing.T) {
	t.Parallel()
	cert, fp := generateTestCert(t)
	fullPayload := bytes.Repeat([]byte("JPEG-FULL-DATA-"), 128)

	var imgAttempts atomic.Int32
	var getAttempts atomic.Int32
	var postAttempts atomic.Int32
	var authAttempts atomic.Int32

	dropConnMidResponse := func(w http.ResponseWriter, contentLen int, partial []byte) {
		hj, ok := w.(http.Hijacker)
		if !ok {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		conn, rw, err := hj.Hijack()
		if err != nil {
			return
		}
		_, _ = fmt.Fprintf(rw, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\nContent-Type: application/octet-stream\r\n\r\n", contentLen)
		_, _ = rw.Write(partial)
		_ = rw.Flush()
		_ = conn.Close()
	}

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/media/k1/img.jpg":
			if imgAttempts.Add(1) == 1 {
				dropConnMidResponse(w, len(fullPayload), fullPayload[:64])
				return
			}
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(fullPayload)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(fullPayload)
		case "/api/v1/feed":
			if getAttempts.Add(1) == 1 {
				dropConnMidResponse(w, 200, []byte(`{"items":`))
				return
			}
			_ = json.NewEncoder(w).Encode(companionapi.FeedPageResponse{HasMore: true})
		case "/api/v1/checks":
			postAttempts.Add(1)
			dropConnMidResponse(w, 100, []byte(`{"ok":`))
		case "/api/v1/auth-fail":
			authAttempts.Add(1)
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"code":"unauthorized"}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	srv.TLS = &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{cert}}
	srv.StartTLS()
	defer srv.Close()

	addr := strings.TrimPrefix(srv.URL, "https://")
	cli, err := NewClient(PairingRecord{Node: "n1", Channel: "stable", FP: fp, Addrs: []string{addr}, LastAddr: addr}, "tok", "0.2.0-dev", "stable")
	testutil.NoError(t, err)
	defer cli.Close()

	// 1. Truncated image response retries and recovers cleanly.
	got, err := cli.FetchBytes(context.Background(), "/api/v1/media/k1/img.jpg")
	if err != nil {
		t.Fatalf("FetchBytes retry failed: %v", err)
	}
	if !bytes.Equal(got, fullPayload) || imgAttempts.Load() != 2 {
		t.Fatalf("FetchBytes got len=%d attempts=%d, want len=%d attempts=2", len(got), imgAttempts.Load(), len(fullPayload))
	}

	// 2. Idempotent GET DoJSON retries transient drop.
	var feed companionapi.FeedPageResponse
	if err := cli.DoJSON(context.Background(), http.MethodGet, "/api/v1/feed", nil, &feed); err != nil || !feed.HasMore || getAttempts.Load() != 2 {
		t.Fatalf("GET DoJSON retry = (err=%v, hasMore=%v, attempts=%d)", err, feed.HasMore, getAttempts.Load())
	}

	// 3. Non-idempotent POST MUST NOT retry.
	if err := cli.DoJSON(context.Background(), http.MethodPost, "/api/v1/checks", companionapi.CheckRequest{}, nil); err == nil {
		t.Fatal("expected POST error on dropped conn")
	}
	if postAttempts.Load() != 1 {
		t.Fatalf("POST attempts = %d, want 1 (must never retry mutations)", postAttempts.Load())
	}

	// 4. 401 Unauthorized MUST NOT retry.
	if err := cli.DoJSON(context.Background(), http.MethodGet, "/api/v1/auth-fail", nil, nil); KindOf(err) != KindUnauthorized {
		t.Fatalf("expected KindUnauthorized, got %v", err)
	}
	if authAttempts.Load() != 1 {
		t.Fatalf("401 attempts = %d, want 1", authAttempts.Load())
	}

	if cli.TransferSnapshot().RetriedRequests < 2 {
		t.Fatalf("expected >=2 RetriedRequests, got %+v", cli.TransferSnapshot())
	}
}

func TestMediaProxyMidStreamRangeResumeAndIfRangeSafety(t *testing.T) {
	t.Parallel()
	cert, fp := generateTestCert(t)

	const totalSize = 512 << 10
	payload := make([]byte, totalSize)
	for i := range payload {
		payload[i] = byte((i*31 + 7) & 0xff)
	}
	const wantToken = "tok-resume-video"
	const wantETag = `"80000-123456789"`

	var reqNum atomic.Int32
	var sawResumeRange atomic.Value
	var sawIfRange atomic.Value
	var simulateChangedFile atomic.Bool

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+wantToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		n := reqNum.Add(1)
		if n == 1 {
			// Drop connection abruptly after sending the first 128 KiB of a 512 KiB 200 OK response!
			hj, ok := w.(http.Hijacker)
			if !ok {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			conn, rw, err := hj.Hijack()
			if err != nil {
				return
			}
			_, _ = fmt.Fprintf(rw,
				"HTTP/1.1 200 OK\r\nContent-Type: video/mp4\r\nAccept-Ranges: bytes\r\nETag: %s\r\nCache-Control: no-store\r\nContent-Length: %d\r\n\r\n",
				wantETag, len(payload),
			)
			_, _ = rw.Write(payload[:128<<10])
			_ = rw.Flush()
			_ = conn.Close()
			return
		}
		sawResumeRange.Store(r.Header.Get("Range"))
		sawIfRange.Store(r.Header.Get("If-Range"))
		if simulateChangedFile.Load() {
			// File changed -> If-Range mismatch returns 200 OK instead of 206.
			w.Header().Set("Content-Type", "video/mp4")
			w.Header().Set("ETag", `"different-etag"`)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(payload)
			return
		}
		w.Header().Set("Content-Type", "video/mp4")
		w.Header().Set("ETag", wantETag)
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Cache-Control", "no-store")
		http.ServeContent(w, r, "video.mp4", time.Time{}, bytes.NewReader(payload))
	}))
	srv.TLS = &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{cert}}
	srv.StartTLS()
	defer srv.Close()

	pinned, err := PinnedHTTPClient(fp, 5*time.Second)
	testutil.NoError(t, err)
	proxy, err := NewMediaProxy(pinned, func() (string, string, string, string, bool) {
		return srv.URL, wantToken, "0.2.0-dev", "stable", true
	})
	testutil.NoError(t, err)
	defer proxy.Close()

	playURL, ticket, err := proxy.IssueTicket("bili:999", "P01.mp4")
	testutil.NoError(t, err)
	defer proxy.RevokeTicket(ticket)

	// 1. Mid-stream drop at 128 KiB resumes transparently and delivers exact 512 KiB.
	resp, err := http.Get(playURL)
	if err != nil {
		t.Fatalf("proxy GET failed: %v", err)
	}
	got, readErr := io.ReadAll(resp.Body)
	resp.Body.Close()
	if readErr != nil {
		t.Fatalf("proxy ReadAll failed: %v", readErr)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("resumed stream mismatch: got %d bytes, want %d bytes", len(got), len(payload))
	}
	if gotRange, _ := sawResumeRange.Load().(string); gotRange != "bytes=131072-524287" {
		t.Fatalf("resume Range = %q, want bytes=131072-524287", gotRange)
	}
	if gotIf, _ := sawIfRange.Load().(string); gotIf != wantETag {
		t.Fatalf("resume If-Range = %q, want %q", gotIf, wantETag)
	}
	snap := proxy.TransferSnapshot()
	if snap.RangeResumes != 1 || snap.MediaBytes != int64(len(payload)) {
		t.Fatalf("unexpected proxy stats: %+v", snap)
	}

	// 2. If server returns 200 OK on resume (If-Range mismatch), proxy aborts without splicing wrong bytes.
	reqNum.Store(0)
	simulateChangedFile.Store(true)
	resp2, err := http.Get(playURL)
	if err != nil {
		t.Fatalf("proxy GET #2 failed: %v", err)
	}
	got2, _ := io.ReadAll(resp2.Body)
	resp2.Body.Close()
	if len(got2) != 128<<10 {
		t.Fatalf("expected truncated abort at 128 KiB on If-Range mismatch, got %d bytes", len(got2))
	}
}

func TestMemoryImageCacheGetSharedAndStats(t *testing.T) {
	t.Parallel()
	c := NewMemoryImageCache(64)
	c.Put("k1", []byte("hello-world"))

	if _, ok := c.GetShared("missing"); ok {
		t.Fatal("expected cache miss")
	}
	got, ok := c.GetShared("k1")
	if !ok || string(got) != "hello-world" {
		t.Fatalf("GetShared = (%q, %v)", string(got), ok)
	}
	hits, misses, curBytes, count := c.Stats()
	if hits != 1 || misses != 1 || curBytes != 11 || count != 1 {
		t.Fatalf("Stats = (%d, %d, %d, %d), want (1, 1, 11, 1)", hits, misses, curBytes, count)
	}
	c.Clear()
	hits, misses, curBytes, count = c.Stats()
	if hits != 0 || misses != 0 || curBytes != 0 || count != 0 {
		t.Fatalf("after Clear Stats = (%d, %d, %d, %d)", hits, misses, curBytes, count)
	}
}

func TestDoJSONHeadWithPositiveContentLengthSucceedsWithoutRetry(t *testing.T) {
	t.Parallel()
	cert, fp := generateTestCert(t)
	var hits atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Method != http.MethodHead {
			t.Errorf("unexpected method %s", r.Method)
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Length", "4096")
		w.WriteHeader(http.StatusOK)
	}))
	srv.TLS = &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{cert}}
	srv.StartTLS()
	defer srv.Close()

	addr := strings.TrimPrefix(srv.URL, "https://")
	cli, err := NewClient(PairingRecord{
		Node:     "n-head",
		Channel:  "stable",
		FP:       fp,
		Addrs:    []string{addr},
		LastAddr: addr,
	}, "tok-head", "0.2.0-dev", "stable")
	testutil.NoError(t, err)
	defer cli.Close()

	if err := cli.DoJSON(context.Background(), http.MethodHead, "/api/v1/status", nil, nil); err != nil {
		t.Fatalf("HEAD with Content-Length > 0 failed: %v", err)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("HEAD hit count = %d, want 1 (zero spurious retries)", got)
	}
}

func BenchmarkMediaProxyStream4MiB(b *testing.B) {
	payload := bytes.Repeat([]byte("TRACE-STREAM-BENCH-PAYLOAD-01234"), (4<<20)/32)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp4")
		w.Header().Set("ETag", `"bench-4mib"`)
		http.ServeContent(w, r, "P01.mp4", time.Unix(1700000000, 0), bytes.NewReader(payload))
	}))
	defer srv.Close()

	sum := sha256.Sum256(srv.Certificate().Raw)
	fp := hex.EncodeToString(sum[:])
	pinned, err := PinnedHTTPClient(fp, 15*time.Second)
	if err != nil {
		b.Fatal(err)
	}
	proxy, err := NewMediaProxy(pinned, func() (string, string, string, string, bool) {
		return srv.URL, "bench-token", "0.2.0-dev", "stable", true
	})
	if err != nil {
		b.Fatal(err)
	}
	defer proxy.Close()

	playURL, ticket, err := proxy.IssueTicket("bili:bench", "P01.mp4")
	if err != nil {
		b.Fatal(err)
	}
	defer proxy.RevokeTicket(ticket)

	b.SetBytes(int64(len(payload)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		resp, err := http.Get(playURL)
		if err != nil {
			b.Fatal(err)
		}
		n, err := io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if err != nil || n != int64(len(payload)) {
			b.Fatalf("stream copy = (%d, %v), want %d", n, err, len(payload))
		}
	}
}

func BenchmarkClientPooledConcurrentThumbFetch(b *testing.B) {
	thumb := bytes.Repeat([]byte{0xff, 0xd8, 0xaa, 0x55}, 8<<10) // 32 KiB synthetic thumb
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg")
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(thumb)))
		_, _ = w.Write(thumb)
	}))
	defer srv.Close()

	sum := sha256.Sum256(srv.Certificate().Raw)
	fp := hex.EncodeToString(sum[:])
	addr := strings.TrimPrefix(srv.URL, "https://")
	c, err := NewClient(PairingRecord{
		Node:     "bench-node",
		Channel:  "stable",
		FP:       fp,
		Addrs:    []string{addr},
		LastAddr: addr,
	}, "bench-token", "0.2.0-dev", "stable")
	if err != nil {
		b.Fatal(err)
	}
	defer c.Close()

	// Warm connection pool & TLS 1.3 session cache.
	if _, err := c.FetchBytes(context.Background(), "/api/v1/media/bili:0/cover.jpg?w=480"); err != nil {
		b.Fatal(err)
	}

	b.SetBytes(int64(len(thumb)))
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		idx := 0
		for pb.Next() {
			idx++
			path := fmt.Sprintf("/api/v1/media/bili:%d/cover.jpg?w=480", idx%64)
			if _, err := c.FetchBytes(context.Background(), path); err != nil {
				b.Error(err)
				return
			}
		}
	})
}
