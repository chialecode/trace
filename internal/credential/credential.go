package credential

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// Site constants and per-site DPAPI entropy strings.
const (
	SiteBilibili = "bilibili"
	SiteDouyin   = "douyin"
	SiteWeibo    = "weibo"
	SiteX        = "x"

	BilibiliFileName = "bilibili.bin"
	DouyinFileName   = "douyin.bin"
	WeiboFileName    = "weibo.bin"
	XFileName        = "x.bin"

	BilibiliEntropy = "trace:bilibili:credential:v1"
	DouyinEntropy   = "trace:douyin:credential:v1"
	WeiboEntropy    = "trace:weibo:credential:v1"
	XEntropy        = "trace:x:credential:v1"

	// MaxCookieInputBytes is the maximum allowed raw byte length for manual cookie import (64 KiB).
	// Real browser Cookie headers (e.g. Douyin with large dynamic bd_ticket_guard_* fields) can
	// exceed 8 KiB before site-specific cleaning strips dynamic and irrelevant cookies.
	MaxCookieInputBytes = 65536
	// MaxCleanedCookieHeaderBytes is the maximum allowed byte length of the serialized outbound
	// Cookie header after site-specific cleaning (32 KiB), preventing HTTP 431 header rejections.
	MaxCleanedCookieHeaderBytes = 32768
)

// Errors returned by credential operations (never echoing raw secrets).
var (
	ErrInputTooLarge            = errors.New("credential: cookie input exceeds 64 KiB limit")
	ErrCleanedCookieTooLarge    = errors.New("credential: cleaned cookie header exceeds 32 KiB limit")
	ErrInvalidCookieControlChar = errors.New("credential: cookie input contains invalid control characters")
	ErrMissingRequiredKeys      = errors.New("credential: missing required cookie key SESSDATA")
	ErrMissingDouyinSession     = errors.New("credential: missing required cookie key sessionid")
	ErrMissingWeiboSub          = errors.New("credential: missing required cookie key SUB")
	ErrMissingXAuthToken        = errors.New("credential: missing required cookie key auth_token")
	ErrMissingXCT0              = errors.New("credential: missing required cookie key ct0")
	ErrInvalidXCT0              = errors.New("credential: invalid ct0 cookie format")
	ErrInvalidXTWID             = errors.New("credential: invalid twid cookie format")
	ErrNotLoggedIn              = errors.New("credential: no active credential")
	ErrUnknownSite              = errors.New("credential: unsupported site")
)

// AllowedCookieKeys defines the strict whitelist of Bilibili cookie keys stored by TRACE.
// SESSDATA is mandatory; buvid3, buvid4, and b_nut are optional browser fingerprint/device
// cookies preserved when pasted alongside SESSDATA.
var AllowedCookieKeys = []string{
	"SESSDATA",
	"bili_jct",
	"DedeUserID",
	"DedeUserID__ckMd5",
	"sid",
	"buvid3",
	"buvid4",
	"b_nut",
}

var allowedKeyLookup = map[string]string{
	"sessdata":          "SESSDATA",
	"bili_jct":          "bili_jct",
	"dedeuserid":        "DedeUserID",
	"dedeuserid__ckmd5": "DedeUserID__ckMd5",
	"sid":               "sid",
	"buvid3":            "buvid3",
	"buvid4":            "buvid4",
	"b_nut":             "b_nut",
}

var (
	reBiliNamedKV = regexp.MustCompile(
		`(?i)(^|[?&;,:=\s"'(\[{])(SESSDATA|bili_jct|DedeUserID__ckMd5|DedeUserID|buvid3|buvid4|b_nut|ac_time_value|refresh_token)=(\[REDACTED\]|"[^"\r\n]*"|'[^'\r\n]*'|[^&\s;'",)\]}<>]+)`,
	)
	reBiliNamedEncPrefix = regexp.MustCompile(
		`(?i)(^|%3f|%26|%3b|%20|%3d|%3a|%22|%27|[?&;,:=\+\s"'(\[{])(SESSDATA|bili_jct|DedeUserID__ckMd5|DedeUserID|buvid3|buvid4|b_nut|ac_time_value|refresh_token)(%3d)`,
	)
	reBiliNamedJSON = regexp.MustCompile(
		`(?i)("(?:SESSDATA|bili_jct|DedeUserID__ckMd5|DedeUserID|buvid3|buvid4|b_nut|ac_time_value|refresh_token)"\s*:\s*")([^"]+)(")`,
	)
)

// Record is the internal encrypted credential structure persisted in <site>.bin.
// It must NEVER be serialized directly to UI responses or logs.
type Record struct {
	Version                int               `json:"version"`
	Site                   string            `json:"site,omitempty"`
	Cookies                map[string]string `json:"cookies"`
	RefreshToken           string            `json:"refresh_token,omitempty"`
	Source                 string            `json:"source"` // "qr" or "manual"
	UpdatedAt              string            `json:"updatedAt"`
	ObtainedAt             string            `json:"obtained_at,omitempty"`
	RenewedAt              string            `json:"renewed_at,omitempty"`
	LastCheckedAt          string            `json:"lastCheckedAt,omitempty"`
	ConfirmPending         bool              `json:"confirm_pending,omitempty"`
	PendingOldRefreshToken string            `json:"pending_old_refresh_token,omitempty"`
	Mid                    int64             `json:"mid,omitempty"`
	UID                    string            `json:"uid,omitempty"`
	SecUID                 string            `json:"secUid,omitempty"`
	UniqueID               string            `json:"uniqueId,omitempty"`
	Uname                  string            `json:"uname,omitempty"`
	Face                   string            `json:"face,omitempty"`
	State                  string            `json:"state,omitempty"`
	Message                string            `json:"message,omitempty"`
	DouyinGuard            *DouyinGuardState `json:"douyin_guard,omitempty"`
	DouyinWebID            string            `json:"douyinWebId,omitempty"`
}

// Read older encrypted records, while all new writes use the documented keys.
func (r *Record) UnmarshalJSON(raw []byte) error {
	type canonical Record
	var legacy struct {
		*canonical
		RefreshToken   string `json:"refreshToken"`
		ConfirmPending bool   `json:"confirmPending"`
		OldToken       string `json:"pendingOldRefreshToken"`
	}
	legacy.canonical = (*canonical)(r)
	if err := json.Unmarshal(raw, &legacy); err != nil {
		return err
	}
	if r.RefreshToken == "" {
		r.RefreshToken = legacy.RefreshToken
	}
	if legacy.ConfirmPending {
		r.ConfirmPending = true
	}
	if r.PendingOldRefreshToken == "" {
		r.PendingOldRefreshToken = legacy.OldToken
	}
	if r.ObtainedAt == "" {
		r.ObtainedAt = r.UpdatedAt
	}
	return nil
}

// Status is the desensitized account status exposed to the UI and service layer.
type Status struct {
	Site            string `json:"site,omitempty"`
	LoggedIn        bool   `json:"loggedIn"`
	State           string `json:"state"` // "logged_out", "logged_in", "expired", "refresh_failed", "decrypt_failed"
	Source          string `json:"source,omitempty"`
	Mid             int64  `json:"mid,omitempty"`
	UID             string `json:"uid,omitempty"`
	SecUID          string `json:"secUid,omitempty"`
	UniqueID        string `json:"uniqueId,omitempty"`
	Uname           string `json:"uname,omitempty"`
	Face            string `json:"face,omitempty"`
	HasRefreshToken bool   `json:"hasRefreshToken"`
	HasTTWID        bool   `json:"hasTtwid,omitempty"`
	ConfirmPending  bool   `json:"confirmPending,omitempty"`
	UpdatedAt       string `json:"updatedAt,omitempty"`
	LastRenewedAt   string `json:"lastRenewedAt,omitempty"`
	LastCheckedAt   string `json:"lastCheckedAt,omitempty"`
	Message         string `json:"message,omitempty"`
}

// ParseManualCookieInput parses a manual Bilibili Cookie string and optional refresh_token.
// It enforces the 64 KiB raw input limit, filters by AllowedCookieKeys (preserving optional
// buvid3, buvid4, b_nut), requires SESSDATA, enforces the 32 KiB cleaned outbound header limit,
// and never echoes input values in error messages.
func ParseManualCookieInput(rawCookie string, rawRefreshToken string) (map[string]string, string, error) {
	if len(rawCookie) > MaxCookieInputBytes || len(rawRefreshToken) > MaxCookieInputBytes {
		return nil, "", ErrInputTooLarge
	}

	rawPairs := parseRawCookieHeader(rawCookie)
	cookies := FilterCookieMap(rawPairs)
	if cookies["SESSDATA"] == "" {
		return nil, "", ErrMissingRequiredKeys
	}
	if len(formatOrderedCookieHeader(cookies, AllowedCookieKeys)) > MaxCleanedCookieHeaderBytes {
		return nil, "", ErrCleanedCookieTooLarge
	}

	rt := strings.TrimSpace(rawRefreshToken)
	if strings.ContainsAny(rt, " \t\r\n;=") {
		// Reject malformed refresh token strings without echoing them.
		return nil, "", errors.New("credential: invalid refresh_token format")
	}

	return cookies, rt, nil
}

func formatOrderedCookieHeader(cookies map[string]string, orderedKeys []string) string {
	var pairs []string
	for _, k := range orderedKeys {
		if v := cookies[k]; v != "" {
			pairs = append(pairs, k+"="+v)
		}
	}
	return strings.Join(pairs, "; ")
}

func parseRawCookieHeader(rawCookie string) map[string]string {
	cleaned := strings.TrimSpace(rawCookie)
	if strings.HasPrefix(strings.ToLower(cleaned), "cookie:") {
		cleaned = strings.TrimSpace(cleaned[len("cookie:"):])
	}
	cleaned = strings.ReplaceAll(cleaned, "\r", ";")
	cleaned = strings.ReplaceAll(cleaned, "\n", ";")

	pairs := make(map[string]string)
	for _, part := range strings.Split(cleaned, ";") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		eq := strings.IndexByte(part, '=')
		if eq <= 0 {
			continue
		}
		k := strings.TrimSpace(part[:eq])
		v := strings.TrimSpace(part[eq+1:])
		v = strings.Trim(v, `"'`)
		if k == "" || v == "" {
			continue
		}
		pairs[k] = v
	}
	return pairs
}

func isSafeCookieKey(k string) bool {
	return len(k) > 0 && len(k) <= 128 && isValidCookieTokenName(k)
}

func isSafeCookieValue(v string) bool {
	return v != "" && !strings.ContainsAny(v, "\r\n;")
}

// FilterCookieMap filters a map of cookies down to the whitelisted Bilibili keys,
// rejecting empty values and values containing CR/LF/semicolon header delimiters.
func FilterCookieMap(in map[string]string) map[string]string {
	out := make(map[string]string)
	for k, v := range in {
		v = strings.TrimSpace(v)
		if !isSafeCookieValue(v) {
			continue
		}
		if canonicalKey, ok := allowedKeyLookup[strings.ToLower(strings.TrimSpace(k))]; ok {
			out[canonicalKey] = v
		}
	}
	return out
}

// Store manages a single site's DPAPI-encrypted credential file on disk.
type Store struct {
	mu         sync.RWMutex
	site       string
	entropy    []byte
	path       string
	rec        *Record
	lastStatus Status
}

// Open loads the Bilibili DPAPI credential store from path using BilibiliEntropy.
// If decryption or JSON parsing fails, the corrupt file is backed up to <path>.corrupt-<timestamp>
// and the store degrades gracefully to "decrypt_failed" (logged_out) without crashing.
func Open(path string) (*Store, string, error) {
	return openWithConfig(SiteBilibili, []byte(BilibiliEntropy), path)
}

// OpenDouyin loads the Douyin DPAPI credential store from path using DouyinEntropy.
func OpenDouyin(path string) (*Store, string, error) {
	return openWithConfig(SiteDouyin, []byte(DouyinEntropy), path)
}

// OpenWeibo loads the Weibo credential store from path using WeiboEntropy.
func OpenWeibo(path string) (*Store, string, error) {
	return openWithConfig(SiteWeibo, []byte(WeiboEntropy), path)
}

// OpenX loads the X credential store from path using XEntropy.
func OpenX(path string) (*Store, string, error) {
	return openWithConfig(SiteX, []byte(XEntropy), path)
}

// OpenSite loads the credential store for siteID ("bilibili", "douyin", "weibo", or "x") from path.
func OpenSite(siteID string, path string) (*Store, string, error) {
	switch normalizeSiteID(siteID) {
	case SiteBilibili:
		return Open(path)
	case SiteDouyin:
		return OpenDouyin(path)
	case SiteWeibo:
		return OpenWeibo(path)
	case SiteX:
		return OpenX(path)
	default:
		return nil, "", ErrUnknownSite
	}
}

func openWithConfig(siteID string, entropy []byte, path string) (*Store, string, error) {
	s := &Store{
		site:    siteID,
		entropy: append([]byte{}, entropy...),
		path:    path,
		lastStatus: Status{
			Site:     siteID,
			LoggedIn: false,
			State:    "logged_out",
		},
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return s, "", nil
		}
		return nil, "", err
	}

	plain, err := unprotectFor(path, raw, s.entropy)
	if err != nil {
		backup, bErr := backupCorruptFile(path)
		if bErr != nil {
			return nil, "", bErr
		}
		s.lastStatus = Status{
			Site:     siteID,
			LoggedIn: false,
			State:    "decrypt_failed",
			Message:  "凭证无法解密，已备份原文件并降级为未登录状态",
		}
		return s, backup, nil
	}

	var rec Record
	unmarshalErr := json.Unmarshal(plain, &rec)
	for i := range plain {
		plain[i] = 0
	}
	if unmarshalErr != nil {
		backup, bErr := backupCorruptFile(path)
		if bErr != nil {
			return nil, "", bErr
		}
		s.lastStatus = Status{
			Site:     siteID,
			LoggedIn: false,
			State:    "decrypt_failed",
			Message:  "凭证文件损坏，已备份原文件并降级为未登录状态",
		}
		return s, backup, nil
	}

	if rec.Site != "" && normalizeSiteID(rec.Site) != siteID {
		backup, bErr := backupCorruptFile(path)
		if bErr != nil {
			return nil, "", bErr
		}
		s.lastStatus = Status{
			Site:     siteID,
			LoggedIn: false,
			State:    "decrypt_failed",
			Message:  "凭证站点标识不匹配，已备份原文件并降级为未登录状态",
		}
		return s, backup, nil
	}

	rec.Cookies = s.filterCookies(rec.Cookies)
	if !s.hasRequiredCookies(rec.Cookies) {
		s.lastStatus = Status{
			Site:     siteID,
			LoggedIn: false,
			State:    "logged_out",
		}
		return s, "", nil
	}
	if rec.State == "" {
		rec.State = "logged_in"
	}
	s.rec = &rec
	s.lastStatus = s.buildStatus(&rec)
	return s, "", nil
}

// Site returns the site identifier ("bilibili", "douyin", "weibo", or "x") managed by this Store.
func (s *Store) Site() string {
	if s == nil {
		return ""
	}
	return s.site
}

func (s *Store) filterCookies(in map[string]string) map[string]string {
	if s == nil {
		return nil
	}
	switch s.site {
	case SiteBilibili:
		return FilterCookieMap(in)
	case SiteDouyin:
		return CleanDouyinCookieMap(in)
	case SiteWeibo:
		return CleanWeiboCookieMap(in)
	case SiteX:
		return CleanXCookieMap(in)
	default:
		return map[string]string{}
	}
}

func (s *Store) hasRequiredCookies(cookies map[string]string) bool {
	if s == nil {
		return false
	}
	switch s.site {
	case SiteBilibili:
		return cookies["SESSDATA"] != ""
	case SiteDouyin:
		return hasDouyinSession(cookies)
	case SiteWeibo:
		return hasWeiboSession(cookies)
	case SiteX:
		return hasXSession(cookies)
	default:
		return false
	}
}

func (s *Store) orderedCookieKeys() []string {
	if s == nil {
		return nil
	}
	switch s.site {
	case SiteBilibili:
		return AllowedCookieKeys
	case SiteDouyin:
		return AllowedDouyinCookieKeys
	case SiteWeibo:
		return AllowedWeiboCookieKeys
	case SiteX:
		return AllowedXCookieKeys
	default:
		return nil
	}
}

// RenewalInfo summarizes whether automatic cookie renewal is available for a credential store.
type RenewalInfo struct {
	Site      string `json:"site"`
	Available bool   `json:"available"`
	Reason    string `json:"reason,omitempty"`
}

// Renewal reports whether automatic credential renewal is available for this store.
func (s *Store) Renewal() RenewalInfo {
	if s == nil {
		return RenewalInfo{Available: false, Reason: "未登录"}
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	switch s.site {
	case SiteX:
		return RenewalInfo{
			Site:      SiteX,
			Available: false,
			Reason:    XManualRenewalUnavailableReason,
		}
	case SiteWeibo:
		if s.rec != nil && s.rec.Source == "qr" {
			return RenewalInfo{
				Site:      SiteWeibo,
				Available: false,
				Reason:    WeiboQRRenewalUnavailableReason,
			}
		}
		return RenewalInfo{
			Site:      SiteWeibo,
			Available: false,
			Reason:    WeiboManualRenewalUnavailableReason,
		}
	case SiteDouyin:
		return RenewalInfo{
			Site:      SiteDouyin,
			Available: false,
			Reason:    "不可用，粘贴的 Cookie 与浏览器共用会话；过期后请重新粘贴",
		}
	case SiteBilibili:
		if s.rec == nil || !s.isActiveRecordLocked() {
			return RenewalInfo{Site: SiteBilibili, Available: false, Reason: "未登录"}
		}
		if s.rec.Source == "qr" && s.rec.RefreshToken != "" {
			return RenewalInfo{Site: SiteBilibili, Available: true}
		}
		return RenewalInfo{Site: SiteBilibili, Available: false, Reason: WeiboManualRenewalUnavailableReason}
	default:
		return RenewalInfo{Site: s.site, Available: false, Reason: ErrUnknownSite.Error()}
	}
}

// Status returns the desensitized account status.
func (s *Store) Status() Status {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.rec == nil {
		return s.lastStatus
	}
	return s.buildStatus(s.rec)
}

func (s *Store) isActiveRecordLocked() bool {
	if s == nil || s.rec == nil {
		return false
	}
	return s.rec.State != "expired" && s.rec.State != "logged_out" && s.rec.State != "decrypt_failed"
}

func (s *Store) requireSite(want string) error {
	if s.Site() != want {
		return fmt.Errorf("credential: store site %q cannot accept %q operation", s.Site(), want)
	}
	return nil
}

// HasActiveCredential reports whether usable cookies are present.
func (s *Store) HasActiveCredential() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if !s.isActiveRecordLocked() {
		return false
	}
	return s.hasRequiredCookies(s.rec.Cookies)
}

// CookieHeader returns the formatted Cookie header string for outbound site API requests.
// Returns empty string if not logged in or expired.
func (s *Store) CookieHeader() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if !s.isActiveRecordLocked() {
		return ""
	}
	if s.site == SiteDouyin {
		return FormatDouyinCookieHeader(s.rec.Cookies)
	}
	return formatOrderedCookieHeader(s.rec.Cookies, s.orderedCookieKeys())
}

// CookieValue returns a single stored cookie value when active, or empty string if absent/inactive.
func (s *Store) CookieValue(name string) string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if !s.isActiveRecordLocked() {
		return ""
	}
	return s.rec.Cookies[name]
}

// Cookies returns a copy of the stored whitelisted cookies when active, or nil if not logged in or expired.
func (s *Store) Cookies() map[string]string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if !s.isActiveRecordLocked() {
		return nil
	}
	out := make(map[string]string, len(s.rec.Cookies))
	for k, v := range s.rec.Cookies {
		out[k] = v
	}
	return out
}

// CSRF returns the current bili_jct token when active, or empty string if not logged in or expired.
func (s *Store) CSRF() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if !s.isActiveRecordLocked() {
		return ""
	}
	return s.rec.Cookies["bili_jct"]
}

// RefreshState returns the current refresh token and any pending confirmation state.
func (s *Store) RefreshState() (refreshToken string, confirmPending bool, pendingOldRefreshToken string) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.rec == nil {
		return "", false, ""
	}
	return s.rec.RefreshToken, s.rec.ConfirmPending, s.rec.PendingOldRefreshToken
}

// SaveManual validates and saves manually imported Bilibili cookies and optional refresh_token.
func (s *Store) SaveManual(rawCookie, rawRefreshToken string) (Status, error) {
	cookies, rt, err := ParseManualCookieInput(rawCookie, rawRefreshToken)
	if err != nil {
		return Status{}, err
	}
	return s.SaveVerifiedManual(cookies, rt, 0, "", "")
}

// SaveVerifiedManual saves already-validated manual Bilibili cookies and profile metadata.
func (s *Store) SaveVerifiedManual(cookies map[string]string, refreshToken string, mid int64, uname, face string) (Status, error) {
	if err := s.requireSite(SiteBilibili); err != nil {
		return Status{}, err
	}
	filtered := FilterCookieMap(cookies)
	if filtered["SESSDATA"] == "" {
		return Status{}, ErrMissingRequiredKeys
	}
	now := time.Now().UTC().Format(time.RFC3339)
	rec := &Record{
		Version:       1,
		Cookies:       filtered,
		RefreshToken:  strings.TrimSpace(refreshToken),
		Source:        "manual",
		UpdatedAt:     now,
		ObtainedAt:    now,
		LastCheckedAt: now,
		Mid:           mid,
		Uname:         uname,
		Face:          face,
		State:         "logged_in",
	}
	if err := s.saveRecord(rec); err != nil {
		return Status{}, err
	}
	return s.Status(), nil
}

// MarkChecked updates LastCheckedAt on the active credential without changing cookies.
func (s *Store) MarkChecked() (Status, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.rec == nil {
		return s.lastStatus, ErrNotLoggedIn
	}
	next := s.cloneRecord(s.rec)
	next.LastCheckedAt = time.Now().UTC().Format(time.RFC3339)
	if err := s.persistRecordLocked(next); err != nil {
		return s.buildStatus(s.rec), err
	}
	return s.buildStatus(s.rec), nil
}

// SaveQR saves Bilibili credentials obtained from QR code login.
func (s *Store) SaveQR(cookies map[string]string, refreshToken string, mid int64, uname, face string) (Status, error) {
	if err := s.requireSite(SiteBilibili); err != nil {
		return Status{}, err
	}
	filtered := FilterCookieMap(cookies)
	if filtered["SESSDATA"] == "" || filtered["bili_jct"] == "" {
		return Status{}, ErrMissingRequiredKeys
	}
	now := time.Now().UTC().Format(time.RFC3339)
	rec := &Record{
		Version:       1,
		Cookies:       filtered,
		RefreshToken:  strings.TrimSpace(refreshToken),
		Source:        "qr",
		UpdatedAt:     now,
		ObtainedAt:    now,
		LastCheckedAt: now,
		Mid:           mid,
		Uname:         uname,
		Face:          face,
		State:         "logged_in",
	}
	if err := s.saveRecord(rec); err != nil {
		return Status{}, err
	}
	return s.Status(), nil
}

// UpdateProfile updates the cached Bilibili account profile (mid, uname, face) and state.
func (s *Store) UpdateProfile(mid int64, uname, face string) (Status, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.rec == nil {
		return s.lastStatus, ErrNotLoggedIn
	}
	now := time.Now().UTC().Format(time.RFC3339)
	next := s.cloneRecord(s.rec)
	if mid > 0 {
		next.Mid = mid
	}
	if uname != "" {
		next.Uname = uname
	}
	if face != "" {
		next.Face = face
	}
	next.LastCheckedAt = now
	next.State = "logged_in"
	next.Message = ""
	if err := s.persistRecordLocked(next); err != nil {
		return s.buildStatus(s.rec), err
	}
	return s.buildStatus(s.rec), nil
}

// MarkState updates the credential state ("logged_in", "expired", "refresh_failed") and message.
func (s *Store) MarkState(state, message string) (Status, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.rec == nil {
		s.lastStatus.State = state
		s.lastStatus.Message = message
		return s.lastStatus, nil
	}
	next := s.cloneRecord(s.rec)
	next.State = state
	next.Message = message
	next.LastCheckedAt = time.Now().UTC().Format(time.RFC3339)
	if err := s.persistRecordLocked(next); err != nil {
		if state == "expired" {
			s.rec = next
			return s.buildStatus(next), err
		}
		return s.buildStatus(s.rec), err
	}
	return s.buildStatus(s.rec), nil
}

// MarkPushed records that the credential was pushed by the desktop to the
// remote (source "remote_push"): it keeps no refresh token and is never
// renewed there (DEC-062 ③).
func (s *Store) MarkPushed(source string) (Status, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.rec == nil {
		return s.lastStatus, ErrNotLoggedIn
	}
	next := s.cloneRecord(s.rec)
	next.Source = source
	next.RefreshToken = ""
	next.ConfirmPending = false
	next.PendingOldRefreshToken = ""
	if err := s.persistRecordLocked(next); err != nil {
		return s.buildStatus(s.rec), err
	}
	return s.buildStatus(s.rec), nil
}

// CommitRefreshStep4 atomically saves new cookies and newRefreshToken after cookie/refresh succeeds,
// while recording confirmPending=true and pendingOldRefreshToken=oldRefreshToken until confirm/refresh completes.
func (s *Store) CommitRefreshStep4(newCookies map[string]string, newRefreshToken, oldRefreshToken string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.rec == nil {
		return ErrNotLoggedIn
	}
	if s.rec.Source != "qr" || s.rec.RefreshToken != oldRefreshToken || s.rec.State == "expired" {
		return ErrNotLoggedIn
	}
	next := s.cloneRecord(s.rec)
	filtered := FilterCookieMap(newCookies)
	for k, v := range filtered {
		next.Cookies[k] = v
	}
	if next.Cookies["SESSDATA"] == "" || next.Cookies["bili_jct"] == "" {
		return ErrMissingRequiredKeys
	}
	next.RefreshToken = strings.TrimSpace(newRefreshToken)
	next.ConfirmPending = true
	next.PendingOldRefreshToken = strings.TrimSpace(oldRefreshToken)
	next.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	next.RenewedAt = next.UpdatedAt
	next.State = "logged_in"
	next.Message = ""
	return s.persistRecordLocked(next)
}

// CompleteRefreshStep5 clears confirmPending and pendingOldRefreshToken after confirm/refresh succeeds.
func (s *Store) CompleteRefreshStep5() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.rec == nil {
		return ErrNotLoggedIn
	}
	next := s.cloneRecord(s.rec)
	next.ConfirmPending = false
	next.PendingOldRefreshToken = ""
	next.LastCheckedAt = time.Now().UTC().Format(time.RFC3339)
	next.State = "logged_in"
	next.Message = ""
	return s.persistRecordLocked(next)
}

// Clear removes the credential file from disk and resets memory state to logged_out.
func (s *Store) Clear() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.Remove(s.path); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("credential: remove file: %w", err)
	}
	s.rec = nil
	s.lastStatus = Status{
		Site:     s.Site(),
		LoggedIn: false,
		State:    "logged_out",
	}
	return nil
}

// ExtractSetCookies extracts whitelisted Bilibili cookies from HTTP Set-Cookie headers.
func ExtractSetCookies(headers []*http.Cookie) map[string]string {
	raw := make(map[string]string, len(headers))
	for _, c := range headers {
		if c == nil || c.Value == "" {
			continue
		}
		raw[c.Name] = c.Value
	}
	return FilterCookieMap(raw)
}

func appendSecretVariants(dst []string, raw string) []string {
	if len(raw) < 4 {
		return dst
	}
	dst = append(dst, raw)
	if esc := url.QueryEscape(raw); esc != raw && len(esc) >= 4 {
		dst = append(dst, esc)
	}
	if unesc, err := url.QueryUnescape(raw); err == nil && unesc != raw && len(unesc) >= 4 {
		dst = append(dst, unesc)
	}
	return dst
}

func (s *Store) collectSecrets() []string {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.rec == nil {
		return nil
	}
	seen := make(map[string]struct{}, len(s.rec.Cookies)*2)
	var secrets []string
	for k, v := range s.rec.Cookies {
		secrets = appendCookieSecretVariants(seen, secrets, s.site, k, v)
	}
	addRawSecret := func(raw string) {
		for _, v := range appendSecretVariants(nil, raw) {
			if _, exists := seen[v]; exists || strings.Contains("[REDACTED]", v) {
				continue
			}
			seen[v] = struct{}{}
			secrets = append(secrets, v)
		}
	}
	addRawSecret(s.rec.RefreshToken)
	addRawSecret(s.rec.PendingOldRefreshToken)
	if g := s.rec.DouyinGuard; g != nil {
		addRawSecret(g.PrivateKeyPKCS8)
		addRawSecret(g.PublicKeySEC1)
		addRawSecret(g.Ticket)
		addRawSecret(g.TsSign)
		addRawSecret(g.ClientCert)
	}
	return secrets
}

// isKnownNonSecretCookieKey reports cookie keys that carry only UI, viewport,
// hardware, preference, or login-timestamp metadata (e.g. Douyin dy_swidth /
// dy_sheight retained for BrowserProfile.WithCookieHardware) and must never
// enter raw substring redaction.
func isKnownNonSecretCookieKey(key string) bool {
	switch strings.ToLower(strings.TrimSpace(key)) {
	case "is_staff_user",
		"login_time",
		"dy_swidth",
		"dy_sheight",
		"device_web_cpu_core",
		"device_web_memory_size",
		"xg_device_score",
		"isdouyinactive",
		"live_use_vvc",
		"hevc_supported",
		"home_can_add_dy_2_desktop",
		"live_can_add_dy_2_desktop",
		"download_guide",
		"publish_badge_show_info",
		"selftabreddotlasttime",
		"self_tab_red_dot_last_time",
		"volume_info",
		"stream_recommend_feed_params",
		"stream_player_status_params",
		"pwa2",
		"store-region",
		"store-region-src",
		"passport_fe_beating_status",
		"strategyabtestkey",
		"forceupdatefromversion",
		"mlogin",
		"lang",
		"locale",
		"theme",
		"night_mode":
		return true
	default:
		return false
	}
}

func isSensitiveCookieKey(site, key string) bool {
	lower := strings.ToLower(strings.TrimSpace(key))
	if lower == "" || isKnownNonSecretCookieKey(lower) {
		return false
	}
	switch site {
	case SiteBilibili:
		switch lower {
		case "sessdata", "bili_jct", "dedeuserid", "dedeuserid__ckmd5", "sid", "buvid3", "buvid4", "b_nut":
			return true
		}
		return false
	case SiteDouyin:
		return isDouyinSensitiveCookieKey(lower)
	case SiteWeibo:
		switch lower {
		case "sub", "subp", "alf", "alc", "scf", "wbpsess", "xsrf-token", "ssologinstate", "suhb", "pc_token", "_t_wm":
			return true
		}
		return false
	case SiteX:
		switch lower {
		case "auth_token", "ct0", "twid", "guest_id", "kdt":
			return true
		}
		return false
	default:
		return false
	}
}

func isNonSecretLiteral(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "true", "false", "null", "none", "undefined", "[redacted]":
		return true
	default:
		return false
	}
}

// unwrapCookieValueForClassification trims whitespace/quotes and decodes percent
// escapes (via PathUnescape so Base64 '+' characters are preserved) before
// trimming quotes again (e.g. Douyin "%22false%22" or "%221%22").
func unwrapCookieValueForClassification(raw string) string {
	s := trimMatchingQuotes(strings.TrimSpace(raw))
	if unesc, err := url.PathUnescape(s); err == nil {
		s = trimMatchingQuotes(strings.TrimSpace(unesc))
	}
	return s
}

func isAllASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func hasASCIILetter(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
			return true
		}
	}
	return false
}

func isDimensionString(s string) bool {
	sep := strings.IndexAny(s, "xX*")
	if sep <= 0 || sep >= len(s)-1 {
		return false
	}
	return isAllASCIIDigits(s[:sep]) && isAllASCIIDigits(s[sep+1:])
}

func isJSONStructured(s string) bool {
	return len(s) >= 2 && ((s[0] == '{' && s[len(s)-1] == '}') || (s[0] == '[' && s[len(s)-1] == ']'))
}

// trimVersionPrefix strips a leading dotted numeric version prefix such as
// "1.0.0-" (e.g. Douyin sid_ucp_v1 / ssid_ucp_v1 "1.0.0-<token>").
func trimVersionPrefix(s string) (string, bool) {
	dash := strings.IndexByte(s, '-')
	if dash < 3 || dash >= len(s)-1 {
		return "", false
	}
	prefix := s[:dash]
	dots := 0
	prevDot := true
	for i := 0; i < len(prefix); i++ {
		c := prefix[i]
		if c == '.' {
			if prevDot {
				return "", false
			}
			dots++
			prevDot = true
		} else if c >= '0' && c <= '9' {
			prevDot = false
		} else {
			return "", false
		}
	}
	if dots == 0 || prevDot {
		return "", false
	}
	return s[dash+1:], true
}

// isOpaqueExtendedCookieSecret classifies an unclassified extended cookie's
// unwrapped value (possible on Douyin, which retains non-blacklisted browser
// cookies). Short numeric/UI/version/date/JSON preference values return false
// so they do not corrupt ordinary log IDs or counters, while opaque tokens
// (e.g. future gateway/session cookies) still enter raw substring redaction.
func isOpaqueExtendedCookieSecret(core string) bool {
	if len(core) < 8 || isNonSecretLiteral(core) || isDimensionString(core) {
		return false
	}
	if _, err := time.Parse(time.RFC3339, core); err == nil {
		return false
	}
	if isJSONStructured(core) {
		return false
	}
	var hasLower, hasUpper, hasDigit bool
	for i := 0; i < len(core); i++ {
		c := core[i]
		switch {
		case c >= 'a' && c <= 'z':
			hasLower = true
		case c >= 'A' && c <= 'Z':
			hasUpper = true
		case c >= '0' && c <= '9':
			hasDigit = true
		}
	}
	if !hasLower && !hasUpper {
		return false
	}
	if hasDigit {
		return true
	}
	return (hasLower && hasUpper && len(core) >= 16) || len(core) >= 24
}

func shouldCollectCookieSecret(site, key, val string) bool {
	trimmed := strings.TrimSpace(val)
	if len(trimmed) < 4 || isKnownNonSecretCookieKey(key) {
		return false
	}
	core := unwrapCookieValueForClassification(trimmed)
	if len(core) < 4 || isNonSecretLiteral(core) {
		return false
	}
	if isAllASCIIDigits(core) && len(core) < 8 {
		return false
	}
	if isSensitiveCookieKey(site, key) {
		return true
	}
	return isOpaqueExtendedCookieSecret(core)
}

func appendCompositeSubTokens(add func(string), sensitiveKey bool, core string) {
	if isJSONStructured(core) {
		return
	}
	addSub := func(sub string, minLen int) {
		sub = strings.TrimSpace(sub)
		if len(sub) < minLen || strings.ContainsAny(sub, " \t\r\n") {
			return
		}
		if strings.HasSuffix(strings.ToUpper(sub), "GMT") {
			return
		}
		if isNonSecretLiteral(sub) || isAllASCIIDigits(sub) || isDimensionString(sub) || !hasASCIILetter(sub) {
			return
		}
		add(sub)
		if esc := url.QueryEscape(sub); esc != sub {
			add(esc)
		}
	}
	if after, ok := trimVersionPrefix(core); ok {
		addSub(after, 6)
	}
	if strings.Contains(core, "|") {
		for _, seg := range strings.Split(core, "|") {
			addSub(seg, 8)
		}
		return
	}
	if sensitiveKey && strings.Contains(core, ",") {
		for _, seg := range strings.Split(core, ",") {
			addSub(seg, 8)
		}
	}
}

func appendCookieSecretVariants(seen map[string]struct{}, dst []string, site, key, raw string) []string {
	if !shouldCollectCookieSecret(site, key, raw) {
		return dst
	}
	trimmed := strings.TrimSpace(raw)
	core := unwrapCookieValueForClassification(trimmed)
	add := func(cand string) {
		cand = strings.TrimSpace(cand)
		if len(cand) < 4 || strings.Contains("[REDACTED]", cand) {
			return
		}
		candCore := unwrapCookieValueForClassification(cand)
		if len(candCore) < 4 || isNonSecretLiteral(candCore) || (isAllASCIIDigits(candCore) && len(candCore) < 8) {
			return
		}
		if _, exists := seen[cand]; exists {
			return
		}
		seen[cand] = struct{}{}
		dst = append(dst, cand)
	}

	add(trimmed)
	if esc := url.QueryEscape(trimmed); esc != trimmed {
		add(esc)
	}
	if unesc, err := url.QueryUnescape(trimmed); err == nil && unesc != trimmed {
		add(unesc)
	}
	if core != trimmed {
		add(core)
	}
	appendCompositeSubTokens(add, isSensitiveCookieKey(site, key), core)
	return dst
}

// RedactString replaces any stored cookie secrets or refresh tokens present in in with [REDACTED].
// It also scrubs Bilibili, Douyin, Weibo, and X sensitive cookie/auth fields so pasted or transient values never leak.
func (s *Store) RedactString(in string) string {
	if in == "" {
		return ""
	}
	out := redactWithSecrets(in, s.collectSecrets())
	if s == nil || s.site == SiteBilibili {
		out = redactBilibiliSensitiveFields(out)
	}
	if s == nil || s.site == SiteDouyin {
		out = redactDouyinSensitiveFields(out)
	}
	if s != nil && s.site == SiteWeibo {
		out = redactWeiboSensitiveFields(out)
	}
	return redactXSensitiveFields(out)
}

func redactBilibiliSensitiveFields(in string) string {
	if in == "" {
		return ""
	}
	out := reBiliNamedKV.ReplaceAllStringFunc(in, func(m string) string {
		sub := reBiliNamedKV.FindStringSubmatch(m)
		if len(sub) != 4 {
			return m
		}
		masked, changed := redactQuotedOrRawValue(sub[3])
		if !changed {
			return m
		}
		return sub[1] + sub[2] + "=" + masked
	})
	out = redactEncodedKVByPrefix(out, reBiliNamedEncPrefix, nil)
	out = reBiliNamedJSON.ReplaceAllStringFunc(out, func(m string) string {
		sub := reBiliNamedJSON.FindStringSubmatch(m)
		if len(sub) != 4 || sub[2] == "[REDACTED]" {
			return m
		}
		return sub[1] + "[REDACTED]" + sub[3]
	})
	return out
}

func redactWithSecrets(in string, secrets []string) string {
	if in == "" || len(secrets) == 0 {
		return in
	}
	sort.Slice(secrets, func(i, j int) bool {
		if len(secrets[i]) != len(secrets[j]) {
			return len(secrets[i]) > len(secrets[j])
		}
		return secrets[i] < secrets[j]
	})
	out := in
	for _, sec := range secrets {
		out = strings.ReplaceAll(out, sec, "[REDACTED]")
	}
	return out
}

func (s *Store) saveRecord(rec *Record) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.persistRecordLocked(rec)
}

func (s *Store) cloneRecord(rec *Record) *Record {
	next := *rec
	next.Cookies = s.filterCookies(rec.Cookies)
	if rec.DouyinGuard != nil {
		g := *rec.DouyinGuard
		next.DouyinGuard = &g
	}
	return &next
}

func (s *Store) persistRecordLocked(next *Record) error {
	plain, err := json.Marshal(next)
	if err != nil {
		return fmt.Errorf("credential: marshal record: %w", err)
	}
	entropy := s.entropy
	if len(entropy) == 0 {
		return ErrUnknownSite
	}
	cipherData, err := protectFor(s.path, plain, entropy)
	for i := range plain {
		plain[i] = 0
	}
	if err != nil {
		return err
	}
	if err := writeFileAtomic(s.path, cipherData, 0o600); err != nil {
		return err
	}
	s.rec = next
	s.lastStatus = s.buildStatus(next)
	return nil
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".trace-cred-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	_ = os.Chmod(tmpName, perm)
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}

func backupCorruptFile(path string) (string, error) {
	ts := time.Now().UTC().Format("20060102T150405.000Z")
	backup := fmt.Sprintf("%s.corrupt-%s", path, ts)
	for i := 1; i < 100; i++ {
		if _, err := os.Stat(backup); os.IsNotExist(err) {
			break
		}
		backup = fmt.Sprintf("%s.corrupt-%s-%d", path, ts, i)
	}
	if err := os.Rename(path, backup); err != nil {
		return "", err
	}
	return backup, nil
}

func (s *Store) buildStatus(rec *Record) Status {
	siteID := s.Site()
	if rec == nil {
		return Status{
			Site:     siteID,
			LoggedIn: false,
			State:    "logged_out",
		}
	}
	state := rec.State
	if state == "" {
		state = "logged_in"
	}
	loggedIn := state == "logged_in" || state == "refresh_failed" || state == "unknown"
	return Status{
		Site:            siteID,
		LoggedIn:        loggedIn,
		State:           state,
		Source:          rec.Source,
		Mid:             rec.Mid,
		UID:             rec.UID,
		SecUID:          rec.SecUID,
		UniqueID:        rec.UniqueID,
		Uname:           rec.Uname,
		Face:            rec.Face,
		HasRefreshToken: rec.RefreshToken != "",
		HasTTWID:        rec.Cookies["ttwid"] != "",
		ConfirmPending:  rec.ConfirmPending,
		UpdatedAt:       rec.UpdatedAt,
		LastRenewedAt:   rec.RenewedAt,
		LastCheckedAt:   rec.LastCheckedAt,
		Message:         rec.Message,
	}
}
