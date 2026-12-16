package bilibili

import (
	"context"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"trace.invalid/trace/internal/credential"
	"trace.invalid/trace/internal/site"
)

type shortLinkRoundTripFunc func(*http.Request) (*http.Response, error)

func (f shortLinkRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func newShortLinkProdTestClient(t *testing.T, fn func(*http.Request) (*http.Response, error)) *Client {
	t.Helper()
	credPath := filepath.Join(t.TempDir(), "credentials", "bilibili.dpapi")
	store, _, err := credential.Open(credPath)
	if err != nil {
		t.Fatalf("credential.Open: %v", err)
	}
	if _, err := store.SaveManual("SESSDATA=synth_sess_shortlink; bili_jct=synth_csrf_1; DedeUserID=10001", "synth_refresh_1"); err != nil {
		t.Fatalf("store.SaveManual: %v", err)
	}
	return NewClient(ClientOptions{
		CredStore:      store,
		AllowLocalhost: false,
		PacingInterval: -1,
		WrapTransport: func(http.RoundTripper) http.RoundTripper {
			return shortLinkRoundTripFunc(fn)
		},
	})
}

func TestResolveLinkBilibiliShortLinkDomainsUpgradeStripAndMultiHop(t *testing.T) {
	t.Parallel()

	type seenReq struct {
		url     string
		scheme  string
		host    string
		path    string
		query   string
		cookie  string
		referer string
	}
	var (
		mu   sync.Mutex
		reqs []seenReq
	)
	resetReqs := func() {
		mu.Lock()
		reqs = nil
		mu.Unlock()
	}
	snapshotReqs := func() []seenReq {
		mu.Lock()
		defer mu.Unlock()
		out := make([]seenReq, len(reqs))
		copy(out, reqs)
		return out
	}

	redirectResp := func(req *http.Request, loc string) *http.Response {
		h := make(http.Header)
		if loc != "" {
			h.Set("Location", loc)
		}
		return &http.Response{
			StatusCode: http.StatusFound,
			Header:     h,
			Body:       io.NopCloser(strings.NewReader("")),
			Request:    req,
		}
	}

	client := newShortLinkProdTestClient(t, func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		reqs = append(reqs, seenReq{
			url:     r.URL.String(),
			scheme:  r.URL.Scheme,
			host:    r.URL.Host,
			path:    r.URL.Path,
			query:   r.URL.RawQuery,
			cookie:  r.Header.Get("Cookie"),
			referer: r.Header.Get("Referer"),
		})
		mu.Unlock()

		switch r.URL.Path {
		case "/single", "/av170001":
			return redirectResp(r, "https://www.bilibili.com/video/BV17x411w7KC?p=2&spm_id_from=333"), nil
		case "/h1":
			return redirectResp(r, "https://b23.tv/h2?share_source=copy&utm_medium=app"), nil
		case "/h2":
			return redirectResp(r, "https://www.bilibili.com/video/BV17x411w7KC?p=3&vd_source=synth"), nil
		case "/s1":
			return redirectResp(r, "https://bili23.cn/s2?ts=12345"), nil
		case "/s2":
			return redirectResp(r, "https://bili33.cn/s3?buvid=synth"), nil
		case "/s3":
			return redirectResp(r, "https://www.bilibili.com/video/BV17x411w7KC"), nil
		case "/c1":
			return redirectResp(r, "https://b23.tv/c2"), nil
		case "/c2":
			return redirectResp(r, "https://acg.tv/c3"), nil
		case "/c3":
			return redirectResp(r, "https://bili22.cn/c4"), nil
		case "/c4":
			return redirectResp(r, "https://www.bilibili.com/video/BV17x411w7KC"), nil
		case "/downgrade-short":
			return redirectResp(r, "http://b23.tv/single"), nil
		case "/badport-short":
			return redirectResp(r, "https://b23.tv:8443/single"), nil
		case "/userinfo-target":
			return redirectResp(r, "https://user@www.bilibili.com/video/BV17x411w7KC"), nil
		default:
			return &http.Response{
				StatusCode: http.StatusNotFound,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader("not found")),
				Request:    r,
			}, nil
		}
	})

	ctx := context.Background()

	// 1. All 6 short-link domains (plus www.) upgrade http:// -> https://, strip tracking query/fragment,
	//    omit Cookie/Referer, and resolve via both Client.ResolveLink and site.Registry.
	reg := site.NewRegistry(NewAdapter(client))
	domains := []string{
		"b23.tv", "www.b23.tv",
		"acg.tv", "www.acg.tv",
		"bili2233.cn", "www.bili2233.cn",
		"bili22.cn", "www.bili22.cn",
		"bili23.cn", "www.bili23.cn",
		"bili33.cn", "www.bili33.cn",
	}
	for _, host := range domains {
		resetReqs()
		input := "【分享测试】http://" + host + "/single?buvid=SYNTH_BUVID&share_source=COPY&spm_id_from=333&vd_source=synth&utm_source=app#frag快来看看！"
		got, err := reg.Resolve(ctx, input)
		if err != nil {
			t.Fatalf("Registry.Resolve(%s): %v", host, err)
		}
		if got.Site != site.Bilibili || got.Kind != "video" || got.ID != "BV17x411w7KC" || got.Page != 2 {
			t.Fatalf("Registry.Resolve(%s) = %+v, want BV17x411w7KC p=2", host, got)
		}
		seen := snapshotReqs()
		if len(seen) != 1 {
			t.Fatalf("%s made %d requests, want 1", host, len(seen))
		}
		if seen[0].scheme != "https" || seen[0].host != host || seen[0].path != "/single" || seen[0].query != "" {
			t.Fatalf("%s request = %+v, want https://%s/single with empty query", host, seen[0], host)
		}
		if seen[0].cookie != "" || seen[0].referer != "" {
			t.Fatalf("%s leaked headers: cookie=%q referer=%q", host, seen[0].cookie, seen[0].referer)
		}
	}

	// 2. http://...:80 standard port strips :80 on HTTPS upgrade; bare domain share text works directly.
	resetReqs()
	res, err := client.ResolveLink(ctx, "http://acg.tv:80/av170001?spm_id_from=333")
	if err != nil || res.ID != "BV17x411w7KC" || res.Page != 2 {
		t.Fatalf("http://acg.tv:80 resolve = (%+v, %v)", res, err)
	}
	seen := snapshotReqs()
	if len(seen) != 1 || seen[0].url != "https://acg.tv/av170001" {
		t.Fatalf("http://acg.tv:80 request = %+v, want https://acg.tv/av170001", seen)
	}

	resetReqs()
	res, err = client.ResolveLink(ctx, "快看bili2233.cn/single真是太好看了")
	if err != nil || res.ID != "BV17x411w7KC" {
		t.Fatalf("bare bili2233.cn resolve = (%+v, %v)", res, err)
	}

	// 3. 2-hop redirect (http://bili2233.cn -> https://b23.tv -> https://www.bilibili.com) succeeds
	//    and strips tracking query params on every short-link hop while keeping ?p=3 on final target.
	resetReqs()
	res, err = client.ResolveLink(ctx, "http://bili2233.cn/h1?utm_source=app&buvid=synth")
	if err != nil || res.Kind != "video" || res.ID != "BV17x411w7KC" || res.Page != 3 {
		t.Fatalf("2-hop resolve = (%+v, %v), want BV17x411w7KC p=3", res, err)
	}
	seen = snapshotReqs()
	if len(seen) != 2 || seen[0].url != "https://bili2233.cn/h1" || seen[1].url != "https://b23.tv/h2" {
		t.Fatalf("2-hop requests = %+v, want [https://bili2233.cn/h1, https://b23.tv/h2]", seen)
	}

	// 4. 3-hop redirect (bili22.cn -> bili23.cn -> bili33.cn -> www.bilibili.com) succeeds.
	resetReqs()
	res, err = client.ResolveLink(ctx, "https://bili22.cn/s1?share_source=COPY")
	if err != nil || res.Kind != "video" || res.ID != "BV17x411w7KC" {
		t.Fatalf("3-hop resolve = (%+v, %v), want BV17x411w7KC", res, err)
	}
	seen = snapshotReqs()
	if len(seen) != 3 || seen[0].url != "https://bili22.cn/s1" || seen[1].url != "https://bili23.cn/s2" || seen[2].url != "https://bili33.cn/s3" {
		t.Fatalf("3-hop requests = %+v", seen)
	}

	// 5. 4-hop redirect chain is blocked after 3 hops with 0 fourth request.
	resetReqs()
	if _, err := client.ResolveLink(ctx, "https://bili2233.cn/c1"); !IsKind(err, ErrKindBlocked) {
		t.Fatalf("4-hop err = %v, want blocked", err)
	}
	if seen := snapshotReqs(); len(seen) != 3 {
		t.Fatalf("4-hop made %d requests, want 3 (no 4th hop)", len(seen))
	}

	// 6. Security rejections: non-standard ports, userinfo, http downgrade Location, bad port Location.
	zeroReqBlocked := []string{
		"http://bili2233.cn:8080/single",
		"http://b23.tv:8443/single",
		"https://acg.tv:8443/single",
		"https://bili22.cn:8443/single",
	}
	for _, raw := range zeroReqBlocked {
		resetReqs()
		if _, err := client.ResolveLink(ctx, raw); !IsKind(err, ErrKindBlocked) {
			t.Fatalf("ResolveLink(%q) err = %v, want blocked", raw, err)
		}
		if len(snapshotReqs()) != 0 {
			t.Fatalf("ResolveLink(%q) should make 0 requests", raw)
		}
	}

	resetReqs()
	if _, err := client.ResolveLink(ctx, "https://user@bili2233.cn/single"); !IsKind(err, ErrKindBadRequest) {
		t.Fatalf("userinfo short link err = %v, want bad_request", err)
	}
	if len(snapshotReqs()) != 0 {
		t.Fatal("userinfo short link should make 0 requests")
	}

	for _, path := range []string{"/downgrade-short", "/badport-short", "/userinfo-target"} {
		resetReqs()
		if _, err := client.ResolveLink(ctx, "https://bili2233.cn"+path); !IsKind(err, ErrKindBlocked) {
			t.Fatalf("malicious redirect %s err = %v, want blocked", path, err)
		}
		if len(snapshotReqs()) != 1 {
			t.Fatalf("malicious redirect %s made %d requests, want 1", path, len(snapshotReqs()))
		}
	}
}
