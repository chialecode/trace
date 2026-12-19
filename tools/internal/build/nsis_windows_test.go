//go:build windows

package build

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows/registry"

	"trace.invalid/trace/internal/appdirs"
	"trace.invalid/trace/internal/testutil"
)

// TestCompiledNSISShortcutBehavior compiles the real channel installer scripts
// (assets/installer/{stable,test}.nsh + shortcuts.nsh) through
// PatchInstallerScript and real makensis, then executes isolated installers
// redirected exclusively to temporary Start Menu / Desktop directories and a
// dedicated test HKCU uninstall key so the host user's real shortcuts and
// installations are never touched.
func TestCompiledNSISShortcutBehavior(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real makensis compile and installer execution in -short mode")
	}
	makensis := FindRealMakensis()
	if makensis == "" {
		t.Skip("makensis not installed on this host")
	}
	root, err := filepath.Abs(filepath.Join("..", "..", ".."))
	testutil.NoError(t, err)

	// 1. Verify both real channel scripts compile cleanly without warnings
	//    after PatchInstallerScript (zero execution, compile-only check).
	for _, ch := range []string{ChannelStable, ChannelTest} {
		t.Run("compile_"+ch, func(t *testing.T) {
			id := IdentityOf(ch)
			work := t.TempDir()
			dummyExe := filepath.Join(work, "TRACE.exe")
			testutil.NoError(t, os.WriteFile(dummyExe, []byte("MZ"), 0o644))
			outExe := filepath.Join(work, "setup-"+ch+".exe")
			includeAbs := filepath.Join(root, filepath.FromSlash(id.InstallerInclude))
			nsi := buildMyGoShapedNSI(id.DisplayName, id.DisplayName, id.Identifier, dummyExe, outExe, includeAbs, ch != ChannelStable)
			patched, err := PatchInstallerScript(nsi)
			if err != nil {
				t.Fatalf("PatchInstallerScript(%s): %v", ch, err)
			}
			nsiPath := filepath.Join(work, "installer.nsi")
			testutil.NoError(t, os.WriteFile(nsiPath, patched, 0o644))
			cmd := exec.Command(makensis, "-V2", nsiPath)
			appdirs.SetSubprocessQuiet(cmd)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("makensis(%s) failed: %v\n%s", ch, err, out)
			}
			if strings.Contains(strings.ToLower(string(out)), "warning:") {
				t.Fatalf("makensis(%s) emitted warnings:\n%s", ch, out)
			}
		})
	}

	// 2. Execute isolated test and stable installers to verify runtime behavior
	//    in temporary Start Menu / Desktop folders (never touching real ones).
	work := t.TempDir()
	fakeSM := filepath.Join(work, "sm")
	fakeDT := filepath.Join(work, "dt")
	testutil.NoError(t, os.MkdirAll(fakeSM, 0o755))
	testutil.NoError(t, os.MkdirAll(fakeDT, 0o755))

	const stableTestID = "app.desktop.trace-nsis-unit-stable"
	const testChanTestID = "app.desktop.trace-nsis-unit-test"
	const testRunRegKey = `Software\Microsoft\Windows\CurrentVersion\Uninstall\app.desktop.trace-nsis-unit-run`
	t.Cleanup(func() {
		_ = registry.DeleteKey(registry.CURRENT_USER, `Software\Microsoft\Windows\CurrentVersion\Uninstall\`+stableTestID)
		_ = registry.DeleteKey(registry.CURRENT_USER, `Software\Microsoft\Windows\CurrentVersion\Uninstall\`+testChanTestID)
		_ = registry.DeleteKey(registry.CURRENT_USER, testRunRegKey)
	})

	stableSetup := compileIsolatedSetup(t, makensis, root, work, ChannelStable, stableTestID, fakeSM, fakeDT, testRunRegKey)
	testSetup := compileIsolatedSetup(t, makensis, root, work, ChannelTest, testChanTestID, fakeSM, fakeDT, testRunRegKey)

	// Pre-place stable shortcut sentinels to prove test never clobbers TRACE.lnk.
	stableSM := filepath.Join(fakeSM, "TRACE.lnk")
	stableDT := filepath.Join(fakeDT, "TRACE.lnk")
	past := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
	for _, p := range []string{stableSM, stableDT} {
		testutil.NoError(t, os.WriteFile(p, []byte("stable-sentinel"), 0o644))
		testutil.NoError(t, os.Chtimes(p, past, past))
	}

	keepTime := past
	testInstDir := filepath.Join(work, "inst-test")
	runQuietSetup(t, testSetup, "/S", "/D="+testInstDir)
	for _, dir := range []string{fakeSM, fakeDT} {
		assertFileExists(t, filepath.Join(dir, "TRACE Test.lnk"), true)
		assertSentinelUnchanged(t, filepath.Join(dir, "TRACE.lnk"), "stable-sentinel", past)
	}
	stableAutoVal := appdirs.AutostartValueNameForChannel(ChannelStable)
	testAutoVal := appdirs.AutostartValueNameForChannel(ChannelTest)
	runKey, _, err := registry.CreateKey(registry.CURRENT_USER, testRunRegKey, registry.SET_VALUE|registry.QUERY_VALUE)
	if err != nil {
		t.Fatalf("create isolated test Run key: %v", err)
	}
	if err := runKey.SetStringValue(stableAutoVal, `"C:\Apps\trace\TRACE.exe" --background`); err != nil {
		runKey.Close()
		t.Fatal(err)
	}
	if err := runKey.SetStringValue(testAutoVal, `"C:\Apps\trace-test\TRACE.exe" --background`); err != nil {
		runKey.Close()
		t.Fatal(err)
	}
	runKey.Close()

	runQuietSetup(t, testSetup, "/S")
	for _, dir := range []string{fakeSM, fakeDT} {
		assertSentinelUnchanged(t, filepath.Join(dir, "TRACE.lnk"), "stable-sentinel", past)
	}
	// 2f. Stable silent first install & silent over-install (neither Start Menu nor Desktop regenerated).
	_ = os.Remove(stableSM)
	_ = os.Remove(stableDT)
	stableInstDir := filepath.Join(work, "Programs", "TRACE")
	runQuietSetup(t, stableSetup, "/S", "/D="+stableInstDir)
	assertFileExists(t, stableSM, true)
	assertFileExists(t, stableDT, true)

	// Simulate the previous installation's NTFS spelling and upgrade in place.
	verifyName := func(parent, want string) {
		t.Helper()
		entries, err := os.ReadDir(parent)
		testutil.NoError(t, err)
		for _, e := range entries {
			if e.Name() == want {
				return
			}
		}
		t.Fatalf("%s missing in %v", want, entries)
	}
	verifyName(stableInstDir, "TRACE.exe")
	testutil.NoError(t, os.Rename(filepath.Join(stableInstDir, "TRACE.exe"), filepath.Join(stableInstDir, "trace.exe")))
	lowerDir := filepath.Join(work, "Programs", "trace")
	testutil.NoError(t, os.Rename(stableInstDir, lowerDir))
	runQuietSetup(t, stableSetup, "/S", "/D="+lowerDir)
	verifyName(filepath.Dir(stableInstDir), "TRACE")
	verifyName(stableInstDir, "TRACE.exe")
	if got, ok, err := LookupInstall(stableTestID); err != nil || !ok || got.Location != stableInstDir {
		t.Fatalf("install entry: %+v, %v", got, err)
	}
	// Delete both and silently over-install stable: neither should be created.
	testutil.NoError(t, os.Remove(stableSM))
	testutil.NoError(t, os.Remove(stableDT))
	runQuietSetup(t, stableSetup, "/S", "/D="+stableInstDir)
	assertFileExists(t, stableSM, false)
	assertFileExists(t, stableDT, false)

	// Present Start Menu on stable over-install stays untouched with exact timestamp.
	testutil.NoError(t, os.WriteFile(stableSM, []byte("keep-stable-sm"), 0o644))
	testutil.NoError(t, os.Chtimes(stableSM, keepTime, keepTime))
	runQuietSetup(t, stableSetup, "/S", "/D="+stableInstDir)
	assertSentinelUnchanged(t, stableSM, "keep-stable-sm", keepTime)
	assertFileExists(t, stableDT, false)

	// A portable profile and a custom library can both be inside the install tree.
	userFiles := []string{"portable.flag", "trace-data/settings.json", "custom/video.mp4"}
	for _, name := range userFiles {
		path := filepath.Join(stableInstDir, name)
		testutil.NoError(t, os.MkdirAll(filepath.Dir(path), 0700))
		testutil.NoError(t, os.WriteFile(path, []byte("user data"), 0600))
	}
	runQuietSetup(t, filepath.Join(stableInstDir, "Uninstall.exe"), "/S")
	waitUntilRemoved(t, filepath.Join(stableInstDir, "Uninstall.exe"))
	assertFileExists(t, filepath.Join(stableInstDir, "TRACE.exe"), false)
	for _, name := range userFiles {
		data, err := os.ReadFile(filepath.Join(stableInstDir, name))
		if err != nil || string(data) != "user data" {
			t.Fatalf("uninstall damaged %s: %v", name, err)
		}
	}
	assertFileExists(t, stableSM, false)
	if _, ok, _ := LookupInstall(stableTestID); ok {
		t.Fatal("stable uninstall left registry entry")
	}
	assertTestRegStringAbsent(t, testRunRegKey, stableAutoVal)
	assertTestRegStringValue(t, testRunRegKey, testAutoVal, `"C:\Apps\trace-test\TRACE.exe" --background`)

	// 2g. Test channel install & full uninstall: removes only test channel's autostart value.

	runQuietSetup(t, testSetup, "/S", "/NODESKTOP", "/D="+testInstDir)
	runQuietSetup(t, filepath.Join(testInstDir, "Uninstall.exe"), "/S")
	waitUntilRemoved(t, testInstDir)
	if _, ok, _ := LookupInstall(testChanTestID); ok {
		t.Fatal("test channel uninstall left registry entry")
	}
	assertTestRegStringAbsent(t, testRunRegKey, testAutoVal)
}

func compileIsolatedSetup(t *testing.T, makensis, root, work, ch, testID, fakeSM, fakeDT, fakeRunRegKey string) string {
	t.Helper()
	id := IdentityOf(ch)
	chWork := filepath.Join(work, "build-"+ch)
	testutil.NoError(t, os.MkdirAll(chWork, 0o755))
	dummyExe := filepath.Join(chWork, "TRACE.exe")
	testutil.NoError(t, os.WriteFile(dummyExe, []byte("MZ"), 0o644))

	// Copy the channel .nsh and shortcuts.nsh into chWork, redirecting only
	// $SMPROGRAMS, $DESKTOP, and the HKCU Run key to isolated test locations
	// while keeping 100% of the control flow verbatim.
	redirect := func(raw []byte) []byte {
		raw = bytes.ReplaceAll(raw, []byte("$LOCALAPPDATA"), []byte(work))
		raw = bytes.ReplaceAll(raw, []byte("$SMPROGRAMS"), []byte(fakeSM))
		raw = bytes.ReplaceAll(raw, []byte("$DESKTOP"), []byte(fakeDT))
		raw = bytes.ReplaceAll(raw, []byte(`Software\Microsoft\Windows\CurrentVersion\Run`), []byte(fakeRunRegKey))
		return raw
	}
	shortcutsRaw, err := os.ReadFile(filepath.Join(root, "assets", "installer", "shortcuts.nsh"))
	testutil.NoError(t, err)
	testutil.NoError(t, os.WriteFile(filepath.Join(chWork, "shortcuts.nsh"), redirect(shortcutsRaw), 0o644))
	chanBase := filepath.Base(id.InstallerInclude)
	chanRaw, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(id.InstallerInclude)))
	testutil.NoError(t, err)
	chanInclude := filepath.Join(chWork, chanBase)
	testutil.NoError(t, os.WriteFile(chanInclude, chanRaw, 0o644))

	outExe := filepath.Join(chWork, "setup-"+ch+".exe")
	nsi := buildMyGoShapedNSI(id.DisplayName, id.DisplayName, testID, dummyExe, outExe, chanInclude, ch != ChannelStable)
	patched, err := PatchInstallerScript(nsi)
	if err != nil {
		t.Fatalf("PatchInstallerScript(%s): %v", ch, err)
	}
	isolatedNSI := redirect(patched)
	nsiPath := filepath.Join(chWork, "installer.nsi")
	testutil.NoError(t, os.WriteFile(nsiPath, isolatedNSI, 0o644))
	cmd := exec.Command(makensis, "-V2", nsiPath)
	appdirs.SetSubprocessQuiet(cmd)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("makensis(%s): %v\n%s", ch, err, out)
	}
	return outExe
}

func buildMyGoShapedNSI(displayName, shortcut, identifier, dummyExe, outExe, includeAbs string, renamed bool) []byte {
	uninstallKey := `Software\Microsoft\Windows\CurrentVersion\Uninstall\` + identifier
	renamedBlock := ""
	if renamed {
		renamedBlock = "  Delete \"$SMPROGRAMS\\trace.lnk\"\n" +
			"  IfFileExists \"$DESKTOP\\trace.lnk\" 0 +3\n" +
			"  Delete \"$DESKTOP\\trace.lnk\"\n" +
			"  Call CreateDesktopShortcut\n"
	}
	script := `Unicode true
ManifestDPIAware true
SetCompressor /SOLID lzma
Name "` + displayName + `"
OutFile "` + outExe + `"
InstallDir "$LOCALAPPDATA\Programs\trace-nsis-unit-default"
InstallDirRegKey HKCU "` + uninstallKey + `" "InstallLocation"
RequestExecutionLevel user
BrandingText " "
!define MUI_FINISHPAGE_RUN "$INSTDIR\TRACE.exe"
!define MUI_FINISHPAGE_SHOWREADME
!define MUI_FINISHPAGE_SHOWREADME_TEXT "$(MYGO_DESKTOP_SHORTCUT)"
!define MUI_FINISHPAGE_SHOWREADME_FUNCTION CreateDesktopShortcut
!include "MUI2.nsh"
!insertmacro MUI_PAGE_DIRECTORY
!insertmacro MUI_PAGE_INSTFILES
!insertmacro MUI_PAGE_FINISH
!insertmacro MUI_UNPAGE_CONFIRM
!insertmacro MUI_UNPAGE_INSTFILES
!insertmacro MUI_LANGUAGE "SimpChinese"
LangString MYGO_DESKTOP_SHORTCUT ${LANG_SIMPCHINESE} "创建桌面快捷方式"
!include "` + includeAbs + `"
!ifmacrodef customInit
Function .onInit
  !insertmacro customInit
FunctionEnd
!endif

Section
  SetOutPath "$INSTDIR"
  File "` + dummyExe + `"
  WriteUninstaller "$INSTDIR\Uninstall.exe"
` + renamedBlock + `  CreateShortCut "$SMPROGRAMS\` + shortcut + `.lnk" "$INSTDIR\TRACE.exe"
  WriteRegStr HKCU "` + uninstallKey + `" "DisplayName" "` + displayName + `"
  WriteRegStr HKCU "` + uninstallKey + `" "DisplayVersion" "0.1.0-test"
  WriteRegStr HKCU "` + uninstallKey + `" "InstallLocation" "$INSTDIR"
  WriteRegStr HKCU "` + uninstallKey + `" "UninstallString" '"$INSTDIR\Uninstall.exe"'
  WriteRegStr HKCU "` + uninstallKey + `" "QuietUninstallString" '"$INSTDIR\Uninstall.exe" /S'
  !ifmacrodef customInstall
    !insertmacro customInstall
  !endif
SectionEnd

Function CreateDesktopShortcut
  SetOutPath "$INSTDIR"
  CreateShortCut "$DESKTOP\` + shortcut + `.lnk" "$INSTDIR\TRACE.exe"
FunctionEnd

Function un.DeleteShortcut
  Exch $0
  Delete $0
  Pop $0
FunctionEnd

Section "Uninstall"
  Push "$SMPROGRAMS\` + shortcut + `.lnk"
  Call un.DeleteShortcut
  Push "$DESKTOP\` + shortcut + `.lnk"
  Call un.DeleteShortcut
  !ifmacrodef customUnInstall
    !insertmacro customUnInstall
  !endif
  DeleteRegKey HKCU "` + uninstallKey + `"
  RMDir /r "$INSTDIR"
SectionEnd
`
	return append([]byte{0xEF, 0xBB, 0xBF}, script...)
}

func runQuietSetup(t *testing.T, exe string, args ...string) {
	t.Helper()
	cmd := exec.Command(exe, args...)
	appdirs.SetSubprocessQuiet(cmd)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%s %v failed: %v\n%s", filepath.Base(exe), args, err, out)
	}
}

func assertFileExists(t *testing.T, path string, want bool) {
	t.Helper()
	_, err := os.Stat(path)
	got := err == nil
	if got != want {
		t.Fatalf("%s exists=%v, want %v (err=%v)", filepath.Base(path), got, want, err)
	}
}

func assertSentinelUnchanged(t *testing.T, path, wantBody string, wantModTime time.Time) {
	t.Helper()
	st, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", filepath.Base(path), err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", filepath.Base(path), err)
	}
	if string(raw) != wantBody {
		t.Fatalf("%s content changed: got %q, want %q", filepath.Base(path), string(raw), wantBody)
	}
	if !st.ModTime().Equal(wantModTime) {
		t.Fatalf("%s ModTime changed: got %s, want %s", filepath.Base(path), st.ModTime().UTC().Format(time.RFC3339Nano), wantModTime.UTC().Format(time.RFC3339Nano))
	}
}

func waitUntilRemoved(t *testing.T, dir string) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		if _, err := os.Stat(dir); os.IsNotExist(err) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("uninstaller left %s behind", dir)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func assertTestRegStringValue(t *testing.T, subkey, name, want string) {
	t.Helper()
	k, err := registry.OpenKey(registry.CURRENT_USER, subkey, registry.QUERY_VALUE)
	if err != nil {
		t.Fatalf("open %s: %v", subkey, err)
	}
	defer k.Close()
	got, _, err := k.GetStringValue(name)
	if err != nil {
		t.Fatalf("read %s\\%s: %v", subkey, name, err)
	}
	if got != want {
		t.Fatalf("%s\\%s = %q, want %q", subkey, name, got, want)
	}
}

func assertTestRegStringAbsent(t *testing.T, subkey, name string) {
	t.Helper()
	k, err := registry.OpenKey(registry.CURRENT_USER, subkey, registry.QUERY_VALUE)
	if err != nil {
		t.Fatalf("open %s: %v", subkey, err)
	}
	defer k.Close()
	if got, _, err := k.GetStringValue(name); err == nil {
		t.Fatalf("%s\\%s still exists with value %q", subkey, name, got)
	} else if err != registry.ErrNotExist {
		t.Fatalf("read %s\\%s: %v", subkey, name, err)
	}
}
