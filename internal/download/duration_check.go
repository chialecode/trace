package download

import (
	"fmt"
	"math"
)

// durationTolerance is how far a saved file's duration may be from the one
// the site states: 2 seconds, or 3% of a longer video. The site's figure is
// the upload's, while its transcoded streams can run a little shorter (dev
// 2026-11-18: a page listed at 129 s whose video and audio streams both ran
// 126.5 s). Previews are refused before downloading, and a stream cut short
// fails the length check, so this only catches output gone wrong.
func durationTolerance(expectedSec float64) float64 {
	return math.Max(2, expectedSec*0.03)
}

// durationMismatch describes how gotSec misses expectedSec, or is empty
// when it is close enough (or nothing is expected).
func durationMismatch(gotSec, expectedSec float64) string {
	if expectedSec <= 0 {
		return ""
	}
	tol := durationTolerance(expectedSec)
	if math.Abs(gotSec-expectedSec) <= tol {
		return ""
	}
	return fmt.Sprintf("MP4 时长 %.1f 秒与站点给的 %.1f 秒相差超过 %.1f 秒", gotSec, expectedSec, tol)
}

// singleMP4UpperDurationTolerance allows positive duration drift on complete
// progressive single-file MP4s that already passed Content-Length and MP4 box,
// track, and sample-offset validation. Some sites (notably X) publish
// duration_millis values ~2.7–3.5 s shorter than the delivered container/track
// duration even though the progressive MP4 is intact.
func singleMP4UpperDurationTolerance(expectedSec float64) float64 {
	return math.Max(5, expectedSec*0.10)
}

// singleMP4DurationMismatch checks a structurally validated progressive MP4's
// effective duration against expectedSec. The lower bound stays strict at
// durationTolerance (max(2 s, 3%)) to reject truncated files and previews,
// while the upper bound allows singleMP4UpperDurationTolerance (max(5 s, 10%))
// so complete files with slightly longer container metadata are not rejected.
func singleMP4DurationMismatch(gotSec, expectedSec float64) string {
	if expectedSec <= 0 {
		return ""
	}
	lowerTol := durationTolerance(expectedSec)
	if gotSec < expectedSec-lowerTol {
		return fmt.Sprintf("MP4 时长 %.1f 秒与站点给的 %.1f 秒相差超过 %.1f 秒", gotSec, expectedSec, lowerTol)
	}
	upperTol := singleMP4UpperDurationTolerance(expectedSec)
	if gotSec > expectedSec+upperTol {
		return fmt.Sprintf("MP4 时长 %.1f 秒与站点给的 %.1f 秒相差超过 %.1f 秒", gotSec, expectedSec, upperTol)
	}
	return ""
}

// trackLengthsDisagree reports whether the muxed audio and video tracks differ
// by more than durationTolerance of the longer one. A fixed 2 s limit refused
// whole long videos: Bilibili's separately transcoded streams can differ by a
// few seconds (dev 2026-11-23: a 564.0 s video stream with a 569.1 s audio
// stream, 0.9 %, failed on every retry). Short videos keep the 2 s limit.
func trackLengthsDisagree(summary MuxTrackSummary) bool {
	return summary.MaxTrackDiffSec > durationTolerance(summary.DurationSec)
}
