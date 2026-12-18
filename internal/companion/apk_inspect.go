package companion

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"crypto/x509"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
)

const (
	// MaxAPKBytes bounds every inspected or imported APK file (150 MiB, DEC-110).
	MaxAPKBytes int64 = 150 << 20
	// MaxManifestBytes bounds decompressed AndroidManifest.xml to prevent ZIP bombs (4 MiB).
	MaxManifestBytes int64 = 4 << 20
	// maxSigningBlockBytes bounds the APK Signing Block read into memory (16 MiB).
	maxSigningBlockBytes uint64 = 16 << 20

	apkSigBlockMagic = "APK Sig Block 42"

	apkSigSchemeV2ID  uint32 = 0x7109871a
	apkSigSchemeV3ID  uint32 = 0xf05368c0
	apkSigSchemeV31ID uint32 = 0x1b93ad61

	// Android binary XML (AXML) chunk types and attribute resource IDs.
	resStringPoolType       uint16 = 0x0001
	resXMLType              uint16 = 0x0003
	resXMLStartNamespace    uint16 = 0x0100
	resXMLEndNamespace      uint16 = 0x0101
	resXMLStartElement      uint16 = 0x0102
	resXMLEndElement        uint16 = 0x0103
	resXMLResourceMapType   uint16 = 0x0180
	resStringPoolUTF8Flag   uint32 = 1 << 8
	resAttrTypeString       uint8  = 0x03
	resAttrTypeIntDec       uint8  = 0x10
	resAttrTypeIntHex       uint8  = 0x11
	androidNamespaceURI            = "http://schemas.android.com/apk/res/android"
	attrResIDMinSDK         uint32 = 0x0101020c
	attrResIDVersionCode    uint32 = 0x0101021b
	attrResIDVersionName    uint32 = 0x0101021c
	attrResIDVersionCodeMaj uint32 = 0x01010576
)

// APKMetadata is the verified metadata extracted from an Android APK using pure Go.
// It intentionally contains no local filesystem absolute paths (NFR-MOB-SEC-003).
type APKMetadata struct {
	PackageName string    `json:"packageName"`
	VersionName string    `json:"versionName"`
	VersionCode int64     `json:"versionCode"`
	MinSDK      int       `json:"minSdk,omitempty"`
	ABIs        []string  `json:"abis"`
	SizeBytes   int64     `json:"sizeBytes"`
	SHA256      string    `json:"sha256"`
	CertSHA256  string    `json:"certSha256"`
	FileName    string    `json:"fileName"`
	ModTime     time.Time `json:"-"`
}

// InspectAPK strictly validates an Android APK file and extracts its manifest
// identity, native ABI set, APK Signing Block (v2/v3/v3.1) certificate SHA-256,
// and full-file SHA-256 without external tools or dependencies (DEC-110).
func InspectAPK(path string) (APKMetadata, error) {
	linfo, err := os.Lstat(path)
	if err != nil {
		return APKMetadata{}, errors.New("无法读取安装包文件")
	}
	if linfo.Mode()&os.ModeSymlink != 0 {
		return APKMetadata{}, errors.New("安装包不能是符号链接")
	}
	if !linfo.Mode().IsRegular() {
		return APKMetadata{}, errors.New("安装包必须是常规文件")
	}
	if linfo.Size() <= 0 {
		return APKMetadata{}, errors.New("安装包文件为空")
	}
	if linfo.Size() > MaxAPKBytes {
		return APKMetadata{}, fmt.Errorf("安装包超过 %d MiB 上限", MaxAPKBytes>>20)
	}

	f, err := os.Open(path)
	if err != nil {
		return APKMetadata{}, errors.New("无法打开安装包文件")
	}
	defer f.Close()

	finfo, err := f.Stat()
	if err != nil {
		return APKMetadata{}, errors.New("无法读取安装包信息")
	}
	if !finfo.Mode().IsRegular() || !os.SameFile(linfo, finfo) {
		return APKMetadata{}, errors.New("安装包必须是常规文件")
	}
	size := finfo.Size()
	if size <= 0 {
		return APKMetadata{}, errors.New("安装包文件为空")
	}
	if size > MaxAPKBytes {
		return APKMetadata{}, fmt.Errorf("安装包超过 %d MiB 上限", MaxAPKBytes>>20)
	}

	// Stream-hash the entire APK before trusting ZIP contents.
	hasher := sha256.New()
	written, err := io.Copy(hasher, io.LimitReader(f, MaxAPKBytes+1))
	if err != nil {
		return APKMetadata{}, errors.New("读取安装包内容失败")
	}
	if written > MaxAPKBytes {
		return APKMetadata{}, fmt.Errorf("安装包超过 %d MiB 上限", MaxAPKBytes>>20)
	}
	if written != size {
		return APKMetadata{}, errors.New("安装包在校验期间发生变化")
	}
	fileSHA := hex.EncodeToString(hasher.Sum(nil))

	// Parse ZIP structure and enforce classes.dex, AndroidManifest.xml (<= 4 MiB),
	// and lib/<abi>/libmygoapp.so native libraries.
	zr, err := zip.NewReader(f, size)
	if err != nil {
		return APKMetadata{}, errors.New("安装包不是有效的 APK/ZIP 文件")
	}

	var (
		hasClassesDex bool
		manifestFile  *zip.File
		abiSet        = make(map[string]struct{})
	)
	for _, entry := range zr.File {
		name := strings.TrimPrefix(strings.ReplaceAll(entry.Name, "\\", "/"), "/")
		switch name {
		case "classes.dex":
			hasClassesDex = true
		case "AndroidManifest.xml":
			manifestFile = entry
		default:
			if strings.HasPrefix(name, "lib/") && strings.HasSuffix(name, "/libmygoapp.so") {
				parts := strings.Split(name, "/")
				if len(parts) == 3 && parts[1] != "" && !strings.Contains(parts[1], "..") {
					abiSet[parts[1]] = struct{}{}
				}
			}
		}
	}
	if !hasClassesDex {
		return APKMetadata{}, errors.New("安装包缺少 classes.dex，不是有效的 Android APK")
	}
	if manifestFile == nil {
		return APKMetadata{}, errors.New("安装包缺少 AndroidManifest.xml")
	}
	if manifestFile.UncompressedSize64 > uint64(MaxManifestBytes) {
		return APKMetadata{}, errors.New("安装包清单超过 4 MiB 安全上限")
	}

	rc, err := manifestFile.Open()
	if err != nil {
		return APKMetadata{}, errors.New("无法读取安装包内的 AndroidManifest.xml")
	}
	manifestRaw, readErr := io.ReadAll(io.LimitReader(rc, MaxManifestBytes+1))
	_ = rc.Close()
	if readErr != nil {
		return APKMetadata{}, errors.New("读取 AndroidManifest.xml 失败")
	}
	if int64(len(manifestRaw)) > MaxManifestBytes {
		return APKMetadata{}, errors.New("安装包清单超过 4 MiB 安全上限")
	}

	parsedManifest, err := parseBinaryAndroidManifest(manifestRaw)
	if err != nil {
		return APKMetadata{}, fmt.Errorf("解析 AndroidManifest.xml 失败：%w", err)
	}
	if parsedManifest.PackageName == "" {
		return APKMetadata{}, errors.New("安装包清单缺少有效的 package 包名")
	}
	if parsedManifest.VersionCode <= 0 {
		return APKMetadata{}, errors.New("安装包清单缺少有效的 versionCode")
	}
	if parsedManifest.VersionName == "" {
		return APKMetadata{}, errors.New("安装包清单缺少有效的 versionName")
	}

	abis := make([]string, 0, len(abiSet))
	for abi := range abiSet {
		abis = append(abis, abi)
	}
	sort.Strings(abis)
	if len(abis) == 0 {
		return APKMetadata{}, errors.New("安装包缺少移动端原生库（lib/<abi>/libmygoapp.so）")
	}

	// Verify APK Signing Block (v2/v3/v3.1) and extract the signing certificate DER SHA-256.
	certSHA, err := extractAPKSigningCertSHA256(f, size)
	if err != nil {
		return APKMetadata{}, err
	}

	return APKMetadata{
		PackageName: parsedManifest.PackageName,
		VersionName: parsedManifest.VersionName,
		VersionCode: parsedManifest.VersionCode,
		MinSDK:      parsedManifest.MinSDK,
		ABIs:        abis,
		SizeBytes:   size,
		SHA256:      fileSHA,
		CertSHA256:  certSHA,
		FileName:    filepath.Base(path),
		ModTime:     finfo.ModTime().UTC(),
	}, nil
}

type parsedManifestInfo struct {
	PackageName string
	VersionName string
	VersionCode int64
	MinSDK      int
}

// parseBinaryAndroidManifest decodes Android's binary XML (AXML) format,
// supporting both UTF-8 and UTF-16LE string pools, resource maps, and
// <manifest> / <uses-sdk> attributes.
func parseBinaryAndroidManifest(data []byte) (parsedManifestInfo, error) {
	if len(data) < 8 {
		return parsedManifestInfo{}, errors.New("清单数据过短")
	}
	rootType := binary.LittleEndian.Uint16(data[0:2])
	rootHdrSize := binary.LittleEndian.Uint16(data[2:4])
	rootChunkSize := binary.LittleEndian.Uint32(data[4:8])
	if rootType != resXMLType || rootHdrSize < 8 || uint64(rootChunkSize) < uint64(rootHdrSize) || uint64(rootChunkSize) > uint64(len(data)) {
		return parsedManifestInfo{}, errors.New("不是有效的二进制 AXML 清单")
	}

	var (
		stringsPool   []string
		resMap        []uint32
		info          parsedManifestInfo
		depth         int
		inManifest    bool
		foundManifest bool
	)

	end := int(rootChunkSize)
	for pos := int(rootHdrSize); pos+8 <= end; {
		cType := binary.LittleEndian.Uint16(data[pos : pos+2])
		cHdrSize := binary.LittleEndian.Uint16(data[pos+2 : pos+4])
		cSize := binary.LittleEndian.Uint32(data[pos+4 : pos+8])
		if cHdrSize < 8 || uint64(cSize) < uint64(cHdrSize) || uint64(pos)+uint64(cSize) > uint64(end) {
			return parsedManifestInfo{}, errors.New("AXML 块大小越界")
		}
		chunk := data[pos : pos+int(cSize)]
		pos += int(cSize)

		switch cType {
		case resStringPoolType:
			var err error
			stringsPool, err = parseAXMLStringPool(chunk, int(cHdrSize))
			if err != nil {
				return parsedManifestInfo{}, err
			}
		case resXMLResourceMapType:
			payload := chunk[cHdrSize:]
			count := len(payload) / 4
			resMap = make([]uint32, count)
			for i := 0; i < count; i++ {
				resMap[i] = binary.LittleEndian.Uint32(payload[i*4 : i*4+4])
			}
		case resXMLStartElement:
			depth++
			if int(cHdrSize)+20 > len(chunk) {
				return parsedManifestInfo{}, errors.New("AXML StartElement 截断")
			}
			ext := chunk[cHdrSize:]
			nameIdx := int32(binary.LittleEndian.Uint32(ext[4:8]))
			attrStart := int(binary.LittleEndian.Uint16(ext[8:10]))
			attrSize := int(binary.LittleEndian.Uint16(ext[10:12]))
			attrCount := int(binary.LittleEndian.Uint16(ext[12:14]))
			elemName := axmlString(stringsPool, nameIdx)

			if depth == 1 && elemName == "manifest" {
				inManifest = true
				foundManifest = true
			}
			if attrCount > 0 && attrSize < 20 {
				return parsedManifestInfo{}, errors.New("AXML 属性结构大小无效")
			}
			if uint64(attrStart)+uint64(attrCount)*uint64(attrSize) > uint64(len(ext)) {
				return parsedManifestInfo{}, errors.New("AXML 属性列表越界")
			}

			if depth == 1 && elemName == "manifest" {
				var (
					hasVerLow   bool
					verLow      uint32
					hasVerMajor bool
					verMajor    int32
				)
				for i := 0; i < attrCount; i++ {
					attr := ext[attrStart+i*attrSize : attrStart+(i+1)*attrSize]
					nsIdx := int32(binary.LittleEndian.Uint32(attr[0:4]))
					aNameIdx := int32(binary.LittleEndian.Uint32(attr[4:8]))
					rawValIdx := int32(binary.LittleEndian.Uint32(attr[8:12]))
					valType := attr[15]
					valData := binary.LittleEndian.Uint32(attr[16:20])

					aName := axmlString(stringsPool, aNameIdx)
					ns := axmlString(stringsPool, nsIdx)
					resID := axmlResID(resMap, aNameIdx)

					switch {
					case aName == "package" && ns == "":
						if s := axmlAttrString(stringsPool, rawValIdx, valType, valData); s != "" {
							info.PackageName = strings.TrimSpace(s)
						}
					case resID == attrResIDVersionCode || (aName == "versionCode" && (ns == androidNamespaceURI || ns == "")):
						if v, ok := axmlAttrInt32(stringsPool, rawValIdx, valType, valData); ok {
							verLow = uint32(v)
							hasVerLow = true
						}
					case resID == attrResIDVersionCodeMaj || (aName == "versionCodeMajor" && (ns == androidNamespaceURI || ns == "")):
						if v, ok := axmlAttrInt32(stringsPool, rawValIdx, valType, valData); ok {
							verMajor = v
							hasVerMajor = true
						}
					case resID == attrResIDVersionName || (aName == "versionName" && (ns == androidNamespaceURI || ns == "")):
						if s := axmlAttrString(stringsPool, rawValIdx, valType, valData); s != "" {
							info.VersionName = strings.TrimSpace(s)
						}
					}
				}
				if hasVerLow {
					if hasVerMajor {
						info.VersionCode = (int64(verMajor) << 32) | int64(verLow)
					} else {
						info.VersionCode = int64(int32(verLow))
					}
				}
			} else if inManifest && depth == 2 && elemName == "uses-sdk" {
				for i := 0; i < attrCount; i++ {
					attr := ext[attrStart+i*attrSize : attrStart+(i+1)*attrSize]
					nsIdx := int32(binary.LittleEndian.Uint32(attr[0:4]))
					aNameIdx := int32(binary.LittleEndian.Uint32(attr[4:8]))
					rawValIdx := int32(binary.LittleEndian.Uint32(attr[8:12]))
					valType := attr[15]
					valData := binary.LittleEndian.Uint32(attr[16:20])

					aName := axmlString(stringsPool, aNameIdx)
					ns := axmlString(stringsPool, nsIdx)
					resID := axmlResID(resMap, aNameIdx)
					if resID == attrResIDMinSDK || (aName == "minSdkVersion" && (ns == androidNamespaceURI || ns == "")) {
						if v, ok := axmlAttrInt32(stringsPool, rawValIdx, valType, valData); ok && v > 0 {
							info.MinSDK = int(v)
						}
					}
				}
			}
		case resXMLEndElement:
			if depth == 1 {
				inManifest = false
			}
			if depth > 0 {
				depth--
			}
		case resXMLStartNamespace, resXMLEndNamespace:
			// Namespace markers are valid; attributes resolve via string pool + resource map.
		}
	}

	if !foundManifest {
		return parsedManifestInfo{}, errors.New("清单缺少 <manifest> 根节点")
	}
	return info, nil
}

func parseAXMLStringPool(chunk []byte, hdrSize int) ([]string, error) {
	if hdrSize < 28 || len(chunk) < hdrSize {
		return nil, errors.New("AXML 字符串池头部截断")
	}
	stringCount := binary.LittleEndian.Uint32(chunk[8:12])
	flags := binary.LittleEndian.Uint32(chunk[16:20])
	stringsStart := binary.LittleEndian.Uint32(chunk[20:24])

	if stringCount == 0 {
		return nil, nil
	}
	offsetsEnd := uint64(hdrSize) + uint64(stringCount)*4
	if offsetsEnd > uint64(len(chunk)) {
		return nil, errors.New("AXML 字符串池偏移表越界")
	}
	if uint64(stringsStart) >= uint64(len(chunk)) {
		return nil, errors.New("AXML 字符串池起始偏移越界")
	}

	isUTF8 := flags&resStringPoolUTF8Flag != 0
	out := make([]string, stringCount)
	for i := uint32(0); i < stringCount; i++ {
		offPos := hdrSize + int(i)*4
		relOff := binary.LittleEndian.Uint32(chunk[offPos : offPos+4])
		strPos := uint64(stringsStart) + uint64(relOff)
		if strPos >= uint64(len(chunk)) {
			return nil, errors.New("AXML 字符串偏移越界")
		}
		if isUTF8 {
			s, err := decodeAXMLUTF8String(chunk[strPos:])
			if err != nil {
				return nil, err
			}
			out[i] = s
		} else {
			s, err := decodeAXMLUTF16String(chunk[strPos:])
			if err != nil {
				return nil, err
			}
			out[i] = s
		}
	}
	return out, nil
}

func decodeAXMLUTF8String(b []byte) (string, error) {
	// Skip UTF-16 character length (1 or 2 bytes).
	_, n1, err := readAXMLUTF8Len(b)
	if err != nil {
		return "", err
	}
	// Read UTF-8 byte length (1 or 2 bytes).
	byteLen, n2, err := readAXMLUTF8Len(b[n1:])
	if err != nil {
		return "", err
	}
	start := n1 + n2
	if start+byteLen > len(b) {
		return "", errors.New("AXML UTF-8 字符串越界")
	}
	return string(b[start : start+byteLen]), nil
}

func readAXMLUTF8Len(b []byte) (int, int, error) {
	if len(b) < 1 {
		return 0, 0, errors.New("AXML UTF-8 长度字段截断")
	}
	if b[0]&0x80 == 0 {
		return int(b[0]), 1, nil
	}
	if len(b) < 2 {
		return 0, 0, errors.New("AXML UTF-8 扩展长度字段截断")
	}
	return (int(b[0]&0x7f) << 8) | int(b[1]), 2, nil
}

func decodeAXMLUTF16String(b []byte) (string, error) {
	if len(b) < 2 {
		return "", errors.New("AXML UTF-16 长度字段截断")
	}
	first := binary.LittleEndian.Uint16(b[0:2])
	var (
		u16Len uint64
		offset int
	)
	if first&0x8000 == 0 {
		u16Len = uint64(first)
		offset = 2
	} else {
		if len(b) < 4 {
			return "", errors.New("AXML UTF-16 扩展长度字段截断")
		}
		second := binary.LittleEndian.Uint16(b[2:4])
		u16Len = (uint64(first&0x7fff) << 16) | uint64(second)
		offset = 4
	}
	byteLen := u16Len * 2
	if uint64(offset)+byteLen > uint64(len(b)) {
		return "", errors.New("AXML UTF-16 字符串越界")
	}
	units := make([]uint16, u16Len)
	for i := uint64(0); i < u16Len; i++ {
		p := offset + int(i*2)
		units[i] = binary.LittleEndian.Uint16(b[p : p+2])
	}
	return string(utf16.Decode(units)), nil
}

func axmlString(pool []string, idx int32) string {
	if idx < 0 || int(idx) >= len(pool) {
		return ""
	}
	return pool[idx]
}

func axmlResID(resMap []uint32, idx int32) uint32 {
	if idx < 0 || int(idx) >= len(resMap) {
		return 0
	}
	return resMap[idx]
}

func axmlAttrString(pool []string, rawValIdx int32, valType uint8, valData uint32) string {
	if valType == resAttrTypeString {
		if int64(valData) < int64(len(pool)) {
			return pool[valData]
		}
	}
	if rawValIdx >= 0 {
		return axmlString(pool, rawValIdx)
	}
	return ""
}

func axmlAttrInt32(pool []string, rawValIdx int32, valType uint8, valData uint32) (int32, bool) {
	if valType == resAttrTypeIntDec || valType == resAttrTypeIntHex {
		return int32(valData), true
	}
	if rawValIdx >= 0 {
		if s := strings.TrimSpace(axmlString(pool, rawValIdx)); s != "" {
			if n, err := strconv.ParseInt(s, 0, 32); err == nil {
				return int32(n), true
			}
		}
	}
	return 0, false
}

// extractAPKSigningCertSHA256 locates the Android APK Signing Block preceding
// the ZIP Central Directory, parses v3/v2/v3.1 signer entries, verifies the
// first X.509 certificate DER structure, and returns its lowercase SHA-256 hex.
func extractAPKSigningCertSHA256(r io.ReaderAt, size int64) (string, error) {
	const (
		eocdMinLen           = 22
		maxCommentLen        = 65535
		eocdSig       uint32 = 0x06054b50
	)
	if size < eocdMinLen {
		return "", errors.New("安装包缺少有效的 ZIP 尾部记录")
	}

	tailLen := size
	if tailLen > eocdMinLen+maxCommentLen {
		tailLen = eocdMinLen + maxCommentLen
	}
	tailStart := size - tailLen
	tail := make([]byte, tailLen)
	if _, err := r.ReadAt(tail, tailStart); err != nil {
		return "", errors.New("读取安装包 ZIP 尾部失败")
	}

	eocdRel := -1
	for i := len(tail) - eocdMinLen; i >= 0; i-- {
		if binary.LittleEndian.Uint32(tail[i:i+4]) != eocdSig {
			continue
		}
		commentLen := int(binary.LittleEndian.Uint16(tail[i+20 : i+22]))
		if i+eocdMinLen+commentLen == len(tail) {
			eocdRel = i
			break
		}
	}
	if eocdRel < 0 {
		return "", errors.New("安装包缺少 ZIP EOCD 记录")
	}

	cdSize := uint64(binary.LittleEndian.Uint32(tail[eocdRel+12 : eocdRel+16]))
	cdOffset := uint64(binary.LittleEndian.Uint32(tail[eocdRel+16 : eocdRel+20]))
	eocdAbs := uint64(tailStart) + uint64(eocdRel)
	if cdOffset == 0xffffffff || cdOffset+cdSize > eocdAbs {
		return "", errors.New("安装包 ZIP 中央目录偏移无效")
	}
	if cdOffset < 32 {
		return "", errors.New("安装包缺少有效的 APK v2/v3 签名")
	}

	var footer [24]byte
	if _, err := r.ReadAt(footer[:], int64(cdOffset)-24); err != nil {
		return "", errors.New("无法读取安装包签名块")
	}
	if string(footer[8:24]) != apkSigBlockMagic {
		return "", errors.New("安装包缺少有效的 APK v2/v3 签名")
	}
	sizeOfBlockFooter := binary.LittleEndian.Uint64(footer[0:8])
	if sizeOfBlockFooter < 24 || sizeOfBlockFooter > maxSigningBlockBytes {
		return "", errors.New("安装包签名块大小无效")
	}
	totalBlockSize := sizeOfBlockFooter + 8
	if totalBlockSize > cdOffset {
		return "", errors.New("安装包签名块偏移越界")
	}

	block := make([]byte, totalBlockSize)
	if _, err := r.ReadAt(block, int64(cdOffset-totalBlockSize)); err != nil {
		return "", errors.New("读取安装包签名块失败")
	}
	sizeOfBlockHeader := binary.LittleEndian.Uint64(block[0:8])
	if sizeOfBlockHeader != sizeOfBlockFooter {
		return "", errors.New("安装包签名块头尾长度不一致")
	}

	pairs := block[8 : len(block)-24]
	schemePayloads := make(map[uint32][]byte, 3)
	for len(pairs) > 0 {
		if len(pairs) < 8 {
			return "", errors.New("安装包签名块格式损坏")
		}
		pairLen := binary.LittleEndian.Uint64(pairs[0:8])
		pairs = pairs[8:]
		if pairLen < 4 || pairLen > uint64(len(pairs)) {
			return "", errors.New("安装包签名块条目长度越界")
		}
		id := binary.LittleEndian.Uint32(pairs[0:4])
		val := pairs[4:pairLen]
		pairs = pairs[pairLen:]

		switch id {
		case apkSigSchemeV2ID, apkSigSchemeV3ID, apkSigSchemeV31ID:
			if _, exists := schemePayloads[id]; !exists {
				schemePayloads[id] = val
			}
		}
	}

	// Prefer v3 (Android API 28+), then v2 (API 24+), then v3.1.
	for _, schemeID := range []uint32{apkSigSchemeV3ID, apkSigSchemeV2ID, apkSigSchemeV31ID} {
		payload, ok := schemePayloads[schemeID]
		if !ok {
			continue
		}
		certDER, err := extractFirstSignerCertDER(payload)
		if err != nil {
			continue
		}
		if _, err := x509.ParseCertificate(certDER); err != nil {
			continue
		}
		sum := sha256.Sum256(certDER)
		return hex.EncodeToString(sum[:]), nil
	}
	return "", errors.New("安装包缺少有效的 APK v2/v3 签名证书")
}

// extractFirstSignerCertDER parses a length-prefixed APK Signature Scheme
// v2/v3/v3.1 block value and returns the first signer's first X.509 cert DER.
// Both v2 and v3/v3.1 lay out signedData with digests first, certificates second.
func extractFirstSignerCertDER(blockValue []byte) ([]byte, error) {
	signers, _, err := readLenPrefixedBytes(blockValue)
	if err != nil || len(signers) == 0 {
		return nil, errors.New("签名块缺少签名者列表")
	}
	firstSigner, _, err := readLenPrefixedBytes(signers)
	if err != nil || len(firstSigner) == 0 {
		return nil, errors.New("签名块缺少签名者条目")
	}
	signedData, _, err := readLenPrefixedBytes(firstSigner)
	if err != nil || len(signedData) == 0 {
		return nil, errors.New("签名块缺少已签名数据")
	}
	// Skip digests sequence.
	_, rest, err := readLenPrefixedBytes(signedData)
	if err != nil {
		return nil, errors.New("签名块缺少摘要列表")
	}
	certs, _, err := readLenPrefixedBytes(rest)
	if err != nil || len(certs) == 0 {
		return nil, errors.New("签名块缺少证书列表")
	}
	firstCert, _, err := readLenPrefixedBytes(certs)
	if err != nil || len(firstCert) == 0 {
		return nil, errors.New("签名块证书为空")
	}
	return bytes.Clone(firstCert), nil
}

func readLenPrefixedBytes(b []byte) (item []byte, rest []byte, err error) {
	if len(b) < 4 {
		return nil, nil, io.ErrUnexpectedEOF
	}
	n := uint64(binary.LittleEndian.Uint32(b[0:4]))
	if n > uint64(len(b)-4) {
		return nil, nil, io.ErrUnexpectedEOF
	}
	return b[4 : 4+n], b[4+n:], nil
}
