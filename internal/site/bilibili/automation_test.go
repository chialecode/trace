package bilibili

import (
	"context"
	"net/http"
	"sync"
	"testing"

	"github.com/chialecode/trace/internal/site"
)

func TestSetAutomaticRequestHandlersForPassesSource(t *testing.T) {
	t.Parallel()
	client, _, _ := newTestLoggedClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/room/v1/Room/room_init":
			if r.URL.Query().Get("id") == "999999" {
				_, _ = w.Write([]byte(`{"code":-352,"message":"risk control"}`))
				return
			}
			_, _ = w.Write([]byte(`{"code":0,"data":{"room_id":10001,"short_id":0,"uid":20002,"live_status":1}}`))
		default:
			http.NotFound(w, r)
		}
	}), -1)

	var (
		mu            sync.Mutex
		guardSources  []string
		stoppedEvents []string
		blockNonLive  = true
	)
	client.SetAutomaticRequestHandlersFor(
		func(source string) error {
			mu.Lock()
			guardSources = append(guardSources, source)
			deny := blockNonLive && source != "live"
			mu.Unlock()
			if deny {
				return &site.Error{Site: site.Bilibili, Kind: site.ErrKindQuota, Message: "quota exhausted"}
			}
			return nil
		},
		func(source, kind string) {
			mu.Lock()
			stoppedEvents = append(stoppedEvents, source+":"+kind)
			mu.Unlock()
		},
	)

	// Non-live source ("cache_queue") is passed to guard and rejected when quota is exhausted.
	if _, err := client.RoomInit(WithAutomaticRequests(context.Background(), "cache_queue"), 10001); !IsKind(err, ErrKindQuota) {
		t.Fatalf("cache_queue RoomInit err = %v, want quota", err)
	}

	// Live source ("live") is passed to guard and allowed even when non-live quota is exhausted.
	info, err := client.RoomInit(WithAutomaticRequests(context.Background(), "live"), 10001)
	if err != nil || info.RoomID != 10001 {
		t.Fatalf("live RoomInit = (%+v, %v), want room 10001", info, err)
	}

	// Live risk_control reports ("live", ErrKindRiskControl) to stopped callback.
	client.ReportAutomaticError(WithAutomaticRequests(context.Background(), "live"), &SiteError{Kind: ErrKindRiskControl, Message: "risk"})
	client.ReportAutomaticError(WithAutomaticRequests(context.Background(), "cache_queue"), &SiteError{Kind: ErrKindRateLimited, Message: "rate"})
	// Subscription source continues to skip automatic stopped reporting (handled at round level).
	client.ReportAutomaticError(WithAutomaticRequests(context.Background(), "subscription"), &SiteError{Kind: ErrKindRiskControl, Message: "risk"})

	mu.Lock()
	defer mu.Unlock()
	if len(guardSources) != 2 || guardSources[0] != "cache_queue" || guardSources[1] != "live" {
		t.Fatalf("guardSources = %v, want [cache_queue live]", guardSources)
	}
	if len(stoppedEvents) != 2 || stoppedEvents[0] != "live:risk_control" || stoppedEvents[1] != "cache_queue:rate_limited" {
		t.Fatalf("stoppedEvents = %v, want [live:risk_control cache_queue:rate_limited]", stoppedEvents)
	}
}
