package companionclient

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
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

	"trace.invalid/trace/internal/companionapi"
)

func startTestTLSServer(t *testing.T, handler http.HandlerFunc) (*httptest.Server, string, string) {
	t.Helper()
	cert, fp := generateTestCert(t)
	srv := httptest.NewUnstartedServer(handler)
	srv.TLS = &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{cert},
	}
	srv.StartTLS()
	return srv, strings.TrimPrefix(srv.URL, "https://"), fp
}

func sha256HexBytes(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func TestCheckMobileUpdateAndFallbackAddr(t *testing.T) {
	t.Parallel()

	var gotABI, gotCode, gotAuth, gotChannel string
	srv, addr, fp := startTestTLSServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != companionapi.PathMobileUpdate {
			http.NotFound(w, r)
			return
		}
		gotABI = r.URL.Query().Get("abi")
		gotCode = r.URL.Query().Get("currentVersionCode")
		gotAuth = r.Header.Get("Authorization")
		gotChannel = r.Header.Get(companionapi.HeaderChannel)
		_ = json.NewEncoder(w).Encode(companionapi.MobileUpdateResponse{
			Available:      true,
			Channel:        companionapi.ChannelDev,
			PackageName:    companionapi.AndroidPackageDev,
			VersionName:    "0.1.2-dev.202612171200",
			VersionCode:    180000123,
			MinSDK:         26,
			ABIs:           []string{"x86_64", "arm64-v8a"},
			SizeBytes:      1024,
			SHA256:         strings.Repeat("A", 64),
			CertSHA256:     strings.Repeat("B", 64),
			FileName:       "trace-dev-0.1.2.apk",
			MinProtocol:    "1",
			TargetProtocol: "1",
		})
	})
	defer srv.Close()

	// Dead first address forces candidate fallback to the working second address.
	rec := PairingRecord{
		Node:     "node-upd",
		Name:     "Desk-PC",
		Channel:  "dev",
		FP:       fp,
		Addrs:    []string{"127.0.0.1:1", addr},
		LastAddr: "127.0.0.1:1",
	}
	cli, err := NewClient(rec, "tok-update-secret-123456", "0.1.1-dev", "dev")
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	resp, err := cli.CheckMobileUpdate(ctx, "x86_64", 180000001)
	if err != nil {
		t.Fatalf("CheckMobileUpdate failed: %v", err)
	}
	if !resp.Available || resp.VersionCode != 180000123 || resp.PackageName != companionapi.AndroidPackageDev {
		t.Fatalf("unexpected response: %+v", resp)
	}
	if resp.SHA256 != strings.Repeat("a", 64) || resp.CertSHA256 != strings.Repeat("b", 64) {
		t.Fatalf("expected normalized lowercase hashes, got sha=%q cert=%q", resp.SHA256, resp.CertSHA256)
	}
	if gotABI != "x86_64" || gotCode != "180000001" || gotAuth != "Bearer tok-update-secret-123456" || gotChannel != "dev" {
		t.Fatalf("unexpected request metadata: abi=%q code=%q auth=%q ch=%q", gotABI, gotCode, gotAuth, gotChannel)
	}
	if cli.ActiveAddr() != addr {
		t.Fatalf("expected ActiveAddr updated to %q, got %q", addr, cli.ActiveAddr())
	}
}

func TestDownloadMobileAPKFullAndReuse(t *testing.T) {
	t.Parallel()

	payload := bytes.Repeat([]byte("TRACE-APK-PAYLOAD-"), 16384) // ~288 KiB
	wantSHA := sha256HexBytes(payload)
	var hits atomic.Int32

	srv, addr, fp := startTestTLSServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != companionapi.PathMobileUpdateAPK {
			http.NotFound(w, r)
			return
		}
		if r.URL.Query().Get("sha256") != wantSHA {
			w.WriteHeader(http.StatusConflict)
			return
		}
		hits.Add(1)
		w.Header().Set("Content-Type", "application/vnd.android.package-archive")
		w.Header().Set(companionapi.HeaderAPKSHA256, wantSHA)
		w.Header().Set("ETag", fmt.Sprintf(`"%s"`, wantSHA))
		http.ServeContent(w, r, "trace-dev.apk", time.Unix(1700000000, 0), bytes.NewReader(payload))
	})
	defer srv.Close()

	cli, err := NewClient(PairingRecord{Node: "n1", Channel: "dev", FP: fp, Addrs: []string{addr}, LastAddr: addr}, "tok-123", "0.1.1-dev", "dev")
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()

	updatesDir := filepath.Join(t.TempDir(), "updates")
	var verifyCalls atomic.Int32
	var lastDownloaded, lastTotal int64
	apkPath, err := cli.DownloadMobileAPK(context.Background(), DownloadAPKOptions{
		UpdatesDir:     updatesDir,
		ExpectedSHA256: wantSHA,
		ExpectedSize:   int64(len(payload)),
		OnVerifying:    func() { verifyCalls.Add(1) },
	}, func(downloaded, total, _ int64) {
		lastDownloaded = downloaded
		lastTotal = total
	})
	if err != nil {
		t.Fatalf("DownloadMobileAPK failed: %v", err)
	}
	wantFinal := filepath.Join(updatesDir, wantSHA[:16]+".apk")
	if apkPath != wantFinal {
		t.Fatalf("unexpected apkPath %q, want %q", apkPath, wantFinal)
	}
	if _, err := os.Stat(filepath.Join(updatesDir, wantSHA[:16]+".apk.part")); !os.IsNotExist(err) {
		t.Fatalf("expected .part removed after atomic rename, stat err=%v", err)
	}
	gotBytes, err := os.ReadFile(apkPath)
	if err != nil || !bytes.Equal(gotBytes, payload) {
		t.Fatalf("downloaded file mismatch: err=%v len=%d", err, len(gotBytes))
	}
	if verifyCalls.Load() != 1 || lastDownloaded != int64(len(payload)) || lastTotal != int64(len(payload)) {
		t.Fatalf("unexpected callbacks: verify=%d downloaded=%d total=%d", verifyCalls.Load(), lastDownloaded, lastTotal)
	}

	// Second call reuses already verified final APK without hitting the server again.
	apkPath2, err := cli.DownloadMobileAPK(context.Background(), DownloadAPKOptions{
		UpdatesDir:     updatesDir,
		ExpectedSHA256: wantSHA,
		ExpectedSize:   int64(len(payload)),
	}, nil)
	if err != nil || apkPath2 != apkPath {
		t.Fatalf("expected verified APK fast-path reuse, got path=%q err=%v", apkPath2, err)
	}
	if hits.Load() != 1 {
		t.Fatalf("expected exactly 1 HTTP hit with reuse, got %d", hits.Load())
	}
}

func TestDownloadMobileAPKCancelAndRangeResume(t *testing.T) {
	t.Parallel()

	payload := make([]byte, 512<<10) // 512 KiB
	for i := range payload {
		payload[i] = byte((i*31 + 17) & 0xff)
	}
	wantSHA := sha256HexBytes(payload)

	var (
		mu             sync.Mutex
		rangeHeaders   []string
		ifRangeHeaders []string
		gate           = make(chan struct{})
		halfSent       = make(chan struct{})
		firstReqOnce   sync.Once
	)
	t.Cleanup(func() {
		select {
		case <-gate:
		default:
			close(gate)
		}
	})

	srv, addr, fp := startTestTLSServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != companionapi.PathMobileUpdateAPK {
			http.NotFound(w, r)
			return
		}
		if r.URL.Query().Get("sha256") != wantSHA {
			w.WriteHeader(http.StatusConflict)
			return
		}
		rng := r.Header.Get("Range")
		mu.Lock()
		rangeHeaders = append(rangeHeaders, rng)
		ifRangeHeaders = append(ifRangeHeaders, r.Header.Get("If-Range"))
		mu.Unlock()

		w.Header().Set("Content-Type", "application/vnd.android.package-archive")
		w.Header().Set(companionapi.HeaderAPKSHA256, wantSHA)
		w.Header().Set("ETag", fmt.Sprintf(`"%s"`, wantSHA))
		w.Header().Set("Accept-Ranges", "bytes")

		if rng == "" {
			// First request: write first 192 KiB then block until client cancels.
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(payload)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(payload[:192<<10])
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			firstReqOnce.Do(func() { close(halfSent) })
			select {
			case <-r.Context().Done():
			case <-gate:
			}
			return
		}

		http.ServeContent(w, r, "trace-dev.apk", time.Unix(1700000000, 0), bytes.NewReader(payload))
	})
	defer srv.Close()

	cli, err := NewClient(PairingRecord{Node: "n1", Channel: "dev", FP: fp, Addrs: []string{addr}, LastAddr: addr}, "tok-resume", "0.1.1-dev", "dev")
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()

	updatesDir := filepath.Join(t.TempDir(), "updates")
	dlCtx, cancel := context.WithCancel(context.Background())

	errCh := make(chan error, 1)
	go func() {
		_, dlErr := cli.DownloadMobileAPK(dlCtx, DownloadAPKOptions{
			UpdatesDir:     updatesDir,
			ExpectedSHA256: wantSHA,
			ExpectedSize:   int64(len(payload)),
		}, func(downloaded, _, _ int64) {
			if downloaded >= 64<<10 {
				cancel()
			}
		})
		errCh <- dlErr
	}()

	select {
	case <-halfSent:
		// Wait briefly for client to flush partial bytes, then cancel if not already canceled.
		time.Sleep(40 * time.Millisecond)
		cancel()
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for first half")
	}

	firstErr := <-errCh
	if KindOf(firstErr) != KindCanceled {
		t.Fatalf("expected KindCanceled after cancel, got %v", firstErr)
	}

	partPath := filepath.Join(updatesDir, wantSHA[:16]+".apk.part")
	partInfo, err := os.Stat(partPath)
	if err != nil || partInfo.Size() <= 0 || partInfo.Size() >= int64(len(payload)) {
		t.Fatalf("expected non-empty partial .part retained for resume, info=%v err=%v", partInfo, err)
	}
	savedOffset := partInfo.Size()

	// Resume download from savedOffset using Range!
	apkPath, err := cli.DownloadMobileAPK(context.Background(), DownloadAPKOptions{
		UpdatesDir:     updatesDir,
		ExpectedSHA256: wantSHA,
		ExpectedSize:   int64(len(payload)),
	}, nil)
	if err != nil {
		t.Fatalf("resumed DownloadMobileAPK failed: %v", err)
	}
	got, err := os.ReadFile(apkPath)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("resumed APK bytes do not match original payload (len=%d err=%v)", len(got), err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(rangeHeaders) != 2 {
		t.Fatalf("expected 2 requests (initial + resume), got %v", rangeHeaders)
	}
	wantRange := fmt.Sprintf("bytes=%d-", savedOffset)
	if rangeHeaders[1] != wantRange {
		t.Fatalf("expected Range header %q, got %q", wantRange, rangeHeaders[1])
	}
	if ifRangeHeaders[1] != fmt.Sprintf(`"%s"`, wantSHA) {
		t.Fatalf("expected If-Range %q, got %q", fmt.Sprintf(`"%s"`, wantSHA), ifRangeHeaders[1])
	}
}

func TestDownloadMobileAPK409And416ResetFromZero(t *testing.T) {
	t.Parallel()

	payload := bytes.Repeat([]byte("APK-RESET-DATA-"), 4096)
	wantSHA := sha256HexBytes(payload)

	for _, statusCode := range []int{http.StatusConflict, http.StatusRequestedRangeNotSatisfiable} {
		t.Run(fmt.Sprintf("status_%d_resets_part_and_retries_from_0", statusCode), func(t *testing.T) {
			var sawRange, sawFull atomic.Int32
			srv, addr, fp := startTestTLSServer(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Range") != "" {
					sawRange.Add(1)
					w.WriteHeader(statusCode)
					return
				}
				sawFull.Add(1)
				w.Header().Set(companionapi.HeaderAPKSHA256, wantSHA)
				w.Header().Set("ETag", fmt.Sprintf(`"%s"`, wantSHA))
				http.ServeContent(w, r, "trace-dev.apk", time.Unix(1700000000, 0), bytes.NewReader(payload))
			})
			defer srv.Close()

			cli, err := NewClient(PairingRecord{Node: "n1", Channel: "dev", FP: fp, Addrs: []string{addr}, LastAddr: addr}, "tok-reset", "0.1.1-dev", "dev")
			if err != nil {
				t.Fatal(err)
			}
			defer cli.Close()

			updatesDir := filepath.Join(t.TempDir(), "updates")
			if err := os.MkdirAll(updatesDir, 0o700); err != nil {
				t.Fatal(err)
			}
			// Seed a stale .part file to trigger Range on attempt 0.
			partPath := filepath.Join(updatesDir, wantSHA[:16]+".apk.part")
			if err := os.WriteFile(partPath, []byte("stale-partial-prefix"), 0o600); err != nil {
				t.Fatal(err)
			}

			apkPath, err := cli.DownloadMobileAPK(context.Background(), DownloadAPKOptions{
				UpdatesDir:     updatesDir,
				ExpectedSHA256: wantSHA,
				ExpectedSize:   int64(len(payload)),
			}, nil)
			if err != nil {
				t.Fatalf("expected clean reset & download from 0 on %d, got err=%v", statusCode, err)
			}
			got, err := os.ReadFile(apkPath)
			if err != nil || !bytes.Equal(got, payload) {
				t.Fatalf("payload mismatch after %d reset", statusCode)
			}
			if sawRange.Load() != 1 || sawFull.Load() != 1 {
				t.Fatalf("expected 1 ranged + 1 full retry, got range=%d full=%d", sawRange.Load(), sawFull.Load())
			}
		})
	}

	t.Run("permanent_409_deletes_part_and_returns_conflict", func(t *testing.T) {
		srv, addr, fp := startTestTLSServer(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(companionapi.ErrorBody{
				Error: companionapi.ErrorDetail{Code: companionapi.CodeConflict, Message: "安装包已更新"},
			})
		})
		defer srv.Close()

		cli, err := NewClient(PairingRecord{Node: "n1", Channel: "dev", FP: fp, Addrs: []string{addr}, LastAddr: addr}, "tok-409", "0.1.1-dev", "dev")
		if err != nil {
			t.Fatal(err)
		}
		defer cli.Close()

		updatesDir := filepath.Join(t.TempDir(), "updates")
		_ = os.MkdirAll(updatesDir, 0o700)
		partPath := filepath.Join(updatesDir, wantSHA[:16]+".apk.part")
		_ = os.WriteFile(partPath, []byte("old-part"), 0o600)

		_, err = cli.DownloadMobileAPK(context.Background(), DownloadAPKOptions{
			UpdatesDir:     updatesDir,
			ExpectedSHA256: wantSHA,
			ExpectedSize:   int64(len(payload)),
		}, nil)
		if err == nil {
			t.Fatal("expected error on permanent 409")
		}
		ce, ok := err.(*Error)
		if !ok || ce.Status != http.StatusConflict {
			t.Fatalf("expected HTTP 409 error, got %#v", err)
		}
		if _, statErr := os.Stat(partPath); !os.IsNotExist(statErr) {
			t.Fatalf("expected .part deleted after 409 conflict, stat err=%v", statErr)
		}
	})
}

func TestDownloadMobileAPKSHA256MismatchDeletesCorruptFile(t *testing.T) {
	t.Parallel()

	goodPayload := bytes.Repeat([]byte("GOOD-APK-BYTES-"), 2048)
	wantSHA := sha256HexBytes(goodPayload)

	t.Run("tampered_full_stream", func(t *testing.T) {
		badPayload := append([]byte(nil), goodPayload...)
		badPayload[100] ^= 0xff

		srv, addr, fp := startTestTLSServer(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set(companionapi.HeaderAPKSHA256, wantSHA)
			http.ServeContent(w, r, "trace-dev.apk", time.Unix(1700000000, 0), bytes.NewReader(badPayload))
		})
		defer srv.Close()

		cli, err := NewClient(PairingRecord{Node: "n1", Channel: "dev", FP: fp, Addrs: []string{addr}, LastAddr: addr}, "tok-bad", "0.1.1-dev", "dev")
		if err != nil {
			t.Fatal(err)
		}
		defer cli.Close()

		updatesDir := filepath.Join(t.TempDir(), "updates")
		_, err = cli.DownloadMobileAPK(context.Background(), DownloadAPKOptions{
			UpdatesDir:     updatesDir,
			ExpectedSHA256: wantSHA,
			ExpectedSize:   int64(len(goodPayload)),
		}, nil)
		if err == nil || !strings.Contains(err.Error(), "SHA-256") {
			t.Fatalf("expected SHA-256 verification error, got %v", err)
		}
		for _, suffix := range []string{".apk", ".apk.part"} {
			if _, statErr := os.Stat(filepath.Join(updatesDir, wantSHA[:16]+suffix)); !os.IsNotExist(statErr) {
				t.Fatalf("expected corrupt %s deleted, statErr=%v", suffix, statErr)
			}
		}
	})

	t.Run("corrupted_resumed_prefix_caught_by_full_stream_hash", func(t *testing.T) {
		srv, addr, fp := startTestTLSServer(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set(companionapi.HeaderAPKSHA256, wantSHA)
			w.Header().Set("ETag", fmt.Sprintf(`"%s"`, wantSHA))
			http.ServeContent(w, r, "trace-dev.apk", time.Unix(1700000000, 0), bytes.NewReader(goodPayload))
		})
		defer srv.Close()

		cli, err := NewClient(PairingRecord{Node: "n1", Channel: "dev", FP: fp, Addrs: []string{addr}, LastAddr: addr}, "tok-bad-prefix", "0.1.1-dev", "dev")
		if err != nil {
			t.Fatal(err)
		}
		defer cli.Close()

		updatesDir := filepath.Join(t.TempDir(), "updates")
		_ = os.MkdirAll(updatesDir, 0o700)
		corruptPrefix := append([]byte(nil), goodPayload[:4096]...)
		corruptPrefix[0] ^= 0xff
		partPath := filepath.Join(updatesDir, wantSHA[:16]+".apk.part")
		if err := os.WriteFile(partPath, corruptPrefix, 0o600); err != nil {
			t.Fatal(err)
		}

		_, err = cli.DownloadMobileAPK(context.Background(), DownloadAPKOptions{
			UpdatesDir:     updatesDir,
			ExpectedSHA256: wantSHA,
			ExpectedSize:   int64(len(goodPayload)),
		}, nil)
		if err == nil || !strings.Contains(err.Error(), "SHA-256") {
			t.Fatalf("expected full-file SHA-256 check to catch corrupted prefix, got %v", err)
		}
		if _, statErr := os.Stat(partPath); !os.IsNotExist(statErr) {
			t.Fatalf("expected corrupt .part deleted, statErr=%v", statErr)
		}
	})
}

func TestProtocolMismatchExemptUpdateChannelAndWSEvent(t *testing.T) {
	t.Parallel()

	apkData := []byte("PK\x03\x04SYNTHETIC-PROTOCOL-RESCUE-APK-DATA")
	wantSHA := sha256HexBytes(apkData)

	srv, addr, fp := startTestTLSServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok-rescue" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case companionapi.PathStatus:
			// Simulate desktop upgraded to ProtocolVersion="2".
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set(companionapi.HeaderProtocol, "2")
			w.Header().Set(companionapi.HeaderVersion, "0.2.0-dev")
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(companionapi.ErrorBody{
				Error: companionapi.ErrorDetail{
					Code:           companionapi.CodeProtocolMismatch,
					Message:        "协议版本不兼容",
					ServerProtocol: "2",
					ServerVersion:  "0.2.0-dev",
					ClientProtocol: "1",
				},
			})
		case companionapi.PathMobileUpdate:
			// Exempted from protocol equality check while strictly checking Bearer token.
			_ = json.NewEncoder(w).Encode(companionapi.MobileUpdateResponse{
				Available:      true,
				Channel:        companionapi.ChannelDev,
				PackageName:    companionapi.AndroidPackageDev,
				VersionName:    "0.2.0-dev",
				VersionCode:    190000002,
				ABIs:           []string{"x86_64"},
				SizeBytes:      int64(len(apkData)),
				SHA256:         wantSHA,
				CertSHA256:     strings.Repeat("c", 64),
				MinProtocol:    "2",
				TargetProtocol: "2",
			})
		case companionapi.PathMobileUpdateAPK:
			w.Header().Set(companionapi.HeaderAPKSHA256, wantSHA)
			w.Header().Set("ETag", fmt.Sprintf(`"%s"`, wantSHA))
			http.ServeContent(w, r, "trace-dev.apk", time.Unix(1700000000, 0), bytes.NewReader(apkData))
		case companionapi.PathEvents:
			hijackAndSendWSFrames(t, w, r, []companionapi.EventFrame{{
				Type:      companionapi.EventMobileUpdateChanged,
				Key:       wantSHA,
				Timestamp: time.Now().UTC().Format(time.RFC3339),
			}})
		default:
			http.NotFound(w, r)
		}
	})
	defer srv.Close()

	cli, err := NewClient(PairingRecord{Node: "n1", Channel: "dev", FP: fp, Addrs: []string{addr}, LastAddr: addr}, "tok-rescue", "0.1.1-dev", "dev")
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()

	// 1. Regular /status returns KindProtocolMismatch (UpdateSide="mobile").
	_, _, statusErr := cli.ConnectStatus(context.Background())
	if KindOf(statusErr) != KindProtocolMismatch {
		t.Fatalf("expected KindProtocolMismatch, got %v", statusErr)
	}
	if ce := statusErr.(*Error); ce.UpdateSide != "mobile" {
		t.Fatalf("expected UpdateSide=mobile, got %q", ce.UpdateSide)
	}

	// 2. CheckMobileUpdate and DownloadMobileAPK still succeed over pinned TLS + Bearer token.
	upd, err := cli.CheckMobileUpdate(context.Background(), "x86_64", 190000001)
	if err != nil || !upd.Available || upd.SHA256 != wantSHA {
		t.Fatalf("CheckMobileUpdate failed under protocol_mismatch: upd=%+v err=%v", upd, err)
	}
	apkPath, err := cli.DownloadMobileAPK(context.Background(), DownloadAPKOptions{
		UpdatesDir:     filepath.Join(t.TempDir(), "updates"),
		ExpectedSHA256: wantSHA,
		ExpectedSize:   int64(len(apkData)),
	}, nil)
	if err != nil {
		t.Fatalf("DownloadMobileAPK failed under protocol_mismatch: %v", err)
	}
	got, err := os.ReadFile(apkPath)
	if err != nil || !bytes.Equal(got, apkData) {
		t.Fatalf("downloaded rescue APK mismatch: err=%v", err)
	}

	// 3. WebSocket receives and forwards companionapi.EventMobileUpdateChanged.
	ec, err := cli.DialEvents(context.Background(), 5*time.Second)
	if err != nil {
		t.Fatalf("DialEvents failed: %v", err)
	}
	defer ec.Close()
	ev, err := ec.ReadEvent(context.Background())
	if err != nil {
		t.Fatalf("ReadEvent failed: %v", err)
	}
	if ev.Type != companionapi.EventMobileUpdateChanged || ev.Key != wantSHA {
		t.Fatalf("unexpected WS event: %+v", ev)
	}
}

func hijackAndSendWSFrames(t *testing.T, w http.ResponseWriter, r *http.Request, frames []companionapi.EventFrame) {
	t.Helper()
	key := r.Header.Get("Sec-WebSocket-Key")
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "no hijack", http.StatusInternalServerError)
		return
	}
	conn, rw, err := hj.Hijack()
	if err != nil {
		return
	}
	defer conn.Close()

	accept := wsAcceptKey(key)
	_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Accept: " + accept + "\r\n\r\n")
	for _, fr := range frames {
		b, _ := json.Marshal(fr)
		hdr := []byte{0x81}
		switch {
		case len(b) <= 125:
			hdr = append(hdr, byte(len(b)))
		case len(b) <= 0xffff:
			hdr = append(hdr, 126, byte(len(b)>>8), byte(len(b)))
		}
		_, _ = rw.Write(hdr)
		_, _ = rw.Write(b)
	}
	_ = rw.Flush()
	time.Sleep(50 * time.Millisecond)
}
