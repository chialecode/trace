package ui

import (
	"testing"

	"github.com/chialecode/trace/internal/live"
	"github.com/chialecode/trace/internal/service"
)

func TestCollectActiveLiveRowsUsesRecordPartIndexWithFallback(t *testing.T) {
	t.Parallel()
	app, _, cleanup := newTestUIApp(t)
	defer cleanup()
	seedUIFeed(t, app, 0)

	app.LiveRooms = []live.RoomState{
		{
			Site:            "bilibili",
			RoomID:          81001,
			UID:             8101,
			Uname:           "合成B站主播A",
			Title:           "多段直播测试",
			LiveStatus:      1,
			Recording:       true,
			RecordSegments:  16,
			RecordPartIndex: 17,
		},
		{
			Site:            "bilibili",
			RoomID:          81002,
			UID:             8102,
			Uname:           "合成B站主播B",
			Title:           "回落段数测试",
			LiveStatus:      1,
			Recording:       true,
			RecordSegments:  3,
			RecordPartIndex: 0,
		},
	}
	app.LiveAccounts = []service.LiveAccountState{
		{
			Site:            "douyin",
			AccountKey:      "douyin:sec_81003",
			RecordingKey:    "douyin:live:7400000000000081003",
			UID:             "sec_81003",
			RoomID:          "7400000000000081003",
			Uname:           "合成抖音主播A",
			Title:           "抖音多段测试",
			LiveStatus:      1,
			Recording:       true,
			RecordSegments:  4,
			RecordPartIndex: 5,
		},
		{
			Site:            "douyin",
			AccountKey:      "douyin:sec_81004",
			RecordingKey:    "douyin:live:7400000000000081004",
			UID:             "sec_81004",
			RoomID:          "7400000000000081004",
			Uname:           "合成抖音主播B",
			Title:           "抖音首段回落测试",
			LiveStatus:      1,
			Recording:       true,
			RecordSegments:  0,
			RecordPartIndex: 0,
		},
	}

	rows := app.collectActiveLiveRows()
	if len(rows) != 4 {
		t.Fatalf("len(rows) = %d, want 4", len(rows))
	}
	want := []struct {
		recKey   string
		segments int
	}{
		{"bilibili:live:81001", 17},
		{"bilibili:live:81002", 3},
		{"douyin:live:7400000000000081003", 5},
		{"douyin:live:7400000000000081004", 1},
	}
	for i, w := range want {
		if rows[i].RecKey != w.recKey || rows[i].Segments != w.segments {
			t.Fatalf("row[%d] = {RecKey:%q Segments:%d}, want {RecKey:%q Segments:%d}",
				i, rows[i].RecKey, rows[i].Segments, w.recKey, w.segments)
		}
	}

	// Render tasks live view and verify active rows display "第 17 段" and "第 5 段".
	app.CurrentRoute = RouteTasks
	app.TasksSection = "live"
	tt := newTestTester(app.View, 1280, 860)
	tt.Frame()

	for _, wantSub := range []string{"第 17 段", "第 3 段", "第 5 段", "第 1 段"} {
		if !tt.HasText(wantSub) {
			t.Fatalf("rendered tasks live view missing %q: %v", wantSub, tt.Texts())
		}
	}
	for _, forbidden := range []string{"第 16 段", "第 4 段"} {
		if tt.HasText(forbidden) {
			t.Fatalf("rendered tasks live view still has off-by-one %q: %v", forbidden, tt.Texts())
		}
	}
}
