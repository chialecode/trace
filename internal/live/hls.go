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

	rec := m.newHLSSegmentRecorder(ctx, sess, urls, partPath, beforeCreatePart)
	defer func() {
		wBytes, ioErr := rec.finishPartIO(true)
		if wBytes > written {
			written = wBytes
		}
		if result == nil && ioErr != nil {
			result = ioErr
		}
	}()
	return rec.run()
}

// recordTransportHLSPart records one live part from an HLS playlist fetched
// through a site-specific transport (Douyin). Both fMP4 playlists (EXT-X-MAP)
// and MPEG-TS playlists are accepted; TS segments are remuxed to fMP4 with
// internal/hlsremux before they reach the shared part writer.
func (m *Manager) recordTransportHLSPart(ctx context.Context, sess *recordSession, transport site.MediaTransportSpec, urls []string, partPath string, beforeCreatePart func() error) (written int64, result error) {
	if len(urls) == 0 {
		return 0, &site.Error{Site: transport.Site, Kind: site.ErrKindUnavailable, Message: "没有可录制的 HLS 直播流"}
	}
	rec := m.newHLSSegmentRecorder(ctx, sess, urls, partPath, beforeCreatePart)
	rec.siteID = transport.Site
	spec := transport
	rec.transport = &spec
	rec.allowTS = true
	defer rec.closeTransport()
	defer func() {
		wBytes, ioErr := rec.finishPartIO(true)
		if wBytes > written {
			written = wBytes
		}
		if result == nil && ioErr != nil {
			result = ioErr
		}
	}()
	return rec.run()
}

type hlsSegmentAction uint8

const (
	hlsSegmentAccept hlsSegmentAction = iota
	hlsSegmentSkip
	hlsSegmentAudioOnly
	hlsSegmentFail
)

// hlsSegmentState holds per-loop sequence watermark and consecutive-404/zero
// skip tracking. Bootstrap owns one instance on the poll goroutine; steady
// state owns an independent instance inside hlsSegPipeline.consumeLoop so there
// is no shared mutable state between goroutines.
type hlsSegmentState struct {
	seq            int64
	hasSeq         bool
	consecutive404 int
	skipped404Seq  int64
	skippedZeroSeq int64
}

type hlsSegmentOutcome struct {
	action     hlsSegmentAction
	failReason string
	err        error
}

type hlsBootstrapStep uint8

const (
	hlsBootstrapContinue hlsBootstrapStep = iota
	hlsBootstrapAdvanced
	hlsBootstrapSwitchedCandidate
	hlsBootstrapAbort
)

type hlsSegmentRecorder struct {
	ctx context.Context
	m   *Manager
	// siteID labels errors and checkpoints; transport (non-nil for non-Bilibili
	// sites) switches fetches to that site's media transport, and allowTS
	// enables MPEG-TS playlists remuxed through tsConv.
	siteID           site.ID
	transport        *site.MediaTransportSpec
	allowTS          bool
	mediaClient      *http.Client
	mediaTr          *http.Transport
	tsConv           *liveTSConverter
	tsBufferedSq     int
	sess             *recordSession
	urls             []string
	partPath         string
	partBase         string
	beforeCreatePart func() error

	queueMaxBytes     int64
	maxInFlight       int
	syncFn            func(PartTarget) error
	diskCheckInterval time.Duration
	partIsStaged      bool

	writer *hlsPartWriter
	pipe   *hlsSegPipeline

	urlIdx                   int
	playlistURL              string
	initURI                  string
	lastEffectivePlaylistURL string
	followedVariant          bool
	initBytes                []byte
	initTrackHandlers        map[uint32]string

	pendingPreVideo      []pendingHLSFragment
	pendingPreVideoBytes int64
	bufferedPreVideoSeq  int64
	preVideoIdentities   hlsSeqIdentities

	firstSegValidated bool

	lastNewMu sync.Mutex
	lastNew   time.Time

	polled                  hlsSegmentState
	lastSeqAt               time.Time
	staleLowerSeqPolls      int
	seqIdentities           hlsSeqIdentities
	lastStallProbe          time.Time
	consecutiveInvalidPolls int
	lastTargetDuration      float64
}

func (m *Manager) newHLSSegmentRecorder(
	ctx context.Context,
	sess *recordSession,
	urls []string,
	partPath string,
	beforeCreatePart func() error,
) *hlsSegmentRecorder {
	queueMaxBytes, maxInFlight, syncFn := m.hlsPipelineConfig()
	m.mu.Lock()
	polledSeq, polledHasSeq, lastSeqAt := sess.lastSequence, sess.hasSequence, sess.lastSequenceAt
	m.mu.Unlock()

	rec := &hlsSegmentRecorder{
		ctx:                 ctx,
		m:                   m,
		siteID:              site.Bilibili,
		sess:                sess,
		urls:                urls,
		partPath:            partPath,
		partBase:            filepath.Base(partPath),
		beforeCreatePart:    beforeCreatePart,
		queueMaxBytes:       queueMaxBytes,
		maxInFlight:         maxInFlight,
		syncFn:              syncFn,
		diskCheckInterval:   m.diskCheckIntervalDur(),
		partIsStaged:        m.isTrackedStagedPart(partPath),
		playlistURL:         urls[0],
		bufferedPreVideoSeq: -1,
		lastNew:             m.now(),
		polled: hlsSegmentState{
			seq:            polledSeq,
			hasSeq:         polledHasSeq,
			skipped404Seq:  -1,
			skippedZeroSeq: -1,
		},
		lastSeqAt:          lastSeqAt,
		lastTargetDuration: 1.0,
	}
	m.setSessionPartSourceURL(sess, rec.playlistURL)
	return rec
}

func (r *hlsSegmentRecorder) ensureWriter() error {
	if r.writer != nil {
		return nil
	}
	if r.beforeCreatePart != nil {
		if err := r.beforeCreatePart(); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(filepath.Dir(r.partPath), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(r.partPath, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	cpInterval, stagedCPInterval, stagedBusyCPInterval := r.m.stagedCheckpointIntervals()
	r.writer = newHLSPartWriter(r.m, r.sess, f, r.partBase, r.siteID, r.partIsStaged, cpInterval, stagedCPInterval, stagedBusyCPInterval, r.diskCheckInterval, r.queueMaxBytes, r.syncFn)
	return nil
}

func (r *hlsSegmentRecorder) finishPartIO(abortPipe bool) (int64, error) {
	var pipeErr error
	if r.pipe != nil {
		pipeErr = r.pipe.CloseAndWait(abortPipe)
	}
	var (
		wBytes int64
		wErr   error
	)
	if r.writer != nil {
		wBytes, wErr = r.writer.CloseAndWait()
	}
	return wBytes, prioritizePartWriteErr(pipeErr, wErr)
}

func (r *hlsSegmentRecorder) touchLastNew(t time.Time) {
	r.lastNewMu.Lock()
	if t.After(r.lastNew) {
		r.lastNew = t
	}
	r.lastNewMu.Unlock()
}

func (r *hlsSegmentRecorder) resetLastNew(t time.Time) {
	r.lastNewMu.Lock()
	r.lastNew = t
	r.lastNewMu.Unlock()
}

func (r *hlsSegmentRecorder) getLastNew() time.Time {
	r.lastNewMu.Lock()
	t := r.lastNew
	r.lastNewMu.Unlock()
	return t
}

func (r *hlsSegmentRecorder) clearPendingPreVideo(resetWatermark bool) {
	r.pendingPreVideo = nil
	r.pendingPreVideoBytes = 0
	r.preVideoIdentities = hlsSeqIdentities{}
	if resetWatermark {
		r.bufferedPreVideoSeq = -1
	}
}

func (r *hlsSegmentRecorder) noteFailedHostURLs(primaryURL, candidateURL, effectiveURL string) {
	if r.ctx.Err() != nil {
		return
	}
	r.m.noteSessionFailedHost(r.sess, primaryURL)
	if candidateURL != "" && candidateURL != primaryURL {
		r.m.noteSessionFailedHost(r.sess, candidateURL)
	}
	if effectiveURL != "" && effectiveURL != primaryURL && effectiveURL != candidateURL {
		r.m.noteSessionFailedHost(r.sess, effectiveURL)
	}
}

func (r *hlsSegmentRecorder) noteCandidateFailed(failedURL string) {
	r.noteFailedHostURLs(failedURL, r.urls[r.urlIdx], r.lastEffectivePlaylistURL)
}

func (r *hlsSegmentRecorder) tryNextCandidate(failedURL, reason string) bool {
	if r.firstSegValidated || r.urlIdx+1 >= len(r.urls) {
		return false
	}
	r.noteCandidateFailed(failedURL)
	prevHost := liveLogHost(r.urls[r.urlIdx])
	r.urlIdx++
	r.playlistURL = r.urls[r.urlIdx]
	r.lastEffectivePlaylistURL = ""
	r.m.setSessionPartSourceURL(r.sess, r.playlistURL)
	r.followedVariant = false
	r.initURI = ""
	r.initBytes = nil
	r.initTrackHandlers = nil
	r.clearPendingPreVideo(true)
	r.tsConv = nil
	r.tsBufferedSq = 0
	r.resetLastNew(r.m.now())
	r.polled.consecutive404 = 0
	r.polled.skipped404Seq = -1
	r.polled.skippedZeroSeq = -1
	r.staleLowerSeqPolls = 0
	r.consecutiveInvalidPolls = 0
	r.m.logEvent("WARN", "live hls host_fallback: site=%s room=%s part=%s reason=%s from_host=%s to_host=%s",
		liveLogSite(r.sess), liveLogRoom(r.sess), r.partBase, reason, prevHost, liveLogHost(r.playlistURL))
	return true
}

func (r *hlsSegmentRecorder) isExpiredHealthyHost(err error) bool {
	if httpStatusCodeOf(err) != http.StatusForbidden {
		return false
	}
	if r.firstSegValidated {
		return true
	}
	r.m.mu.Lock()
	served := r.sess.wroteMedia || r.sess.selectionWroteMedia
	r.m.mu.Unlock()
	return served
}

func (r *hlsSegmentRecorder) handleCandidateFailure(failedURL, reason string, err error, checkExpiredHealthy bool) (switched bool, written int64, retErr error) {
	expiredHealthy := checkExpiredHealthy && r.isExpiredHealthyHost(err)
	if !expiredHealthy && !isGlobalLiveStopErr(err) && r.tryNextCandidate(failedURL, reason) {
		return true, 0, nil
	}
	if !expiredHealthy && !isGlobalLiveStopErr(err) {
		r.noteCandidateFailed(failedURL)
	}
	wBytes, _ := r.finishPartIO(true)
	return false, wBytes, err
}

func (r *hlsSegmentRecorder) checkAsyncIOErr(pipeFirst bool) (int64, error, bool) {
	checkPipe := func() (int64, error, bool) {
		if r.pipe != nil && r.pipe.Err() != nil {
			wBytes, err := r.finishPartIO(true)
			return wBytes, err, true
		}
		return 0, nil, false
	}
	checkWriter := func() (int64, error, bool) {
		if r.writer != nil && r.writer.Err() != nil {
			wBytes, err := r.finishPartIO(true)
			return wBytes, err, true
		}
		return 0, nil, false
	}
	if pipeFirst {
		if w, err, failed := checkPipe(); failed {
			return w, err, true
		}
		return checkWriter()
	}
	if w, err, failed := checkWriter(); failed {
		return w, err, true
	}
	return checkPipe()
}

func (r *hlsSegmentRecorder) checkStagingRollover() (int64, error, bool) {
	if !r.firstSegValidated || r.writer == nil || !r.writer.RolloverRequested() {
		return 0, nil, false
	}
	r.m.logEvent("INFO", "live hls rollover: site=%s room=%s part=%s reason=staging_low_space from_seq=%d",
		liveLogSite(r.sess), liveLogRoom(r.sess), r.partBase, r.polled.seq)
	wBytes, ioErr := r.finishPartIO(false)
	if ioErr != nil && !errors.Is(ioErr, errSegmentRollover) {
		return wBytes, ioErr, true
	}
	return wBytes, newSegmentRolloverError("staging_low_space"), true
}

func (r *hlsSegmentRecorder) fetchSegmentWithRetry(fetchCtx context.Context, seg m3u8Segment) ([]byte, time.Time, time.Time, error) {
	fetchStart := r.m.now()
	fragment, err := r.fetchBytes(fetchCtx, seg.uri)
	if err != nil && fetchCtx.Err() == nil && isTransientHLSSegmentNetErr(err) {
		retryTimer := time.NewTimer(200 * time.Millisecond)
		select {
		case <-fetchCtx.Done():
			retryTimer.Stop()
			return nil, fetchStart, r.m.now(), fetchCtx.Err()
		case <-retryTimer.C:
		}
		fetchStart = r.m.now()
		fragment, err = r.fetchBytes(fetchCtx, seg.uri)
	}
	return fragment, fetchStart, r.m.now(), err
}

func (r *hlsSegmentRecorder) recordValidatedSegment(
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
		r.m.mu.Lock()
		if r.sess.extinfSamples > 0 && r.sess.avgExtinfSec > 0 {
			segDur = r.sess.avgExtinfSec
		}
		r.m.mu.Unlock()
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
			r.m.mu.Lock()
			if r.sess.itemMeta.Live != nil {
				if ts, parseErr := time.Parse(time.RFC3339Nano, r.sess.itemMeta.Live.LastSequenceAt); parseErr == nil && !ts.IsZero() {
					refTime = ts
				} else if ts, parseErr := time.Parse(time.RFC3339, r.sess.itemMeta.Live.EndedAt); parseErr == nil && !ts.IsZero() {
					refTime = ts
				} else if ts, parseErr := time.Parse(time.RFC3339, r.sess.itemMeta.Live.StartedAt); parseErr == nil && !ts.IsZero() {
					refTime = ts
				} else if r.sess.itemMeta.Live.LiveSince > 0 {
					refTime = time.Unix(r.sess.itemMeta.Live.LiveSince, 0)
				}
			}
			if refTime.IsZero() {
				refTime = r.sess.startedAt
			}
			r.m.mu.Unlock()
		}
		lostSec := float64(dropped) * segDur
		if !refTime.IsZero() {
			elapsedSec := fetchEnd.Sub(refTime).Seconds()
			if elapsedSec < 0 {
				elapsedSec = 0
			}
			if lostSec <= elapsedSec+hlsSequenceGapSlackSec {
				atStr := fetchEnd.UTC().Format(time.RFC3339)
				r.m.recordSessionIncident(r.sess, library.LiveIncident{
					Kind:         library.LiveIncidentLostSegments,
					At:           atStr,
					EndedAt:      atStr,
					DurationSec:  lostSec,
					LostSegments: dropped,
					Count:        1,
					Part:         r.partBase,
					Reason:       fmt.Sprintf("HLS 媒体分片序号跳号，丢失 %d 段", dropped),
				}, true)
				incidentRecorded = true
				r.m.logEvent("WARN", "live hls lost_segments: site=%s room=%s part=%s dropped=%d from_seq=%d to_seq=%d est_sec=%.1f elapsed_sec=%.1f fetch_ms=%d resumed=%t host=%s",
					liveLogSite(r.sess), liveLogRoom(r.sess), r.partBase, dropped, prevSeq, segment.seq, roundDurationSec(lostSec), roundDurationSec(elapsedSec), fetchEnd.Sub(fetchStart).Milliseconds(), refTime.Before(r.sess.startedAt), liveLogHost(segment.uri))
			}
		}
	}
	if !segment.zeroDuration {
		r.m.mu.Lock()
		beforeInc := len(r.sess.incidents)
		beforeSlow := r.sess.slow.activeIdx >= 0
		r.m.mu.Unlock()
		r.m.observeTransferSpeed(r.sess, fetchStart, fetchEnd, int64(len(fragment)), segment.duration, r.partBase)
		r.m.mu.Lock()
		if len(r.sess.incidents) != beforeInc || (r.sess.slow.activeIdx >= 0) != beforeSlow {
			incidentRecorded = true
		}
		r.m.mu.Unlock()
	}

	if segment.duration > 0 {
		r.m.mu.Lock()
		if r.sess.extinfSamples == 0 || r.sess.avgExtinfSec <= 0 {
			r.sess.avgExtinfSec = segment.duration
			r.sess.extinfSamples = 1
		} else {
			const maxExtinfWindow = 20
			n := r.sess.extinfSamples
			if n >= maxExtinfWindow {
				n = maxExtinfWindow - 1
			}
			r.sess.avgExtinfSec = (r.sess.avgExtinfSec*float64(n) + segment.duration) / float64(n+1)
			if r.sess.extinfSamples < maxExtinfWindow {
				r.sess.extinfSamples++
			}
		}
		r.m.mu.Unlock()
	}
	return incidentRecorded
}

func (r *hlsSegmentRecorder) skipZeroDurationSegment(st *hlsSegmentState, seg m3u8Segment, reason string, fragBytes int) {
	st.skippedZeroSeq = seg.seq
	if st.hasSeq && seg.seq == st.seq+1 {
		st.seq = seg.seq
	}
	if fragBytes >= 0 {
		r.m.logEvent("WARN", "live hls zero_duration_skip: site=%s room=%s part=%s seq=%d reason=%s bytes=%d host=%s",
			liveLogSite(r.sess), liveLogRoom(r.sess), r.partBase, seg.seq, reason, fragBytes, liveLogHost(seg.uri))
		return
	}
	r.m.logEvent("WARN", "live hls zero_duration_skip: site=%s room=%s part=%s seq=%d reason=%s host=%s",
		liveLogSite(r.sess), liveLogRoom(r.sess), r.partBase, seg.seq, reason, liveLogHost(seg.uri))
}

// evaluateSegmentOutcome unifies fetch error handling (zero-duration 404/410
// skip, bounded expired-segment 404/410 skip) and fragment structural
// validation across both bootstrap and steady-state pipeline consumers.
func (r *hlsSegmentRecorder) evaluateSegmentOutcome(
	st *hlsSegmentState,
	seg m3u8Segment,
	fragment []byte,
	segErr error,
	allow404Skip bool,
	trackHandlers map[uint32]string,
) hlsSegmentOutcome {
	if segErr != nil {
		status := httpStatusCodeOf(segErr)
		if seg.zeroDuration && (status == http.StatusNotFound || status == http.StatusGone) {
			r.skipZeroDurationSegment(st, seg, fmt.Sprintf("http_%d", status), -1)
			return hlsSegmentOutcome{action: hlsSegmentSkip}
		}
		if allow404Skip && (status == http.StatusNotFound || status == http.StatusGone) {
			st.consecutive404++
			if st.consecutive404 < 3 {
				st.skipped404Seq = seg.seq
				r.m.logEvent("WARN", "live hls segment_skip: site=%s room=%s part=%s seq=%d status=%d host=%s",
					liveLogSite(r.sess), liveLogRoom(r.sess), r.partBase, seg.seq, status, liveLogHost(seg.uri))
				return hlsSegmentOutcome{action: hlsSegmentSkip}
			}
		}
		return hlsSegmentOutcome{action: hlsSegmentFail, failReason: "segment_fetch", err: segErr}
	}
	st.consecutive404 = 0
	st.skipped404Seq = -1

	validFrag, _, declaredAudioOnly := inspectLiveFragment(fragment, trackHandlers)
	if !validFrag {
		if seg.zeroDuration {
			r.skipZeroDurationSegment(st, seg, "empty_fragment", len(fragment))
			return hlsSegmentOutcome{action: hlsSegmentSkip}
		}
		return hlsSegmentOutcome{
			action:     hlsSegmentFail,
			failReason: "invalid_fragment",
			err: &transientHLSSchemaError{
				err: &site.Error{Site: r.siteID, Kind: site.ErrKindSchemaChanged, Message: "直播媒体分片不完整"},
			},
		}
	}
	if declaredAudioOnly {
		return hlsSegmentOutcome{action: hlsSegmentAudioOnly}
	}
	return hlsSegmentOutcome{action: hlsSegmentAccept}
}

func (r *hlsSegmentRecorder) startSteadyPipeline(startSeq int64, startSeqAt time.Time, activeCandidateURL string) {
	steady := hlsSegmentState{
		seq:            startSeq,
		hasSeq:         true,
		skipped404Seq:  -1,
		skippedZeroSeq: -1,
	}
	consumedSeqAt := startSeqAt
	r.pipe = newHLSSegPipeline(r.ctx, r.maxInFlight, r.writer.ErrCh(), r.writer.Err, r.fetchSegmentWithRetry, func(pipeCtx context.Context, notifyPoll func(), job *hlsFetchJob) error {
		if r.tsConv != nil && job.err == nil {
			frag, convErr := r.convertSteadyTS(pipeCtx, job.seg, job.fragment)
			if convErr != nil {
				if !errors.Is(convErr, errSegmentRollover) {
					r.noteFailedHostURLs(job.seg.uri, activeCandidateURL, "")
				}
				return convErr
			}
			if len(frag) == 0 {
				// Segment fully buffered inside the remuxer; nothing to write yet.
				steady.seq, steady.hasSeq = job.seg.seq, true
				notifyPoll()
				return nil
			}
			job.fragment = frag
		}
		outcome := r.evaluateSegmentOutcome(&steady, job.seg, job.fragment, job.err, true, nil)
		switch outcome.action {
		case hlsSegmentSkip:
			notifyPoll()
			return nil
		case hlsSegmentFail:
			if outcome.failReason == "segment_fetch" {
				expiredHealthy := httpStatusCodeOf(job.err) == http.StatusForbidden
				if !expiredHealthy && !isGlobalLiveStopErr(job.err) {
					r.m.mu.Lock()
					partSourceURL := r.sess.lastPartSourceURL
					r.m.mu.Unlock()
					r.noteFailedHostURLs(job.seg.uri, activeCandidateURL, partSourceURL)
				}
			} else {
				r.noteFailedHostURLs(job.seg.uri, activeCandidateURL, "")
			}
			return outcome.err
		}
		if steady.hasSeq && job.seg.seq-steady.seq > 4 {
			r.m.logEvent("INFO", "live hls rollover: site=%s room=%s part=%s reason=seq_gap from_seq=%d to_seq=%d",
				liveLogSite(r.sess), liveLogRoom(r.sess), r.partBase, steady.seq, job.seg.seq)
			return errSegmentRollover
		}
		incidentRecorded := r.recordValidatedSegment(job.seg, job.targetDuration, job.fragment, job.fetchStart, job.fetchEnd, steady.seq, steady.hasSeq, consumedSeqAt)
		r.touchLastNew(job.fetchEnd)
		seqAt := job.fetchEnd
		if !consumedSeqAt.IsZero() && consumedSeqAt.After(seqAt) {
			seqAt = consumedSeqAt
		}
		steady.seq, steady.hasSeq, consumedSeqAt = job.seg.seq, true, seqAt
		return r.writer.Enqueue(pipeCtx, hlsWriteItem{
			fragment:        job.fragment,
			seq:             job.seg.seq,
			hasSeq:          true,
			seqAt:           seqAt,
			segDur:          job.seg.duration,
			forceCheckpoint: incidentRecorded,
		})
	})
}

func (r *hlsSegmentRecorder) sleepBeforeNextPoll(pollCtx context.Context, pollWallStart time.Time, pollWait time.Duration, targetDuration, obsDur float64, newCount int) {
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
	if r.pipe != nil {
		wakeCh = r.pipe.wakePoll
	}
	var writerErrCh <-chan struct{}
	if r.writer != nil {
		writerErrCh = r.writer.ErrCh()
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

func isStaleSequenceReset(
	watermark int64,
	newestSeq int64,
	identities *hlsSeqIdentities,
	segments []m3u8Segment,
	initURI string,
	stalePolls int,
	allowUnverifiedThreshold bool,
) (bool, hlsStaleVerdict) {
	verdict := identities.classifyStale(segments, initURI)
	reset := watermark-newestSeq > 10 || verdict == hlsStaleReset ||
		(allowUnverifiedThreshold && verdict == hlsStaleUnverified && stalePolls >= 3)
	return reset, verdict
}

func (r *hlsSegmentRecorder) handleMultivariant(playlist m3u8Playlist) (handled bool, written int64, err error) {
	if len(playlist.variants) == 0 || len(playlist.segments) > 0 || !playlist.valid {
		return false, 0, nil
	}
	// Some nodes answer with a multivariant playlist. Follow it once; a
	// second level of indirection is treated as a schema change.
	variant, ok := playlist.bestVariantInfo()
	if r.followedVariant || !ok {
		schemaErr := &site.Error{Site: r.siteID, Kind: site.ErrKindSchemaChanged, Message: "直播播放列表结构不完整（多级索引）"}
		switched, wBytes, retErr := r.handleCandidateFailure(r.playlistURL, "nested_multivariant", schemaErr, false)
		if switched {
			return true, 0, nil
		}
		return true, wBytes, retErr
	}
	if r.transport == nil && r.m.client == nil {
		wBytes, _ := r.finishPartIO(true)
		return true, wBytes, r.m.requireBiliAuth("live:media")
	}
	if vErr := r.validateMediaURL(variant.uri); vErr != nil {
		retErr := error(&site.Error{Site: r.siteID, Kind: site.ErrKindSchemaChanged, Message: "直播播放列表指向不受支持的节点"})
		if site.IsKind(vErr, site.ErrKindBlocked) {
			retErr = wrapLiveEdgeBlockedError(vErr)
		}
		switched, wBytes, finalErr := r.handleCandidateFailure(r.playlistURL, "blocked_variant", retErr, false)
		if switched {
			return true, 0, nil
		}
		return true, wBytes, finalErr
	}
	if variant.bandwidth > 0 {
		r.m.setSessionNominalBitrateBps(r.sess, variant.bandwidth)
	}
	r.playlistURL, r.followedVariant = variant.uri, true
	r.m.setSessionPartSourceURL(r.sess, r.playlistURL)
	return true, 0, nil
}

func (r *hlsSegmentRecorder) handleInvalidPlaylist(playlist m3u8Playlist, effectivePlaylistURL string, pollCtx context.Context, pollWallStart time.Time) (retry bool, written int64, err error) {
	if r.firstSegValidated {
		r.consecutiveInvalidPolls++
		now := r.m.now()
		r.m.mu.Lock()
		noSegTimeout := r.m.noSegmentTimeout
		pollWait := r.m.hlsPollInterval
		avgExtinf := r.sess.avgExtinfSec
		r.m.mu.Unlock()
		timedOut := noSegTimeout > 0 && now.Sub(r.getLastNew()) >= noSegTimeout
		if r.consecutiveInvalidPolls <= maxSteadyInvalidPlaylistPolls && !timedOut {
			if r.consecutiveInvalidPolls == 1 {
				r.m.logEvent("WARN", "live hls invalid_playlist_ignored: site=%s room=%s part=%s reason=%s count=%d host=%s",
					liveLogSite(r.sess), liveLogRoom(r.sess), r.partBase, playlist.invalidReason, r.consecutiveInvalidPolls, liveLogHost(effectivePlaylistURL))
			}
			r.sleepBeforeNextPoll(pollCtx, pollWallStart, pollWait, r.lastTargetDuration, avgExtinf, 0)
			return true, 0, nil
		}
	}
	schemaErr := &transientHLSSchemaError{
		err: &site.Error{Site: r.siteID, Kind: site.ErrKindSchemaChanged, Message: "直播播放列表结构不完整：" + playlist.invalidReason},
	}
	switched, wBytes, retErr := r.handleCandidateFailure(r.playlistURL, "invalid_playlist", schemaErr, false)
	if switched {
		return true, 0, nil
	}
	return false, wBytes, retErr
}

func (r *hlsSegmentRecorder) handleStaleSequences(playlist m3u8Playlist, effectivePlaylistURL string) (rollover bool, written int64, err error) {
	if len(playlist.segments) == 0 {
		return false, 0, nil
	}
	newestSeq := playlist.segments[len(playlist.segments)-1].seq

	if r.polled.hasSeq {
		if newestSeq < r.polled.seq {
			r.staleLowerSeqPolls++
			// A lagging replica catches up on its own (the no-new-segment timeout
			// still applies); only an unverifiable small lag falls back to counting polls.
			genuineReset, verdict := isStaleSequenceReset(r.polled.seq, newestSeq, &r.seqIdentities, playlist.segments, r.initURI, r.staleLowerSeqPolls, true)
			if playlist.hasMediaSequence && genuineReset {
				// A genuine sequence reset starts a new part even when the same init URI
				// is reused. Drain and checkpoint the current part before clearing the watermark.
				wBytes, ioErr := r.finishPartIO(false)
				if ioErr != nil && !errors.Is(ioErr, errSegmentRollover) {
					return true, wBytes, ioErr
				}
				r.m.logEvent("INFO", "live hls rollover: site=%s room=%s part=%s reason=seq_reset from_seq=%d to_seq=%d",
					liveLogSite(r.sess), liveLogRoom(r.sess), r.partBase, r.polled.seq, newestSeq)
				r.m.mu.Lock()
				r.sess.lastSequence, r.sess.hasSequence, r.sess.lastSequenceAt = 0, false, time.Time{}
				r.m.mu.Unlock()
				return true, wBytes, errSegmentRollover
			}
			r.m.logEvent("WARN", "live hls stale_seq_ignored: site=%s room=%s part=%s from_seq=%d to_seq=%d count=%d match=%s host=%s",
				liveLogSite(r.sess), liveLogRoom(r.sess), r.partBase, r.polled.seq, newestSeq, r.staleLowerSeqPolls, verdict, liveLogHost(effectivePlaylistURL))
		} else {
			r.staleLowerSeqPolls = 0
		}
	}

	if !r.firstSegValidated && r.bufferedPreVideoSeq >= 0 && newestSeq < r.bufferedPreVideoSeq {
		reset, _ := isStaleSequenceReset(r.bufferedPreVideoSeq, newestSeq, &r.preVideoIdentities, playlist.segments, r.initURI, 0, false)
		if playlist.hasMediaSequence && reset {
			r.clearPendingPreVideo(true)
		}
	}
	return false, 0, nil
}

func (r *hlsSegmentRecorder) handleBootstrapSegment(
	segment m3u8Segment,
	idx int,
	playlist m3u8Playlist,
	effectivePlaylistURL string,
) (step hlsBootstrapStep, written int64, err error) {
	if r.allowTS && segment.mapURI == "" {
		return r.handleBootstrapTSSegment(segment, idx, playlist, effectivePlaylistURL)
	}
	if err := r.ensureWriter(); err != nil {
		return hlsBootstrapAbort, 0, err
	}
	if r.initURI != "" && segment.mapURI != r.initURI {
		r.initURI = ""
		r.initBytes = nil
		r.initTrackHandlers = nil
		r.clearPendingPreVideo(false)
	}
	if segment.discontinuity || (len(r.pendingPreVideo) > 0 && segment.seq != r.pendingPreVideo[len(r.pendingPreVideo)-1].seg.seq+1) {
		r.clearPendingPreVideo(false)
	}
	if r.initURI == "" {
		fetchedInit, initErr := r.fetchBytes(r.ctx, segment.mapURI)
		if initErr != nil {
			switched, wBytes, retErr := r.handleCandidateFailure(segment.mapURI, "init_fetch", initErr, true)
			if switched {
				return hlsBootstrapSwitchedCandidate, 0, nil
			}
			return hlsBootstrapAbort, wBytes, retErr
		}
		trackHandlers, hasVideoTrack := liveInitTrackHandlers(fetchedInit)
		if !hasVideoTrack {
			schemaErr := &transientHLSSchemaError{
				err: &site.Error{Site: r.siteID, Kind: site.ErrKindSchemaChanged, Message: "直播初始化分片缺少有效视频轨"},
			}
			switched, wBytes, retErr := r.handleCandidateFailure(segment.mapURI, "invalid_init", schemaErr, false)
			if switched {
				return hlsBootstrapSwitchedCandidate, 0, nil
			}
			return hlsBootstrapAbort, wBytes, retErr
		}
		r.initURI = segment.mapURI
		r.initBytes = fetchedInit
		r.initTrackHandlers = trackHandlers
	}

	fragment, fetchStart, fetchEnd, segErr := r.fetchSegmentWithRetry(r.ctx, segment)
	outcome := r.evaluateSegmentOutcome(&r.polled, segment, fragment, segErr, idx+1 < len(playlist.segments), r.initTrackHandlers)
	switch outcome.action {
	case hlsSegmentSkip:
		return hlsBootstrapContinue, 0, nil
	case hlsSegmentFail:
		switched, wBytes, retErr := r.handleCandidateFailure(segment.uri, outcome.failReason, outcome.err, outcome.failReason == "segment_fetch")
		if switched {
			return hlsBootstrapSwitchedCandidate, 0, nil
		}
		return hlsBootstrapAbort, wBytes, retErr
	case hlsSegmentAudioOnly:
		if segment.zeroDuration {
			r.skipZeroDurationSegment(&r.polled, segment, "no_video_samples", len(fragment))
			r.clearPendingPreVideo(false)
			return hlsBootstrapContinue, 0, nil
		}
		if len(r.pendingPreVideo) < maxPreVideoAudioFragments && r.pendingPreVideoBytes+int64(len(fragment)) <= maxPreVideoAudioBytes {
			r.pendingPreVideo = append(r.pendingPreVideo, pendingHLSFragment{
				seg:        segment,
				data:       fragment,
				fetchStart: fetchStart,
				fetchEnd:   fetchEnd,
			})
			r.pendingPreVideoBytes += int64(len(fragment))
			r.bufferedPreVideoSeq = segment.seq
			r.preVideoIdentities.remember(segment.seq, segment.uri)
			r.m.logEvent("INFO", "live hls pre_video_buffered: site=%s room=%s part=%s seq=%d bytes=%d buffered=%d host=%s",
				liveLogSite(r.sess), liveLogRoom(r.sess), r.partBase, segment.seq, len(fragment), len(r.pendingPreVideo), liveLogHost(segment.uri))
			return hlsBootstrapContinue, 0, nil
		}
		r.clearPendingPreVideo(false)
		schemaErr := &transientHLSSchemaError{
			err: &site.Error{Site: r.siteID, Kind: site.ErrKindSchemaChanged, Message: "直播媒体分片缺少视频样本"},
		}
		switched, wBytes, retErr := r.handleCandidateFailure(segment.uri, "no_video_samples", schemaErr, false)
		if switched {
			return hlsBootstrapSwitchedCandidate, 0, nil
		}
		return hlsBootstrapAbort, wBytes, retErr
	}

	r.polled.skippedZeroSeq = -1
	r.bufferedPreVideoSeq = -1

	var (
		prefixBytes      []byte
		totalSegDur      = segment.duration
		incidentRecorded bool
	)
	if len(r.pendingPreVideo) == 0 {
		prefixBytes = r.initBytes
		incidentRecorded = r.recordValidatedSegment(segment, playlist.targetDuration, fragment, fetchStart, fetchEnd, r.polled.seq, r.polled.hasSeq, r.lastSeqAt)
	} else {
		prefixBytes = make([]byte, 0, len(r.initBytes)+int(r.pendingPreVideoBytes))
		prefixBytes = append(prefixBytes, r.initBytes...)
		curSeq, curHasSeq, curSeqAt := r.polled.seq, r.polled.hasSeq, r.lastSeqAt
		for _, pf := range r.pendingPreVideo {
			prefixBytes = append(prefixBytes, pf.data...)
			totalSegDur += pf.seg.duration
			if r.recordValidatedSegment(pf.seg, playlist.targetDuration, pf.data, pf.fetchStart, pf.fetchEnd, curSeq, curHasSeq, curSeqAt) {
				incidentRecorded = true
			}
			r.seqIdentities.remember(pf.seg.seq, pf.seg.uri)
			curSeq, curHasSeq, curSeqAt = pf.seg.seq, true, pf.fetchEnd
		}
		if r.recordValidatedSegment(segment, playlist.targetDuration, fragment, fetchStart, fetchEnd, curSeq, curHasSeq, curSeqAt) {
			incidentRecorded = true
		}
		r.clearPendingPreVideo(false)
	}
	r.m.noteSessionHealthyHost(r.sess, effectivePlaylistURL)
	if r.urls[r.urlIdx] != effectivePlaylistURL {
		r.m.noteSessionHealthyHost(r.sess, r.urls[r.urlIdx])
	}
	if err := r.writer.Enqueue(r.ctx, hlsWriteItem{
		initBytes:       prefixBytes,
		fragment:        fragment,
		seq:             segment.seq,
		hasSeq:          true,
		seqAt:           fetchEnd,
		segDur:          totalSegDur,
		forceCheckpoint: incidentRecorded,
	}); err != nil {
		wBytes, _ := r.finishPartIO(true)
		return hlsBootstrapAbort, wBytes, err
	}
	r.initBytes = nil
	r.firstSegValidated = true
	r.polled.seq, r.polled.hasSeq, r.lastSeqAt = segment.seq, true, fetchEnd
	r.seqIdentities.remember(segment.seq, segment.uri)
	r.startSteadyPipeline(segment.seq, fetchEnd, r.urls[r.urlIdx])
	return hlsBootstrapAdvanced, 0, nil
}

// A lagging replica can still have the missing segment after the primary
// playlist window has advanced. Require a shared segment and the same init
// path before mixing edges. Only use URLs supplied by the playlist.
func (r *hlsSegmentRecorder) bridgePlaylist(primary, backup m3u8Playlist) (m3u8Playlist, bool) {
	if !backup.valid || backup.encrypted || !backup.hasMediaSequence || len(backup.segments) == 0 {
		return primary, false
	}
	next := r.polled.seq + 1
	if r.seqIdentities.classifyStale(backup.segments, r.initURI) == hlsStaleReset {
		return primary, false
	}
	var prefix []m3u8Segment
	for _, seg := range backup.segments {
		if seg.seq < next {
			continue
		}
		if seg.seq != next || seg.discontinuity || hlsSegmentPath(seg.mapURI) != hlsSegmentPath(r.initURI) {
			return primary, false
		}
		if len(primary.segments) > 0 && seg.seq == primary.segments[0].seq {
			if len(prefix) == 0 || hlsSegmentPath(seg.uri) != hlsSegmentPath(primary.segments[0].uri) {
				return primary, false
			}
			primary.segments = append(prefix, primary.segments...)
			primary.mediaSequence = prefix[0].seq
			return primary, true
		}
		seg.mapURI = r.initURI
		prefix = append(prefix, seg)
		next++
	}
	if len(primary.segments) > 0 || len(prefix) == 0 || r.seqIdentities.classifyStale(backup.segments, r.initURI) != hlsStaleReplica {
		return primary, false
	}
	backup.segments = prefix
	backup.mediaSequence = prefix[0].seq
	backup.endList = false
	return backup, true
}

func (r *hlsSegmentRecorder) pollPlaylist(ctx context.Context, timeout time.Duration) (m3u8Playlist, string, error) {
	canBridge := r.siteID == site.Bilibili && r.firstSegValidated && r.polled.hasSeq && r.urlIdx+1 < len(r.urls) && !r.followedVariant
	if canBridge {
		timeout = min(timeout, 2500*time.Millisecond)
	}
	raw, effective, err := r.fetchPlaylist(ctx, r.playlistURL, timeout)
	var primary m3u8Playlist
	if err == nil {
		primary = parseM3U8PlaylistDetailsTS(string(raw), effective, r.allowTS)
	}
	if !canBridge || ctx.Err() != nil {
		return primary, effective, err
	}
	bridgeSource := primary
	if err == nil {
		if !primary.valid || primary.encrypted || !primary.hasMediaSequence || len(primary.segments) == 0 {
			return primary, effective, nil
		}
		first := primary.segments[0]
		last := primary.segments[len(primary.segments)-1]
		if last.seq == r.polled.seq && !primary.endList && r.seqIdentities.classifyStale(primary.segments, r.initURI) == hlsStaleReplica {
			// Probe once per stall, while a one-second segment is still likely
			// to be available on the backup edge. Never poll both continuously.
			since := r.getLastNew()
			if !since.After(r.lastStallProbe) || r.m.now().Sub(since) < 4*time.Second {
				return primary, effective, nil
			}
			r.lastStallProbe = r.m.now()
			bridgeSource = m3u8Playlist{}
		} else if first.seq <= r.polled.seq+1 || first.seq > r.polled.seq+4 || first.discontinuity || first.mapURI != r.initURI {
			return primary, effective, nil
		}
	} else if isGlobalLiveStopErr(err) || httpStatusCodeOf(err) != 0 || (!isTransientHLSSegmentNetErr(err) && !errors.Is(err, context.DeadlineExceeded)) {
		return primary, effective, err
	}
	data, edge, edgeErr := r.fetchPlaylist(ctx, r.urls[r.urlIdx+1], min(timeout, 1500*time.Millisecond))
	if edgeErr != nil {
		if isGlobalLiveStopErr(edgeErr) {
			return primary, edge, edgeErr
		}
		return primary, effective, err
	}
	backup := parseM3U8PlaylistDetailsTS(string(data), edge, false)
	if recovered, ok := r.bridgePlaylist(bridgeSource, backup); ok {
		r.m.logEvent("INFO", "live hls backup recovered: site=%s seq=%d host=%s", r.siteID, r.polled.seq+1, liveLogHost(edge))
		if len(bridgeSource.segments) == 0 {
			effective = edge
		}
		return recovered, effective, nil
	}
	return primary, effective, err
}

func (r *hlsSegmentRecorder) run() (int64, error) {
	for r.ctx.Err() == nil {
		if wBytes, err, failed := r.checkAsyncIOErr(false); failed {
			return wBytes, err
		}
		if wBytes, err, rolled := r.checkStagingRollover(); rolled {
			return wBytes, err
		}

		pollWallStart := time.Now()
		playlistTimeout, _, _, _ := r.m.hlsTimeouts()
		reqTimeout := r.m.hlsProbeTimeoutForCandidate(playlistTimeout, !r.firstSegValidated && r.urlIdx+1 < len(r.urls))
		pollCtx := r.ctx
		if r.pipe != nil {
			pollCtx = r.pipe.ctx
		}
		playlist, effectivePlaylistURL, err := r.pollPlaylist(pollCtx, reqTimeout)
		if err != nil {
			if r.ctx.Err() == nil {
				if wBytes, ioErr, failed := r.checkAsyncIOErr(true); failed {
					return wBytes, ioErr
				}
			}
			switched, wBytes, retErr := r.handleCandidateFailure(r.playlistURL, "playlist_fetch", err, true)
			if switched {
				continue
			}
			return wBytes, retErr
		}
		r.lastEffectivePlaylistURL = effectivePlaylistURL
		r.m.setSessionPartSourceURL(r.sess, effectivePlaylistURL)

		if handled, wBytes, mvErr := r.handleMultivariant(playlist); handled {
			if mvErr != nil {
				return wBytes, mvErr
			}
			continue
		}
		if playlist.encrypted {
			wBytes, _ := r.finishPartIO(true)
			return wBytes, &site.Error{Site: r.siteID, Kind: site.ErrKindBlocked, Message: "不支持加密的直播分片"}
		}
		if !playlist.valid {
			retry, wBytes, invErr := r.handleInvalidPlaylist(playlist, effectivePlaylistURL, pollCtx, pollWallStart)
			if retry {
				continue
			}
			return wBytes, invErr
		}
		r.consecutiveInvalidPolls = 0
		if playlist.targetDuration > 0 {
			r.lastTargetDuration = playlist.targetDuration
		}
		r.m.markSessionReconnected(r.sess, r.m.now(), false, r.partBase)

		if rollover, wBytes, staleErr := r.handleStaleSequences(playlist, effectivePlaylistURL); rollover {
			return wBytes, staleErr
		}

		newCount := 0
		switchedCandidate := false
		for idx, segment := range playlist.segments {
			if r.polled.hasSeq && segment.seq <= r.polled.seq {
				continue
			}
			if r.polled.skipped404Seq >= 0 && segment.seq <= r.polled.skipped404Seq {
				continue
			}
			if r.polled.skippedZeroSeq >= 0 && segment.seq <= r.polled.skippedZeroSeq {
				continue
			}
			if r.bufferedPreVideoSeq >= 0 && segment.seq <= r.bufferedPreVideoSeq {
				continue
			}
			if wBytes, rollErr, rolled := r.checkStagingRollover(); rolled {
				return wBytes, rollErr
			}
			if r.firstSegValidated && (segment.discontinuity || (r.polled.hasSeq && segment.seq-r.polled.seq > 4) || segment.mapURI != r.initURI) {
				reason := "init_uri_changed"
				if segment.discontinuity {
					reason = "discontinuity"
				} else if r.polled.hasSeq && segment.seq-r.polled.seq > 4 {
					reason = "seq_gap"
				}
				r.m.logEvent("INFO", "live hls rollover: site=%s room=%s part=%s reason=%s from_seq=%d to_seq=%d",
					liveLogSite(r.sess), liveLogRoom(r.sess), r.partBase, reason, r.polled.seq, segment.seq)
				wBytes, ioErr := r.finishPartIO(false)
				if ioErr != nil && !errors.Is(ioErr, errSegmentRollover) {
					return wBytes, ioErr
				}
				return wBytes, errSegmentRollover
			}

			if !r.firstSegValidated {
				step, wBytes, bootErr := r.handleBootstrapSegment(segment, idx, playlist, effectivePlaylistURL)
				switch step {
				case hlsBootstrapContinue:
					continue
				case hlsBootstrapSwitchedCandidate:
					switchedCandidate = true
				case hlsBootstrapAbort:
					return wBytes, bootErr
				case hlsBootstrapAdvanced:
					newCount++
					continue
				}
				if switchedCandidate {
					break
				}
			}

			// Steady state: dispatch segment download into the bounded ordered
			// prefetch pipeline so M3U8 polling is never stalled by single-segment jitter.
			if err := r.pipe.Submit(segment, playlist.targetDuration); err != nil {
				wBytes, ioErr := r.finishPartIO(true)
				if ioErr != nil {
					return wBytes, ioErr
				}
				return wBytes, err
			}
			r.polled.seq, r.polled.hasSeq = segment.seq, true
			r.seqIdentities.remember(segment.seq, segment.uri)
			newCount++
		}
		if switchedCandidate {
			continue
		}
		if wBytes, ioErr, failed := r.checkAsyncIOErr(false); failed {
			return wBytes, ioErr
		}
		if wBytes, rollErr, rolled := r.checkStagingRollover(); rolled {
			return wBytes, rollErr
		}

		now := r.m.now()
		r.m.mu.Lock()
		noSegTimeout := r.m.noSegmentTimeout
		pollWait := r.m.hlsPollInterval
		avgExtinf := r.sess.avgExtinfSec
		r.m.mu.Unlock()

		if newCount > 0 {
			r.touchLastNew(now)
		} else if noSegTimeout > 0 && now.Sub(r.getLastNew()) >= noSegTimeout {
			r.noteCandidateFailed(r.playlistURL)
			wBytes, _ := r.finishPartIO(true)
			return wBytes, &site.Error{Site: r.siteID, Kind: site.ErrKindNetwork, Message: "超过 10 秒未收到新直播分片"}
		}
		if playlist.endList {
			return r.finishPartIO(false)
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
		r.sleepBeforeNextPoll(pollCtx, pollWallStart, pollWait, playlist.targetDuration, obsDur, newCount)
	}
	wBytes, ioErr := r.finishPartIO(true)
	if r.ctx.Err() != nil {
		return wBytes, r.ctx.Err()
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
