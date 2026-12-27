package subscriptions

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"trace.invalid/trace/cmd/trace-mobile/internal/theme"
	"trace.invalid/trace/internal/companionapi"
	"trace.invalid/trace/internal/testutil"
	"github.com/egoist/mygo/ui"
)

func TestAccountBioSheet(t *testing.T) {
	cli, proxy, cleanup := startFakeCompanionServer(t, func(w http.ResponseWriter, r *http.Request) {
		v, body := 2, "新的简介"
		if r.URL.Query().Get("version") == "1" {
			v, body = 1, "之前的简介"
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(companionapi.AccountBioDTO{Version: v, Latest: 2, Text: body, ObservedAt: "2026-10-01T00:00:00Z"})
	})
	defer cleanup()
	h := newFakeHost(cli, proxy)
	p := New()
	p.detailSubID = "sub1"
	acc := companionapi.SubscriptionAccountDTO{CanViewBio: true, Site: "x", UID: "4001", Name: "合成账号"}
	tt := newMobileTester(func(c *ui.Context) {
		c.SetTheme(theme.TraceTheme())
		ui.Column(c).Fill().Children(func() { p.renderDetailAccountCard(c, h, acc); p.renderBio(c, h) })
	}, 360, 680)
	settleAnim(tt)
	for i, label := range []string{"查看账号简介：x:4001", "查看上一版简介", "查看下一版简介"} {
		testutil.NoError(t, tt.Click(label))
		settleAnim(tt)
		deadline := time.Now().Add(2 * time.Second)
		for p.bio != nil && p.bio.loading && time.Now().Before(deadline) {
			h.drainUpdates()
			time.Sleep(time.Millisecond)
		}
		settleAnim(tt)
		want := "新的简介"
		if i == 1 {
			want = "之前的简介"
		}
		if !tt.HasText(want) {
			t.Fatalf("%s: %v", label, tt.Texts())
		}
	}
}
