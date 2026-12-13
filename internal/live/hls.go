package live

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Eyevinn/mp4ff/mp4"
	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/site"
)

// hlsSequenceGapSlackSec is how much a sequence gap may exceed the time since
// the previous segment and still count as lost segments (EXTINF rounding and
// playlist windows), rather than as a restarted stream's new numbering.
const (
	hlsSequenceGapSlackSec        = 30.0
	maxSteadyInvalidPlaylistPolls = 3
	maxPreVideoAudioFragments     = 3
	maxPreVideoAudioBytes         = 1 << 20 // 1 MiB
)

type pendingHLSFragment struct {
	seg        m3u8Segment
	data       []byte
	fetchStart time.Time
	fetchEnd   time.Time
}

// transientHLSSchemaError wraps a schema_changed SiteError triggered by a
// malformed M3U8 playlist or truncated fMP4 media fragment so runSessionLoop
// can attempt a bounded stream reconnect when media has already been recorded.
type transientHLSSchemaError struct {
	err *site.Error
}

func (e *transientHLSSchemaError) Error() string { return e.err.Error() }
func (e *transientHLSSchemaError) Unwrap() error { return e.err }

// hlsSeqIdentities remembers the URI path of segments accepted in the current
// part. A playlist whose newest sequence is behind the watermark is either a
// lagging replica behind the same node, which lists segments already recorded,
// or a genuine sequence reset, which reuses those numbers for other segments.
// Paths are compared without host and query because replicas may be served
// through a different redirect host with a different signature.
type hlsSeqIdentities struct {
	paths map[int64]string
	order []int64
}

const maxHLSSeqIdentities = 64

type hlsStaleVerdict string

const (
	hlsStaleUnverified hlsStaleVerdict = "unverified"
	hlsStaleReplica    hlsStaleVerdict = "replica"
	hlsStaleReset      hlsStaleVerdict = "reset"
)

func (h *hlsSeqIdentities) remember(seq int64, uri string) {
	if h.paths == nil {
		h.paths = make(map[int64]string, maxHLSSeqIdentities)
	}
	if _, ok := h.paths[seq]; !ok {
		h.order = append(h.order, seq)
		if len(h.order) > maxHLSSeqIdentities {
			delete(h.paths, h.order[0])
			h.order = h.order[1:]
		}
	}
	h.paths[seq] = hlsSegmentPath(uri)
}

func (h *hlsSeqIdentities) classifyStale(segments []m3u8Segment, initURI string) hlsStaleVerdict {
	verdict := hlsStaleUnverified
	for _, s := range segments {
		path, ok := h.paths[s.seq]
		if !ok {
			continue
		}
		if path != hlsSegmentPath(s.uri) || (initURI != "" && hlsSegmentPath(s.mapURI) != hlsSegmentPath(initURI)) {
			return hlsStaleReset
		}
		verdict = hlsStaleReplica
	}
	return verdict
}

func hlsSegmentPath(raw string) string {
	if u, err := url.Parse(raw); err == nil {
		return u.Path
	}
	return raw
}

func isTransientHLSSchemaError(err error) bool {
	var te *transientHLSSchemaError
	return errors.As(err, &te)
}

func (m *Manager) hlsTimeouts() (playlistTimeout, segTimeout, idleTimeout, cpInterval time.Duration) {
	m.mu.Lock()
	playlistTimeout = m.hlsPlaylistTimeout
	segTimeout = m.hlsSegmentTimeout
	idleTimeout = m.hlsIdleTimeout
	cpInterval = m.checkpointInterval
	m.mu.Unlock()
	if playlistTimeout <= 0 {
		playlistTimeout = defaultHLSPlaylistTimeout
	}
	if segTimeout <= 0 {
		segTimeout = defaultHLSSegmentTimeout
	}
	if idleTimeout <= 0 {
		idleTimeout = defaultHLSIdleTimeout
	}
	if cpInterval <= 0 {
		cpInterval = defaultCheckpointInterval
	}
	return playlistTimeout, segTimeout, idleTimeout, cpInterval
}

func (m *Manager) stagedCheckpointIntervals() (syncInterval, manifestInterval, busyManifestInterval time.Duration) {
	m.mu.Lock()
	syncInterval = m.checkpointInterval
	manifestInterval = m.stagedCheckpointInterval
	busyManifestInterval = m.stagedBusyCheckpointInterval
	m.mu.Unlock()
	if syncInterval <= 0 {
		syncInterval = defaultCheckpointInterval
	}
	if manifestInterval <= 0 {
		manifestInterval = defaultStagedCheckpointInterval
	}
	if busyManifestInterval <= 0 {
		busyManifestInterval = defaultStagedBusyCheckpointInterval
	}
	if manifestInterval < syncInterval {
		manifestInterval = syncInterval
	}
	if busyManifestInterval < manifestInterval {
		busyManifestInterval = manifestInterval
	}
	return syncInterval, manifestInterval, busyManifestInterval
}

func (m *Manager) hlsProbeTimeoutForCandidate(playlistTimeout time.Duration, hasBackup bool) time.Duration {
	if !hasBackup {
		return playlistTimeout
	}
	m.mu.Lock()
	probeTimeout := m.hlsProbeTimeout
	m.mu.Unlock()
	if probeTimeout <= 0 {
		probeTimeout = defaultHLSProbeTimeout
	}
	if playlistTimeout > 0 && playlistTimeout < probeTimeout {
		return playlistTimeout
	}
	return probeTimeout
}

func (m *Manager) hlsPipelineConfig() (queueMaxBytes int64, maxInFlight int, syncFn func(PartTarget) error) {
	m.mu.Lock()
	queueMaxBytes = m.hlsWriteQueueMaxBytes
	maxInFlight = m.hlsMaxInFlight
	syncFn = m.hlsSyncFunc
	m.mu.Unlock()
	if queueMaxBytes <= 0 {
		queueMaxBytes = defaultHLSWriteQueueMaxBytes
	}
	if maxInFlight <= 0 {
		maxInFlight = defaultHLSMaxInFlightSegs
	}
	return queueMaxBytes, maxInFlight, syncFn
}

func httpStatusCodeOf(err error) int {
	var se *site.Error
	if errors.As(err, &se) {
		return se.HTTPStatus
	}
	return 0
}

func hlsPollTargetDuration(playlistTargetDuration, observedExtinf float64) time.Duration {
	td := playlistTargetDuration
	if td <= 0 {
		td = 1.0
	}
	if observedExtinf > 0 && observedExtinf < td {
		td = observedExtinf
	}
	target := time.Duration(td * 0.5 * float64(time.Second))
	if target < 500*time.Millisecond {
		target = 500 * time.Millisecond
	}
	if target > 2*time.Second {
		target = 2 * time.Second
	}
	return target
}

func isTransientHLSSegmentNetErr(err error) bool {
	if err == nil || liveStopReason(err) != "" {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var se *site.Error
	if !errors.As(err, &se) {
		return false
	}
	if strings.Contains(se.Message, "无数据返回") {
		return false
	}
	return se.Kind == site.ErrKindNetwork && se.HTTPStatus == 0
}

func isGlobalLiveStopErr(err error) bool {
	switch liveStopReason(err) {
	case site.ErrKindRiskControl, site.ErrKindRateLimited, site.ErrKindAuthRequired, site.ErrKindQuota, site.ErrKindBackoff, site.ErrKindStorage:
		return true
	default:
		return false
	}
}

func (m *Manager) fetchLiveBytes(ctx context.Context, targetURL string, allowScheduled bool) ([]byte, error) {
	_, segTimeout, idleTimeout, _ := m.hlsTimeouts()
	data, _, err := m.fetchLiveLimitedBytesWithTimeout(ctx, targetURL, 32*1024*1024, segTimeout, idleTimeout, allowScheduled)
	return data, err
}

func (m *Manager) fetchLiveLimitedBytes(ctx context.Context, targetURL string, maxBytes int64) ([]byte, error) {
	data, _, err := m.fetchLivePlaylistBytes(ctx, targetURL, maxBytes, false)
	return data, err
}

func (m *Manager) fetchLivePlaylistBytes(ctx context.Context, targetURL string, maxBytes int64, allowScheduled bool) ([]byte, string, error) {
	playlistTimeout, _, _, _ := m.hlsTimeouts()
	return m.fetchLivePlaylistBytesWithTimeout(ctx, targetURL, maxBytes, playlistTimeout, allowScheduled)
}

func (m *Manager) fetchLivePlaylistBytesWithTimeout(ctx context.Context, targetURL string, maxBytes int64, playlistTimeout time.Duration, allowScheduled bool) ([]byte, string, error) {
	_, _, idleTimeout, _ := m.hlsTimeouts()
	return m.fetchLiveLimitedBytesWithTimeout(ctx, targetURL, maxBytes, playlistTimeout, idleTimeout, allowScheduled)
}

func (m *Manager) fetchLiveLimitedBytesWithTimeout(
	ctx context.Context,
	targetURL string,
	maxBytes int64,
	totalTimeout time.Duration,
	idleTimeout time.Duration,
	allowScheduled bool,
) ([]byte, string, error) {
	if m.client == nil {
		return nil, targetURL, m.requireBiliAuth("live:media")
	}
	if err := m.client.ValidateLiveMediaURL(targetURL, allowScheduled); err != nil {
		return nil, targetURL, wrapLiveEdgeBlockedError(err)
	}
	reqCtx := ctx
	var cancel context.CancelFunc
	if totalTimeout > 0 {
		reqCtx, cancel = context.WithTimeout(ctx, totalTimeout)
		defer cancel()
	}
	mediaClient, _ := m.client.LiveMediaHTTPClient()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, targetURL, nil)
	if err != nil {
		return nil, targetURL, &site.Error{
			Site:    site.Bilibili,
			Kind:    site.ErrKindNetwork,
			Message: "创建直播流请求失败",
			Err:     site.UnwrapURLError(err),
		}
	}
	site.BilibiliLiveTransport(m.client.AllowLocalhost()).ApplyHeaders(req)

	resp, err := mediaClient.Do(req)
	if err != nil {
		var se *site.Error
		if errors.As(err, &se) {
			return nil, targetURL, wrapLiveEdgeBlockedError(se)
		}
		return nil, targetURL, &site.Error{
			Site:    site.Bilibili,
			Kind:    site.ErrKindNetwork,
			Message: "请求直播流节点失败",
			Err:     site.UnwrapURLError(err),
		}
	}
	defer resp.Body.Close()
	finalURL := targetURL
	if resp.Request != nil && resp.Request.URL != nil {
		finalURL = resp.Request.URL.String()
	}
	if resp.StatusCode != http.StatusOK {
		// Drain short error bodies so HTTP/1.1 keep-alive connections remain reusable.
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	}
	if resp.StatusCode == http.StatusPreconditionFailed {
		return nil, finalURL, &site.Error{
			Site:       site.Bilibili,
			Kind:       site.ErrKindRiskControl,
			HTTPStatus: resp.StatusCode,
			Message:    "直播请求触发风控，已停止录制",
		}
	}
	if resp.StatusCode != http.StatusOK {
		kind := site.ErrKindNetwork
		if resp.StatusCode == http.StatusTooManyRequests {
			kind = site.ErrKindRateLimited
		}
		if resp.StatusCode == http.StatusUnauthorized {
			kind = site.ErrKindAuthRequired
		}
		return nil, finalURL, &site.Error{
			Site:       site.Bilibili,
			Kind:       kind,
			HTTPStatus: resp.StatusCode,
			Message:    "直播节点请求失败",
		}
	}
	reader := m.client.WrapMediaReader(resp.Body)
	if idleTimeout > 0 {
		timeoutSec := max(1, int(idleTimeout.Seconds()))
		reader = site.WrapIdleReadCloser(reader, idleTimeout, func() error {
			return &site.Error{
				Site:    site.Bilibili,
				Kind:    site.ErrKindNetwork,
				Message: fmt.Sprintf("直播分片超过 %d 秒无数据返回", timeoutSec),
			}
		})
	}
	defer reader.Close()
	data, err := io.ReadAll(io.LimitReader(reader, maxBytes+1))
	if err != nil {
		var se *site.Error
		if errors.As(err, &se) {
			return nil, finalURL, se
		}
		return nil, finalURL, &site.Error{
			Site:    site.Bilibili,
			Kind:    site.ErrKindNetwork,
			Message: "读取直播流数据失败",
			Err:     site.UnwrapURLError(err),
		}
	}
	if int64(len(data)) > maxBytes {
		return nil, finalURL, &site.Error{
			Site:    site.Bilibili,
			Kind:    site.ErrKindSchemaChanged,
			Message: "直播响应超过大小上限",
		}
	}
	return data, finalURL, nil
}

func (m *Manager) recordHLSSegment(ctx context.Context, sess *recordSession, urls []string, partPath string, isFMP4 bool) (written int64, result error) {
	return m.recordHLSSegmentWithCallback(ctx, sess, urls, partPath, isFMP4, nil)
}

func (m *Manager) recordHLSSegmentWithCallback(ctx context.Context, sess *recordSession, urls []string, partPath string, isFMP4 bool, beforeCreatePart func() error) (written int64, result error) {
	if len(urls) == 0 || !isFMP4 {
		return 0, &site.Error{Site: site.Bilibili, Kind: site.ErrKindUnavailable, Message: "没有可录制的 HLS fMP4 流"}
	}

	partBase := filepath.Base(partPath)
	queueMaxBytes, maxInFlight, syncFn := m.hlsPipelineConfig()
	diskCheckInterval := m.diskCheckIntervalDur()
	partIsStaged := m.isTrackedStagedPart(partPath)
	var writer *hlsPartWriter
	ensureWriter := func() error {
		if writer != nil {
			return nil
		}
		if beforeCreatePart != nil {
			if err := beforeCreatePart(); err != nil {
				return err
			}
		}
		if err := os.MkdirAll(filepath.Dir(partPath), 0o700); err != nil {
			return err
		}
		f, err := os.OpenFile(partPath, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
		if err != nil {
			return err
		}
		cpInterval, stagedCPInterval, stagedBusyCPInterval := m.stagedCheckpointIntervals()
		writer = newHLSPartWriter(m, sess, f, partBase, site.Bilibili, partIsStaged, cpInterval, stagedCPInterval, stagedBusyCPInterval, diskCheckInterval, queueMaxBytes, syncFn)
		return nil
	}
	var pipe *hlsSegPipeline

	finishPartIO := func(abortPipe bool) (int64, error) {
		var pipeErr error
		if pipe != nil {
			pipeErr = pipe.CloseAndWait(abortPipe)
		}
		var (
			wBytes int64
			wErr   error
		)
		if writer != nil {
			wBytes, wErr = writer.CloseAndWait()
		}
		return wBytes, prioritizePartWriteErr(pipeErr, wErr)
	}

	defer func() {
		wBytes, ioErr := finishPartIO(true)
		if wBytes > written {
			written = wBytes
		}
		if result == nil && ioErr != nil {
			result = ioErr
		}
	}()

	urlIdx := 0
	playlistURL, initURI := urls[0], ""
	lastEffectivePlaylistURL := ""
	m.setSessionPartSourceURL(sess, playlistURL)
	followedVariant := false
	var initBytes []byte
	var initTrackHandlers map[uint32]string
	var pendingPreVideo []pendingHLSFragment
	var pendingPreVideoBytes int64
	bufferedPreVideoSeq := int64(-1)
	firstSegValidated := false
	var lastNewMu sync.Mutex
	lastNew := m.now()
	touchLastNew := func(t time.Time) {
		lastNewMu.Lock()
		if t.After(lastNew) {
			lastNew = t
		}
		lastNewMu.Unlock()
	}
	resetLastNew := func(t time.Time) {
		lastNewMu.Lock()
		lastNew = t
		lastNewMu.Unlock()
	}
	getLastNew := func() time.Time {
		lastNewMu.Lock()
		t := lastNew
		lastNewMu.Unlock()
		return t
	}
	staleLowerSeqPolls := 0
	var seqIdentities hlsSeqIdentities
	consecutiveSeg404 := 0
	skipped404Seq := int64(-1)
	skippedZeroSeq := int64(-1)
	consecutiveInvalidPolls := 0
	lastTargetDuration := 1.0

	m.mu.Lock()
	polledSeq, polledHasSeq, lastSeqAt := sess.lastSequence, sess.hasSequence, sess.lastSequenceAt
	m.mu.Unlock()

	noteCandidateFailed := func(failedURL string) {
		if ctx.Err() != nil {
			return
		}
		m.noteSessionFailedHost(sess, failedURL)
		if failedURL != urls[urlIdx] {
			m.noteSessionFailedHost(sess, urls[urlIdx])
		}
		if lastEffectivePlaylistURL != "" && lastEffectivePlaylistURL != failedURL && lastEffectivePlaylistURL != urls[urlIdx] {
			m.noteSessionFailedHost(sess, lastEffectivePlaylistURL)
		}
	}

	tryNextCandidate := func(failedURL, reason string) bool {
		if firstSegValidated || urlIdx+1 >= len(urls) {
			return false
		}
		noteCandidateFailed(failedURL)
		prevHost := liveLogHost(urls[urlIdx])
		urlIdx++
		playlistURL = urls[urlIdx]
		lastEffectivePlaylistURL = ""
		m.setSessionPartSourceURL(sess, playlistURL)
		followedVariant = false
		initURI = ""
		initBytes = nil
		initTrackHandlers = nil
		pendingPreVideo = nil
		pendingPreVideoBytes = 0
		bufferedPreVideoSeq = -1
		resetLastNew(m.now())
		consecutiveSeg404 = 0
		skipped404Seq = -1
		skippedZeroSeq = -1
		staleLowerSeqPolls = 0
		consecutiveInvalidPolls = 0
		m.logEvent("WARN", "live hls host_fallback: site=%s room=%s part=%s reason=%s from_host=%s to_host=%s",
			liveLogSite(sess), liveLogRoom(sess), partBase, reason, prevHost, liveLogHost(playlistURL))
		return true
	}

	isExpiredHealthyHost := func(err error) bool {
		if httpStatusCodeOf(err) != http.StatusForbidden {
			return false
		}
		if firstSegValidated {
			return true
		}
		m.mu.Lock()
		served := sess.wroteMedia || sess.selectionWroteMedia
		m.mu.Unlock()
		return served
	}

	fetchSegmentWithRetry := func(fetchCtx context.Context, seg m3u8Segment) ([]byte, time.Time, time.Time, error) {
		fetchStart := m.now()
		fragment, err := m.fetchLiveBytes(fetchCtx, seg.uri, true)
		if err != nil && fetchCtx.Err() == nil && isTransientHLSSegmentNetErr(err) {
			retryTimer := time.NewTimer(200 * time.Millisecond)
			select {
			case <-fetchCtx.Done():
				retryTimer.Stop()
				return nil, fetchStart, m.now(), fetchCtx.Err()
			case <-retryTimer.C:
			}
			fetchStart = m.now()
			fragment, err = m.fetchLiveBytes(fetchCtx, seg.uri, true)
		}
		return fragment, fetchStart, m.now(), err
	}

	recordValidatedSegment := func(
		segment m3u8Segment,
		targetDuration float64,
		fragment []byte,
		fetchStart time.Time,
		fetchEnd time.Time,
		prevSeq int64,
		prevHasSeq bool,
		prevSeqAt time.Time,
	) bool {
		incidentRecorded := false
		if !segment.discontinuity && prevHasSeq && segment.seq > prevSeq+1 {
			dropped := int(segment.seq - prevSeq - 1)
			var segDur float64
			m.mu.Lock()
			if sess.extinfSamples > 0 && sess.avgExtinfSec > 0 {
				segDur = sess.avgExtinfSec
			}
			m.mu.Unlock()
			if segDur <= 0 && segment.duration > 0 {
				segDur = segment.duration
			}
			if segDur <= 0 && targetDuration > 0 {
				segDur = targetDuration
			}
			if segDur <= 0 {
				segDur = 1.0
			}
			// A gap longer than the wall-clock time since the previous segment
			// cannot be lost media: the restarted stream numbers its segments
			// from a new base (seen jumping by 100 million after a reconnect).
			// Never bypass this guard when lastSequenceAt is unset; fall back to
			// persisted session anchors and treat unanchored jumps as rebases.
			refTime := prevSeqAt
			if refTime.IsZero() {
				m.mu.Lock()
				if sess.itemMeta.Live != nil {
					if ts, parseErr := time.Parse(time.RFC3339Nano, sess.itemMeta.Live.LastSequenceAt); parseErr == nil && !ts.IsZero() {
						refTime = ts
					} else if ts, parseErr := time.Parse(time.RFC3339, sess.itemMeta.Live.EndedAt); parseErr == nil && !ts.IsZero() {
						refTime = ts
					} else if ts, parseErr := time.Parse(time.RFC3339, sess.itemMeta.Live.StartedAt); parseErr == nil && !ts.IsZero() {
						refTime = ts
					} else if sess.itemMeta.Live.LiveSince > 0 {
						refTime = time.Unix(sess.itemMeta.Live.LiveSince, 0)
					}
				}
				if refTime.IsZero() {
					refTime = sess.startedAt
				}
				m.mu.Unlock()
			}
			lostSec := float64(dropped) * segDur
			if !refTime.IsZero() {
				elapsedSec := fetchEnd.Sub(refTime).Seconds()
				if elapsedSec < 0 {
					elapsedSec = 0
				}
				if lostSec <= elapsedSec+hlsSequenceGapSlackSec {
					atStr := fetchEnd.UTC().Format(time.RFC3339)
					m.recordSessionIncident(sess, library.LiveIncident{
						Kind:         library.LiveIncidentLostSegments,
						At:           atStr,
						EndedAt:      atStr,
						DurationSec:  lostSec,
						LostSegments: dropped,
						Count:        1,
						Part:         partBase,
						Reason:       fmt.Sprintf("HLS 媒体分片序号跳号，丢失 %d 段", dropped),
					}, true)
					incidentRecorded = true
					m.logEvent("WARN", "live hls lost_segments: site=%s room=%s part=%s dropped=%d from_seq=%d to_seq=%d est_sec=%.1f elapsed_sec=%.1f host=%s",
						liveLogSite(sess), liveLogRoom(sess), partBase, dropped, prevSeq, segment.seq, roundDurationSec(lostSec), roundDurationSec(elapsedSec), liveLogHost(segment.uri))
				}
			}
		}
		if !segment.zeroDuration {
			m.mu.Lock()
			beforeInc := len(sess.incidents)
			beforeSlow := sess.slow.activeIdx >= 0
			m.mu.Unlock()
			m.observeTransferSpeed(sess, fetchStart, fetchEnd, int64(len(fragment)), segment.duration, partBase)
			m.mu.Lock()
			if len(sess.incidents) != beforeInc || (sess.slow.activeIdx >= 0) != beforeSlow {
				incidentRecorded = true
			}
			m.mu.Unlock()
		}

		if segment.duration > 0 {
			m.mu.Lock()
			if sess.extinfSamples == 0 || sess.avgExtinfSec <= 0 {
				sess.avgExtinfSec = segment.duration
				sess.extinfSamples = 1
			} else {
				const maxExtinfWindow = 20
				n := sess.extinfSamples
				if n >= maxExtinfWindow {
					n = maxExtinfWindow - 1
				}
				sess.avgExtinfSec = (sess.avgExtinfSec*float64(n) + segment.duration) / float64(n+1)
				if sess.extinfSamples < maxExtinfWindow {
					sess.extinfSamples++
				}
			}
			m.mu.Unlock()
		}
		return incidentRecorded
	}

	startSteadyPipeline := func(startSeq int64, startSeqAt time.Time, activeCandidateURL string) {
		consumedSeq := startSeq
		consumedHasSeq := true
		consumedSeqAt := startSeqAt
		pipeConsec404 := 0
		pipe = newHLSSegPipeline(ctx, maxInFlight, writer.ErrCh(), writer.Err, fetchSegmentWithRetry, func(pipeCtx context.Context, notifyPoll func(), job *hlsFetchJob) error {
			if job.err != nil {
				status := httpStatusCodeOf(job.err)
				if job.seg.zeroDuration && (status == http.StatusNotFound || status == http.StatusGone) {
					m.logEvent("WARN", "live hls zero_duration_skip: site=%s room=%s part=%s seq=%d reason=http_%d host=%s",
						liveLogSite(sess), liveLogRoom(sess), partBase, job.seg.seq, status, liveLogHost(job.seg.uri))
					if consumedHasSeq && job.seg.seq == consumedSeq+1 {
						consumedSeq = job.seg.seq
					}
					notifyPoll()
					return nil
				}
				if status == http.StatusNotFound || status == http.StatusGone {
					pipeConsec404++
					if pipeConsec404 < 3 {
						m.logEvent("WARN", "live hls segment_skip: site=%s room=%s part=%s seq=%d status=%d host=%s",
							liveLogSite(sess), liveLogRoom(sess), partBase, job.seg.seq, status, liveLogHost(job.seg.uri))
						notifyPoll()
						return nil
					}
				}
				expiredHealthy := httpStatusCodeOf(job.err) == http.StatusForbidden
				if !expiredHealthy && !isGlobalLiveStopErr(job.err) && ctx.Err() == nil {
					m.noteSessionFailedHost(sess, job.seg.uri)
					if job.seg.uri != activeCandidateURL {
						m.noteSessionFailedHost(sess, activeCandidateURL)
					}
					m.mu.Lock()
					partSourceURL := sess.lastPartSourceURL
					m.mu.Unlock()
					if partSourceURL != "" && partSourceURL != job.seg.uri && partSourceURL != activeCandidateURL {
						m.noteSessionFailedHost(sess, partSourceURL)
					}
				}
				return job.err
			}
			pipeConsec404 = 0
			if !validLiveFragment(job.fragment) {
				if job.seg.zeroDuration {
					m.logEvent("WARN", "live hls zero_duration_skip: site=%s room=%s part=%s seq=%d reason=empty_fragment bytes=%d host=%s",
						liveLogSite(sess), liveLogRoom(sess), partBase, job.seg.seq, len(job.fragment), liveLogHost(job.seg.uri))
					if consumedHasSeq && job.seg.seq == consumedSeq+1 {
						consumedSeq = job.seg.seq
					}
					notifyPoll()
					return nil
				}
				if ctx.Err() == nil {
					m.noteSessionFailedHost(sess, job.seg.uri)
					if job.seg.uri != activeCandidateURL {
						m.noteSessionFailedHost(sess, activeCandidateURL)
					}
				}
				return &transientHLSSchemaError{
					err: &site.Error{Site: site.Bilibili, Kind: site.ErrKindSchemaChanged, Message: "直播媒体分片不完整"},
				}
			}
			if consumedHasSeq && job.seg.seq-consumedSeq > 4 {
				m.logEvent("INFO", "live hls rollover: site=%s room=%s part=%s reason=seq_gap from_seq=%d to_seq=%d",
					liveLogSite(sess), liveLogRoom(sess), partBase, consumedSeq, job.seg.seq)
				return errSegmentRollover
			}
			incidentRecorded := recordValidatedSegment(job.seg, job.targetDuration, job.fragment, job.fetchStart, job.fetchEnd, consumedSeq, consumedHasSeq, consumedSeqAt)
			touchLastNew(job.fetchEnd)
			seqAt := job.fetchEnd
			if !consumedSeqAt.IsZero() && consumedSeqAt.After(seqAt) {
				seqAt = consumedSeqAt
			}
			consumedSeq, consumedHasSeq, consumedSeqAt = job.seg.seq, true, seqAt
			return writer.Enqueue(pipeCtx, hlsWriteItem{
				fragment:        job.fragment,
				seq:             job.seg.seq,
				hasSeq:          true,
				seqAt:           seqAt,
				segDur:          job.seg.duration,
				forceCheckpoint: incidentRecorded,
			})
		})
	}

	sleepBeforeNextPoll := func(pollCtx context.Context, pollWallStart time.Time, pollWait time.Duration, targetDuration, obsDur float64, newCount int) {
		var sleepDur time.Duration
		if pollWait > 0 {
			sleepDur = pollWait
		} else {
			target := hlsPollTargetDuration(targetDuration, obsDur)
			sleepDur = target - time.Since(pollWallStart)
			if sleepDur <= 0 {
				if newCount > 0 {
					return
				}
				sleepDur = 50 * time.Millisecond
			}
		}
		timer := time.NewTimer(sleepDur)
		var wakeCh <-chan struct{}
		if pipe != nil {
			wakeCh = pipe.wakePoll
		}
		var writerErrCh <-chan struct{}
		if writer != nil {
			writerErrCh = writer.ErrCh()
		}
		select {
		case <-pollCtx.Done():
			timer.Stop()
		case <-writerErrCh:
			timer.Stop()
		case <-wakeCh:
			timer.Stop()
		case <-timer.C:
		}
	}

	for ctx.Err() == nil {
		if writer != nil {
			if wErr := writer.Err(); wErr != nil {
				return finishPartIO(true)
			}
		}
		if pipe != nil {
			if pErr := pipe.Err(); pErr != nil {
				return finishPartIO(true)
			}
		}
		if firstSegValidated && writer != nil && writer.RolloverRequested() {
			m.logEvent("INFO", "live hls rollover: site=%s room=%s part=%s reason=staging_low_space from_seq=%d",
				liveLogSite(sess), liveLogRoom(sess), partBase, polledSeq)
			wBytes, ioErr := finishPartIO(false)
			if ioErr != nil && !errors.Is(ioErr, errSegmentRollover) {
				return wBytes, ioErr
			}
			return wBytes, newSegmentRolloverError("staging_low_space")
		}

		pollWallStart := time.Now()
		skipPollSleep := false

		playlistTimeout, _, _, _ := m.hlsTimeouts()
		reqTimeout := m.hlsProbeTimeoutForCandidate(playlistTimeout, !firstSegValidated && urlIdx+1 < len(urls))
		pollCtx := ctx
		if pipe != nil {
			pollCtx = pipe.ctx
		}
		raw, effectivePlaylistURL, err := m.fetchLivePlaylistBytesWithTimeout(pollCtx, playlistURL, maxM3U8PlaylistBytes, reqTimeout, followedVariant)
		if err != nil {
			if ctx.Err() == nil {
				if pipe != nil {
					if pErr := pipe.Err(); pErr != nil {
						return finishPartIO(true)
					}
				}
				if writer != nil {
					if wErr := writer.Err(); wErr != nil {
						return finishPartIO(true)
					}
				}
			}
			expiredHealthy := isExpiredHealthyHost(err)
			if !expiredHealthy && !isGlobalLiveStopErr(err) && tryNextCandidate(playlistURL, "playlist_fetch") {
				continue
			}
			if !expiredHealthy && !isGlobalLiveStopErr(err) {
				noteCandidateFailed(playlistURL)
			}
			wBytes, _ := finishPartIO(true)
			return wBytes, err
		}
		lastEffectivePlaylistURL = effectivePlaylistURL
		m.setSessionPartSourceURL(sess, effectivePlaylistURL)
		playlist := parseM3U8PlaylistDetails(string(raw), effectivePlaylistURL)
		if len(playlist.variants) > 0 && len(playlist.segments) == 0 && playlist.valid {
			// Some nodes answer with a multivariant playlist. Follow it once; a
			// second level of indirection is treated as a schema change.
			variant, ok := playlist.bestVariantInfo()
			if followedVariant || !ok {
				if tryNextCandidate(playlistURL, "nested_multivariant") {
					continue
				}
				noteCandidateFailed(playlistURL)
				wBytes, _ := finishPartIO(true)
				return wBytes, &site.Error{Site: site.Bilibili, Kind: site.ErrKindSchemaChanged, Message: "直播播放列表结构不完整（多级索引）"}
			}
			if m.client == nil {
				wBytes, _ := finishPartIO(true)
				return wBytes, m.requireBiliAuth("live:media")
			}
			if err := m.client.ValidateLiveMediaURL(variant.uri, true); err != nil {
				if tryNextCandidate(playlistURL, "blocked_variant") {
					continue
				}
				noteCandidateFailed(playlistURL)
				wBytes, _ := finishPartIO(true)
				if site.IsKind(err, site.ErrKindBlocked) {
					return wBytes, wrapLiveEdgeBlockedError(err)
				}
				return wBytes, &site.Error{Site: site.Bilibili, Kind: site.ErrKindSchemaChanged, Message: "直播播放列表指向不受支持的节点"}
			}
			if variant.bandwidth > 0 {
				m.setSessionNominalBitrateBps(sess, variant.bandwidth)
			}
			playlistURL, followedVariant = variant.uri, true
			m.setSessionPartSourceURL(sess, playlistURL)
			continue
		}
		if playlist.encrypted {
			wBytes, _ := finishPartIO(true)
			return wBytes, &site.Error{Site: site.Bilibili, Kind: site.ErrKindBlocked, Message: "不支持加密的直播分片"}
		}
		if !playlist.valid {
			if firstSegValidated {
				consecutiveInvalidPolls++
				now := m.now()
				m.mu.Lock()
				noSegTimeout := m.noSegmentTimeout
				pollWait := m.hlsPollInterval
				avgExtinf := sess.avgExtinfSec
				m.mu.Unlock()
				timedOut := noSegTimeout > 0 && now.Sub(getLastNew()) >= noSegTimeout
				if consecutiveInvalidPolls <= maxSteadyInvalidPlaylistPolls && !timedOut {
					if consecutiveInvalidPolls == 1 {
						m.logEvent("WARN", "live hls invalid_playlist_ignored: site=%s room=%s part=%s reason=%s count=%d host=%s",
							liveLogSite(sess), liveLogRoom(sess), partBase, playlist.invalidReason, consecutiveInvalidPolls, liveLogHost(effectivePlaylistURL))
					}
					sleepBeforeNextPoll(pollCtx, pollWallStart, pollWait, lastTargetDuration, avgExtinf, 0)
					continue
				}
			}
			if tryNextCandidate(playlistURL, "invalid_playlist") {
				continue
			}
			noteCandidateFailed(playlistURL)
			wBytes, _ := finishPartIO(true)
			return wBytes, &transientHLSSchemaError{
				err: &site.Error{Site: site.Bilibili, Kind: site.ErrKindSchemaChanged, Message: "直播播放列表结构不完整：" + playlist.invalidReason},
			}
		}
		consecutiveInvalidPolls = 0
		if playlist.targetDuration > 0 {
			lastTargetDuration = playlist.targetDuration
		}
		m.markSessionReconnected(sess, m.now(), false, partBase)

		if polledHasSeq && len(playlist.segments) > 0 {
			newestSeq := playlist.segments[len(playlist.segments)-1].seq
			if newestSeq < polledSeq {
				staleLowerSeqPolls++
				verdict := seqIdentities.classifyStale(playlist.segments, initURI)
				// A lagging replica catches up on its own (the no-new-segment timeout
				// still applies); only an unverifiable small lag falls back to counting polls.
				genuineReset := polledSeq-newestSeq > 10 || verdict == hlsStaleReset ||
					(verdict == hlsStaleUnverified && staleLowerSeqPolls >= 3)
				if playlist.hasMediaSequence && genuineReset {
					// A genuine sequence reset starts a new part even when the same init URI
					// is reused. Drain and checkpoint the current part before clearing the watermark.
					wBytes, ioErr := finishPartIO(false)
					if ioErr != nil && !errors.Is(ioErr, errSegmentRollover) {
						return wBytes, ioErr
					}
					m.logEvent("INFO", "live hls rollover: site=%s room=%s part=%s reason=seq_reset from_seq=%d to_seq=%d",
						liveLogSite(sess), liveLogRoom(sess), partBase, polledSeq, newestSeq)
					m.mu.Lock()
					sess.lastSequence, sess.hasSequence, sess.lastSequenceAt = 0, false, time.Time{}
					m.mu.Unlock()
					return wBytes, errSegmentRollover
				}
				m.logEvent("WARN", "live hls stale_seq_ignored: site=%s room=%s part=%s from_seq=%d to_seq=%d count=%d match=%s host=%s",
					liveLogSite(sess), liveLogRoom(sess), partBase, polledSeq, newestSeq, staleLowerSeqPolls, verdict, liveLogHost(effectivePlaylistURL))
			} else {
				staleLowerSeqPolls = 0
			}
		}

		if !firstSegValidated && bufferedPreVideoSeq >= 0 && len(playlist.segments) > 0 {
			newestSeq := playlist.segments[len(playlist.segments)-1].seq
			if newestSeq < bufferedPreVideoSeq {
				reset := bufferedPreVideoSeq-newestSeq > 10
				if !reset {
					for _, seg := range playlist.segments {
						for _, pf := range pendingPreVideo {
							if seg.seq == pf.seg.seq && (hlsSegmentPath(seg.uri) != hlsSegmentPath(pf.seg.uri) || (initURI != "" && hlsSegmentPath(seg.mapURI) != hlsSegmentPath(initURI))) {
								reset = true
								break
							}
						}
						if reset {
							break
						}
					}
				}
				if playlist.hasMediaSequence && reset {
					pendingPreVideo = nil
					pendingPreVideoBytes = 0
					bufferedPreVideoSeq = -1
				}
			}
		}

		newCount := 0
		switchedCandidate := false
		for idx, segment := range playlist.segments {
			if polledHasSeq && segment.seq <= polledSeq {
				continue
			}
			if skipped404Seq >= 0 && segment.seq <= skipped404Seq {
				continue
			}
			if skippedZeroSeq >= 0 && segment.seq <= skippedZeroSeq {
				continue
			}
			if bufferedPreVideoSeq >= 0 && segment.seq <= bufferedPreVideoSeq {
				continue
			}
			if firstSegValidated && writer != nil && writer.RolloverRequested() {
				m.logEvent("INFO", "live hls rollover: site=%s room=%s part=%s reason=staging_low_space from_seq=%d",
					liveLogSite(sess), liveLogRoom(sess), partBase, polledSeq)
				wBytes, ioErr := finishPartIO(false)
				if ioErr != nil && !errors.Is(ioErr, errSegmentRollover) {
					return wBytes, ioErr
				}
				return wBytes, newSegmentRolloverError("staging_low_space")
			}
			if firstSegValidated && (segment.discontinuity || (polledHasSeq && segment.seq-polledSeq > 4) || segment.mapURI != initURI) {
				reason := "init_uri_changed"
				if segment.discontinuity {
					reason = "discontinuity"
				} else if polledHasSeq && segment.seq-polledSeq > 4 {
					reason = "seq_gap"
				}
				m.logEvent("INFO", "live hls rollover: site=%s room=%s part=%s reason=%s from_seq=%d to_seq=%d",
					liveLogSite(sess), liveLogRoom(sess), partBase, reason, polledSeq, segment.seq)
				wBytes, ioErr := finishPartIO(false)
				if ioErr != nil && !errors.Is(ioErr, errSegmentRollover) {
					return wBytes, ioErr
				}
				return wBytes, errSegmentRollover
			}

			if !firstSegValidated {
				if err := ensureWriter(); err != nil {
					return 0, err
				}
				if initURI != "" && segment.mapURI != initURI {
					initURI = ""
					initBytes = nil
					initTrackHandlers = nil
					pendingPreVideo = nil
					pendingPreVideoBytes = 0
				}
				if segment.discontinuity || (len(pendingPreVideo) > 0 && segment.seq != pendingPreVideo[len(pendingPreVideo)-1].seg.seq+1) {
					pendingPreVideo = nil
					pendingPreVideoBytes = 0
				}
				if initURI == "" {
					fetchedInit, initErr := m.fetchLiveBytes(ctx, segment.mapURI, true)
					if initErr != nil {
						expiredHealthy := isExpiredHealthyHost(initErr)
						if !expiredHealthy && !isGlobalLiveStopErr(initErr) && tryNextCandidate(segment.mapURI, "init_fetch") {
							switchedCandidate = true
							break
						}
						if !expiredHealthy && !isGlobalLiveStopErr(initErr) {
							noteCandidateFailed(segment.mapURI)
						}
						wBytes, _ := finishPartIO(true)
						return wBytes, initErr
					}
					trackHandlers, hasVideoTrack := liveInitTrackHandlers(fetchedInit)
					if !hasVideoTrack {
						if tryNextCandidate(segment.mapURI, "invalid_init") {
							switchedCandidate = true
							break
						}
						noteCandidateFailed(segment.mapURI)
						wBytes, _ := finishPartIO(true)
						return wBytes, &transientHLSSchemaError{
							err: &site.Error{Site: site.Bilibili, Kind: site.ErrKindSchemaChanged, Message: "直播初始化分片缺少有效视频轨"},
						}
					}
					initURI = segment.mapURI
					initBytes = fetchedInit
					initTrackHandlers = trackHandlers
				}

				fragment, fetchStart, fetchEnd, segErr := fetchSegmentWithRetry(ctx, segment)
				if segErr != nil {
					status := httpStatusCodeOf(segErr)
					if segment.zeroDuration && (status == http.StatusNotFound || status == http.StatusGone) {
						skippedZeroSeq = segment.seq
						if polledHasSeq && segment.seq == polledSeq+1 {
							polledSeq = segment.seq
						}
						m.logEvent("WARN", "live hls zero_duration_skip: site=%s room=%s part=%s seq=%d reason=http_%d host=%s",
							liveLogSite(sess), liveLogRoom(sess), partBase, segment.seq, status, liveLogHost(segment.uri))
						continue
					}
					if (status == http.StatusNotFound || status == http.StatusGone) && idx+1 < len(playlist.segments) {
						consecutiveSeg404++
						if consecutiveSeg404 < 3 {
							skipped404Seq = segment.seq
							m.logEvent("WARN", "live hls segment_skip: site=%s room=%s part=%s seq=%d status=%d host=%s",
								liveLogSite(sess), liveLogRoom(sess), partBase, segment.seq, status, liveLogHost(segment.uri))
							continue
						}
					}
					expiredHealthy := isExpiredHealthyHost(segErr)
					if !expiredHealthy && !isGlobalLiveStopErr(segErr) && tryNextCandidate(segment.uri, "segment_fetch") {
						switchedCandidate = true
						break
					}
					if !expiredHealthy && !isGlobalLiveStopErr(segErr) {
						noteCandidateFailed(segment.uri)
					}
					wBytes, _ := finishPartIO(true)
					return wBytes, segErr
				}
				consecutiveSeg404 = 0
				skipped404Seq = -1
				validFrag, _, declaredAudioOnly := inspectLiveFragment(fragment, initTrackHandlers)
				if !validFrag {
					if segment.zeroDuration {
						skippedZeroSeq = segment.seq
						if polledHasSeq && segment.seq == polledSeq+1 {
							polledSeq = segment.seq
						}
						m.logEvent("WARN", "live hls zero_duration_skip: site=%s room=%s part=%s seq=%d reason=empty_fragment bytes=%d host=%s",
							liveLogSite(sess), liveLogRoom(sess), partBase, segment.seq, len(fragment), liveLogHost(segment.uri))
						continue
					}
					if tryNextCandidate(segment.uri, "invalid_fragment") {
						switchedCandidate = true
						break
					}
					noteCandidateFailed(segment.uri)
					wBytes, _ := finishPartIO(true)
					return wBytes, &transientHLSSchemaError{
						err: &site.Error{Site: site.Bilibili, Kind: site.ErrKindSchemaChanged, Message: "直播媒体分片不完整"},
					}
				}
				if declaredAudioOnly {
					if segment.zeroDuration {
						skippedZeroSeq = segment.seq
						if polledHasSeq && segment.seq == polledSeq+1 {
							polledSeq = segment.seq
						}
						pendingPreVideo = nil
						pendingPreVideoBytes = 0
						m.logEvent("WARN", "live hls zero_duration_skip: site=%s room=%s part=%s seq=%d reason=no_video_samples bytes=%d host=%s",
							liveLogSite(sess), liveLogRoom(sess), partBase, segment.seq, len(fragment), liveLogHost(segment.uri))
						continue
					}
					if len(pendingPreVideo) < maxPreVideoAudioFragments && pendingPreVideoBytes+int64(len(fragment)) <= maxPreVideoAudioBytes {
						pendingPreVideo = append(pendingPreVideo, pendingHLSFragment{
							seg:        segment,
							data:       fragment,
							fetchStart: fetchStart,
							fetchEnd:   fetchEnd,
						})
						pendingPreVideoBytes += int64(len(fragment))
						bufferedPreVideoSeq = segment.seq
						m.logEvent("INFO", "live hls pre_video_buffered: site=%s room=%s part=%s seq=%d bytes=%d buffered=%d host=%s",
							liveLogSite(sess), liveLogRoom(sess), partBase, segment.seq, len(fragment), len(pendingPreVideo), liveLogHost(segment.uri))
						continue
					}
					pendingPreVideo = nil
					pendingPreVideoBytes = 0
					if tryNextCandidate(segment.uri, "no_video_samples") {
						switchedCandidate = true
						break
					}
					noteCandidateFailed(segment.uri)
					wBytes, _ := finishPartIO(true)
					return wBytes, &transientHLSSchemaError{
						err: &site.Error{Site: site.Bilibili, Kind: site.ErrKindSchemaChanged, Message: "直播媒体分片缺少视频样本"},
					}
				}
				skippedZeroSeq = -1
				bufferedPreVideoSeq = -1

				var (
					prefixBytes      []byte
					totalSegDur      = segment.duration
					incidentRecorded bool
				)
				if len(pendingPreVideo) == 0 {
					prefixBytes = initBytes
					incidentRecorded = recordValidatedSegment(segment, playlist.targetDuration, fragment, fetchStart, fetchEnd, polledSeq, polledHasSeq, lastSeqAt)
				} else {
					prefixBytes = make([]byte, 0, len(initBytes)+int(pendingPreVideoBytes))
					prefixBytes = append(prefixBytes, initBytes...)
					curSeq, curHasSeq, curSeqAt := polledSeq, polledHasSeq, lastSeqAt
					for _, pf := range pendingPreVideo {
						prefixBytes = append(prefixBytes, pf.data...)
						totalSegDur += pf.seg.duration
						if recordValidatedSegment(pf.seg, playlist.targetDuration, pf.data, pf.fetchStart, pf.fetchEnd, curSeq, curHasSeq, curSeqAt) {
							incidentRecorded = true
						}
						seqIdentities.remember(pf.seg.seq, pf.seg.uri)
						curSeq, curHasSeq, curSeqAt = pf.seg.seq, true, pf.fetchEnd
					}
					if recordValidatedSegment(segment, playlist.targetDuration, fragment, fetchStart, fetchEnd, curSeq, curHasSeq, curSeqAt) {
						incidentRecorded = true
					}
					pendingPreVideo = nil
					pendingPreVideoBytes = 0
				}
				m.noteSessionHealthyHost(sess, effectivePlaylistURL)
				if urls[urlIdx] != effectivePlaylistURL {
					m.noteSessionHealthyHost(sess, urls[urlIdx])
				}
				if err := writer.Enqueue(ctx, hlsWriteItem{
					initBytes:       prefixBytes,
					fragment:        fragment,
					seq:             segment.seq,
					hasSeq:          true,
					seqAt:           fetchEnd,
					segDur:          totalSegDur,
					forceCheckpoint: incidentRecorded,
				}); err != nil {
					wBytes, _ := finishPartIO(true)
					return wBytes, err
				}
				initBytes = nil
				firstSegValidated = true
				polledSeq, polledHasSeq, lastSeqAt = segment.seq, true, fetchEnd
				seqIdentities.remember(segment.seq, segment.uri)
				startSteadyPipeline(segment.seq, fetchEnd, urls[urlIdx])
				newCount++
				continue
			}

			// Steady state: dispatch segment download into the bounded ordered
			// prefetch pipeline so M3U8 polling is never stalled by single-segment jitter.
			if err := pipe.Submit(segment, playlist.targetDuration); err != nil {
				wBytes, ioErr := finishPartIO(true)
				if ioErr != nil {
					return wBytes, ioErr
				}
				return wBytes, err
			}
			polledSeq, polledHasSeq = segment.seq, true
			seqIdentities.remember(segment.seq, segment.uri)
			newCount++
		}
		if switchedCandidate {
			continue
		}
		if writer != nil {
			if wErr := writer.Err(); wErr != nil {
				return finishPartIO(true)
			}
		}
		if pipe != nil {
			if pErr := pipe.Err(); pErr != nil {
				return finishPartIO(true)
			}
		}
		if firstSegValidated && writer != nil && writer.RolloverRequested() {
			m.logEvent("INFO", "live hls rollover: site=%s room=%s part=%s reason=staging_low_space from_seq=%d",
				liveLogSite(sess), liveLogRoom(sess), partBase, polledSeq)
			wBytes, ioErr := finishPartIO(false)
			if ioErr != nil && !errors.Is(ioErr, errSegmentRollover) {
				return wBytes, ioErr
			}
			return wBytes, newSegmentRolloverError("staging_low_space")
		}

		now := m.now()
		m.mu.Lock()
		noSegTimeout := m.noSegmentTimeout
		pollWait := m.hlsPollInterval
		avgExtinf := sess.avgExtinfSec
		m.mu.Unlock()

		if newCount > 0 {
			touchLastNew(now)
		} else if noSegTimeout > 0 && now.Sub(getLastNew()) >= noSegTimeout {
			noteCandidateFailed(playlistURL)
			wBytes, _ := finishPartIO(true)
			return wBytes, &site.Error{Site: site.Bilibili, Kind: site.ErrKindNetwork, Message: "超过 10 秒未收到新直播分片"}
		}
		if playlist.endList {
			return finishPartIO(false)
		}
		if skipPollSleep {
			continue
		}
		obsDur := avgExtinf
		if obsDur <= 0 {
			for i := len(playlist.segments) - 1; i >= 0; i-- {
				if playlist.segments[i].duration > 0 {
					obsDur = playlist.segments[i].duration
					break
				}
			}
		}
		sleepBeforeNextPoll(pollCtx, pollWallStart, pollWait, playlist.targetDuration, obsDur, newCount)
	}
	wBytes, ioErr := finishPartIO(true)
	if ctx.Err() != nil {
		return wBytes, ctx.Err()
	}
	if ioErr != nil {
		return wBytes, ioErr
	}
	return wBytes, nil
}

func liveInitTrackHandlers(raw []byte) (map[uint32]string, bool) {
	file, err := mp4.DecodeFile(bytes.NewReader(raw), mp4.WithDecodeFlags(mp4.DecStartOnMoof))
	if err != nil || file == nil {
		return nil, false
	}
	moov := file.Moov
	if file.Init != nil {
		moov = file.Init.Moov
	}
	if moov == nil {
		return nil, false
	}
	var handlers map[uint32]string
	hasVideo := false
	for _, track := range moov.Traks {
		if track == nil || track.Tkhd == nil {
			continue
		}
		handler := ""
		if track.Mdia != nil && track.Mdia.Hdlr != nil {
			handler = track.Mdia.Hdlr.HandlerType
		}
		if handlers == nil {
			handlers = make(map[uint32]string, len(moov.Traks))
		}
		handlers[track.Tkhd.TrackID] = handler
		if handler == "vide" {
			hasVideo = true
		}
	}
	return handlers, hasVideo
}

func validLiveInit(raw []byte) bool {
	_, hasVideo := liveInitTrackHandlers(raw)
	return hasVideo
}

func inspectLiveFragment(raw []byte, trackHandlers map[uint32]string) (valid bool, hasVideoSample bool, declaredNoVideo bool) {
	file, err := mp4.DecodeFile(bytes.NewReader(raw), mp4.WithDecodeFlags(mp4.DecStartOnMoof))
	if err != nil || file == nil || len(file.Segments) == 0 {
		return false, false, false
	}
	hasUnknownTrack := false
	for _, segment := range file.Segments {
		if segment == nil {
			continue
		}
		for _, fragment := range segment.Fragments {
			if fragment == nil || fragment.Moof == nil || fragment.Mdat == nil || len(fragment.Mdat.Data) == 0 {
				continue
			}
			valid = true
			if len(trackHandlers) == 0 {
				continue
			}
			for _, traf := range fragment.Moof.Trafs {
				if traf == nil || traf.Tfhd == nil {
					continue
				}
				handler, declared := trackHandlers[traf.Tfhd.TrackID]
				if !declared {
					hasUnknownTrack = true
					continue
				}
				if handler != "vide" {
					continue
				}
				for _, trun := range traf.Truns {
					if trun == nil {
						continue
					}
					if len(trun.Samples) > 0 || trun.SampleCount() > 0 {
						hasVideoSample = true
						break
					}
				}
			}
		}
	}
	declaredNoVideo = valid && len(trackHandlers) > 0 && !hasVideoSample && !hasUnknownTrack
	return valid, hasVideoSample, declaredNoVideo
}

func validLiveFragment(raw []byte) bool {
	valid, _, _ := inspectLiveFragment(raw, nil)
	return valid
}
