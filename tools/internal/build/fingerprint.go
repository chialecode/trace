package build

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// SourceBinding binds a packaging or rehearsal receipt to the exact Git HEAD
// commit and deterministic SHA-256 fingerprint of the repository's source,
// config, and asset files. Any source edit invalidates older receipts.
type SourceBinding struct {
	GitHeadSHA        string `json:"gitHeadSha"`
	SourceFingerprint string `json:"sourceFingerprint"`
	Dirty             bool   `json:"dirty"`
}

var fingerprintRoots = []string{
	"go.mod",
	"go.sum",
	"mygo.json",
	"main.go",
	"LICENSE",
	"THIRD-PARTY-NOTICES.txt",
	"release-keys",
	"cmd",
	"internal",
	"tools",
	"assets",
}

var fingerprintSkipDirs = map[string]bool{
	".git":      true,
	".local":    true,
	".mygo":     true,
	"artifacts": true,
	"build":     true,
	"dist":      true,
	"tmp":       true,
	"vendor":    true,
}

// ComputeSourceFingerprint computes the deterministic SourceBinding for root.
func ComputeSourceFingerprint(root string) (SourceBinding, error) {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return SourceBinding{}, err
	}
	headSHA, err := Git(absRoot, "rev-parse", "HEAD")
	if err != nil {
		return SourceBinding{}, fmt.Errorf("resolve gitHeadSha: %w", err)
	}
	status, err := Git(absRoot, "status", "--porcelain", "--untracked-files=normal")
	if err != nil {
		return SourceBinding{}, fmt.Errorf("check git status: %w", err)
	}

	var relFiles []string
	for _, entry := range fingerprintRoots {
		full := filepath.Join(absRoot, filepath.FromSlash(entry))
		st, statErr := os.Lstat(full)
		if statErr != nil {
			if os.IsNotExist(statErr) {
				continue
			}
			return SourceBinding{}, statErr
		}
		if !st.IsDir() {
			if st.Mode().IsRegular() {
				relFiles = append(relFiles, filepath.ToSlash(entry))
			}
			continue
		}
		walkErr := filepath.WalkDir(full, func(path string, d fs.DirEntry, wErr error) error {
			if wErr != nil {
				return wErr
			}
			if d.IsDir() {
				if fingerprintSkipDirs[d.Name()] {
					return filepath.SkipDir
				}
				return nil
			}
			if !d.Type().IsRegular() {
				return nil
			}
			rel, rErr := filepath.Rel(absRoot, path)
			if rErr != nil {
				return rErr
			}
			relFiles = append(relFiles, filepath.ToSlash(rel))
			return nil
		})
		if walkErr != nil {
			return SourceBinding{}, walkErr
		}
	}

	sort.Strings(relFiles)
	treeHash := sha256.New()
	_, _ = io.WriteString(treeHash, "trace-source-fingerprint-v1\n")
	_, _ = io.WriteString(treeHash, headSHA+"\n")
	for _, rel := range relFiles {
		sum, err := SHA256File(filepath.Join(absRoot, filepath.FromSlash(rel)))
		if err != nil {
			return SourceBinding{}, fmt.Errorf("fingerprint %s: %w", rel, err)
		}
		_, _ = io.WriteString(treeHash, rel)
		_, _ = treeHash.Write([]byte{0})
		_, _ = io.WriteString(treeHash, sum+"\n")
	}

	return SourceBinding{
		GitHeadSHA:        headSHA,
		SourceFingerprint: hex.EncodeToString(treeHash.Sum(nil)),
		Dirty:             strings.TrimSpace(status) != "",
	}, nil
}

// VerifySourceBinding recomputes root's current SourceBinding and returns an
// error if expected is empty or does not match the current commit/source tree.
func VerifySourceBinding(root string, expected SourceBinding) error {
	if strings.TrimSpace(expected.GitHeadSHA) == "" {
		return errors.New("receipt missing gitHeadSha")
	}
	if strings.TrimSpace(expected.SourceFingerprint) == "" {
		return errors.New("receipt missing sourceFingerprint")
	}
	cur, err := ComputeSourceFingerprint(root)
	if err != nil {
		return err
	}
	if cur.GitHeadSHA != expected.GitHeadSHA {
		return fmt.Errorf("receipt gitHeadSha mismatch: receipt=%s current=%s", expected.GitHeadSHA, cur.GitHeadSHA)
	}
	if cur.SourceFingerprint != expected.SourceFingerprint {
		return fmt.Errorf("receipt sourceFingerprint mismatch: receipt=%s current=%s", expected.SourceFingerprint, cur.SourceFingerprint)
	}
	return nil
}
