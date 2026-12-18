package main

import (
	"archive/zip"
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"encoding/json"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf16"

	"trace.invalid/trace/internal/companionapi"
	"trace.invalid/trace/tools/internal/build"
)

func TestBuildMobilePipelineWithoutAndroidSDK(t *testing.T) {
	root := t.TempDir()
	// Minimal repo layout with git repo so devInfo() works locally without touching the real workspace.
	writeFile := func(rel, content string) {
		t.Helper()
		full := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeFile("mygo.json", `{"name":"trace","version":"0.1.0"}`+"\n")
	writeFile("LICENSE", "MIT License\n")
	origMobileCfg := `{
  "name": "TRACE",
  "slug": "trace",
  "identifier": "app.desktop.trace",
  "version": "0.1.0",
  "icon": "../../assets/icon.png",
  "resources": ["../../LICENSE"],
  "android": {
    "minSdk": 26,
    "permissions": ["CAMERA"]
  }
}
`
	writeFile("cmd/trace-mobile/mygo.json", origMobileCfg)
	if _, err := build.Git(root, "init"); err != nil {
		t.Fatalf("git init: %v", err)
	}
	if _, err := build.Git(root, "config", "user.email", "test@example.com"); err != nil {
		t.Fatal(err)
	}
	if _, err := build.Git(root, "config", "user.name", "Test"); err != nil {
		t.Fatal(err)
	}
	if _, err := build.Git(root, "add", "."); err != nil {
		t.Fatal(err)
	}
	if _, err := build.Git(root, "commit", "-m", "init"); err != nil {
		t.Fatal(err)
	}

	stageDevDir := filepath.Join(root, "isolated-dev-data", "mobile-updates")
	// Pre-populate an older APK in stageDevDir to verify pruning on -stage-dev.
	if err := os.MkdirAll(stageDevDir, 0o700); err != nil {
		t.Fatal(err)
	}
	oldStaged := filepath.Join(stageDevDir, "trace-dev-old.apk")
	if err := os.WriteFile(oldStaged, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}

	runAt := func(ts time.Time, abi string) mobileBuildSummary {
		t.Helper()
		var gotPlatform, gotLDFlags string
		var seenCfgVersionCode int
		var logBuf bytes.Buffer
		sum, err := buildMobileWith(mobileBuildOptions{
			Root:        root,
			Now:         ts,
			ABI:         abi,
			StageDev:    true,
			StageDevDir: stageDevDir,
			Output:      &logBuf,
			GenerateNotices: func(_ string, outPath string) error {
				return os.WriteFile(outPath, []byte("Synthetic Mobile Third-Party Notices\n"), 0o644)
			},
			RunAndroidBuild: func(mobileDir, outAbs, platform, ldflags string) (string, error) {
				gotPlatform = platform
				gotLDFlags = ldflags
				rawCfg, err := os.ReadFile(filepath.Join(mobileDir, "mygo.json"))
				if err != nil {
					return "", err
				}
				var cfg struct {
					Slug       string   `json:"slug"`
					Identifier string   `json:"identifier"`
					Version    string   `json:"version"`
					Resources  []string `json:"resources"`
					Android    struct {
						VersionCode int `json:"versionCode"`
					} `json:"android"`
				}
				if err := json.Unmarshal(rawCfg, &cfg); err != nil {
					return "", err
				}
				seenCfgVersionCode = cfg.Android.VersionCode
				if cfg.Identifier != companionapi.AndroidPackageDev {
					t.Fatalf("temp mygo.json identifier = %q, want %q", cfg.Identifier, companionapi.AndroidPackageDev)
				}
				// Verify notices resource was wired into temp mygo.json.
				hasNotices := false
				for _, r := range cfg.Resources {
					if strings.HasSuffix(r, "THIRD-PARTY-NOTICES.txt") {
						hasNotices = true
					}
				}
				if !hasNotices {
					t.Fatalf("temp mygo.json missing THIRD-PARTY-NOTICES.txt resource: %v", cfg.Resources)
				}
				abis := []string{"arm64-v8a", "armeabi-v7a", "x86_64"}
				if platform == "android/amd64" {
					abis = []string{"x86_64"}
				}
				apkPath := filepath.Join(outAbs, "android", cfg.Slug+"-"+cfg.Version+".apk")
				writePkgTestAPK(t, apkPath, cfg.Identifier, cfg.Version, int32(cfg.Android.VersionCode), abis)
				return "fake mygo android build ok\n", nil
			},
		})
		if err != nil {
			t.Fatalf("buildMobileWith failed: %v\nlog:\n%s", err, logBuf.String())
		}
		if strings.Contains(logBuf.String(), root) {
			t.Fatalf("mobile build output leaked local root path: %s", logBuf.String())
		}
		if !strings.Contains(gotLDFlags, "-X main.channel=dev") || !strings.Contains(gotLDFlags, "-X main.version="+sum.Version) {
			t.Fatalf("unexpected MYGO_LDFLAGS: %q", gotLDFlags)
		}
		if abi == "amd64" && gotPlatform != "android/amd64" {
			t.Fatalf("got platform %q, want android/amd64", gotPlatform)
		}
		if sum.VersionCode != int64(seenCfgVersionCode) {
			t.Fatalf("summary versionCode %d != config %d", sum.VersionCode, seenCfgVersionCode)
		}
		return sum
	}

	t1 := time.Date(2026, 12, 17, 6, 10, 0, 0, time.UTC)
	s1 := runAt(t1, "amd64")
	if s1.PackageName != companionapi.AndroidPackageDev || !slices.Equal(s1.ABIs, []string{"x86_64"}) || !s1.StagedDev {
		t.Fatalf("unexpected s1 summary: %+v", s1)
	}

	// Second build 1 minute later must increase versionCode monotonically and prune previous APK in dist/ and stageDevDir!
	t2 := t1.Add(time.Minute)
	s2 := runAt(t2, "all")
	if s2.VersionCode <= s1.VersionCode {
		t.Fatalf("versionCode did not increase monotonically: s1=%d s2=%d", s1.VersionCode, s2.VersionCode)
	}
	if !slices.Equal(s2.ABIs, []string{"arm64-v8a", "armeabi-v7a", "x86_64"}) {
		t.Fatalf("unexpected s2 ABIs: %v", s2.ABIs)
	}

	// Original cmd/trace-mobile/mygo.json must be restored verbatim by build.WithConfig.
	afterCfg, err := os.ReadFile(filepath.Join(root, "cmd", "trace-mobile", "mygo.json"))
	if err != nil {
		t.Fatal(err)
	}
	if string(afterCfg) != origMobileCfg {
		t.Fatalf("cmd/trace-mobile/mygo.json was not restored")
	}

	// dist/trace-mobile/dev/ must contain only latest APK + LICENSE + THIRD-PARTY-NOTICES.txt + VERSION.txt + SHA256SUMS.txt.
	distDir := filepath.Join(root, "dist", "trace-mobile", "dev")
	if _, err := build.VerifySums(distDir, "SHA256SUMS.txt"); err != nil {
		t.Fatalf("VerifySums failed: %v", err)
	}
	distEntries, err := os.ReadDir(distDir)
	if err != nil {
		t.Fatal(err)
	}
	var distAPKs []string
	for _, ent := range distEntries {
		if strings.HasSuffix(ent.Name(), ".apk") {
			distAPKs = append(distAPKs, ent.Name())
		}
	}
	if !slices.Equal(distAPKs, []string{s2.FileName}) {
		t.Fatalf("dist/trace-mobile/dev APKs = %v, want only [%s]", distAPKs, s2.FileName)
	}

	// stageDevDir must contain only the latest staged APK (old APK pruned).
	stagedEntries, err := os.ReadDir(stageDevDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(stagedEntries) != 1 || !strings.HasSuffix(stagedEntries[0].Name(), ".apk") {
		t.Fatalf("expected exactly 1 staged APK in stageDevDir, got %d", len(stagedEntries))
	}
	if _, err := os.Stat(oldStaged); !os.IsNotExist(err) {
		t.Fatalf("expected old staged APK to be pruned")
	}
}

func TestResolveDevMobileUpdatesDirNeverTouchesStable(t *testing.T) {
	dir, err := resolveDevMobileUpdatesDir()
	if err != nil {
		t.Fatalf("resolveDevMobileUpdatesDir failed: %v", err)
	}
	norm := strings.ToLower(filepath.ToSlash(dir))
	if !strings.HasSuffix(norm, "/trace-dev/mobile-updates") {
		t.Fatalf("dev mobile-updates dir must end with /trace-dev/mobile-updates, got %q", norm)
	}
}

// writePkgTestAPK builds a minimal valid signed APK for package-pipeline unit tests
// without depending on Android SDK or external tools.
func writePkgTestAPK(t *testing.T, path, pkgName, verName string, verCode int32, abis []string) {
	t.Helper()
	var zbuf bytes.Buffer
	zw := zip.NewWriter(&zbuf)
	w, err := zw.Create("classes.dex")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = w.Write([]byte("dex\n035\x00pkg-test"))
	mw, err := zw.Create("AndroidManifest.xml")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = mw.Write(encodePkgTestAXML(pkgName, verName, verCode))
	for _, abi := range abis {
		sw, err := zw.Create("lib/" + abi + "/libmygoapp.so")
		if err != nil {
			t.Fatal(err)
		}
		_, _ = sw.Write([]byte("\x7fELF" + abi))
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "TRACE Package Test"},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(24 * time.Hour),
	}
	certDER, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}

	raw := zbuf.Bytes()
	eocdPos := len(raw) - 22
	cdOffset := int(binary.LittleEndian.Uint32(raw[eocdPos+16 : eocdPos+20]))
	lenPref := func(b []byte) []byte {
		out := make([]byte, 4+len(b))
		binary.LittleEndian.PutUint32(out[0:4], uint32(len(b)))
		copy(out[4:], b)
		return out
	}
	signedData := lenPref(append(lenPref([]byte{1, 2, 3}), lenPref(lenPref(certDER))...))
	signers := lenPref(lenPref(signedData))
	pair := make([]byte, 8+4+len(signers))
	binary.LittleEndian.PutUint64(pair[0:8], uint64(4+len(signers)))
	binary.LittleEndian.PutUint32(pair[8:12], 0x7109871a) // v2
	copy(pair[12:], signers)

	blockSize := uint64(len(pair) + 8 + 16)
	var blk bytes.Buffer
	_ = binary.Write(&blk, binary.LittleEndian, blockSize)
	blk.Write(pair)
	_ = binary.Write(&blk, binary.LittleEndian, blockSize)
	blk.WriteString("APK Sig Block 42")

	var out bytes.Buffer
	out.Write(raw[:cdOffset])
	out.Write(blk.Bytes())
	tail := bytes.Clone(raw[cdOffset:])
	binary.LittleEndian.PutUint32(tail[len(tail)-22+16:len(tail)-22+20], uint32(cdOffset+blk.Len()))
	out.Write(tail)

	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, out.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

func encodePkgTestAXML(pkgName, verName string, verCode int32) []byte {
	pool := []string{
		"versionCode",
		"versionName",
		"minSdkVersion",
		"http://schemas.android.com/apk/res/android",
		"manifest",
		"uses-sdk",
		"package",
		pkgName,
		verName,
	}
	resMap := []uint32{0x0101021b, 0x0101021c, 0x0101020c}

	offsets := make([]uint32, len(pool))
	var sdata bytes.Buffer
	for i, s := range pool {
		offsets[i] = uint32(sdata.Len())
		u16Len := len(utf16.Encode([]rune(s)))
		sdata.WriteByte(byte(u16Len))
		sdata.WriteByte(byte(len(s)))
		sdata.WriteString(s)
		sdata.WriteByte(0)
	}
	for sdata.Len()%4 != 0 {
		sdata.WriteByte(0)
	}
	stringsStart := uint32(28 + len(pool)*4)
	var sp bytes.Buffer
	_ = binary.Write(&sp, binary.LittleEndian, uint16(0x0001))
	_ = binary.Write(&sp, binary.LittleEndian, uint16(28))
	_ = binary.Write(&sp, binary.LittleEndian, stringsStart+uint32(sdata.Len()))
	_ = binary.Write(&sp, binary.LittleEndian, uint32(len(pool)))
	_ = binary.Write(&sp, binary.LittleEndian, uint32(0))
	_ = binary.Write(&sp, binary.LittleEndian, uint32(1<<8))
	_ = binary.Write(&sp, binary.LittleEndian, stringsStart)
	_ = binary.Write(&sp, binary.LittleEndian, uint32(0))
	for _, o := range offsets {
		_ = binary.Write(&sp, binary.LittleEndian, o)
	}
	sp.Write(sdata.Bytes())

	var rm bytes.Buffer
	_ = binary.Write(&rm, binary.LittleEndian, uint16(0x0180))
	_ = binary.Write(&rm, binary.LittleEndian, uint16(8))
	_ = binary.Write(&rm, binary.LittleEndian, uint32(8+len(resMap)*4))
	for _, id := range resMap {
		_ = binary.Write(&rm, binary.LittleEndian, id)
	}

	type attr struct {
		ns, name, raw int32
		typ           uint8
		val           uint32
	}
	startElem := func(nameIdx int32, attrs []attr) []byte {
		var body bytes.Buffer
		_ = binary.Write(&body, binary.LittleEndian, int32(-1))
		_ = binary.Write(&body, binary.LittleEndian, nameIdx)
		_ = binary.Write(&body, binary.LittleEndian, uint16(20))
		_ = binary.Write(&body, binary.LittleEndian, uint16(20))
		_ = binary.Write(&body, binary.LittleEndian, uint16(len(attrs)))
		_ = binary.Write(&body, binary.LittleEndian, uint16(0))
		_ = binary.Write(&body, binary.LittleEndian, uint16(0))
		_ = binary.Write(&body, binary.LittleEndian, uint16(0))
		for _, a := range attrs {
			_ = binary.Write(&body, binary.LittleEndian, a.ns)
			_ = binary.Write(&body, binary.LittleEndian, a.name)
			_ = binary.Write(&body, binary.LittleEndian, a.raw)
			_ = binary.Write(&body, binary.LittleEndian, uint16(8))
			body.WriteByte(0)
			body.WriteByte(a.typ)
			_ = binary.Write(&body, binary.LittleEndian, a.val)
		}
		var chunk bytes.Buffer
		_ = binary.Write(&chunk, binary.LittleEndian, uint16(0x0102))
		_ = binary.Write(&chunk, binary.LittleEndian, uint16(16))
		_ = binary.Write(&chunk, binary.LittleEndian, uint32(16+body.Len()))
		_ = binary.Write(&chunk, binary.LittleEndian, uint32(1))
		_ = binary.Write(&chunk, binary.LittleEndian, int32(-1))
		chunk.Write(body.Bytes())
		return chunk.Bytes()
	}
	endElem := func(nameIdx int32) []byte {
		var chunk bytes.Buffer
		_ = binary.Write(&chunk, binary.LittleEndian, uint16(0x0103))
		_ = binary.Write(&chunk, binary.LittleEndian, uint16(16))
		_ = binary.Write(&chunk, binary.LittleEndian, uint32(24))
		_ = binary.Write(&chunk, binary.LittleEndian, uint32(1))
		_ = binary.Write(&chunk, binary.LittleEndian, int32(-1))
		_ = binary.Write(&chunk, binary.LittleEndian, int32(-1))
		_ = binary.Write(&chunk, binary.LittleEndian, nameIdx)
		return chunk.Bytes()
	}

	var inner bytes.Buffer
	inner.Write(sp.Bytes())
	inner.Write(rm.Bytes())
	inner.Write(startElem(4, []attr{
		{ns: -1, name: 6, raw: 7, typ: 0x03, val: 7},
		{ns: 3, name: 0, raw: -1, typ: 0x10, val: uint32(verCode)},
		{ns: 3, name: 1, raw: 8, typ: 0x03, val: 8},
	}))
	inner.Write(startElem(5, []attr{
		{ns: 3, name: 2, raw: -1, typ: 0x10, val: 26},
	}))
	inner.Write(endElem(5))
	inner.Write(endElem(4))

	var root bytes.Buffer
	_ = binary.Write(&root, binary.LittleEndian, uint16(0x0003))
	_ = binary.Write(&root, binary.LittleEndian, uint16(8))
	_ = binary.Write(&root, binary.LittleEndian, uint32(8+inner.Len()))
	root.Write(inner.Bytes())
	return root.Bytes()
}
