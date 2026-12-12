package subscription

import (
	"context"
	"maps"
	"testing"

	"github.com/chialecode/trace/internal/site"
)

func TestPostRoundLiveCheckStopsOnlyTheSiteTheErrorCarries(t *testing.T) {
	t.Parallel()
	accounts := []AccountRef{{Site: string(site.Bilibili), UID: "1001"}}
	for _, tc := range []struct {
		name        string
		err         error
		wantStopped map[string]string
	}{
		{
			name:        "bilibili risk control stops bilibili",
			err:         &site.Error{Site: site.Bilibili, Kind: site.ErrKindRiskControl, Code: -352, Message: "请求触发风控拦截"},
			wantStopped: map[string]string{string(site.Bilibili): site.ErrKindRiskControl},
		},
		{
			name: "error without a site is not pinned on bilibili",
			err:  &site.Error{Kind: site.ErrKindAuthRequired, Message: "请先登录"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := &Manager{}
			m.SetSiteLiveCheck(func(context.Context, []AccountRef) error { return tc.err })
			aborted := map[string]string{}
			var summary CheckSummary
			m.runPostRoundLiveCheck(context.Background(), accounts, aborted, &summary)
			if len(summary.Errors) != 1 {
				t.Fatalf("summary.Errors = %v, want the live-check error recorded", summary.Errors)
			}
			if !maps.Equal(aborted, tc.wantStopped) {
				t.Fatalf("aborted sites = %v, want %v", aborted, tc.wantStopped)
			}
			if !maps.Equal(summary.SiteStopped, tc.wantStopped) {
				t.Fatalf("SiteStopped = %v, want %v", summary.SiteStopped, tc.wantStopped)
			}
			if summary.StoppedByRiskControl != (len(tc.wantStopped) > 0) {
				t.Fatalf("StoppedByRiskControl = %v", summary.StoppedByRiskControl)
			}
		})
	}
}
