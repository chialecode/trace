package download

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"

	"trace.invalid/trace/internal/site"
)

// muxSourceTrackToleranceSec is the tight allowed drift between a muxed MP4
// presentation and the source playback timeline. Decode ticks and sample
// counts are checked separately before the final edit-list rewrite.
const muxSourceTrackToleranceSec = 0.5

// MP4ValidationError indicates a structural, layout, track, or duration
// validation failure on a DASH source stream or muxed/defragmented MP4.
// It unwraps to a *site.Error with Kind == site.ErrKindSchemaChanged so both
// classifyDownloadError and site.KindOf classify it as schema_changed rather
// than network.
type MP4ValidationError struct {
	// Only populated for a verified pair whose audio outlasts its video.
	videoSec, audioSec float64
	Reason             string
	Err                error
}

func (e *MP4ValidationError) Error() string {
	if e == nil {
		return ""
	}
	if e.Err != nil {
		return fmt.Sprintf("download: %s: %v", e.Reason, e.Err)
	}
	return fmt.Sprintf("download: %s", e.Reason)
}

func (e *MP4ValidationError) Unwrap() []error {
	if e == nil {
		return nil
	}
	se := &site.Error{
		Kind:    site.ErrKindSchemaChanged,
		Message: e.Reason,
	}
	if e.Err != nil {
		return []error{e.Err, se}
	}
	return []error{se}
}

// IsMP4ValidationError reports whether err is an MP4ValidationError.
func IsMP4ValidationError(err error) bool {
	var target *MP4ValidationError
	return errors.As(err, &target)
}

// wrapMP4ValidationErr wraps container decode/defrag failures as
// MP4ValidationError while preserving context cancellation, filesystem
// *os.PathError (classified as storage), EncryptedMediaError, and existing
// MP4ValidationError values.
func wrapMP4ValidationErr(ctx context.Context, reason string, err error) error {
	if err == nil {
		return &MP4ValidationError{Reason: reason}
	}
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	var pathErr *os.PathError
	if errors.As(err, &pathErr) {
		return err
	}
	var encErr *EncryptedMediaError
	if errors.As(err, &encErr) {
		return err
	}
	var mp4Err *MP4ValidationError
	if errors.As(err, &mp4Err) {
		return err
	}
	return &MP4ValidationError{Reason: reason, Err: err}
}

type dashSampleTable struct {
	count     int
	ticks     uint64
	timescale uint32
}

type dashMuxExpectation struct {
	tables          map[string]dashSampleTable
	videoDurSec     float64
	audioDurSec     float64
	hasAudio        bool
	allowShortAudio bool
	keepAudioTail   bool
}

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
	diff := math.Abs(gotSec - expectedSec)
	if diff <= tol {
		return ""
	}
	return fmt.Sprintf("MP4 时长 %.1f 秒与站点给的 %.1f 秒相差 %.1f 秒，超过允许容差 %.1f 秒", gotSec, expectedSec, diff, tol)
}

// singleMP4UpperDurationTolerance allows positive duration drift on complete
// progressive single-file MP4s that already passed Content-Length and MP4 box,
// track, and sample-offset validation. Some sites (notably X) publish
// duration_millis values ~2.7–3.5 s shorter than the delivered container/track
// duration even though the progressive MP4 is intact.
func singleMP4UpperDurationTolerance(expectedSec float64) float64 {
	return math.Max(5, expectedSec*0.10)
}

// SingleMP4Options supplies optional site-manifest metadata used to corroborate
// complete progressive MP4s whose actual duration is shorter than stale site
// metadata. Zero values keep strict EnsureSingleMP4 duration bounds unchanged.
type SingleMP4Options struct {
	ExpectedSize       int64
	ExpectedBitrateBps int64
}

// singleMP4DurationCorroborated reports whether a structurally complete
// progressive MP4 with gotSec < expectedSec is corroborated as the intact full
// media rather than a truncated stream or short trial preview:
//  1. gotSec is not a tiny stub or short preview (>= 10s and >= 50% of expectedSec),
//  2. fileSize exactly equals site-manifest ExpectedSize (> 0),
//  3. ExpectedBitrateBps (> 0) corroborates actual average bitrate
//     (fileSize*8/gotSec within 15% of ExpectedBitrateBps and strictly closer
//     to ExpectedBitrateBps than fileSize*8/expectedSec).
func singleMP4DurationCorroborated(gotSec, expectedSec float64, fileSize uint64, opts SingleMP4Options) bool {
	if expectedSec <= 0 || gotSec <= 0 || gotSec >= expectedSec {
		return false
	}
	if gotSec < 10 || gotSec < expectedSec*0.50 {
		return false
	}
	if opts.ExpectedSize <= 0 || fileSize != uint64(opts.ExpectedSize) {
		return false
	}
	if opts.ExpectedBitrateBps <= 0 {
		return false
	}
	wantBps := float64(opts.ExpectedBitrateBps)
	actualBps := float64(fileSize) * 8.0 / gotSec
	expectedDurBps := float64(fileSize) * 8.0 / expectedSec
	actualRelErr := math.Abs(actualBps-wantBps) / wantBps
	expectedRelErr := math.Abs(expectedDurBps-wantBps) / wantBps
	return actualRelErr <= 0.15 && actualRelErr < expectedRelErr
}

// DurationCorroboratedByManifest exposes the exact size+bitrate corroboration
// check so service recheck callers do not raise false duration-change conflicts
// against locally verified progressive MP4s whose remote site metadata duration
// remains stale.
func DurationCorroboratedByManifest(actualSec, expectedSec float64, fileBytes, expectedSize, expectedBitrateBps int64) bool {
	if fileBytes <= 0 {
		return false
	}
	return singleMP4DurationCorroborated(actualSec, expectedSec, uint64(fileBytes), SingleMP4Options{
		ExpectedSize:       expectedSize,
		ExpectedBitrateBps: expectedBitrateBps,
	})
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
		return fmt.Sprintf("MP4 时长 %.1f 秒与站点给的 %.1f 秒相差 %.1f 秒，超过允许容差 %.1f 秒", gotSec, expectedSec, expectedSec-gotSec, lowerTol)
	}
	upperTol := singleMP4UpperDurationTolerance(expectedSec)
	if gotSec > expectedSec+upperTol {
		return fmt.Sprintf("MP4 时长 %.1f 秒与站点给的 %.1f 秒相差 %.1f 秒，超过允许容差 %.1f 秒", gotSec, expectedSec, gotSec-expectedSec, upperTol)
	}
	return ""
}

// singleMP4DurationMismatchWithOptions applies singleMP4DurationMismatch and,
// only when the file already passed full structural/track-alignment validation,
// permits accepting a shorter actual duration strictly corroborated by exact
// site-manifest byte size and bitrate.
func singleMP4DurationMismatchWithOptions(gotSec, expectedSec float64, fileSize uint64, tracksAligned bool, opts SingleMP4Options) string {
	reason := singleMP4DurationMismatch(gotSec, expectedSec)
	if reason == "" {
		return ""
	}
	if gotSec < expectedSec && tracksAligned && singleMP4DurationCorroborated(gotSec, expectedSec, fileSize, opts) {
		return ""
	}
	return reason
}

// trackLengthsDisagree reports whether the muxed audio and video tracks differ
// by more than durationTolerance of the longer one. A fixed 2 s limit refused
// whole long videos: Bilibili's separately transcoded streams can differ by a
// few seconds (dev 2026-11-23: a 564.0 s video stream with a 569.1 s audio
// stream, 0.9 %, failed on every retry). Short videos keep the 2 s limit.
func trackLengthsDisagree(summary MuxTrackSummary) bool {
	return summary.MaxTrackDiffSec > durationTolerance(summary.DurationSec)
}

func hasTrackHandler(handlers []string, want string) bool {
	for _, h := range handlers {
		if h == want {
			return true
		}
	}
	return false
}

func formatTrackLengthsDisagreeReason(summary MuxTrackSummary, missingAudioDecl bool) string {
	tol := durationTolerance(summary.DurationSec)
	diff := summary.MaxTrackDiffSec
	if summary.VideoDurSec > 0 && summary.AudioDurSec > 0 {
		if diff <= 0 {
			diff = math.Abs(summary.VideoDurSec - summary.AudioDurSec)
		}
		base := fmt.Sprintf("MP4 音视频轨时长不一致：视频 %.1f 秒，音频 %.1f 秒，相差 %.1f 秒，超过允许容差 %.1f 秒",
			summary.VideoDurSec, summary.AudioDurSec, diff, tol)
		if missingAudioDecl {
			return base + "（音频源流缺少可证实完整性的容器时长声明）"
		}
		return base
	}
	return fmt.Sprintf("MP4 轨道时长不一致：相差 %.1f 秒（总时长 %.1f 秒），超过允许容差 %.1f 秒",
		diff, summary.DurationSec, tol)
}

func validateProgressiveOutput(summary MuxTrackSummary, expect *dashMuxExpectation) error {
	if !summary.MoovBeforeMdat {
		return &MP4ValidationError{Reason: "MP4 布局错误：moov 未位于 mdat 之前或仍包含分片结构"}
	}
	if expect != nil {
		if !hasTrackHandler(summary.Handlers, "vide") || summary.VideoDurSec <= 0 {
			return &MP4ValidationError{Reason: "合并后的 MP4 缺少有效视频轨"}
		}
		if expect.hasAudio && (!hasTrackHandler(summary.Handlers, "soun") || summary.AudioDurSec <= 0) {
			return &MP4ValidationError{Reason: "合并后的 MP4 缺少有效音频轨"}
		}
	}
	if summary.DurationSec <= 0 {
		return &MP4ValidationError{Reason: "MP4 总时长为 0"}
	}
	if expect != nil {
		if expect.videoDurSec > 0 {
			if vDiff := math.Abs(summary.VideoDurSec - expect.videoDurSec); vDiff > muxSourceTrackToleranceSec {
				return &MP4ValidationError{
					Reason: fmt.Sprintf("合并后的 MP4 视频轨时长与源流不一致：输出 %.1f 秒，源流 %.1f 秒，相差 %.1f 秒，超过允许容差 %.1f 秒",
						summary.VideoDurSec, expect.videoDurSec, vDiff, muxSourceTrackToleranceSec),
				}
			}
		}
		if expect.hasAudio && expect.audioDurSec > 0 {
			if aDiff := math.Abs(summary.AudioDurSec - expect.audioDurSec); aDiff > muxSourceTrackToleranceSec {
				return &MP4ValidationError{
					Reason: fmt.Sprintf("合并后的 MP4 音频轨时长与源流不一致：输出 %.1f 秒，源流 %.1f 秒，相差 %.1f 秒，超过允许容差 %.1f 秒",
						summary.AudioDurSec, expect.audioDurSec, aDiff, muxSourceTrackToleranceSec),
				}
			}
		}
	}
	if trackLengthsDisagree(summary) {
		allowShort := expect != nil &&
			expect.allowShortAudio &&
			summary.VideoDurSec > 0 &&
			summary.AudioDurSec > 0 &&
			summary.AudioDurSec <= summary.VideoDurSec+durationTolerance(summary.VideoDurSec)
		if !allowShort && !(expect != nil && expect.keepAudioTail && summary.AudioDurSec > summary.VideoDurSec) {
			missingDecl := expect != nil && expect.hasAudio &&
				summary.VideoDurSec > 0 && summary.AudioDurSec > 0 &&
				summary.AudioDurSec < summary.VideoDurSec && !expect.allowShortAudio
			return &MP4ValidationError{Reason: formatTrackLengthsDisagreeReason(summary, missingDecl)}
		}
	}
	return nil
}
