package ui

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"trace.invalid/trace/internal/service"
	"trace.invalid/trace/internal/site"
	"trace.invalid/trace/internal/testutil"
	"github.com/egoist/mygo/ui"
)

type fakeXShortLinkBackend struct {
	service.BackendAPI
	mu      sync.Mutex
	cache   map[string]string
	calls   []string
	targets map[string]string
	fail    error
	done    chan string
}

func (b *fakeXShortLinkBackend) CachedXShortLink(shortURL string) (string, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	v, ok := b.cache[shortURL]
	return v, ok
}

func (b *fakeXShortLinkBackend) ExpandXShortLink(_ context.Context, shortURL string) (string, error) {
	b.mu.Lock()
	b.calls = append(b.calls, shortURL)
	err := b.fail
	target := b.targets[shortURL]
	if err == nil && target != "" {
		b.cache[shortURL] = target
	}
	b.mu.Unlock()
	defer func() { b.done <- shortURL }()
	return target, err
}

func (b *fakeXShortLinkBackend) callCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.calls)
}

func newFakeXShortLinkBackend(inner service.BackendAPI) *fakeXShortLinkBackend {
	return &fakeXShortLinkBackend{
		BackendAPI: inner,
		cache:      map[string]string{},
		targets: map[string]string{
			"https://t.co/SynthUI01": "https://example.com/real-1",
			"https://t.co/SynthUI02": "https://example.org/real-2?x=1",
		},
		done: make(chan string, 32),
	}
}

func waitShortLinkCall(t *testing.T, b *fakeXShortLinkBackend) string {
	t.Helper()
	select {
	case s := <-b.done:
		return s
	case <-time.After(5 * time.Second):
		t.Fatal("expansion request was not started")
		return ""
	}
}

const xShortLinkSampleText = "正文 https://t.co/SynthUI01 与 https://t.co/SynthUI02 结尾"

func shortLinkSpans(paras []richParagraph) []richSpan {
	var out []richSpan
	for _, p := range paras {
		for _, sp := range p.Spans {
			if sp.Kind == richSpanLink {
				out = append(out, sp)
			}
		}
	}
	return out
}

func TestXShortLinkSpansExpandInBackgroundOneAtATime(t *testing.T) {
	t.Parallel()
	app, _, cleanup := newTestUIApp(t)
	defer cleanup()
	fake := newFakeXShortLinkBackend(app.backend)
	app.backend = fake

	// Without an async dispatcher nothing is requested (rendering never blocks).
	paras, _ := parseRichTextParagraphsForSite("x", xShortLinkSampleText, nil)
	app.resolveXShortLinkSpans(paras)
	if fake.callCount() != 0 {
		t.Fatalf("expansion requested without dispatcher: %d", fake.callCount())
	}
	for _, sp := range shortLinkSpans(paras) {
		if !isTCoJumpURL(sp.URL) || sp.Label != "网页链接" {
			t.Fatalf("unexpanded span = %+v", sp)
		}
	}

	var dispMu sync.Mutex
	app.mu.Lock()
	app.dispatch = func(f func()) { dispMu.Lock(); defer dispMu.Unlock(); f() }
	app.mu.Unlock()
	// The links were already queued by the first pass; this pass pumps the queue.
	paras, _ = parseRichTextParagraphsForSite("x", xShortLinkSampleText, nil)
	app.resolveXShortLinkSpans(paras)
	first := waitShortLinkCall(t, fake)
	second := waitShortLinkCall(t, fake)
	if first != "https://t.co/SynthUI01" || second != "https://t.co/SynthUI02" {
		t.Fatalf("expansion order = %q, %q", first, second)
	}
	deadline := time.Now().Add(5 * time.Second)
	for app.isPending(xShortLinkPendingKey) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if fake.callCount() != 2 {
		t.Fatalf("calls = %d, want 2", fake.callCount())
	}

	paras, _ = parseRichTextParagraphsForSite("x", xShortLinkSampleText, nil)
	app.resolveXShortLinkSpans(paras)
	spans := shortLinkSpans(paras)
	if len(spans) != 2 {
		t.Fatalf("spans = %+v", spans)
	}
	if spans[0].URL != "https://example.com/real-1" || spans[0].ShortURL != "https://t.co/SynthUI01" || spans[0].Label != "example.com/real-1" {
		t.Fatalf("span 0 = %+v", spans[0])
	}
	if spans[1].URL != "https://example.org/real-2?x=1" || spans[1].ShortURL != "https://t.co/SynthUI02" {
		t.Fatalf("span 1 = %+v", spans[1])
	}
	if fake.callCount() != 2 {
		t.Fatalf("resolved links requested again: %d", fake.callCount())
	}

	// Rendered body shows the real destination.
	app.mu.Lock()
	app.dispatch = nil
	app.mu.Unlock()
	tt := newTestTester(func(c *ui.Context) {
		app.renderRichText(c, xShortLinkSampleText, nil, richTextOptions{Site: "x"})
	}, 800, 200)
	tt.Frame()
	if !tt.HasText("example.com/real-1") || strings.Contains(strings.Join(tt.Texts(), " "), "t.co/SynthUI01") {
		t.Fatalf("rendered texts = %v", tt.Texts())
	}
}

func TestXRichCardUsesExpandedShortLink(t *testing.T) {
	t.Parallel()
	app, desk, cleanup := newTestUIApp(t)
	defer cleanup()
	fake := newFakeXShortLinkBackend(app.backend)
	fake.cache["https://t.co/SynthUI01"] = "https://example.com/real-1"
	app.backend = fake
	card := &service.XRichCardDTO{Kind: "webpage", Title: "合成卡片", URL: "https://t.co/SynthUI01"}
	tt := newTestTester(func(c *ui.Context) {
		app.renderXRichCard(c, card, "", false)
	}, 800, 300)
	tt.Frame()
	if !tt.HasText("example.com/real-1") {
		t.Fatalf("card does not show the expanded URL: %v", tt.Texts())
	}
	testutil.NoError(t, tt.Click("X卡片浏览器打开：webpage"))
	tt.Frame()
	if acts := desk.Actions(); len(acts) != 1 || acts[0].Target != "https://example.com/real-1" {
		t.Fatalf("opened = %v", acts)
	}
}

func TestXShortLinkBudgetRefusalPausesQueue(t *testing.T) {
	t.Parallel()
	app, _, cleanup := newTestUIApp(t)
	defer cleanup()
	fake := newFakeXShortLinkBackend(app.backend)
	fake.fail = &site.Error{Site: site.X, Kind: site.ErrKindQuota, Message: "synthetic quota"}
	app.backend = fake
	app.mu.Lock()
	done := make(chan struct{}, 1)
	app.dispatch = func(f func()) { f(); done <- struct{}{} }
	app.mu.Unlock()

	paras, _ := parseRichTextParagraphsForSite("x", xShortLinkSampleText, nil)
	app.resolveXShortLinkSpans(paras)
	waitShortLinkCall(t, fake)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("quota handler did not finish")
	}
	paras, _ = parseRichTextParagraphsForSite("x", xShortLinkSampleText, nil)
	app.resolveXShortLinkSpans(paras)
	if app.isPending(xShortLinkPendingKey) {
		t.Fatal("restarted refused queue")
	}
	if fake.callCount() != 1 {
		t.Fatalf("calls after quota refusal = %d, want 1", fake.callCount())
	}
	app.xShortLinkMu.Lock()
	paused := app.xShortLinkPausedUntil.After(time.Now())
	queued := len(app.xShortLinkQueue)
	app.xShortLinkMu.Unlock()
	if !paused || queued != 0 {
		t.Fatalf("paused=%v queued=%d", paused, queued)
	}
}
