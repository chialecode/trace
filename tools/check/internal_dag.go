package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"runtime"
	"sort"
	"strings"
)

// internalLayerRank assigns every internal/... package a strict unidirectional
// architecture layer (0 = lowest foundation, 9 = top desktop shell).
// Every internal package import edge A -> B must satisfy rank(B) < rank(A),
// guaranteeing an acyclic layered DAG and forbidding lower layers (storage,
// credential, site, library, download, subscription, live, service, etc.) from
// ever importing presentation/shell packages (internal/player, internal/ui,
// internal/shell).
var internalLayerRank = map[string]int{
	// Layer 0: Foundation (zero internal dependencies)
	internalPref + "social":            0,
	internalPref + "appdirs":           0,
	internalPref + "brandicon":         0,
	internalPref + "companionapi":      0,
	internalPref + "credential":        0,
	internalPref + "diskspace":         0,
	internalPref + "overlay":           0,
	internalPref + "testutil":          0,
	internalPref + "locales":           0,
	internalPref + "remote":            0,
	internalPref + "site":              0,
	internalPref + "site/douyin/guard": 0,
	internalPref + "site/douyin/sign":  0,
	internalPref + "storage":           0,
	internalPref + "upload/fakerclone": 0,

	// Layer 1: Persistence, settings, update, pure media remux, and site adapters
	internalPref + "companionclient": 1,
	internalPref + "hlsremux":        1,
	internalPref + "library":         1,
	internalPref + "settings":        1,
	internalPref + "site/bilibili":   1,
	internalPref + "site/douyin":     1,
	internalPref + "site/weibo":      1,
	internalPref + "site/x":          1,
	internalPref + "sitecheck":       1,
	internalPref + "uistate":         1,
	internalPref + "update":          1,

	// Layer 2: Domain transfer/download/upload engines
	internalPref + "download": 2,
	internalPref + "transfer": 2,
	internalPref + "upload":   2,

	// Layer 3: Subscription coordinator
	internalPref + "subscription": 3,

	// Layer 4: Live recording coordinator
	internalPref + "live": 4,

	// Layer 5: Application service orchestrator
	internalPref + "service": 5,

	// Layer 6: Headless remote and mobile companion hosts
	internalPref + "companion":    6,
	internalPref + "remoteserver": 6,

	// Layer 7: Native media player
	internalPref + "player": 7,

	// Layer 8: Desktop declarative UI (must never import internal/shell)
	internalPref + "ui": 8,

	// Layer 9: Desktop shell entrypoint (top layer)
	internalPref + "shell": 9,
}

type goListPkgJSON struct {
	ImportPath   string   `json:"ImportPath"`
	Imports      []string `json:"Imports"`
	Deps         []string `json:"Deps"`
	TestImports  []string `json:"TestImports"`
	XTestImports []string `json:"XTestImports"`
}

func checkInternalDAG() (string, error) {
	return "", checkInternalDAGWith(dependencyCheckTargets(runtime.GOOS), func(goos string) (string, error) {
		extra := []string{"GOOS=" + goos}
		if goos == "linux" {
			extra = append(extra, "GOARCH=amd64")
		}
		return runCmdStdoutWithEnv(extra, "go", "list", "-json", "./internal/...")
	})
}

func checkInternalDAGWith(targets []string, listJSON func(goos string) (string, error)) error {
	for _, goos := range targets {
		out, err := listJSON(goos)
		if err != nil {
			if trimmed := strings.TrimSpace(out); trimmed != "" {
				return fmt.Errorf("go list -json ./internal/... (GOOS=%s) failed: %w\n%s", goos, err, trimmed)
			}
			return fmt.Errorf("go list -json ./internal/... (GOOS=%s) failed: %w", goos, err)
		}
		if err := validateInternalDAGJSON(out); err != nil {
			return fmt.Errorf("GOOS=%s: %w", goos, err)
		}
	}
	return nil
}

// validateInternalDAGJSON decodes `go list -json ./internal/...` output and
// enforces the strict unidirectional internal package DAG:
//  1. Every internal/... package has an assigned layer rank (unknown packages fail loudly).
//  2. Every production import edge pkg -> imp inside internal/... satisfies rank(imp) < rank(pkg).
//  3. Lower-layer packages (rank <= 6) must never import presentation/shell layers
//     (internal/player, internal/ui, internal/shell), even in test imports.
func validateInternalDAGJSON(raw string) error {
	dec := json.NewDecoder(bytes.NewReader([]byte(raw)))
	var pkgs []goListPkgJSON
	for {
		var p goListPkgJSON
		if err := dec.Decode(&p); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return fmt.Errorf("parse go list -json output: %w", err)
		}
		if strings.HasPrefix(p.ImportPath, internalPref) {
			pkgs = append(pkgs, p)
		}
	}
	if len(pkgs) == 0 {
		return errors.New("internal DAG guard: go list -json returned 0 internal packages")
	}

	sort.Slice(pkgs, func(i, j int) bool { return pkgs[i].ImportPath < pkgs[j].ImportPath })

	var violations []string
	for _, p := range pkgs {
		pkgRank, known := internalLayerRank[p.ImportPath]
		if !known {
			violations = append(violations, fmt.Sprintf("unregistered internal package %s (assign a layer in tools/check/internal_dag.go)", p.ImportPath))
			continue
		}
		for _, imp := range p.Imports {
			if !strings.HasPrefix(imp, internalPref) || imp == p.ImportPath {
				continue
			}
			depRank, depKnown := internalLayerRank[imp]
			if !depKnown {
				violations = append(violations, fmt.Sprintf("internal DAG violation: %s imports unregistered package %s", p.ImportPath, imp))
				continue
			}
			if depRank >= pkgRank {
				violations = append(violations, fmt.Sprintf("internal DAG violation: %s (layer %d) must not import %s (layer %d)", p.ImportPath, pkgRank, imp, depRank))
			}
		}
		if pkgRank <= 6 {
			allTest := unionPackages(p.TestImports, p.XTestImports)
			for _, timp := range allTest {
				if !strings.HasPrefix(timp, internalPref) {
					continue
				}
				if depRank, ok := internalLayerRank[timp]; ok && depRank >= 7 {
					violations = append(violations, fmt.Sprintf("internal DAG test violation: lower-layer %s (layer %d) tests must not import presentation/shell %s (layer %d)", p.ImportPath, pkgRank, timp, depRank))
				}
			}
		}
	}
	if len(violations) > 0 {
		return errors.New(strings.Join(violations, "\n"))
	}
	return nil
}
