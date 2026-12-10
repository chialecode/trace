package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/site"
	"github.com/chialecode/trace/internal/sitecheck"
)

func TestDispatchActSkeletonGuards(t *testing.T) {
	t.Parallel()

	if err := dispatchAct("", ".", "", 20*time.Second, registeredActs); err == nil {
		t.Fatal("expected error when -act is empty")
	}
	if err := dispatchAct("act099", ".", "", 31*time.Second, registeredActs); err == nil || !strings.Contains(err.Error(), "30s") {
		t.Fatalf("expected 30s recording cap error, got: %v", err)
	}
	for _, retired := range []string{"act006", "act007", "act010", "act024", "act030"} {
		if err := dispatchAct(retired, ".", "", 20*time.Second, registeredActs); err == nil || !strings.Contains(err.Error(), "retired") {
			t.Fatalf("expected retired authorization error for %s, got: %v", retired, err)
		}
	}

	var gotRoot, gotOut string
	var gotRecord time.Duration
	handlers := map[string]actHandler{
		"act999": func(root, out string, recordFor time.Duration) error {
			gotRoot, gotOut, gotRecord = root, out, recordFor
			return nil
		},
	}
	if err := dispatchAct("act999", "/repo", "", 15*time.Second, handlers); err != nil {
		t.Fatalf("dispatchAct registered handler failed: %v", err)
	}
	wantOut := filepath.Join("artifacts", "site-check", "act999.json")
	if gotRoot != "/repo" || gotOut != wantOut || gotRecord != 15*time.Second {
		t.Fatalf("dispatch args = (%q, %q, %v), want (%q, %q, %v)", gotRoot, gotOut, gotRecord, "/repo", wantOut, 15*time.Second)
	}
}

func TestCategoryAllowlistBlocksDisallowedEndpointsBeforeGate(t *testing.T) {
	t.Parallel()
	noopOK := func(counter *atomic.Int64, status int) http.RoundTripper {
		return roundTrip(func(r *http.Request) (*http.Response, error) {
			counter.Add(1)
			return &http.Response{
				StatusCode: status,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       http.NoBody,
			}, nil
		})
	}

	limits := map[string]int{
		"nav":            1,
		"dynamic_detail": 1,
		"zero_cap":       0,
	}
	classify := func(r *http.Request) (string, bool) {
		switch r.URL.Path {
		case "/nav":
			return "nav", false
		case "/detail":
			return "dynamic_detail", false
		case "/zero":
			return "zero_cap", false
		case "/media.mp4":
			return "media", true
		default:
			return "other", false
		}
	}

	t.Run("disallowed and zero-limit endpoints blocked before upstream and ledger", func(t *testing.T) {
		t.Parallel()
		gate, err := sitecheck.OpenGate(t.TempDir(), sitecheck.Limits{
			ActID: "act-allowlist", MaxRuns: 1, MaxAPICalls: 2, MaxByCategory: limits,
		})
		if err != nil {
			t.Fatal(err)
		}
		var upstream atomic.Int64
		ck := &checker{
			gate:      gate,
			apiLimits: limits,
			classify:  classify,
			vod:       &mediaBudget{name: "vod", maxRequests: 1, maxBytes: 1024},
			live:      &mediaBudget{name: "live"},
			statuses:  map[string]int{},
		}
		rt := ck.wrap(noopOK(&upstream, http.StatusOK))

		for _, rawURL := range []string{
			"https://api.example.invalid/unknown",
			"https://api.example.invalid/zero",
		} {
			req, _ := http.NewRequest(http.MethodGet, rawURL, nil)
			if _, err := rt.RoundTrip(req); !errors.Is(err, sitecheck.ErrQuotaExceeded) {
				t.Fatalf("%s: expected ErrQuotaExceeded, got %v", rawURL, err)
			}
		}
		if upstream.Load() != 0 || gate.Usage().APICalls != 0 {
			t.Fatalf("disallowed requests hit upstream (%d) or ledger (%d)", upstream.Load(), gate.Usage().APICalls)
		}

		for _, rawURL := range []string{
			"https://api.example.invalid/nav",
			"https://api.example.invalid/detail",
		} {
			req, _ := http.NewRequest(http.MethodGet, rawURL, nil)
			if _, err := rt.RoundTrip(req); err != nil {
				t.Fatalf("allowed %s failed: %v", rawURL, err)
			}
		}
		if upstream.Load() != 2 || gate.Usage().APICalls != 2 {
			t.Fatalf("expected 2 allowed calls, got upstream=%d ledger=%d", upstream.Load(), gate.Usage().APICalls)
		}

		// Exceeding total API cap is blocked before upstream.
		req, _ := http.NewRequest(http.MethodGet, "https://api.example.invalid/nav", nil)
		if _, err := rt.RoundTrip(req); !errors.Is(err, sitecheck.ErrQuotaExceeded) {
			t.Fatalf("over-cap request: expected ErrQuotaExceeded, got %v", err)
		}
		if upstream.Load() != 2 {
			t.Fatalf("over-cap request reached upstream: %d", upstream.Load())
		}
	})

	t.Run("http 412 trips stop latch and blocks subsequent requests", func(t *testing.T) {
		t.Parallel()
		gate, err := sitecheck.OpenGate(t.TempDir(), sitecheck.Limits{
			ActID: "act-stop412", MaxRuns: 1, MaxAPICalls: 4, MaxByCategory: map[string]int{"nav": 4},
		})
		if err != nil {
			t.Fatal(err)
		}
		var upstream atomic.Int64
		ck := &checker{
			gate:      gate,
			apiLimits: map[string]int{"nav": 4},
			classify:  classify,
			vod:       &mediaBudget{name: "vod", maxRequests: 1, maxBytes: 1024},
			statuses:  map[string]int{},
		}
		rt := ck.wrap(noopOK(&upstream, http.StatusPreconditionFailed))

		req1, _ := http.NewRequest(http.MethodGet, "https://api.example.invalid/nav", nil)
		if _, err := rt.RoundTrip(req1); err != nil {
			t.Fatalf("first request err = %v", err)
		}
		if ck.stopReason() != "http_412" {
			t.Fatalf("stopReason = %q, want http_412", ck.stopReason())
		}
		req2, _ := http.NewRequest(http.MethodGet, "https://api.example.invalid/nav", nil)
		if _, err := rt.RoundTrip(req2); err == nil || !strings.Contains(err.Error(), "http_412") {
			t.Fatalf("second request after 412 err = %v, want stopped error", err)
		}
		if upstream.Load() != 1 || gate.Usage().APICalls != 1 {
			t.Fatalf("post-stop request hit upstream (%d) or ledger (%d)", upstream.Load(), gate.Usage().APICalls)
		}
	})

	t.Run("media budget blocks over-cap requests before upstream", func(t *testing.T) {
		t.Parallel()
		var upstream atomic.Int64
		ck := &checker{
			classify: classify,
			vod:      &mediaBudget{name: "vod", maxRequests: 1, maxBytes: 1024},
			statuses: map[string]int{},
		}
		rt := ck.wrap(noopOK(&upstream, http.StatusOK))

		req1, _ := http.NewRequest(http.MethodGet, "https://cdn.example.invalid/media.mp4", nil)
		if _, err := rt.RoundTrip(req1); err != nil {
			t.Fatalf("first media request failed: %v", err)
		}
		req2, _ := http.NewRequest(http.MethodGet, "https://cdn.example.invalid/media.mp4", nil)
		if _, err := rt.RoundTrip(req2); !errors.Is(err, sitecheck.ErrQuotaExceeded) {
			t.Fatalf("second media request err = %v, want ErrQuotaExceeded", err)
		}
		if upstream.Load() != 1 {
			t.Fatalf("over-cap media request reached upstream (%d)", upstream.Load())
		}
	})
}

func TestStepRunnerPanicRecoveryAndStopPropagation(t *testing.T) {
	t.Parallel()
	const cookie = "sessionid=SYNTH_PANIC_SECRET_01; theme=false"
	ck := &checker{}
	var steps []step
	runner := &stepRunner{
		steps:      &steps,
		stopReason: ck.stopReason,
		tripStop:   ck.tripStop,
		classifyErr: func(err error) string {
			if strings.Contains(err.Error(), "risk_hit") {
				return "risk_control"
			}
			return "panic"
		},
		scrubErr: func(s string) string {
			return redact(s, cookie)
		},
		stopOnKinds: map[string]bool{"risk_control": true},
	}

	ok1 := runner.run("step_panic", func(facts map[string]any) error {
		panic("boom with SYNTH_PANIC_SECRET_01 at https://api.example.invalid/x?tok=abc")
	})
	if ok1 {
		t.Fatal("expected panicked step to report ok=false")
	}
	if strings.Contains(steps[0].Error, "SYNTH_PANIC_SECRET_01") || strings.Contains(steps[0].Error, "api.example.invalid") {
		t.Fatalf("panicked step error leaked secret or URL: %q", steps[0].Error)
	}

	ok2 := runner.run("step_risk", func(facts map[string]any) error {
		return errors.New("risk_hit")
	})
	if ok2 || ck.stopReason() != "risk_control" {
		t.Fatalf("expected risk step to fail and trip stop, ok=%v stopped=%q", ok2, ck.stopReason())
	}

	ranAfterStop := false
	runner.run("step_after_stop", func(facts map[string]any) error {
		ranAfterStop = true
		return nil
	})
	if ranAfterStop || len(steps) != 3 || !steps[2].Skipped {
		t.Fatalf("expected post-stop step to be skipped without executing: ran=%v steps=%+v", ranAfterStop, steps)
	}
}

func TestFetchRangeChunkRejects200OnNonZeroRangeOffset(t *testing.T) {
	t.Parallel()
	payload := make([]byte, 2048)
	for i := range payload {
		payload[i] = byte(i % 251)
	}

	serveRange := func(w http.ResponseWriter, r *http.Request, data []byte) {
		rng := strings.TrimPrefix(r.Header.Get("Range"), "bytes=")
		var start, end int
		if _, err := fmt.Sscanf(rng, "%d-%d", &start, &end); err != nil || start < 0 || end >= len(data) || start > end {
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		w.Header().Set("Content-Type", "video/mp4")
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(data)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(data[start : end+1])
	}

	t.Run("continuation chunk returning 200 OK instead of 206 is rejected", func(t *testing.T) {
		t.Parallel()
		var calls atomic.Int64
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if calls.Add(1) == 1 {
				serveRange(w, r, payload)
				return
			}
			// Misbehaving origin ignores Range on chunk 2 and returns 200 OK with full file.
			w.Header().Set("Content-Type", "video/mp4")
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(payload)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(payload)
		}))
		t.Cleanup(srv.Close)

		spec := site.MediaTransportSpec{AllowLocalhost: true}
		chunk1, st1, total, _, err := fetchRangeChunk(context.Background(), srv.Client(), spec, srv.URL+"/clip.mp4", 0, 1023, 0)
		if err != nil || st1 != http.StatusPartialContent || len(chunk1) != 1024 || total != int64(len(payload)) {
			t.Fatalf("chunk 1 failed: st=%d len=%d total=%d err=%v", st1, len(chunk1), total, err)
		}
		_, _, _, _, err = fetchRangeChunk(context.Background(), srv.Client(), spec, srv.URL+"/clip.mp4", 1024, 2047, 0)
		if err == nil || !strings.Contains(err.Error(), "206") {
			t.Fatalf("expected error requiring HTTP 206 on offset > 0, got: %v", err)
		}
	})

	t.Run("large file tail probe returning 200 OK instead of 206 is rejected", func(t *testing.T) {
		t.Parallel()
		const virtualTotal int64 = 30 << 20
		var calls atomic.Int64
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := calls.Add(1)
			if n == 1 {
				w.Header().Set("Content-Type", "video/mp4")
				w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-511/%d", virtualTotal))
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(payload[:512])
				return
			}
			w.Header().Set("Content-Type", "video/mp4")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(payload[:512])
		}))
		t.Cleanup(srv.Close)

		spec := site.MediaTransportSpec{AllowLocalhost: true}
		_, st1, total, _, err := fetchRangeChunk(context.Background(), srv.Client(), spec, srv.URL+"/large.mp4", 0, 511, 0)
		if err != nil || st1 != http.StatusPartialContent || total != virtualTotal {
			t.Fatalf("head probe failed: st=%d total=%d err=%v", st1, total, err)
		}
		_, _, _, _, err = fetchRangeChunk(context.Background(), srv.Client(), spec, srv.URL+"/large.mp4", virtualTotal-512, virtualTotal-1, 0)
		if err == nil || !strings.Contains(err.Error(), "206") {
			t.Fatalf("expected error requiring HTTP 206 on tail probe, got: %v", err)
		}
	})
}

func TestUnifiedRedactionPreservesHTTPStatusAndTrailingText(t *testing.T) {
	t.Parallel()
	cookie := "SESSDATA=secret_sess_987654; bili_jct=csrf_token_1234; sid_ucp_v1=1.0.0-synth_ucp_subtok_99; theme=false; ok_flag=true"
	msg := `bilibili [risk_control http=200]: GET "https://api.bilibili.com/x/v1?SESSDATA=secret_sess_987654&a=1": sub=synth_ucp_subtok_99 passed=false ok=true`
	got := redact(msg, cookie)
	want := `bilibili [risk_control http=200]: GET "[URL]": sub=[REDACTED] passed=false ok=true`
	if got != want {
		t.Fatalf("redact =\n  %q\nwant:\n  %q", got, want)
	}
}

func TestFirstCachedPartFileGuard(t *testing.T) {
	t.Parallel()
	if _, err := firstCachedPartFile(library.ItemMetadata{}); err == nil {
		t.Fatal("expected error when item.Parts is empty")
	}
	if _, err := firstCachedPartFile(library.ItemMetadata{Parts: []library.VideoPartRecord{{File: ""}}}); err == nil {
		t.Fatal("expected error when first part file is empty")
	}
	got, err := firstCachedPartFile(library.ItemMetadata{Parts: []library.VideoPartRecord{{File: "P01.mp4"}}})
	if err != nil || got != "P01.mp4" {
		t.Fatalf("firstCachedPartFile = %q, %v; want P01.mp4, nil", got, err)
	}
}

func TestWriteCleanReceiptScansSecretsAndWritesAtomically(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	leakPath := filepath.Join(dir, "leaked.json")
	leakedReceipt := receipt{
		Act:   "ACT-TEST",
		Notes: []string{"https://www.douyin.com/api?a_bogus=signed12345"},
	}
	if err := writeCleanReceipt(leakPath, leakedReceipt); err == nil {
		t.Fatal("expected writeCleanReceipt to reject signed URL via sitecheck.ScanTextForSecrets")
	}
	if _, err := os.Stat(leakPath); !os.IsNotExist(err) {
		t.Fatal("leaked receipt must not be written to disk")
	}

	cookieLeakPath := filepath.Join(dir, "cookie-leaked.json")
	cookieReceipt := receipt{
		Act:   "ACT-TEST",
		Notes: []string{"raw=secret_sess_987654"},
	}
	if err := writeCleanReceipt(cookieLeakPath, cookieReceipt, func(raw string) error {
		return verifyCookieValuesAbsent(raw, "SESSDATA=secret_sess_987654", "SESSDATA")
	}); err == nil {
		t.Fatal("expected writeCleanReceipt to reject cookie secret value")
	}
	if _, err := os.Stat(cookieLeakPath); !os.IsNotExist(err) {
		t.Fatal("cookie-leaked receipt must not be written to disk")
	}

	subTokenLeakPath := filepath.Join(dir, "subtoken-leaked.json")
	subTokenReceipt := receipt{
		Act:   "ACT-TEST",
		Notes: []string{"sub=synth_ucp_secret_2602"},
	}
	if err := writeCleanReceipt(subTokenLeakPath, subTokenReceipt, func(raw string) error {
		return verifyCookieValuesAbsent(raw, "sid_ucp_v1=1.0.0-synth_ucp_secret_2602; is_staff_user=false", "sid_ucp_v1")
	}); err == nil {
		t.Fatal("expected writeCleanReceipt to reject composite cookie sub-token leak")
	}
	if _, err := os.Stat(subTokenLeakPath); !os.IsNotExist(err) {
		t.Fatal("subtoken-leaked receipt must not be written to disk")
	}

	cleanPath := filepath.Join(dir, "sub", "clean.json")
	cleanReceipt := receipt{Act: "ACT-TEST", Passed: false}
	if err := writeCleanReceipt(cleanPath, cleanReceipt, func(raw string) error {
		return verifyCookieValuesAbsent(raw, "sid_ucp_v1=1.0.0-synth_ucp_secret_2602; is_staff_user=false; theme=false", "sid_ucp_v1")
	}); err != nil {
		t.Fatalf("writeCleanReceipt clean failed: %v", err)
	}
	raw, err := os.ReadFile(cleanPath)
	if err != nil {
		t.Fatalf("read written receipt: %v", err)
	}
	var parsed receipt
	if err := json.Unmarshal(raw, &parsed); err != nil || parsed.Act != "ACT-TEST" {
		t.Fatalf("unexpected written receipt: %s (err=%v)", raw, err)
	}
}
