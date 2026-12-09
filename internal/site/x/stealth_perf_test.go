package x

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chialecode/trace/internal/credential"
	"github.com/chialecode/trace/internal/site"
)

func synthUserTweetsSinglePostPayload(restID, screenName, tweetID, text string, includePromoted bool) string {
	entries := []map[string]any{
		{
			"entryId": "tweet-" + tweetID,
			"content": map[string]any{
				"entryType": "TimelineTimelineItem",
				"itemContent": map[string]any{
					"itemType": "TimelineTweet",
					"tweet_results": map[string]any{
						"result": map[string]any{
							"__typename": "Tweet",
							"rest_id":    tweetID,
							"core": map[string]any{
								"user_results": map[string]any{
									"result": map[string]any{
										"__typename": "User",
										"rest_id":    restID,
										"legacy": map[string]any{
											"screen_name":    screenName,
											"name":           "Synth " + screenName,
											"statuses_count": 10,
										},
									},
								},
							},
							"legacy": map[string]any{
								"id_str":      tweetID,
								"user_id_str": restID,
								"full_text":   text,
								"created_at":  "Thu Nov 20 10:00:00 +0000 2026",
							},
						},
					},
				},
			},
		},
	}
	if includePromoted {
		entries = append(entries, map[string]any{
			"entryId": "promoted-tweet-9999999999999999999",
			"content": map[string]any{
				"entryType": "TimelineTimelineItem",
				"itemContent": map[string]any{
					"itemType":         "TimelineTweet",
					"promotedMetadata": map[string]any{"impressionId": "synth-ad-1"},
					"tweet_results": map[string]any{
						"result": map[string]any{
							"__typename": "Tweet",
							"rest_id":    "9999999999999999999",
							"core": map[string]any{
								"user_results": map[string]any{
									"result": map[string]any{
										"__typename": "User",
										"rest_id":    restID,
										"legacy": map[string]any{
											"screen_name": screenName,
											"name":        "Synth " + screenName,
										},
									},
								},
							},
							"legacy": map[string]any{
								"id_str":      "9999999999999999999",
								"user_id_str": restID,
								"full_text":   "Promoted Ad Entry",
								"created_at":  "Thu Nov 20 10:01:00 +0000 2026",
							},
						},
					},
				},
			},
		})
	}
	payload := map[string]any{
		"data": map[string]any{
			"user": map[string]any{
				"result": map[string]any{
					"__typename": "User",
					"rest_id":    restID,
					"legacy": map[string]any{
						"screen_name":    screenName,
						"name":           "Synth " + screenName,
						"statuses_count": 10,
					},
					"timeline_v2": map[string]any{
						"timeline": map[string]any{
							"instructions": []any{
								map[string]any{
									"type":    "TimelineAddEntries",
									"entries": entries,
								},
							},
						},
					},
				},
			},
		},
	}
	b, _ := json.Marshal(payload)
	return string(b)
}

func synthEmptyUserTweetsPayload(restID, screenName string) string {
	payload := map[string]any{
		"data": map[string]any{
			"user": map[string]any{
				"result": map[string]any{
					"__typename": "User",
					"rest_id":    restID,
					"legacy": map[string]any{
						"screen_name":    screenName,
						"name":           "Synth " + screenName,
						"statuses_count": 0,
					},
					"timeline_v2": map[string]any{
						"timeline": map[string]any{
							"instructions": []any{
								map[string]any{
									"type":    "TimelineAddEntries",
									"entries": []any{},
								},
							},
						},
					},
				},
			},
		},
	}
	b, _ := json.Marshal(payload)
	return string(b)
}

func TestAdapterSetOnListPostsFetchedCallback(t *testing.T) {
	t.Parallel()
	store := newTestXStore(t, "auth_token=SYNTH_AUTH_ADAPTER_CB; ct0=SynthCT0Cb0001")
	const restID = "1000000000000000701"
	var returnEmpty atomic.Bool

	_, client := newSynthFrontendHarnessWithOpts(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/"+OpUserByRestId) {
			_, _ = w.Write([]byte(`{"data":{"user":{"result":{"__typename":"User","rest_id":"` + restID + `","legacy":{"screen_name":"cb_user","name":"Synth cb_user","statuses_count":0}}}}}`))
			return
		}
		if strings.HasSuffix(r.URL.Path, "/"+OpUserTweets) {
			if returnEmpty.Load() {
				_, _ = w.Write([]byte(synthEmptyUserTweetsPayload(restID, "cb_user")))
				return
			}
			_, _ = w.Write([]byte(synthUserTweetsSinglePostPayload(restID, "cb_user", "1890000000000000101", "hello callback", false)))
			return
		}
		http.NotFound(w, r)
	}, store, nil)

	adapter := NewAdapter(client)

	// Nil-safe without callback.
	if _, err := adapter.FetchCreatorPosts(context.Background(), restID, ""); err != nil {
		t.Fatalf("FetchCreatorPosts without callback failed: %v", err)
	}

	var mu sync.Mutex
	var captured [][]Post
	adapter.SetOnListPostsFetched(func(posts []Post) {
		mu.Lock()
		cp := append([]Post(nil), posts...)
		captured = append(captured, cp)
		mu.Unlock()
	})

	page, err := adapter.FetchCreatorPosts(context.Background(), restID, "")
	if err != nil {
		t.Fatalf("FetchCreatorPosts with callback failed: %v", err)
	}
	if len(page.Posts) != 1 {
		t.Fatalf("len(page.Posts) = %d, want 1", len(page.Posts))
	}
	mu.Lock()
	if len(captured) != 1 || len(captured[0]) != 1 || captured[0][0].ID != "1890000000000000101" {
		t.Fatalf("captured posts = %+v, want 1 post 1890000000000000101", captured)
	}
	mu.Unlock()

	// Empty page must NOT invoke callback.
	returnEmpty.Store(true)
	if _, err := adapter.FetchCreatorPosts(context.Background(), restID, ""); err != nil {
		t.Fatalf("empty FetchCreatorPosts failed: %v", err)
	}
	mu.Lock()
	if len(captured) != 1 {
		t.Fatalf("callback invoked on empty page: count = %d, want 1", len(captured))
	}
	mu.Unlock()

	// Clearing callback to nil is safe.
	adapter.SetOnListPostsFetched(nil)
	returnEmpty.Store(false)
	if _, err := adapter.FetchCreatorPosts(context.Background(), restID, ""); err != nil {
		t.Fatalf("FetchCreatorPosts after clearing callback failed: %v", err)
	}
}

func TestXGraphQLHeaderOrderRefererAndPromotedFlags(t *testing.T) {
	t.Parallel()
	store := newTestXStore(t, "auth_token=SYNTH_AUTH_GQLHDR; ct0=SynthCT0Gql0001")
	const restID = "1000000000000000702"
	const handle = "synth_creator"

	type observedReq struct {
		path         string
		rawQuery     string
		origin       string
		contentType  string
		referer      string
		secFetchSite string
		vars         map[string]any
	}
	var mu sync.Mutex
	var reqs []observedReq

	_, client := newSynthFrontendHarnessWithOpts(t, func(w http.ResponseWriter, r *http.Request) {
		var parsedVars map[string]any
		if rawVars := r.URL.Query().Get("variables"); rawVars != "" {
			_ = json.Unmarshal([]byte(rawVars), &parsedVars)
		}
		mu.Lock()
		reqs = append(reqs, observedReq{
			path:         r.URL.Path,
			rawQuery:     r.URL.RawQuery,
			origin:       r.Header.Get("Origin"),
			contentType:  r.Header.Get("Content-Type"),
			referer:      r.Header.Get("Referer"),
			secFetchSite: r.Header.Get("Sec-Fetch-Site"),
			vars:         parsedVars,
		})
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/1.1/account/settings.json"):
			_, _ = w.Write([]byte(`{"screen_name":"` + handle + `"}`))
		case strings.HasSuffix(r.URL.Path, "/"+OpUserByScreenName):
			_, _ = w.Write([]byte(synthUserByScreenNamePayload(restID, handle, "Synth Creator", "")))
		case strings.HasSuffix(r.URL.Path, "/"+OpUserTweets),
			strings.HasSuffix(r.URL.Path, "/"+OpUserTweetsAndReplies),
			strings.HasSuffix(r.URL.Path, "/"+OpUserMedia):
			_, _ = w.Write([]byte(synthUserTweetsSinglePostPayload(restID, handle, "1890000000000000201", "organic post", true)))
		default:
			http.NotFound(w, r)
		}
	}, store, func(opts *ClientOptions) {
		// Mirror production api.x.com /1.1/account/settings.json (same-site cross-origin from x.com).
		opts.Endpoints.AccountSettings = strings.Replace(opts.Endpoints.AccountSettings, "/i/api/1.1/", "/1.1/", 1)
	})

	// 1. AccountSettings (same-site cross-origin to api.x.com) MUST keep Origin: https://x.com.
	if _, err := client.GetSelfProfile(context.Background()); err != nil {
		t.Fatalf("GetSelfProfile failed: %v", err)
	}
	// 2. UserTweets with known handle (via handle cache from UserByScreenName) + promoted entry stripped client-side!
	page, err := client.GetUserTweets(context.Background(), UserTweetsRequest{RestID: restID})
	if err != nil {
		t.Fatalf("GetUserTweets failed: %v", err)
	}
	if len(page.Posts) != 1 || page.Posts[0].ID != "1890000000000000201" {
		t.Fatalf("expected promoted entry stripped and 1 organic post kept, got %+v", page.Posts)
	}
	// 3. Replies and Media tabs use /with_replies and /media Referers when handle is known.
	if _, err := client.GetUserTabTweets(context.Background(), UserTweetsRequest{RestID: restID, Tab: ProfileTabReplies}); err != nil {
		t.Fatalf("GetUserTabTweets(replies) failed: %v", err)
	}
	if _, err := client.GetUserTabTweets(context.Background(), UserTweetsRequest{RestID: restID, Tab: ProfileTabMedia}); err != nil {
		t.Fatalf("GetUserTabTweets(media) failed: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(reqs) < 5 {
		t.Fatalf("expected at least 5 requests, got %d", len(reqs))
	}

	for _, obs := range reqs {
		switch {
		case strings.HasSuffix(obs.path, "/1.1/account/settings.json"):
			if obs.origin != DefaultOrigin {
				t.Fatalf("AccountSettings Origin = %q, want %q", obs.origin, DefaultOrigin)
			}
			if obs.secFetchSite != "same-site" {
				t.Fatalf("AccountSettings Sec-Fetch-Site = %q, want same-site", obs.secFetchSite)
			}
		case strings.Contains(obs.path, "/i/api/graphql/"):
			if obs.origin != "" {
				t.Fatalf("same-origin GraphQL GET %s must omit Origin, got %q", obs.path, obs.origin)
			}
			if obs.secFetchSite != "same-origin" {
				t.Fatalf("GraphQL %s Sec-Fetch-Site = %q, want same-origin", obs.path, obs.secFetchSite)
			}
			if obs.contentType != "application/json" {
				t.Fatalf("GraphQL %s Content-Type = %q, want application/json", obs.path, obs.contentType)
			}
			vIdx := strings.Index(obs.rawQuery, "variables=")
			fIdx := strings.Index(obs.rawQuery, "features=")
			if vIdx < 0 || fIdx < 0 || vIdx >= fIdx {
				t.Fatalf("GraphQL %s rawQuery must put variables before features, got %q", obs.path, obs.rawQuery)
			}
			if ftIdx := strings.Index(obs.rawQuery, "fieldToggles="); ftIdx >= 0 && ftIdx <= fIdx {
				t.Fatalf("GraphQL %s rawQuery must put fieldToggles after features, got %q", obs.path, obs.rawQuery)
			}

			switch {
			case strings.HasSuffix(obs.path, "/"+OpUserTweets):
				if obs.referer != "https://x.com/"+handle {
					t.Fatalf("UserTweets Referer = %q, want https://x.com/%s", obs.referer, handle)
				}
				if obs.vars["includePromotedContent"] != true {
					t.Fatalf("UserTweets includePromotedContent = %v, want true", obs.vars["includePromotedContent"])
				}
				if obs.vars["withQuickPromoteEligibilityTweetFields"] != true {
					t.Fatalf("UserTweets withQuickPromoteEligibilityTweetFields = %v, want true", obs.vars["withQuickPromoteEligibilityTweetFields"])
				}
			case strings.HasSuffix(obs.path, "/"+OpUserTweetsAndReplies):
				if obs.referer != "https://x.com/"+handle+"/with_replies" {
					t.Fatalf("UserTweetsAndReplies Referer = %q, want https://x.com/%s/with_replies", obs.referer, handle)
				}
				if obs.vars["includePromotedContent"] != true {
					t.Fatalf("UserTweetsAndReplies includePromotedContent = %v, want true", obs.vars["includePromotedContent"])
				}
			case strings.HasSuffix(obs.path, "/"+OpUserMedia):
				if obs.referer != "https://x.com/"+handle+"/media" {
					t.Fatalf("UserMedia Referer = %q, want https://x.com/%s/media", obs.referer, handle)
				}
				if obs.vars["includePromotedContent"] != true {
					t.Fatalf("UserMedia includePromotedContent = %v, want true", obs.vars["includePromotedContent"])
				}
			}
		}
	}
}

func TestXFrontendMetadataDefaultTTLIs12Hours(t *testing.T) {
	t.Parallel()
	if DefaultFrontendMetadataTTL != 12*time.Hour {
		t.Fatalf("DefaultFrontendMetadataTTL = %v, want 12h", DefaultFrontendMetadataTTL)
	}
}

func TestXUserProfileShortTTLCache(t *testing.T) {
	t.Parallel()
	store := newTestXStore(t, "auth_token=SYNTH_AUTH_CACHE1; ct0=SynthCT0Cache01")

	var clockMu sync.Mutex
	curTime := time.Unix(1795328000, 0).UTC()
	var screenHits atomic.Int32
	var restHits atomic.Int32

	_, client := newSynthFrontendHarnessWithOpts(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/1.1/account/settings.json"):
			_, _ = w.Write([]byte(`{"screen_name":"user_00"}`))
		case strings.HasSuffix(r.URL.Path, "/"+OpUserByScreenName):
			screenHits.Add(1)
			var vars map[string]any
			_ = json.Unmarshal([]byte(r.URL.Query().Get("variables")), &vars)
			sn, _ := vars["screen_name"].(string)
			idNum := 1000000000000000100
			if strings.HasPrefix(sn, "user_") {
				if n, err := strconv.Atoi(strings.TrimPrefix(sn, "user_")); err == nil {
					idNum += n
				}
			}
			_, _ = w.Write([]byte(synthUserByScreenNamePayload(strconv.Itoa(idNum), sn, "User "+sn, "")))
		case strings.HasSuffix(r.URL.Path, "/"+OpUserByRestId):
			restHits.Add(1)
			var vars map[string]any
			_ = json.Unmarshal([]byte(r.URL.Query().Get("variables")), &vars)
			uid, _ := vars["userId"].(string)
			_, _ = w.Write([]byte(synthUserByScreenNamePayload(uid, "user_00", "User 00", "")))
		default:
			http.NotFound(w, r)
		}
	}, store, func(opts *ClientOptions) {
		opts.Now = func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return curTime
		}
	})

	// 1. ResolveLink -> GetUserByRestId executes ONLY 1 GraphQL call total!
	target, err := client.ResolveLink(context.Background(), "https://x.com/user_00")
	if err != nil {
		t.Fatalf("ResolveLink failed: %v", err)
	}
	if target.ID != "1000000000000000100" {
		t.Fatalf("target.ID = %q, want 1000000000000000100", target.ID)
	}
	prof, err := client.GetUserByRestId(context.Background(), target.ID)
	if err != nil {
		t.Fatalf("GetUserByRestId failed: %v", err)
	}
	if prof.ScreenName != "user_00" || screenHits.Load() != 1 || restHits.Load() != 0 {
		t.Fatalf("expected 1 UserByScreenName + 0 UserByRestId (cache hit), got prof=%+v screenHits=%d restHits=%d", prof, screenHits.Load(), restHits.Load())
	}

	// 2. GetSelfProfile MUST bypass profile cache and probe live.
	if _, err := client.GetSelfProfile(context.Background()); err != nil {
		t.Fatalf("GetSelfProfile failed: %v", err)
	}
	if screenHits.Load() != 2 {
		t.Fatalf("GetSelfProfile must bypass profile cache, screenHits = %d, want 2", screenHits.Load())
	}

	// 3. TTL expiry after 2m forces fresh upstream lookup.
	clockMu.Lock()
	curTime = curTime.Add(DefaultUserProfileCacheTTL + time.Second)
	clockMu.Unlock()
	if _, err := client.GetUserByScreenName(context.Background(), "user_00"); err != nil {
		t.Fatalf("GetUserByScreenName after TTL failed: %v", err)
	}
	if screenHits.Load() != 3 {
		t.Fatalf("expected cache miss after 2m TTL, screenHits = %d, want 3", screenHits.Load())
	}

	// 4. Max-32 entry cap evicts oldest entry (user_00) when 32 newer handles are inserted.
	for i := 1; i <= DefaultUserProfileCacheMaxEntries; i++ {
		name := fmt.Sprintf("user_%02d", i)
		if _, err := client.GetUserByScreenName(context.Background(), name); err != nil {
			t.Fatalf("GetUserByScreenName(%s) failed: %v", name, err)
		}
	}
	beforeEvicted := screenHits.Load()
	// user_32 is still cached (0 extra calls).
	if _, err := client.GetUserByScreenName(context.Background(), "user_32"); err != nil {
		t.Fatalf("cached user_32 failed: %v", err)
	}
	if screenHits.Load() != beforeEvicted {
		t.Fatalf("user_32 should still be cached, delta=%d", screenHits.Load()-beforeEvicted)
	}
	// user_00 was evicted (1 upstream call).
	if _, err := client.GetUserByScreenName(context.Background(), "user_00"); err != nil {
		t.Fatalf("evicted user_00 failed: %v", err)
	}
	if screenHits.Load() != beforeEvicted+1 {
		t.Fatalf("evicted user_00 should trigger upstream call, delta=%d", screenHits.Load()-beforeEvicted)
	}

	// 5. Cookie auth_token change invalidates cache automatically.
	if _, err := store.SaveVerifiedXManual(map[string]string{
		"auth_token": "SYNTH_AUTH_CACHE2",
		"ct0":        "SynthCT0Cache02",
	}, credential.XProfile{RestID: "1000000000000000100", ScreenName: "user_00", Name: "User 00"}); err != nil {
		t.Fatalf("SaveVerifiedXManual: %v", err)
	}
	beforeCookieChange := screenHits.Load()
	if _, err := client.GetUserByScreenName(context.Background(), "user_00"); err != nil {
		t.Fatalf("GetUserByScreenName after cookie change failed: %v", err)
	}
	if screenHits.Load() != beforeCookieChange+1 {
		t.Fatalf("cookie change must invalidate profile cache, delta=%d", screenHits.Load()-beforeCookieChange)
	}

	// 6. Logout clears cache and subsequent lookup fails with auth_required (0 network calls).
	if err := client.LogoutCredential(); err != nil {
		t.Fatalf("LogoutCredential failed: %v", err)
	}
	beforeLogoutCall := screenHits.Load()
	_, err = client.GetUserByScreenName(context.Background(), "user_00")
	if !site.IsKind(err, site.ErrKindAuthRequired) || screenHits.Load() != beforeLogoutCall {
		t.Fatalf("after logout expected auth_required with 0 calls, got err=%v delta=%d", err, screenHits.Load()-beforeLogoutCall)
	}
}

func TestXLocalProactiveRateLimitIsolationAndSoftPacing(t *testing.T) {
	t.Parallel()
	store := newTestXStore(t, "auth_token=SYNTH_AUTH_RLISO; ct0=SynthCT0RlIso01")

	var clockMu sync.Mutex
	curTime := time.Unix(1795330000, 0).UTC()
	resetTime := curTime.Add(10 * time.Minute)
	var slept []time.Duration
	var tweetsRemaining atomic.Int32
	tweetsRemaining.Store(10)
	var tweetsHits atomic.Int32
	var restHits atomic.Int32

	_, client := newSynthFrontendHarnessWithOpts(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/"+OpUserTweets):
			tweetsHits.Add(1)
			rem := tweetsRemaining.Load()
			w.Header().Set("x-rate-limit-limit", "50")
			w.Header().Set("x-rate-limit-remaining", strconv.Itoa(int(rem)))
			w.Header().Set("x-rate-limit-reset", strconv.FormatInt(resetTime.Unix(), 10))
			_, _ = w.Write([]byte(synthUserTweetsSinglePostPayload("1000000000000000703", "rl_user", "1890000000000000301", "rl post", false)))
		case strings.HasSuffix(r.URL.Path, "/"+OpUserByRestId):
			restHits.Add(1)
			w.Header().Set("x-rate-limit-limit", "95")
			w.Header().Set("x-rate-limit-remaining", "90")
			w.Header().Set("x-rate-limit-reset", strconv.FormatInt(resetTime.Unix(), 10))
			_, _ = w.Write([]byte(synthUserByScreenNamePayload("1000000000000000703", "rl_user", "RL User", "")))
		default:
			http.NotFound(w, r)
		}
	}, store, func(opts *ClientOptions) {
		opts.MinInterval = 4 * time.Second
		opts.JitterMax = -1
		opts.RateLimitJitterMax = -1
		opts.Now = func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return curTime
		}
		opts.Sleep = func(_ context.Context, d time.Duration) error {
			clockMu.Lock()
			slept = append(slept, d)
			curTime = curTime.Add(d)
			clockMu.Unlock()
			return nil
		}
	})

	var breakerCalls atomic.Int32
	client.SetAutomaticRequestHandlers(nil, func(_ string, _ error) {
		breakerCalls.Add(1)
	})
	autoCtx := site.WithAutomaticRequests(context.Background(), "subscription")

	// 1. First UserTweets call returns remaining=4 -> arms soft pacing slowdown (2.0x = 8s).
	tweetsRemaining.Store(4)
	if _, err := client.GetUserTweets(autoCtx, UserTweetsRequest{RestID: "1000000000000000703"}); err != nil {
		t.Fatalf("UserTweets call 1 failed: %v", err)
	}
	clockMu.Lock()
	slept = nil
	clockMu.Unlock()

	// 2. Second UserTweets call observes remaining=4 -> sleeps 8s (2.0x base 4s) and returns remaining=1 (arms proactive brake).
	tweetsRemaining.Store(1)
	if _, err := client.GetUserTweets(autoCtx, UserTweetsRequest{RestID: "1000000000000000703"}); err != nil {
		t.Fatalf("UserTweets call 2 failed: %v", err)
	}
	clockMu.Lock()
	if len(slept) != 1 || slept[0] != 8*time.Second {
		t.Fatalf("soft pacing sleep for remaining=4 was %v, want [8s]", slept)
	}
	slept = nil
	clockMu.Unlock()

	// 3. Third UserTweets call hits LOCAL proactive brake -> 0 upstream requests, implements IsLocalRateLimit()+RateLimitResetAt(),
	//    and MUST NOT invoke ReportAutomaticError/autoBreaker!
	_, err := client.GetUserTweets(autoCtx, UserTweetsRequest{RestID: "1000000000000000703"})
	if !site.IsKind(err, site.ErrKindRateLimited) {
		t.Fatalf("braked UserTweets err = %v, want rate_limited", err)
	}
	if tweetsHits.Load() != 2 {
		t.Fatalf("braked call hit upstream! tweetsHits = %d, want 2", tweetsHits.Load())
	}
	if breakerCalls.Load() != 0 {
		t.Fatalf("local proactive rate-limit MUST NOT call ReportAutomaticError, breakerCalls = %d", breakerCalls.Load())
	}

	// Direct interface assertion (no errors.As required) AND errors.As both work.
	localChecker, ok := err.(interface{ IsLocalRateLimit() bool })
	if !ok || !localChecker.IsLocalRateLimit() {
		t.Fatalf("expected direct IsLocalRateLimit() == true on %T", err)
	}
	var asLocal interface{ IsLocalRateLimit() bool }
	if !errors.As(err, &asLocal) || !asLocal.IsLocalRateLimit() {
		t.Fatalf("expected errors.As IsLocalRateLimit() == true on %T", err)
	}
	var resetProvider interface{ RateLimitResetAt() time.Time }
	if !errors.As(err, &resetProvider) || !resetProvider.RateLimitResetAt().Equal(resetTime) {
		t.Fatalf("RateLimitResetAt = %v, want %v", resetProvider, resetTime)
	}

	// 4. Unrelated operation (UserByRestId) is NOT blocked and uses normal base 4s pacing (not 8s slowdown).
	if _, err := client.GetUserByRestId(autoCtx, "1000000000000000703"); err != nil {
		t.Fatalf("unrelated UserByRestId failed under UserTweets local brake: %v", err)
	}
	if restHits.Load() != 1 {
		t.Fatalf("restHits = %d, want 1", restHits.Load())
	}
	clockMu.Lock()
	if len(slept) != 1 || slept[0] != 4*time.Second {
		t.Fatalf("unrelated op sleep = %v, want base [4s]", slept)
	}
	clockMu.Unlock()
}
