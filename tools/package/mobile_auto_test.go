package main

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeAutoFixture(t *testing.T, withAPK bool, commit string) (root, stage string) {
	t.Helper()
	root = t.TempDir()
	stage = t.TempDir()
	if withAPK {
		if err := os.WriteFile(filepath.Join(stage, "trace-dev-0.1.1-dev.x-1-abcd1234.apk"), []byte("apk"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if commit != "" {
		dir := filepath.Join(root, "dist", "trace-mobile", "dev")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "VERSION.txt"), []byte(fmt.Sprintf("version=0.1.1-dev.x\ncommit=%s\nabis=arm64-v8a,armeabi-v7a,x86_64\napk_sha256=%x\n", commit, sha256.Sum256([]byte("apk")))), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root, stage
}

func TestHostedPackageAndABIRequiredForReuse(t *testing.T) {
	root, stage := writeAutoFixture(t, true, "abc123")
	deps := mobileAutoDeps{Root: root, StageDir: func() (string, error) { return stage, nil }, Git: func(string, ...string) (string, int, error) { return "", 0, nil }}
	path := filepath.Join(root, "dist", "trace-mobile", "dev", "VERSION.txt")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, bytes.ReplaceAll(raw, []byte(",armeabi-v7a,x86_64"), nil), 0600); err != nil {
		t.Fatal(err)
	}
	if need, _ := devMobileNeedsRebuild(deps, "all"); !need {
		t.Fatal("single ABI package reused for all")
	}
	if need, _ := devMobileNeedsRebuild(deps, "arm64"); need {
		t.Fatal("matching ABI not reused")
	}
	if err := os.WriteFile(filepath.Join(stage, "trace-dev-0.1.1-dev.x-1-abcd1234.apk"), []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	if need, _ := devMobileNeedsRebuild(deps, "arm64"); !need {
		t.Fatal("different hosted APK reused")
	}
}

func TestAutoStageDevMobileDecisions(t *testing.T) {
	cases := []struct {
		name      string
		withAPK   bool
		commit    string
		status    string
		diffCode  int
		wantBuild bool
	}{
		{"nothing hosted", false, "abc123", "", 0, true},
		{"no commit on record", true, "", "", 0, true},
		{"dirty hosted build", true, "abc123-dirty", "", 0, true},
		{"uncommitted mobile changes", true, "abc123", " M cmd/trace-mobile/main.go\n", 0, true},
		{"mobile changed since hosted", true, "abc123", "", 1, true},
		{"unknown hosted commit", true, "abc123", "", 128, true},
		{"up to date", true, "abc123", "", 0, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root, stage := writeAutoFixture(t, tc.withAPK, tc.commit)
			built := false
			var gitCalls []string
			deps := mobileAutoDeps{
				Root:     root,
				StageDir: func() (string, error) { return stage, nil },
				Git: func(_ string, args ...string) (string, int, error) {
					gitCalls = append(gitCalls, strings.Join(args, " "))
					switch args[0] {
					case "status":
						return tc.status, 0, nil
					case "diff":
						return "", tc.diffCode, nil
					}
					return "", 0, nil
				},
				BuildStage: func(string) error { built = true; return nil },
			}
			var out bytes.Buffer
			runAutoStageDevMobile(deps, "all", &out)
			if built != tc.wantBuild {
				t.Fatalf("built=%v want %v; out=%s", built, tc.wantBuild, out.String())
			}
			for _, c := range gitCalls {
				if strings.HasPrefix(c, "diff") && !strings.Contains(c, "cmd/trace-mobile") {
					t.Fatalf("git diff not scoped to mobile paths: %q", c)
				}
			}
		})
	}
}

func TestAutoStageDevMobileBuildFailureOnlyWarns(t *testing.T) {
	root, stage := writeAutoFixture(t, false, "")
	var out bytes.Buffer
	runAutoStageDevMobile(mobileAutoDeps{
		Root:       root,
		StageDir:   func() (string, error) { return stage, nil },
		Git:        func(string, ...string) (string, int, error) { return "", 0, nil },
		BuildStage: func(string) error { return errors.New("no JDK") },
	}, "all", &out)
	if !strings.Contains(out.String(), "WARNING") || !strings.Contains(out.String(), "desktop install is unaffected") {
		t.Fatalf("expected a non-fatal warning, got %q", out.String())
	}
}

func TestAutoStageDevMobileSkipsWhenStageDirUnavailable(t *testing.T) {
	built := false
	var out bytes.Buffer
	runAutoStageDevMobile(mobileAutoDeps{
		Root:       t.TempDir(),
		StageDir:   func() (string, error) { return "", errors.New("not dev") },
		Git:        func(string, ...string) (string, int, error) { return "", 0, nil },
		BuildStage: func(string) error { built = true; return nil },
	}, "all", &out)
	if built {
		t.Fatal("must not build when the dev mobile-updates directory cannot be resolved")
	}
}
