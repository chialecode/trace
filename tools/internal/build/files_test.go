package build

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestLicenseAndThirdPartyNotices guards the MIT license migration and ensures
// ThirdPartyNotices emits verbatim third-party license texts (including full
// Apache-2.0 text for compiled Apache-2.0 modules such as ebitengine/purego,
// SIL OFL 1.1 for the bundled Inter font, and modernc.org transitive notices).
func TestLicenseAndThirdPartyNotices(t *testing.T) {
	root := filepath.Join("..", "..", "..")

	licRaw, err := os.ReadFile(filepath.Join(root, "LICENSE"))
	if err != nil {
		t.Fatalf("read LICENSE: %v", err)
	}
	licText := string(licRaw)
	if !strings.HasPrefix(licText, "MIT License\n\nCopyright (c) 2026 ChialeCode\n") {
		t.Fatalf("LICENSE header mismatch:\n%s", licText)
	}
	if strings.Contains(strings.ToLower(licText), "apache") {
		t.Fatal("root LICENSE must not contain Apache text")
	}

	// Verify desktop and mobile mygo.json declare MIT and bundle LICENSE.
	for _, tc := range []struct {
		rel     string
		wantRes string
	}{
		{"mygo.json", "LICENSE"},
		{"cmd/trace-mobile/mygo.json", "../../LICENSE"},
	} {
		raw, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(tc.rel)))
		if err != nil {
			t.Fatalf("read %s: %v", tc.rel, err)
		}
		var cfg struct {
			License   string   `json:"license"`
			Resources []string `json:"resources"`
		}
		if err := json.Unmarshal(raw, &cfg); err != nil {
			t.Fatalf("parse %s: %v", tc.rel, err)
		}
		if cfg.License != "MIT" {
			t.Fatalf("%s license = %q, want MIT", tc.rel, cfg.License)
		}
		found := false
		for _, r := range cfg.Resources {
			if r == tc.wantRes {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("%s resources = %v, want %q", tc.rel, cfg.Resources, tc.wantRes)
		}
	}

	// Verify mobile font directory carries the same verbatim OFL.txt as desktop.
	desktopOFL, err := os.ReadFile(filepath.Join(root, "internal", "ui", "fonts", "OFL.txt"))
	if err != nil {
		t.Fatalf("read desktop OFL.txt: %v", err)
	}
	mobileOFL, err := os.ReadFile(filepath.Join(root, "cmd", "trace-mobile", "internal", "theme", "fonts", "OFL.txt"))
	if err != nil {
		t.Fatalf("read mobile OFL.txt: %v", err)
	}
	if !bytes.Equal(desktopOFL, mobileOFL) {
		t.Fatal("cmd/trace-mobile/internal/theme/fonts/OFL.txt differs from internal/ui/fonts/OFL.txt")
	}

	// Generate THIRD-PARTY-NOTICES.txt into a temp directory and verify full
	// verbatim notices are emitted for bundled font, Go stdlib, Apache-2.0
	// deps, reedsolomon supplement, and modernc.org SQLite/libc notices.
	outPath := filepath.Join(t.TempDir(), "THIRD-PARTY-NOTICES.txt")
	if err := ThirdPartyNotices(root, outPath); err != nil {
		t.Fatalf("ThirdPartyNotices: %v", err)
	}
	raw, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatalf("read generated THIRD-PARTY-NOTICES.txt: %v", err)
	}
	notices := string(raw)
	for _, want := range []string{
		"Component: Go Standard Library",
		"Component: Inter 4.1 font (internal/ui/fonts/InterVariable.ttf)",
		"SIL OPEN FONT LICENSE Version 1.1",
		"Module: github.com/ebitengine/purego",
		"Apache License",
		"Version 2.0, January 2004",
		"Module: github.com/yeqown/reedsolomon v1.0.0",
		"[LICENSE (upstream c5f4bc9af094852b52e593a5f964647c43028c51)]",
		"Module: modernc.org/sqlite",
		"[LICENSE-SQLITE]",
		"[LICENSE-3RD-PARTY.md]",
		"Module: modernc.org/libc",
	} {
		if !strings.Contains(notices, want) {
			t.Errorf("THIRD-PARTY-NOTICES.txt missing %q", want)
		}
	}
}
