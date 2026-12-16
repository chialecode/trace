package mediaview

import (
	"context"
	"errors"
	"fmt"
	"image/color"
	"net/http"
	"sync/atomic"
	"testing"
	"time"
)

type gatedImageHost struct {
	*fakeHost
	fetchFn  func(ctx context.Context, path string) ([]byte, error)
	updateFn func(fn func())
}

func (g *gatedImageHost) FetchImage(ctx context.Context, path string) ([]byte, error) {
	if g.fetchFn != nil {
		return g.fetchFn(ctx, path)
	}
	return g.fakeHost.FetchImage(ctx, path)
}

func (g *gatedImageHost) Update(fn func()) {
	if g.updateFn != nil {
		g.updateFn(fn)
		return
	}
	g.fakeHost.Update(fn)
}

func TestImageLoaderLIFOPriorityPrefetchYieldAndClearCancel(t *testing.T) {
	fh, cleanup := newFakeHost(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	defer cleanup()

	samplePNG := makeTestPNG(16, 16, color.RGBA{R: 10, G: 120, B: 230, A: 255})

	gate := make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-gate:
		default:
			close(gate)
		}
	})

	fetched := make(chan string, 32)
	var activeCount atomic.Int32
	firstWaveReady := make(chan struct{}, 1)

	gh := &gatedImageHost{
		fakeHost: fh,
		fetchFn: func(ctx context.Context, path string) ([]byte, error) {
			fetched <- path
			if activeCount.Add(1) == maxConcurrentImageLoads {
				select {
				case firstWaveReady <- struct{}{}:
				default:
				}
			}
			select {
			case <-gate:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return samplePNG, nil
		},
	}

	var updates atomic.Int32
	fh.setOnUpdate(func() {
		updates.Add(1)
	})

	loader := NewImageLoader(128)
	defer loader.Clear()

	// Fill all 8 worker slots first so subsequent requests queue up deterministically.
	for i := 0; i < maxConcurrentImageLoads; i++ {
		loader.GetOrLoad(gh, fmt.Sprintf("/slot/%d.jpg", i))
	}
	select {
	case <-firstWaveReady:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for worker slots to fill")
	}
	for i := 0; i < maxConcurrentImageLoads; i++ {
		<-fetched
	}

	// Enqueue low-priority prefetch, then older interactive, then newest interactive.
	loader.Prefetch(gh, "/prefetch/low.jpg")
	loader.GetOrLoad(gh, "/visible/old.jpg")
	loader.GetOrLoad(gh, "/visible/newest.jpg")

	st := loader.Stats()
	if st.QueuedVisible != 2 || st.QueuedPrefetch != 1 {
		t.Fatalf("unexpected queue counts: %+v", st)
	}

	// Unblock one worker at a time so each freed slot deterministically pops
	// in strict LIFO interactive-before-prefetch order without goroutine races.
	wantOrder := []string{"/visible/newest.jpg", "/visible/old.jpg", "/prefetch/low.jpg"}
	for idx, want := range wantOrder {
		gate <- struct{}{}
		select {
		case got := <-fetched:
			if got != want {
				t.Fatalf("dispatch #%d = %q, want %q", idx, got, want)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for dispatch #%d (%s)", idx, want)
		}
	}

	// Release all remaining in-flight workers concurrently and wait until all 11 decode.
	updates.Store(0)
	close(gate)
	deadline := time.Now().Add(2 * time.Second)
	for loader.Len() < maxConcurrentImageLoads+3 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if loader.Len() != maxConcurrentImageLoads+3 {
		t.Fatalf("loader.Len() = %d, want %d", loader.Len(), maxConcurrentImageLoads+3)
	}

	// Coalescing should merge concurrent completions into fewer UI updates than visible items.
	time.Sleep(30 * time.Millisecond)
	if u := updates.Load(); u == 0 || u >= int32(maxConcurrentImageLoads) {
		t.Fatalf("expected coalesced UI updates in [1, %d), got %d (stats=%+v)", maxConcurrentImageLoads, u, loader.Stats())
	}
}

func TestImageLoaderClearCancelsInFlightFetchImmediately(t *testing.T) {
	fh, cleanup := newFakeHost(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	defer cleanup()

	started := make(chan struct{}, 1)
	canceled := make(chan struct{}, 1)
	gh := &gatedImageHost{
		fakeHost: fh,
		fetchFn: func(ctx context.Context, path string) ([]byte, error) {
			select {
			case started <- struct{}{}:
			default:
			}
			<-ctx.Done()
			select {
			case canceled <- struct{}{}:
			default:
			}
			return nil, ctx.Err()
		},
	}

	loader := NewImageLoader(16)
	loader.GetOrLoad(gh, "/slow/img.jpg")
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for fetch to start")
	}

	loader.Clear()
	select {
	case <-canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("ImageLoader.Clear() did not cancel in-flight fetch context")
	}
}

func TestImageLoaderBoundsScrollBacklogUsesSharedCacheAndRetry(t *testing.T) {
	fh, cleanup := newFakeHost(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	defer cleanup()

	samplePNG := makeTestPNG(16, 16, color.RGBA{R: 40, G: 200, B: 80, A: 255})

	// 1. Shared MemoryImageCache hit avoids calling FetchImage over the network.
	const cachedPath = "/cached/avatar.png"
	fh.ImageCache().Put(cachedPath, samplePNG)
	var netCalls atomic.Int32
	gh := &gatedImageHost{
		fakeHost: fh,
		fetchFn: func(ctx context.Context, path string) ([]byte, error) {
			netCalls.Add(1)
			if path == "/fail/once.png" && netCalls.Load() == 1 {
				return nil, errors.New("transient error")
			}
			return samplePNG, nil
		},
	}
	loader := NewImageLoader(16)
	defer loader.Clear()

	loader.GetOrLoad(gh, cachedPath)
	deadline := time.Now().Add(time.Second)
	for loader.Len() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if src, _, _ := loader.GetOrLoad(gh, cachedPath); src == nil {
		t.Fatal("expected decoded image from shared MemoryImageCache")
	}
	if netCalls.Load() != 0 {
		t.Fatalf("expected 0 network calls on MemoryImageCache hit, got %d", netCalls.Load())
	}

	// 2. Failure enters cooldown; Retry clears cooldown and succeeds.
	loader.GetOrLoad(gh, "/fail/once.png")
	deadline = time.Now().Add(time.Second)
	for loader.Stats().Failures == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if _, _, failed := loader.GetOrLoad(gh, "/fail/once.png"); !failed {
		t.Fatal("expected failed=true during failure cooldown")
	}
	loader.Retry(gh, "/fail/once.png")
	deadline = time.Now().Add(time.Second)
	for loader.Len() < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if src, _, failed := loader.GetOrLoad(gh, "/fail/once.png"); src == nil || failed {
		t.Fatalf("after Retry expected loaded image, got src=%v failed=%v", src != nil, failed)
	}

	// 3. Scroll burst drops oldest stale pending items and stays bounded.
	gate := make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-gate:
		default:
			close(gate)
		}
	})
	burstHost := &gatedImageHost{
		fakeHost: fh,
		fetchFn: func(ctx context.Context, path string) ([]byte, error) {
			select {
			case <-gate:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return samplePNG, nil
		},
	}
	loader2 := NewImageLoader(128)
	defer loader2.Clear()
	for i := 0; i < maxPendingInteractive+maxConcurrentImageLoads+20; i++ {
		loader2.GetOrLoad(burstHost, fmt.Sprintf("/scroll/%03d.jpg", i))
	}
	st := loader2.Stats()
	if st.QueuedVisible > maxPendingInteractive {
		t.Fatalf("QueuedVisible = %d, exceeded bound %d", st.QueuedVisible, maxPendingInteractive)
	}
	if st.DroppedStale == 0 {
		t.Fatalf("expected DroppedStale > 0 under scroll burst, got %+v", st)
	}
	close(gate)
}

func TestImageLoaderStaleGenDoesNotClobberNewGenInflightOrUpdate(t *testing.T) {
	fh, cleanup := newFakeHost(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	defer cleanup()

	samplePNG := makeTestPNG(16, 16, color.RGBA{R: 90, G: 160, B: 240, A: 255})
	const samePath = "/media/item/cover.jpg?w=480"

	gen1Started := make(chan struct{})
	gen1Release := make(chan struct{})
	gen2Started := make(chan struct{})
	gen2Release := make(chan struct{})
	gen2Updated := make(chan struct{}, 4)

	t.Cleanup(func() {
		for _, ch := range []chan struct{}{gen1Release, gen2Release} {
			select {
			case <-ch:
			default:
				close(ch)
			}
		}
	})

	var fetchCalls atomic.Int32
	gen1Host := &gatedImageHost{
		fakeHost: fh,
		fetchFn: func(ctx context.Context, path string) ([]byte, error) {
			fetchCalls.Add(1)
			close(gen1Started)
			// Deliberately ignore ctx.Done() until gen1Release so gen1 unwinds AFTER gen2 starts.
			<-gen1Release
			return samplePNG, nil
		},
	}
	gen2Host := &gatedImageHost{
		fakeHost: fh,
		fetchFn: func(ctx context.Context, path string) ([]byte, error) {
			call := fetchCalls.Add(1)
			if call == 2 {
				close(gen2Started)
			}
			<-gen2Release
			return samplePNG, nil
		},
		updateFn: func(fn func()) {
			if fn != nil {
				fn()
			}
			select {
			case gen2Updated <- struct{}{}:
			default:
			}
		},
	}

	loader := NewImageLoader(16)
	defer loader.Clear()

	// 1. Start gen1 fetch on samePath.
	loader.GetOrLoad(gen1Host, samePath)
	select {
	case <-gen1Started:
	case <-time.After(2 * time.Second):
		t.Fatal("gen1 fetch did not start")
	}

	// 2. Clear() bumps gen and immediately starts gen2 fetch for the exact same path.
	loader.Clear()
	loader.GetOrLoad(gen2Host, samePath)
	select {
	case <-gen2Started:
	case <-time.After(2 * time.Second):
		t.Fatal("gen2 fetch did not start")
	}

	// 3. Let stale gen1 finish while gen2 is still in flight.
	close(gen1Release)
	// Wait briefly for stale gen1 worker to acquire l.mu and return.
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		loader.mu.Lock()
		workers := loader.activeWorkers
		loader.mu.Unlock()
		if workers == 1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Stale gen1 must NOT have deleted gen2's inflight/inflightNotify entries.
	if st := loader.Stats(); st.InFlight != 1 {
		t.Fatalf("after stale gen1 exit, InFlight = %d, want 1", st.InFlight)
	}
	// Re-calling GetOrLoad for samePath must NOT start a duplicate 3rd fetch.
	if src, loading, failed := loader.GetOrLoad(gen2Host, samePath); src != nil || !loading || failed {
		t.Fatalf("expected gen2 still loading, got src=%v loading=%v failed=%v", src != nil, loading, failed)
	}
	if calls := fetchCalls.Load(); calls != 2 {
		t.Fatalf("expected exactly 2 fetch calls (no duplicate gen2 fetch), got %d", calls)
	}

	// 4. Release gen2 and verify both decoded cache and Host.Update redraw fire.
	close(gen2Release)
	select {
	case <-gen2Updated:
	case <-time.After(2 * time.Second):
		t.Fatal("gen2 Host.Update(nil) was lost after stale gen1 exit")
	}
	if src, loading, failed := loader.GetOrLoad(gen2Host, samePath); src == nil || loading || failed {
		t.Fatalf("expected decoded gen2 image cached, got src=%v loading=%v failed=%v", src != nil, loading, failed)
	}
}

func TestImageLoaderStaleUpdateTimerDoesNotWipeNewGenPendingUpdate(t *testing.T) {
	fh, cleanup := newFakeHost(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	defer cleanup()

	gen2Updates := make(chan struct{}, 2)
	gen1Host := &gatedImageHost{
		fakeHost: fh,
		updateFn: func(fn func()) {
			t.Errorf("stale gen1 Host.Update should not fire after Clear()")
		},
	}
	gen2Host := &gatedImageHost{
		fakeHost: fh,
		updateFn: func(fn func()) {
			if fn != nil {
				fn()
			}
			select {
			case gen2Updates <- struct{}{}:
			default:
			}
		},
	}

	loader := NewImageLoader(8)
	defer loader.Clear()

	// Arm gen1 timer, wait until its callback is ready to contend for l.mu,
	// then under l.mu bump gen (simulating Clear()) and arm gen2's pending update.
	loader.mu.Lock()
	gen1 := loader.gen
	loader.scheduleUpdateLocked(gen1Host, gen1)
	// Hold l.mu across the 8ms coalesce window so gen1's AfterFunc callback is
	// guaranteed to already be running and blocked waiting on l.mu.Lock()!
	time.Sleep(uiUpdateCoalesceWindow + 15*time.Millisecond)
	loader.gen++
	loader.updatePending = false
	loader.updateTimer = nil
	loader.updateHost = nil
	loader.updateSeq++
	loader.scheduleUpdateLocked(gen2Host, loader.gen)
	loader.mu.Unlock()

	select {
	case <-gen2Updates:
	case <-time.After(2 * time.Second):
		t.Fatal("gen2 coalesced update was wiped by stale gen1 timer callback")
	}
}
