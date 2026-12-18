package live

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/site"
)

// douyinHLSPreferWindow is how long a session keeps recording the HLS backup
// line directly after it had to fall back from FLV, before trying FLV again.
const douyinHLSPreferWindow = 10 * time.Minute

// douyinOnAir reports whether a Douyin live state is a broadcast that can be
// recorded: a video live or an audio-only ("语音直播") live, which is recorded
// as an audio-only MP4 (DEC-113).
func douyinOnAir(status string) bool {
	return status == site.LiveStateLive || status == site.LiveStateAudioOnly
}

func douyinPlanTransport(plan site.LiveStreamPlan) string {
	if plan.Transport == site.LiveTransportHLSTS {
		return string(site.LiveTransportHLSTS)
	}
	return string(site.LiveTransportHTTPFLV)
}

// douyinPlanRecordable reports whether the recorder can record plan: an
// HTTP-FLV plan (optionally with an HLS backup line) or an HLS-only plan.
func douyinPlanRecordable(plan site.LiveStreamPlan) bool {
	if len(plan.URLs) == 0 {
		return false
	}
	switch plan.Transport {
	case site.LiveTransportHLSTS:
		return true
	case "", site.LiveTransportHTTPFLV:
		return !strings.EqualFold(plan.Format, "ts")
	}
	return false
}

// douyinShouldFallBackToHLS reports whether a failed FLV attempt that wrote
// nothing should be retried on the plan's HLS backup line within the same
// part. Session stop errors (risk control, rate limits, login, storage,
// unsupported or malformed streams) never fall back.
func douyinShouldFallBackToHLS(ctx context.Context, n int64, err error, plan site.LiveStreamPlan, partPath string) bool {
	if err == nil || n > 0 || len(plan.HLSURLs) == 0 || ctx.Err() != nil {
		return false
	}
	if errors.Is(err, errSegmentRollover) || site.IsRoundStop(err) || liveStopReason(err) != "" {
		return false
	}
	if _, statErr := os.Lstat(partPath); !os.IsNotExist(statErr) {
		return false
	}
	return true
}

// douyinHLSFallbackResult picks the error reported for a part whose FLV
// attempt failed transiently and was retried on the HLS backup line. When the
// HLS attempt wrote nothing, only session-wide stop conditions (risk control,
// rate limits, login expiry, storage) are surfaced; any other HLS failure
// (broken playlist, unparsable TS, missing video, unsupported codec) reports the
// original transient FLV error so the session reconnects instead of stopping.
func douyinHLSFallbackResult(hlsWritten int64, hlsErr, flvErr error) error {
	if hlsErr == nil || hlsWritten > 0 {
		return hlsErr
	}
	if site.IsRoundStop(hlsErr) || liveStopReason(hlsErr) == "storage" || site.KindOf(hlsErr) == site.ErrKindStorage {
		return hlsErr
	}
	if errors.Is(hlsErr, context.Canceled) || errors.Is(hlsErr, context.DeadlineExceeded) {
		return hlsErr
	}
	return flvErr
}

// douyinLiveStatusStreamProvider is an optional extension on site.LiveProvider
// implemented by internal/site/douyin.Adapter so live status checks, recording
// starts, and FLV reconnects obtain both room metadata and stream URLs in a
// single live API request instead of 2-3 sequential calls.
type douyinLiveStatusStreamProvider interface {
	CheckLiveStatusWithStream(ctx context.Context, uid string, cachedWebRID string, codecOrder []string) (site.LiveStatus, site.LiveStreamPlan, error)
	SelectLiveStreamWithStatus(ctx context.Context, uid string, roomOrWebRID string, codecOrder []string) (site.LiveStreamPlan, site.LiveStatus, error)
}

// StartDouyinRecording starts an HTTP-FLV live recording into
// <cache_dir>/douyin/<sha256(sec_uid)[:12]>/lives/<room_id>/ with item key douyin:live:<room_id>.
func (m *Manager) StartDouyinRecording(ctx context.Context, uid, roomOrWebRID string) (RoomState, error) {
	return m.startDouyinRecordingWithPlan(ctx, uid, roomOrWebRID, nil, nil)
}

func (m *Manager) startDouyinRecordingWithPlan(
	ctx context.Context,
	uid, roomOrWebRID string,
	prefetchedPlan *site.LiveStreamPlan,
	prefetchedStatus *site.LiveStatus,
) (RoomState, error) {
	uid = strings.TrimSpace(uid)
	target := strings.TrimSpace(roomOrWebRID)
	if uid == "" && target == "" {
		return RoomState{}, &site.Error{Site: site.Douyin, Kind: site.ErrKindBadRequest, Message: "缺少抖音直播间号或主播标识"}
	}

	provider, ok := m.getSiteProvider(site.Douyin)
	if !ok {
		return RoomState{}, &site.Error{Site: site.Douyin, Kind: site.ErrKindUnavailable, Message: "抖音直播服务未初始化"}
	}

	opCtx, cancelOp := m.withManagerContext(ctx)
	defer cancelOp()

	if uid == "" && target != "" {
		m.mu.Lock()
		if st, exists := m.douyinStates["douyin:live:"+target]; exists && st.AccountUID != "" {
			uid = st.AccountUID
			if st.WebRID != "" {
				target = st.WebRID
			}
		} else {
			for _, st := range m.douyinStates {
				if st.WebRID == target || st.RoomIDStr == target {
					uid = st.AccountUID
					break
				}
			}
		}
		m.mu.Unlock()
	}
	if uid != "" {
		if normUID, err := site.NormalizeUID(site.Douyin, uid); err == nil {
			uid = normUID
		}
		if target == "" {
			subAcc := m.findDouyinSubAccount(uid)
			m.mu.Lock()
			target = firstNonEmpty(m.douyinWebRIDHints[uid], firstNonEmpty(subAcc.WebRID, m.douyinRoomHints[uid]))
			m.mu.Unlock()
		}
	}

	startKey := "douyin:start:" + firstNonEmpty(uid, target)
	releaseStart, err := m.acquireStartSlot(opCtx, site.Douyin, startKey)
	if err != nil {
		return RoomState{}, err
	}
	defer releaseStart()

	m.mu.Lock()
	codecOrder := append([]string(nil), m.liveSettings.CodecOrder...)
	m.mu.Unlock()

	cacheRoot := m.lib.CacheDir()
	if err := m.checkStartDiskSpace(cacheRoot, site.Douyin); err != nil {
		return RoomState{}, err
	}

	var (
		plan        site.LiveStreamPlan
		fetchedMeta *site.LiveStatus
	)
	if prefetchedPlan != nil && len(prefetchedPlan.URLs) > 0 && douyinOnAir(prefetchedPlan.Status) {
		plan = *prefetchedPlan
		if prefetchedStatus != nil {
			stCopy := *prefetchedStatus
			fetchedMeta = &stCopy
		}
	} else if combined, hasCombined := provider.(douyinLiveStatusStreamProvider); hasCombined {
		var meta site.LiveStatus
		plan, meta, err = combined.SelectLiveStreamWithStatus(opCtx, uid, target, codecOrder)
		if err != nil {
			return RoomState{}, err
		}
		if meta.RoomID != "" || meta.Title != "" || meta.Uname != "" || meta.Cover != "" || meta.LiveSince > 0 {
			fetchedMeta = &meta
		}
	} else {
		plan, err = provider.SelectLiveStream(opCtx, uid, target, codecOrder)
		if err != nil {
			return RoomState{}, err
		}
	}
	if !douyinOnAir(plan.Status) {
		return RoomState{}, &site.Error{
			Site:    site.Douyin,
			Kind:    site.ErrKindUnavailable,
			Message: "主播当前未开播，仅在直播中时支持录制",
		}
	}
	if !douyinPlanRecordable(plan) {
		return RoomState{}, &site.Error{
			Site:        site.Douyin,
			Kind:        site.ErrKindUnavailable,
			Unsupported: true,
			Message:     "这个直播间缺少可录制的 HTTP-FLV 或 HLS 流，当前版本暂不支持录制",
		}
	}

	roomID := strings.TrimSpace(plan.RoomID)
	if roomID == "" || library.SanitizeFileName(roomID) != roomID {
		return RoomState{}, &site.Error{Site: site.Douyin, Kind: site.ErrKindSchemaChanged, Message: "抖音直播间缺少有效 room_id"}
	}
	secUID, err := site.NormalizeUID(site.Douyin, firstNonEmpty(plan.AccountUID, uid))
	if err != nil {
		return RoomState{}, &site.Error{Site: site.Douyin, Kind: site.ErrKindSchemaChanged, Message: "抖音直播间缺少有效主播 sec_uid"}
	}
	plan.AccountUID = secUID

	releaseRoom, err := m.acquireStartSlot(opCtx, site.Douyin, "douyin:room:"+roomID)
	if err != nil {
		return RoomState{}, err
	}
	defer releaseRoom()

	m.mu.Lock()
	if existingSess := m.douyinSessionLocked(roomID); existingSess != nil {
		st := m.hydrateDouyinStateLocked(m.douyinStates[existingSess.stateKey])
		m.mu.Unlock()
		return st, nil
	}
	m.mu.Unlock()

	subAcc := m.findDouyinSubAccount(secUID)
	// Populate room display metadata from already-fetched status, cache, or fallback CheckLiveStatus.
	var (
		st       RoomState
		okCached bool
	)
	if fetchedMeta != nil {
		if fetchedMeta.AccountUID == "" {
			fetchedMeta.AccountUID = secUID
		}
		st = m.applyDouyinLiveStatus(*fetchedMeta, firstNonEmpty(plan.WebRID, target), subAcc, m.now())
		okCached = st.RoomIDStr == roomID
	} else {
		st, okCached = m.CachedAccountState(site.Douyin, secUID)
	}
	if (!okCached || st.RoomIDStr != roomID || st.Title == "") && fetchedMeta == nil {
		forceFresh := !okCached || st.RoomIDStr != roomID
		if freshSt, cErr := m.checkAccountLiveStatus(opCtx, site.Douyin, secUID, firstNonEmpty(plan.WebRID, target), forceFresh, false); cErr == nil {
			st = freshSt
		}
	}

	m.mu.Lock()
	rawCover := firstNonEmpty(m.douyinRawCovers[secUID], st.Cover)
	m.mu.Unlock()

	now := m.now().UTC()
	liveSince := st.LiveSince
	if liveSince <= 0 {
		liveSince = now.Unix()
	}
	webRID := firstNonEmpty(plan.WebRID, st.WebRID)
	canonicalURL := "https://live.douyin.com/" + firstNonEmpty(webRID, roomID)

	itemDir, err := library.EnsureWithinRoot(cacheRoot, filepath.Join(cacheRoot, "douyin", site.DouyinAuthorDir(secUID), "lives", roomID))
	if err != nil {
		return RoomState{}, err
	}
	itemKey := library.CanonicalItemKey("douyin", "live", roomID)
	var existingMeta library.ItemMetadata
	var exists bool
	var unlockDir func()
	itemDir, existingMeta, exists, unlockDir, err = m.lockItemDirForItem(itemKey, itemDir)
	if err != nil {
		return RoomState{}, err
	}
	dirUnlocked := false
	releaseDir := func() {
		if !dirUnlocked {
			dirUnlocked = true
			unlockDir()
		}
	}
	defer releaseDir()
	if exists && existingMeta.ItemDir != "" {
		itemDir = existingMeta.ItemDir
	}
	if hook := m.testBeforeStartSave; hook != nil {
		hook(itemDir)
	}
	if err := os.MkdirAll(itemDir, 0o700); err != nil {
		return RoomState{}, err
	}

	parsedRoomInt, _ := strconv.ParseInt(roomID, 10, 64)
	title := firstNonEmpty(st.Title, "抖音直播 "+firstNonEmpty(webRID, roomID))
	uname := firstNonEmpty(st.Uname, subAcc.Name)
	face := sanitizeLiveURL(firstNonEmpty(st.Face, subAcc.Face))

	meta := library.ItemMetadata{
		Version:  1,
		ID:       "live:" + roomID,
		Site:     "douyin",
		Kind:     "live",
		Status:   "recording",
		Title:    title,
		URL:      canonicalURL,
		PubTs:    liveSince,
		CachedAt: now.Format(time.RFC3339),
		Author: library.ItemAuthor{
			Site:     "douyin",
			UID:      secUID,
			UniqueID: subAcc.UniqueID,
			Name:     uname,
			Face:     face,
		},
	}
	if exists {
		meta = existingMeta
		meta.Status = "recording"
		if title != "" {
			meta.Title = title
		}
		meta.URL = canonicalURL
		meta.Author.Site = "douyin"
		meta.Author.UID = secUID
		if uname != "" {
			meta.Author.Name = uname
		}
		if face != "" {
			meta.Author.Face = face
		}
	}
	if meta.Live == nil {
		meta.Live = &library.LiveRecordingInfo{
			RoomID:    parsedRoomInt,
			RoomIDStr: roomID,
			WebRID:    webRID,
			LiveSince: liveSince,
			StartedAt: now.Format(time.RFC3339),
		}
	}
	meta.Live.RoomID = parsedRoomInt
	meta.Live.RoomIDStr = roomID
	if webRID != "" {
		meta.Live.WebRID = webRID
	}
	meta.Live.EndedAt, meta.Live.StopReason = "", ""
	meta.Live.Quality = plan.Quality
	meta.Live.QualityName = plan.QualityName
	meta.Live.Codec = plan.Codec
	meta.Live.Source = "manual"
	if site.AutomaticRequestSource(ctx) != "" {
		meta.Live.Source = "auto"
	}

	if m.isMigrationBlocked() {
		return RoomState{}, errLiveMigrationBlocked(site.Douyin)
	}
	savedMeta, err := m.lib.SaveLiveItem(itemDir, meta)
	if err != nil {
		return RoomState{}, err
	}

	transport := plan.Media
	if len(transport.AllowedDomains) == 0 {
		transport = site.DouyinLiveTransport("", false)
	}

	recParent := context.Background()
	if meta.Live.Source == "auto" {
		recParent = site.WithAutomaticRequests(recParent, "live")
	}
	recCtx, recCancel := context.WithCancel(recParent)
	stateKey := "douyin:live:" + roomID
	sess := &recordSession{
		siteID:          string(site.Douyin),
		accountUID:      secUID,
		roomIDStr:       roomID,
		webRID:          webRID,
		stateKey:        stateKey,
		coverURL:        rawCover,
		transport:       transport,
		sessionID:       roomID,
		roomID:          parsedRoomInt,
		uname:           uname,
		face:            face,
		title:           title,
		itemDir:         itemDir,
		itemMeta:        savedMeta,
		cancel:          recCancel,
		doneCh:          make(chan struct{}),
		startedAt:       now,
		reportAt:        now,
		nextPart:        nextPartNumber(savedMeta),
		quality:         plan.Quality,
		qualityName:     plan.QualityName,
		codec:           plan.Codec,
		streamTransport: douyinPlanTransport(plan),
		downgradeHint:   plan.DowngradeHint,
		audioOnly:       plan.AudioOnly,
		previewSupport:  !plan.AudioOnly,
		previewReason:   previewReasonWaitingFirstFragment,
	}
	if plan.AudioOnly {
		sess.previewReason = previewReasonUnsupported
	}
	m.initSessionIncidents(sess)
	if plan.BitrateBps > 0 {
		sess.nominalByteRate = float64(plan.BitrateBps) / 8.0
	}
	seedSessionPriorProgress(sess, savedMeta)

	outState := RoomState{
		Site:              string(site.Douyin),
		AccountUID:        secUID,
		UniqueID:          subAcc.UniqueID,
		RoomID:            parsedRoomInt,
		RoomIDStr:         roomID,
		WebRID:            webRID,
		RoomKey:           stateKey,
		LiveState:         liveStateForPlan(plan),
		Uname:             uname,
		Face:              face,
		Title:             title,
		Cover:             sanitizeLiveURL(rawCover),
		AreaName:          st.AreaName,
		LiveStatus:        1,
		LiveSince:         liveSince,
		Source:            meta.Live.Source,
		StatusText:        douyinLiveStatusText(plan.AudioOnly),
		Quality:           plan.Quality,
		QualityName:       plan.QualityName,
		Codec:             plan.Codec,
		Transport:         douyinPlanTransport(plan),
		DowngradeHint:     plan.DowngradeHint,
		AudioOnly:         plan.AudioOnly,
		Recording:         true,
		RecordSession:     roomID,
		RecordDurationSec: sess.recordedDurationSec(now),
		RecordBytes:       sess.bytesTotal,
		RecordSegments:    len(sess.segments),
		RecordItemDir:     itemDir,
		PreviewSupported:  sess.previewSupport,
		PreviewReason:     sess.previewReason,
		Incidents:         cloneIncidents(sess.incidents),
		UpdatedAt:         now.Format(time.RFC3339),
	}

	m.mu.Lock()
	if m.stopping {
		m.mu.Unlock()
		recCancel()
		return RoomState{}, &site.Error{Site: site.Douyin, Kind: site.ErrKindUnavailable, Message: "应用正在退出，不能开始新的录制"}
	}
	if m.migrationBlocked {
		m.mu.Unlock()
		recCancel()
		return RoomState{}, errLiveMigrationBlocked(site.Douyin)
	}
	if existingSess := m.douyinSessionLocked(roomID); existingSess != nil {
		cur := m.hydrateDouyinStateLocked(m.douyinStates[existingSess.stateKey])
		m.mu.Unlock()
		recCancel()
		return cur, nil
	}
	delete(m.douyinStoppedRooms, roomID)
	m.registerSessionLocked(sess)
	m.douyinStates[stateKey] = outState
	for k, old := range m.douyinStates {
		if k != stateKey && old.AccountUID == secUID && !m.isRoomActivelyRecordingLocked(old.RoomIDStr) {
			delete(m.douyinStates, k)
		}
	}
	m.wg.Add(1)
	m.mu.Unlock()
	releaseDir()

	go m.runDouyinRecordingSession(recCtx, sess, plan, codecOrder)

	if m.onState != nil {
		m.onState(outState)
	}
	return outState, nil
}

// StopDouyinRecording stops an active Douyin live recording by room_id, web_rid, or sec_uid,
// suppressing auto-restart for the remainder of that room_id broadcast.
func (m *Manager) StopDouyinRecording(roomOrUID string) (RoomState, error) {
	target := strings.TrimSpace(roomOrUID)
	if target == "" {
		return RoomState{Site: string(site.Douyin)}, &site.Error{
			Site:    site.Douyin,
			Kind:    site.ErrKindBadRequest,
			Message: "缺少抖音直播间号或主播标识",
		}
	}
	m.mu.Lock()
	sess, roomID := m.findDouyinSessionByTargetLocked(target)
	if roomID != "" {
		m.douyinStoppedRooms[roomID] = true
	}
	if sess != nil && sess.stopReason == "" {
		sess.stopReason = "user_stop"
	}
	finCtx := m.finalizeCtxLocked()
	m.mu.Unlock()

	if sess == nil {
		m.mu.Lock()
		for _, st := range m.douyinStates {
			if st.RoomIDStr == target || st.AccountUID == target || (st.WebRID != "" && st.WebRID == target) || st.RoomKey == target {
				st.Recording = false
				hydrateSessionPreviewFieldsLocked(&st, nil)
				m.mu.Unlock()
				return st, nil
			}
		}
		m.mu.Unlock()
		return RoomState{Site: string(site.Douyin)}, nil
	}

	if err := m.waitSessionStopped(sess, finCtx, site.Douyin); err != nil {
		m.mu.Lock()
		state := m.douyinStates[sess.stateKey]
		m.mu.Unlock()
		return state, err
	}

	// runSessionLoop already wrote the finalized RoomState (including any
	// manifest-save LastError) and emitted onState before closing sess.doneCh.
	m.mu.Lock()
	st := m.douyinStates[sess.stateKey]
	m.mu.Unlock()
	return st, nil
}

func (m *Manager) runDouyinRecordingSession(ctx context.Context, sess *recordSession, initial site.LiveStreamPlan, codecOrder []string) {
	plan := initial
	if len(plan.Media.AllowedDomains) == 0 {
		plan.Media = sess.transport
	}
	provider, _ := m.getSiteProvider(site.Douyin)
	// realOriginTried marks that the current plan's real_origin candidate was
	// already handled; it is reset whenever reconnect installs a fresh plan.
	realOriginTried := false
	var realOriginRetryAt time.Time
	// hlsPreferredUntil is set after the HLS backup line recorded media because
	// no FLV node could be opened.
	var hlsPreferredUntil time.Time

	m.runSessionLoop(ctx, sess, sessionDriver{
		siteID: site.Douyin,
		saveCover: func(ctx context.Context) error {
			return m.saveDouyinLiveCover(ctx, sess, plan.Media)
		},
		prepareStream: func(ctx context.Context, flvConn **activeFLVConn) error {
			ro := plan.RealOrigin
			if realOriginTried || ro == nil || len(ro.URLs) == 0 {
				return nil
			}
			realOriginTried = true
			now := m.now()
			if now.Before(realOriginRetryAt) {
				return nil
			}
			urls := m.orderSessionURLs(sess, ro.URLs)
			leave := sess.enterExternal()
			res := m.probeFLVFirstVideoFrame(ctx, plan.Media, urls[0], realOriginProbeTimeout, realOriginProbeMaxBytes)
			leave()
			if res.err != nil {
				return res.err
			}
			if ctx.Err() != nil {
				if res.conn != nil {
					_ = res.conn.Close()
				}
				return nil
			}
			if res.conn == nil {
				realOriginRetryAt = m.now().Add(realOriginRetryCooldown)
				m.logEvent("INFO", "live real_origin fallback: site=%s room=%s host=%s reason=%s",
					liveLogSite(sess), liveLogRoom(sess), liveLogHost(urls[0]), res.reason)
				return nil
			}
			ok, why := chooseRealOrigin(res.codec, res.width, res.height, plan, codecOrder)
			if !ok {
				_ = res.conn.Close()
				realOriginRetryAt = m.now().Add(realOriginRetryCooldown)
				m.logEvent("INFO", "live real_origin skipped: site=%s room=%s codec=%s size=%dx%d fallback_codec=%s reason=%s",
					liveLogSite(sess), liveLogRoom(sess), res.codec, res.width, res.height, firstNonEmpty(plan.Codec, "-"), why)
				return nil
			}
			m.logEvent("INFO", "live real_origin selected: site=%s room=%s host=%s codec=%s size=%dx%d reason=%s",
				liveLogSite(sess), liveLogRoom(sess), liveLogHost(res.conn.sourceURL), res.codec, res.width, res.height, why)
			plan.Quality = ro.Quality
			plan.QualityName = ro.QualityName
			plan.Codec = firstNonEmpty(res.codec, ro.Codec)
			plan.BitrateBps = ro.BitrateBps
			plan.NominalWidth, plan.NominalHeight = res.width, res.height
			plan.URLs = append([]string(nil), ro.URLs...)
			plan.RealOrigin = nil
			*flvConn = res.conn
			return nil
		},
		currentMeta: func() partStreamMeta {
			return partStreamMeta{
				codec:       plan.Codec,
				quality:     plan.Quality,
				qualityName: plan.QualityName,
				audioOnly:   plan.AudioOnly,
			}
		},
		updateStateMeta: func(pm partStreamMeta) {
			if st, ok := m.douyinStates[sess.stateKey]; ok {
				st.Codec, st.Quality, st.QualityName = pm.codec, pm.quality, pm.qualityName
				st.AudioOnly = pm.audioOnly
				if st.LiveStatus == 1 {
					st.LiveState = site.LiveStateLive
					if pm.audioOnly {
						st.LiveState = site.LiveStateAudioOnly
					}
					st.StatusText = douyinLiveStatusText(pm.audioOnly)
				}
				m.douyinStates[sess.stateKey] = st
			}
		},
		recordPart: func(ctx context.Context, flvConn **activeFLVConn, partPath string, beforeCreatePart func() error) (int64, error) {
			recordHLS := func(urls []string) (int64, error) {
				m.beginSessionPart(sess, sess.nextPart, partPath, string(site.LiveTransportHLSTS))
				return m.recordTransportHLSPart(ctx, sess, plan.Media, m.orderSessionURLs(sess, urls), partPath, beforeCreatePart)
			}
			if plan.Transport == site.LiveTransportHLSTS {
				return recordHLS(plan.URLs)
			}
			if *flvConn == nil && len(plan.HLSURLs) > 0 && m.now().Before(hlsPreferredUntil) {
				return recordHLS(plan.HLSURLs)
			}
			m.beginSessionPart(sess, sess.nextPart, partPath, string(site.LiveTransportHTTPFLV))
			orderedURLs := m.orderSessionURLs(sess, plan.URLs)
			n, err := m.recordFLVPartWithCallback(ctx, sess, plan.Media, orderedURLs, flvConn, partPath, beforeCreatePart)
			if !douyinShouldFallBackToHLS(ctx, n, err, plan, partPath) {
				return n, err
			}
			if *flvConn != nil {
				_ = (*flvConn).Close()
				*flvConn = nil
			}
			m.logEvent("WARN", "live hls_ts fallback: site=%s room=%s kind=%s err=%s",
				liveLogSite(sess), liveLogRoom(sess), firstNonEmpty(site.KindOf(err), "network"), sanitizeLiveError(err))
			hn, hErr := recordHLS(plan.HLSURLs)
			m.mu.Lock()
			hlsWorked := sess.wroteMedia
			m.mu.Unlock()
			if hlsWorked {
				// Keep using the HLS line for a while instead of paying the FLV
				// connect timeouts again on every reconnect.
				hlsPreferredUntil = m.now().Add(douyinHLSPreferWindow)
			}
			return hn, douyinHLSFallbackResult(hn, hErr, err)
		},
		reportStopError: func(ctx context.Context, err error, reason string) {
			if rep, ok := provider.(LiveErrorReporter); ok {
				leave := sess.enterExternal()
				rep.ReportAutomaticError(ctx, err)
				leave()
			}
			if reason == site.ErrKindRiskControl || reason == site.ErrKindRateLimited {
				m.recordSiteAutoStop(site.Douyin, reason)
			}
		},
		reconnect: func(ctx context.Context) (reconnectOutcome, error) {
			if provider == nil {
				return reconnectEnded, nil
			}
			m.mu.Lock()
			curWebRID := sess.webRID
			m.mu.Unlock()

			// Never reuse an expired/disconnected FLV URL; when supported, fetch both
			// room state and fresh stream URLs in a single API call.
			var (
				freshPlan site.LiveStreamPlan
				selErr    error
			)
			if combined, hasCombined := provider.(douyinLiveStatusStreamProvider); hasCombined {
				leave := sess.enterExternal()
				var liveSt site.LiveStatus
				freshPlan, liveSt, selErr = combined.SelectLiveStreamWithStatus(ctx, sess.accountUID, firstNonEmpty(curWebRID, sess.roomIDStr), codecOrder)
				leave()
				if liveSt.WebRID != "" {
					m.mu.Lock()
					sess.webRID = liveSt.WebRID
					curWebRID = liveSt.WebRID
					m.mu.Unlock()
				}
				if liveSt.Status != "" && (!douyinOnAir(liveSt.Status) || (liveSt.RoomID != "" && liveSt.RoomID != sess.roomIDStr)) {
					return reconnectEnded, nil
				}
				if selErr != nil {
					if liveStopReason(selErr) != "" {
						return reconnectStop, selErr
					}
					return reconnectRetry, selErr
				}
			} else {
				leave := sess.enterExternal()
				liveSt, statusErr := provider.CheckLiveStatus(ctx, sess.accountUID, curWebRID)
				leave()
				if statusErr == nil {
					if !douyinOnAir(liveSt.Status) || (liveSt.RoomID != "" && liveSt.RoomID != sess.roomIDStr) {
						return reconnectEnded, nil
					}
					if liveSt.WebRID != "" {
						m.mu.Lock()
						sess.webRID = liveSt.WebRID
						curWebRID = liveSt.WebRID
						m.mu.Unlock()
					}
				} else if liveStopReason(statusErr) != "" {
					return reconnectStop, statusErr
				}

				leave = sess.enterExternal()
				freshPlan, selErr = provider.SelectLiveStream(ctx, sess.accountUID, firstNonEmpty(curWebRID, sess.roomIDStr), codecOrder)
				leave()
				if selErr != nil {
					var sErr *site.Error
					if errors.As(selErr, &sErr) && sErr.Kind == site.ErrKindUnavailable && !sErr.Unsupported {
						// Room went offline right between CheckLiveStatus and SelectLiveStream.
						leave = sess.enterExternal()
						st2, sErr2 := provider.CheckLiveStatus(ctx, sess.accountUID, curWebRID)
						leave()
						if sErr2 == nil && !douyinOnAir(st2.Status) {
							return reconnectEnded, nil
						}
					}
					if liveStopReason(selErr) != "" {
						return reconnectStop, selErr
					}
					return reconnectRetry, selErr
				}
			}
			if len(freshPlan.URLs) > 0 && !douyinPlanRecordable(freshPlan) {
				return reconnectStop, &site.Error{
					Site:    site.Douyin,
					Kind:    site.ErrKindBlocked,
					Message: "直播间已切换为不支持录制的流格式",
				}
			}
			if !douyinOnAir(freshPlan.Status) || len(freshPlan.URLs) == 0 || (freshPlan.RoomID != "" && freshPlan.RoomID != sess.roomIDStr) {
				return reconnectEnded, nil
			}
			if len(freshPlan.Media.AllowedDomains) == 0 {
				freshPlan.Media = sess.transport
			}
			if freshPlan.BitrateBps > 0 {
				m.setSessionNominalBitrateBps(sess, freshPlan.BitrateBps)
			}
			m.mu.Lock()
			sess.downgradeHint = freshPlan.DowngradeHint
			if st, exists := m.douyinStates[sess.stateKey]; exists {
				st.DowngradeHint = freshPlan.DowngradeHint
				m.douyinStates[sess.stateKey] = st
			}
			m.mu.Unlock()
			if freshPlan.AudioOnly != plan.AudioOnly {
				// Voice <-> video switch: the next part is recorded in the new
				// mode; every reconnect starts a new part (DEC-113).
				m.logEvent("INFO", "live mode switch: site=%s room=%s audio_only=%t",
					liveLogSite(sess), liveLogRoom(sess), freshPlan.AudioOnly)
			}
			plan = freshPlan
			realOriginTried = false
			return reconnectOK, nil
		},
		finalizeState: func(reason string, now time.Time) RoomState {
			state := m.douyinStates[sess.stateKey]
			m.populateDouyinStateIdentityLocked(&state, sess)
			state.Recording = false
			state.StopReason = reason
			state.LastError = sess.lastErr
			state.RecordDurationSec = sess.recordedDurationSec(now)
			state.RecordBytes = sess.bytesTotal
			state.RecordSegments = len(sess.segments)
			state.RecordItemDir = sess.itemDir
			state.Incidents = cloneIncidents(sess.incidents)
			if reason == "ended" {
				markDouyinOffline(&state)
				if sess.accountUID != "" {
					delete(m.douyinStatusCache, sess.accountUID)
					if m.douyinRoomHints[sess.accountUID] == sess.roomIDStr {
						delete(m.douyinRoomHints, sess.accountUID)
					}
					m.douyinPrevLive[sess.accountUID] = site.LiveStateOffline
				}
			}
			hydrateSessionPreviewFieldsLocked(&state, nil)
			m.douyinStates[sess.stateKey] = state
			return state
		},
		saveStateLocked: func(state RoomState) {
			m.douyinStates[sess.stateKey] = state
		},
	})
}

func markDouyinOffline(st *RoomState) {
	st.LiveStatus = 0
	st.LiveState = site.LiveStateOffline
	st.StatusText = "未开播"
	st.AudioOnly = false
	st.PreviewSupported = false
	st.PreviewReason = ""
}

func liveStateForPlan(plan site.LiveStreamPlan) string {
	if plan.AudioOnly {
		return site.LiveStateAudioOnly
	}
	return site.LiveStateLive
}

func douyinLiveStatusText(audioOnly bool) string {
	if audioOnly {
		return "语音直播中"
	}
	return "直播中"
}
