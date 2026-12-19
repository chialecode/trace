package download

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"trace.invalid/trace/internal/site"
	"trace.invalid/trace/internal/testutil"
)

func TestHostKeySetNormalizationAndFinalHostTracking(t *testing.T) {
	t.Parallel()

	var set hostKeySet
	// Default ports (:80 / :443) collapse to lowercase hostname.
	set.addURL("HTTPS://Edge-01.Example.COM:443/path/a.m4s")
	if !set.containsURL("https://edge-01.example.com/path/b.m4s") {
		t.Fatal("expected :443 host to match bare hostname")
	}
	if !set.containsURL("http://EDGE-01.example.com:80/path/c.m4s") {
		t.Fatal("expected :80 host to match normalized hostname")
	}
	if set.containsURL("https://edge-01.example.com:8443/path/d.m4s") {
		t.Fatal("non-default port must not match default-port host entry")
	}

	// Non-default port origin must not add bare hostname when finalHost matches origin hostname.
	var portSet hostKeySet
	portSet.addFailure("http://127.0.0.1:51001/v.m4s", "127.0.0.1")
	if !portSet.containsURL("http://127.0.0.1:51001/other.m4s") {
		t.Fatal("expected exact non-default port match")
	}
	if portSet.containsURL("http://127.0.0.1:51002/other.m4s") {
		t.Fatal("different non-default port must stay distinct")
	}

	// Redirected distinct finalHost is tracked alongside origin host.
	var redirSet hostKeySet
	redirSet.addFailure("https://origin.example.com/v.m4s", "Mirror-Edge.Example.COM")
	if !redirSet.containsURL("https://origin.example.com/x.m4s") {
		t.Fatal("expected origin host to be tracked")
	}
	if !redirSet.containsURL("https://mirror-edge.example.com:443/x.m4s") {
		t.Fatal("expected redirected finalHost to be tracked")
	}
	if redirSet.containsURL("https://healthy.example.com/x.m4s") {
		t.Fatal("unrelated host must not match")
	}

	// Unparseable rawURL still falls back to recording finalHost.
	var fallbackSet hostKeySet
	fallbackSet.addFailure("://bad-url", "fallback-edge.example.com")
	if !fallbackSet.containsURL("https://fallback-edge.example.com/x.m4s") {
		t.Fatal("expected fallback finalHost to be recorded on unparseable rawURL")
	}
}

func TestRangeDownloadSpecCanonicalizeURLHook(t *testing.T) {
	t.Parallel()

	// Generic canonicalMediaResourceKey stays site-agnostic (does not hardcode Weibo livephoto).
	lpA := "https://video.weibo.com/media/play?livephoto=" + url.QueryEscape("https://livephoto.us.sinaimg.cn/001synth.mov?Expires=100&ssig=SIG_A")
	lpB := "https://video.weibo.com/media/play?livephoto=" + url.QueryEscape("https://livephoto.us.sinaimg.cn/001synth.mov?Expires=200&ssig=SIG_B")
	if canonicalMediaResourceKey(lpA) == canonicalMediaResourceKey(lpB) {
		t.Fatal("generic canonicalMediaResourceKey must not hardcode Weibo livephoto unwrapping")
	}
	if canonicalWeiboMediaResourceKey(lpA) != canonicalWeiboMediaResourceKey(lpB) {
		t.Fatal("canonicalWeiboMediaResourceKey must collapse re-signed Weibo livephoto URLs")
	}

	// Injectable spec.canonicalizeURL hook drives 404 refresh deduplication in downloadRangeWithRefresh.
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	mgr, _, _ := setupDownloadEnv(t, http.NotFoundHandler(), 1)
	mgr.SetBackoffScale(time.Millisecond)
	dir := t.TempDir()
	task, err := mgr.enqueueSingleTask(Task{
		Site:     "douyin",
		Kind:     "video",
		TargetID: "dy_custom_canon_hook",
		ItemDir:  dir,
	})
	testutil.NoError(t, err)

	spec := mgr.transportRangeSpec(localhostTransport(site.Douyin), "video", true)
	spec.canonicalizeURL = func(raw string) string {
		return canonicalMediaResourceKeyWithTransform(raw, func(lowKey, val string) string {
			if lowKey == "nested" {
				return canonicalMediaResourceKey(val)
			}
			return val
		})
	}

	initial := srv.URL + "/redir?nested=" + url.QueryEscape(srv.URL+"/clip.mp4?expires=100&sign=OLD")
	refreshed := srv.URL + "/redir?nested=" + url.QueryEscape(srv.URL+"/clip.mp4?expires=200&sign=NEW")
	var refreshCalls atomic.Int32
	_, _, _, err = mgr.downloadRangeWithRefresh(
		context.Background(),
		spec,
		[]string{initial},
		filepath.Join(dir, "clip.mp4"),
		&task,
		func() ([]string, error) {
			refreshCalls.Add(1)
			return []string{refreshed}, nil
		},
	)
	if !site.IsKind(err, site.ErrKindUnavailable) {
		t.Fatalf("err = %v, want ErrKindUnavailable", err)
	}
	if got := refreshCalls.Load(); got != 1 {
		t.Fatalf("refreshCalls = %d, want 1", got)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("hits = %d, want 1 (custom canonicalizeURL hook must deduplicate re-signed 404 refresh)", got)
	}
}
