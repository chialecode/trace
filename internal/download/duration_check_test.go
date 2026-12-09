package download

import (
	"strings"
	"testing"
)

// A Bilibili page listed at 129 s whose DASH streams both run 126.5 s (dev
// 2026-11-18, BV1tw411t7Pu P1) is a complete download: the merged MP4 is
// kept. A file far shorter than stated is still refused.
func TestValidateVideoOutputToleratesShortTranscode(t *testing.T) {
	t.Parallel()
	ok := MuxTrackSummary{Handlers: []string{"vide", "soun"}, MoovBeforeMdat: true, HasElst: true, DurationSec: 126.5}
	if err := validateVideoOutput(ok, 129, true); err != nil {
		t.Fatalf("126.5 s of a 129 s page refused: %v", err)
	}
	short := ok
	short.DurationSec = 60
	err := validateVideoOutput(short, 129, true)
	if err == nil || !strings.Contains(err.Error(), "超过允许容差") {
		t.Fatalf("60 s of a 129 s page: %v", err)
	}
	noAudio := ok
	noAudio.Handlers = []string{"vide"}
	if err := validateVideoOutput(noAudio, 129, true); err == nil || !strings.Contains(err.Error(), "音频轨") {
		t.Fatalf("missing audio track: %v", err)
	}
	// Short videos keep the 2-second floor.
	if durationMismatch(12.5, 10) == "" || durationMismatch(11.9, 10) != "" {
		t.Fatal("2-second floor")
	}
}

func TestSingleMP4DurationMismatchAsymmetricTolerance(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name        string
		gotSec      float64
		expectedSec float64
		wantReject  bool
	}{
		// Strict lower bound: truncated or preview MP4s must still fail.
		{name: "truncated_short_2_5s", gotSec: 2.0, expectedSec: 4.5, wantReject: true},
		{name: "truncated_medium_3_5s", gotSec: 25.5, expectedSec: 29.0, wantReject: true},
		{name: "truncated_long_over_3pct", gotSec: 95.0, expectedSec: 100.0, wantReject: true},
		{name: "slightly_short_within_floor", gotSec: 8.5, expectedSec: 10.0, wantReject: false},
		{name: "slightly_short_within_3pct", gotSec: 126.5, expectedSec: 129.0, wantReject: false},

		// Relaxed upper bound for structurally complete progressive MP4s (+max(5s, 10%)).
		{name: "positive_drift_3_3s_short_video", gotSec: 6.3, expectedSec: 3.0, wantReject: false},
		{name: "positive_drift_3_5s_medium_video", gotSec: 34.5, expectedSec: 31.0, wantReject: false},
		{name: "positive_drift_2_7s_long_video", gotSec: 80.7, expectedSec: 78.0, wantReject: false},
		{name: "positive_drift_within_10pct", gotSec: 109.0, expectedSec: 100.0, wantReject: false},

		// Extreme positive drift still fails (wrong or malformed container).
		{name: "extreme_positive_drift_short", gotSec: 15.0, expectedSec: 3.0, wantReject: true},
		{name: "extreme_positive_drift_long", gotSec: 120.0, expectedSec: 100.0, wantReject: true},

		// Missing expected duration skips check.
		{name: "no_expected_duration", gotSec: 42.0, expectedSec: 0, wantReject: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			msg := singleMP4DurationMismatch(tc.gotSec, tc.expectedSec)
			if tc.wantReject && msg == "" {
				t.Fatalf("singleMP4DurationMismatch(%.2f, %.2f) = empty, want rejection", tc.gotSec, tc.expectedSec)
			}
			if !tc.wantReject && msg != "" {
				t.Fatalf("singleMP4DurationMismatch(%.2f, %.2f) = %q, want accept", tc.gotSec, tc.expectedSec, msg)
			}
		})
	}
}
