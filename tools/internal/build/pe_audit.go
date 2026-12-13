package build

import (
	"debug/pe"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"sort"
	"strings"
)

// PEImportReport summarizes all statically linked DLLs (both standard Import
// Directory and Delay-Import Directory) discovered in a Windows PE binary.
type PEImportReport struct {
	Imports      []string
	DelayImports []string
}

// AllowedWindowsSystemDLLs is the strict allowlist of Windows OS DLLs that a
// pure-Go TRACE Windows binary may statically or delay-import. Dynamic MSVC CRT,
// MinGW runtime, and WebView2 loader DLLs are explicitly forbidden.
var AllowedWindowsSystemDLLs = map[string]bool{
	"advapi32.dll":       true,
	"bcrypt.dll":         true,
	"cfgmgr32.dll":       true,
	"combase.dll":        true,
	"comctl32.dll":       true,
	"comdlg32.dll":       true,
	"crypt32.dll":        true,
	"d2d1.dll":           true,
	"d3d11.dll":          true,
	"d3dcompiler_47.dll": true,
	"dwmapi.dll":         true,
	"dwrite.dll":         true,
	"dxgi.dll":           true,
	"gdi32.dll":          true,
	"imm32.dll":          true,
	"iphlpapi.dll":       true,
	"kernel32.dll":       true,
	"kernelbase.dll":     true,
	"mfplat.dll":         true,
	"mfreadwrite.dll":    true,
	"msimg32.dll":        true,
	"netapi32.dll":       true,
	"ntdll.dll":          true,
	"ole32.dll":          true,
	"oleaut32.dll":       true,
	"opengl32.dll":       true,
	"powrprof.dll":       true,
	"propsys.dll":        true,
	"rpcrt4.dll":         true,
	"secur32.dll":        true,
	"setupapi.dll":       true,
	"shcore.dll":         true,
	"shell32.dll":        true,
	"shlwapi.dll":        true,
	"user32.dll":         true,
	"userenv.dll":        true,
	"uxtheme.dll":        true,
	"version.dll":        true,
	"winhttp.dll":        true,
	"winmm.dll":          true,
	"winspool.drv":       true,
	"ws2_32.dll":         true,
	"wtsapi32.dll":       true,
}

var forbiddenRuntimeDLLPrefixes = []string{
	"vcruntime",
	"msvcp",
	"msvcr",
	"ucrtbase",
	"concrt",
	"vcomp",
	"libgcc",
	"libstdc++",
	"libwinpthread",
	"webview2loader",
}

func isForbiddenRuntimeDLL(lowerDLL string) bool {
	for _, pref := range forbiddenRuntimeDLLPrefixes {
		if strings.HasPrefix(lowerDLL, pref) {
			return true
		}
	}
	return false
}

func isAllowedSystemDLL(lowerDLL string) bool {
	if AllowedWindowsSystemDLLs[lowerDLL] {
		return true
	}
	// Windows API-set forwarders (e.g. api-ms-win-core-synch-l1-2-0.dll),
	// explicitly excluding api-ms-win-crt-* dynamic CRT forwarders.
	if strings.HasPrefix(lowerDLL, "api-ms-win-") &&
		!strings.HasPrefix(lowerDLL, "api-ms-win-crt-") &&
		strings.HasSuffix(lowerDLL, ".dll") {
		return true
	}
	return false
}

// AuditPEImports opens a Windows PE executable/DLL at path, parses both its
// standard Import Directory and Delay-Import Directory (PE32 and PE32+, v1 VA
// and v2 RVA), and verifies that every imported library belongs to the allowed
// Windows system DLL allowlist with zero dynamic CRT or unexpected DLL leaks.
func AuditPEImports(path string) (PEImportReport, error) {
	f, err := os.Open(path)
	if err != nil {
		return PEImportReport{}, err
	}
	defer f.Close()
	return AuditPEImportsReader(f)
}

// AuditPEImportsReader performs PE import auditing against any io.ReaderAt.
func AuditPEImportsReader(r io.ReaderAt) (PEImportReport, error) {
	peFile, err := pe.NewFile(r)
	if err != nil {
		return PEImportReport{}, fmt.Errorf("parse PE: %w", err)
	}
	defer peFile.Close()

	var imageBase uint64
	var importDir, delayDir pe.DataDirectory
	switch oh := peFile.OptionalHeader.(type) {
	case *pe.OptionalHeader64:
		imageBase = oh.ImageBase
		if pe.IMAGE_DIRECTORY_ENTRY_IMPORT < len(oh.DataDirectory) {
			importDir = oh.DataDirectory[pe.IMAGE_DIRECTORY_ENTRY_IMPORT]
		}
		if pe.IMAGE_DIRECTORY_ENTRY_DELAY_IMPORT < len(oh.DataDirectory) {
			delayDir = oh.DataDirectory[pe.IMAGE_DIRECTORY_ENTRY_DELAY_IMPORT]
		}
	case *pe.OptionalHeader32:
		imageBase = uint64(oh.ImageBase)
		if pe.IMAGE_DIRECTORY_ENTRY_IMPORT < len(oh.DataDirectory) {
			importDir = oh.DataDirectory[pe.IMAGE_DIRECTORY_ENTRY_IMPORT]
		}
		if pe.IMAGE_DIRECTORY_ENTRY_DELAY_IMPORT < len(oh.DataDirectory) {
			delayDir = oh.DataDirectory[pe.IMAGE_DIRECTORY_ENTRY_DELAY_IMPORT]
		}
	default:
		return PEImportReport{}, errors.New("PE binary has no OptionalHeader")
	}

	imports, err := parseStandardImportDLLs(peFile, importDir)
	if err != nil {
		return PEImportReport{}, err
	}
	// Cross-check with debug/pe.ImportedSymbols() for belt-and-suspenders parity.
	if syms, symErr := peFile.ImportedSymbols(); symErr == nil {
		seen := make(map[string]bool, len(imports))
		for _, lib := range imports {
			seen[strings.ToLower(lib)] = true
		}
		for _, sym := range syms {
			if _, lib, ok := strings.Cut(sym, ":"); ok && lib != "" {
				lower := strings.ToLower(strings.TrimSpace(lib))
				if !seen[lower] {
					seen[lower] = true
					imports = append(imports, lower)
				}
			}
		}
	}

	delayImports, err := parseDelayImportDLLs(peFile, delayDir, imageBase)
	if err != nil {
		return PEImportReport{}, err
	}

	sort.Strings(imports)
	sort.Strings(delayImports)
	rep := PEImportReport{Imports: imports, DelayImports: delayImports}

	var violations []string
	checkList := func(kind string, libs []string) {
		for _, lib := range libs {
			lower := strings.ToLower(strings.TrimSpace(lib))
			if isForbiddenRuntimeDLL(lower) {
				violations = append(violations, fmt.Sprintf("forbidden runtime %s DLL %q", kind, lib))
			} else if !isAllowedSystemDLL(lower) {
				violations = append(violations, fmt.Sprintf("non-allowlisted %s DLL %q", kind, lib))
			}
		}
	}
	checkList("import", rep.Imports)
	checkList("delay-import", rep.DelayImports)
	if len(violations) > 0 {
		return rep, fmt.Errorf("PE import audit failed: %s", strings.Join(violations, "; "))
	}
	return rep, nil
}

func rvaSectionSlice(peFile *pe.File, rva uint32) ([]byte, error) {
	if rva == 0 {
		return nil, errors.New("zero RVA")
	}
	for _, sec := range peFile.Sections {
		span := sec.VirtualSize
		if sec.Size > span {
			span = sec.Size
		}
		if span == 0 {
			continue
		}
		if rva < sec.VirtualAddress || uint64(rva) >= uint64(sec.VirtualAddress)+uint64(span) {
			continue
		}
		// Reject BSS / uninitialized sections with zero raw data on disk.
		if sec.Size == 0 {
			return nil, fmt.Errorf("RVA 0x%x falls in BSS section %q (SizeOfRawData=0)", rva, sec.Name)
		}
		off := rva - sec.VirtualAddress
		if off >= sec.Size {
			return nil, fmt.Errorf("RVA 0x%x (offset 0x%x) exceeds section %q raw data size 0x%x", rva, off, sec.Name, sec.Size)
		}
		data, err := sec.Data()
		if err != nil {
			return nil, fmt.Errorf("read section %q: %w", sec.Name, err)
		}
		if int(off) >= len(data) {
			return nil, fmt.Errorf("RVA 0x%x exceeds loaded section %q bytes (%d)", rva, sec.Name, len(data))
		}
		return data[off:], nil
	}
	return nil, fmt.Errorf("RVA 0x%x is outside all PE sections", rva)
}

func readCStringAtRVA(peFile *pe.File, rva uint32) (string, error) {
	slice, err := rvaSectionSlice(peFile, rva)
	if err != nil {
		return "", err
	}
	const maxDLLNameLen = 260
	limit := len(slice)
	if limit > maxDLLNameLen {
		limit = maxDLLNameLen
	}
	for i := 0; i < limit; i++ {
		if slice[i] == 0 {
			if i == 0 {
				return "", fmt.Errorf("empty DLL name at RVA 0x%x", rva)
			}
			return string(slice[:i]), nil
		}
	}
	return "", fmt.Errorf("unterminated DLL name at RVA 0x%x", rva)
}

func parseStandardImportDLLs(peFile *pe.File, dir pe.DataDirectory) ([]string, error) {
	if dir.VirtualAddress == 0 || dir.Size == 0 {
		return nil, nil
	}
	slice, err := rvaSectionSlice(peFile, dir.VirtualAddress)
	if err != nil {
		return nil, fmt.Errorf("import directory: %w", err)
	}
	limit := len(slice)
	if uint64(dir.Size) < uint64(limit) {
		limit = int(dir.Size)
	}
	const descSize = 20
	seen := make(map[string]bool)
	var libs []string
	for off := 0; off+descSize <= limit; off += descSize {
		origFirstThunk := binary.LittleEndian.Uint32(slice[off : off+4])
		timeDateStamp := binary.LittleEndian.Uint32(slice[off+4 : off+8])
		forwarderChain := binary.LittleEndian.Uint32(slice[off+8 : off+12])
		nameRVA := binary.LittleEndian.Uint32(slice[off+12 : off+16])
		firstThunk := binary.LittleEndian.Uint32(slice[off+16 : off+20])
		if origFirstThunk == 0 && timeDateStamp == 0 && forwarderChain == 0 && nameRVA == 0 && firstThunk == 0 {
			break
		}
		if nameRVA == 0 {
			return nil, fmt.Errorf("import descriptor at offset %d has zero Name RVA", off)
		}
		name, err := readCStringAtRVA(peFile, nameRVA)
		if err != nil {
			return nil, fmt.Errorf("import descriptor %d DLL name: %w", off/descSize, err)
		}
		lower := strings.ToLower(strings.TrimSpace(name))
		if !seen[lower] {
			seen[lower] = true
			libs = append(libs, lower)
		}
	}
	return libs, nil
}

func parseDelayImportDLLs(peFile *pe.File, dir pe.DataDirectory, imageBase uint64) ([]string, error) {
	if dir.VirtualAddress == 0 || dir.Size == 0 {
		return nil, nil
	}
	slice, err := rvaSectionSlice(peFile, dir.VirtualAddress)
	if err != nil {
		return nil, fmt.Errorf("delay-import directory: %w", err)
	}
	limit := len(slice)
	if uint64(dir.Size) < uint64(limit) {
		limit = int(dir.Size)
	}
	// ImgDelayDescr is 32 bytes (8 x uint32): grAttrs, szName, phmod, pIAT, pINT, pBoundIAT, pUnloadIAT, dwTimeStamp.
	const descSize = 32
	seen := make(map[string]bool)
	var libs []string
	for off := 0; off+descSize <= limit; off += descSize {
		allZero := true
		for i := 0; i < descSize; i++ {
			if slice[off+i] != 0 {
				allZero = false
				break
			}
		}
		if allZero {
			break
		}
		grAttrs := binary.LittleEndian.Uint32(slice[off : off+4])
		szName := binary.LittleEndian.Uint32(slice[off+4 : off+8])
		if szName == 0 {
			break
		}
		var nameRVA uint32
		if grAttrs&1 != 0 {
			// v2: RVA-based descriptor.
			nameRVA = szName
		} else {
			// v1: VA-based descriptor (subtract ImageBase with underflow/overflow check).
			va := uint64(szName)
			if va < imageBase || va-imageBase > math.MaxUint32 {
				return nil, fmt.Errorf("delay-import v1 descriptor %d has out-of-range VA 0x%x (imageBase=0x%x)", off/descSize, va, imageBase)
			}
			nameRVA = uint32(va - imageBase)
		}
		name, err := readCStringAtRVA(peFile, nameRVA)
		if err != nil {
			return nil, fmt.Errorf("delay-import descriptor %d DLL name: %w", off/descSize, err)
		}
		lower := strings.ToLower(strings.TrimSpace(name))
		if !seen[lower] {
			seen[lower] = true
			libs = append(libs, lower)
		}
	}
	return libs, nil
}
