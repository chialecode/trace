package live

import (
	"context"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"trace.invalid/trace/internal/site"
)

// sessionKey uniquely identifies an active recording session across all sites
// in Manager.sessions.
type sessionKey struct {
	site    site.ID
	roomKey string
}

func (k sessionKey) valid() bool {
	return k.site != "" && k.roomKey != ""
}

func bilibiliSessionKey(roomID int64) sessionKey {
	if roomID <= 0 {
		return sessionKey{}
	}
	return sessionKey{
		site:    site.Bilibili,
		roomKey: strconv.FormatInt(roomID, 10),
	}
}

func douyinSessionKey(roomID string) sessionKey {
	roomID = strings.TrimSpace(roomID)
	if roomID == "" {
		return sessionKey{}
	}
	return sessionKey{
		site:    site.Douyin,
		roomKey: roomID,
	}
}

func (sess *recordSession) key() sessionKey {
	if sess == nil {
		return sessionKey{}
	}
	if strings.EqualFold(strings.TrimSpace(sess.siteID), string(site.Douyin)) {
		return douyinSessionKey(sess.roomIDStr)
	}
	if sess.roomID > 0 {
		return bilibiliSessionKey(sess.roomID)
	}
	siteID := site.ID(strings.ToLower(strings.TrimSpace(sess.siteID)))
	if siteID == "" {
		siteID = site.Bilibili
	}
	return sessionKey{
		site:    siteID,
		roomKey: strings.TrimSpace(sess.roomIDStr),
	}
}

// liveDirCoord consolidates all per-itemDir lifecycle coordination state under
// one canonical directory object stored in Manager.dirCoords (guarded by m.mu).
//
// Strict lock hierarchy across internal/live:
//
//	liveDirCoord.commitMu -> recordSession.saveMu -> Manager.mu
//
// Never acquire commitMu while holding Manager.mu or recordSession.saveMu.
type liveDirCoord struct {
	dirKey string

	// commitMu serializes short manifest read-modify-save and session
	// registration/unregistration sections for this canonical itemDir.
	// Never held across network I/O or MP4 conversion.
	commitMu   sync.Mutex
	commitRefs int // active holder + waiting goroutines (guarded by m.mu)

	activeSession   *recordSession              // currently active recording session for this itemDir (guarded by m.mu)
	ownedParts      map[string]struct{}         // pending part filenames created by activeSession (guarded by m.mu)
	convertingCount int                         // active finalizeLivePart conversions targeting this itemDir (guarded by m.mu)
	recovering      bool                        // exclusive orphan recovery / stale temp sweep active (guarded by m.mu)
	stagedParts     map[string]*stagedPartTrack // cleanLiveDirKey(partPath) -> staged byte accounting (guarded by m.mu)
	// siteID remembers the site of the last session bound to this itemDir so
	// post-session conversions/staging stay attributed to that site (guarded by m.mu).
	siteID site.ID
}

func canonicalDirCoordKey(dir string) string {
	key := cleanLiveDirKey(dir)
	if key == "" || key == "." {
		return ""
	}
	return key
}

func (c *liveDirCoord) isIdleLocked() bool {
	if c == nil {
		return true
	}
	return c.commitRefs == 0 &&
		c.activeSession == nil &&
		len(c.ownedParts) == 0 &&
		c.convertingCount == 0 &&
		!c.recovering &&
		len(c.stagedParts) == 0
}

// hasActiveWorkLocked reports whether this directory currently has an active
// recording session or an in-flight MP4 conversion targeting it.
func (c *liveDirCoord) hasActiveWorkLocked() bool {
	if c == nil {
		return false
	}
	return c.activeSession != nil || c.convertingCount > 0
}

func (c *liveDirCoord) markPartOwnedLocked(pending string) {
	if c == nil {
		return
	}
	key := cleanPendingPartKey(pending)
	if key == "" {
		return
	}
	if c.ownedParts == nil {
		c.ownedParts = make(map[string]struct{})
	}
	c.ownedParts[key] = struct{}{}
}

func (c *liveDirCoord) unmarkPartOwnedLocked(pending string) {
	if c == nil || c.ownedParts == nil {
		return
	}
	delete(c.ownedParts, cleanPendingPartKey(pending))
}

func (c *liveDirCoord) isPartOwnedLocked(pending string) bool {
	if c == nil || len(c.ownedParts) == 0 {
		return false
	}
	_, ok := c.ownedParts[cleanPendingPartKey(pending)]
	return ok
}

func (m *Manager) dirCoordLocked(dir string) *liveDirCoord {
	key := canonicalDirCoordKey(dir)
	if key == "" || m.dirCoords == nil {
		return nil
	}
	return m.dirCoords[key]
}

func (m *Manager) getOrCreateDirCoordLocked(dir string) *liveDirCoord {
	key := canonicalDirCoordKey(dir)
	if key == "" {
		return nil
	}
	if m.dirCoords == nil {
		m.dirCoords = make(map[string]*liveDirCoord)
	}
	if coord, ok := m.dirCoords[key]; ok {
		return coord
	}
	coord := &liveDirCoord{dirKey: key}
	m.dirCoords[key] = coord
	return coord
}

func (m *Manager) pruneDirCoordLocked(coord *liveDirCoord) {
	if coord == nil || m.dirCoords == nil {
		return
	}
	if coord.isIdleLocked() && m.dirCoords[coord.dirKey] == coord {
		delete(m.dirCoords, coord.dirKey)
	}
}

func (m *Manager) hasBusyDirCoordLocked() bool {
	for _, coord := range m.dirCoords {
		if coord != nil && !coord.isIdleLocked() {
			return true
		}
	}
	return false
}

// registerSessionLocked registers sess in the unified sessions map and binds
// it to its canonical itemDir coordinator (when itemDir is non-empty).
func (m *Manager) registerSessionLocked(sess *recordSession) {
	if sess == nil {
		return
	}
	key := sess.key()
	if key.valid() {
		if m.sessions == nil {
			m.sessions = make(map[sessionKey]*recordSession)
		}
		if prev := m.sessions[key]; prev != nil && prev != sess {
			if prevCoord := m.dirCoordLocked(prev.itemDir); prevCoord != nil && prevCoord.activeSession == prev {
				prevCoord.activeSession = nil
				prevCoord.ownedParts = nil
				m.pruneDirCoordLocked(prevCoord)
			}
		}
		m.sessions[key] = sess
	}
	if coord := m.getOrCreateDirCoordLocked(sess.itemDir); coord != nil {
		coord.activeSession = sess
		if key.site != "" {
			coord.siteID = key.site
		}
	}
}

// unregisterSessionLocked removes sess from the unified sessions map and
// releases its activeSession/ownedParts binding on its liveDirCoord, pruning
// the coordinator if it becomes idle.
func (m *Manager) unregisterSessionLocked(sess *recordSession) {
	if sess == nil {
		return
	}
	key := sess.key()
	if key.valid() && m.sessions != nil && m.sessions[key] == sess {
		delete(m.sessions, key)
	}
	if coord := m.dirCoordLocked(sess.itemDir); coord != nil {
		if coord.activeSession == sess {
			coord.activeSession = nil
			coord.ownedParts = nil
		} else if coord.activeSession == nil {
			// White-box callers that run runSessionLoop without registering
			// sess in m.sessions still release any owned parts on exit.
			coord.ownedParts = nil
		}
		m.pruneDirCoordLocked(coord)
	}
}

func (m *Manager) unregisterSession(sess *recordSession) {
	if sess == nil {
		return
	}
	m.mu.Lock()
	m.unregisterSessionLocked(sess)
	m.mu.Unlock()
}

func (m *Manager) bilibiliSessionLocked(roomID int64) *recordSession {
	key := bilibiliSessionKey(roomID)
	if !key.valid() || m.sessions == nil {
		return nil
	}
	return m.sessions[key]
}

func (m *Manager) douyinSessionLocked(roomID string) *recordSession {
	key := douyinSessionKey(roomID)
	if !key.valid() || m.sessions == nil {
		return nil
	}
	return m.sessions[key]
}

func (m *Manager) findBilibiliSessionByUIDLocked(uid int64) *recordSession {
	if uid <= 0 {
		return nil
	}
	for key, sess := range m.sessions {
		if key.site == site.Bilibili && sess != nil && sess.uid == uid {
			return sess
		}
	}
	return nil
}

func (m *Manager) findDouyinSessionByUIDLocked(uid string) *recordSession {
	if uid == "" {
		return nil
	}
	for key, sess := range m.sessions {
		if key.site == site.Douyin && sess != nil && sess.accountUID == uid {
			return sess
		}
	}
	return nil
}

func (m *Manager) findDouyinSessionByTargetLocked(target string) (*recordSession, string) {
	target = strings.TrimSpace(target)
	if target == "" {
		return nil, ""
	}
	if sess := m.douyinSessionLocked(target); sess != nil {
		return sess, firstNonEmpty(sess.roomIDStr, target)
	}
	for key, sess := range m.sessions {
		if key.site != site.Douyin || sess == nil {
			continue
		}
		if sess.accountUID == target || (sess.webRID != "" && sess.webRID == target) || sess.stateKey == target {
			return sess, key.roomKey
		}
	}
	return nil, ""
}

func (m *Manager) waitSessionStopped(sess *recordSession, finCtx context.Context, siteID site.ID) error {
	if sess == nil {
		return nil
	}
	if sess.cancel != nil {
		sess.cancel()
	}
	select {
	case <-sess.doneCh:
		return nil
	case <-finCtx.Done():
		return &site.Error{Site: siteID, Kind: site.ErrKindStorage, Message: "录制收尾已到时间上限，临时片段会在下次启动时恢复"}
	}
}

func (m *Manager) activeSessionForDirLocked(dir string) *recordSession {
	coord := m.dirCoordLocked(dir)
	if coord == nil {
		return nil
	}
	return coord.activeSession
}

func (m *Manager) activeSessionForDir(dir string) *recordSession {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.activeSessionForDirLocked(dir)
}

func (m *Manager) markDirPartOwnedLocked(itemDir, pending string) {
	if cleanPendingPartKey(pending) == "" {
		return
	}
	if coord := m.getOrCreateDirCoordLocked(itemDir); coord != nil {
		coord.markPartOwnedLocked(pending)
	}
}

func (m *Manager) unmarkDirPartOwnedLocked(itemDir, pending string) {
	if coord := m.dirCoordLocked(itemDir); coord != nil {
		coord.unmarkPartOwnedLocked(pending)
		m.pruneDirCoordLocked(coord)
	}
}

func (m *Manager) isDirPartOwnedLocked(itemDir, pending string) bool {
	return m.dirCoordLocked(itemDir).isPartOwnedLocked(pending)
}

// lockItemDirCommit acquires the per-itemDir commitMu used only for short
// manifest read-modify-save and session registration/unregistration sections
// (never held across network I/O or MP4 conversion).
// Strict lock order: liveDirCoord.commitMu -> sess.saveMu -> m.mu.
func (m *Manager) lockItemDirCommit(itemDir string) func() {
	m.mu.Lock()
	coord := m.getOrCreateDirCoordLocked(itemDir)
	if coord == nil {
		m.mu.Unlock()
		return func() {}
	}
	coord.commitRefs++
	m.mu.Unlock()

	coord.commitMu.Lock()
	var once sync.Once
	return func() {
		once.Do(func() {
			coord.commitMu.Unlock()
			m.mu.Lock()
			coord.commitRefs--
			m.pruneDirCoordLocked(coord)
			m.mu.Unlock()
		})
	}
}

func (m *Manager) beginConvertingDir(dir string) func() {
	m.mu.Lock()
	coord := m.getOrCreateDirCoordLocked(dir)
	if coord == nil {
		m.mu.Unlock()
		return func() {}
	}
	coord.convertingCount++
	m.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			m.mu.Lock()
			if coord.convertingCount > 0 {
				coord.convertingCount--
			}
			m.pruneDirCoordLocked(coord)
			m.mu.Unlock()
		})
	}
}

func (m *Manager) acquireRecoverDirLocked(dir string) (*liveDirCoord, bool) {
	if m.migrationBlocked {
		return nil, false
	}
	coord := m.getOrCreateDirCoordLocked(dir)
	if coord == nil || coord.recovering {
		return nil, false
	}
	coord.recovering = true
	return coord, true
}

func (m *Manager) releaseRecoverDir(coord *liveDirCoord) {
	if coord == nil {
		return
	}
	m.mu.Lock()
	coord.recovering = false
	m.pruneDirCoordLocked(coord)
	m.mu.Unlock()
}

func (m *Manager) acquireRecoverDir(dir string) (func(), bool) {
	m.mu.Lock()
	coord, ok := m.acquireRecoverDirLocked(dir)
	m.mu.Unlock()
	if !ok {
		return nil, false
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			m.releaseRecoverDir(coord)
		})
	}, true
}

func (m *Manager) findStagedPartCoordLocked(partKey string) (*liveDirCoord, *stagedPartTrack) {
	if partKey == "" || len(m.dirCoords) == 0 {
		return nil, nil
	}
	for _, coord := range m.dirCoords {
		if coord == nil || len(coord.stagedParts) == 0 {
			continue
		}
		if tr, ok := coord.stagedParts[partKey]; ok {
			return coord, tr
		}
	}
	return nil, nil
}

func (m *Manager) registerStagedPart(partPath, destDir, destVolKey string) {
	partKey := canonicalDirCoordKey(partPath)
	if partKey == "" {
		return
	}
	coordDir := destDir
	if canonicalDirCoordKey(coordDir) == "" {
		coordDir = filepath.Dir(partPath)
	}
	targetDirKey := canonicalDirCoordKey(coordDir)
	if targetDirKey == "" {
		return
	}

	m.mu.Lock()
	if prevCoord, _ := m.findStagedPartCoordLocked(partKey); prevCoord != nil && prevCoord.dirKey != targetDirKey {
		delete(prevCoord.stagedParts, partKey)
		m.pruneDirCoordLocked(prevCoord)
	}
	coord := m.getOrCreateDirCoordLocked(coordDir)
	if coord != nil {
		if coord.stagedParts == nil {
			coord.stagedParts = make(map[string]*stagedPartTrack)
		}
		coord.stagedParts[partKey] = &stagedPartTrack{
			partPath:   filepath.Clean(partPath),
			destDir:    filepath.Clean(destDir),
			destVolKey: destVolKey,
		}
	}
	m.mu.Unlock()
}

func (m *Manager) isTrackedStagedPartLocked(partPath string) bool {
	partKey := canonicalDirCoordKey(partPath)
	if partKey == "" {
		return false
	}
	_, tr := m.findStagedPartCoordLocked(partKey)
	return tr != nil
}

func (m *Manager) isTrackedStagedPart(partPath string) bool {
	m.mu.Lock()
	ok := m.isTrackedStagedPartLocked(partPath)
	m.mu.Unlock()
	return ok
}

func (m *Manager) updateStagedPartBytesForDirLocked(itemDir, partPath string, bytes int64) {
	if bytes < 0 {
		return
	}
	partKey := canonicalDirCoordKey(partPath)
	if partKey == "" {
		return
	}
	if coord := m.dirCoordLocked(itemDir); coord != nil && len(coord.stagedParts) > 0 {
		if tr, ok := coord.stagedParts[partKey]; ok {
			tr.bytes = bytes
			return
		}
	}
	if _, tr := m.findStagedPartCoordLocked(partKey); tr != nil {
		tr.bytes = bytes
	}
}

func (m *Manager) updateStagedPartBytesLocked(partPath string, bytes int64) {
	m.updateStagedPartBytesForDirLocked("", partPath, bytes)
}

func (m *Manager) updateStagedPartBytes(partPath string, bytes int64) {
	m.mu.Lock()
	m.updateStagedPartBytesLocked(partPath, bytes)
	m.mu.Unlock()
}

func (m *Manager) unregisterStagedPart(partPath string) {
	partKey := canonicalDirCoordKey(partPath)
	if partKey == "" {
		return
	}
	m.mu.Lock()
	if coord, _ := m.findStagedPartCoordLocked(partKey); coord != nil {
		delete(coord.stagedParts, partKey)
		m.pruneDirCoordLocked(coord)
	}
	m.mu.Unlock()
}

func (m *Manager) trackedStagedPartCountLocked() int {
	total := 0
	for _, coord := range m.dirCoords {
		if coord != nil {
			total += len(coord.stagedParts)
		}
	}
	return total
}

func (m *Manager) hasTrackedStagedPartsLocked() bool {
	for _, coord := range m.dirCoords {
		if coord != nil && len(coord.stagedParts) > 0 {
			return true
		}
	}
	return false
}
