package service

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"trace.invalid/trace/internal/site"
)

// fakeTCoRoundTripper answers t.co requests in-process (never touching the
// network); sharedTCo routes only host t.co to it.
type fakeTCoRoundTripper struct {
	hits  atomic.Int32
	leak  atomic.Bool
	gate  chan struct{} // optional: blocks responses until closed
	paths sync.Map
}

func (f *fakeTCoRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	f.hits.Add(1)
	if r.Header.Get("Cookie") != "" || r.Header.Get("Authorization") != "" || r.Header.Get("X-Csrf-Token") != "" {
		f.leak.Store(true)
	}
	if f.gate != nil {
		<-f.gate
	}
	code := strings.TrimPrefix(r.URL.Path, "/")
	n, _ := f.paths.LoadOrStore(code, new(atomic.Int32))
	n.(*atomic.Int32).Add(1)
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     make(http.Header),
		Request:    r,
		Body:       io.NopCloser(strings.NewReader("")),
	}
	switch {
	case code == "SynthNoMeta":
		resp.Header.Set("Content-Type", "text/html")
		resp.Body = io.NopCloser(strings.NewReader("<html></html>"))
	case code == "SynthLimited":
		resp.StatusCode = http.StatusTooManyRequests
	default:
		resp.Header.Set("Content-Type", "text/html; charset=utf-8")
		resp.Body = io.NopCloser(strings.NewReader(fmt.Sprintf(
			`<head><meta name="referrer" content="always"><noscript><META http-equiv="refresh" content="0;URL=https://example.com/%s"></noscript></head>`, code)))
	}
	return resp, nil
}

func newXLinkHarness(t *testing.T) (*xServiceTestHarness, *fakeTCoRoundTripper) {
	t.Helper()
	fake := &fakeTCoRoundTripper{}
	h := newXServiceTestHarness(t, func(o *Options) {
		o.XOpts.WrapTransport = func(next http.RoundTripper) http.RoundTripper {
			// Share one fake (and its counters) across the api/redirect/media transports.
			return &sharedTCo{fake: fake, next: next}
		}
	})
	return h, fake
}

type sharedTCo struct {
	fake *fakeTCoRoundTripper
	next http.RoundTripper
}

func (s *sharedTCo) RoundTrip(r *http.Request) (*http.Response, error) {
	if !strings.EqualFold(r.URL.Hostname(), "t.co") {
		return s.next.RoundTrip(r)
	}
	return s.fake.RoundTrip(r)
}

func TestExpandXShortLinkCachesAndDedupes(t *testing.T) {
	t.Parallel()
	h, fake := newXLinkHarness(t)
	ctx := context.Background()

	if _, err := h.backend.ExpandXShortLink(ctx, "https://t.co/SynthBody01"); !site.IsKind(err, site.ErrKindAuthRequired) {
		t.Fatalf("logged-out err = %v, want auth_required", err)
	}
	if fake.hits.Load() != 0 {
		t.Fatalf("logged-out sent %d t.co requests", fake.hits.Load())
	}
	h.loginX(t) // the logged-out refusal is not cached, so expansion works right after login

	if _, ok := h.backend.CachedXShortLink("https://t.co/SynthBody01"); ok {
		t.Fatal("cache hit before expansion")
	}
	got, err := h.backend.ExpandXShortLink(ctx, "http://t.co/SynthBody01")
	if err != nil || got != "https://example.com/SynthBody01" {
		t.Fatalf("expand = (%q, %v)", got, err)
	}
	if cached, ok := h.backend.CachedXShortLink("https://t.co/SynthBody01/"); !ok || cached != got {
		t.Fatalf("cached = (%q, %v)", cached, ok)
	}
	before := fake.hits.Load()
	if again, err := h.backend.ExpandXShortLink(ctx, "https://t.co/SynthBody01"); err != nil || again != got {
		t.Fatalf("second expand = (%q, %v)", again, err)
	}
	if fake.hits.Load() != before {
		t.Fatal("cached link was requested again")
	}

	// Failures are negatively cached.
	if _, err := h.backend.ExpandXShortLink(ctx, "https://t.co/SynthNoMeta"); !site.IsKind(err, site.ErrKindUnavailable) {
		t.Fatalf("no-meta err = %v", err)
	}
	before = fake.hits.Load()
	if _, err := h.backend.ExpandXShortLink(ctx, "https://t.co/SynthNoMeta"); !site.IsKind(err, site.ErrKindUnavailable) {
		t.Fatalf("cached no-meta err = %v", err)
	}
	if fake.hits.Load() != before {
		t.Fatal("negatively cached link was requested again")
	}

	// Concurrent callers share one request.
	fake.gate = make(chan struct{})
	var wg sync.WaitGroup
	results := make([]string, 4)
	for i := range results {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i], _ = h.backend.ExpandXShortLink(ctx, "https://t.co/SynthShared")
		}(i)
	}
	for {
		h.backend.xLinks().mu.Lock()
		_, inflight := h.backend.xLinks().inflight["https://t.co/SynthShared"]
		h.backend.xLinks().mu.Unlock()
		if inflight && fake.hits.Load() > before {
			break
		}
		runtime.Gosched()
	}
	close(fake.gate)
	wg.Wait()
	fake.gate = nil
	if n, _ := fake.paths.Load("SynthShared"); n.(*atomic.Int32).Load() != 1 {
		t.Fatalf("shared link requested %d times, want 1", n.(*atomic.Int32).Load())
	}
	for _, r := range results {
		if r != "https://example.com/SynthShared" {
			t.Fatalf("concurrent result = %q", r)
		}
	}
	if fake.leak.Load() {
		t.Fatal("t.co request carried credentials")
	}

	if _, err := h.backend.ExpandXShortLink(ctx, "https://example.com/abc"); !site.IsKind(err, site.ErrKindBadRequest) {
		t.Fatalf("non-t.co err = %v", err)
	}
}

func TestExpandXShortLinkSubBudgetAndBreaker(t *testing.T) {
	t.Parallel()
	h, fake := newXLinkHarness(t)
	h.loginX(t)
	ctx := context.Background()

	limit := h.backend.subs.SiteHourlyQuota(string(site.X)) / xLinkSubBudgetDivisor
	if limit < 1 {
		limit = 1
	}
	for i := 0; i < limit; i++ {
		if _, err := h.backend.ExpandXShortLink(ctx, fmt.Sprintf("https://t.co/SynthBudget%d", i)); err != nil {
			t.Fatalf("expand %d: %v", i, err)
		}
	}
	before := fake.hits.Load()
	if _, err := h.backend.ExpandXShortLink(ctx, "https://t.co/SynthBudgetOver"); !site.IsKind(err, site.ErrKindQuota) {
		t.Fatalf("over budget err = %v, want quota", err)
	}
	if fake.hits.Load() != before {
		t.Fatal("request sent beyond the link_expand sub-budget")
	}

	// A 429 from t.co puts X automatic work into backoff.
	h2, fake2 := newXLinkHarness(t)
	h2.loginX(t)
	if _, err := h2.backend.ExpandXShortLink(ctx, "https://t.co/SynthLimited"); !site.IsKind(err, site.ErrKindRateLimited) {
		t.Fatalf("429 err = %v", err)
	}
	if active, _ := h2.backend.subs.IsSiteInBackoff(string(site.X)); !active {
		t.Fatal("429 on t.co did not put X automatic requests into backoff")
	}
	before = fake2.hits.Load()
	if _, err := h2.backend.ExpandXShortLink(ctx, "https://t.co/SynthAfterLimit"); !site.IsKind(err, site.ErrKindBackoff) {
		t.Fatalf("after 429 err = %v, want backoff", err)
	}
	if fake2.hits.Load() != before {
		t.Fatal("request sent during backoff")
	}
}
