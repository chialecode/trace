package x

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"trace.invalid/trace/internal/site"
)

func TestNormalizeTCoShortURL(t *testing.T) {
	t.Parallel()
	cases := map[string]string{
		"https://t.co/Synthetic01":       "https://t.co/Synthetic01",
		"http://t.co/Synthetic01":        "https://t.co/Synthetic01",
		"HTTPS://T.CO/Synthetic01/":      "https://t.co/Synthetic01",
		"https://t.co:443/Synthetic01":   "https://t.co/Synthetic01",
		"https://t.co/Synthetic01?amp=1": "https://t.co/Synthetic01",
		"https://t.co:8443/Synthetic01":  "",
		"https://user:pw@t.co/Synth01":   "",
		"https://not-t.co/Synthetic01":   "",
		"https://t.co.example/Synth01":   "",
		"https://sub.t.co/Synthetic01":   "",
		"ftp://t.co/Synthetic01":         "",
		"https://t.co/":                  "",
		"https://t.co/a/b":               "",
		"https://t.co/bad%20code":        "",
		"":                               "",
	}
	for in, want := range cases {
		if got := NormalizeTCoShortURL(in); got != want {
			t.Errorf("NormalizeTCoShortURL(%q) = %q, want %q", in, got, want)
		}
	}
}

// fakeTCoServer emulates t.co on loopback: /tco/<code> answers with either a 3xx
// Location or an HTTP 200 meta-refresh page. Any request outside /tco/ counts as a
// forbidden destination fetch.
func fakeTCoServer(t *testing.T) (*httptest.Server, *atomic.Int32, *atomic.Bool, *atomic.Int32) {
	t.Helper()
	var tcoHits atomic.Int32
	var leak atomic.Bool
	var destHits atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/tco/") {
			destHits.Add(1)
			http.NotFound(w, r)
			return
		}
		tcoHits.Add(1)
		if r.Header.Get("Cookie") != "" || r.Header.Get("Authorization") != "" ||
			r.Header.Get("X-Csrf-Token") != "" || r.Header.Get("X-Twitter-Auth-Type") != "" ||
			r.Header.Get("X-Client-Transaction-Id") != "" || r.Header.Get("Referer") != "" {
			leak.Store(true)
		}
		switch r.URL.Path {
		case "/tco/meta":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(`<html><head><noscript><META http-equiv="refresh" content="0;URL=https://example.com/docs/page?a=1&amp;b=2"></noscript><title>https://example.com/docs/page?a=1&amp;b=2</title></head><script>window.opener = null; location.replace("https:\/\/example.com\/docs\/page?a=1&b=2")</script></html>`))
		case "/tco/loc":
			w.Header().Set("Location", "https://example.org/blog/post-1")
			w.WriteHeader(http.StatusMovedPermanently)
		case "/tco/chain":
			http.Redirect(w, r, "/tco/meta", http.StatusFound)
		case "/tco/selfloop":
			http.Redirect(w, r, "/tco/selfloop", http.StatusFound)
		case "/tco/toolong":
			http.Redirect(w, r, "/tco/toolong2", http.StatusFound)
		case "/tco/toolong2":
			http.Redirect(w, r, "/tco/toolong3", http.StatusFound)
		case "/tco/toolong3":
			http.Redirect(w, r, "/tco/toolong4", http.StatusFound)
		case "/tco/toolong4":
			http.Redirect(w, r, "/tco/toolong5", http.StatusFound)
		case "/tco/toolong5":
			http.Redirect(w, r, "/tco/toolong6", http.StatusFound)
		case "/tco/toolong6":
			http.Redirect(w, r, "https://example.com/never", http.StatusFound)
		case "/tco/userinfo":
			http.Redirect(w, r, "https://user:pass@example.com/", http.StatusFound)
		case "/tco/private":
			http.Redirect(w, r, "https://192.168.1.10/admin", http.StatusFound)
		case "/tco/js":
			w.Header().Set("Content-Type", "javascript/unknown")
			_, _ = w.Write([]byte(`<meta http-equiv="refresh" content="0;URL=https://example.com/">`))
		case "/tco/huge":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(strings.Repeat("a", maxTcoHTMLBytes+10)))
		case "/tco/nometa":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(`<html><body>nothing</body></html>`))
		case "/tco/limited":
			w.WriteHeader(http.StatusTooManyRequests)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(ts.Close)
	return ts, &tcoHits, &leak, &destHits
}

func TestExpandTCoTargetReadsMetaRefreshAndLocationWithoutVisitingDestination(t *testing.T) {
	t.Parallel()
	store := newTestXStore(t, "auth_token=SYNTH_AUTH_TCOEXP; ct0=SynthCT0TcoExp1")
	ts, tcoHits, leak, destHits := fakeTCoServer(t)
	client := NewClient(ClientOptions{CredStore: store, MinInterval: -1, AllowLocalhost: true})

	got, err := client.ExpandTCoTarget(context.Background(), ts.URL+"/tco/meta")
	if err != nil || got != "https://example.com/docs/page?a=1&b=2" {
		t.Fatalf("meta refresh = (%q, %v)", got, err)
	}
	got, err = client.ExpandTCoTarget(context.Background(), ts.URL+"/tco/loc")
	if err != nil || got != "https://example.org/blog/post-1" {
		t.Fatalf("location = (%q, %v)", got, err)
	}
	before := tcoHits.Load()
	got, err = client.ExpandTCoTarget(context.Background(), ts.URL+"/tco/chain")
	if err != nil || got != "https://example.com/docs/page?a=1&b=2" {
		t.Fatalf("t.co chain = (%q, %v)", got, err)
	}
	if n := tcoHits.Load() - before; n != 2 {
		t.Fatalf("t.co chain hops = %d, want 2", n)
	}
	if leak.Load() {
		t.Fatal("t.co expansion sent credentials or referer headers")
	}
	if destHits.Load() != 0 {
		t.Fatalf("destination fetched %d times, want 0", destHits.Load())
	}
}

func TestExpandTCoTargetGuards(t *testing.T) {
	t.Parallel()
	store := newTestXStore(t, "auth_token=SYNTH_AUTH_TCOGRD; ct0=SynthCT0TcoGrd1")
	ts, _, _, destHits := fakeTCoServer(t)
	client := NewClient(ClientOptions{CredStore: store, MinInterval: -1, AllowLocalhost: true})

	cases := map[string]string{
		"/tco/selfloop": site.ErrKindBlocked,
		"/tco/toolong":  site.ErrKindBlocked,
		"/tco/userinfo": site.ErrKindBlocked,
		"/tco/private":  site.ErrKindBlocked,
		"/tco/js":       site.ErrKindUnavailable,
		"/tco/huge":     site.ErrKindUnavailable,
		"/tco/nometa":   site.ErrKindUnavailable,
		"/tco/limited":  site.ErrKindRateLimited,
	}
	for path, kind := range cases {
		if got, err := client.ExpandTCoTarget(context.Background(), ts.URL+path); !site.IsKind(err, kind) {
			t.Errorf("ExpandTCoTarget(%s) = (%q, %v), want kind %s", path, got, err, kind)
		}
	}
	if destHits.Load() != 0 {
		t.Fatalf("destination fetched %d times, want 0", destHits.Load())
	}

	// Inputs other than t.co are rejected locally with zero requests.
	strict := NewClient(ClientOptions{CredStore: store, MinInterval: -1})
	for _, bad := range []string{
		"https://example.com/abc",
		"https://not-t.co/Synthetic01",
		"https://t.co:8443/Synthetic01",
		"https://user:pw@t.co/Synthetic01",
		ts.URL + "/tco/loc", // loopback is only allowed for AllowLocalhost test clients
	} {
		if _, err := strict.ExpandTCoTarget(context.Background(), bad); !site.IsKind(err, site.ErrKindBadRequest) {
			t.Errorf("strict ExpandTCoTarget(%q) err = %v, want bad_request", bad, err)
		}
	}
}

func TestExpandTCoTargetRequiresLoginAndChargesAutomaticBudget(t *testing.T) {
	t.Parallel()
	ts, tcoHits, _, _ := fakeTCoServer(t)

	loggedOut := NewClient(ClientOptions{CredStore: newTestXStore(t, ""), MinInterval: -1, AllowLocalhost: true})
	if _, err := loggedOut.ExpandTCoTarget(context.Background(), ts.URL+"/tco/loc"); !site.IsKind(err, site.ErrKindAuthRequired) {
		t.Fatalf("logged-out err = %v, want auth_required", err)
	}
	if tcoHits.Load() != 0 {
		t.Fatalf("logged-out client sent %d t.co requests", tcoHits.Load())
	}

	client := NewClient(ClientOptions{
		CredStore:      newTestXStore(t, "auth_token=SYNTH_AUTH_TCOBUD; ct0=SynthCT0TcoBud1"),
		MinInterval:    -1,
		AllowLocalhost: true,
	})
	var mu sync.Mutex
	var sources []string
	var breaker []string
	allow := true
	client.SetAutomaticRequestHandlers(func(_ context.Context, source, _ string) error {
		mu.Lock()
		defer mu.Unlock()
		sources = append(sources, source)
		if !allow {
			return &site.Error{Site: SiteID, Kind: site.ErrKindQuota, Message: "synthetic quota"}
		}
		return nil
	}, func(source string, err error) {
		mu.Lock()
		defer mu.Unlock()
		breaker = append(breaker, source+":"+site.KindOf(err))
	})
	ctx := site.WithAutomaticRequests(context.Background(), AutomaticSourceLinkExpand)
	if _, err := client.ExpandTCoTarget(ctx, ts.URL+"/tco/chain"); err != nil {
		t.Fatalf("chain: %v", err)
	}
	if _, err := client.ExpandTCoTarget(ctx, ts.URL+"/tco/limited"); !site.IsKind(err, site.ErrKindRateLimited) {
		t.Fatalf("limited err = %v", err)
	}
	mu.Lock()
	allow = false
	mu.Unlock()
	hitsBefore := tcoHits.Load()
	if _, err := client.ExpandTCoTarget(ctx, ts.URL+"/tco/loc"); !site.IsKind(err, site.ErrKindQuota) {
		t.Fatalf("quota err = %v", err)
	}
	if tcoHits.Load() != hitsBefore {
		t.Fatal("request sent after the automatic budget refused it")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(sources) != 4 {
		t.Fatalf("budget charged %d times (%v), want 4 (2 chain hops + 1 limited + 1 refused)", len(sources), sources)
	}
	for _, s := range sources {
		if s != AutomaticSourceLinkExpand {
			t.Fatalf("budget source = %q", s)
		}
	}
	if len(breaker) != 1 || breaker[0] != AutomaticSourceLinkExpand+":"+site.ErrKindRateLimited {
		t.Fatalf("breaker calls = %v", breaker)
	}
}
