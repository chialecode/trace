package library

import (
	"strings"
	"time"
)

const (
	// DouyinOriginalReasonPreflightNotBetter records that 64 KiB header preflight
	// or post-download inspection proved the original stream is not better than
	// the best transcoded bit_rate[] stream. Permanent: never retried.
	DouyinOriginalReasonPreflightNotBetter = "preflight_not_better"
	// DouyinOriginalReasonHTTP403 records a retryable HTTP 403 / forbidden response
	// on Douyin original URLs (e.g. expired signature or transient CDN block).
	DouyinOriginalReasonHTTP403 = "http_403"
	// DouyinOriginalReasonHTTP404 records a retryable HTTP 404 / 410 / unavailable
	// response on Douyin original URLs (e.g. newly published original not ready).
	DouyinOriginalReasonHTTP404 = "http_404"
	// DouyinOriginalReasonSchema records a retryable non-video / disguised payload
	// response on Douyin original URLs.
	DouyinOriginalReasonSchema = "schema"

	// WeiboCheckedReasonVerifiedCeiling records that a real-decoded Weibo media
	// response proved the remote ceiling is no better than local on-disk media.
	// Permanent: never retried.
	WeiboCheckedReasonVerifiedCeiling = "verified_ceiling"
	// WeiboCheckedReasonFetchFailed records that an attempted Weibo quality
	// upgrade failed to fetch (and fell back to the verified local file).
	// Retryable under backoff and retry cap.
	WeiboCheckedReasonFetchFailed = "fetch_failed"

	// RecheckRetryMaxCount caps automatic retries for retryable Douyin original
	// and Weibo checked failures so items never enter an infinite retry loop.
	RecheckRetryMaxCount = 3
	// RecheckRetryFirstBackoff is the wait after the first retryable failure
	// before automatic retry 1.
	RecheckRetryFirstBackoff = 7 * 24 * time.Hour
	// RecheckRetrySubsequentBackoff is the wait after subsequent retryable
	// failures before automatic retry 2+.
	RecheckRetrySubsequentBackoff = 30 * 24 * time.Hour
)

// IsRetryableDouyinOriginalReason reports whether reason is one of the
// retryable Douyin original failure reasons ("http_403", "http_404", "schema").
func IsRetryableDouyinOriginalReason(reason string) bool {
	switch strings.ToLower(strings.TrimSpace(reason)) {
	case DouyinOriginalReasonHTTP403, DouyinOriginalReasonHTTP404, DouyinOriginalReasonSchema:
		return true
	default:
		return false
	}
}

// DouyinVideoHasCheckedCeiling reports whether info carries any Weibo checked
// anti-loop ceiling metric.
func DouyinVideoHasCheckedCeiling(info *DouyinVideoInfo) bool {
	if info == nil {
		return false
	}
	return (info.CheckedWidth > 0 && info.CheckedHeight > 0) ||
		info.CheckedTier > 0 ||
		info.CheckedFPS > 0 ||
		info.CheckedBitrate > 0 ||
		strings.TrimSpace(info.CheckedDynamicRange) != ""
}

// NotePageHasCheckedCeiling reports whether pg carries a Weibo image checked
// anti-loop dimension ceiling.
func NotePageHasCheckedCeiling(pg NotePageRecord) bool {
	return pg.CheckedWidth > 0 && pg.CheckedHeight > 0
}

func recheckRetryBackoff(retryCount int) time.Duration {
	if retryCount <= 1 {
		return RecheckRetryFirstBackoff
	}
	return RecheckRetrySubsequentBackoff
}

// DouyinOriginalShouldRetry reports whether a Douyin video with
// OriginalState == "unavailable" should retry fetching OriginalURLs at now:
//   - "preflight_not_better": permanent (never retry).
//   - "http_403", "http_404", "schema": retryable under 7d -> 30d backoff,
//     capped at RecheckRetryMaxCount (retryCount >= 3 stops retrying).
//   - "" (legacy unknown reason): release ONCE when retryCount == 0 so the
//     next attempt writes a concrete reason/time/count or upgrades cleanly.
func DouyinOriginalShouldRetry(info *DouyinVideoInfo, now time.Time) bool {
	if info == nil || !strings.EqualFold(strings.TrimSpace(info.OriginalState), "unavailable") {
		return false
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	reason := strings.ToLower(strings.TrimSpace(info.OriginalStateReason))
	switch reason {
	case DouyinOriginalReasonPreflightNotBetter:
		return false
	case "":
		return info.OriginalRetryCount == 0
	case DouyinOriginalReasonHTTP403, DouyinOriginalReasonHTTP404, DouyinOriginalReasonSchema:
		if info.OriginalRetryCount >= RecheckRetryMaxCount {
			return false
		}
		at, err := time.Parse(time.RFC3339, strings.TrimSpace(info.OriginalStateAt))
		if err != nil {
			return true
		}
		return now.UTC().Sub(at.UTC()) >= recheckRetryBackoff(info.OriginalRetryCount)
	default:
		return false
	}
}

// WeiboCheckedShouldRetry reports whether a Weibo checked anti-loop ceiling
// should be released for a retry at now:
//   - "verified_ceiling": permanent (never retry).
//   - "fetch_failed": retryable under 7d -> 30d backoff, capped at
//     RecheckRetryMaxCount (retryCount >= 3 stops retrying).
//   - "" (legacy unknown reason): release ONCE when retryCount == 0 so the
//     next attempt writes a concrete reason/time/count or upgrades cleanly.
func WeiboCheckedShouldRetry(reason, checkedAt string, retryCount int, now time.Time) bool {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	switch strings.ToLower(strings.TrimSpace(reason)) {
	case WeiboCheckedReasonVerifiedCeiling:
		return false
	case "":
		return retryCount == 0
	case WeiboCheckedReasonFetchFailed:
		if retryCount >= RecheckRetryMaxCount {
			return false
		}
		at, err := time.Parse(time.RFC3339, strings.TrimSpace(checkedAt))
		if err != nil {
			return true
		}
		return now.UTC().Sub(at.UTC()) >= recheckRetryBackoff(retryCount)
	default:
		return false
	}
}
