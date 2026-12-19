package build

import (
	"bytes"
	"encoding/binary"
	"os"
	"runtime"
	"strings"
	"testing"

	"trace.invalid/trace/internal/testutil"
)

type syntheticPEOpts struct {
	pe64            bool
	imageBase       uint64
	imports         []string
	delayImports    []string
	delayV1VA       bool
	corruptDelayRVA uint32
	bssSectionRVA   uint32
}

// buildSyntheticPE constructs a minimal valid PE32 or PE32+ image in memory
// containing a .rdata section (and optional .bss section with SizeOfRawData=0)
// with standard Import and/or Delay-Import directories for deterministic testing
// on both Windows and Linux.
func buildSyntheticPE(opts syntheticPEOpts) []byte {
	const (
		dosStubSize   = 0x80
		peSigSize     = 4
		coffSize      = 20
		secHdrSize    = 40
		rdataRVA      = uint32(0x1000)
		rdataFileOff  = uint32(0x200)
		rdataCapacity = 0x400
	)
	if opts.imageBase == 0 {
		if opts.pe64 {
			opts.imageBase = 0x140000000
		} else {
			opts.imageBase = 0x00400000
		}
	}

	// Build .rdata payload: strings first, then import table, then delay-import table.
	var rdata bytes.Buffer
	writeStr := func(s string) uint32 {
		rva := rdataRVA + uint32(rdata.Len())
		rdata.WriteString(s)
		rdata.WriteByte(0)
		return rva
	}

	impNameRVAs := make([]uint32, len(opts.imports))
	for i, name := range opts.imports {
		impNameRVAs[i] = writeStr(name)
	}
	delayNameRVAs := make([]uint32, len(opts.delayImports))
	for i, name := range opts.delayImports {
		delayNameRVAs[i] = writeStr(name)
	}
	for rdata.Len()%4 != 0 {
		rdata.WriteByte(0)
	}

	var importDirRVA, importDirSize uint32
	if len(impNameRVAs) > 0 {
		importDirRVA = rdataRVA + uint32(rdata.Len())
		for _, nameRVA := range impNameRVAs {
			var desc [20]byte
			binary.LittleEndian.PutUint32(desc[12:16], nameRVA)
			rdata.Write(desc[:])
		}
		var zero [20]byte
		rdata.Write(zero[:])
		importDirSize = uint32((len(impNameRVAs) + 1) * 20)
	}

	var delayDirRVA, delayDirSize uint32
	if len(delayNameRVAs) > 0 || opts.corruptDelayRVA != 0 {
		if opts.corruptDelayRVA != 0 {
			delayDirRVA = opts.corruptDelayRVA
			delayDirSize = 64
		} else {
			delayDirRVA = rdataRVA + uint32(rdata.Len())
			for _, nameRVA := range delayNameRVAs {
				var desc [32]byte
				if opts.delayV1VA {
					binary.LittleEndian.PutUint32(desc[0:4], 0) // v1 VA
					binary.LittleEndian.PutUint32(desc[4:8], uint32(opts.imageBase+uint64(nameRVA)))
				} else {
					binary.LittleEndian.PutUint32(desc[0:4], 1) // v2 RVA
					binary.LittleEndian.PutUint32(desc[4:8], nameRVA)
				}
				rdata.Write(desc[:])
			}
			var zero [32]byte
			rdata.Write(zero[:])
			delayDirSize = uint32((len(delayNameRVAs) + 1) * 32)
		}
	}

	rdataBytes := make([]byte, rdataCapacity)
	copy(rdataBytes, rdata.Bytes())

	optHdrSize := uint16(224) // PE32
	if opts.pe64 {
		optHdrSize = 240 // PE32+
	}
	numSections := uint16(1)
	if opts.bssSectionRVA != 0 {
		numSections = 2
	}

	img := make([]byte, int(rdataFileOff)+len(rdataBytes))
	// DOS header
	img[0] = 'M'
	img[1] = 'Z'
	binary.LittleEndian.PutUint32(img[0x3c:0x40], dosStubSize)
	// PE signature
	copy(img[dosStubSize:dosStubSize+4], []byte{'P', 'E', 0, 0})
	// COFF header
	coff := dosStubSize + peSigSize
	if opts.pe64 {
		binary.LittleEndian.PutUint16(img[coff:coff+2], 0x8664) // AMD64
	} else {
		binary.LittleEndian.PutUint16(img[coff:coff+2], 0x014c) // I386
	}
	binary.LittleEndian.PutUint16(img[coff+2:coff+4], numSections)
	binary.LittleEndian.PutUint16(img[coff+16:coff+18], optHdrSize)
	binary.LittleEndian.PutUint16(img[coff+18:coff+20], 0x0002) // IMAGE_FILE_EXECUTABLE_IMAGE

	// Optional header
	opt := coff + coffSize
	var ddOff int
	if opts.pe64 {
		binary.LittleEndian.PutUint16(img[opt:opt+2], 0x20b) // PE32+
		binary.LittleEndian.PutUint64(img[opt+24:opt+32], opts.imageBase)
		binary.LittleEndian.PutUint32(img[opt+32:opt+36], 0x1000) // SectionAlignment
		binary.LittleEndian.PutUint32(img[opt+36:opt+40], 0x200)  // FileAlignment
		binary.LittleEndian.PutUint32(img[opt+56:opt+60], 0x4000) // SizeOfImage
		binary.LittleEndian.PutUint32(img[opt+60:opt+64], rdataFileOff)
		binary.LittleEndian.PutUint32(img[opt+108:opt+112], 16) // NumberOfRvaAndSizes
		ddOff = opt + 112
	} else {
		binary.LittleEndian.PutUint16(img[opt:opt+2], 0x10b) // PE32
		binary.LittleEndian.PutUint32(img[opt+28:opt+32], uint32(opts.imageBase))
		binary.LittleEndian.PutUint32(img[opt+32:opt+36], 0x1000)
		binary.LittleEndian.PutUint32(img[opt+36:opt+40], 0x200)
		binary.LittleEndian.PutUint32(img[opt+56:opt+60], 0x4000)
		binary.LittleEndian.PutUint32(img[opt+60:opt+64], rdataFileOff)
		binary.LittleEndian.PutUint32(img[opt+92:opt+96], 16)
		ddOff = opt + 96
	}
	// DataDirectory[1] = IMPORT, DataDirectory[13] = DELAY_IMPORT
	binary.LittleEndian.PutUint32(img[ddOff+1*8:ddOff+1*8+4], importDirRVA)
	binary.LittleEndian.PutUint32(img[ddOff+1*8+4:ddOff+1*8+8], importDirSize)
	binary.LittleEndian.PutUint32(img[ddOff+13*8:ddOff+13*8+4], delayDirRVA)
	binary.LittleEndian.PutUint32(img[ddOff+13*8+4:ddOff+13*8+8], delayDirSize)

	// Section 0: .rdata
	sec := opt + int(optHdrSize)
	copy(img[sec:sec+8], ".rdata")
	binary.LittleEndian.PutUint32(img[sec+8:sec+12], uint32(len(rdataBytes)))  // VirtualSize
	binary.LittleEndian.PutUint32(img[sec+12:sec+16], rdataRVA)                // VirtualAddress
	binary.LittleEndian.PutUint32(img[sec+16:sec+20], uint32(len(rdataBytes))) // SizeOfRawData
	binary.LittleEndian.PutUint32(img[sec+20:sec+24], rdataFileOff)            // PointerToRawData
	binary.LittleEndian.PutUint32(img[sec+36:sec+40], 0x40000040)

	// Optional Section 1: .bss (SizeOfRawData == 0)
	if opts.bssSectionRVA != 0 {
		sec2 := sec + secHdrSize
		copy(img[sec2:sec2+8], ".bss")
		binary.LittleEndian.PutUint32(img[sec2+8:sec2+12], 0x1000) // VirtualSize
		binary.LittleEndian.PutUint32(img[sec2+12:sec2+16], opts.bssSectionRVA)
		binary.LittleEndian.PutUint32(img[sec2+16:sec2+20], 0) // SizeOfRawData = 0 (BSS)
		binary.LittleEndian.PutUint32(img[sec2+20:sec2+24], 0)
		binary.LittleEndian.PutUint32(img[sec2+36:sec2+40], 0xC0000080)
	}

	copy(img[rdataFileOff:], rdataBytes)
	return img
}

func TestAuditPEImportsSynthetic(t *testing.T) {
	t.Run("clean PE32+ system DLLs pass", func(t *testing.T) {
		raw := buildSyntheticPE(syntheticPEOpts{
			pe64:         true,
			imports:      []string{"KERNEL32.dll", "user32.dll", "crypt32.dll"},
			delayImports: []string{"mfplat.dll"},
		})
		rep, err := AuditPEImportsReader(bytes.NewReader(raw))
		if err != nil {
			t.Fatalf("expected clean PE32+ to pass, got: %v", err)
		}
		if len(rep.Imports) != 3 || len(rep.DelayImports) != 1 || rep.DelayImports[0] != "mfplat.dll" {
			t.Fatalf("unexpected report: %+v", rep)
		}
	})

	t.Run("dynamic CRT import is rejected", func(t *testing.T) {
		raw := buildSyntheticPE(syntheticPEOpts{
			pe64:    true,
			imports: []string{"kernel32.dll", "VCRUNTIME140.dll"},
		})
		_, err := AuditPEImportsReader(bytes.NewReader(raw))
		if err == nil || !strings.Contains(err.Error(), "forbidden runtime import DLL") {
			t.Fatalf("expected CRT rejection, got: %v", err)
		}
	})

	t.Run("WebView2Loader import is rejected", func(t *testing.T) {
		raw := buildSyntheticPE(syntheticPEOpts{
			pe64:    true,
			imports: []string{"kernel32.dll", "WebView2Loader.dll"},
		})
		_, err := AuditPEImportsReader(bytes.NewReader(raw))
		if err == nil || !strings.Contains(err.Error(), "forbidden runtime import DLL") {
			t.Fatalf("expected WebView2Loader rejection, got: %v", err)
		}
	})

	t.Run("non-allowlisted v2 RVA delay-import DLL is rejected", func(t *testing.T) {
		raw := buildSyntheticPE(syntheticPEOpts{
			pe64:         true,
			imports:      []string{"kernel32.dll"},
			delayImports: []string{"evil_plugin.dll"},
		})
		_, err := AuditPEImportsReader(bytes.NewReader(raw))
		if err == nil || !strings.Contains(err.Error(), "non-allowlisted delay-import DLL") {
			t.Fatalf("expected non-allowlisted delay-import error, got: %v", err)
		}
	})

	t.Run("v1 VA delay-import DLL in PE32 is parsed and CRT rejected", func(t *testing.T) {
		raw := buildSyntheticPE(syntheticPEOpts{
			pe64:         false,
			imageBase:    0x00400000,
			imports:      []string{"kernel32.dll"},
			delayImports: []string{"MSVCP140.dll"},
			delayV1VA:    true,
		})
		_, err := AuditPEImportsReader(bytes.NewReader(raw))
		if err == nil || !strings.Contains(err.Error(), "forbidden runtime delay-import DLL") {
			t.Fatalf("expected v1 VA delay-import CRT rejection, got: %v", err)
		}
	})

	t.Run("delay-import RVA in BSS section fails closed without panic", func(t *testing.T) {
		raw := buildSyntheticPE(syntheticPEOpts{
			pe64:            true,
			imports:         []string{"kernel32.dll"},
			bssSectionRVA:   0x2000,
			corruptDelayRVA: 0x2010,
		})
		_, err := AuditPEImportsReader(bytes.NewReader(raw))
		if err == nil || !strings.Contains(err.Error(), "BSS section") {
			t.Fatalf("expected BSS rejection, got: %v", err)
		}
	})

	t.Run("out-of-bounds delay-import RVA fails closed", func(t *testing.T) {
		raw := buildSyntheticPE(syntheticPEOpts{
			pe64:            true,
			imports:         []string{"kernel32.dll"},
			corruptDelayRVA: 0x99990,
		})
		_, err := AuditPEImportsReader(bytes.NewReader(raw))
		if err == nil || !strings.Contains(err.Error(), "outside all PE sections") {
			t.Fatalf("expected out-of-bounds error, got: %v", err)
		}
	})
}

func TestAuditPEImportsCurrentGoBinaryOnWindows(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("PE self-binary test runs on Windows")
	}
	exe, err := os.Executable()
	testutil.NoError(t, err)
	rep, err := AuditPEImports(exe)
	if err != nil {
		t.Fatalf("AuditPEImports(%s): %v", exe, err)
	}
	foundKernel32 := false
	for _, lib := range rep.Imports {
		if lib == "kernel32.dll" {
			foundKernel32 = true
		}
	}
	if !foundKernel32 {
		t.Fatalf("expected kernel32.dll in Go PE imports, got %v", rep.Imports)
	}
}
