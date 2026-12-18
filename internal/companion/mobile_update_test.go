package companion

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"trace.invalid/trace/internal/appdirs"
	"trace.invalid/trace/internal/companionapi"
	"trace.invalid/trace/internal/service"
)

func TestRemoveImportedRejectsReplacedDirectory(t *testing.T) {
	data, other := t.TempDir(), t.TempDir()
	dest := filepath.Join(data, MobileUpdatesRelDir)
	repo := newMobileUpdateRepo(mobileUpdateRepoOptions{DataDir: data, Channel: companionapi.ChannelDev})
	if err := os.WriteFile(dest, []byte("file"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := repo.RemoveImported(); err == nil {
		t.Fatal("invalid directory reported success")
	}
	if err := os.Remove(dest); err != nil {
		t.Fatal(err)
	}
	keep := filepath.Join(other, "keep.apk")
	if err := os.WriteFile(keep, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, dest); err != nil {
		t.Skipf("directory symlinks unavailable: %v", err)
	}
	if err := repo.RemoveImported(); err == nil {
		t.Fatal("followed directory link")
	}
	if _, err := os.Stat(keep); err != nil {
		t.Fatal(err)
	}
}

func TestMobileUpdateRepoPriorityFilteringImportRemoveAndPathSentinel(t *testing.T) {
	root := t.TempDir()
	const sentinel = "SENTINEL_LOCAL_DIR_98765"
	dataDir := filepath.Join(root, sentinel+"_data")
	installDir := filepath.Join(root, sentinel+"_install")
	envDir := filepath.Join(root, sentinel+"_env")
	srcDir := filepath.Join(root, sentinel+"_imports")

	// Prepare env APK (priority 3, dev only), bundled APK (priority 2), and cross-channel APK.
	buildSyntheticAPKFile(t, filepath.Join(envDir, "env-dev.apk"), syntheticAPKOptions{
		PackageName: companionapi.AndroidPackageDev,
		VersionName: "0.1.1-dev.202612170100",
		VersionCode: 1001,
		ABIs:        []string{"x86_64"},
		SigSchemeID: apkSigSchemeV2ID,
	})
	buildSyntheticAPKFile(t, filepath.Join(installDir, BundledMobileRelDir, "bundled-dev.apk"), syntheticAPKOptions{
		PackageName: companionapi.AndroidPackageDev,
		VersionName: "0.1.1-dev.202612170200",
		VersionCode: 1002,
		ABIs:        []string{"arm64-v8a", "x86_64"},
		SigSchemeID: apkSigSchemeV2ID,
	})
	// Stable APK placed in dev mobile-updates/ must be silently ignored during scan.
	buildSyntheticAPKFile(t, filepath.Join(dataDir, MobileUpdatesRelDir, "wrong-channel.apk"), syntheticAPKOptions{
		PackageName: companionapi.AndroidPackageStable,
		VersionName: "9.9.9",
		VersionCode: 999999999,
		ABIs:        []string{"arm64-v8a"},
		SigSchemeID: apkSigSchemeV2ID,
	})

	var broadcasts []string
	var logs bytes.Buffer
	repo := newMobileUpdateRepo(mobileUpdateRepoOptions{
		DataDir:     dataDir,
		InstallDir:  installDir,
		Channel:     companionapi.ChannelDev,
		EnvDirFunc:  func() string { return envDir },
		Logf:        func(format string, args ...any) { fmt.Fprintf(&logs, format+"\n", args...) },
		OnBroadcast: func(sha string) { broadcasts = append(broadcasts, sha) },
	})
	defer repo.WaitClose()

	// Priority: bundled wins over env because wrong-channel APK in mobile-updates/ is skipped.
	st := repo.Refresh()
	if st == nil || st.Source != APKSourceBundled || st.VersionCode != 1002 {
		t.Fatalf("expected bundled dev APK (code 1002), got %+v", st)
	}

	// Stable channel must NEVER honor TRACE_MOBILE_APK_DIR.
	stableRepo := newMobileUpdateRepo(mobileUpdateRepoOptions{
		DataDir:    filepath.Join(root, "stable_data"),
		InstallDir: filepath.Join(root, "stable_install"),
		Channel:    companionapi.ChannelStable,
		EnvDirFunc: func() string { return envDir },
	})
	defer stableRepo.WaitClose()
	buildSyntheticAPKFile(t, filepath.Join(envDir, "env-stable.apk"), syntheticAPKOptions{
		PackageName: companionapi.AndroidPackageStable,
		VersionName: "0.1.1",
		VersionCode: 1001,
		ABIs:        []string{"arm64-v8a"},
		SigSchemeID: apkSigSchemeV2ID,
	})
	if got := stableRepo.Refresh(); got != nil {
		t.Fatalf("stable channel must ignore TRACE_MOBILE_APK_DIR, got %+v", got)
	}

	// Import cross-channel (stable) APK into dev repo -> explicit Chinese error, no path leak.
	stableImportSrc := filepath.Join(srcDir, "stable.apk")
	buildSyntheticAPKFile(t, stableImportSrc, syntheticAPKOptions{
		PackageName: companionapi.AndroidPackageStable,
		VersionName: "0.1.1",
		VersionCode: 1001,
		ABIs:        []string{"arm64-v8a"},
		SigSchemeID: apkSigSchemeV2ID,
	})
	if _, err := repo.Import(stableImportSrc); err == nil {
		t.Fatal("expected cross-channel APK import to fail")
	} else {
		if !strings.Contains(err.Error(), "通道不匹配") {
			t.Fatalf("expected channel mismatch Chinese error, got %v", err)
		}
		if strings.Contains(err.Error(), sentinel) {
			t.Fatalf("error leaked local filesystem path: %v", err)
		}
	}

	// Import valid dev APK -> takes highest priority ("imported"), cleans up older APKs, broadcasts event.
	devImportSrc := filepath.Join(srcDir, "new-dev.apk")
	buildSyntheticAPKFile(t, devImportSrc, syntheticAPKOptions{
		PackageName: companionapi.AndroidPackageDev,
		VersionName: "0.1.1-dev.202612170300",
		VersionCode: 1003,
		ABIs:        []string{"arm64-v8a", "x86_64"},
		SigSchemeID: apkSigSchemeV3ID,
	})
	imported, err := repo.Import(devImportSrc)
	if err != nil {
		t.Fatalf("Import valid dev APK failed: %v", err)
	}
	if imported.Source != APKSourceImported || imported.VersionCode != 1003 || imported.Channel != companionapi.ChannelDev {
		t.Fatalf("unexpected imported status: %+v", imported)
	}
	if len(broadcasts) == 0 || broadcasts[len(broadcasts)-1] != imported.SHA256 {
		t.Fatalf("expected broadcast with imported sha %s, got %v", imported.SHA256, broadcasts)
	}
	// Ensure wrong-channel.apk was cleaned up so only one canonical APK stays in mobile-updates/.
	entries, err := os.ReadDir(filepath.Join(dataDir, MobileUpdatesRelDir))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != imported.FileName {
		t.Fatalf("expected single canonical APK %q in mobile-updates/, got %d entries", imported.FileName, len(entries))
	}

	// RemoveImported deletes imported APK and falls back cleanly to bundled APK.
	if err := repo.RemoveImported(); err != nil {
		t.Fatalf("RemoveImported failed: %v", err)
	}
	afterRemove := repo.CachedStatus()
	if afterRemove == nil || afterRemove.Source != APKSourceBundled || afterRemove.VersionCode != 1002 {
		t.Fatalf("expected fallback to bundled APK (code 1002), got %+v", afterRemove)
	}

	// Remove bundled dir -> falls back to env APK (dev channel).
	if err := os.RemoveAll(filepath.Join(installDir, BundledMobileRelDir)); err != nil {
		t.Fatal(err)
	}
	afterBundledRemoved := repo.Refresh()
	if afterBundledRemoved == nil || afterBundledRemoved.Source != APKSourceEnv || afterBundledRemoved.VersionCode != 1001 {
		t.Fatalf("expected fallback to env APK (code 1001), got %+v", afterBundledRemoved)
	}

	// Sentinel check across serialized status and logs.
	rawStatus, _ := json.Marshal(imported)
	if strings.Contains(string(rawStatus), sentinel) || strings.Contains(logs.String(), sentinel) {
		t.Fatalf("sentinel path leaked into status or logs")
	}
}

func TestMobileUpdateServerProtocolMismatchAuthRangeConflictAndSentinel(t *testing.T) {
	root := t.TempDir()
	const sentinel = "SENTINEL_SERVER_PATH_54321"
	dataDir := filepath.Join(root, sentinel+"_data")
	installDir := filepath.Join(root, sentinel+"_install")

	// Start backend with ZERO sites logged in to verify update works without site login.
	beDir := filepath.Join(root, "be")
	loc := appdirs.Locations{
		Mode:            "portable",
		Channel:         "dev",
		AppName:         "trace-dev",
		DisplayName:     "TRACE Dev",
		Identifier:      "app.desktop.trace-dev",
		InstallDir:      installDir,
		DataDir:         beDir,
		DefaultCacheDir: filepath.Join(beDir, "cache"),
		CredentialsDir:  filepath.Join(beDir, "credentials"),
		LogsDir:         filepath.Join(beDir, "logs"),
		TempDir:         filepath.Join(beDir, "tmp"),
		LockFile:        filepath.Join(beDir, "app.lock"),
	}
	be, err := service.NewBackend(service.Options{
		Locations:        loc,
		DisableBgWorkers: true,
		NodeName:         "TestPC",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer be.Close()
	// Ensure zero sites are logged in.
	for _, st := range be.Statuses() {
		if st.LoggedIn {
			t.Fatalf("expected test backend to have zero sites logged in, got %+v", st)
		}
	}

	mgr, err := NewManager(ManagerOptions{
		DataDir:    dataDir,
		InstallDir: installDir,
		Channel:    companionapi.ChannelDev,
		NodeName:   "TestPC",
		Version:    "0.1.1-dev.202612171500",
		Backend:    be,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Shutdown(companionapi.ByeReasonExit)

	// Add a valid paired dev device + a cross-channel device directly in the store.
	now := time.Now().UTC()
	_, token, err := mgr.Store().AddDevice("DevPhone", "Pixel", "android", companionapi.ChannelDev, "192.168.1.50", now)
	if err != nil {
		t.Fatal(err)
	}
	_, wrongChToken, err := mgr.Store().AddDevice("WrongChannelPhone", "Pixel", "android", companionapi.ChannelStable, "192.168.1.52", now)
	if err != nil {
		t.Fatal(err)
	}

	srv := mgr.Server()

	doReq := func(method, target, remoteAddr, proto, ch, auth, rangeHdr, ifRange, acceptEnc string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, target, nil)
		req.RemoteAddr = remoteAddr
		if proto != "" {
			req.Header.Set(companionapi.HeaderProtocol, proto)
		}
		if ch != "" {
			req.Header.Set(companionapi.HeaderChannel, ch)
		}
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		if rangeHdr != "" {
			req.Header.Set("Range", rangeHdr)
		}
		if ifRange != "" {
			req.Header.Set("If-Range", ifRange)
		}
		if acceptEnc != "" {
			req.Header.Set("Accept-Encoding", acceptEnc)
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	// 1. Before any APK exists: GET /api/v1/mobile/update returns 200 available=false even under protocol_mismatch!
	rec := doReq(http.MethodGet, companionapi.PathMobileUpdate, "192.168.1.50:55000", "0", "dev", "Bearer "+token, "", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET mobile/update under protocol_mismatch = %d, body=%s", rec.Code, rec.Body.String())
	}
	var emptyResp companionapi.MobileUpdateResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &emptyResp); err != nil {
		t.Fatal(err)
	}
	if emptyResp.Available || emptyResp.Channel != companionapi.ChannelDev {
		t.Fatalf("expected available=false dev response, got %+v", emptyResp)
	}
	// And normal /api/v1/status MUST still reject protocol_mismatch with 409.
	statusMismatch := doReq(http.MethodGet, companionapi.PathStatus, "192.168.1.50:55000", "0", "dev", "Bearer "+token, "", "", "")
	if statusMismatch.Code != http.StatusConflict || !strings.Contains(statusMismatch.Body.String(), companionapi.CodeProtocolMismatch) {
		t.Fatalf("expected 409 protocol_mismatch on /status, got %d %s", statusMismatch.Code, statusMismatch.Body.String())
	}
	// GET /api/v1/mobile/update/apk when no APK exists -> 404.
	noAPK := doReq(http.MethodGet, companionapi.PathMobileUpdateAPK, "192.168.1.50:55000", "0", "dev", "Bearer "+token, "", "", "")
	if noAPK.Code != http.StatusNotFound {
		t.Fatalf("expected 404 when no APK hosted, got %d %s", noAPK.Code, noAPK.Body.String())
	}

	// 2. Import a real synthetic dev APK.
	apkSrc := filepath.Join(root, sentinel+"_src.apk")
	wantCertSHA := buildSyntheticAPKFile(t, apkSrc, syntheticAPKOptions{
		PackageName: companionapi.AndroidPackageDev,
		VersionName: "0.1.1-dev.202612171500",
		VersionCode: 179751800,
		MinSDK:      26,
		UTF8Strings: true,
		ABIs:        []string{"arm64-v8a", "x86_64"},
		SigSchemeID: apkSigSchemeV2ID,
		ExtraEntries: map[string][]byte{
			"assets/padding.bin": bytes.Repeat([]byte("TRACE-APK-RANGE-TEST-"), 256),
		},
	})
	rawAPKBytes, err := os.ReadFile(apkSrc)
	if err != nil {
		t.Fatal(err)
	}
	imported, err := mgr.ImportMobileAPK(apkSrc)
	if err != nil {
		t.Fatalf("ImportMobileAPK failed: %v", err)
	}

	// 3. Security gates on mobile update endpoints:
	// (a) Public IP -> 403 forbidden_source.
	pubRec := doReq(http.MethodGet, companionapi.PathMobileUpdate, "8.8.8.8:44321", "0", "dev", "Bearer "+token, "", "", "")
	if pubRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for public IP, got %d", pubRec.Code)
	}
	// (b) Unauthenticated -> 401 unauthorized (never anonymous, even with wrong X-Trace-Channel, and counts toward rate limit!).
	unauthMeta := doReq(http.MethodGet, companionapi.PathMobileUpdate, "192.168.1.51:55001", "0", "dev", "", "", "", "")
	if unauthMeta.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unauthenticated mobile/update, got %d", unauthMeta.Code)
	}
	unauthAPK := doReq(http.MethodGet, companionapi.PathMobileUpdateAPK, "192.168.1.51:55001", "0", "dev", "Bearer invalid-token", "", "", "")
	if unauthAPK.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for invalid token on mobile/update/apk, got %d", unauthAPK.Code)
	}
	// Unauthenticated request carrying mismatched X-Trace-Channel must still return 401 (not 409) and trigger 429 rate limit after 5 failures.
	for i := 1; i <= 5; i++ {
		rec := doReq(http.MethodGet, companionapi.PathMobileUpdate, "192.168.1.99:55099", "0", "stable", "", "", "", "")
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d: unauthenticated wrong-channel request returned %d (%s), want 401", i, rec.Code, rec.Body.String())
		}
	}
	rateLimRec := doReq(http.MethodGet, companionapi.PathMobileUpdateAPK, "192.168.1.99:55099", "0", "stable", "", "", "", "")
	if rateLimRec.Code != http.StatusTooManyRequests {
		t.Fatalf("6th unauthenticated wrong-channel request returned %d (%s), want 429 rate_limited", rateLimRec.Code, rateLimRec.Body.String())
	}
	// (c) Channel header mismatch -> 409 channel_mismatch.
	wrongHdrCh := doReq(http.MethodGet, companionapi.PathMobileUpdate, "192.168.1.50:55000", "0", "stable", "Bearer "+token, "", "", "")
	if wrongHdrCh.Code != http.StatusConflict || !strings.Contains(wrongHdrCh.Body.String(), companionapi.CodeChannelMismatch) {
		t.Fatalf("expected 409 channel_mismatch for header channel mismatch, got %d %s", wrongHdrCh.Code, wrongHdrCh.Body.String())
	}
	// (d) Paired device record channel mismatch -> 409 channel_mismatch.
	wrongDevCh := doReq(http.MethodGet, companionapi.PathMobileUpdate, "192.168.1.50:55000", "0", "dev", "Bearer "+wrongChToken, "", "", "")
	if wrongDevCh.Code != http.StatusConflict || !strings.Contains(wrongDevCh.Body.String(), companionapi.CodeChannelMismatch) {
		t.Fatalf("expected 409 channel_mismatch for device record channel mismatch, got %d %s", wrongDevCh.Code, wrongDevCh.Body.String())
	}

	// 4. Valid authenticated protocol_mismatch metadata GET & HEAD.
	metaRec := doReq(http.MethodGet, companionapi.PathMobileUpdate+"?abi=arm64-v8a&currentVersionCode=100", "192.168.1.50:55000", "0", "dev", "Bearer "+token, "", "", "")
	if metaRec.Code != http.StatusOK {
		t.Fatalf("GET mobile/update = %d %s", metaRec.Code, metaRec.Body.String())
	}
	if strings.Contains(metaRec.Body.String(), sentinel) {
		t.Fatalf("sentinel path leaked in mobile/update response: %s", metaRec.Body.String())
	}
	var gotMeta companionapi.MobileUpdateResponse
	if err := json.Unmarshal(metaRec.Body.Bytes(), &gotMeta); err != nil {
		t.Fatal(err)
	}
	if !gotMeta.Available || gotMeta.PackageName != companionapi.AndroidPackageDev ||
		gotMeta.VersionCode != 179751800 || gotMeta.SHA256 != imported.SHA256 || gotMeta.CertSHA256 != wantCertSHA {
		t.Fatalf("unexpected mobile/update response: %+v", gotMeta)
	}
	headMeta := doReq(http.MethodHead, companionapi.PathMobileUpdate, "192.168.1.50:55000", "0", "dev", "Bearer "+token, "", "", "")
	if headMeta.Code != http.StatusOK || headMeta.Body.Len() != 0 {
		t.Fatalf("HEAD mobile/update = %d bodyLen=%d", headMeta.Code, headMeta.Body.Len())
	}

	// 5. APK download: HEAD, ?sha256= conflict 409, no-gzip, and Range/If-Range resumption!
	headAPK := doReq(http.MethodHead, companionapi.PathMobileUpdateAPK, "192.168.1.50:55000", "0", "dev", "Bearer "+token, "", "", "gzip")
	if headAPK.Code != http.StatusOK || headAPK.Body.Len() != 0 {
		t.Fatalf("HEAD apk = %d bodyLen=%d", headAPK.Code, headAPK.Body.Len())
	}
	if ct := headAPK.Header().Get("Content-Type"); ct != "application/vnd.android.package-archive" {
		t.Fatalf("Content-Type = %q", ct)
	}
	if got := headAPK.Header().Get(companionapi.HeaderAPKSHA256); got != imported.SHA256 {
		t.Fatalf("X-Trace-APK-SHA256 = %q, want %q", got, imported.SHA256)
	}
	if got := headAPK.Header().Get(companionapi.HeaderAPKVersionCode); got != "179751800" {
		t.Fatalf("X-Trace-APK-Version-Code = %q", got)
	}
	if got := headAPK.Header().Get("ETag"); got != fmt.Sprintf(`"%s"`, imported.SHA256) {
		t.Fatalf("ETag = %q", got)
	}
	if got := headAPK.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control = %q", got)
	}
	if got := headAPK.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("X-Content-Type-Options = %q", got)
	}
	if got := headAPK.Header().Get("Content-Encoding"); got != "" {
		t.Fatalf("APK download must skip gzip, got Content-Encoding=%q", got)
	}

	// Wrong ?sha256= returns 409 conflict.
	conflictRec := doReq(http.MethodGet, companionapi.PathMobileUpdateAPK+"?sha256="+strings.Repeat("0", 64), "192.168.1.50:55000", "0", "dev", "Bearer "+token, "", "", "")
	if conflictRec.Code != http.StatusConflict || !strings.Contains(conflictRec.Body.String(), companionapi.CodeConflict) {
		t.Fatalf("expected 409 conflict for mismatched ?sha256=, got %d %s", conflictRec.Code, conflictRec.Body.String())
	}

	// Matching ?sha256= with Accept-Encoding: gzip still streams uncompressed exact bytes.
	fullRec := doReq(http.MethodGet, companionapi.MobileUpdateAPKPath(imported.SHA256), "192.168.1.50:55000", "0", "dev", "Bearer "+token, "", "", "gzip")
	if fullRec.Code != http.StatusOK || fullRec.Header().Get("Content-Encoding") != "" {
		t.Fatalf("full APK GET failed: status=%d enc=%q", fullRec.Code, fullRec.Header().Get("Content-Encoding"))
	}
	if !bytes.Equal(fullRec.Body.Bytes(), rawAPKBytes) {
		t.Fatalf("downloaded APK bytes mismatch: got %d, want %d", fullRec.Body.Len(), len(rawAPKBytes))
	}

	// Range + If-Range partial download reassembles identically.
	split := len(rawAPKBytes) / 2
	part1 := doReq(http.MethodGet, companionapi.MobileUpdateAPKPath(imported.SHA256), "192.168.1.50:55000", "0", "dev", "Bearer "+token,
		fmt.Sprintf("bytes=0-%d", split-1), fmt.Sprintf(`"%s"`, imported.SHA256), "gzip")
	if part1.Code != http.StatusPartialContent {
		t.Fatalf("Range part 1 status = %d, want 206", part1.Code)
	}
	part2 := doReq(http.MethodGet, companionapi.MobileUpdateAPKPath(imported.SHA256), "192.168.1.50:55000", "0", "dev", "Bearer "+token,
		fmt.Sprintf("bytes=%d-", split), fmt.Sprintf(`"%s"`, imported.SHA256), "gzip")
	if part2.Code != http.StatusPartialContent {
		t.Fatalf("Range part 2 status = %d, want 206", part2.Code)
	}
	joined := append(append([]byte(nil), part1.Body.Bytes()...), part2.Body.Bytes()...)
	if !bytes.Equal(joined, rawAPKBytes) {
		t.Fatalf("Range-reassembled APK bytes mismatch: got %d, want %d", len(joined), len(rawAPKBytes))
	}

	// 6. Status endpoint advertises CapMobileUpdate and StatusSnapshot contains no sentinel path.
	statusOK := doReq(http.MethodGet, companionapi.PathStatus, "192.168.1.50:55000", companionapi.ProtocolVersion, "dev", "Bearer "+token, "", "", "")
	if statusOK.Code != http.StatusOK {
		t.Fatalf("GET /status = %d", statusOK.Code)
	}
	if !strings.Contains(statusOK.Body.String(), companionapi.CapMobileUpdate) {
		t.Fatalf("GET /status missing capability %q: %s", companionapi.CapMobileUpdate, statusOK.Body.String())
	}
	snapJSON, _ := json.Marshal(mgr.Status())
	if strings.Contains(string(snapJSON), sentinel) {
		t.Fatalf("StatusSnapshot leaked local path sentinel: %s", string(snapJSON))
	}
}

func TestMobileUpdateBroadcastsWebSocketEventOnImportAndRemove(t *testing.T) {
	root := t.TempDir()
	mgr, err := NewManager(ManagerOptions{
		DataDir:  filepath.Join(root, "data"),
		Channel:  companionapi.ChannelDev,
		NodeName: "WSPC",
		Version:  "0.1.1-dev.202612171600",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Shutdown(companionapi.ByeReasonExit)

	srvConn, cliConn := net.Pipe()
	defer cliConn.Close()
	serverWS := &wsConn{
		conn:     srvConn,
		br:       bufio.NewReader(srvConn),
		isServer: true,
		closed:   make(chan struct{}),
	}
	clientWS := &wsConn{
		conn:     cliConn,
		br:       bufio.NewReader(cliConn),
		isServer: false,
		closed:   make(chan struct{}),
	}
	mgr.hub.Add("dev-ws-1", serverWS)

	apkPath := filepath.Join(root, "sample.apk")
	buildSyntheticAPKFile(t, apkPath, syntheticAPKOptions{
		PackageName: companionapi.AndroidPackageDev,
		VersionName: "0.1.1-dev.202612171600",
		VersionCode: 179752000,
		ABIs:        []string{"arm64-v8a"},
		SigSchemeID: apkSigSchemeV2ID,
	})

	imported, err := mgr.ImportMobileAPK(apkPath)
	if err != nil {
		t.Fatalf("ImportMobileAPK: %v", err)
	}
	op, payload, err := clientWS.ReadFrame(time.Now().Add(2 * time.Second))
	if err != nil || op != wsOpText {
		t.Fatalf("ReadFrame after import = (op=%d, err=%v)", op, err)
	}
	var ev companionapi.EventFrame
	if err := json.Unmarshal(payload, &ev); err != nil {
		t.Fatal(err)
	}
	if ev.Type != companionapi.EventMobileUpdateChanged || ev.Key != imported.SHA256 {
		t.Fatalf("unexpected WS event after import: %+v", ev)
	}

	if err := mgr.RemoveImportedMobileAPK(); err != nil {
		t.Fatalf("RemoveImportedMobileAPK: %v", err)
	}
	op, payload, err = clientWS.ReadFrame(time.Now().Add(2 * time.Second))
	if err != nil || op != wsOpText {
		t.Fatalf("ReadFrame after remove = (op=%d, err=%v)", op, err)
	}
	ev = companionapi.EventFrame{}
	if err := json.Unmarshal(payload, &ev); err != nil {
		t.Fatal(err)
	}
	if ev.Type != companionapi.EventMobileUpdateChanged || ev.Key != "" {
		t.Fatalf("unexpected WS event after remove: %+v", ev)
	}
}
