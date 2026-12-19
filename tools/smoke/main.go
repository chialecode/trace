package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"trace.invalid/trace/internal/appdirs"
	"trace.invalid/trace/internal/sitecheck"
	"trace.invalid/trace/internal/storage"
	"trace.invalid/trace/internal/upload/fakerclone"
	"trace.invalid/trace/tools/internal/build"
)

type RuntimeStateSnapshot struct {
	CompiledChannel      string   `json:"compiledChannel"`
	PID                  int      `json:"pid"`
	AppName              string   `json:"appName"`
	DisplayName          string   `json:"displayName"`
	Channel              string   `json:"channel"`
	Mode                 string   `json:"mode"`
	QuietMode            string   `json:"quietMode"`
	DataDir              string   `json:"dataDir"`
	CacheDir             string   `json:"cacheDir"`
	WindowOpen           bool     `json:"windowOpen"`
	TrayActive           bool     `json:"trayActive"`
	ActiveRoute          string   `json:"activeRoute"`
	WorkingSetBytes      int64    `json:"workingSetBytes"`
	PrivateWorkingSet    int64    `json:"privateWorkingSetBytes"`
	PrivateBytes         int64    `json:"privateBytes"`
	WebView2ProcessCount int      `json:"webview2ProcessCount"`
	ForegroundPID        uint32   `json:"foregroundPid"`
	StealFocusDetected   bool     `json:"stealFocusDetected"`
	StealFocusDetail     string   `json:"stealFocusDetail,omitempty"`
	SecondInstanceArgs   []string `json:"secondInstanceArgs,omitempty"`
	Version              string   `json:"version"`
	Commit               string   `json:"commit"`
	BuildTime            string   `json:"buildTime"`
	Timestamp            string   `json:"timestamp"`
}

type SmokeReceipt struct {
	Passed                   bool                 `json:"passed"`
	PackageDir               string               `json:"packageDir"`
	QuietMode                string               `json:"quietMode"`
	Channel                  string               `json:"channel"`
	AppName                  string               `json:"appName"`
	TempSocketIsolated       bool                 `json:"tempSocketIsolated"`
	ChecksumsVerified        bool                 `json:"checksumsVerified"`
	Version                  string               `json:"version"`
	VersionMatchesFile       bool                 `json:"versionMatchesVersionTxt"`
	DataLockExclusive        bool                 `json:"dataLockExclusive"`
	SecondInstanceForwarded  bool                 `json:"secondInstanceForwarded"`
	SecondInstanceUntouched  bool                 `json:"secondInstanceUntouchedDataDir"`
	WebView2ProcessCount     int                  `json:"webview2ProcessCount"`
	TrayPrivateWorkingSet    int64                `json:"trayPrivateWorkingSetBytes"`
	TrayPrivateCommitBytes   int64                `json:"trayPrivateCommitBytes"`
	TrayMemoryUnder60MB      bool                 `json:"trayMemoryUnder60MB"`
	StealFocusDetected       bool                 `json:"stealFocusDetected"`
	AllPathsLowercase        bool                 `json:"allPathsLowercase"`
	NoStrayAppDataOrHomeDirs bool                 `json:"noStrayAppDataOrHomeDirs"`
	NoStrayInstallDirWrites  bool                 `json:"noStrayInstallDirWrites"`
	NoSentinelSecretsInLogs  bool                 `json:"noSentinelSecretsInLogs"`
	ReadySnapshot            RuntimeStateSnapshot `json:"readySnapshot"`
	TraySnapshot             RuntimeStateSnapshot `json:"traySnapshot"`
	RestoredSnapshot         RuntimeStateSnapshot `json:"restoredSnapshot"`
	DurationMs               int64                `json:"durationMs"`
	Failures                 []string             `json:"failures,omitempty"`
}

func main() {
	// Run as rclone for the server smoke's uploads (before flag parsing:
	// the arguments are rclone's).
	if fakerclone.Enabled() {
		os.Exit(fakerclone.Main(os.Args[1:]))
	}
	appdirs.LowerCurrentProcessPriority()

	pkgFlag := flag.String("pkg", "dist/trace-local", "packaged application directory")
	outFlag := flag.String("out", "artifacts/smoke", "output directory for smoke receipt")
	serverFlag := flag.Bool("server", false, "smoke trace-server instead of the desktop package (receipt in artifacts/smoke-server)")
	serverBin := flag.String("server-bin", "", "trace-server program to smoke (built from ./cmd/trace-server when empty)")
	flag.Parse()
	if *serverFlag {
		out := *outFlag
		if out == "artifacts/smoke" {
			out = "artifacts/smoke-server"
		}
		os.Exit(runServerSmokeMain(*serverBin, out))
	}

	if _, err := validateArtifactsOutDir(defaultArtifactsRoot(), *outFlag); err != nil {
		fmt.Fprintf(os.Stderr, "smoke FAILED: %v\n", err)
		os.Exit(1)
	}

	started := time.Now()
	receipt, err := runSmoke(*pkgFlag, *outFlag)
	receipt.DurationMs = time.Since(started).Milliseconds()
	if err != nil {
		receipt.Passed = false
		if len(receipt.Failures) == 0 {
			receipt.Failures = append(receipt.Failures, err.Error())
		}
	}

	if writeErr := writeReceipt(*outFlag, receipt); writeErr != nil {
		fmt.Fprintf(os.Stderr, "smoke: write receipt error: %v\n", writeErr)
		os.Exit(1)
	}
	if err != nil || !receipt.Passed {
		fmt.Fprintf(os.Stderr, "%s\n", formatSmokeFailure(receipt, err))
		os.Exit(1)
	}
	fmt.Printf("smoke PASSED in %dms (quietMode=%s, trayPrivateWS=%.2f MiB, trayCommit=%.2f MiB, webview2=%d)\n",
		receipt.DurationMs, receipt.QuietMode, float64(receipt.TrayPrivateWorkingSet)/(1024*1024), float64(receipt.TrayPrivateCommitBytes)/(1024*1024), receipt.WebView2ProcessCount)
}

func formatSmokeFailure(receipt SmokeReceipt, err error) string {
	switch {
	case err != nil && (len(receipt.Failures) == 0 || (len(receipt.Failures) == 1 && receipt.Failures[0] == err.Error())):
		return fmt.Sprintf("smoke FAILED (%dms): %v", receipt.DurationMs, err)
	case err != nil:
		return fmt.Sprintf("smoke FAILED (%dms): %v; failures: %v", receipt.DurationMs, err, receipt.Failures)
	default:
		return fmt.Sprintf("smoke FAILED (%dms): %v", receipt.DurationMs, receipt.Failures)
	}
}

func runSmoke(pkgDir, outDir string) (SmokeReceipt, error) {
	var receipt SmokeReceipt
	var failures []string
	fail := func(format string, args ...any) {
		msg := fmt.Sprintf(format, args...)
		failures = append(failures, msg)
	}

	absPkg, err := filepath.Abs(pkgDir)
	if err != nil {
		return receipt, err
	}
	receipt.PackageDir = filepath.ToSlash(pkgDir)

	if err := cleanArtifactsOutDir(outDir); err != nil {
		return receipt, err
	}

	// 1. Verify package files and SHA256SUMS.txt
	exePath := filepath.Join(absPkg, "TRACE.exe")
	if st, err := os.Stat(exePath); err != nil || st.IsDir() {
		return receipt, fmt.Errorf("missing TRACE.exe in %s", absPkg)
	}
	if _, err := build.VerifySums(absPkg, "SHA256SUMS.txt"); err != nil {
		fail("checksum verification: %v", err)
	} else {
		receipt.ChecksumsVerified = true
	}

	beforePkgEntries, _ := listDirNames(absPkg)

	// 2. Create isolated sandbox directories (including TEMP/TMP for single-instance socket)
	sandbox, err := os.MkdirTemp("", "trace-smoke-")
	if err != nil {
		return receipt, err
	}
	defer os.RemoveAll(sandbox)

	localAppData := filepath.Join(sandbox, "localappdata")
	appData := filepath.Join(sandbox, "appdata")
	userProfile := filepath.Join(sandbox, "userprofile")
	docsDir := filepath.Join(userProfile, "Documents")
	tempDir := filepath.Join(sandbox, "temp")
	smokeCtrlDir := filepath.Join(sandbox, "smoke-ctrl")

	for _, d := range []string{localAppData, appData, userProfile, docsDir, tempDir, smokeCtrlDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return receipt, err
		}
	}

	relTemp, err := filepath.Rel(sandbox, tempDir)
	if err != nil || strings.HasPrefix(relTemp, "..") {
		return receipt, fmt.Errorf("tempDir %s is not isolated inside sandbox %s", tempDir, sandbox)
	}
	receipt.TempSocketIsolated = true

	childEnv := buildSmokeChildEnv(os.Environ(), localAppData, appData, userProfile, docsDir, tempDir, smokeCtrlDir)

	// 3. Start primary TRACE.exe in quiet mode
	cmd := exec.Command(exePath)
	cmd.Dir = absPkg
	cmd.Env = childEnv
	appdirs.SetSubprocessQuiet(cmd)
	if err := cmd.Start(); err != nil {
		return receipt, fmt.Errorf("start TRACE.exe: %w", err)
	}
	waited := false
	defer func() {
		if cmd.Process != nil && !waited {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}()

	readySnap, err := waitForSnapshot(filepath.Join(smokeCtrlDir, "ready.json"), 15*time.Second)
	if err != nil {
		fail("wait ready.json: %v", err)
		receipt.Failures = failures
		return receipt, err
	}
	receipt.ReadySnapshot = readySnap
	receipt.QuietMode = readySnap.QuietMode
	receipt.Channel = readySnap.Channel
	receipt.AppName = readySnap.AppName

	if !readySnap.WindowOpen {
		fail("ready.WindowOpen = false, want true")
	}
	// Verify reported version, commit, build time, and channel match VERSION.txt.
	receipt.Version = readySnap.Version
	if raw, err := os.ReadFile(filepath.Join(absPkg, "VERSION.txt")); err != nil {
		fail("read VERSION.txt: %v", err)
	} else {
		fields := build.ParseVersionFile(string(raw))
		if fields["version"] == "" || fields["version"] != readySnap.Version || fields["commit"] != readySnap.Commit || fields["built_at"] != readySnap.BuildTime || fields["channel"] != readySnap.CompiledChannel || readySnap.Channel != "test" || readySnap.AppName != "trace-test" {
			fail("the program reports %s/%s/%s/%s, VERSION.txt %s/%s/%s/%s", readySnap.Version, readySnap.Commit, readySnap.BuildTime, readySnap.CompiledChannel, fields["version"], fields["commit"], fields["built_at"], fields["channel"])
		} else {
			receipt.VersionMatchesFile = true
		}
	}
	if readySnap.WebView2ProcessCount != 0 {
		fail("ready.WebView2ProcessCount = %d, want 0", readySnap.WebView2ProcessCount)
	}
	if readySnap.StealFocusDetected {
		fail("%s", formatFocusFailure("ready.StealFocusDetected = true", readySnap))
	}

	// 4. Verify exclusive app.lock while primary instance is running
	if lock, lockErr := appdirs.LockDataDir(readySnap.DataDir); lockErr == nil {
		_ = lock.Release()
		fail("LockDataDir succeeded while TRACE.exe was running (app.lock not held)")
	} else {
		receipt.DataLockExclusive = true
	}

	// 5. Launch second instance with argument BV1xx411c7mD and verify forwarding + untouched DataDir
	secondLocalAppData := filepath.Join(sandbox, "second-localappdata")
	secondEnv := filterEnv(childEnv, "LOCALAPPDATA")
	secondEnv = append(secondEnv, "LOCALAPPDATA="+secondLocalAppData)

	secondCmd := exec.Command(exePath, "BV1xx411c7mD")
	secondCmd.Dir = absPkg
	secondCmd.Env = secondEnv
	appdirs.SetSubprocessQuiet(secondCmd)
	if err := secondCmd.Run(); err != nil {
		fail("second instance run failed: %v", err)
	}
	if _, statErr := os.Stat(secondLocalAppData); os.IsNotExist(statErr) {
		receipt.SecondInstanceUntouched = true
	} else {
		fail("second instance created data directory %s before exiting", secondLocalAppData)
	}

	secondSnap, err := waitForSnapshot(filepath.Join(smokeCtrlDir, "second_instance.json"), 8*time.Second)
	if err != nil {
		fail("wait second_instance.json: %v", err)
	} else {
		for _, a := range secondSnap.SecondInstanceArgs {
			if strings.Contains(a, "BV1xx411c7mD") {
				receipt.SecondInstanceForwarded = true
				break
			}
		}
		if !receipt.SecondInstanceForwarded {
			fail("second instance args %v did not contain BV1xx411c7mD", secondSnap.SecondInstanceArgs)
		}
		if secondSnap.StealFocusDetected {
			fail("%s", formatFocusFailure("second instance stole foreground focus", secondSnap))
		}
	}

	// 6. Close to tray and verify private working set stays under 60 MiB with zero WebView2 processes
	if err := sendSmokeCommand(smokeCtrlDir, "close_to_tray"); err != nil {
		fail("send close_to_tray: %v", err)
	}
	traySnap, err := waitForSnapshot(filepath.Join(smokeCtrlDir, "tray_state.json"), 10*time.Second)
	if err != nil {
		fail("wait tray_state.json: %v", err)
	} else {
		receipt.TraySnapshot = traySnap
		receipt.TrayPrivateWorkingSet = traySnap.PrivateWorkingSet
		receipt.TrayPrivateCommitBytes = traySnap.PrivateBytes
		receipt.WebView2ProcessCount = traySnap.WebView2ProcessCount
		if traySnap.WindowOpen {
			fail("traySnap.WindowOpen = true, want false")
		}
		if traySnap.WebView2ProcessCount != 0 {
			fail("traySnap.WebView2ProcessCount = %d, want 0", traySnap.WebView2ProcessCount)
		}
		const maxTrayBytes = 60 * 1024 * 1024
		if traySnap.PrivateWorkingSet > 0 && traySnap.PrivateWorkingSet < maxTrayBytes {
			receipt.TrayMemoryUnder60MB = true
		} else {
			fail("tray private working set = %d (%.2f MiB), want < 60 MiB", traySnap.PrivateWorkingSet, float64(traySnap.PrivateWorkingSet)/(1024*1024))
		}
		if traySnap.StealFocusDetected {
			fail("%s", formatFocusFailure("traySnap.StealFocusDetected = true", traySnap))
		}
	}

	// 7. Restore window from tray
	if err := sendSmokeCommand(smokeCtrlDir, "restore_window"); err != nil {
		fail("send restore_window: %v", err)
	}
	restoredSnap, err := waitForSnapshot(filepath.Join(smokeCtrlDir, "restored_state.json"), 10*time.Second)
	if err != nil {
		fail("wait restored_state.json: %v", err)
	} else {
		receipt.RestoredSnapshot = restoredSnap
		if !restoredSnap.WindowOpen {
			fail("restoredSnap.WindowOpen = false, want true")
		}
		if restoredSnap.StealFocusDetected {
			fail("%s", formatFocusFailure("restoredSnap.StealFocusDetected = true", restoredSnap))
		}
	}

	// 8. Quit cleanly
	_ = sendSmokeCommand(smokeCtrlDir, "quit")
	waited = true
	waitDone := make(chan error, 1)
	go func() {
		waitDone <- cmd.Wait()
	}()
	select {
	case <-waitDone:
	case <-time.After(8 * time.Second):
		_ = cmd.Process.Kill()
		<-waitDone
		fail("TRACE.exe did not exit within 8s after quit command")
	}

	receipt.StealFocusDetected = readySnap.StealFocusDetected || secondSnap.StealFocusDetected || traySnap.StealFocusDetected || restoredSnap.StealFocusDetected

	// 9. Verify data files, default cache path, lowercase naming, no stray folders, and no leaked secrets or sentinels
	expectedFiles := []string{"library.db", "updates.db", "mygo", "cache", "logs"}
	for _, name := range expectedFiles {
		if _, err := os.Stat(filepath.Join(readySnap.DataDir, name)); err != nil {
			fail("missing expected data entry %s in %s: %v", name, readySnap.DataDir, err)
		}
	}

	expectedCacheDir := filepath.Join(docsDir, readySnap.AppName)
	if !strings.EqualFold(filepath.Clean(readySnap.CacheDir), filepath.Clean(expectedCacheDir)) {
		fail("CacheDir = %q, want %q", readySnap.CacheDir, expectedCacheDir)
	}

	if err := verifyNoUppercaseTrace(sandbox); err != nil {
		fail("lowercase path check: %v", err)
	} else {
		receipt.AllPathsLowercase = true
	}

	appDataEntries, _ := listDirNames(appData)
	userProfileEntries, _ := listDirNames(userProfile)
	var strayHome []string
	for _, name := range userProfileEntries {
		if strings.EqualFold(name, "Documents") {
			continue
		}
		if strings.EqualFold(name, "AppData") {
			// Windows D3D11 shader cache may create <USERPROFILE>\AppData\Local\D3DSCache; ensure no trace/mygo entries exist there.
			_ = filepath.WalkDir(filepath.Join(userProfile, name), func(p string, d os.DirEntry, wErr error) error {
				if wErr == nil && (strings.Contains(strings.ToLower(d.Name()), "trace") || strings.Contains(strings.ToLower(d.Name()), "mygo")) {
					strayHome = append(strayHome, p)
				}
				return nil
			})
			continue
		}
		strayHome = append(strayHome, name)
	}
	if len(appDataEntries) > 0 || len(strayHome) > 0 {
		fail("stray entries in APPDATA=%v or USERPROFILE=%v", appDataEntries, strayHome)
	} else {
		receipt.NoStrayAppDataOrHomeDirs = true
	}

	afterPkgEntries, _ := listDirNames(absPkg)
	if !slices.Equal(beforePkgEntries, afterPkgEntries) {
		fail("install/package directory modified during run: before=%v after=%v", beforePkgEntries, afterPkgEntries)
	} else {
		receipt.NoStrayInstallDirWrites = true
	}

	if err := scanDirForSecrets(readySnap.DataDir); err != nil {
		fail("secret scan in DataDir: %v", err)
	} else {
		receipt.NoSentinelSecretsInLogs = true
	}

	sanitizeSnap := func(s *RuntimeStateSnapshot) {
		if s.DataDir != "" {
			s.DataDir = strings.ReplaceAll(filepath.ToSlash(s.DataDir), filepath.ToSlash(sandbox), "<SANDBOX>")
		}
		if s.CacheDir != "" {
			s.CacheDir = strings.ReplaceAll(filepath.ToSlash(s.CacheDir), filepath.ToSlash(sandbox), "<SANDBOX>")
		}
	}
	sanitizeSnap(&receipt.ReadySnapshot)
	sanitizeSnap(&receipt.TraySnapshot)
	sanitizeSnap(&receipt.RestoredSnapshot)

	receipt.Failures = failures
	receipt.Passed = len(failures) == 0
	return receipt, nil
}

func sendSmokeCommand(smokeDir, cmd string) error {
	return storage.WriteFileAtomic(filepath.Join(smokeDir, "command.txt"), []byte(cmd+"\n"), 0o600)
}

func formatFocusFailure(prefix string, snap RuntimeStateSnapshot) string {
	if strings.TrimSpace(snap.StealFocusDetail) != "" {
		return fmt.Sprintf("%s (%s, fgPid=%d)", prefix, snap.StealFocusDetail, snap.ForegroundPID)
	}
	return fmt.Sprintf("%s (fgPid=%d)", prefix, snap.ForegroundPID)
}

func waitForSnapshot(path string, timeout time.Duration) (RuntimeStateSnapshot, error) {
	deadline := time.Now().Add(timeout)
	var snap RuntimeStateSnapshot
	for time.Now().Before(deadline) {
		raw, err := os.ReadFile(path)
		if err == nil && len(raw) > 0 {
			if jErr := json.Unmarshal(raw, &snap); jErr == nil && snap.PID != 0 {
				return snap, nil
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	return snap, fmt.Errorf("timed out waiting for %s", filepath.Base(path))
}

func buildSmokeChildEnv(inherited []string, localAppData, appData, userProfile, docsDir, tempDir, smokeCtrlDir string) []string {
	baseEnv := filterEnv(inherited,
		"LOCALAPPDATA", "APPDATA", "USERPROFILE", "HOME",
		"TEMP", "TMP", "TMPDIR",
		"TRACE_DATA_DIR", "TRACE_CACHE_DIR", "TRACE_DOCUMENTS_DIR",
		"TRACE_QUIET", "TRACE_SMOKE_DIR", "TRACE_CHANNEL", "TRACE_PORTABLE",
		"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY",
	)
	return append(baseEnv,
		"LOCALAPPDATA="+localAppData,
		"APPDATA="+appData,
		"USERPROFILE="+userProfile,
		"HOME="+userProfile,
		"TRACE_DOCUMENTS_DIR="+docsDir,
		"TEMP="+tempDir,
		"TMP="+tempDir,
		"TRACE_QUIET=1", "TRACE_CHANNEL=test", "TRACE_PORTABLE=0",
		"TRACE_SMOKE_DIR="+smokeCtrlDir,
		"HTTP_PROXY=http://127.0.0.1:1",
		"HTTPS_PROXY=http://127.0.0.1:1",
		"NO_PROXY=127.0.0.1,localhost",
	)
}

func verifyNoUppercaseTrace(root string) error {
	return filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := d.Name()
		if strings.Contains(name, "TRACE") {
			return fmt.Errorf("uppercase TRACE found in path entry %s", path)
		}
		return nil
	})
}

var reSmokeWeiboXSRFHeader = regexp.MustCompile(`(?i)\bX-XSRF-TOKEN[ \t]*:[ \t]*[A-Za-z0-9%_-][A-Za-z0-9%|._+/=-]{7,}`)

// scanTextForSecrets scans a single log, status, or file payload for leaked Bilibili,
// Douyin, Weibo, and X secrets (including auth_token=, ct0=, kdt=, x-csrf-token,
// Authorization: Bearer, and signed/private media URLs via sitecheck.ScanTextForSecrets)
// plus smoke-only markers, without echoing raw secret values.
func scanTextForSecrets(text, source string) error {
	extraMarkers := []string{
		"SENTINEL_",
		"UIFID=",
		"UIFID_TEMP=",
		"uifid=",
		"ttwid=",
		"odin_tt=",
		"sid_tt=",
		"uid_tt=",
		"uid_tt_ss=",
		"__ac_signature=",
	}
	if findings := sitecheck.ScanTextForSecrets(text); len(findings) > 0 {
		return fmt.Errorf("%s in %s", findings[0], source)
	}
	if reSmokeWeiboXSRFHeader.MatchString(text) {
		return fmt.Errorf("found secret marker %q in %s", "X-XSRF-TOKEN:", source)
	}
	for _, m := range extraMarkers {
		if strings.Contains(text, m) {
			return fmt.Errorf("found secret marker %q in %s", m, source)
		}
	}
	return nil
}

func scanDirForSecrets(root string) error {
	return filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		raw, rErr := os.ReadFile(path)
		if rErr != nil {
			return nil
		}
		return scanTextForSecrets(string(raw), filepath.Base(path))
	})
}

func listDirNames(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	slices.Sort(names)
	return names, nil
}

func filterEnv(env []string, removeKeys ...string) []string {
	rm := make(map[string]bool, len(removeKeys))
	for _, k := range removeKeys {
		rm[strings.ToUpper(k)] = true
	}
	var out []string
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		if !rm[strings.ToUpper(k)] {
			out = append(out, kv)
		}
	}
	return out
}

func defaultArtifactsRoot() string {
	cwd, err := os.Getwd()
	if err != nil {
		return "artifacts"
	}
	cur := cwd
	for {
		if st, err := os.Stat(filepath.Join(cur, "go.mod")); err == nil && !st.IsDir() {
			return filepath.Join(cur, "artifacts")
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return filepath.Join(cwd, "artifacts")
		}
		cur = parent
	}
}

func validateArtifactsOutDir(allowedRoot, outDir string) (string, error) {
	if strings.TrimSpace(outDir) == "" {
		return "", fmt.Errorf("empty output directory")
	}
	absAllowed, err := filepath.Abs(allowedRoot)
	if err != nil {
		return "", err
	}
	absOut, err := filepath.Abs(outDir)
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(absAllowed, absOut)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", fmt.Errorf("refusing to clean output directory %s outside %s", absOut, absAllowed)
	}
	if st, err := os.Lstat(absAllowed); err == nil {
		if st.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
			return "", fmt.Errorf("refusing to clean through symlinked artifacts root %s", absAllowed)
		}
		if !st.IsDir() {
			return "", fmt.Errorf("artifacts root %s is not a directory", absAllowed)
		}
	} else if !os.IsNotExist(err) {
		return "", err
	}
	cur := absAllowed
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		cur = filepath.Join(cur, part)
		st, err := os.Lstat(cur)
		if os.IsNotExist(err) {
			break
		}
		if err != nil {
			return "", err
		}
		if st.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
			return "", fmt.Errorf("refusing to clean symlinked output directory %s", cur)
		}
		if !st.IsDir() {
			return "", fmt.Errorf("output path %s is not a directory", cur)
		}
	}
	return absOut, nil
}

func cleanArtifactsOutDir(outDir string) error {
	return cleanArtifactsOutDirIn(defaultArtifactsRoot(), outDir)
}

func cleanArtifactsOutDirIn(allowedRoot, outDir string) error {
	absOut, err := validateArtifactsOutDir(allowedRoot, outDir)
	if err != nil {
		return err
	}
	if _, err := os.Lstat(absOut); err == nil {
		entries, err := os.ReadDir(absOut)
		if err != nil {
			return err
		}
		for _, e := range entries {
			if err := os.RemoveAll(filepath.Join(absOut, e.Name())); err != nil {
				return err
			}
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	return os.MkdirAll(absOut, 0o755)
}

func writeReceipt(outDir string, receipt SmokeReceipt) error {
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(receipt, "", "  ")
	if err != nil {
		return err
	}
	return storage.WriteFileAtomic(filepath.Join(outDir, "smoke.json"), raw, 0o644)
}
