package companion

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"trace.invalid/trace/internal/companionapi"
)

const (
	// MobileUpdatesRelDir stores imported or dev-staged mobile APKs inside <DataDir>.
	MobileUpdatesRelDir = "mobile-updates"
	// BundledMobileRelDir stores app-bundled mobile APKs inside <InstallDir>.
	BundledMobileRelDir = "mobile"
	// EnvMobileAPKDir is a dev-only environment variable pointing to an extra APK directory.
	EnvMobileAPKDir = "TRACE_MOBILE_APK_DIR"

	// Sanitized APK source labels exposed to the desktop UI (never local absolute paths).
	APKSourceImported = "imported"
	APKSourceBundled  = "bundled"
	APKSourceEnv      = "env"
)

// MobileAPKStatus is the sanitized summary of the currently hosted mobile APK
// returned in StatusSnapshot for desktop "设置 › 移动端" (DEC-110, NFR-MOB-SEC-003).
// It intentionally excludes all local filesystem paths.
type MobileAPKStatus struct {
	Source      string   `json:"source"` // "imported", "bundled", or "env"
	Channel     string   `json:"channel"`
	PackageName string   `json:"packageName"`
	VersionName string   `json:"versionName"`
	VersionCode int64    `json:"versionCode"`
	MinSDK      int      `json:"minSdk,omitempty"`
	ABIs        []string `json:"abis,omitempty"`
	SizeBytes   int64    `json:"sizeBytes"`
	SHA256      string   `json:"sha256"`
	CertSHA256  string   `json:"certSha256"`
	FileName    string   `json:"fileName"`
	UpdatedAt   string   `json:"updatedAt"`
}

type hostedAPK struct {
	meta      APKMetadata
	source    string
	channel   string
	updatedAt string
	diskPath  string // strictly unexported; never serialized or returned to UI/clients
}

func (h hostedAPK) status() MobileAPKStatus {
	return MobileAPKStatus{
		Source:      h.source,
		Channel:     h.channel,
		PackageName: h.meta.PackageName,
		VersionName: h.meta.VersionName,
		VersionCode: h.meta.VersionCode,
		MinSDK:      h.meta.MinSDK,
		ABIs:        append([]string(nil), h.meta.ABIs...),
		SizeBytes:   h.meta.SizeBytes,
		SHA256:      h.meta.SHA256,
		CertSHA256:  h.meta.CertSHA256,
		FileName:    h.meta.FileName,
		UpdatedAt:   h.updatedAt,
	}
}

func (h hostedAPK) response() companionapi.MobileUpdateResponse {
	return companionapi.MobileUpdateResponse{
		Available:      true,
		Channel:        h.channel,
		PackageName:    h.meta.PackageName,
		VersionName:    h.meta.VersionName,
		VersionCode:    h.meta.VersionCode,
		MinSDK:         h.meta.MinSDK,
		ABIs:           append([]string(nil), h.meta.ABIs...),
		SizeBytes:      h.meta.SizeBytes,
		SHA256:         h.meta.SHA256,
		CertSHA256:     h.meta.CertSHA256,
		FileName:       h.meta.FileName,
		UpdatedAt:      h.updatedAt,
		MinProtocol:    companionapi.ProtocolVersion,
		TargetProtocol: companionapi.ProtocolVersion,
	}
}

type cachedAPKEntry struct {
	size      int64
	modUnixNs int64
	ok        bool
	meta      APKMetadata
}

type apkSourceDir struct {
	source string
	dir    string
}

// mobileUpdateRepo discovers, validates, caches, and manages desktop-hosted
// mobile APKs across priority tiers without blocking Status() or the UI thread.
type mobileUpdateRepo struct {
	dataDir     string
	installDir  string
	channel     string
	expectedPkg string
	supported   bool
	envDirFunc  func() string
	logf        func(format string, args ...any)
	onChange    func()
	onBroadcast func(sha256 string)

	// scanMu serializes filesystem scans, imports, and removals.
	// Lock ordering: scanMu may acquire mu briefly to publish snapshots; mu never acquires scanMu.
	scanMu sync.Mutex
	cache  map[string]cachedAPKEntry

	mu          sync.RWMutex
	current     *hostedAPK
	scanned     bool
	scanPending bool
	scanRunning bool
	scanClosed  bool
	scanDone    chan struct{}
}

type mobileUpdateRepoOptions struct {
	DataDir     string
	InstallDir  string
	Channel     string
	EnvDirFunc  func() string
	Logf        func(format string, args ...any)
	OnChange    func()
	OnBroadcast func(sha256 string)
}

func newMobileUpdateRepo(opt mobileUpdateRepoOptions) *mobileUpdateRepo {
	if opt.Logf == nil {
		opt.Logf = func(string, ...any) {}
	}
	if opt.EnvDirFunc == nil {
		opt.EnvDirFunc = func() string { return os.Getenv(EnvMobileAPKDir) }
	}
	expectedPkg, supported := companionapi.AndroidPackageForChannel(opt.Channel)
	normCh, _ := companionapi.NormalizeChannel(opt.Channel)
	return &mobileUpdateRepo{
		dataDir:     strings.TrimSpace(opt.DataDir),
		installDir:  strings.TrimSpace(opt.InstallDir),
		channel:     normCh,
		expectedPkg: expectedPkg,
		supported:   supported,
		envDirFunc:  opt.EnvDirFunc,
		logf:        opt.Logf,
		onChange:    opt.OnChange,
		onBroadcast: opt.OnBroadcast,
		cache:       make(map[string]cachedAPKEntry),
	}
}

// CachedStatus returns the last scanned APK summary purely from memory without
// touching disk or computing hashes (LESSONS.md #505). If no scan has completed
// yet, it kicks off a non-blocking background scan.
func (r *mobileUpdateRepo) CachedStatus() *MobileAPKStatus {
	if r == nil || !r.supported {
		return nil
	}
	r.mu.RLock()
	cur := r.current
	scanned := r.scanned
	r.mu.RUnlock()
	if !scanned {
		r.TriggerScan()
	}
	if cur == nil {
		return nil
	}
	st := cur.status()
	return &st
}

// TriggerScan schedules an asynchronous background scan, coalescing concurrent
// triggers and never racing with WaitClose (LESSONS.md #505).
func (r *mobileUpdateRepo) TriggerScan() {
	if r == nil || !r.supported {
		return
	}
	r.mu.Lock()
	if r.scanClosed {
		r.mu.Unlock()
		return
	}
	r.scanPending = true
	if r.scanRunning {
		r.mu.Unlock()
		return
	}
	r.scanRunning = true
	done := make(chan struct{})
	r.scanDone = done
	r.mu.Unlock()

	go func() {
		finished := false
		defer func() {
			if !finished {
				r.mu.Lock()
				r.scanRunning = false
				if r.scanDone == done {
					r.scanDone = nil
				}
				close(done)
				r.mu.Unlock()
			}
		}()
		for {
			r.mu.Lock()
			if !r.scanPending || r.scanClosed {
				r.scanPending = false
				r.scanRunning = false
				if r.scanDone == done {
					r.scanDone = nil
				}
				finished = true
				close(done)
				r.mu.Unlock()
				return
			}
			r.scanPending = false
			r.mu.Unlock()

			cur, changed := r.scanNow()
			if changed {
				if r.onChange != nil {
					r.onChange()
				}
				if r.onBroadcast != nil {
					sha := ""
					if cur != nil {
						sha = cur.meta.SHA256
					}
					r.onBroadcast(sha)
				}
			}
		}
	}()
}

// WaitClose marks the background scanner closed and waits for any in-flight scan to exit.
func (r *mobileUpdateRepo) WaitClose() {
	if r == nil {
		return
	}
	for {
		r.mu.Lock()
		r.scanClosed = true
		r.scanPending = false
		if !r.scanRunning || r.scanDone == nil {
			r.mu.Unlock()
			return
		}
		done := r.scanDone
		r.mu.Unlock()
		<-done
	}
}

// Refresh synchronously scans all configured APK sources using the (path, size, mtime)
// cache, notifies UI observers, and broadcasts EventMobileUpdateChanged when the
// selected APK changed.
func (r *mobileUpdateRepo) Refresh() *MobileAPKStatus {
	if r == nil || !r.supported {
		return nil
	}
	cur, changed := r.scanNow()
	if r.onChange != nil {
		r.onChange()
	}
	if changed && r.onBroadcast != nil {
		sha := ""
		if cur != nil {
			sha = cur.meta.SHA256
		}
		r.onBroadcast(sha)
	}
	if cur == nil {
		return nil
	}
	st := cur.status()
	return &st
}

// Resolve returns the currently hosted APK for HTTP API handlers, refreshing
// via the fast (path, size, mtime) cache so external changes (e.g. -stage-dev)
// are picked up immediately without re-hashing unchanged files.
func (r *mobileUpdateRepo) Resolve() (hostedAPK, bool) {
	if r == nil || !r.supported {
		return hostedAPK{}, false
	}
	cur, changed := r.scanNow()
	if changed && r.onChange != nil {
		r.onChange()
	}
	if cur == nil {
		return hostedAPK{}, false
	}
	return *cur, true
}

func (r *mobileUpdateRepo) sourceDirs() []apkSourceDir {
	var dirs []apkSourceDir
	if r.dataDir != "" {
		dirs = append(dirs, apkSourceDir{
			source: APKSourceImported,
			dir:    filepath.Join(r.dataDir, MobileUpdatesRelDir),
		})
	}
	if r.installDir != "" {
		dirs = append(dirs, apkSourceDir{
			source: APKSourceBundled,
			dir:    filepath.Join(r.installDir, BundledMobileRelDir),
		})
	}
	// TRACE_MOBILE_APK_DIR is strictly limited to the dev channel (DEC-110).
	if r.channel == companionapi.ChannelDev && r.envDirFunc != nil {
		if envDir := strings.TrimSpace(r.envDirFunc()); envDir != "" {
			dirs = append(dirs, apkSourceDir{
				source: APKSourceEnv,
				dir:    filepath.Clean(envDir),
			})
		}
	}
	return dirs
}

func (r *mobileUpdateRepo) scanNow() (*hostedAPK, bool) {
	r.scanMu.Lock()
	defer r.scanMu.Unlock()

	livePaths := make(map[string]bool)
	var chosen *hostedAPK

	for _, src := range r.sourceDirs() {
		found := r.scanSourceDirLocked(src, livePaths)
		if found != nil {
			chosen = found
			break
		}
	}

	// Prune stale entries from the inspection cache.
	for path := range r.cache {
		if !livePaths[path] {
			delete(r.cache, path)
		}
	}

	r.mu.Lock()
	prev := r.current
	changed := !sameHostedAPK(prev, chosen)
	r.current = chosen
	r.scanned = true
	r.mu.Unlock()

	return chosen, changed
}

func sameHostedAPK(a, b *hostedAPK) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return a.source == b.source &&
		a.meta.SHA256 == b.meta.SHA256 &&
		a.meta.VersionCode == b.meta.VersionCode &&
		a.meta.VersionName == b.meta.VersionName &&
		a.meta.FileName == b.meta.FileName
}

func (r *mobileUpdateRepo) scanSourceDirLocked(src apkSourceDir, livePaths map[string]bool) *hostedAPK {
	if src.dir == "" {
		return nil
	}
	dinfo, err := os.Lstat(src.dir)
	if err != nil || !dinfo.IsDir() || dinfo.Mode()&os.ModeSymlink != 0 {
		return nil
	}
	entries, err := os.ReadDir(src.dir)
	if err != nil {
		return nil
	}

	var best *hostedAPK
	for _, ent := range entries {
		name := ent.Name()
		if ent.IsDir() || strings.HasPrefix(name, ".") || !strings.EqualFold(filepath.Ext(name), ".apk") {
			continue
		}
		fullPath := filepath.Join(src.dir, name)
		linfo, err := os.Lstat(fullPath)
		if err != nil || linfo.Mode()&os.ModeSymlink != 0 || !linfo.Mode().IsRegular() {
			continue
		}
		if linfo.Size() <= 0 || linfo.Size() > MaxAPKBytes {
			continue
		}
		livePaths[fullPath] = true

		modNs := linfo.ModTime().UnixNano()
		cached, ok := r.cache[fullPath]
		if !ok || cached.size != linfo.Size() || cached.modUnixNs != modNs {
			meta, inspErr := InspectAPK(fullPath)
			if inspErr != nil {
				r.cache[fullPath] = cachedAPKEntry{size: linfo.Size(), modUnixNs: modNs, ok: false}
				continue
			}
			cached = cachedAPKEntry{size: linfo.Size(), modUnixNs: modNs, ok: true, meta: meta}
			r.cache[fullPath] = cached
		}
		if !cached.ok {
			continue
		}
		// Hard channel filter: silently skip APKs belonging to another channel or foreign app.
		if cached.meta.PackageName != r.expectedPkg {
			continue
		}
		cand := &hostedAPK{
			meta:      cached.meta,
			source:    src.source,
			channel:   r.channel,
			updatedAt: cached.meta.ModTime.UTC().Format(time.RFC3339),
			diskPath:  fullPath,
		}
		if best == nil || isBetterAPKCandidate(cand, best) {
			best = cand
		}
	}
	return best
}

func isBetterAPKCandidate(a, b *hostedAPK) bool {
	if a.meta.VersionCode != b.meta.VersionCode {
		return a.meta.VersionCode > b.meta.VersionCode
	}
	if cmp := companionapi.CompareAppVersion(a.meta.VersionName, b.meta.VersionName); cmp != 0 {
		return cmp > 0
	}
	if !a.meta.ModTime.Equal(b.meta.ModTime) {
		return a.meta.ModTime.After(b.meta.ModTime)
	}
	return a.meta.FileName > b.meta.FileName
}

// Import streams srcPath into <DataDir>/mobile-updates/.import-*.tmp, inspects
// and validates its APK structure, signature, and channel match, atomically
// promotes it to a canonical filename, removes older imported APKs, refreshes
// the snapshot, and broadcasts EventMobileUpdateChanged.
func (r *mobileUpdateRepo) Import(srcPath string) (MobileAPKStatus, error) {
	if r == nil || !r.supported {
		return MobileAPKStatus{}, errors.New("当前通道不支持托管手机端安装包")
	}
	srcPath = strings.TrimSpace(srcPath)
	if srcPath == "" {
		return MobileAPKStatus{}, errors.New("请选择要导入的 APK 文件")
	}
	if r.dataDir == "" {
		return MobileAPKStatus{}, errors.New("数据目录未初始化，无法导入安装包")
	}

	// Pre-flight check on source before copying (rejects symlinks, non-regular, >150 MiB).
	linfo, err := os.Lstat(srcPath)
	if err != nil {
		return MobileAPKStatus{}, errors.New("无法读取所选 APK 文件")
	}
	if linfo.Mode()&os.ModeSymlink != 0 {
		return MobileAPKStatus{}, errors.New("不能导入符号链接文件")
	}
	if !linfo.Mode().IsRegular() {
		return MobileAPKStatus{}, errors.New("所选路径不是常规文件")
	}
	if linfo.Size() <= 0 {
		return MobileAPKStatus{}, errors.New("所选 APK 文件为空")
	}
	if linfo.Size() > MaxAPKBytes {
		return MobileAPKStatus{}, fmt.Errorf("所选 APK 文件超过 %d MiB 上限", MaxAPKBytes>>20)
	}

	r.scanMu.Lock()
	defer r.scanMu.Unlock()

	destDir := filepath.Join(r.dataDir, MobileUpdatesRelDir)
	if err := os.MkdirAll(destDir, 0o700); err != nil {
		return MobileAPKStatus{}, errors.New("无法创建手机端安装包存储目录")
	}
	if dinfo, err := os.Lstat(destDir); err != nil || !dinfo.IsDir() || dinfo.Mode()&os.ModeSymlink != 0 {
		return MobileAPKStatus{}, errors.New("手机端安装包存储目录无效")
	}

	tmpPath, err := copyBoundedAPKTemp(srcPath, destDir)
	if err != nil {
		return MobileAPKStatus{}, err
	}
	keepTmp := false
	defer func() {
		if !keepTmp && tmpPath != "" {
			_ = os.Remove(tmpPath)
		}
	}()

	meta, err := InspectAPK(tmpPath)
	if err != nil {
		return MobileAPKStatus{}, err
	}
	if meta.PackageName != r.expectedPkg {
		return MobileAPKStatus{}, channelMismatchAPKError(r.channel, r.expectedPkg, meta.PackageName)
	}

	canonicalName := canonicalMobileAPKName(r.channel, meta.VersionName, meta.VersionCode, meta.SHA256)
	destPath := filepath.Join(destDir, canonicalName)

	// If the exact same canonical APK already exists (identical SHA-256), keep it
	// without failing on Windows file sharing if an active download is reading it.
	if existing, statErr := os.Lstat(destPath); statErr == nil && existing.Mode().IsRegular() {
		if existingMeta, inspErr := InspectAPK(destPath); inspErr == nil && existingMeta.SHA256 == meta.SHA256 {
			_ = os.Remove(tmpPath)
			tmpPath = ""
		} else {
			if err := os.Rename(tmpPath, destPath); err != nil {
				return MobileAPKStatus{}, errors.New("写入手机端安装包失败，请稍后重试")
			}
			keepTmp = true
		}
	} else {
		if err := os.Rename(tmpPath, destPath); err != nil {
			return MobileAPKStatus{}, errors.New("写入手机端安装包失败，请稍后重试")
		}
		keepTmp = true
	}

	// Clean up older imported APKs and stale .import-*.tmp files in mobile-updates/.
	if entries, rErr := os.ReadDir(destDir); rErr == nil {
		for _, ent := range entries {
			name := ent.Name()
			if name == canonicalName || ent.IsDir() {
				continue
			}
			if strings.EqualFold(filepath.Ext(name), ".apk") || strings.HasPrefix(name, ".import-") {
				_ = os.Remove(filepath.Join(destDir, name))
			}
		}
	}

	// Update cache and active snapshot immediately under scanMu.
	finalMeta, err := InspectAPK(destPath)
	if err != nil {
		return MobileAPKStatus{}, err
	}
	if fi, statErr := os.Lstat(destPath); statErr == nil {
		r.cache[destPath] = cachedAPKEntry{
			size:      fi.Size(),
			modUnixNs: fi.ModTime().UnixNano(),
			ok:        true,
			meta:      finalMeta,
		}
	}
	hosted := &hostedAPK{
		meta:      finalMeta,
		source:    APKSourceImported,
		channel:   r.channel,
		updatedAt: finalMeta.ModTime.UTC().Format(time.RFC3339),
		diskPath:  destPath,
	}

	r.mu.Lock()
	r.current = hosted
	r.scanned = true
	r.mu.Unlock()

	r.logf("companion mobile apk imported: channel=%s version=%s code=%d sha256=%s",
		r.channel, finalMeta.VersionName, finalMeta.VersionCode, shortSHA(finalMeta.SHA256))

	if r.onChange != nil {
		r.onChange()
	}
	if r.onBroadcast != nil {
		r.onBroadcast(finalMeta.SHA256)
	}
	return hosted.status(), nil
}

// Pin the directory while enumerating and deleting, even if the path is replaced.
func removeImportedAPKs(dir string) error {
	invalid := errors.New("手机端安装包目录不可用，请检查目录和访问权限")
	info, err := os.Lstat(dir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return invalid
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return invalid
	}
	defer root.Close()
	current, err := root.Stat(".")
	if err != nil || !os.SameFile(info, current) {
		return invalid
	}
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return invalid
	}
	for _, entry := range entries {
		name := entry.Name()
		if !entry.Type().IsRegular() {
			continue
		}
		if !strings.EqualFold(filepath.Ext(name), ".apk") && !(strings.HasPrefix(name, ".import-") && strings.HasSuffix(name, ".tmp")) {
			continue
		}
		if err := root.Remove(name); err != nil && !os.IsNotExist(err) {
			return errors.New("无法移除安装包，请检查访问权限或等待下载完成后重试")
		}
	}
	return nil
}

// RemoveImported deletes APKs stored in <DataDir>/mobile-updates/ and falls back
// to lower-priority sources (bundled/env) if present.
func (r *mobileUpdateRepo) RemoveImported() error {
	if r == nil || !r.supported {
		return errors.New("当前通道不支持托管手机端安装包")
	}
	if r.dataDir == "" {
		return nil
	}

	r.scanMu.Lock()
	removeErr := removeImportedAPKs(filepath.Join(r.dataDir, MobileUpdatesRelDir))
	r.scanMu.Unlock()
	if removeErr != nil {
		r.Refresh()
		return removeErr
	}
	cur, _ := r.scanNow()
	r.logf("companion imported mobile apk removed: channel=%s", r.channel)
	if r.onChange != nil {
		r.onChange()
	}
	if r.onBroadcast != nil {
		sha := ""
		if cur != nil {
			sha = cur.meta.SHA256
		}
		r.onBroadcast(sha)
	}
	return nil
}

func copyBoundedAPKTemp(srcPath, destDir string) (string, error) {
	in, err := os.Open(srcPath)
	if err != nil {
		return "", errors.New("无法打开所选 APK 文件")
	}
	defer in.Close()

	info, err := in.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return "", errors.New("所选路径不是常规文件")
	}
	if info.Size() <= 0 {
		return "", errors.New("所选 APK 文件为空")
	}
	if info.Size() > MaxAPKBytes {
		return "", fmt.Errorf("所选 APK 文件超过 %d MiB 上限", MaxAPKBytes>>20)
	}

	var rnd [8]byte
	_, _ = rand.Read(rnd[:])
	tmpPath := filepath.Join(destDir, ".import-"+hex.EncodeToString(rnd[:])+".tmp")
	out, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return "", errors.New("无法创建临时导入文件")
	}

	buf := make([]byte, 256<<10)
	n, copyErr := io.CopyBuffer(out, io.LimitReader(in, MaxAPKBytes+1), buf)
	if copyErr != nil {
		_ = out.Close()
		_ = os.Remove(tmpPath)
		return "", errors.New("复制安装包文件失败")
	}
	if n > MaxAPKBytes {
		_ = out.Close()
		_ = os.Remove(tmpPath)
		return "", fmt.Errorf("所选 APK 文件超过 %d MiB 上限", MaxAPKBytes>>20)
	}
	if err := out.Sync(); err != nil {
		_ = out.Close()
		_ = os.Remove(tmpPath)
		return "", errors.New("写入安装包文件失败")
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return "", errors.New("关闭安装包临时文件失败")
	}
	return tmpPath, nil
}

func channelMismatchAPKError(channel, expectedPkg, gotPkg string) error {
	switch {
	case channel == companionapi.ChannelStable && gotPkg == companionapi.AndroidPackageDev:
		return fmt.Errorf("通道不匹配：所选安装包为开发版（%s），当前电脑端为正式版（仅允许 %s）", gotPkg, expectedPkg)
	case channel == companionapi.ChannelDev && gotPkg == companionapi.AndroidPackageStable:
		return fmt.Errorf("通道不匹配：所选安装包为正式版（%s），当前电脑端为开发版（仅允许 %s）", gotPkg, expectedPkg)
	default:
		return fmt.Errorf("包名不匹配：该 APK（%s）不是当前通道的 TRACE 移动端安装包（仅允许 %s）", gotPkg, expectedPkg)
	}
}

func canonicalMobileAPKName(channel, versionName string, versionCode int64, sha256Hex string) string {
	slug := "trace"
	if channel == companionapi.ChannelDev {
		slug = "trace-dev"
	}
	var b strings.Builder
	for i := 0; i < len(versionName); i++ {
		c := versionName[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == '-' || c == '_' {
			b.WriteByte(c)
		}
	}
	safeVer := strings.Trim(b.String(), ".-_")
	if safeVer == "" {
		safeVer = "unknown"
	}
	if len(safeVer) > 48 {
		safeVer = safeVer[:48]
	}
	short := shortSHA(sha256Hex)
	if short != "" {
		return fmt.Sprintf("%s-%s-%d-%s.apk", slug, safeVer, versionCode, short)
	}
	return fmt.Sprintf("%s-%s-%d.apk", slug, safeVer, versionCode)
}

func shortSHA(hexStr string) string {
	hexStr = strings.ToLower(strings.TrimSpace(hexStr))
	if len(hexStr) > 8 {
		return hexStr[:8]
	}
	return hexStr
}

func (s *Server) handleMobileUpdateMeta(w http.ResponseWriter, r *http.Request) {
	resp := companionapi.MobileUpdateResponse{
		Available:      false,
		Channel:        s.channel,
		MinProtocol:    companionapi.ProtocolVersion,
		TargetProtocol: companionapi.ProtocolVersion,
	}
	if s.mobileUpdates != nil {
		if apk, ok := s.mobileUpdates.Resolve(); ok {
			resp = apk.response()
		}
	}
	raw, err := json.Marshal(resp)
	if err != nil {
		writeError(w, http.StatusInternalServerError, companionapi.CodeInternal, "无法生成安装包信息", nil)
		return
	}
	raw = append(raw, '\n')
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Length", strconv.Itoa(len(raw)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(raw)
	}
}

func (s *Server) handleMobileUpdateAPK(w http.ResponseWriter, r *http.Request) {
	if s.mobileUpdates == nil {
		writeError(w, http.StatusNotFound, companionapi.CodeNotFound, "电脑端暂无可用的手机端安装包", nil)
		return
	}
	apk, ok := s.mobileUpdates.Resolve()
	if !ok {
		writeError(w, http.StatusNotFound, companionapi.CodeNotFound, "电脑端暂无可用的手机端安装包", nil)
		return
	}

	// Guard against resuming a partial download after the desktop replaced the hosted APK.
	if wantSHA := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("sha256"))); wantSHA != "" && wantSHA != apk.meta.SHA256 {
		writeError(w, http.StatusConflict, companionapi.CodeConflict, "电脑端的手机安装包已更新，请重新获取版本信息后再下载", nil)
		return
	}

	linfo, err := os.Lstat(apk.diskPath)
	if err != nil || linfo.Mode()&os.ModeSymlink != 0 || !linfo.Mode().IsRegular() {
		writeError(w, http.StatusNotFound, companionapi.CodeNotFound, "手机端安装包当前不可访问", nil)
		return
	}
	f, err := os.Open(apk.diskPath)
	if err != nil {
		writeError(w, http.StatusNotFound, companionapi.CodeNotFound, "手机端安装包当前不可读取", nil)
		return
	}
	defer f.Close()

	finfo, err := f.Stat()
	if err != nil || !finfo.Mode().IsRegular() || !os.SameFile(linfo, finfo) {
		writeError(w, http.StatusNotFound, companionapi.CodeNotFound, "手机端安装包当前不可读取", nil)
		return
	}
	if finfo.Size() != apk.meta.SizeBytes || finfo.ModTime().UnixNano() != apk.meta.ModTime.UnixNano() {
		writeError(w, http.StatusConflict, companionapi.CodeConflict, "电脑端的手机安装包已发生变化，请重新获取版本信息后再下载", nil)
		return
	}

	safeName := safeASCIIAPKDownloadName(apk.meta.FileName, apk.channel)
	w.Header().Set("Content-Type", "application/vnd.android.package-archive")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, safeName))
	w.Header().Set(companionapi.HeaderAPKSHA256, apk.meta.SHA256)
	w.Header().Set(companionapi.HeaderAPKVersionCode, strconv.FormatInt(apk.meta.VersionCode, 10))
	w.Header().Set("ETag", fmt.Sprintf(`"%s"`, apk.meta.SHA256))
	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	// APK binaries are already ZIP-compressed and must support byte-accurate Range/If-Range
	// resumption; explicitly never apply gzip Content-Encoding here.
	http.ServeContent(w, r, safeName, apk.meta.ModTime, f)
}

func safeASCIIAPKDownloadName(name, channel string) string {
	base := filepath.Base(strings.TrimSpace(name))
	var b strings.Builder
	for i := 0; i < len(base); i++ {
		c := base[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == '-' || c == '_' {
			b.WriteByte(c)
		}
	}
	clean := strings.Trim(b.String(), ".-_")
	if clean == "" || !strings.HasSuffix(strings.ToLower(clean), ".apk") {
		if channel == companionapi.ChannelDev {
			return "trace-dev.apk"
		}
		return "trace.apk"
	}
	return clean
}
