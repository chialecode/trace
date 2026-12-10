package bilibili

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chialecode/trace/internal/credential"
	"github.com/chialecode/trace/internal/site"
)

func boolPtr(v bool) *bool { return &v }

const (
	testTicketImgKeyA = "7cd084941338484aae1ad9425b84077c"
	testTicketSubKeyA = "4932caff0ff746eab6f01bf08b70ac45"
	testTicketImgKeyB = "0123456789abcdef0123456789abcdef"
	testTicketSubKeyB = "fedcba9876543210fedcba9876543210"
)

func newTestTicketClient(t *testing.T, handler http.Handler, autoRefresh bool, initialNow time.Time) (*Client, *credential.Store, *httptest.Server, func(time.Duration)) {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	credPath := filepath.Join(t.TempDir(), "credentials", "bilibili.dpapi")
	store, _, err := credential.Open(credPath)
	if err != nil {
		t.Fatalf("credential.Open: %v", err)
	}
	if _, err := store.SaveManual("SESSDATA=synth_sess_ticket; bili_jct=synth_csrf_ticket; DedeUserID=10001", "synth_rt_ticket"); err != nil {
		t.Fatalf("store.SaveManual: %v", err)
	}

	var clkMu sync.Mutex
	curNow := initialNow
	advance := func(d time.Duration) {
		clkMu.Lock()
		curNow = curNow.Add(d)
		clkMu.Unlock()
	}

	ep := Endpoints{
		APIBase:      srv.URL,
		PassportBase: srv.URL,
		WWWBase:      srv.URL,
		SpaceBase:    srv.URL,
		DynamicBase:  srv.URL,
		LiveAPIBase:  srv.URL,
		LiveWebBase:  srv.URL,
	}
	client := NewClient(ClientOptions{
		CredStore:            store,
		Endpoints:            ep,
		PacingInterval:       -1,
		AllowLocalhost:       true,
		AutoRefreshWebTicket: boolPtr(autoRefresh),
		NowFunc: func() time.Time {
			clkMu.Lock()
			defer clkMu.Unlock()
			return curNow
		},
	})
	return client, store, srv, advance
}

func TestGenWebTicketHexSignVector(t *testing.T) {
	t.Parallel()
	cases := []struct {
		ts   int64
		want string
	}{
		{
			ts:   1700000000,
			want: "bb79f0d980ffbb51597aa1a3e8b55603025cc1322ac766f4c1a98852e6182514",
		},
		{
			ts:   1702204169,
			want: "4899d09c73cc357c191a77c41562ea9a7b07e858e534040cf2a24bbadbecbbbf",
		},
	}
	for _, tc := range cases {
		if got := GenWebTicketHexSign(tc.ts); got != tc.want {
			t.Errorf("GenWebTicketHexSign(%d) = %q, want %q", tc.ts, got, tc.want)
		}
	}
}

func TestGenWebTicketDefaultsAndRequestFormat(t *testing.T) {
	t.Parallel()
	// Production defaults enable auto-refresh; test/wrapped/custom-base clients stay opt-in.
	if prod := NewClient(ClientOptions{}); !prod.autoRefreshWebTicket {
		t.Fatal("production NewClient(ClientOptions{}) must enable autoRefreshWebTicket by default")
	}
	if local := NewClient(ClientOptions{AllowLocalhost: true}); local.autoRefreshWebTicket {
		t.Fatal("AllowLocalhost client must default autoRefreshWebTicket to false")
	}
	if custom := NewClient(ClientOptions{Endpoints: Endpoints{APIBase: "http://127.0.0.1:9"}}); custom.autoRefreshWebTicket {
		t.Fatal("custom APIBase client must default autoRefreshWebTicket to false")
	}
	if wrapped := NewClient(ClientOptions{WrapTransport: func(rt http.RoundTripper) http.RoundTripper { return rt }}); wrapped.autoRefreshWebTicket {
		t.Fatal("WrapTransport client must default autoRefreshWebTicket to false")
	}
	if forced := NewClient(ClientOptions{AllowLocalhost: true, AutoRefreshWebTicket: boolPtr(true)}); !forced.autoRefreshWebTicket {
		t.Fatal("explicit AutoRefreshWebTicket=true must override default")
	}

	var mu sync.Mutex
	var seenMethod, seenPath, seenCookie string
	var seenQuery url.Values
	var seenHeaders http.Header

	mux := http.NewServeMux()
	mux.HandleFunc(webTicketEndpointPath, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seenMethod = r.Method
		seenPath = r.URL.Path
		seenQuery = r.URL.Query()
		seenHeaders = r.Header.Clone()
		seenCookie = r.Header.Get("Cookie")
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code":    0,
			"message": "0",
			"ttl":     1,
			"data": map[string]any{
				"ticket":     "synth_ticket_ec02_val",
				"created_at": 1700000000,
				"ttl":        259200,
				"context":    map[string]any{},
				"nav": map[string]any{
					"img": "https://i0.hdslb.com/bfs/wbi/" + testTicketImgKeyA + ".png",
					"sub": "https://i0.hdslb.com/bfs/wbi/" + testTicketSubKeyA + ".png",
				},
			},
		})
	})

	t0 := time.Unix(1700000000, 0).UTC()
	client, _, srv, _ := newTestTicketClient(t, mux, false, t0)

	// 1. Authenticated GenWebTicket request format & desktop headers.
	wt, err := client.GenWebTicket(context.Background())
	if err != nil {
		t.Fatalf("GenWebTicket(logged-in): %v", err)
	}
	if wt.Ticket != "synth_ticket_ec02_val" || wt.CreatedAt != 1700000000 || wt.TTL != 259200 || wt.ExpiresAt.Unix() != 1700259200 {
		t.Fatalf("unexpected WebTicket: %+v", wt)
	}
	if wt.ImgKey != testTicketImgKeyA || wt.SubKey != testTicketSubKeyA {
		t.Fatalf("unexpected WBI keys: img=%q sub=%q", wt.ImgKey, wt.SubKey)
	}

	mu.Lock()
	if seenMethod != http.MethodPost || seenPath != webTicketEndpointPath {
		t.Fatalf("method/path = %s %s", seenMethod, seenPath)
	}
	if seenQuery.Get("key_id") != "ec02" ||
		seenQuery.Get("context[ts]") != "1700000000" ||
		seenQuery.Get("hexsign") != "bb79f0d980ffbb51597aa1a3e8b55603025cc1322ac766f4c1a98852e6182514" ||
		seenQuery.Get("csrf") != "synth_csrf_ticket" {
		t.Fatalf("unexpected GenWebTicket query: %v", seenQuery)
	}
	if seenHeaders.Get("User-Agent") != DefaultUserAgent ||
		seenHeaders.Get("Referer") != DefaultReferer ||
		seenHeaders.Get("Origin") != DefaultOrigin ||
		seenHeaders.Get("Sec-Fetch-Site") != "same-site" ||
		seenHeaders.Get("Sec-Fetch-Mode") != "cors" ||
		seenHeaders.Get("Sec-Fetch-Dest") != "empty" {
		t.Fatalf("unexpected headers: %+v", seenHeaders)
	}
	if !strings.Contains(seenCookie, "SESSDATA=synth_sess_ticket") || strings.Contains(seenCookie, "bili_ticket=") {
		t.Fatalf("unexpected Cookie on GenWebTicket request: %q", seenCookie)
	}
	mu.Unlock()

	// 2. Guest/unauthenticated GenWebTicket sends empty csrf and zero Cookie header.
	guest := NewClient(ClientOptions{
		Endpoints:      Endpoints{APIBase: srv.URL},
		PacingInterval: -1,
		AllowLocalhost: true,
		NowFunc:        func() time.Time { return t0 },
	})
	if _, err := guest.GenWebTicket(context.Background()); err != nil {
		t.Fatalf("GenWebTicket(guest): %v", err)
	}
	mu.Lock()
	if seenQuery.Get("csrf") != "" || seenCookie != "" {
		t.Fatalf("guest GenWebTicket leaked csrf=%q or cookie=%q", seenQuery.Get("csrf"), seenCookie)
	}
	mu.Unlock()
}

func TestWebTicketSingleflightRefreshExpiryAndStoreImmutability(t *testing.T) {
	t.Parallel()
	var ticketCalls atomic.Int32
	ticketStarted := make(chan struct{})
	releaseTicket := make(chan struct{})
	var releaseOnce sync.Once
	releaseAll := func() { releaseOnce.Do(func() { close(releaseTicket) }) }

	var cookieMu sync.Mutex
	var cardCookies []string

	t0 := time.Unix(1700000000, 0).UTC()
	var currentTicket atomic.Value
	currentTicket.Store("synth_ticket_v1")
	var currentCreated atomic.Int64
	currentCreated.Store(t0.Unix())

	mux := http.NewServeMux()
	mux.HandleFunc(webTicketEndpointPath, func(w http.ResponseWriter, r *http.Request) {
		call := ticketCalls.Add(1)
		if call == 1 {
			close(ticketStarted)
			select {
			case <-r.Context().Done():
				return
			case <-releaseTicket:
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"ticket":     currentTicket.Load().(string),
				"created_at": currentCreated.Load(),
				"ttl":        259200,
				"nav": map[string]any{
					"img": "https://i0.hdslb.com/bfs/wbi/" + testTicketImgKeyA + ".png",
					"sub": "https://i0.hdslb.com/bfs/wbi/" + testTicketSubKeyA + ".png",
				},
			},
		})
	})
	mux.HandleFunc("/x/web-interface/card", func(w http.ResponseWriter, r *http.Request) {
		cookieMu.Lock()
		cardCookies = append(cardCookies, r.Header.Get("Cookie"))
		cookieMu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"card": map[string]any{"mid": "10001", "name": "TestUP"},
			},
		})
	})

	client, store, _, advance := newTestTicketClient(t, mux, true, t0)
	// Register releaseAll AFTER srv.Close (LIFO) so it unblocks handlers BEFORE srv.Close runs.
	t.Cleanup(releaseAll)

	beforeCookies := store.Cookies()
	beforeHeader := store.CookieHeader()

	// 1. 6 concurrent requests coalesce into a SINGLE GenWebTicket call and all receive bili_ticket overlay.
	const workers = 6
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := client.UserCard(context.Background(), 10001)
			errs <- err
		}()
	}
	<-ticketStarted
	// Brief wait so peer goroutines park on singleflight call.done before releasing.
	time.Sleep(25 * time.Millisecond)
	releaseAll()
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent UserCard failed: %v", err)
		}
	}
	if got := ticketCalls.Load(); got != 1 {
		t.Fatalf("singleflight GenWebTicket calls = %d, want 1", got)
	}
	wantExp1 := strconv.FormatInt(t0.Unix()+259200, 10)
	cookieMu.Lock()
	if len(cardCookies) != workers {
		t.Fatalf("cardCookies count = %d, want %d", len(cardCookies), workers)
	}
	for i, ck := range cardCookies {
		if !strings.Contains(ck, "SESSDATA=synth_sess_ticket") ||
			!strings.Contains(ck, "bili_ticket=synth_ticket_v1") ||
			!strings.Contains(ck, "bili_ticket_expires="+wantExp1) {
			t.Errorf("worker %d Cookie = %q, missing ticket overlay", i, ck)
		}
	}
	cardCookies = nil
	cookieMu.Unlock()

	// Verify credential.Store was NEVER mutated in memory or on disk.
	afterCookies := store.Cookies()
	if store.CookieHeader() != beforeHeader || len(afterCookies) != len(beforeCookies) {
		t.Fatalf("credential.Store mutated by web ticket overlay: before=%v after=%v", beforeCookies, afterCookies)
	}
	if _, hasTicket := afterCookies["bili_ticket"]; hasTicket {
		t.Fatal("credential.Store must not persist bili_ticket")
	}

	// 2. +60h (outside 6h proactive refresh margin of 72h TTL): 0 new GenWebTicket calls.
	advance(60 * time.Hour)
	if _, err := client.UserCard(context.Background(), 10001); err != nil {
		t.Fatalf("UserCard at +60h: %v", err)
	}
	if got := ticketCalls.Load(); got != 1 {
		t.Fatalf("ticketCalls at +60h = %d, want 1", got)
	}

	// 3. +66h01m (inside 6h proactive refresh margin): triggers 1 refresh to v2.
	advance(6*time.Hour + time.Minute)
	tRefresh := t0.Add(66*time.Hour + time.Minute)
	currentTicket.Store("synth_ticket_v2")
	currentCreated.Store(tRefresh.Unix())
	if _, err := client.UserCard(context.Background(), 10001); err != nil {
		t.Fatalf("UserCard at +66h01m: %v", err)
	}
	if got := ticketCalls.Load(); got != 2 {
		t.Fatalf("ticketCalls at +66h01m = %d, want 2", got)
	}
	wantExp2 := strconv.FormatInt(tRefresh.Unix()+259200, 10)
	cookieMu.Lock()
	lastCK := cardCookies[len(cardCookies)-1]
	cookieMu.Unlock()
	if !strings.Contains(lastCK, "bili_ticket=synth_ticket_v2") ||
		strings.Contains(lastCK, "synth_ticket_v1") ||
		!strings.Contains(lastCK, "bili_ticket_expires="+wantExp2) {
		t.Fatalf("refreshed Cookie = %q, want v2 with expires=%s", lastCK, wantExp2)
	}

	// 4. Credential rotation invalidates old ticket and refreshes for new account.
	if _, err := store.SaveManual("SESSDATA=synth_sess_acct2; bili_jct=synth_csrf_acct2; DedeUserID=20002", ""); err != nil {
		t.Fatalf("SaveManual acct2: %v", err)
	}
	currentTicket.Store("synth_ticket_acct2")
	if _, err := client.UserCard(context.Background(), 10001); err != nil {
		t.Fatalf("UserCard after credential switch: %v", err)
	}
	if got := ticketCalls.Load(); got != 3 {
		t.Fatalf("ticketCalls after credential switch = %d, want 3", got)
	}
	cookieMu.Lock()
	acct2CK := cardCookies[len(cardCookies)-1]
	cookieMu.Unlock()
	if !strings.Contains(acct2CK, "SESSDATA=synth_sess_acct2") || !strings.Contains(acct2CK, "bili_ticket=synth_ticket_acct2") {
		t.Fatalf("acct2 Cookie = %q, want synth_ticket_acct2", acct2CK)
	}

	// 5. Logout clears cached ticket state cleanly.
	if err := client.LogoutCredential(); err != nil {
		t.Fatalf("LogoutCredential: %v", err)
	}
	client.ticketMu.Lock()
	remainingTicket := client.ticketValue
	client.ticketMu.Unlock()
	if remainingTicket != "" {
		t.Fatalf("ticketValue after logout = %q, want empty", remainingTicket)
	}
}

func TestWebTicketOpportunisticWBISeedingSkipsNav(t *testing.T) {
	t.Parallel()
	var ticketCalls, navCalls, viewCalls atomic.Int32
	var gotViewCookie, gotViewWRid string
	t0 := time.Unix(1700000000, 0).UTC()

	mux := http.NewServeMux()
	mux.HandleFunc(webTicketEndpointPath, func(w http.ResponseWriter, r *http.Request) {
		ticketCalls.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"ticket":     "synth_ticket_seed_wbi",
				"created_at": t0.Unix(),
				"ttl":        259200,
				"nav": map[string]any{
					"img": "https://i0.hdslb.com/bfs/wbi/" + testTicketImgKeyA + ".png",
					"sub": "https://i0.hdslb.com/bfs/wbi/" + testTicketSubKeyA + ".png",
				},
			},
		})
	})
	mux.HandleFunc("/x/web-interface/nav", func(w http.ResponseWriter, r *http.Request) {
		navCalls.Add(1)
		t.Error("unexpected /x/web-interface/nav call when GenWebTicket already seeded WBI keys")
	})
	mux.HandleFunc("/x/web-interface/wbi/view", func(w http.ResponseWriter, r *http.Request) {
		viewCalls.Add(1)
		gotViewCookie = r.Header.Get("Cookie")
		gotViewWRid = r.URL.Query().Get("w_rid")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"bvid":  "BV17x411w7KC",
				"aid":   170001,
				"title": "Seeded WBI Video",
				"cid":   9001,
			},
		})
	})

	client, _, _, _ := newTestTicketClient(t, mux, true, t0)
	vd, err := client.VideoDetail(context.Background(), "BV17x411w7KC")
	if err != nil {
		t.Fatalf("VideoDetail: %v", err)
	}
	if vd.Title != "Seeded WBI Video" {
		t.Fatalf("unexpected VideoDetail: %+v", vd)
	}
	if ticketCalls.Load() != 1 || navCalls.Load() != 0 || viewCalls.Load() != 1 {
		t.Fatalf("calls: ticket=%d nav=%d view=%d, want 1/0/1", ticketCalls.Load(), navCalls.Load(), viewCalls.Load())
	}
	if !strings.Contains(gotViewCookie, "bili_ticket=synth_ticket_seed_wbi") {
		t.Fatalf("wbi/view Cookie = %q, missing bili_ticket", gotViewCookie)
	}
	wantSigned := SignWBIParams(url.Values{"bvid": {"BV17x411w7KC"}}, MixinKey(testTicketImgKeyA, testTicketSubKeyA), t0.Unix())
	if gotViewWRid != wantSigned.Get("w_rid") {
		t.Fatalf("wbi/view w_rid = %q, want %q", gotViewWRid, wantSigned.Get("w_rid"))
	}
}

func TestNav412AndTransientFailureFallbackToGenWebTicketWBI(t *testing.T) {
	t.Parallel()
	t0 := time.Unix(1700000000, 0).UTC()

	t.Run("nav_http_412_falls_back_to_gen_web_ticket_without_tripping_breaker", func(t *testing.T) {
		var navCalls, ticketCalls, viewCalls, breakerReports atomic.Int32
		var gotWRid, gotViewCookie string

		mux := http.NewServeMux()
		mux.HandleFunc("/x/web-interface/nav", func(w http.ResponseWriter, r *http.Request) {
			navCalls.Add(1)
			w.WriteHeader(http.StatusPreconditionFailed)
		})
		mux.HandleFunc(webTicketEndpointPath, func(w http.ResponseWriter, r *http.Request) {
			ticketCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"ticket":     "synth_ticket_from_412_fallback",
					"created_at": t0.Unix(),
					"ttl":        259200,
					"nav": map[string]any{
						"img": "https://i0.hdslb.com/bfs/wbi/" + testTicketImgKeyB + ".png",
						"sub": "https://i0.hdslb.com/bfs/wbi/" + testTicketSubKeyB + ".png",
					},
				},
			})
		})
		mux.HandleFunc("/x/web-interface/wbi/view", func(w http.ResponseWriter, r *http.Request) {
			viewCalls.Add(1)
			gotWRid = r.URL.Query().Get("w_rid")
			gotViewCookie = r.Header.Get("Cookie")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"bvid":  "BV17x411w7KC",
					"aid":   170001,
					"title": "Recovered Via GenWebTicket",
					"cid":   9001,
				},
			})
		})

		client, _, _, _ := newTestTicketClient(t, mux, false, t0)
		client.SetAutomaticRequestHandlers(nil, func(string) { breakerReports.Add(1) })
		ctx := site.WithAutomaticRequests(context.Background(), "auto-cache")

		vd, err := client.VideoDetail(ctx, "BV17x411w7KC")
		if err != nil {
			t.Fatalf("VideoDetail after /nav 412 fallback failed: %v", err)
		}
		if vd.Title != "Recovered Via GenWebTicket" {
			t.Fatalf("unexpected title: %q", vd.Title)
		}
		if navCalls.Load() != 1 || ticketCalls.Load() != 1 || viewCalls.Load() != 1 {
			t.Fatalf("calls: nav=%d ticket=%d view=%d, want 1/1/1", navCalls.Load(), ticketCalls.Load(), viewCalls.Load())
		}
		if breakerReports.Load() != 0 {
			t.Fatalf("breakerReports = %d, want 0 when fallback recovers", breakerReports.Load())
		}
		wantSigned := SignWBIParams(url.Values{"bvid": {"BV17x411w7KC"}}, MixinKey(testTicketImgKeyB, testTicketSubKeyB), t0.Unix())
		if gotWRid != wantSigned.Get("w_rid") {
			t.Fatalf("w_rid = %q, want %q", gotWRid, wantSigned.Get("w_rid"))
		}
		if !strings.Contains(gotViewCookie, "bili_ticket=synth_ticket_from_412_fallback") {
			t.Fatalf("wbi/view Cookie = %q, expected ticket cached by fallback", gotViewCookie)
		}
	})

	t.Run("nav_transient_502_falls_back_to_gen_web_ticket", func(t *testing.T) {
		var navCalls, ticketCalls atomic.Int32
		mux := http.NewServeMux()
		mux.HandleFunc("/x/web-interface/nav", func(w http.ResponseWriter, r *http.Request) {
			navCalls.Add(1)
			w.WriteHeader(http.StatusBadGateway)
		})
		mux.HandleFunc(webTicketEndpointPath, func(w http.ResponseWriter, r *http.Request) {
			ticketCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"ticket":     "synth_ticket_from_502_fallback",
					"created_at": t0.Unix(),
					"ttl":        259200,
					"nav": map[string]any{
						"img": "https://i0.hdslb.com/bfs/wbi/" + testTicketImgKeyA + ".png",
						"sub": "https://i0.hdslb.com/bfs/wbi/" + testTicketSubKeyA + ".png",
					},
				},
			})
		})
		mux.HandleFunc("/x/web-interface/wbi/view", func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{"bvid": "BV17x411w7KC", "aid": 170001, "title": "OK 502 Fallback", "cid": 1},
			})
		})

		client, _, _, _ := newTestTicketClient(t, mux, false, t0)
		if _, err := client.VideoDetail(context.Background(), "BV17x411w7KC"); err != nil {
			t.Fatalf("VideoDetail after /nav 502 fallback failed: %v", err)
		}
		if navCalls.Load() != 1 || ticketCalls.Load() != 1 {
			t.Fatalf("calls: nav=%d ticket=%d, want 1/1", navCalls.Load(), ticketCalls.Load())
		}
	})

	t.Run("nav_412_and_gen_web_ticket_fatal_stops_immediately_once", func(t *testing.T) {
		fatalCases := []struct {
			name        string
			handler     func(http.ResponseWriter)
			wantKind    string
			wantBreaker int32
			wantExpired int32
		}{
			{
				name:        "ticket_http_412",
				handler:     func(w http.ResponseWriter) { w.WriteHeader(http.StatusPreconditionFailed) },
				wantKind:    ErrKindRiskControl,
				wantBreaker: 1,
			},
			{
				name:        "ticket_minus_352",
				handler:     func(w http.ResponseWriter) { _, _ = w.Write([]byte(`{"code":-352,"message":"risk"}`)) },
				wantKind:    ErrKindRiskControl,
				wantBreaker: 1,
			},
			{
				name:        "ticket_minus_101",
				handler:     func(w http.ResponseWriter) { _, _ = w.Write([]byte(`{"code":-101,"message":"not login"}`)) },
				wantKind:    ErrKindAuthRequired,
				wantBreaker: 0,
				wantExpired: 1,
			},
		}

		for _, tc := range fatalCases {
			t.Run(tc.name, func(t *testing.T) {
				var navCalls, ticketCalls, viewCalls, breakerReports, expiredCalls atomic.Int32
				mux := http.NewServeMux()
				mux.HandleFunc("/x/web-interface/nav", func(w http.ResponseWriter, r *http.Request) {
					navCalls.Add(1)
					w.WriteHeader(http.StatusPreconditionFailed)
				})
				mux.HandleFunc(webTicketEndpointPath, func(w http.ResponseWriter, r *http.Request) {
					ticketCalls.Add(1)
					tc.handler(w)
				})
				mux.HandleFunc("/x/web-interface/wbi/view", func(w http.ResponseWriter, r *http.Request) {
					viewCalls.Add(1)
					t.Error("must not call wbi/view after fallback failure")
				})

				client, _, _, _ := newTestTicketClient(t, mux, false, t0)
				client.SetAutomaticRequestHandlers(nil, func(string) { breakerReports.Add(1) })
				client.SetAuthExpiredHandler(func() { expiredCalls.Add(1) })
				ctx := site.WithAutomaticRequests(context.Background(), "auto-cache")

				if _, err := client.VideoDetail(ctx, "BV17x411w7KC"); !IsKind(err, tc.wantKind) {
					t.Fatalf("err = %v, want kind %q", err, tc.wantKind)
				}
				if navCalls.Load() != 1 || ticketCalls.Load() != 1 || viewCalls.Load() != 0 {
					t.Fatalf("calls: nav=%d ticket=%d view=%d, want 1/1/0", navCalls.Load(), ticketCalls.Load(), viewCalls.Load())
				}
				if breakerReports.Load() != tc.wantBreaker || expiredCalls.Load() != tc.wantExpired {
					t.Fatalf("breaker=%d (want %d) expired=%d (want %d)", breakerReports.Load(), tc.wantBreaker, expiredCalls.Load(), tc.wantExpired)
				}
			})
		}
	})

	t.Run("wbi_minus_352_force_refresh_nav_412_recovers_via_gen_web_ticket", func(t *testing.T) {
		var navCalls, ticketCalls, viewCalls, breakerReports atomic.Int32
		mux := http.NewServeMux()
		mux.HandleFunc("/x/web-interface/nav", func(w http.ResponseWriter, r *http.Request) {
			navCalls.Add(1)
			w.WriteHeader(http.StatusPreconditionFailed)
		})
		mux.HandleFunc(webTicketEndpointPath, func(w http.ResponseWriter, r *http.Request) {
			ticketCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"ticket":     "synth_ticket_retry_wbi",
					"created_at": t0.Unix(),
					"ttl":        259200,
					"nav": map[string]any{
						"img": "https://i0.hdslb.com/bfs/wbi/" + testTicketImgKeyB + ".png",
						"sub": "https://i0.hdslb.com/bfs/wbi/" + testTicketSubKeyB + ".png",
					},
				},
			})
		})
		mux.HandleFunc("/x/web-interface/wbi/view", func(w http.ResponseWriter, r *http.Request) {
			if viewCalls.Add(1) == 1 {
				_, _ = w.Write([]byte(`{"code":-352,"message":"stale wbi key"}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{"bvid": "BV17x411w7KC", "aid": 170001, "title": "Recovered Retry", "cid": 1},
			})
		})

		client, _, _, _ := newTestTicketClient(t, mux, false, t0)
		client.SetWBIKeys(testTicketImgKeyA, testTicketSubKeyA) // 2m old (>60s), permits 1 -352 refresh
		client.SetAutomaticRequestHandlers(nil, func(string) { breakerReports.Add(1) })
		ctx := site.WithAutomaticRequests(context.Background(), "auto-cache")

		vd, err := client.VideoDetail(ctx, "BV17x411w7KC")
		if err != nil || vd.Title != "Recovered Retry" {
			t.Fatalf("VideoDetail = (%+v, %v), want Recovered Retry", vd, err)
		}
		if navCalls.Load() != 1 || ticketCalls.Load() != 1 || viewCalls.Load() != 2 || breakerReports.Load() != 0 {
			t.Fatalf("calls: nav=%d ticket=%d view=%d breaker=%d, want 1/1/2/0", navCalls.Load(), ticketCalls.Load(), viewCalls.Load(), breakerReports.Load())
		}
	})

	t.Run("force_refresh_gen_web_ticket_412_never_double_invokes_gen_web_ticket", func(t *testing.T) {
		var navCalls, ticketCalls, breakerReports atomic.Int32
		mux := http.NewServeMux()
		mux.HandleFunc("/x/web-interface/nav", func(w http.ResponseWriter, r *http.Request) {
			navCalls.Add(1)
			t.Error("/nav should not be reached when ensureWebTicket hits 412")
		})
		mux.HandleFunc(webTicketEndpointPath, func(w http.ResponseWriter, r *http.Request) {
			ticketCalls.Add(1)
			w.WriteHeader(http.StatusPreconditionFailed)
		})
		client, _, _, _ := newTestTicketClient(t, mux, true, t0)
		client.SetAutomaticRequestHandlers(nil, func(string) { breakerReports.Add(1) })
		ctx := site.WithAutomaticRequests(context.Background(), "auto-cache")
		if _, err := client.ensureMixinKey(ctx, true); !IsKind(err, ErrKindRiskControl) {
			t.Fatalf("ensureMixinKey(forceRefresh=true) err = %v, want risk_control", err)
		}
		if navCalls.Load() != 0 || ticketCalls.Load() != 1 || breakerReports.Load() != 1 {
			t.Fatalf("calls: nav=%d ticket=%d breaker=%d, want 0/1/1", navCalls.Load(), ticketCalls.Load(), breakerReports.Load())
		}
	})

	t.Run("nav_minus_352_or_minus_101_never_calls_gen_web_ticket", func(t *testing.T) {
		for _, code := range []int{-352, -101} {
			var ticketCalls atomic.Int32
			mux := http.NewServeMux()
			mux.HandleFunc("/x/web-interface/nav", func(w http.ResponseWriter, r *http.Request) {
				_ = json.NewEncoder(w).Encode(map[string]any{"code": code, "message": "blocked"})
			})
			mux.HandleFunc(webTicketEndpointPath, func(w http.ResponseWriter, r *http.Request) {
				ticketCalls.Add(1)
				t.Errorf("must not fall back to GenWebTicket on nav code %d", code)
			})
			client, _, _, _ := newTestTicketClient(t, mux, false, t0)
			if _, err := client.VideoDetail(context.Background(), "BV17x411w7KC"); err == nil {
				t.Fatalf("expected error on nav code %d", code)
			}
			if ticketCalls.Load() != 0 {
				t.Fatalf("ticketCalls = %d on nav code %d, want 0", ticketCalls.Load(), code)
			}
		}
	})
}

func TestWebTicketFailOpenCooldownFatalStopAndCancelHandoff(t *testing.T) {
	t.Parallel()
	t0 := time.Unix(1700000000, 0).UTC()

	t.Run("fail_open_cooldown_and_expired_ticket_suppression", func(t *testing.T) {
		var ticketCalls atomic.Int32
		var ticketMode atomic.Value
		ticketMode.Store("503")
		var lastCookie string
		var mu sync.Mutex
		var createdAt atomic.Int64
		createdAt.Store(t0.Unix())

		mux := http.NewServeMux()
		mux.HandleFunc(webTicketEndpointPath, func(w http.ResponseWriter, r *http.Request) {
			ticketCalls.Add(1)
			switch ticketMode.Load().(string) {
			case "503":
				w.WriteHeader(http.StatusServiceUnavailable)
			case "ok":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0,
					"data": map[string]any{
						"ticket":     "synth_ticket_recovered",
						"created_at": createdAt.Load(),
						"ttl":        3600, // 1h TTL -> 15m proactive refresh margin
						"nav": map[string]any{
							"img": "https://i0.hdslb.com/bfs/wbi/" + testTicketImgKeyA + ".png",
							"sub": "https://i0.hdslb.com/bfs/wbi/" + testTicketSubKeyA + ".png",
						},
					},
				})
			}
		})
		mux.HandleFunc("/x/web-interface/card", func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			lastCookie = r.Header.Get("Cookie")
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{"card": map[string]any{"mid": "10001", "name": "UP"}},
			})
		})

		client, _, _, advance := newTestTicketClient(t, mux, true, t0)

		// 1. First call hits 503 -> fails open and enters 10m cooldown.
		if _, err := client.UserCard(context.Background(), 10001); err != nil {
			t.Fatalf("UserCard fail-open on 503: %v", err)
		}
		if ticketCalls.Load() != 1 {
			t.Fatalf("ticketCalls = %d, want 1", ticketCalls.Load())
		}
		mu.Lock()
		if strings.Contains(lastCookie, "bili_ticket=") {
			t.Fatalf("unexpected bili_ticket after 503: %q", lastCookie)
		}
		mu.Unlock()

		// 2. +5m (within 10m cooldown): 0 GenWebTicket attempts.
		advance(5 * time.Minute)
		if _, err := client.UserCard(context.Background(), 10001); err != nil {
			t.Fatalf("UserCard during cooldown: %v", err)
		}
		if ticketCalls.Load() != 1 {
			t.Fatalf("ticketCalls during cooldown = %d, want 1", ticketCalls.Load())
		}

		// 3. +11m (past 10m cooldown): retries GenWebTicket and recovers!
		advance(6 * time.Minute)
		tRec := t0.Add(11 * time.Minute)
		createdAt.Store(tRec.Unix())
		ticketMode.Store("ok")
		if _, err := client.UserCard(context.Background(), 10001); err != nil {
			t.Fatalf("UserCard after cooldown recovery: %v", err)
		}
		if ticketCalls.Load() != 2 {
			t.Fatalf("ticketCalls after cooldown = %d, want 2", ticketCalls.Load())
		}
		mu.Lock()
		if !strings.Contains(lastCookie, "bili_ticket=synth_ticket_recovered") {
			t.Fatalf("Cookie after recovery = %q, missing bili_ticket", lastCookie)
		}
		mu.Unlock()

		// 4. Advance into proactive refresh margin (+50m into 60m TTL) while endpoint returns 503:
		// refresh fails open into cooldown, but still-unexpired ticket continues to be attached.
		ticketMode.Store("503")
		advance(50 * time.Minute)
		if _, err := client.UserCard(context.Background(), 10001); err != nil {
			t.Fatalf("UserCard in refresh window with 503: %v", err)
		}
		if ticketCalls.Load() != 3 {
			t.Fatalf("ticketCalls in refresh window = %d, want 3", ticketCalls.Load())
		}
		mu.Lock()
		if !strings.Contains(lastCookie, "bili_ticket=synth_ticket_recovered") {
			t.Fatalf("unexpired ticket should still be sent during fail-open cooldown: %q", lastCookie)
		}
		mu.Unlock()

		// 5. Advance past actual expiry (+11m more -> +61m > 60m TTL, still inside 10m cooldown? No, +11m > 10m; use +10m1s? Wait: +10m0s -> 60m is expired!):
		// Advance 9m59s (within 10m cooldown) -> wait: 50m + 9m59s = 59m59s (not expired).
		// Use +10m0s: at exact expiry (60m), cooldown also ends at +10m, so advance 10m -> hits 503 again (call 4) AND ticket is now expired -> must NOT send expired ticket!
		advance(10 * time.Minute)
		if _, err := client.UserCard(context.Background(), 10001); err != nil {
			t.Fatalf("UserCard past expiry with 503: %v", err)
		}
		mu.Lock()
		if strings.Contains(lastCookie, "bili_ticket=") {
			t.Fatalf("expired bili_ticket must NOT be sent: %q", lastCookie)
		}
		mu.Unlock()
	})

	t.Run("fatal_risk_and_auth_errors_stop_immediately_without_retry", func(t *testing.T) {
		cases := []struct {
			name        string
			respond     func(http.ResponseWriter)
			wantKind    string
			wantBreaker int32
			wantExpired int32
		}{
			{
				name:        "http_412",
				respond:     func(w http.ResponseWriter) { w.WriteHeader(http.StatusPreconditionFailed) },
				wantKind:    ErrKindRiskControl,
				wantBreaker: 1,
			},
			{
				name:        "code_minus_352",
				respond:     func(w http.ResponseWriter) { _, _ = w.Write([]byte(`{"code":-352,"message":"风控"}`)) },
				wantKind:    ErrKindRiskControl,
				wantBreaker: 1,
			},
			{
				name:        "code_minus_412",
				respond:     func(w http.ResponseWriter) { _, _ = w.Write([]byte(`{"code":-412,"message":"拦截"}`)) },
				wantKind:    ErrKindRiskControl,
				wantBreaker: 1,
			},
			{
				name:        "v_voucher",
				respond:     func(w http.ResponseWriter) { _, _ = w.Write([]byte(`{"code":0,"data":{"v_voucher":"voucher_synth"}}`)) },
				wantKind:    ErrKindRiskControl,
				wantBreaker: 1,
			},
			{
				name:        "http_429",
				respond:     func(w http.ResponseWriter) { w.WriteHeader(http.StatusTooManyRequests) },
				wantKind:    ErrKindRateLimited,
				wantBreaker: 1,
			},
			{
				name:        "code_minus_101",
				respond:     func(w http.ResponseWriter) { _, _ = w.Write([]byte(`{"code":-101,"message":"未登录"}`)) },
				wantKind:    ErrKindAuthRequired,
				wantBreaker: 0,
				wantExpired: 1,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var ticketCalls, cardCalls, breakerReports, expiredCalls atomic.Int32
				mux := http.NewServeMux()
				mux.HandleFunc(webTicketEndpointPath, func(w http.ResponseWriter, r *http.Request) {
					ticketCalls.Add(1)
					tc.respond(w)
				})
				mux.HandleFunc("/x/web-interface/card", func(w http.ResponseWriter, r *http.Request) {
					cardCalls.Add(1)
					t.Error("underlying API must not execute after fatal GenWebTicket error")
				})

				client, _, _, _ := newTestTicketClient(t, mux, true, t0)
				client.SetAutomaticRequestHandlers(nil, func(string) { breakerReports.Add(1) })
				client.SetAuthExpiredHandler(func() { expiredCalls.Add(1) })
				ctx := site.WithAutomaticRequests(context.Background(), "auto-cache")

				if _, err := client.UserCard(ctx, 10001); !IsKind(err, tc.wantKind) {
					t.Fatalf("UserCard err = %v, want kind %q", err, tc.wantKind)
				}
				if ticketCalls.Load() != 1 || cardCalls.Load() != 0 {
					t.Fatalf("calls: ticket=%d card=%d, want 1/0", ticketCalls.Load(), cardCalls.Load())
				}
				if breakerReports.Load() != tc.wantBreaker || expiredCalls.Load() != tc.wantExpired {
					t.Fatalf("breaker=%d (want %d) expired=%d (want %d)", breakerReports.Load(), tc.wantBreaker, expiredCalls.Load(), tc.wantExpired)
				}
			})
		}
	})

	t.Run("leader_cancel_hands_off_singleflight_to_live_waiter", func(t *testing.T) {
		var ticketCalls atomic.Int32
		firstEntered := make(chan struct{})
		mux := http.NewServeMux()
		mux.HandleFunc(webTicketEndpointPath, func(w http.ResponseWriter, r *http.Request) {
			if ticketCalls.Add(1) == 1 {
				close(firstEntered)
				<-r.Context().Done()
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"ticket":     "synth_ticket_handoff",
					"created_at": t0.Unix(),
					"ttl":        259200,
				},
			})
		})
		mux.HandleFunc("/x/web-interface/card", func(w http.ResponseWriter, r *http.Request) {
			if !strings.Contains(r.Header.Get("Cookie"), "bili_ticket=synth_ticket_handoff") {
				t.Errorf("waiter Card Cookie = %q, missing handoff ticket", r.Header.Get("Cookie"))
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{"card": map[string]any{"mid": "10001", "name": "HandoffUP"}},
			})
		})

		client, _, _, _ := newTestTicketClient(t, mux, true, t0)
		leaderCtx, cancelLeader := context.WithCancel(context.Background())
		defer cancelLeader()

		leaderErrCh := make(chan error, 1)
		go func() {
			_, err := client.UserCard(leaderCtx, 10001)
			leaderErrCh <- err
		}()
		<-firstEntered

		waiterErrCh := make(chan error, 1)
		go func() {
			_, err := client.UserCard(context.Background(), 10001)
			waiterErrCh <- err
		}()
		time.Sleep(25 * time.Millisecond)
		cancelLeader()

		if err := <-leaderErrCh; err == nil {
			t.Fatal("expected canceled leader error")
		}
		if err := <-waiterErrCh; err != nil {
			t.Fatalf("live waiter should recover after leader cancel, got: %v", err)
		}
		if got := ticketCalls.Load(); got != 2 {
			t.Fatalf("ticketCalls = %d, want 2 (1 canceled leader + 1 recovered waiter)", got)
		}
	})

	t.Run("error_messages_strip_csrf_and_hexsign", func(t *testing.T) {
		mux := http.NewServeMux()
		mux.HandleFunc(webTicketEndpointPath, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusPreconditionFailed)
		})
		client, store, _, _ := newTestTicketClient(t, mux, false, t0)
		if _, err := store.SaveManual("SESSDATA=synth_s; bili_jct=SYNTH_SECRET_JCT_999; DedeUserID=10001", ""); err != nil {
			t.Fatal(err)
		}
		_, err := client.GenWebTicket(context.Background())
		if err == nil {
			t.Fatal("expected 412 error")
		}
		var se *SiteError
		if !errors.As(err, &se) {
			t.Fatalf("expected SiteError, got %T", err)
		}
		combined := err.Error() + " " + se.Endpoint
		for _, forbidden := range []string{"SYNTH_SECRET_JCT_999", "hexsign", "?"} {
			if strings.Contains(combined, forbidden) {
				t.Fatalf("GenWebTicket error leaked %q: %q", forbidden, combined)
			}
		}
	})

	t.Run("malformed_or_unsafe_ticket_fails_open_on_auto_refresh_and_schema_changed_directly", func(t *testing.T) {
		mux := http.NewServeMux()
		mux.HandleFunc(webTicketEndpointPath, func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"ticket":     "bad;injected\r\n",
					"created_at": t0.Unix(),
					"ttl":        259200,
				},
			})
		})
		mux.HandleFunc("/x/web-interface/card", func(w http.ResponseWriter, r *http.Request) {
			if strings.Contains(r.Header.Get("Cookie"), "bili_ticket=") {
				t.Errorf("unsafe ticket leaked into Cookie header: %q", r.Header.Get("Cookie"))
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{"card": map[string]any{"mid": "10001", "name": "Safe"}},
			})
		})
		client, _, _, _ := newTestTicketClient(t, mux, true, t0)
		if _, err := client.GenWebTicket(context.Background()); !IsKind(err, ErrKindSchemaChanged) {
			t.Fatalf("GenWebTicket(unsafe) err = %v, want schema_changed", err)
		}
		if _, err := client.UserCard(context.Background(), 10001); err != nil {
			t.Fatalf("UserCard should fail-open on unsafe ticket payload, got: %v", err)
		}
	})

	t.Run("credential_file_on_disk_untouched_by_ticket_overlay", func(t *testing.T) {
		mux := http.NewServeMux()
		mux.HandleFunc(webTicketEndpointPath, func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"ticket":     "synth_ticket_mem_only",
					"created_at": t0.Unix(),
					"ttl":        259200,
				},
			})
		})
		mux.HandleFunc("/x/web-interface/card", func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{"card": map[string]any{"mid": "10001", "name": "DiskCheck"}},
			})
		})
		srv := httptest.NewServer(mux)
		t.Cleanup(srv.Close)

		credPath := filepath.Join(t.TempDir(), "bilibili.dpapi")
		store, _, err := credential.Open(credPath)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.SaveManual("SESSDATA=synth_disk_s; bili_jct=synth_disk_jct; DedeUserID=10001", ""); err != nil {
			t.Fatal(err)
		}
		beforeBytes, err := os.ReadFile(credPath)
		if err != nil {
			t.Fatal(err)
		}
		client := NewClient(ClientOptions{
			CredStore:            store,
			Endpoints:            Endpoints{APIBase: srv.URL},
			PacingInterval:       -1,
			AllowLocalhost:       true,
			AutoRefreshWebTicket: boolPtr(true),
			NowFunc:              func() time.Time { return t0 },
		})
		if _, err := client.UserCard(context.Background(), 10001); err != nil {
			t.Fatalf("UserCard: %v", err)
		}
		afterBytes, err := os.ReadFile(credPath)
		if err != nil {
			t.Fatal(err)
		}
		if string(beforeBytes) != string(afterBytes) {
			t.Fatal("credential file on disk was modified by in-memory web ticket refresh")
		}
	})
}

func TestWebTicketEnsureMixinAndCheckAndRefreshCookieNoDeadlock(t *testing.T) {
	t.Parallel()
	t0 := time.Unix(1700000000, 0).UTC()
	var ticketCalls, cookieInfoCalls atomic.Int32
	ticketEntered := make(chan struct{})
	releaseTicket := make(chan struct{})
	var releaseOnce sync.Once
	releaseAll := func() { releaseOnce.Do(func() { close(releaseTicket) }) }

	mux := http.NewServeMux()
	mux.HandleFunc(webTicketEndpointPath, func(w http.ResponseWriter, r *http.Request) {
		if ticketCalls.Add(1) == 1 {
			close(ticketEntered)
			select {
			case <-r.Context().Done():
				return
			case <-releaseTicket:
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"ticket":     "synth_ticket_seq_lock",
				"created_at": t0.Unix(),
				"ttl":        259200,
				"nav": map[string]any{
					"img": "https://i0.hdslb.com/bfs/wbi/" + testTicketImgKeyA + ".png",
					"sub": "https://i0.hdslb.com/bfs/wbi/" + testTicketSubKeyA + ".png",
				},
			},
		})
	})
	mux.HandleFunc("/x/web-interface/wbi/view", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{"bvid": "BV17x411w7KC", "aid": 170001, "title": "SeqLock Video", "cid": 1},
		})
	})
	mux.HandleFunc("/x/passport-login/web/cookie/info", func(w http.ResponseWriter, r *http.Request) {
		cookieInfoCalls.Add(1)
		if !strings.Contains(r.Header.Get("Cookie"), "bili_ticket=synth_ticket_seq_lock") {
			t.Errorf("cookie/info missing cached bili_ticket: %q", r.Header.Get("Cookie"))
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{"refresh": false, "timestamp": int64(1700000000123)},
		})
	})

	client, store, _, _ := newTestTicketClient(t, mux, true, t0)
	t.Cleanup(releaseAll)
	if _, err := store.SaveQR(
		map[string]string{"SESSDATA": "synth_qr_s", "bili_jct": "synth_qr_jct", "DedeUserID": "10001"},
		"synth_qr_rt", 10001, "QRUser", "",
	); err != nil {
		t.Fatalf("SaveQR: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	videoErrCh := make(chan error, 1)
	go func() {
		_, err := client.VideoDetail(ctx, "BV17x411w7KC")
		videoErrCh <- err
	}()
	<-ticketEntered

	// Start CheckAndRefreshCookie (acquires sequenceMu.Lock()) while VideoDetail's
	// ensureMixinKeyWithAge -> ensureWebTicket holds sequenceMu.RLock() and runs GenWebTicket.
	refreshErrCh := make(chan error, 1)
	go func() {
		_, err := client.CheckAndRefreshCookie(ctx)
		refreshErrCh <- err
	}()
	time.Sleep(25 * time.Millisecond)
	releaseAll()

	if err := <-videoErrCh; err != nil {
		t.Fatalf("VideoDetail failed: %v", err)
	}
	if err := <-refreshErrCh; err != nil {
		t.Fatalf("CheckAndRefreshCookie failed: %v", err)
	}
	if ticketCalls.Load() != 1 || cookieInfoCalls.Load() != 1 {
		t.Fatalf("calls: ticket=%d cookieInfo=%d, want 1/1", ticketCalls.Load(), cookieInfoCalls.Load())
	}
}

func TestWebTicketMinus352NeverTriggersWBIRetryOrDoubleBreaker(t *testing.T) {
	t.Parallel()
	t0 := time.Unix(1700000000, 0).UTC()

	t.Run("cold_start_live_room_play_info_stops_after_single_gen_web_ticket_352", func(t *testing.T) {
		var ticketCalls, navCalls, playInfoCalls, breakerReports atomic.Int32
		mux := http.NewServeMux()
		mux.HandleFunc(webTicketEndpointPath, func(w http.ResponseWriter, r *http.Request) {
			ticketCalls.Add(1)
			_, _ = w.Write([]byte(`{"code":-352,"message":"风控校验失败"}`))
		})
		mux.HandleFunc("/x/web-interface/nav", func(w http.ResponseWriter, r *http.Request) {
			navCalls.Add(1)
			t.Error("must not call /nav after GenWebTicket -352")
		})
		mux.HandleFunc("/xlive/web-room/v2/index/getRoomPlayInfo", func(w http.ResponseWriter, r *http.Request) {
			playInfoCalls.Add(1)
			t.Error("must not call getRoomPlayInfo after GenWebTicket -352")
		})

		client, _, _, _ := newTestTicketClient(t, mux, true, t0)
		client.SetAutomaticRequestHandlers(nil, func(string) { breakerReports.Add(1) })
		ctx := site.WithAutomaticRequests(context.Background(), "live")

		if _, err := client.LiveRoomPlayInfo(ctx, 7788, []string{"avc"}); !IsKind(err, ErrKindRiskControl) {
			t.Fatalf("LiveRoomPlayInfo err = %v, want risk_control", err)
		}
		if ticketCalls.Load() != 1 || navCalls.Load() != 0 || playInfoCalls.Load() != 0 || breakerReports.Load() != 1 {
			t.Fatalf("calls: ticket=%d nav=%d playInfo=%d breaker=%d, want 1/0/0/1",
				ticketCalls.Load(), navCalls.Load(), playInfoCalls.Load(), breakerReports.Load())
		}
	})

	t.Run("cached_wbi_video_detail_stops_after_single_gen_web_ticket_352", func(t *testing.T) {
		var ticketCalls, navCalls, viewCalls, breakerReports atomic.Int32
		mux := http.NewServeMux()
		mux.HandleFunc(webTicketEndpointPath, func(w http.ResponseWriter, r *http.Request) {
			ticketCalls.Add(1)
			_, _ = w.Write([]byte(`{"code":-352,"message":"风控校验失败"}`))
		})
		mux.HandleFunc("/x/web-interface/nav", func(w http.ResponseWriter, r *http.Request) {
			navCalls.Add(1)
			t.Error("must not refresh /nav after GenWebTicket -352")
		})
		mux.HandleFunc("/x/web-interface/wbi/view", func(w http.ResponseWriter, r *http.Request) {
			viewCalls.Add(1)
			t.Error("must not call wbi/view after GenWebTicket -352")
		})

		client, _, _, _ := newTestTicketClient(t, mux, true, t0)
		// Pre-seed WBI keys older than 60s so ensureMixinKeyWithAge hits cache
		// and doWBIGetWithReferer reaches doBiliJSONWithOptions -> ensureWebTicket.
		client.SetWBIKeys(testTicketImgKeyA, testTicketSubKeyA)
		client.SetAutomaticRequestHandlers(nil, func(string) { breakerReports.Add(1) })
		ctx := site.WithAutomaticRequests(context.Background(), "auto-cache")

		if _, err := client.VideoDetail(ctx, "BV17x411w7KC"); !IsKind(err, ErrKindRiskControl) {
			t.Fatalf("VideoDetail err = %v, want risk_control", err)
		}
		if ticketCalls.Load() != 1 || navCalls.Load() != 0 || viewCalls.Load() != 0 || breakerReports.Load() != 1 {
			t.Fatalf("calls: ticket=%d nav=%d view=%d breaker=%d, want 1/0/0/1",
				ticketCalls.Load(), navCalls.Load(), viewCalls.Load(), breakerReports.Load())
		}
	})

	t.Run("cached_wbi_danmaku_stops_after_single_gen_web_ticket_352", func(t *testing.T) {
		var ticketCalls, navCalls, segCalls, breakerReports atomic.Int32
		mux := http.NewServeMux()
		mux.HandleFunc(webTicketEndpointPath, func(w http.ResponseWriter, r *http.Request) {
			ticketCalls.Add(1)
			_, _ = w.Write([]byte(`{"code":-352,"message":"风控校验失败"}`))
		})
		mux.HandleFunc("/x/web-interface/nav", func(w http.ResponseWriter, r *http.Request) {
			navCalls.Add(1)
			t.Error("must not refresh /nav after GenWebTicket -352")
		})
		mux.HandleFunc("/x/v2/dm/wbi/web/seg.so", func(w http.ResponseWriter, r *http.Request) {
			segCalls.Add(1)
			t.Error("must not call seg.so after GenWebTicket -352")
		})

		client, _, _, _ := newTestTicketClient(t, mux, true, t0)
		client.SetWBIKeys(testTicketImgKeyA, testTicketSubKeyA)
		client.markDanmakuUseWBI()
		client.SetAutomaticRequestHandlers(nil, func(string) { breakerReports.Add(1) })
		ctx := site.WithAutomaticRequests(context.Background(), "auto-cache")

		if _, err := client.DanmakuXML(ctx, 556677, 120, "BV17x411w7KC"); !IsKind(err, ErrKindRiskControl) {
			t.Fatalf("DanmakuXML err = %v, want risk_control", err)
		}
		if ticketCalls.Load() != 1 || navCalls.Load() != 0 || segCalls.Load() != 0 || breakerReports.Load() != 1 {
			t.Fatalf("calls: ticket=%d nav=%d seg=%d breaker=%d, want 1/0/0/1",
				ticketCalls.Load(), navCalls.Load(), segCalls.Load(), breakerReports.Load())
		}
	})
}

func TestWebTicketClientAPITimeoutFailOpenCooldownAndNavFallback(t *testing.T) {
	t.Parallel()
	t0 := time.Unix(1700000000, 0).UTC()

	t.Run("gen_web_ticket_client_timeout_fails_open_with_10m_cooldown", func(t *testing.T) {
		var ticketCalls atomic.Int32
		var hangTicket atomic.Bool
		hangTicket.Store(true)
		unblockHang := make(chan struct{})
		var unblockOnce sync.Once
		releaseHang := func() { unblockOnce.Do(func() { close(unblockHang) }) }

		var cookieMu sync.Mutex
		var lastCookie string
		var clkMu sync.Mutex
		curNow := t0

		mux := http.NewServeMux()
		mux.HandleFunc(webTicketEndpointPath, func(w http.ResponseWriter, r *http.Request) {
			ticketCalls.Add(1)
			if hangTicket.Load() {
				select {
				case <-r.Context().Done():
					return
				case <-unblockHang:
					return
				}
			}
			clkMu.Lock()
			ts := curNow.Unix()
			clkMu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"ticket":     "synth_ticket_after_timeout",
					"created_at": ts,
					"ttl":        259200,
				},
			})
		})
		mux.HandleFunc("/x/web-interface/card", func(w http.ResponseWriter, r *http.Request) {
			cookieMu.Lock()
			lastCookie = r.Header.Get("Cookie")
			cookieMu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{"card": map[string]any{"mid": "10001", "name": "TimeoutOK"}},
			})
		})

		srv := httptest.NewServer(mux)
		t.Cleanup(srv.Close)
		t.Cleanup(releaseHang)

		store, _, err := credential.Open(filepath.Join(t.TempDir(), "bili.dpapi"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.SaveManual("SESSDATA=synth_to_s; bili_jct=synth_to_jct; DedeUserID=10001", ""); err != nil {
			t.Fatal(err)
		}
		client := NewClient(ClientOptions{
			CredStore:            store,
			Endpoints:            Endpoints{APIBase: srv.URL},
			APITimeout:           80 * time.Millisecond,
			PacingInterval:       -1,
			AllowLocalhost:       true,
			AutoRefreshWebTicket: boolPtr(true),
			NowFunc: func() time.Time {
				clkMu.Lock()
				defer clkMu.Unlock()
				return curNow
			},
		})

		// 1. Caller uses background ctx (ctx.Err()==nil); GenWebTicket hits 80ms client APITimeout
		// -> must fail open and record 10m cooldown so UserCard still succeeds.
		if _, err := client.UserCard(context.Background(), 10001); err != nil {
			t.Fatalf("UserCard after GenWebTicket client timeout failed: %v", err)
		}
		if ticketCalls.Load() != 1 {
			t.Fatalf("ticketCalls after 1st call = %d, want 1", ticketCalls.Load())
		}

		// 2. +5m (inside 10m cooldown): must NOT hit GenWebTicket again!
		clkMu.Lock()
		curNow = curNow.Add(5 * time.Minute)
		clkMu.Unlock()
		if _, err := client.UserCard(context.Background(), 10001); err != nil {
			t.Fatalf("UserCard during timeout cooldown failed: %v", err)
		}
		if ticketCalls.Load() != 1 {
			t.Fatalf("ticketCalls during timeout cooldown = %d, want 1", ticketCalls.Load())
		}

		// 3. +11m (past 10m cooldown): retries GenWebTicket and attaches ticket.
		hangTicket.Store(false)
		releaseHang()
		clkMu.Lock()
		curNow = curNow.Add(6 * time.Minute)
		clkMu.Unlock()
		if _, err := client.UserCard(context.Background(), 10001); err != nil {
			t.Fatalf("UserCard after timeout cooldown recovery failed: %v", err)
		}
		if ticketCalls.Load() != 2 {
			t.Fatalf("ticketCalls after recovery = %d, want 2", ticketCalls.Load())
		}
		cookieMu.Lock()
		gotCK := lastCookie
		cookieMu.Unlock()
		if !strings.Contains(gotCK, "bili_ticket=synth_ticket_after_timeout") {
			t.Fatalf("Cookie after timeout recovery = %q, missing bili_ticket", gotCK)
		}
	})

	t.Run("nav_client_timeout_falls_back_to_gen_web_ticket", func(t *testing.T) {
		var navCalls, ticketCalls atomic.Int32
		unblockNav := make(chan struct{})
		var unblockOnce sync.Once
		releaseNav := func() { unblockOnce.Do(func() { close(unblockNav) }) }

		mux := http.NewServeMux()
		mux.HandleFunc("/x/web-interface/nav", func(w http.ResponseWriter, r *http.Request) {
			navCalls.Add(1)
			select {
			case <-r.Context().Done():
				return
			case <-unblockNav:
				return
			}
		})
		mux.HandleFunc(webTicketEndpointPath, func(w http.ResponseWriter, r *http.Request) {
			ticketCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"ticket":     "synth_ticket_nav_timeout_fb",
					"created_at": t0.Unix(),
					"ttl":        259200,
					"nav": map[string]any{
						"img": "https://i0.hdslb.com/bfs/wbi/" + testTicketImgKeyB + ".png",
						"sub": "https://i0.hdslb.com/bfs/wbi/" + testTicketSubKeyB + ".png",
					},
				},
			})
		})
		mux.HandleFunc("/x/web-interface/wbi/view", func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{"bvid": "BV17x411w7KC", "aid": 170001, "title": "Nav Timeout Fallback", "cid": 1},
			})
		})

		srv := httptest.NewServer(mux)
		t.Cleanup(srv.Close)
		t.Cleanup(releaseNav)

		store, _, err := credential.Open(filepath.Join(t.TempDir(), "bili.dpapi"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.SaveManual("SESSDATA=synth_nt_s; bili_jct=synth_nt_jct; DedeUserID=10001", ""); err != nil {
			t.Fatal(err)
		}
		client := NewClient(ClientOptions{
			CredStore:            store,
			Endpoints:            Endpoints{APIBase: srv.URL},
			APITimeout:           80 * time.Millisecond,
			PacingInterval:       -1,
			AllowLocalhost:       true,
			AutoRefreshWebTicket: boolPtr(false),
			NowFunc:              func() time.Time { return t0 },
		})

		vd, err := client.VideoDetail(context.Background(), "BV17x411w7KC")
		if err != nil || vd.Title != "Nav Timeout Fallback" {
			t.Fatalf("VideoDetail after /nav client timeout = (%+v, %v), want Nav Timeout Fallback", vd, err)
		}
		if navCalls.Load() != 1 || ticketCalls.Load() != 1 {
			t.Fatalf("calls: nav=%d ticket=%d, want 1/1", navCalls.Load(), ticketCalls.Load())
		}
	})
}

func TestWebTicketSingleflightIsolatesAutomaticQuotaBackoffFromManualAndLive(t *testing.T) {
	t.Parallel()
	t0 := time.Unix(1700000000, 0).UTC()

	for _, rejectKind := range []string{ErrKindQuota, ErrKindBackoff} {
		t.Run(rejectKind, func(t *testing.T) {
			var ticketCalls atomic.Int32
			var cookieMu sync.Mutex
			seenCookies := make(map[string]string)

			mux := http.NewServeMux()
			mux.HandleFunc(webTicketEndpointPath, func(w http.ResponseWriter, r *http.Request) {
				ticketCalls.Add(1)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0,
					"data": map[string]any{
						"ticket":     "synth_ticket_isolated_" + rejectKind,
						"created_at": t0.Unix(),
						"ttl":        259200,
					},
				})
			})
			mux.HandleFunc("/x/web-interface/card", func(w http.ResponseWriter, r *http.Request) {
				cookieMu.Lock()
				seenCookies[r.URL.Query().Get("mid")] = r.Header.Get("Cookie")
				cookieMu.Unlock()
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0,
					"data": map[string]any{"card": map[string]any{"mid": r.URL.Query().Get("mid"), "name": "UP"}},
				})
			})

			client, _, _, _ := newTestTicketClient(t, mux, true, t0)
			client.SetAutomaticRequestHandlersFor(
				func(source string) error {
					if source == "auto-cache" {
						return &SiteError{Site: site.Bilibili, Kind: rejectKind, Message: "blocked for auto-cache"}
					}
					return nil
				},
				nil,
			)

			// Hold apiGate so auto-cache leader installs c.ticketCall and blocks in beginAPI
			// before hitting allowAutomaticRequest, letting manual & live waiters deterministically
			// park on the same ticketCall.
			client.apiGate <- struct{}{}
			gateHeld := true
			releaseGate := func() {
				if gateHeld {
					gateHeld = false
					<-client.apiGate
				}
			}
			t.Cleanup(releaseGate)

			autoErrCh := make(chan error, 1)
			go func() {
				_, err := client.UserCard(WithAutomaticRequests(context.Background(), "auto-cache"), 10001)
				autoErrCh <- err
			}()

			// Wait until auto-cache leader installs c.ticketCall.
			deadline := time.Now().Add(2 * time.Second)
			for {
				client.ticketMu.Lock()
				installed := client.ticketCall != nil && client.ticketCall.autoSource == "auto-cache"
				client.ticketMu.Unlock()
				if installed {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("timed out waiting for auto-cache singleflight leader")
				}
				time.Sleep(2 * time.Millisecond)
			}

			manualErrCh := make(chan error, 1)
			go func() {
				_, err := client.UserCard(context.Background(), 10002)
				manualErrCh <- err
			}()
			liveErrCh := make(chan error, 1)
			go func() {
				_, err := client.UserCard(WithAutomaticRequests(context.Background(), "live"), 10003)
				liveErrCh <- err
			}()
			// Give manual and live goroutines time to park on <-call.done.
			time.Sleep(25 * time.Millisecond)
			releaseGate()

			if err := <-autoErrCh; !IsKind(err, rejectKind) {
				t.Fatalf("auto-cache err = %v, want %q", err, rejectKind)
			}
			if err := <-manualErrCh; err != nil {
				t.Fatalf("manual request poisoned by auto-cache %s: %v", rejectKind, err)
			}
			if err := <-liveErrCh; err != nil {
				t.Fatalf("live request poisoned by auto-cache %s: %v", rejectKind, err)
			}
			if got := ticketCalls.Load(); got != 1 {
				t.Fatalf("ticketCalls = %d, want 1 (auto-cache rejected before HTTP; manual+live shared 1 fetch)", got)
			}
			cookieMu.Lock()
			defer cookieMu.Unlock()
			for _, mid := range []string{"10002", "10003"} {
				if !strings.Contains(seenCookies[mid], "bili_ticket=synth_ticket_isolated_"+rejectKind) {
					t.Errorf("mid %s Cookie = %q, missing ticket", mid, seenCookies[mid])
				}
			}
		})
	}
}
