package service

import (
	"context"
	"errors"
	"sync"
	"time"

	"trace.invalid/trace/internal/site"
	"trace.invalid/trace/internal/site/x"
)

// Body t.co expansion (x.md §4.1 正文短链). The payload's entities.urls
// expanded_url / unwound_url always win; this fallback only runs for short links
// the payload left unexpanded. Results live in memory only (no new data file,
// no item.json schema change): positive results for the process lifetime up to
// xLinkCacheMax entries, failures for a short or long negative TTL.
const (
	xLinkCacheMax            = 1024
	xLinkTransientFailureTTL = 10 * time.Minute
	xLinkPermanentFailureTTL = 6 * time.Hour
	// xLinkSubBudgetDivisor caps body short-link expansion at 1/10 of the X
	// hourly automatic quota (and never below the scheduled-check reserve).
	xLinkSubBudgetDivisor = 10
)

type xLinkEntry struct {
	target   string
	err      error
	failedAt time.Time
	ttl      time.Duration
}

type xLinkCall struct {
	done   chan struct{}
	target string
	err    error
}

type xLinkExpander struct {
	mu       sync.Mutex
	entries  map[string]xLinkEntry
	order    []string
	inflight map[string]*xLinkCall
	stamps   []int64
	now      func() time.Time
}

func newXLinkExpander(now func() time.Time) *xLinkExpander {
	if now == nil {
		now = time.Now
	}
	return &xLinkExpander{
		entries:  make(map[string]xLinkEntry),
		inflight: make(map[string]*xLinkCall),
		now:      now,
	}
}

func (b *Backend) xLinks() *xLinkExpander {
	b.xLinkOnce.Do(func() {
		if b.xLinkExp == nil {
			b.xLinkExp = newXLinkExpander(nil)
		}
	})
	return b.xLinkExp
}

// CachedXShortLink returns the already-expanded destination of a body t.co link
// without any network request. It is cheap enough to call while rendering.
func (b *Backend) CachedXShortLink(shortURL string) (string, bool) {
	key := x.NormalizeTCoShortURL(shortURL)
	if b == nil || key == "" {
		return "", false
	}
	e := b.xLinks()
	e.mu.Lock()
	defer e.mu.Unlock()
	ent, ok := e.entries[key]
	if !ok || ent.target == "" {
		return "", false
	}
	return ent.target, true
}

// ExpandXShortLink resolves a body t.co link the payload left unexpanded. It
// never contacts the destination site, only t.co (cookieless, see
// x.Client.ExpandTCoTarget), and the request is charged as automatic source
// "link_expand": X backoff, the scheduled-check reserve, the X hourly quota and
// a 1/10 sub-budget all apply, and 401/403/429 trip the X automatic breaker.
// Concurrent callers for the same link share one request.
func (b *Backend) ExpandXShortLink(ctx context.Context, shortURL string) (string, error) {
	key := x.NormalizeTCoShortURL(shortURL)
	if key == "" {
		return "", &site.Error{Site: site.X, Kind: site.ErrKindBadRequest, Message: "仅支持展开 t.co 短链"}
	}
	if b == nil || b.x == nil {
		return "", &site.Error{Site: site.X, Kind: site.ErrKindUnavailable, Message: "X 客户端不可用"}
	}
	e := b.xLinks()
	e.mu.Lock()
	if ent, ok := e.entries[key]; ok {
		if ent.target != "" {
			e.mu.Unlock()
			return ent.target, nil
		}
		if e.now().Sub(ent.failedAt) < ent.ttl {
			e.mu.Unlock()
			return "", ent.err
		}
		delete(e.entries, key)
	}
	if call, ok := e.inflight[key]; ok {
		e.mu.Unlock()
		select {
		case <-call.done:
			return call.target, call.err
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	call := &xLinkCall{done: make(chan struct{})}
	e.inflight[key] = call
	e.mu.Unlock()

	target, err := b.x.ExpandTCoTarget(site.WithAutomaticRequests(ctx, x.AutomaticSourceLinkExpand), key)

	e.mu.Lock()
	delete(e.inflight, key)
	if err == nil && target != "" {
		e.storeLocked(key, xLinkEntry{target: target})
	} else if ttl := xLinkFailureTTL(err); ttl > 0 && ctx.Err() == nil {
		e.storeLocked(key, xLinkEntry{err: err, failedAt: e.now(), ttl: ttl})
	}
	e.mu.Unlock()
	call.target, call.err = target, err
	close(call.done)
	return target, err
}

func (e *xLinkExpander) storeLocked(key string, ent xLinkEntry) {
	if _, exists := e.entries[key]; !exists {
		e.order = append(e.order, key)
	}
	e.entries[key] = ent
	for len(e.entries) > xLinkCacheMax && len(e.order) > 0 {
		oldest := e.order[0]
		e.order = e.order[1:]
		delete(e.entries, oldest)
	}
	if len(e.order) > 2*xLinkCacheMax {
		kept := e.order[:0]
		for _, k := range e.order {
			if _, ok := e.entries[k]; ok {
				kept = append(kept, k)
			}
		}
		e.order = kept
	}
}

// xLinkFailureTTL keeps definitive answers (blocked target, no redirect, bad
// link) for hours and network failures briefly. Budget, backoff, login and
// rate-limit refusals are not cached here: they are re-checked by the shared
// guards (which send nothing) and the UI keeps its own retry window.
func xLinkFailureTTL(err error) time.Duration {
	var se *site.Error
	if errors.As(err, &se) && se.HTTPStatus >= 500 {
		// A t.co 5xx is a temporary outage, not a definitive answer.
		return xLinkTransientFailureTTL
	}
	switch site.KindOf(err) {
	case site.ErrKindBlocked, site.ErrKindUnavailable, site.ErrKindBadRequest, site.ErrKindUnsupportedLink:
		return xLinkPermanentFailureTTL
	case site.ErrKindNetwork:
		return xLinkTransientFailureTTL
	default:
		return 0
	}
}

// consumeXLinkSubBudget enforces the link_expand share of the X automatic
// quota before the shared hourly token is taken (same shape as Watch Later's
// sub-budget): it yields to backoff and to the scheduled-check reserve.
func (b *Backend) consumeXLinkSubBudget(sid site.ID) error {
	if b == nil || b.subs == nil {
		return nil
	}
	siteName := string(sid)
	if active, _ := b.subs.IsSiteInBackoff(siteName); active {
		return &site.Error{Site: sid, Kind: site.ErrKindBackoff, Message: "自动请求仍在退避期"}
	}
	if allowed, _ := b.subs.SiteBackgroundQuotaStatus(siteName, 1); !allowed {
		return &site.Error{Site: sid, Kind: site.ErrKindQuota, Message: "已触及订阅定时检查额度预留线，短链展开已让步"}
	}
	subBudget := b.subs.SiteHourlyQuota(siteName) / xLinkSubBudgetDivisor
	if subBudget < 1 {
		subBudget = 1
	}
	e := b.xLinks()
	now := e.now().UTC()
	cutoff := now.Add(-time.Hour).Unix()
	e.mu.Lock()
	defer e.mu.Unlock()
	kept := e.stamps[:0]
	for _, ts := range e.stamps {
		if ts > cutoff {
			kept = append(kept, ts)
		}
	}
	e.stamps = kept
	if len(kept) >= subBudget {
		return &site.Error{Site: sid, Kind: site.ErrKindQuota, Message: "本小时短链展开已达自动请求子预算上限"}
	}
	e.stamps = append(e.stamps, now.Unix())
	return nil
}
