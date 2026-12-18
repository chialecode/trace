package live

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/site"
)

// segmentRolloverError wraps errSegmentRollover with a sanitized reason tag
// (e.g. ts_jump, codec_cfg, late_audio, seq_end, staging_low_space).
type segmentRolloverError struct {
	reason string
}

func (e *segmentRolloverError) Error() string {
	if e == nil || e.reason == "" {
		return errSegmentRollover.Error()
	}
	return errSegmentRollover.Error() + " (" + e.reason + ")"
}

func (e *segmentRolloverError) Unwrap() error {
	return errSegmentRollover
}

func newSegmentRolloverError(reason string) error {
	if reason == "" {
		return errSegmentRollover
	}
	return &segmentRolloverError{reason: reason}
}

func segmentRolloverReason(err error) string {
	var re *segmentRolloverError
	if errors.As(err, &re) && re.reason != "" {
		return re.reason
	}
	return "unknown"
}

// transientLiveEdgeBlockedError wraps a per-edge media transport/URL/redirect
// ErrKindBlocked rejection (non-HTTPS media URL, non-443 port, off-policy
// redirect, redirect hop limit, private/loopback IP dial block) so live
// sessions can cool down the offending host and reconnect via fresh stream
// selection up to a bounded retry ceiling, while permanent room-level blocks
// (paid/encrypted room, #EXT-X-KEY, unsupported codec, audio-only room) remain
// immediately fatal.
type transientLiveEdgeBlockedError struct {
	err *site.Error
}

func (e *transientLiveEdgeBlockedError) Error() string { return e.err.Error() }
func (e *transientLiveEdgeBlockedError) Unwrap() error { return e.err }

func wrapLiveEdgeBlockedError(err error) error {
	if isTransientLiveEdgeBlockedError(err) {
		return err
	}
	var se *site.Error
	if errors.As(err, &se) && se.Kind == site.ErrKindBlocked {
		return &transientLiveEdgeBlockedError{err: se}
	}
	return err
}

func isTransientLiveEdgeBlockedError(err error) bool {
	var te *transientLiveEdgeBlockedError
	return errors.As(err, &te)
}

type partStreamMeta struct {
	codec       string
	quality     int
	qualityName string
	// audioOnly records the part from an audio-only stream into an audio-only
	// MP4 (DEC-113); the mode is fixed per part.
	audioOnly bool
}

type reconnectOutcome uint8

const (
	reconnectOK reconnectOutcome = iota
	reconnectRetry
	reconnectEnded
	reconnectStop
)

type sessionDriver struct {
	siteID      site.ID
	saveCover   func(ctx context.Context) error
	currentMeta func() partStreamMeta
	// prepareStream (optional) runs before currentMeta whenever no stream
	// connection is open; it may open one (e.g. a probed real_origin stream) and
	// switch the stream metadata. A returned error is a session stop error.
	prepareStream   func(ctx context.Context, flvConn **activeFLVConn) error
	updateStateMeta func(meta partStreamMeta) // called under m.mu
	recordPart      func(ctx context.Context, flvConn **activeFLVConn, partPath string, beforeCreatePart func() error) (int64, error)
	reportStopError func(ctx context.Context, err error, reason string)
	reconnect       func(ctx context.Context) (reconnectOutcome, error)
	finalizeState   func(reason string, now time.Time) RoomState // called under m.mu
	saveStateLocked func(state RoomState)                        // called under m.mu
}

func nextPartNumber(meta library.ItemMetadata) int {
	next := 1
	for _, file := range meta.Media {
		var n int
		if count, _ := fmt.Sscanf(file.Path, "part-%d.mp4", &n); count == 1 {
			next = max(next, n+1)
		}
	}
	for _, path := range meta.PendingParts {
		var n int
		if count, _ := fmt.Sscanf(path, "part-%d.mp4.part", &n); count == 1 {
			next = max(next, n+1)
		}
	}
	return next
}

func (m *Manager) runRecordingSession(ctx context.Context, sess *recordSession, initial site.LivePlaySelection, codecOrder []string) {
	selection := initial
	lastPartCleanEOF := false
	m.runSessionLoop(ctx, sess, sessionDriver{
		siteID: site.Bilibili,
		saveCover: func(ctx context.Context) error {
			return m.saveLiveCover(ctx, sess)
		},
		currentMeta: func() partStreamMeta {
			qName := selection.QualityName
			if qName == "" && selection.Quality > 0 {
				qName = site.BilibiliLiveQualityFallbackName(selection.Quality)
			}
			return partStreamMeta{
				codec:       selection.Codec,
				quality:     selection.Quality,
				qualityName: qName,
			}
		},
		updateStateMeta: func(pm partStreamMeta) {
			if st, ok := m.states[sess.roomID]; ok {
				st.Codec, st.Quality, st.QualityName = pm.codec, pm.quality, pm.qualityName
				m.states[sess.roomID] = st
			}
		},
		recordPart: func(ctx context.Context, flvConn **activeFLVConn, partPath string, beforeCreatePart func() error) (int64, error) {
			nextTransport := string(site.LiveTransportHLSFMP4)
			if selection.Format == "flv" || selection.Protocol == "http_stream" {
				nextTransport = string(site.LiveTransportHTTPFLV)
			}
			m.mu.Lock()
			switchedTransport := sess.streamTransport != "" && sess.streamTransport != nextTransport
			if switchedTransport || nextTransport == string(site.LiveTransportHTTPFLV) {
				sess.lastSequence = 0
				sess.hasSequence = false
				sess.lastSequenceAt = time.Time{}
			}
			m.mu.Unlock()
			orderedURLs := m.orderSessionURLs(sess, selection.URLs)
			if nextTransport == string(site.LiveTransportHTTPFLV) {
				m.beginSessionPart(sess, sess.nextPart, partPath, nextTransport)
				n, err := m.recordBilibiliFLVPartWithCallback(ctx, sess, orderedURLs, flvConn, partPath, beforeCreatePart)
				lastPartCleanEOF = err == nil
				return n, err
			}
			if *flvConn != nil {
				_ = (*flvConn).Close()
				*flvConn = nil
			}
			m.mu.Lock()
			sess.lastPartURLCount = len(orderedURLs)
			sess.lastPartSourceURL = ""
			sess.lastPartSawSlow = false
			sess.lastPartDurationSec = 0
			if len(orderedURLs) > 0 {
				sess.lastPartSourceURL = orderedURLs[0]
			}
			m.mu.Unlock()
			m.beginSessionPart(sess, sess.nextPart, partPath, nextTransport)
			n, err := m.recordHLSSegmentWithCallback(ctx, sess, orderedURLs, partPath, true, beforeCreatePart)
			lastPartCleanEOF = err == nil
			return n, err
		},
		reportStopError: func(ctx context.Context, err error, reason string) {
			if m.client != nil {
				leave := sess.enterExternal()
				m.client.ReportAutomaticError(ctx, err)
				leave()
			}
			if reason == site.ErrKindRiskControl || reason == site.ErrKindRateLimited {
				m.recordSiteAutoStop(site.Bilibili, reason)
			}
		},
		reconnect: func(ctx context.Context) (reconnectOutcome, error) {
			if m.client == nil {
				return reconnectStop, m.requireBiliAuth("live:reconnect")
			}
			m.mu.Lock()
			var liveSince int64
			if sess.itemMeta.Live != nil {
				liveSince = sess.itemMeta.Live.LiveSince
			}
			m.mu.Unlock()

			// On a clean stream EOF (#EXT-X-ENDLIST / FLV EOF), check lightweight
			// RoomInit first so an ended broadcast stops without triggering a
			// redundant getRoomPlayInfo call. On a mid-stream disconnect, query
			// getRoomPlayInfo directly because it already returns live_status and
			// live_time alongside fresh stream URLs (1 call instead of 2).
			if lastPartCleanEOF {
				leave := sess.enterExternal()
				room, rErr := m.client.RoomInit(ctx, sess.roomID)
				leave()
				if rErr != nil {
					if liveStopReason(rErr) != "" {
						return reconnectStop, rErr
					}
					return reconnectRetry, rErr
				}
				if room.LiveStatus != 1 || (room.LiveTime > 0 && room.LiveTime != liveSince) {
					return reconnectEnded, nil
				}
				leave = sess.enterExternal()
				fresh, err := m.client.LiveRoomPlayInfo(ctx, sess.roomID, codecOrder)
				leave()
				if err != nil {
					if liveStopReason(err) != "" {
						return reconnectStop, err
					}
					return reconnectRetry, err
				}
				if fresh.LiveStatus != 1 || len(fresh.URLs) == 0 {
					return reconnectEnded, nil
				}
				selection = fresh
				m.mu.Lock()
				sess.selectionWroteMedia = false
				m.mu.Unlock()
				return reconnectOK, nil
			}

			leave := sess.enterExternal()
			fresh, err := m.client.LiveRoomPlayInfo(ctx, sess.roomID, codecOrder)
			leave()
			if err != nil {
				if liveStopReason(err) != "" {
					return reconnectStop, err
				}
				return reconnectRetry, err
			}
			if fresh.LiveStatus != 1 || len(fresh.URLs) == 0 {
				return reconnectEnded, nil
			}
			if fresh.LiveTime > 0 {
				if liveSince > 0 && fresh.LiveTime != liveSince {
					return reconnectEnded, nil
				}
			} else if liveSince > 0 {
				// Fallback only when getRoomPlayInfo omits live_time so we still detect
				// broadcast rollovers and auth failures reported on room_init.
				leave = sess.enterExternal()
				room, rErr := m.client.RoomInit(ctx, sess.roomID)
				leave()
				if rErr != nil {
					if liveStopReason(rErr) != "" {
						return reconnectStop, rErr
					}
					return reconnectRetry, rErr
				}
				if room.LiveStatus != 1 || (room.LiveTime > 0 && room.LiveTime != liveSince) {
					return reconnectEnded, nil
				}
			}
			selection = fresh
			m.mu.Lock()
			sess.selectionWroteMedia = false
			m.mu.Unlock()
			return reconnectOK, nil
		},
		finalizeState: func(reason string, now time.Time) RoomState {
			state := m.states[sess.roomID]
			m.populateBilibiliStateIdentityLocked(&state, sess)
			state.Recording = false
			state.StopReason = reason
			state.LastError = sess.lastErr
			state.RecordDurationSec = sess.recordedDurationSec(now)
			state.RecordBytes = sess.bytesTotal
			state.RecordSegments = len(sess.segments)
			state.RecordItemDir = sess.itemDir
			state.Incidents = cloneIncidents(sess.incidents)
			hydrateSessionPreviewFieldsLocked(&state, nil)
			m.states[sess.roomID] = state
			return state
		},
		saveStateLocked: func(state RoomState) {
			m.states[sess.roomID] = state
		},
	})
}

const (
	maxConsecutiveTransientHLSSchemaRetries = 5
	maxConsecutiveEdgeBlockedRetries        = 5
	degradedCleanEOFShortPartThreshold      = 30 * time.Second
)

type partLoopState struct {
	hasRecordedMedia           bool
	consecutiveTransientSchema int
	consecutiveEdgeBlocked     int
	lostAt                     time.Time
}

type partOutcomeAction uint8

const (
	partOutcomeContinue partOutcomeAction = iota
	partOutcomeRollover
	partOutcomeStop
)

type partOutcome struct {
	action       partOutcomeAction
	willContinue bool
	stopReason   string
	reportStop   bool
	nextState    partLoopState
}

// classifyPartOutcome is the single source of truth shared by pre-finalize
// sync-vs-async lookahead and post-part session loop transitions (transient
// HLS schema / live edge-blocked retry budgets, backoff handling, fatal stop
// reasons, and maxStreamLossDur timeout).
func classifyPartOutcome(
	state partLoopState,
	wrotePart bool,
	recordErr error,
	ctxCanceled bool,
	stoppedNow bool,
	partEndAt time.Time,
	maxLoss time.Duration,
) partOutcome {
	next := state
	if wrotePart {
		next.hasRecordedMedia = true
		next.lostAt = time.Time{}
		next.consecutiveTransientSchema = 0
		next.consecutiveEdgeBlocked = 0
	}
	if ctxCanceled || stoppedNow {
		return partOutcome{
			action:       partOutcomeStop,
			willContinue: false,
			nextState:    next,
		}
	}
	if errors.Is(recordErr, errSegmentRollover) {
		return partOutcome{
			action:       partOutcomeRollover,
			willContinue: true,
			nextState:    next,
		}
	}
	if recordErr == nil {
		return partOutcome{
			action:       partOutcomeContinue,
			willContinue: true,
			nextState:    next,
		}
	}

	if reason := liveStopReason(recordErr); reason != "" {
		switch {
		case reason == site.ErrKindBackoff:
			next.consecutiveTransientSchema = 0
			next.consecutiveEdgeBlocked = 0
		case isTransientHLSSchemaError(recordErr) && next.hasRecordedMedia && next.consecutiveTransientSchema < maxConsecutiveTransientHLSSchemaRetries:
			next.consecutiveTransientSchema++
		case isTransientLiveEdgeBlockedError(recordErr) && next.consecutiveEdgeBlocked < maxConsecutiveEdgeBlockedRetries:
			next.consecutiveEdgeBlocked++
		default:
			return partOutcome{
				action:       partOutcomeStop,
				willContinue: false,
				stopReason:   reason,
				reportStop:   true,
				nextState:    next,
			}
		}
	} else {
		next.consecutiveTransientSchema = 0
		next.consecutiveEdgeBlocked = 0
	}

	if next.lostAt.IsZero() {
		next.lostAt = partEndAt
	}
	if maxLoss > 0 && partEndAt.Sub(next.lostAt) >= maxLoss {
		return partOutcome{
			action:       partOutcomeStop,
			willContinue: false,
			stopReason:   "stream_timeout",
			nextState:    next,
		}
	}
	return partOutcome{
		action:       partOutcomeContinue,
		willContinue: true,
		nextState:    next,
	}
}

// finalizePartOnExit finishes or defers the final recorded part when the
// session is exiting rather than continuing into another part. It returns
// deferred=true when the .part file is intentionally preserved on disk for
// startup recovery (restart handoff, app_closed deadline, or oversized exit).
func (m *Manager) finalizePartOnExit(sess *recordSession, job partJob, n int64) (deferred bool, err error) {
	sess.waitPartsFinished()
	m.mu.Lock()
	stoppingExit := m.stopping || sess.stopReason == "app_closed"
	deferRestart := sess.deferExitFinalize
	deferThreshold := m.exitFinalizeDeferBytes
	serializeThreshold := m.exitFinalizeSerializeBytes
	finCanceled := m.finalizeCtx != nil && m.finalizeCtx.Err() != nil
	m.mu.Unlock()

	partBytes := n
	if fi, statErr := os.Stat(job.path); statErr == nil && fi.Size() > partBytes {
		partBytes = fi.Size()
	}
	deferReason := ""
	deferLevel := "INFO"
	switch {
	case deferRestart:
		deferReason = "restart"
	case stoppingExit && finCanceled:
		deferReason = "app_closed_deadline"
		deferLevel = "WARN"
	case stoppingExit && deferThreshold > 0 && partBytes > deferThreshold:
		deferReason = "oversized_exit"
	}
	if deferReason != "" {
		if job.staged {
			m.unregisterStagedPart(job.path)
		}
		m.logEvent(deferLevel, "live finalize deferred: site=%s room=%s part=%s bytes=%d reason=%s",
			liveLogSite(sess), liveLogRoom(sess), job.pending, partBytes, deferReason)
		return true, nil
	}
	serializeExit := stoppingExit && serializeThreshold > 0 && partBytes > serializeThreshold
	if err := m.finishPartWithGate(sess, job, serializeExit); err != nil {
		return false, err
	}
	return false, nil
}

func (m *Manager) runSessionLoop(ctx context.Context, sess *recordSession, driver sessionDriver) {
	defer m.wg.Done()
	defer close(sess.doneCh)
	var unregisterOnce sync.Once
	unregister := func() {
		unregisterOnce.Do(func() {
			m.unregisterSession(sess)
		})
	}
	defer unregister()

	var flvConn *activeFLVConn
	defer func() {
		if flvConn != nil {
			_ = flvConn.Close()
		}
	}()

	if err := driver.saveCover(ctx); err != nil && ctx.Err() == nil {
		reason := liveStopReason(err)
		if reason == "" {
			reason = "storage"
		}
		if reason != site.ErrKindBackoff {
			m.setSessionStop(sess, reason, err)
		}
	}

	initPM := driver.currentMeta()
	m.mu.Lock()
	initTransport := sess.streamTransport
	hasRecordedMedia := len(sess.segments) > 0
	m.mu.Unlock()
	m.logEvent("INFO", "live record start: site=%s room=%s transport=%s codec=%s qn=%d",
		liveLogSite(sess), liveLogRoom(sess), firstNonEmpty(initTransport, "-"), firstNonEmpty(initPM.codec, "-"), initPM.quality)

	loopState := partLoopState{
		hasRecordedMedia: hasRecordedMedia,
	}
	reconnectAttempt := 0
sessionLoop:
	for ctx.Err() == nil {
		m.mu.Lock()
		stopped := sess.stopReason != ""
		itemKey := sess.itemMeta.ItemKey
		m.mu.Unlock()
		if stopped {
			break
		}
		if err := m.checkDiskSpace(sess.itemDir, driver.siteID); err != nil {
			if isDiskFullError(err) {
				m.recordSessionIncident(sess, library.LiveIncident{
					Kind:   library.LiveIncidentDisk,
					At:     m.now().UTC().Format(time.RFC3339),
					Reason: "保存位置磁盘空间不足，录制已停止",
				}, true)
			}
			m.setSessionStop(sess, "storage", err)
			break
		}

		if driver.prepareStream != nil && flvConn == nil {
			if prepErr := driver.prepareStream(ctx, &flvConn); prepErr != nil {
				if ctx.Err() != nil {
					break
				}
				reason := firstNonEmpty(liveStopReason(prepErr), site.ErrKindNetwork)
				driver.reportStopError(ctx, prepErr, reason)
				m.setSessionStop(sess, reason, prepErr)
				break
			}
		}

		partRel := fmt.Sprintf("part-%03d.mp4", sess.nextPart)
		pending := partRel + ".part"
		itemPartPath, err := library.ResolveItemPath(sess.itemDir, pending)
		if err != nil {
			m.setSessionStop(sess, "storage", err)
			break
		}
		itemFinalPath := strings.TrimSuffix(itemPartPath, ".part")
		stagedPath := m.stagingPartPath(itemKey, pending)
		candidates := []string{itemPartPath, itemFinalPath}
		if stagedPath != "" {
			candidates = append(candidates, stagedPath)
		}
		for _, candidate := range candidates {
			if _, statErr := os.Lstat(candidate); statErr == nil {
				err = &site.Error{Site: driver.siteID, Kind: site.ErrKindStorage, Message: "录像目标已存在且未登记，原文件已保留"}
				break
			} else if !os.IsNotExist(statErr) {
				err = statErr
				break
			}
		}
		if err != nil {
			m.setSessionStop(sess, "storage", err)
			break
		}
		path, isStaged, destVolKey := m.choosePartPath(sess, itemPartPath, stagedPath)
		if isStaged {
			m.registerStagedPart(path, sess.itemDir, destVolKey)
		}

		pm := driver.currentMeta()
		m.mu.Lock()
		sess.codec, sess.quality, sess.qualityName = pm.codec, pm.quality, pm.qualityName
		sess.audioOnly = pm.audioOnly
		driver.updateStateMeta(pm)
		sess.wroteMedia = false
		sess.segmentDuration = 0
		m.mu.Unlock()

		// Defer PendingParts persistence until after stream connect succeeds and
		// strictly before os.OpenFile creates the .part file, preserving crash
		// recovery and staging sweep invariants while avoiding slow HDD manifest
		// round-trips on failed/timed-out connects.
		var partPersisted bool
		beforeCreatePart := func() error {
			if partPersisted {
				return nil
			}
			m.mu.Lock()
			m.markDirPartOwnedLocked(sess.itemDir, pending)
			m.mu.Unlock()
			saveErr := m.commitSessionMeta(sess, true, func(meta *library.ItemMetadata) {
				if !slices.Contains(meta.PendingParts, pending) {
					meta.PendingParts = append(meta.PendingParts, pending)
				}
				setLiveAudioOnlyPending(meta, pending, pm.audioOnly)
				if meta.Live != nil {
					meta.Live.Codec = pm.codec
					meta.Live.Quality = pm.quality
					meta.Live.QualityName = pm.qualityName
				}
			}, nil)
			if saveErr != nil {
				m.mu.Lock()
				m.unmarkDirPartOwnedLocked(sess.itemDir, pending)
				m.mu.Unlock()
				if isDiskFullError(saveErr) {
					return &site.Error{Site: driver.siteID, Kind: site.ErrKindStorage, Message: "保存位置磁盘空间不足，无法登记录像分段", Err: saveErr}
				}
				var se *site.Error
				if errors.As(saveErr, &se) && se.Kind == site.ErrKindStorage {
					return saveErr
				}
				return &site.Error{Site: driver.siteID, Kind: site.ErrKindStorage, Message: "保存录像分段登记失败", Err: saveErr}
			}
			partPersisted = true
			return nil
		}

		partStartAt := m.now()
		n, recordErr := driver.recordPart(ctx, &flvConn, path, beforeCreatePart)
		partEndAt := m.now()
		m.endSessionPart(sess)
		if !errors.Is(recordErr, errSegmentRollover) && flvConn != nil {
			_ = flvConn.Close()
			flvConn = nil
		}

		m.mu.Lock()
		actualCodec := firstNonEmpty(sess.codec, pm.codec)
		wroteMedia := sess.wroteMedia
		stoppedNow := sess.stopReason != ""
		maxLoss := m.maxStreamLossDur
		partSourceURL := sess.lastPartSourceURL
		partURLCount := sess.lastPartURLCount
		partSawSlow := sess.lastPartSawSlow || sess.slow.activeIdx >= 0
		partMediaDur := sess.lastPartDurationSec
		partTransport := sess.streamTransport
		m.mu.Unlock()

		wrotePart := n > 0 && wroteMedia
		outcome := classifyPartOutcome(loopState, wrotePart, recordErr, ctx.Err() != nil, stoppedNow, partEndAt, maxLoss)

		if wrotePart {
			job := partJob{
				path:        path,
				partRel:     partRel,
				pending:     pending,
				codec:       actualCodec,
				quality:     pm.quality,
				qualityName: pm.qualityName,
				staged:      isStaged,
				audioOnly:   pm.audioOnly,
			}
			if outcome.willContinue {
				// Convert in the background across both rollovers and disconnects so
				// a multi-GB conversion never stalls reconnect or playlist polling.
				m.finishPartAsync(sess, job)
			} else {
				deferred, finErr := m.finalizePartOnExit(sess, job, n)
				if finErr != nil {
					m.setSessionStop(sess, "storage", finErr)
					break
				}
				if deferred {
					sess.nextPart++
					loopState.hasRecordedMedia = true
					break
				}
			}
			sess.nextPart++
			reconnectAttempt = 0
		} else {
			if partPersisted && !errors.Is(recordErr, os.ErrExist) {
				_ = removeFileWithRetry(path)
			}
			if isStaged {
				m.unregisterStagedPart(path)
				if partPersisted {
					_ = os.Remove(filepath.Dir(path))
				}
			}
			if partPersisted {
				m.mu.Lock()
				sess.itemMeta.PendingParts = removePending(sess.itemMeta.PendingParts, pending)
				m.unmarkDirPartOwnedLocked(sess.itemDir, pending)
				clearLiveCheckpoint(&sess.itemMeta, pending)
				m.mu.Unlock()
			}
		}

		// When a valid part has already been checkpointed and handed off to
		// finishPartAsync while the session continues (rollover or reconnect),
		// PendingParts and the latest fragment checkpoint are already durable on
		// disk; skipping a redundant synchronous saveSession avoids an extra
		// fsync + Store.mu stall right before the next part starts.
		// When !outcome.willContinue, the loop breaks immediately below and the
		// session-end saveSession writes StopReason, EndedAt, Status, and
		// PendingParts in one atomic flush instead of two back-to-back fsyncs.
		// Likewise, when stream connect failed before beforeCreatePart persisted
		// PendingParts (partPersisted == false), item.json was never modified.
		needPostPartSave := !wrotePart && partPersisted && outcome.willContinue
		if needPostPartSave {
			if err := m.saveSession(sess); err != nil {
				if isDiskFullError(err) {
					m.recordSessionIncident(sess, library.LiveIncident{
						Kind:   library.LiveIncidentDisk,
						At:     m.now().UTC().Format(time.RFC3339),
						Part:   pending,
						Reason: "保存位置磁盘空间不足，录制已停止",
					}, true)
				}
				m.setSessionStop(sess, "storage", err)
				break
			}
		}
		if ctx.Err() != nil {
			break
		}
		if recordErr != nil && !errors.Is(recordErr, errSegmentRollover) && isDiskFullError(recordErr) {
			m.recordSessionIncident(sess, library.LiveIncident{
				Kind:   library.LiveIncidentDisk,
				At:     m.now().UTC().Format(time.RFC3339),
				Part:   pending,
				Reason: "保存位置磁盘空间不足，录制已停止",
			}, true)
		}

		loopState = outcome.nextState
		switch outcome.action {
		case partOutcomeRollover:
			m.closeSessionSlowIncident(sess, partEndAt)
			continue
		case partOutcomeStop:
			if outcome.reportStop {
				driver.reportStopError(ctx, recordErr, outcome.stopReason)
			}
			if outcome.stopReason != "" {
				m.setSessionStop(sess, outcome.stopReason, recordErr)
			}
			break sessionLoop
		case partOutcomeContinue:
			if recordErr != nil {
				m.mu.Lock()
				sess.lastErr = sanitizeLiveError(recordErr)
				m.mu.Unlock()
				host := liveLogHost(partSourceURL)
				cause := sanitizeLiveCause(recordErr)
				if cause != "" {
					m.logEvent("WARN", "live disconnect: site=%s room=%s part=%s host=%s urls=%d kind=%s err=%s cause=%s",
						liveLogSite(sess), liveLogRoom(sess), pending, host, partURLCount, firstNonEmpty(site.KindOf(recordErr), "network"), sanitizeLiveError(recordErr), cause)
				} else {
					m.logEvent("WARN", "live disconnect: site=%s room=%s part=%s host=%s urls=%d kind=%s err=%s",
						liveLogSite(sess), liveLogRoom(sess), pending, host, partURLCount, firstNonEmpty(site.KindOf(recordErr), "network"), sanitizeLiveError(recordErr))
				}
			} else {
				m.logEvent("INFO", "live disconnect: site=%s room=%s part=%s host=%s urls=%d kind=eof",
					liveLogSite(sess), liveLogRoom(sess), pending, liveLogHost(partSourceURL), partURLCount)
			}
		}

		// Inner reconnect loop: keep retrying wait + status check + stream
		// re-selection until a fresh valid stream is acquired or the session stops,
		// so transient errors never reuse an expired URL or zeroed selection.
		partWallDur := partEndAt.Sub(partStartAt)
		degradedCleanEOF := recordErr == nil &&
			partTransport == string(site.LiveTransportHTTPFLV) &&
			partSourceURL != "" &&
			(partSawSlow || (wroteMedia && partWallDur < degradedCleanEOFShortPartThreshold && partMediaDur < degradedCleanEOFShortPartThreshold.Seconds()))
		m.markSessionDisconnected(sess, partEndAt)
		if !m.reconnectSessionLoop(ctx, sess, driver, &loopState.lostAt, &reconnectAttempt) {
			break
		}
		if degradedCleanEOF {
			m.noteSessionFailedHost(sess, partSourceURL)
		}
	}

	sess.waitPartsFinished()
	now := m.now()
	m.closeSessionSlowIncident(sess, now)

	// Serialize session-end finalization, manifest persistence, fallback
	// snapshot, and unregister against concurrent commitRecoveredPart for the
	// same itemDir so recovery cannot commit into a half-finalized session
	// (leaving Status="partial" or flipping Recording back to true).
	// Lock order remains strictly: liveDirCoord.commitMu -> saveMu -> m.mu.
	unlockDir := m.lockItemDirCommit(sess.itemDir)
	defer unlockDir()
	m.mu.Lock()
	if sess.stopReason == "" {
		if ctx.Err() != nil {
			sess.stopReason = "app_closed"
		} else {
			sess.stopReason = "ended"
		}
	}
	reason := sess.stopReason
	state := driver.finalizeState(reason, now)
	if sess.itemMeta.Live != nil {
		sess.itemMeta.Live.StopReason = reason
		sess.itemMeta.Live.EndedAt = now.UTC().Format(time.RFC3339)
		sess.itemMeta.Live.EndTitle = state.Title
	}
	sess.itemMeta.Status = "complete"
	if !hasAnyLiveSegment(sess.itemMeta) {
		sess.itemMeta.Status = "failed"
	}
	if reason != "ended" && reason != "user_stop" && reason != "app_closed" {
		addLiveMissing(&sess.itemMeta, "recording", "录制提前结束 ("+reason+")")
	}
	if len(sess.itemMeta.PendingParts) > 0 || len(sess.itemMeta.Missing) > 0 {
		sess.itemMeta.Status = "partial"
	}
	endHook := m.testBeforeSessionEndSave
	m.mu.Unlock()

	if endHook != nil {
		endHook(sess.itemDir)
	}

	if err := m.saveSession(sess); err != nil {
		if isDiskFullError(err) {
			m.recordSessionIncident(sess, library.LiveIncident{
				Kind:   library.LiveIncidentDisk,
				At:     m.now().UTC().Format(time.RFC3339),
				Reason: "保存位置磁盘空间不足，录制已停止",
			}, true)
		}
		m.setSessionStop(sess, "storage", err)
		state.StopReason = "storage"
		state.LastError = "录像清单写入失败，已保留可恢复文件"
		m.mu.Lock()
		driver.saveStateLocked(state)
		m.mu.Unlock()
	}

	// Snapshot any pre-existing unowned .part (not already marked convert_failed)
	// and atomically unregister this session from Manager.sessions and
	// liveDirCoord before releasing commitMu so commitRecoveredPart sees no
	// active session and promotes the item to complete, then trigger background
	// recovery after unlockDir.
	var fallbackMeta library.ItemMetadata
	var fallbackPending []string
	m.mu.Lock()
	if !m.stopping && !m.migrationBlocked {
		var incidents []library.LiveIncident
		if sess.itemMeta.Live != nil {
			incidents = sess.itemMeta.Live.Incidents
		}
		coord := m.dirCoordLocked(sess.itemDir)
		for _, rel := range collectRecoverablePendingParts(sess.itemMeta) {
			if coord.isPartOwnedLocked(rel) || hasConvertFailedIncident(incidents, rel) {
				continue
			}
			fallbackPending = append(fallbackPending, rel)
		}
		if len(fallbackPending) > 0 {
			fallbackMeta = snapshotItemMeta(sess.itemMeta)
		}
	}
	unregisterOnce.Do(func() {
		m.unregisterSessionLocked(sess)
	})
	m.mu.Unlock()
	unlockDir()

	stopLevel := "INFO"
	if state.StopReason != "ended" && state.StopReason != "user_stop" && state.StopReason != "app_closed" {
		stopLevel = "WARN"
	}
	stopErr := ""
	if stopLevel == "WARN" && state.LastError != "" {
		stopErr = strings.Join(strings.Fields(library.SanitizeLiveIncidentText(state.LastError)), " ")
	}
	if stopErr != "" {
		m.logEvent(stopLevel, "live record stop: site=%s room=%s reason=%s parts=%d bytes=%d err=%s",
			liveLogSite(sess), liveLogRoom(sess), state.StopReason, state.RecordSegments, state.RecordBytes, stopErr)
	} else {
		m.logEvent(stopLevel, "live record stop: site=%s room=%s reason=%s parts=%d bytes=%d",
			liveLogSite(sess), liveLogRoom(sess), state.StopReason, state.RecordSegments, state.RecordBytes)
	}
	if m.onState != nil {
		leave := sess.enterExternal()
		m.onState(state)
		leave()
	}
	if len(fallbackPending) > 0 {
		m.triggerItemRecoveryAsync(fallbackMeta, fallbackPending)
	}
}

func reconnectBackoffDelay(attempt int, maxWait time.Duration) time.Duration {
	if maxWait <= 0 {
		return 0
	}
	var step time.Duration
	switch attempt {
	case 0:
		step = 500 * time.Millisecond
	case 1:
		step = 2 * time.Second
	case 2:
		step = 4 * time.Second
	case 3:
		step = 6 * time.Second
	case 4:
		step = 10 * time.Second
	default:
		step = 15 * time.Second
	}
	if step > maxWait {
		return maxWait
	}
	return step
}

func (m *Manager) reconnectSessionLoop(
	ctx context.Context,
	sess *recordSession,
	driver sessionDriver,
	lostAt *time.Time,
	attempt *int,
) bool {
	localAttempt := 0
	if attempt == nil {
		attempt = &localAttempt
	}
	loggedBackoff := false
	for {
		m.mu.Lock()
		maxWait := m.reconnectWait
		maxLoss := m.maxStreamLossDur
		stopped := sess.stopReason != ""
		sleepFn := m.reconnectSleepFunc
		m.mu.Unlock()
		if stopped || ctx.Err() != nil {
			return false
		}
		wait := reconnectBackoffDelay(*attempt, maxWait)
		(*attempt)++
		if wait > 0 {
			if sleepFn != nil {
				if !sleepFn(ctx, wait) {
					return false
				}
			} else {
				timer := time.NewTimer(wait)
				select {
				case <-ctx.Done():
					timer.Stop()
					return false
				case <-timer.C:
				}
			}
		}
		if ctx.Err() != nil {
			return false
		}

		outcome, err := driver.reconnect(ctx)
		switch outcome {
		case reconnectOK:
			m.logEvent("INFO", "live reconnect ok: site=%s room=%s attempts=%d",
				liveLogSite(sess), liveLogRoom(sess), *attempt)
			return true
		case reconnectEnded:
			m.setSessionStop(sess, "ended", nil)
			return false
		case reconnectStop:
			reason := liveStopReason(err)
			if reason == site.ErrKindBackoff {
				// Keep an already-active live recording alive across transient
				// site-level backoff instead of terminating it immediately.
				if !loggedBackoff {
					loggedBackoff = true
					m.logEvent("WARN", "live reconnect deferred: site=%s room=%s attempts=%d kind=backoff err=%s",
						liveLogSite(sess), liveLogRoom(sess), *attempt, sanitizeLiveError(err))
				}
				if err != nil {
					m.mu.Lock()
					sess.lastErr = sanitizeLiveError(err)
					m.mu.Unlock()
				}
				now := m.now()
				if lostAt.IsZero() {
					*lostAt = now
				}
				if maxLoss > 0 && now.Sub(*lostAt) >= maxLoss {
					m.setSessionStop(sess, "stream_timeout", err)
					return false
				}
				continue
			}
			if reason == "" {
				reason = site.ErrKindBlocked
			}
			driver.reportStopError(ctx, err, reason)
			m.setSessionStop(sess, reason, err)
			return false
		default:
			if err != nil {
				m.mu.Lock()
				sess.lastErr = sanitizeLiveError(err)
				m.mu.Unlock()
			}
			now := m.now()
			if lostAt.IsZero() {
				*lostAt = now
			}
			if maxLoss > 0 && now.Sub(*lostAt) >= maxLoss {
				m.setSessionStop(sess, "stream_timeout", err)
				return false
			}
		}
	}
}

func (m *Manager) checkDiskSpace(dir string, siteID site.ID) error {
	m.mu.Lock()
	freeFn := m.freeBytesFunc
	minFree := m.minFreeBytes
	m.mu.Unlock()
	if freeFn == nil || minFree == 0 {
		return nil
	}
	free, err := freeFn(dir)
	if err != nil {
		return err
	}
	reserved := m.stagedBytesForDir(dir)
	var effectiveFree uint64
	if free > reserved {
		effectiveFree = free - reserved
	}
	if effectiveFree < minFree {
		return &site.Error{Site: siteID, Kind: site.ErrKindStorage, Message: "磁盘空间不足 1 GiB，已停止录制"}
	}
	return nil
}

func (m *Manager) setSessionStop(sess *recordSession, reason string, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	sess.stopReason = reason
	if err != nil {
		sess.lastErr = sanitizeLiveError(err)
	}
}

func liveStopReason(err error) string {
	var pathErr *os.PathError
	if errors.As(err, &pathErr) {
		return "storage"
	}
	if IsUnsupportedCodec(err) {
		return site.ErrKindBlocked
	}
	if IsFLVFormatError(err) {
		return site.ErrKindSchemaChanged
	}
	switch site.KindOf(err) {
	case site.ErrKindRiskControl, site.ErrKindRateLimited, site.ErrKindAuthRequired, site.ErrKindQuota, site.ErrKindBackoff, site.ErrKindStorage, site.ErrKindSchemaChanged, site.ErrKindBlocked:
		return site.KindOf(err)
	}
	return ""
}

func sanitizeLiveError(err error) string {
	if err == nil {
		return ""
	}
	var se *site.Error
	if errors.As(err, &se) {
		if clean := library.SanitizeLiveIncidentText(se.Error()); clean != "" {
			return clean
		}
		return "直播请求失败"
	}
	unwrapped := site.UnwrapURLError(err)
	if unwrapped == nil {
		unwrapped = err
	}
	if clean := library.SanitizeLiveIncidentText(unwrapped.Error()); clean != "" {
		return clean
	}
	return "直播请求失败"
}

var (
	liveCauseURL         = regexp.MustCompile(`(?i)https?://[^\s"<>]+`)
	liveCauseSecretParam = regexp.MustCompile(`(?i)\b(?:cookie|authorization|sessdata|bili_jct|sid|token|sign|expires|x-expires|auth_key|access_key|csrf|ttwid|sessionid|sub|kid|bearer)["'\\]*\s*[=:]\S*`)
)

func sanitizeLiveCause(err error) string {
	if err == nil {
		return ""
	}
	var raw string
	var se *site.Error
	if errors.As(err, &se) {
		if se.Err != nil {
			unwrapped := site.UnwrapURLError(se.Err)
			if unwrapped == nil {
				unwrapped = se.Err
			}
			raw = unwrapped.Error()
		} else if se.HTTPStatus > 0 {
			return fmt.Sprintf("http_%d", se.HTTPStatus)
		} else {
			return ""
		}
	} else {
		unwrapped := site.UnwrapURLError(err)
		if unwrapped == nil || unwrapped == err {
			return ""
		}
		raw = unwrapped.Error()
	}
	raw = liveCauseURL.ReplaceAllString(raw, "")
	raw = liveCauseSecretParam.ReplaceAllString(raw, "")
	clean := strings.Join(strings.Fields(library.SanitizeLiveIncidentText(raw)), " ")
	if len(clean) > 160 {
		clean = strings.TrimSpace(clean[:160])
	}
	return clean
}

const liveFailedHostMaxEntries = site.DefaultHostCooldownMaxEntries

func normalizeLiveCooldownSite(siteID string) site.ID {
	s := strings.ToLower(strings.TrimSpace(siteID))
	if s == "" {
		return site.Bilibili
	}
	return site.ID(s)
}

func liveCooldownHostKey(rawURL string) string {
	h := liveLogHost(rawURL)
	if h == "" || h == "-" {
		return ""
	}
	return h
}

func siteFailedHostKey(siteID, host string) string {
	return string(normalizeLiveCooldownSite(siteID)) + "|" + host
}

func (m *Manager) setSessionPartSourceURL(sess *recordSession, rawURL string) {
	if sess == nil {
		return
	}
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return
	}
	m.mu.Lock()
	sess.lastPartSourceURL = rawURL
	m.mu.Unlock()
}

func (m *Manager) noteSessionFailedHost(sess *recordSession, rawURL string) {
	if sess == nil {
		return
	}
	host := liveCooldownHostKey(rawURL)
	if host == "" {
		return
	}
	m.mu.Lock()
	now := m.nowLocked()
	if sess.failedHosts == nil {
		sess.failedHosts = make(map[string]time.Time)
	}
	sess.failedHosts[host] = now
	site.PruneBoundedHostTimestamps(sess.failedHosts, now, failedHostTTL, liveFailedHostMaxEntries)
	if m.failedHosts == nil {
		m.failedHosts = make(map[string]time.Time)
	}
	m.failedHosts[siteFailedHostKey(sess.siteID, host)] = now
	site.PruneBoundedHostTimestamps(m.failedHosts, now, failedHostTTL, liveFailedHostMaxEntries)
	m.mu.Unlock()
}

// noteSessionHealthyHost clears a previously penalized host once it successfully
// delivers validated media, so recovered CDN edge nodes do not remain demoted.
func (m *Manager) noteSessionHealthyHost(sess *recordSession, rawURL string) {
	if sess == nil {
		return
	}
	host := liveCooldownHostKey(rawURL)
	if host == "" {
		return
	}
	m.mu.Lock()
	if sess.failedHosts != nil {
		delete(sess.failedHosts, host)
	}
	if m.failedHosts != nil {
		delete(m.failedHosts, siteFailedHostKey(sess.siteID, host))
	}
	m.mu.Unlock()
}

// orderSessionURLs deprioritizes CDN hosts that recently failed in this session
// or in concurrent sessions for the same site without changing the initial API
// order when no host has failed.
func (m *Manager) orderSessionURLs(sess *recordSession, urls []string) []string {
	if len(urls) <= 1 || sess == nil {
		return urls
	}
	sid := normalizeLiveCooldownSite(sess.siteID)
	sitePrefix := string(sid) + "|"
	m.mu.Lock()
	if len(sess.failedHosts) == 0 && len(m.failedHosts) == 0 {
		m.mu.Unlock()
		return urls
	}
	now := m.nowLocked()
	hc := site.NewHostCooldown(site.HostCooldownOptions{
		MaxEntries: len(sess.failedHosts) + len(m.failedHosts) + 1,
		HostKey:    liveCooldownHostKey,
		Now:        func() time.Time { return now },
	})
	for h, at := range sess.failedHosts {
		if now.Sub(at) < failedHostTTL {
			hc.NoteFailureHostAt(sid, h, at, failedHostTTL)
		} else {
			delete(sess.failedHosts, h)
		}
	}
	for k, at := range m.failedHosts {
		if now.Sub(at) >= failedHostTTL {
			delete(m.failedHosts, k)
			continue
		}
		if !strings.HasPrefix(k, sitePrefix) {
			continue
		}
		hc.NoteFailureHostAt(sid, strings.TrimPrefix(k, sitePrefix), at, failedHostTTL)
	}
	m.mu.Unlock()
	return hc.OrderURLs(sid, urls)
}

func livePartNumber(rel string) (int, bool) {
	base := filepath.Base(strings.TrimSpace(rel))
	if !strings.HasPrefix(base, "part-") || !strings.HasSuffix(base, ".mp4") {
		return 0, false
	}
	mid := base[len("part-") : len(base)-len(".mp4")]
	if mid == "" {
		return 0, false
	}
	n, err := strconv.Atoi(mid)
	if err != nil || n <= 0 {
		return 0, false
	}
	return n, true
}

func mergeLiveMedia(files []library.MediaFile, added library.MediaFile) []library.MediaFile {
	replaced := false
	for i := range files {
		if files[i].Path == added.Path {
			files[i] = added
			replaced = true
			break
		}
	}
	if !replaced {
		files = append(files, added)
	}
	var segIndices []int
	var segEntries []library.MediaFile
	for i, f := range files {
		if f.Role == "live_segment" {
			if _, ok := livePartNumber(f.Path); ok {
				segIndices = append(segIndices, i)
				segEntries = append(segEntries, f)
			}
		}
	}
	if len(segEntries) > 1 {
		sort.SliceStable(segEntries, func(i, j int) bool {
			ni, _ := livePartNumber(segEntries[i].Path)
			nj, _ := livePartNumber(segEntries[j].Path)
			return ni < nj
		})
		for k, idx := range segIndices {
			files[idx] = segEntries[k]
		}
	}
	return files
}

func removePending(values []string, value string) []string {
	var result []string
	for _, candidate := range values {
		if candidate != value {
			result = append(result, candidate)
		}
	}
	return result
}

func mergeLiveSegment(segments []library.LiveSegmentInfo, added library.LiveSegmentInfo) []library.LiveSegmentInfo {
	replaced := false
	for i := range segments {
		if segments[i].File == added.File {
			segments[i] = added
			replaced = true
			break
		}
	}
	if !replaced {
		segments = append(segments, added)
	}
	if len(segments) > 1 {
		sort.SliceStable(segments, func(i, j int) bool {
			ni, oki := livePartNumber(segments[i].File)
			nj, okj := livePartNumber(segments[j].File)
			if oki && okj {
				return ni < nj
			}
			return oki && !okj
		})
	}
	return segments
}

func mergeLiveSegmentPath(paths []string, added string) []string {
	found := false
	for _, p := range paths {
		if p == added {
			found = true
			break
		}
	}
	if !found {
		paths = append(paths, added)
	}
	if len(paths) > 1 {
		sort.SliceStable(paths, func(i, j int) bool {
			ni, oki := livePartNumber(paths[i])
			nj, okj := livePartNumber(paths[j])
			if oki && okj {
				return ni < nj
			}
			return oki && !okj
		})
	}
	return paths
}

func addLiveMissing(meta *library.ItemMetadata, item, reason string) {
	clearLiveMissing(meta, item)
	meta.Missing = append(meta.Missing, library.MissingRecord{Item: item, Reason: reason})
}

func clearLiveMissing(meta *library.ItemMetadata, item string) {
	var keep []library.MissingRecord
	for _, missing := range meta.Missing {
		if missing.Item != item {
			keep = append(keep, missing)
		}
	}
	meta.Missing = keep
}

// isLiveAudioOnlyPending reports whether pending was persisted as a part
// recorded from an audio-only stream (DEC-113).
func isLiveAudioOnlyPending(meta library.ItemMetadata, pending string) bool {
	return meta.Live != nil && slices.Contains(meta.Live.AudioOnlyPending, pending)
}

// setLiveAudioOnlyPending records (or clears) the audio-only marker of a
// pending part; it is written together with the PendingParts entry so crash
// recovery always knows the part's mode.
func setLiveAudioOnlyPending(meta *library.ItemMetadata, pending string, audioOnly bool) {
	if meta.Live == nil {
		return
	}
	meta.Live.AudioOnlyPending = removePending(meta.Live.AudioOnlyPending, pending)
	if audioOnly {
		meta.Live.AudioOnlyPending = append(meta.Live.AudioOnlyPending, pending)
	}
	if len(meta.Live.AudioOnlyPending) == 0 {
		meta.Live.AudioOnlyPending = nil
	}
}

// clearLiveCheckpoint drops the pending part's checkpoint and its audio-only
// marker; every caller removes the part from PendingParts at the same time.
func clearLiveCheckpoint(meta *library.ItemMetadata, pending string) {
	setLiveAudioOnlyPending(meta, pending, false)
	if meta.Live == nil || meta.Live.PendingFile != pending {
		return
	}
	meta.Live.PendingFile = ""
	meta.Live.PendingBytes = 0
	meta.Live.PendingDuration = 0
}
