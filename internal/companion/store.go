// Package companion implements the desktop TRACE mobile companion service:
// LAN/VPN HTTPS listener, TLS 1.3 identity, one-time QR & manual pairing with
// desktop confirmation, device registry (companion.json), read-only & control
// APIs, bounded WebSocket event hub, and MediaPath-whitelisted media/thumbnail
// delivery (docs/design/mobile.md §3–§6). Pure Go, zero MyGo dependency (INV-05).
package companion

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"trace.invalid/trace/internal/companionapi"
	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/storage"
	"trace.invalid/trace/internal/uistate"
)

// On-disk file layout inside <DataDir> (docs/design/mobile.md §3).
const (
	StateFileName     = "companion.json"
	SchemaVersion     = 1
	TLSRelDir         = "companion/tls"
	CertFileName      = "cert.pem"
	KeyFileName       = "key.pem"
	ThumbsCacheRelDir = "cache/companion-thumbs"
)

// ErrDeviceNotFound reports an unknown paired device ID.
var ErrDeviceNotFound = errors.New("companion: 未找到该设备")

// ErrDeviceLimitReached reports that MaxDevices (5) are already paired.
var ErrDeviceLimitReached = errors.New("companion: 已配对设备数量已达上限（5 台），请先移除一台")

// ErrInvalidPositionSite reports an unsupported site filter in SaveHomePosition.
var ErrInvalidPositionSite = errors.New("companion: 不支持的站点筛选")

// DeviceRecord is one paired phone persisted in companion.json.
// TokenHash stores SHA-256 hex of the 32-byte device token; plaintext is never persisted.
type DeviceRecord struct {
	ID            string                          `json:"id"`
	Name          string                          `json:"name"`
	Model         string                          `json:"model,omitempty"`
	Platform      string                          `json:"platform"`
	Channel       string                          `json:"channel"`
	TokenHash     string                          `json:"tokenHash"`
	PairedAt      string                          `json:"pairedAt"`
	LastSeenAt    string                          `json:"lastSeenAt,omitempty"`
	LastAddr      string                          `json:"lastAddr,omitempty"`
	HomePositions map[string]uistate.HomePosition `json:"homePositions,omitempty"`
}

// StateFile is the on-disk JSON schema of <DataDir>/companion.json (version 1).
type StateFile struct {
	Version int            `json:"version"`
	Node    string         `json:"node"`
	Devices []DeviceRecord `json:"devices"`
}

// DeviceSummary is the sanitized desktop-UI representation of a paired device.
// It never exposes TokenHash or any secret.
type DeviceSummary struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Model      string `json:"model,omitempty"`
	Platform   string `json:"platform"`
	Channel    string `json:"channel"`
	PairedAt   string `json:"pairedAt"`
	LastSeenAt string `json:"lastSeenAt,omitempty"`
	LastAddr   string `json:"lastAddr,omitempty"`
	Online     bool   `json:"online"`
}

// Store manages companion.json with atomic writes, 0600 permissions, and corrupt recovery.
// Lock ordering: writeMu (when needed) is always acquired before mu; mu only guards
// in-memory state and is never held across disk I/O so Status() and Authenticate()
// stay non-blocking during fsync.
type Store struct {
	writeMu       sync.Mutex
	mu            sync.RWMutex
	path          string
	nodeID        string
	state         StateFile
	corruptBackup string
	writeJSON     func(path string, v any) error
	touchDirty    bool
	touchFlushing bool
	touchDone     chan struct{}
}

// OpenStore loads or initializes companion.json under dataDir.
// A corrupt JSON file is backed up via storage.BackupCorruptFile and reset to empty (NFR-DATA-001).
// A file with version > SchemaVersion returns storage.NewerDataError without modifying disk.
func OpenStore(dataDir, nodeName string) (*Store, error) {
	node, err := library.LoadOrCreateNode(dataDir, nodeName)
	if err != nil {
		return nil, fmt.Errorf("companion: load node: %w", err)
	}
	path := filepath.Join(dataDir, StateFileName)
	st := &Store{
		path:   path,
		nodeID: node.Node,
		state: StateFile{
			Version: SchemaVersion,
			Node:    node.Node,
			Devices: []DeviceRecord{},
		},
	}

	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return st, nil
	}
	if err != nil {
		return nil, fmt.Errorf("companion: read %s: %w", StateFileName, err)
	}

	var loaded StateFile
	if jErr := json.Unmarshal(raw, &loaded); jErr != nil {
		backup, bErr := storage.BackupCorruptFile(path)
		if bErr != nil {
			return nil, fmt.Errorf("companion: backup corrupt %s: %w", StateFileName, bErr)
		}
		st.corruptBackup = backup
		return st, nil
	}
	if loaded.Version > SchemaVersion {
		return nil, &storage.NewerDataError{
			File:      StateFileName,
			Found:     loaded.Version,
			Supported: SchemaVersion,
		}
	}
	if loaded.Version <= 0 {
		loaded.Version = SchemaVersion
	}
	if strings.TrimSpace(loaded.Node) == "" {
		loaded.Node = node.Node
	}
	loaded.Devices = normalizeDevices(loaded.Devices)
	st.state = loaded
	return st, nil
}

// CorruptBackup returns the backup path if companion.json was recovered from corruption.
func (s *Store) CorruptBackup() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.corruptBackup
}

// NodeID returns this installation's persistent node identifier.
func (s *Store) NodeID() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.nodeID
}

// Devices returns a copy of all paired devices.
func (s *Store) Devices() []DeviceRecord {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]DeviceRecord, len(s.state.Devices))
	for i, d := range s.state.Devices {
		out[i] = cloneDevice(d)
	}
	return out
}

// Count returns the number of paired devices.
func (s *Store) Count() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.state.Devices)
}

// WaitFlush waits for any asynchronous TouchDevice disk flush to complete.
// Safe to call concurrently with TouchDevice.
func (s *Store) WaitFlush() {
	if s == nil {
		return
	}
	for {
		s.mu.RLock()
		if !s.touchFlushing || s.touchDone == nil {
			s.mu.RUnlock()
			return
		}
		done := s.touchDone
		s.mu.RUnlock()
		<-done
	}
}

// AddDevice creates a new paired device record, generates a 32-byte random token,
// stores only its SHA-256 hash in companion.json, and returns the record and plaintext token once.
func (s *Store) AddDevice(name, model, platform, channel, addr string, now time.Time) (DeviceRecord, string, error) {
	ch, ok := companionapi.NormalizeChannel(channel)
	if !ok {
		return DeviceRecord{}, "", fmt.Errorf("companion: invalid channel %q", channel)
	}
	id, err := randomHex(16)
	if err != nil {
		return DeviceRecord{}, "", err
	}
	token, tokenHash, err := generateToken()
	if err != nil {
		return DeviceRecord{}, "", err
	}
	cleanName := sanitizeLabel(name, 64)
	if cleanName == "" {
		cleanName = "Android 手机"
	}
	ts := now.UTC().Format(time.RFC3339)
	rec := DeviceRecord{
		ID:         id,
		Name:       cleanName,
		Model:      sanitizeLabel(model, 64),
		Platform:   sanitizeLabel(platform, 32),
		Channel:    ch,
		TokenHash:  tokenHash,
		PairedAt:   ts,
		LastSeenAt: ts,
		LastAddr:   sanitizeLabel(addr, 64),
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	s.mu.RLock()
	if len(s.state.Devices) >= companionapi.MaxDevices {
		s.mu.RUnlock()
		return DeviceRecord{}, "", ErrDeviceLimitReached
	}
	next := s.cloneStateLocked()
	s.mu.RUnlock()

	next.Devices = append(next.Devices, rec)
	if err := s.persistState(next); err != nil {
		return DeviceRecord{}, "", err
	}

	s.mu.Lock()
	s.commitStateLocked(next)
	s.mu.Unlock()
	return cloneDevice(rec), token, nil
}

// Authenticate verifies a bearer token in constant time across all paired devices.
// Returns the matched device record and true if valid.
func (s *Store) Authenticate(token string) (DeviceRecord, bool) {
	token = strings.TrimSpace(token)
	if token == "" {
		return DeviceRecord{}, false
	}
	gotHash := []byte(HashSecret(token))
	s.mu.RLock()
	defer s.mu.RUnlock()
	matchIdx := -1
	for i, d := range s.state.Devices {
		if len(d.TokenHash) == len(gotHash) && subtle.ConstantTimeCompare([]byte(d.TokenHash), gotHash) == 1 {
			matchIdx = i
		}
	}
	if matchIdx < 0 {
		return DeviceRecord{}, false
	}
	return cloneDevice(s.state.Devices[matchIdx]), true
}

// TouchDevice updates LastSeenAt and LastAddr for deviceID without blocking
// readers or HTTP requests on disk fsync (throttled writes persisted asynchronously).
func (s *Store) TouchDevice(deviceID, addr string, now time.Time) {
	cleanAddr := sanitizeLabel(addr, 64)

	s.mu.RLock()
	needsUpdate := false
	for i := range s.state.Devices {
		if s.state.Devices[i].ID != deviceID {
			continue
		}
		prevSeen, _ := time.Parse(time.RFC3339, s.state.Devices[i].LastSeenAt)
		if cleanAddr != s.state.Devices[i].LastAddr || prevSeen.IsZero() || now.Sub(prevSeen) >= 30*time.Second {
			needsUpdate = true
		}
		break
	}
	s.mu.RUnlock()
	if !needsUpdate {
		return
	}

	s.mu.Lock()
	updated := false
	for i := range s.state.Devices {
		if s.state.Devices[i].ID != deviceID {
			continue
		}
		prevSeen, _ := time.Parse(time.RFC3339, s.state.Devices[i].LastSeenAt)
		// Avoid disk thrashing on every single media/thumbnail request: persist at most once per 30s
		// unless the remote address actually changed.
		if cleanAddr == s.state.Devices[i].LastAddr && !prevSeen.IsZero() && now.Sub(prevSeen) < 30*time.Second {
			s.mu.Unlock()
			return
		}
		s.state.Devices[i].LastSeenAt = now.UTC().Format(time.RFC3339)
		if cleanAddr != "" {
			s.state.Devices[i].LastAddr = cleanAddr
		}
		updated = true
		break
	}
	if !updated {
		s.mu.Unlock()
		return
	}
	s.touchDirty = true
	startFlusher := !s.touchFlushing
	var done chan struct{}
	if startFlusher {
		s.touchFlushing = true
		done = make(chan struct{})
		s.touchDone = done
	}
	s.mu.Unlock()

	if startFlusher {
		go s.runTouchFlusher(done)
	}
}

func (s *Store) runTouchFlusher(done chan struct{}) {
	finished := false
	defer func() {
		if !finished {
			s.mu.Lock()
			s.touchFlushing = false
			if s.touchDone == done {
				s.touchDone = nil
			}
			close(done)
			s.mu.Unlock()
		}
	}()
	for {
		s.writeMu.Lock()
		s.mu.Lock()
		if !s.touchDirty {
			s.touchFlushing = false
			if s.touchDone == done {
				s.touchDone = nil
			}
			finished = true
			close(done)
			s.mu.Unlock()
			s.writeMu.Unlock()
			return
		}
		s.touchDirty = false
		snap := s.cloneStateLocked()
		s.mu.Unlock()

		_ = s.persistState(snap)
		s.writeMu.Unlock()
	}
}

// RenameDevice updates a paired device's display name.
func (s *Store) RenameDevice(deviceID, newName string) (DeviceRecord, error) {
	clean := sanitizeLabel(newName, 64)
	if clean == "" {
		return DeviceRecord{}, errors.New("设备名称不能为空")
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	s.mu.RLock()
	next := s.cloneStateLocked()
	s.mu.RUnlock()

	idx := -1
	for i := range next.Devices {
		if next.Devices[i].ID == deviceID {
			next.Devices[i].Name = clean
			idx = i
			break
		}
	}
	if idx < 0 {
		return DeviceRecord{}, ErrDeviceNotFound
	}
	if err := s.persistState(next); err != nil {
		return DeviceRecord{}, err
	}
	s.mu.Lock()
	s.commitStateLocked(next)
	rec := cloneDevice(next.Devices[idx])
	s.mu.Unlock()
	return rec, nil
}

// RevokeDevice removes a paired device immediately from companion.json.
func (s *Store) RevokeDevice(deviceID string) (DeviceRecord, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	s.mu.RLock()
	next := s.cloneStateLocked()
	s.mu.RUnlock()

	idx := -1
	for i, d := range next.Devices {
		if d.ID == deviceID {
			idx = i
			break
		}
	}
	if idx < 0 {
		return DeviceRecord{}, ErrDeviceNotFound
	}
	removed := cloneDevice(next.Devices[idx])
	filtered := make([]DeviceRecord, 0, len(next.Devices)-1)
	filtered = append(filtered, next.Devices[:idx]...)
	filtered = append(filtered, next.Devices[idx+1:]...)
	next.Devices = filtered
	if err := s.persistState(next); err != nil {
		return DeviceRecord{}, err
	}
	s.mu.Lock()
	s.commitStateLocked(next)
	s.mu.Unlock()
	return removed, nil
}

// ClearDevices removes all paired devices (used on identity reset).
func (s *Store) ClearDevices() error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	s.mu.RLock()
	next := s.cloneStateLocked()
	s.mu.RUnlock()

	next.Devices = []DeviceRecord{}
	if err := s.persistState(next); err != nil {
		return err
	}
	s.mu.Lock()
	s.commitStateLocked(next)
	s.mu.Unlock()
	return nil
}

// HomePositions returns a copy of the saved home positions for deviceID.
func (s *Store) HomePositions(deviceID string) (map[string]companionapi.HomePosition, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, d := range s.state.Devices {
		if d.ID == deviceID {
			out := make(map[string]companionapi.HomePosition, len(d.HomePositions))
			for siteKey, pos := range d.HomePositions {
				out[siteKey] = companionapi.HomePosition{
					Site:     siteKey,
					Key:      pos.Key,
					PubTs:    pos.PubTs,
					OffsetPx: pos.OffsetPx,
				}
			}
			return out, nil
		}
	}
	return nil, ErrDeviceNotFound
}

// SaveHomePosition updates one site filter's home reading position for deviceID.
func (s *Store) SaveHomePosition(deviceID, siteFilter string, pos companionapi.HomePosition) error {
	siteKey := normalizePositionSite(siteFilter)
	if siteKey == "" {
		return ErrInvalidPositionSite
	}
	offset := pos.OffsetPx
	if offset < 0 {
		offset = 0
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	s.mu.RLock()
	next := s.cloneStateLocked()
	s.mu.RUnlock()

	found := false
	for i := range next.Devices {
		if next.Devices[i].ID != deviceID {
			continue
		}
		found = true
		if next.Devices[i].HomePositions == nil {
			next.Devices[i].HomePositions = make(map[string]uistate.HomePosition)
		}
		cleanKey := strings.TrimSpace(pos.Key)
		if cleanKey == "" && pos.PubTs <= 0 {
			delete(next.Devices[i].HomePositions, siteKey)
		} else {
			next.Devices[i].HomePositions[siteKey] = uistate.HomePosition{
				Key:      cleanKey,
				PubTs:    pos.PubTs,
				OffsetPx: offset,
			}
		}
		break
	}
	if !found {
		return ErrDeviceNotFound
	}
	if err := s.persistState(next); err != nil {
		return err
	}
	s.mu.Lock()
	s.commitStateLocked(next)
	s.mu.Unlock()
	return nil
}

func (s *Store) cloneStateLocked() StateFile {
	devs := make([]DeviceRecord, len(s.state.Devices))
	for i, d := range s.state.Devices {
		devs[i] = cloneDevice(d)
	}
	return StateFile{
		Version: SchemaVersion,
		Node:    s.nodeID,
		Devices: devs,
	}
}

// commitStateLocked installs next into s.state while preserving any fresher
// in-memory LastSeenAt/LastAddr written concurrently by TouchDevice.
func (s *Store) commitStateLocked(next StateFile) {
	if len(s.state.Devices) > 0 && len(next.Devices) > 0 {
		liveByID := make(map[string]DeviceRecord, len(s.state.Devices))
		for _, cur := range s.state.Devices {
			liveByID[cur.ID] = cur
		}
		for i := range next.Devices {
			cur, ok := liveByID[next.Devices[i].ID]
			if !ok {
				continue
			}
			curSeen, _ := time.Parse(time.RFC3339, cur.LastSeenAt)
			nextSeen, _ := time.Parse(time.RFC3339, next.Devices[i].LastSeenAt)
			if !curSeen.IsZero() && (nextSeen.IsZero() || curSeen.After(nextSeen)) {
				next.Devices[i].LastSeenAt = cur.LastSeenAt
				if cur.LastAddr != "" {
					next.Devices[i].LastAddr = cur.LastAddr
				}
			} else if !curSeen.IsZero() && !curSeen.Before(nextSeen) && cur.LastAddr != "" {
				next.Devices[i].LastAddr = cur.LastAddr
			}
		}
	}
	s.state = next
}

func (s *Store) persistState(st StateFile) error {
	st.Version = SchemaVersion
	st.Node = s.nodeID
	if st.Devices == nil {
		st.Devices = []DeviceRecord{}
	}
	if s.writeJSON != nil {
		return s.writeJSON(s.path, st)
	}
	return storage.WriteJSONAtomic(s.path, st, 0o600)
}

func normalizeDevices(in []DeviceRecord) []DeviceRecord {
	out := make([]DeviceRecord, 0, len(in))
	seen := make(map[string]bool, len(in))
	for _, d := range in {
		d.ID = strings.TrimSpace(d.ID)
		d.TokenHash = strings.ToLower(strings.TrimSpace(d.TokenHash))
		if d.ID == "" || len(d.TokenHash) != 64 || seen[d.ID] {
			continue
		}
		ch, ok := companionapi.NormalizeChannel(d.Channel)
		if !ok {
			continue
		}
		d.Channel = ch
		seen[d.ID] = true
		d.Name = sanitizeLabel(d.Name, 64)
		if d.Name == "" {
			d.Name = "Android 手机"
		}
		d.Model = sanitizeLabel(d.Model, 64)
		d.Platform = sanitizeLabel(d.Platform, 32)
		if len(d.HomePositions) > 0 {
			clean := make(map[string]uistate.HomePosition, len(d.HomePositions))
			for k, p := range d.HomePositions {
				sk := normalizePositionSite(k)
				if sk == "" || (strings.TrimSpace(p.Key) == "" && p.PubTs <= 0) {
					continue
				}
				if p.OffsetPx < 0 {
					p.OffsetPx = 0
				}
				clean[sk] = p
			}
			d.HomePositions = clean
		}
		out = append(out, d)
		if len(out) >= companionapi.MaxDevices {
			break
		}
	}
	return out
}

func normalizePositionSite(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "all":
		return "all"
	case "bilibili", "douyin", "weibo", "x":
		return strings.ToLower(strings.TrimSpace(raw))
	default:
		return ""
	}
}

func cloneDevice(d DeviceRecord) DeviceRecord {
	d.HomePositions = clonePositions(d.HomePositions)
	return d
}

func clonePositions(in map[string]uistate.HomePosition) map[string]uistate.HomePosition {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]uistate.HomePosition, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// HashSecret returns lowercase hex SHA-256 of a secret token or pairSecret.
func HashSecret(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}

func generateToken() (token, hash string, err error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", "", err
	}
	token = base64.RawURLEncoding.EncodeToString(raw[:])
	return token, HashSecret(token), nil
}

func randomHex(nBytes int) (string, error) {
	buf := make([]byte, nBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func sanitizeLabel(s string, maxRunes int) string {
	s = strings.TrimSpace(s)
	var b strings.Builder
	b.Grow(len(s))
	n := 0
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			continue
		}
		if n >= maxRunes {
			break
		}
		b.WriteRune(r)
		n++
	}
	return strings.TrimSpace(b.String())
}
