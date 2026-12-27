package live

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/site"
)

// StartXRecording records one explicit video Broadcast. X automatic polling is
// deliberately absent. The HLS recorder and manifest lifecycle are shared with
// the other sites.
func (m *Manager) StartXRecording(ctx context.Context, broadcastID string) (RoomState, error) {
	broadcastID = strings.TrimSpace(broadcastID)
	if broadcastID == "" {
		return RoomState{Site: string(site.X)}, &site.Error{Site: site.X, Kind: site.ErrKindBadRequest, Message: "缺少 X Broadcast 标识"}
	}
	provider, ok := m.getSiteProvider(site.X)
	if !ok {
		return RoomState{Site: string(site.X)}, &site.Error{Site: site.X, Kind: site.ErrKindUnavailable, Message: "X 直播服务未初始化"}
	}
	opCtx, cancelOp := m.withManagerContext(ctx)
	defer cancelOp()
	plan, err := provider.SelectLiveStream(opCtx, broadcastID, broadcastID, m.liveSettings.CodecOrder)
	if err != nil {
		return RoomState{Site: string(site.X), RoomIDStr: broadcastID}, err
	}
	if plan.Transport != site.LiveTransportHLSTS || len(plan.URLs) == 0 {
		return RoomState{Site: string(site.X), RoomIDStr: broadcastID}, &site.Error{Site: site.X, Kind: site.ErrKindUnavailable, Unsupported: true, Message: "X Broadcast 没有可录制的 HLS 流"}
	}
	if err := m.checkStartDiskSpace(m.lib.CacheDir(), site.X); err != nil {
		return RoomState{}, err
	}
	stateKey := "x:live:" + broadcastID
	m.mu.Lock()
	for _, sess := range m.sessions {
		if sess != nil && sess.stateKey == stateKey {
			st, _ := m.xStates[stateKey]
			m.mu.Unlock()
			return st, nil
		}
	}
	m.mu.Unlock()
	now := m.now().UTC()
	uid := strings.TrimSpace(plan.AccountUID)
	h := sha256.Sum256([]byte(firstNonEmpty(uid, broadcastID)))
	authorDir := hex.EncodeToString(h[:6])
	itemDir, err := library.EnsureWithinRoot(m.lib.CacheDir(), filepath.Join(m.lib.CacheDir(), "x", authorDir, "lives", library.SanitizeFileName(broadcastID)))
	if err != nil {
		return RoomState{}, err
	}
	itemKey := library.CanonicalItemKey("x", "live", broadcastID)
	itemDir, existing, exists, unlockDir, err := m.lockItemDirForItem(itemKey, itemDir)
	if err != nil {
		return RoomState{}, err
	}
	var releaseOnce sync.Once
	releaseDir := func() { releaseOnce.Do(unlockDir) }
	defer releaseDir()
	if err := os.MkdirAll(itemDir, 0o700); err != nil {
		return RoomState{}, err
	}
	meta := library.ItemMetadata{Version: 1, ID: "live:" + broadcastID, ItemKey: itemKey, Site: "x", Kind: "live", RawID: broadcastID, Status: "recording", Title: "X Broadcast " + broadcastID, URL: "https://x.com/i/broadcasts/" + broadcastID, PubTs: now.Unix(), CachedAt: now.Format(time.RFC3339), Author: library.ItemAuthor{Site: "x", UID: uid}}
	if exists {
		meta = existing
		meta.Status = "recording"
	}
	if meta.Live == nil {
		meta.Live = &library.LiveRecordingInfo{RoomIDStr: broadcastID, LiveSince: now.Unix(), StartedAt: now.Format(time.RFC3339), Source: "manual"}
	}
	meta.Live.RoomIDStr, meta.Live.Codec, meta.Live.Quality, meta.Live.QualityName = broadcastID, plan.Codec, plan.Quality, plan.QualityName
	saved, err := m.lib.SaveLiveItem(itemDir, meta)
	if err != nil {
		return RoomState{}, err
	}
	recCtx, cancel := context.WithCancel(context.Background())
	sess := &recordSession{siteID: string(site.X), accountUID: uid, roomIDStr: broadcastID, stateKey: stateKey, sessionID: broadcastID, itemDir: itemDir, itemMeta: saved, cancel: cancel, doneCh: make(chan struct{}), startedAt: now, reportAt: now, nextPart: nextPartNumber(saved), transport: plan.Media, title: meta.Title, quality: plan.Quality, qualityName: plan.QualityName, codec: plan.Codec, streamTransport: string(site.LiveTransportHLSTS), previewSupport: true, previewReason: previewReasonWaitingFirstFragment}
	m.initSessionIncidents(sess)
	m.mu.Lock()
	m.registerSessionLocked(sess)
	st := RoomState{Site: string(site.X), AccountUID: uid, RoomIDStr: broadcastID, RoomKey: stateKey, LiveState: site.LiveStateLive, LiveStatus: 1, Title: meta.Title, Recording: true, RecordSession: broadcastID, RecordItemDir: itemDir, Quality: plan.Quality, QualityName: plan.QualityName, Codec: plan.Codec, Transport: string(site.LiveTransportHLSTS), PreviewSupported: true, PreviewReason: sess.previewReason, UpdatedAt: now.Format(time.RFC3339)}
	m.xStates[stateKey] = st
	m.wg.Add(1)
	m.mu.Unlock()
	releaseDir()
	go m.runXRecordingSession(recCtx, sess, plan)
	if m.onState != nil {
		m.onState(st)
	}
	return st, nil
}

func (m *Manager) runXRecordingSession(ctx context.Context, sess *recordSession, initial site.LiveStreamPlan) {
	plan := initial
	m.runSessionLoop(ctx, sess, sessionDriver{siteID: site.X, currentMeta: func() partStreamMeta {
		return partStreamMeta{codec: plan.Codec, quality: plan.Quality, qualityName: plan.QualityName}
	}, recordPart: func(ctx context.Context, _ **activeFLVConn, partPath string, before func() error) (int64, error) {
		m.beginSessionPart(sess, sess.nextPart, partPath, string(site.LiveTransportHLSTS))
		return m.recordTransportHLSPart(ctx, sess, plan.Media, m.orderSessionURLs(sess, plan.URLs), partPath, before)
	}, finalizeState: func(reason string, now time.Time) RoomState {
		st := m.xStates[sess.stateKey]
		st.Recording = false
		st.LiveStatus = 0
		st.LiveState = site.LiveStateOffline
		st.StopReason = reason
		st.UpdatedAt = now.Format(time.RFC3339)
		m.xStates[sess.stateKey] = st
		return st
	}, saveStateLocked: func(st RoomState) { m.xStates[sess.stateKey] = st }, reportStopError: func(_ context.Context, _ error, _ string) {}})
}

func (m *Manager) StopXRecording(broadcastID string) (RoomState, error) {
	target := strings.TrimSpace(broadcastID)
	m.mu.Lock()
	var sess *recordSession
	var st RoomState
	for key, candidate := range m.sessions {
		if key.site == site.X && (key.roomKey == target || candidate.stateKey == target || candidate.roomIDStr == target) {
			sess = candidate
			st = m.xStates[candidate.stateKey]
			break
		}
	}
	m.mu.Unlock()
	if sess == nil {
		return st, nil
	}
	if sess.cancel != nil {
		sess.cancel()
	}
	return st, nil
}
