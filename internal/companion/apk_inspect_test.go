package companion

import (
	"archive/zip"
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"encoding/hex"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf16"

	"trace.invalid/trace/internal/companionapi"
)

type syntheticAPKOptions struct {
	PackageName      string
	VersionName      string
	VersionCode      int32
	VersionCodeMajor int32
	HasVersionMajor  bool
	MinSDK           int32
	UTF8Strings      bool
	ABIs             []string
	OmitClassesDex   bool
	OmitManifest     bool
	ManifestOverride []byte
	SigSchemeID      uint32 // 0 => unsigned
	CertDER          []byte
	CorruptCert      bool
	ExtraEntries     map[string][]byte
}

func makeTestX509CertDER(t *testing.T, cn string) ([]byte, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate ecdsa key: %v", err)
	}
	now := time.Now().UTC()
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: cn},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create certificate: %v", err)
	}
	sum := sha256.Sum256(der)
	return der, hex.EncodeToString(sum[:])
}

func buildSyntheticAPKFile(t *testing.T, path string, opt syntheticAPKOptions) (certSHA string) {
	t.Helper()
	if opt.PackageName == "" {
		opt.PackageName = companionapi.AndroidPackageDev
	}
	if opt.VersionName == "" {
		opt.VersionName = "0.1.1-dev.202612171200"
	}
	if opt.VersionCode == 0 {
		opt.VersionCode = 179751200
	}
	if opt.MinSDK == 0 {
		opt.MinSDK = 26
	}

	var zipBuf bytes.Buffer
	zw := zip.NewWriter(&zipBuf)
	if !opt.OmitClassesDex {
		w, err := zw.Create("classes.dex")
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write([]byte("dex\n035\x00synthetic-dex-payload"))
	}
	if !opt.OmitManifest {
		manifest := opt.ManifestOverride
		if manifest == nil {
			manifest = encodeSyntheticAXML(opt)
		}
		w, err := zw.Create("AndroidManifest.xml")
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write(manifest)
	}
	for _, abi := range opt.ABIs {
		w, err := zw.Create("lib/" + abi + "/libmygoapp.so")
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write([]byte("\x7fELFsynthetic-so-" + abi))
	}
	for name, content := range opt.ExtraEntries {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write(content)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	raw := zipBuf.Bytes()

	if opt.SigSchemeID != 0 {
		certDER := opt.CertDER
		if opt.CorruptCert {
			certDER = []byte("not-a-valid-x509-der-certificate")
		} else if len(certDER) == 0 {
			certDER, certSHA = makeTestX509CertDER(t, "TRACE Test Signer")
		} else {
			sum := sha256.Sum256(certDER)
			certSHA = hex.EncodeToString(sum[:])
		}
		raw = injectAPKSigningBlock(t, raw, opt.SigSchemeID, certDER)
	}

	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	return certSHA
}

func injectAPKSigningBlock(t *testing.T, zipBytes []byte, schemeID uint32, certDER []byte) []byte {
	t.Helper()
	// Locate EOCD (last 22 bytes since zip.Writer wrote no archive comment).
	eocdPos := len(zipBytes) - 22
	if eocdPos < 0 || binary.LittleEndian.Uint32(zipBytes[eocdPos:eocdPos+4]) != 0x06054b50 {
		t.Fatalf("could not locate EOCD in synthetic zip")
	}
	cdOffset := int(binary.LittleEndian.Uint32(zipBytes[eocdPos+16 : eocdPos+20]))

	lenPref := func(b []byte) []byte {
		out := make([]byte, 4+len(b))
		binary.LittleEndian.PutUint32(out[0:4], uint32(len(b)))
		copy(out[4:], b)
		return out
	}

	digests := lenPref([]byte{1, 2, 3, 4})
	certs := lenPref(lenPref(certDER))
	signedDataContent := append(digests, certs...)
	if schemeID == apkSigSchemeV3ID || schemeID == apkSigSchemeV31ID {
		var sdkRange [8]byte
		binary.LittleEndian.PutUint32(sdkRange[0:4], 28)
		binary.LittleEndian.PutUint32(sdkRange[4:8], 0x7fffffff)
		signedDataContent = append(signedDataContent, sdkRange[:]...)
	}
	signedData := lenPref(signedDataContent)
	signer := lenPref(signedData)
	signers := lenPref(signer)

	pair := make([]byte, 8+4+len(signers))
	binary.LittleEndian.PutUint64(pair[0:8], uint64(4+len(signers)))
	binary.LittleEndian.PutUint32(pair[8:12], schemeID)
	copy(pair[12:], signers)

	sizeOfBlock := uint64(len(pair) + 8 + 16)
	var block bytes.Buffer
	_ = binary.Write(&block, binary.LittleEndian, sizeOfBlock)
	block.Write(pair)
	_ = binary.Write(&block, binary.LittleEndian, sizeOfBlock)
	block.WriteString(apkSigBlockMagic)

	var out bytes.Buffer
	out.Write(zipBytes[:cdOffset])
	out.Write(block.Bytes())
	cdAndEOCD := bytes.Clone(zipBytes[cdOffset:])
	newEOCDPos := len(cdAndEOCD) - 22
	newCDOffset := uint32(cdOffset + block.Len())
	binary.LittleEndian.PutUint32(cdAndEOCD[newEOCDPos+16:newEOCDPos+20], newCDOffset)
	out.Write(cdAndEOCD)
	return out.Bytes()
}

func encodeSyntheticAXML(opt syntheticAPKOptions) []byte {
	// String table indices 0..3 map 1-to-1 to resMap attribute resource IDs.
	pool := []string{
		"versionCode",      // 0 -> attrResIDVersionCode
		"versionName",      // 1 -> attrResIDVersionName
		"minSdkVersion",    // 2 -> attrResIDMinSDK
		"versionCodeMajor", // 3 -> attrResIDVersionCodeMaj
		androidNamespaceURI,
		"manifest",
		"uses-sdk",
		"package",
		opt.PackageName,
		opt.VersionName,
	}
	resMap := []uint32{
		attrResIDVersionCode,
		attrResIDVersionName,
		attrResIDMinSDK,
		attrResIDVersionCodeMaj,
	}

	strPoolChunk := buildAXMLStringPoolChunk(pool, opt.UTF8Strings)
	resMapChunk := buildAXMLResourceMapChunk(resMap)

	type axmlAttr struct {
		ns, name, raw int32
		typ           uint8
		data          uint32
	}
	manifestAttrs := []axmlAttr{
		{ns: -1, name: 7, raw: 8, typ: resAttrTypeString, data: 8},
		{ns: 4, name: 0, raw: -1, typ: resAttrTypeIntDec, data: uint32(opt.VersionCode)},
		{ns: 4, name: 1, raw: 9, typ: resAttrTypeString, data: 9},
	}
	if opt.HasVersionMajor {
		manifestAttrs = append(manifestAttrs, axmlAttr{
			ns: 4, name: 3, raw: -1, typ: resAttrTypeIntDec, data: uint32(opt.VersionCodeMajor),
		})
	}
	usesSDKAttrs := []axmlAttr{
		{ns: 4, name: 2, raw: -1, typ: resAttrTypeIntDec, data: uint32(opt.MinSDK)},
	}

	buildStartElem := func(nameIdx int32, attrs []axmlAttr) []byte {
		var body bytes.Buffer
		_ = binary.Write(&body, binary.LittleEndian, int32(-1)) // ns
		_ = binary.Write(&body, binary.LittleEndian, nameIdx)
		_ = binary.Write(&body, binary.LittleEndian, uint16(20))         // attrStart
		_ = binary.Write(&body, binary.LittleEndian, uint16(20))         // attrSize
		_ = binary.Write(&body, binary.LittleEndian, uint16(len(attrs))) // attrCount
		_ = binary.Write(&body, binary.LittleEndian, uint16(0))          // idIndex
		_ = binary.Write(&body, binary.LittleEndian, uint16(0))          // classIndex
		_ = binary.Write(&body, binary.LittleEndian, uint16(0))          // styleIndex
		for _, a := range attrs {
			_ = binary.Write(&body, binary.LittleEndian, a.ns)
			_ = binary.Write(&body, binary.LittleEndian, a.name)
			_ = binary.Write(&body, binary.LittleEndian, a.raw)
			_ = binary.Write(&body, binary.LittleEndian, uint16(8)) // typedValue.size
			body.WriteByte(0)                                       // res0
			body.WriteByte(a.typ)
			_ = binary.Write(&body, binary.LittleEndian, a.data)
		}
		hdrSize := uint16(16)
		chunkSize := uint32(hdrSize) + uint32(body.Len())
		var chunk bytes.Buffer
		_ = binary.Write(&chunk, binary.LittleEndian, resXMLStartElement)
		_ = binary.Write(&chunk, binary.LittleEndian, hdrSize)
		_ = binary.Write(&chunk, binary.LittleEndian, chunkSize)
		_ = binary.Write(&chunk, binary.LittleEndian, uint32(1)) // line
		_ = binary.Write(&chunk, binary.LittleEndian, int32(-1)) // comment
		chunk.Write(body.Bytes())
		return chunk.Bytes()
	}

	buildEndElem := func(nameIdx int32) []byte {
		var chunk bytes.Buffer
		_ = binary.Write(&chunk, binary.LittleEndian, resXMLEndElement)
		_ = binary.Write(&chunk, binary.LittleEndian, uint16(16))
		_ = binary.Write(&chunk, binary.LittleEndian, uint32(24))
		_ = binary.Write(&chunk, binary.LittleEndian, uint32(1))
		_ = binary.Write(&chunk, binary.LittleEndian, int32(-1))
		_ = binary.Write(&chunk, binary.LittleEndian, int32(-1))
		_ = binary.Write(&chunk, binary.LittleEndian, nameIdx)
		return chunk.Bytes()
	}

	var inner bytes.Buffer
	inner.Write(strPoolChunk)
	inner.Write(resMapChunk)
	inner.Write(buildStartElem(5, manifestAttrs))
	inner.Write(buildStartElem(6, usesSDKAttrs))
	inner.Write(buildEndElem(6))
	inner.Write(buildEndElem(5))

	var root bytes.Buffer
	_ = binary.Write(&root, binary.LittleEndian, resXMLType)
	_ = binary.Write(&root, binary.LittleEndian, uint16(8))
	_ = binary.Write(&root, binary.LittleEndian, uint32(8+inner.Len()))
	root.Write(inner.Bytes())
	return root.Bytes()
}

func buildAXMLStringPoolChunk(pool []string, utf8Mode bool) []byte {
	offsets := make([]uint32, len(pool))
	var data bytes.Buffer
	for i, s := range pool {
		offsets[i] = uint32(data.Len())
		if utf8Mode {
			u16Len := len(utf16.Encode([]rune(s)))
			writeAXMLUTF8Len(&data, u16Len)
			writeAXMLUTF8Len(&data, len(s))
			data.WriteString(s)
			data.WriteByte(0)
		} else {
			units := utf16.Encode([]rune(s))
			if len(units) >= 0x8000 {
				hi := uint16(0x8000 | ((len(units) >> 16) & 0x7fff))
				lo := uint16(len(units) & 0xffff)
				_ = binary.Write(&data, binary.LittleEndian, hi)
				_ = binary.Write(&data, binary.LittleEndian, lo)
			} else {
				_ = binary.Write(&data, binary.LittleEndian, uint16(len(units)))
			}
			for _, u := range units {
				_ = binary.Write(&data, binary.LittleEndian, u)
			}
			_ = binary.Write(&data, binary.LittleEndian, uint16(0))
		}
	}
	for data.Len()%4 != 0 {
		data.WriteByte(0)
	}
	hdrSize := uint16(28)
	stringsStart := uint32(hdrSize) + uint32(len(pool)*4)
	chunkSize := stringsStart + uint32(data.Len())
	var flags uint32
	if utf8Mode {
		flags = resStringPoolUTF8Flag
	}

	var chunk bytes.Buffer
	_ = binary.Write(&chunk, binary.LittleEndian, resStringPoolType)
	_ = binary.Write(&chunk, binary.LittleEndian, hdrSize)
	_ = binary.Write(&chunk, binary.LittleEndian, chunkSize)
	_ = binary.Write(&chunk, binary.LittleEndian, uint32(len(pool)))
	_ = binary.Write(&chunk, binary.LittleEndian, uint32(0)) // styleCount
	_ = binary.Write(&chunk, binary.LittleEndian, flags)
	_ = binary.Write(&chunk, binary.LittleEndian, stringsStart)
	_ = binary.Write(&chunk, binary.LittleEndian, uint32(0)) // stylesStart
	for _, off := range offsets {
		_ = binary.Write(&chunk, binary.LittleEndian, off)
	}
	chunk.Write(data.Bytes())
	return chunk.Bytes()
}

func writeAXMLUTF8Len(b *bytes.Buffer, n int) {
	if n >= 0x80 {
		b.WriteByte(byte(0x80 | ((n >> 8) & 0x7f)))
		b.WriteByte(byte(n & 0xff))
		return
	}
	b.WriteByte(byte(n))
}

func buildAXMLResourceMapChunk(ids []uint32) []byte {
	hdrSize := uint16(8)
	chunkSize := uint32(hdrSize) + uint32(len(ids)*4)
	var chunk bytes.Buffer
	_ = binary.Write(&chunk, binary.LittleEndian, resXMLResourceMapType)
	_ = binary.Write(&chunk, binary.LittleEndian, hdrSize)
	_ = binary.Write(&chunk, binary.LittleEndian, chunkSize)
	for _, id := range ids {
		_ = binary.Write(&chunk, binary.LittleEndian, id)
	}
	return chunk.Bytes()
}

func TestInspectAPKValidUTF8AndV2(t *testing.T) {
	apkPath := filepath.Join(t.TempDir(), "trace-dev.apk")
	wantCertSHA := buildSyntheticAPKFile(t, apkPath, syntheticAPKOptions{
		PackageName: companionapi.AndroidPackageDev,
		VersionName: "0.1.1-dev.202612171400",
		VersionCode: 179751600,
		MinSDK:      26,
		UTF8Strings: true,
		ABIs:        []string{"x86_64", "arm64-v8a", "x86_64"},
		SigSchemeID: apkSigSchemeV2ID,
	})

	meta, err := InspectAPK(apkPath)
	if err != nil {
		t.Fatalf("InspectAPK failed: %v", err)
	}
	if meta.PackageName != companionapi.AndroidPackageDev {
		t.Fatalf("PackageName = %q, want %q", meta.PackageName, companionapi.AndroidPackageDev)
	}
	if meta.VersionName != "0.1.1-dev.202612171400" {
		t.Fatalf("VersionName = %q", meta.VersionName)
	}
	if meta.VersionCode != 179751600 {
		t.Fatalf("VersionCode = %d, want 179751600", meta.VersionCode)
	}
	if meta.MinSDK != 26 {
		t.Fatalf("MinSDK = %d, want 26", meta.MinSDK)
	}
	if !slices.Equal(meta.ABIs, []string{"arm64-v8a", "x86_64"}) {
		t.Fatalf("ABIs = %v, want [arm64-v8a x86_64]", meta.ABIs)
	}
	if meta.CertSHA256 != wantCertSHA {
		t.Fatalf("CertSHA256 = %q, want %q", meta.CertSHA256, wantCertSHA)
	}
	if len(meta.SHA256) != 64 || meta.SizeBytes <= 0 {
		t.Fatalf("invalid SHA256/SizeBytes: %q / %d", meta.SHA256, meta.SizeBytes)
	}
}

func TestInspectAPKValidUTF16LEVersionCodeMajorAndV3V31(t *testing.T) {
	for _, tc := range []struct {
		name     string
		schemeID uint32
	}{
		{"v3", apkSigSchemeV3ID},
		{"v3.1", apkSigSchemeV31ID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			apkPath := filepath.Join(t.TempDir(), "trace-stable.apk")
			wantCertSHA := buildSyntheticAPKFile(t, apkPath, syntheticAPKOptions{
				PackageName:      companionapi.AndroidPackageStable,
				VersionName:      "0.2.3",
				VersionCode:      2003,
				VersionCodeMajor: 2,
				HasVersionMajor:  true,
				MinSDK:           28,
				UTF8Strings:      false,
				ABIs:             []string{"arm64-v8a"},
				SigSchemeID:      tc.schemeID,
			})
			meta, err := InspectAPK(apkPath)
			if err != nil {
				t.Fatalf("InspectAPK(%s) failed: %v", tc.name, err)
			}
			wantCode := (int64(2) << 32) | int64(2003)
			if meta.VersionCode != wantCode {
				t.Fatalf("VersionCode = %d, want %d", meta.VersionCode, wantCode)
			}
			if meta.PackageName != companionapi.AndroidPackageStable || meta.MinSDK != 28 {
				t.Fatalf("unexpected manifest metadata: %+v", meta)
			}
			if meta.CertSHA256 != wantCertSHA {
				t.Fatalf("CertSHA256 = %q, want %q", meta.CertSHA256, wantCertSHA)
			}
		})
	}
}

func TestInspectAPKRejectsMalformedUnsignedZipBombOversizeAndSymlink(t *testing.T) {
	dir := t.TempDir()

	// 1. Unsigned APK (no APK Signing Block).
	unsignedPath := filepath.Join(dir, "unsigned.apk")
	buildSyntheticAPKFile(t, unsignedPath, syntheticAPKOptions{
		ABIs:        []string{"arm64-v8a"},
		SigSchemeID: 0,
	})
	if _, err := InspectAPK(unsignedPath); err == nil {
		t.Fatal("expected unsigned APK to be rejected")
	}

	// 2. Corrupt certificate inside signing block.
	corruptCertPath := filepath.Join(dir, "corrupt-cert.apk")
	buildSyntheticAPKFile(t, corruptCertPath, syntheticAPKOptions{
		ABIs:        []string{"arm64-v8a"},
		SigSchemeID: apkSigSchemeV2ID,
		CorruptCert: true,
	})
	if _, err := InspectAPK(corruptCertPath); err == nil {
		t.Fatal("expected corrupt X.509 certificate APK to be rejected")
	}

	// 3. Missing classes.dex.
	noDexPath := filepath.Join(dir, "nodex.apk")
	buildSyntheticAPKFile(t, noDexPath, syntheticAPKOptions{
		ABIs:           []string{"arm64-v8a"},
		OmitClassesDex: true,
		SigSchemeID:    apkSigSchemeV2ID,
	})
	if _, err := InspectAPK(noDexPath); err == nil {
		t.Fatal("expected APK missing classes.dex to be rejected")
	}

	// 4. Missing AndroidManifest.xml.
	noManifestPath := filepath.Join(dir, "nomanifest.apk")
	buildSyntheticAPKFile(t, noManifestPath, syntheticAPKOptions{
		ABIs:         []string{"arm64-v8a"},
		OmitManifest: true,
		SigSchemeID:  apkSigSchemeV2ID,
	})
	if _, err := InspectAPK(noManifestPath); err == nil {
		t.Fatal("expected APK missing AndroidManifest.xml to be rejected")
	}

	// 5. Missing lib/<abi>/libmygoapp.so.
	noABIPath := filepath.Join(dir, "noabi.apk")
	buildSyntheticAPKFile(t, noABIPath, syntheticAPKOptions{
		ABIs:        nil,
		SigSchemeID: apkSigSchemeV2ID,
	})
	if _, err := InspectAPK(noABIPath); err == nil {
		t.Fatal("expected APK missing libmygoapp.so to be rejected")
	}

	// 6. ZIP bomb AndroidManifest.xml (> 4 MiB decompressed, tiny compressed size).
	bombPath := filepath.Join(dir, "zipbomb.apk")
	buildSyntheticAPKFile(t, bombPath, syntheticAPKOptions{
		ABIs:             []string{"arm64-v8a"},
		ManifestOverride: make([]byte, MaxManifestBytes+1024),
		SigSchemeID:      apkSigSchemeV2ID,
	})
	if _, err := InspectAPK(bombPath); err == nil || !strings.Contains(err.Error(), "4 MiB") {
		t.Fatalf("expected 4 MiB ZIP bomb rejection, got %v", err)
	}

	// 7. Random non-ZIP file.
	garbagePath := filepath.Join(dir, "garbage.apk")
	if err := os.WriteFile(garbagePath, []byte("not a zip archive at all"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := InspectAPK(garbagePath); err == nil {
		t.Fatal("expected non-ZIP file to be rejected")
	}

	// 8. Directory (non-regular).
	if _, err := InspectAPK(dir); err == nil {
		t.Fatal("expected directory to be rejected")
	}

	// 9. Oversized (> 150 MiB).
	hugePath := filepath.Join(dir, "huge.apk")
	hf, err := os.Create(hugePath)
	if err != nil {
		t.Fatal(err)
	}
	if err := hf.Truncate(MaxAPKBytes + 1); err != nil {
		_ = hf.Close()
		t.Fatal(err)
	}
	_ = hf.Close()
	if _, err := InspectAPK(hugePath); err == nil || !strings.Contains(err.Error(), "150 MiB") {
		t.Fatalf("expected 150 MiB limit rejection, got %v", err)
	}

	// 10. Symlink (when OS allows creating symlinks in tests).
	validPath := filepath.Join(dir, "valid.apk")
	buildSyntheticAPKFile(t, validPath, syntheticAPKOptions{
		ABIs:        []string{"arm64-v8a"},
		SigSchemeID: apkSigSchemeV2ID,
	})
	linkPath := filepath.Join(dir, "link.apk")
	if err := os.Symlink(validPath, linkPath); err == nil {
		if _, err := InspectAPK(linkPath); err == nil || !strings.Contains(err.Error(), "符号链接") {
			t.Fatalf("expected symlink rejection, got %v", err)
		}
	}
}
