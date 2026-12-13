package build

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestComputeAndVerifySourceFingerprint(t *testing.T) {
	dir := t.TempDir()
	mustGit := func(args ...string) {
		t.Helper()
		if _, err := Git(dir, args...); err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
	}
	mustWrite := func(rel, body string) {
		t.Helper()
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	mustGit("init")
	mustGit("config", "user.name", "Test")
	mustGit("config", "user.email", "test@example.com")
	mustWrite("go.mod", "module example.com/demo\n\ngo 1.27.4\n")
	mustWrite("main.go", "package main\nfunc main() {}\n")
	mustWrite("internal/app/app.go", "package app\nconst V = 1\n")
	mustGit("add", ".")
	mustGit("commit", "-m", "init")

	b1, err := ComputeSourceFingerprint(dir)
	if err != nil {
		t.Fatalf("ComputeSourceFingerprint: %v", err)
	}
	if len(b1.GitHeadSHA) != 40 || len(b1.SourceFingerprint) != 64 || b1.Dirty {
		t.Fatalf("unexpected initial binding: %+v", b1)
	}
	if err := VerifySourceBinding(dir, b1); err != nil {
		t.Fatalf("VerifySourceBinding on identical tree: %v", err)
	}

	// Deterministic across repeated invocations.
	b2, err := ComputeSourceFingerprint(dir)
	if err != nil {
		t.Fatal(err)
	}
	if b1 != b2 {
		t.Fatalf("non-deterministic binding: %+v vs %+v", b1, b2)
	}

	// Uncommitted 1-byte source edit invalidates sourceFingerprint even with same HEAD.
	mustWrite("internal/app/app.go", "package app\nconst V = 2\n")
	if err := VerifySourceBinding(dir, b1); err == nil || !strings.Contains(err.Error(), "sourceFingerprint mismatch") {
		t.Fatalf("expected sourceFingerprint mismatch after edit, got: %v", err)
	}
	bDirty, err := ComputeSourceFingerprint(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !bDirty.Dirty {
		t.Fatal("expected Dirty=true after uncommitted edit")
	}

	// New commit invalidates gitHeadSha binding.
	mustGit("add", ".")
	mustGit("commit", "-m", "v2")
	if err := VerifySourceBinding(dir, b1); err == nil || !strings.Contains(err.Error(), "gitHeadSha mismatch") {
		t.Fatalf("expected gitHeadSha mismatch after commit, got: %v", err)
	}

	// Empty fields rejected.
	if err := VerifySourceBinding(dir, SourceBinding{}); err == nil {
		t.Fatal("expected error for empty SourceBinding")
	}
}
