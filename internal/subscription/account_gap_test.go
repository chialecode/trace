package subscription

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/settings"
	"trace.invalid/trace/internal/site"
	"trace.invalid/trace/internal/storage"
	"trace.invalid/trace/internal/testutil"
)

// Accounts in one round are spaced by the configured interval (2s in
// production); the first account is not delayed.
func TestCheckRoundSpacesAccountsByInterval(t *testing.T) {
	t.Parallel()
	const gap = 150 * time.Millisecond
	var mu sync.Mutex
	var hits []time.Time
	client := &fakeBiliClient{
		authed:         true,
		allowLocalhost: true,
		userDynamics: func(_ context.Context, _ int64, _ string) (site.UserDynamicsPage, error) {
			mu.Lock()
			hits = append(hits, time.Now())
			mu.Unlock()
			return site.UserDynamicsPage{}, nil
		},
	}

	tmp := t.TempDir()
	db, _, _, err := storage.OpenSQLite(filepath.Join(tmp, "library.db"))
	testutil.NoError(t, err)
	defer db.Close()
	lib, _ := library.Open(db, filepath.Join(tmp, "cache"))
	mgr, err := NewManager(db, lib, nil, client, settings.Default(filepath.Join(tmp, "cache")).Subscription, nil)
	testutil.NoError(t, err)
	mgr.SetAccountInterval(gap)
	for _, mid := range []int64{9101, 9102, 9103} {
		if _, err := mgr.Upsert(Subscription{Mid: mid, Uname: "UP", Enabled: true, Scope: "dynamic"}); err != nil {
			t.Fatal(err)
		}
	}
	started := time.Now()
	sum, err := mgr.CheckNow(context.Background(), 0)
	if err != nil || sum.CheckedCreators != 3 {
		t.Fatalf("round: %+v %v", sum, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(hits) != 3 {
		t.Fatalf("expected one request per account, got %d", len(hits))
	}
	if first := hits[0].Sub(started); first >= gap {
		t.Fatalf("first account was delayed by %v", first)
	}
	for i := 1; i < len(hits); i++ {
		if d := hits[i].Sub(hits[i-1]); d < gap-10*time.Millisecond {
			t.Fatalf("accounts %d and %d only %v apart, want >= %v", i-1, i, d, gap)
		}
	}
}
