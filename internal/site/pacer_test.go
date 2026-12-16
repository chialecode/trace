package site

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"math"
	"sync"
	"testing"
	"time"
)

func TestPacerConfigClampingAndNilSafety(t *testing.T) {
	t.Parallel()

	var nilPacer *Pacer
	nilPacer.Set(time.Second, time.Second)
	if minInt, jit := nilPacer.Pacing(); minInt != 0 || jit != 0 {
		t.Fatalf("nil Pacer.Pacing() = (%v, %v), want (0, 0)", minInt, jit)
	}
	if err := nilPacer.Wait(context.Background()); err != nil {
		t.Fatalf("nil Pacer.Wait() = %v, want nil", err)
	}
	if err := nilPacer.WaitWithMinInterval(context.Background(), time.Second); err != nil {
		t.Fatalf("nil Pacer.WaitWithMinInterval() = %v, want nil", err)
	}
	if got := nilPacer.RandomDuration(time.Second); got != 0 {
		t.Fatalf("nil Pacer.RandomDuration() = %v, want 0", got)
	}

	p := NewPacer(PacerOptions{MinInterval: -5 * time.Second, JitterMax: -1 * time.Second})
	if minInt, jit := p.Pacing(); minInt != 0 || jit != 0 {
		t.Fatalf("negative init Pacing() = (%v, %v), want (0, 0)", minInt, jit)
	}

	p.Set(800*time.Millisecond, 300*time.Millisecond)
	if minInt, jit := p.Pacing(); minInt != 800*time.Millisecond || jit != 300*time.Millisecond {
		t.Fatalf("after Set positive: Pacing() = (%v, %v)", minInt, jit)
	}

	p.Set(-10*time.Millisecond, -20*time.Millisecond)
	if minInt, jit := p.Pacing(); minInt != 0 || jit != 0 {
		t.Fatalf("after Set negative: Pacing() = (%v, %v), want (0, 0)", minInt, jit)
	}
}

func TestPacerWaitDeterministicSpacingJitterAndOverride(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	var sleeps []time.Duration

	// Build deterministic entropy bytes: 0 -> 0ns jitter, 150ms in ns -> 150ms jitter.
	var entBuf bytes.Buffer
	_ = binary.Write(&entBuf, binary.LittleEndian, uint64(0))
	_ = binary.Write(&entBuf, binary.LittleEndian, uint64(150*time.Millisecond))
	_ = binary.Write(&entBuf, binary.LittleEndian, uint64(0))

	p := NewPacer(PacerOptions{
		MinInterval: 1000 * time.Millisecond,
		JitterMax:   300 * time.Millisecond,
		Entropy:     &entBuf,
		Now:         func() time.Time { return now },
		Sleep: func(_ context.Context, d time.Duration) error {
			sleeps = append(sleeps, d)
			now = now.Add(d)
			return nil
		},
	})

	// 1st wait: no previous request -> zero sleep, stamps lastReqAt = now.
	if err := p.Wait(context.Background()); err != nil {
		t.Fatalf("wait 1: %v", err)
	}
	if len(sleeps) != 0 {
		t.Fatalf("wait 1 sleeps = %v, want none", sleeps)
	}

	// 2nd wait immediately: entropy=0 -> sleeps exactly 1000ms.
	if err := p.Wait(context.Background()); err != nil {
		t.Fatalf("wait 2: %v", err)
	}
	if len(sleeps) != 1 || sleeps[0] != 1000*time.Millisecond {
		t.Fatalf("wait 2 sleeps = %v, want [1s]", sleeps)
	}

	// Advance clock by 200ms before 3rd wait: entropy=150ms -> target is +1150ms -> sleeps 950ms.
	now = now.Add(200 * time.Millisecond)
	if err := p.Wait(context.Background()); err != nil {
		t.Fatalf("wait 3: %v", err)
	}
	if len(sleeps) != 2 || sleeps[1] != 950*time.Millisecond {
		t.Fatalf("wait 3 sleeps = %v, want [1s 950ms]", sleeps)
	}

	// 4th wait with dynamic minInterval override (3x = 3000ms, entropy=0) -> sleeps 3000ms.
	if err := p.WaitWithMinInterval(context.Background(), 3000*time.Millisecond); err != nil {
		t.Fatalf("wait 4 override: %v", err)
	}
	if len(sleeps) != 3 || sleeps[2] != 3000*time.Millisecond {
		t.Fatalf("wait 4 sleeps = %v, want [1s 950ms 3s]", sleeps)
	}

	// WaitWithMinInterval(0) returns immediately without sleeping.
	if err := p.WaitWithMinInterval(context.Background(), 0); err != nil {
		t.Fatalf("wait 0 override: %v", err)
	}
	if len(sleeps) != 3 {
		t.Fatalf("zero override unexpectedly slept: %v", sleeps)
	}
}

func TestPacerJitterFuncClampingAndShortEntropyFallback(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	var sleeps []time.Duration
	rawReturns := []time.Duration{-50 * time.Millisecond, 999 * time.Millisecond, 25 * time.Millisecond}
	idx := 0

	p := NewPacer(PacerOptions{
		MinInterval: 100 * time.Millisecond,
		JitterMax:   40 * time.Millisecond,
		JitterFunc: func(maxJitter time.Duration) time.Duration {
			if maxJitter != 40*time.Millisecond {
				t.Errorf("JitterFunc maxJitter = %v, want 40ms", maxJitter)
			}
			v := rawReturns[idx]
			idx++
			return v
		},
		Now: func() time.Time { return now },
		Sleep: func(_ context.Context, d time.Duration) error {
			sleeps = append(sleeps, d)
			now = now.Add(d)
			return nil
		},
	})

	_ = p.Wait(context.Background()) // stamps lastReqAt
	_ = p.Wait(context.Background()) // -50ms clamped to 0 -> 100ms
	_ = p.Wait(context.Background()) // 999ms clamped to 40ms -> 140ms
	_ = p.Wait(context.Background()) // 25ms -> 125ms

	want := []time.Duration{100 * time.Millisecond, 140 * time.Millisecond, 125 * time.Millisecond}
	if len(sleeps) != len(want) {
		t.Fatalf("sleeps = %v, want %v", sleeps, want)
	}
	for i := range want {
		if sleeps[i] != want[i] {
			t.Fatalf("sleeps[%d] = %v, want %v", i, sleeps[i], want[i])
		}
	}

	// Short entropy reader falls back safely to 0 without panic; MaxInt64 does not overflow.
	shortPacer := NewPacer(PacerOptions{Entropy: bytes.NewReader([]byte{1, 2, 3})})
	if got := shortPacer.RandomDuration(time.Second); got != 0 {
		t.Fatalf("short entropy RandomDuration = %v, want 0", got)
	}
	var maxBytes [8]byte
	binary.LittleEndian.PutUint64(maxBytes[:], math.MaxUint64)
	maxPacer := NewPacer(PacerOptions{Entropy: bytes.NewReader(maxBytes[:])})
	if got := maxPacer.RandomDuration(time.Duration(math.MaxInt64)); got < 0 {
		t.Fatalf("MaxInt64 RandomDuration overflowed: %v", got)
	}
}

func TestPacerContextCancelUnlocksMutexAndPreservesLastReqAt(t *testing.T) {
	t.Parallel()

	startedSleep := make(chan struct{})
	p := NewPacer(PacerOptions{
		MinInterval: 5 * time.Second,
		JitterMax:   0,
		Sleep: func(ctx context.Context, d time.Duration) error {
			close(startedSleep)
			return ContextSleep(ctx, d)
		},
	})

	// Stamp first request.
	if err := p.Wait(context.Background()); err != nil {
		t.Fatalf("first wait: %v", err)
	}
	firstStamped := p.lastReqAt

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- p.Wait(ctx)
	}()

	select {
	case <-startedSleep:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for pacer sleep to start")
	}

	// While Wait is sleeping, Set/Pacing MUST NOT block (mutex must be released before sleep).
	p.Set(4*time.Second, 200*time.Millisecond)
	if minInt, jit := p.Pacing(); minInt != 4*time.Second || jit != 200*time.Millisecond {
		t.Fatalf("concurrent Set/Pacing = (%v, %v)", minInt, jit)
	}

	cancel()
	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled Wait err = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for canceled Wait to return")
	}

	// Canceled wait must NOT overwrite lastReqAt.
	p.mu.Lock()
	afterCancel := p.lastReqAt
	p.mu.Unlock()
	if !afterCancel.Equal(firstStamped) {
		t.Fatalf("canceled Wait mutated lastReqAt: %v -> %v", firstStamped, afterCancel)
	}
}

func TestPacerConcurrentRaceSafety(t *testing.T) {
	t.Parallel()

	p := NewPacer(PacerOptions{
		MinInterval: time.Millisecond,
		JitterMax:   time.Millisecond,
		Sleep:       func(_ context.Context, _ time.Duration) error { return nil },
	})

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 40; i++ {
				if id%2 == 0 {
					_ = p.Wait(context.Background())
				} else {
					_ = p.WaitWithMinInterval(context.Background(), 2*time.Millisecond)
				}
				if i%5 == 0 {
					p.Set(time.Duration(i%3+1)*time.Millisecond, time.Duration(i%2)*time.Millisecond)
					_, _ = p.Pacing()
				}
				_ = p.RandomDuration(5 * time.Millisecond)
			}
		}(g)
	}
	wg.Wait()
}
