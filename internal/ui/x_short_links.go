package ui

import (
	"context"
	"strings"
	"time"

	"trace.invalid/trace/internal/site"
)

// Body t.co links the X payload left unexpanded are shown with their real
// destination once the backend has read it from t.co. Rendering never waits:
// the first frame shows the short link as "网页链接", one background request
// at a time fills the in-memory cache, and the next frame shows the real URL.
const (
	xShortLinkQueueMax    = 16
	xShortLinkRetryAfter  = 10 * time.Minute
	xShortLinkPendingKey  = "x-tco-expand"
	xShortLinkStateMaxLen = 2048
)

// resolveXShortLinkSpans swaps unexpanded t.co link spans for their cached
// destination (keeping the short link for the tooltip) and queues misses.
func (a *App) resolveXShortLinkSpans(paragraphs []richParagraph) {
	if a == nil || a.backend == nil {
		return
	}
	for pi := range paragraphs {
		spans := paragraphs[pi].Spans
		for si := range spans {
			sp := &spans[si]
			if sp.Kind != richSpanLink || !isTCoJumpURL(sp.URL) {
				continue
			}
			target, ok := a.backend.CachedXShortLink(sp.URL)
			if !ok {
				a.queueXShortLink(sp.URL)
				continue
			}
			clean, valid := ValidateSafeJumpURL(target)
			if !valid || isTCoJumpURL(clean) {
				continue
			}
			sp.ShortURL = sp.URL
			sp.URL = clean
			if sp.Label == "" || strings.EqualFold(sp.Label, "网页链接") || strings.HasPrefix(strings.ToLower(sp.Label), "t.co/") {
				sp.Label = FormatConciseLinkLabel(clean)
				sp.Text = sp.Label
			}
		}
	}
	a.pumpXShortLinks()
}

// xShortLinkTarget returns a t.co link's cached safe destination (used for X
// card URLs), queueing a background expansion on a miss.
func (a *App) xShortLinkTarget(shortURL string) (string, bool) {
	if a == nil || a.backend == nil || !isTCoJumpURL(shortURL) {
		return "", false
	}
	if target, ok := a.backend.CachedXShortLink(shortURL); ok {
		if clean, valid := ValidateSafeJumpURL(target); valid && !isTCoJumpURL(clean) {
			return clean, true
		}
		return "", false
	}
	a.queueXShortLink(shortURL)
	a.pumpXShortLinks()
	return "", false
}

func (a *App) queueXShortLink(shortURL string) {
	a.xShortLinkMu.Lock()
	defer a.xShortLinkMu.Unlock()
	now := time.Now()
	if !a.xShortLinkPausedUntil.IsZero() && now.Before(a.xShortLinkPausedUntil) {
		return
	}
	if a.xShortLinkRetryAt == nil {
		a.xShortLinkRetryAt = make(map[string]time.Time)
	}
	if at, seen := a.xShortLinkRetryAt[shortURL]; seen && now.Before(at) {
		return
	}
	if len(a.xShortLinkQueue) >= xShortLinkQueueMax {
		return
	}
	if len(a.xShortLinkRetryAt) >= xShortLinkStateMaxLen {
		a.xShortLinkRetryAt = make(map[string]time.Time)
	}
	// Mark as queued; the retry window starts now and is refreshed on failure.
	a.xShortLinkRetryAt[shortURL] = now.Add(xShortLinkRetryAfter)
	a.xShortLinkQueue = append(a.xShortLinkQueue, shortURL)
}

// pumpXShortLinks starts the next expansion when none is running, so body
// links never queue several requests on X's serial pacing gate at once.
func (a *App) pumpXShortLinks() {
	// Only with an async dispatcher: without one requestGuarded would run the
	// t.co request inline and block the frame (headless tests never send it).
	a.mu.Lock()
	hasDispatch := a.dispatch != nil
	a.mu.Unlock()
	if !hasDispatch || a.isPending(xShortLinkPendingKey) {
		return
	}
	a.xShortLinkMu.Lock()
	if len(a.xShortLinkQueue) == 0 {
		a.xShortLinkMu.Unlock()
		return
	}
	next := a.xShortLinkQueue[0]
	a.xShortLinkQueue = a.xShortLinkQueue[1:]
	a.xShortLinkMu.Unlock()

	backend := a.backend
	requestGuarded(a, xShortLinkPendingKey, nil, func(ctx context.Context) (string, error) {
		return backend.ExpandXShortLink(ctx, next)
	}, func(string) {
		a.pumpXShortLinks()
	}, func(err error) {
		switch site.KindOf(err) {
		case site.ErrKindQuota, site.ErrKindBackoff, site.ErrKindAuthRequired,
			site.ErrKindRateLimited, site.ErrKindRiskControl:
			// Budget or site refusal: stop expanding for a while and drop the
			// queue (those links are retried after the window when shown again).
			a.xShortLinkMu.Lock()
			a.xShortLinkPausedUntil = time.Now().Add(xShortLinkRetryAfter)
			for _, s := range a.xShortLinkQueue {
				delete(a.xShortLinkRetryAt, s)
			}
			a.xShortLinkQueue = nil
			a.xShortLinkMu.Unlock()
			return
		}
		// Silent: a link that cannot be expanded stays a plain "网页链接" link.
		a.pumpXShortLinks()
	})
}
