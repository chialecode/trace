package build

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"

	"github.com/chialecode/trace/internal/appdirs"
)

// The v1.0.0 module archive omits LICENSE. The next upstream commit adds only
// this license to the same source; provenance is recorded beside the file.
//
//go:embed licenses/reedsolomon-v1.0.0.txt
var reedSolomonLicense string

type goModuleInfo struct {
	Path    string `json:"Path"`
	Version string `json:"Version"`
	Dir     string `json:"Dir"`
	Main    bool   `json:"Main"`
}

// MygoBuild runs `go tool mygo build` for windows/amd64 into out with the
// mygo.json in place and the given -ldflags. env adds variables, such as
// the update signing key, to the build alone. It wraps makensis via
// tools/internal/nsiswrap so MyGo's generated installer.nsi delegates Start
// Menu shortcut creation to customStartMenuShortcut and never strips another
// channel's shortcuts.
func MygoBuild(root, out, ldflags string, env []string) (string, error) {
	realMakensis := FindRealMakensis()
	if realMakensis == "" && runtime.GOOS == "windows" {
		// On a fresh Windows host without NSIS yet, run mygo build once so MyGo
		// downloads its pinned NSIS into %LOCALAPPDATA%\mygo\nsis-*, then
		// rebuild with the wrapper so the produced installer is always patched.
		if bootstrapOut, err := runMygoBuild(root, out, ldflags, env, nil, ""); err != nil {
			return bootstrapOut, err
		}
		realMakensis = FindRealMakensis()
	}
	if realMakensis == "" {
		return "", errors.New("makensis not found: cannot build patched Windows installer without NSIS")
	}

	wrapDir, err := os.MkdirTemp("", "trace-nsiswrap-")
	if err != nil {
		return "", fmt.Errorf("create nsiswrap temp dir: %w", err)
	}
	defer os.RemoveAll(wrapDir)

	wrapName := "makensis"
	if runtime.GOOS == "windows" {
		wrapName = "makensis.exe"
	}
	wrapPath := filepath.Join(wrapDir, wrapName)
	if err := buildNSISWrapper(root, wrapPath); err != nil {
		return "", err
	}

	receiptPath := filepath.Join(wrapDir, "patched.ok")
	wrapperEnv := []string{
		EnvRealMakensis + "=" + realMakensis,
		EnvNSISWrapReceipt + "=" + receiptPath,
	}
	outText, err := runMygoBuild(root, out, ldflags, env, wrapperEnv, wrapDir)
	if err != nil {
		return outText, err
	}
	if _, err := os.Stat(receiptPath); err != nil {
		return outText, fmt.Errorf("mygo build finished without invoking the NSIS installer wrapper (%s missing): refusing unpatched installer", receiptPath)
	}
	return outText, nil
}

func buildNSISWrapper(root, wrapPath string) error {
	cmd := exec.Command("go", "build", "-o", wrapPath, "./tools/internal/nsiswrap")
	cmd.Dir = root
	env := os.Environ()
	env = UnsetEnvVar(env, "MYGO_UPDATER_PRIVATE_KEY")
	env = UnsetEnvVar(env, "GOOS")
	env = UnsetEnvVar(env, "GOARCH")
	env = SetEnvVar(env, "CGO_ENABLED", "0")
	env = SetEnvVar(env, "GOFLAGS", "-buildvcs=false")
	cmd.Env = env
	appdirs.SetSubprocessQuiet(cmd)
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("build nsiswrap failed: %w\n%s", err, buf.String())
	}
	return nil
}

func runMygoBuild(root, out, ldflags string, extraEnv, wrapperEnv []string, wrapDir string) (string, error) {
	cmd := exec.Command("go", "tool", "mygo", "build", "-platform", "windows/amd64", "-o", out)
	cmd.Dir = root
	cmdEnv := os.Environ()
	cmdEnv = SetEnvVar(cmdEnv, "CGO_ENABLED", "0")
	cmdEnv = SetEnvVar(cmdEnv, "GOFLAGS", "-buildvcs=false")
	cmdEnv = SetEnvVar(cmdEnv, "MYGO_LDFLAGS", ldflags)
	for _, kv := range extraEnv {
		if k, v, ok := strings.Cut(kv, "="); ok {
			cmdEnv = SetEnvVar(cmdEnv, k, v)
		}
	}
	if wrapDir != "" {
		curPath := GetEnvVar(cmdEnv, "PATH")
		newPath := wrapDir
		if curPath != "" {
			newPath = wrapDir + string(os.PathListSeparator) + curPath
		}
		cmdEnv = SetEnvVar(cmdEnv, "PATH", newPath)
	}
	for _, kv := range wrapperEnv {
		if k, v, ok := strings.Cut(kv, "="); ok {
			cmdEnv = SetEnvVar(cmdEnv, k, v)
		}
	}
	cmd.Env = cmdEnv
	appdirs.SetSubprocessQuiet(cmd)
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	if err := cmd.Run(); err != nil {
		return buf.String(), fmt.Errorf("mygo build failed: %w\n%s", err, buf.String())
	}
	return buf.String(), nil
}

// ThirdPartyNotices writes THIRD-PARTY-NOTICES.txt: the licenses of the Go
// standard library, the bundled font and every module the build uses.
func ThirdPartyNotices(root, outPath string) error {
	var b strings.Builder
	b.WriteString("TRACE Third-Party Notices\n")
	b.WriteString("=========================\n\n")

	writeGoStdlibNotice(&b)

	ofl, err := os.ReadFile(filepath.Join(root, "internal", "ui", "fonts", "OFL.txt"))
	if err != nil || len(bytes.TrimSpace(ofl)) == 0 {
		return fmt.Errorf("missing license for the bundled Inter font: %v", err)
	}
	b.WriteString("------------------------------------------------------------------------\n")
	b.WriteString("Component: Inter 4.1 font (internal/ui/fonts/InterVariable.ttf)\n")
	b.WriteString("------------------------------------------------------------------------\n")
	b.WriteString(strings.TrimSpace(string(ofl)) + "\n\n")

	cmd := exec.Command("go", "list", "-m", "-json", "all")
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=windows", "GOARCH=amd64")
	appdirs.SetSubprocessQuiet(cmd)
	out, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("go list -m -json all: %w", err)
	}
	dec := json.NewDecoder(bytes.NewReader(out))
	var mods []goModuleInfo
	for {
		var m goModuleInfo
		if err := dec.Decode(&m); err != nil {
			if err == io.EOF {
				break
			}
			return err
		}
		if m.Main || m.Dir == "" {
			continue
		}
		mods = append(mods, m)
	}
	if err := writeGoModuleNotices(&b, mods); err != nil {
		return err
	}
	return os.WriteFile(outPath, []byte(b.String()), 0o644)
}

func writeGoStdlibNotice(b *strings.Builder) {
	goRootCmd := exec.Command("go", "env", "GOROOT")
	appdirs.SetSubprocessQuiet(goRootCmd)
	if goRootOut, err := goRootCmd.Output(); err == nil {
		goRoot := strings.TrimSpace(string(goRootOut))
		for _, candidate := range []string{filepath.Join(goRoot, "LICENSE"), filepath.Join(filepath.Dir(goRoot), "LICENSE")} {
			if raw, rErr := os.ReadFile(candidate); rErr == nil {
				b.WriteString("------------------------------------------------------------------------\n")
				b.WriteString(fmt.Sprintf("Component: Go Standard Library (%s)\n", runtime.Version()))
				b.WriteString("------------------------------------------------------------------------\n")
				b.WriteString(strings.TrimSpace(string(raw)) + "\n\n")
				break
			}
		}
	}
}

func writeGoModuleNotices(b *strings.Builder, mods []goModuleInfo) error {
	sort.Slice(mods, func(i, j int) bool { return mods[i].Path < mods[j].Path })
	licenseNames := []string{
		"LICENSE", "LICENSE.md", "LICENSE.txt",
		"LICENSE-GO", "LICENSE-MMAP-GO", "LICENSE-SQLITE", "LICENSE-SQLITE_VEC", "LICENSE-3RD-PARTY.md",
		"COPYING", "COPYING.md", "COPYING.txt",
		"NOTICE", "NOTICE.md", "NOTICE.txt",
		"PATENTS",
	}
	for _, m := range mods {
		b.WriteString("------------------------------------------------------------------------\n")
		b.WriteString(fmt.Sprintf("Module: %s %s\n", m.Path, m.Version))
		b.WriteString("------------------------------------------------------------------------\n")
		foundAny := false
		for _, lname := range licenseNames {
			if raw, err := os.ReadFile(filepath.Join(m.Dir, lname)); err == nil && len(raw) > 0 {
				foundAny = true
				b.WriteString(fmt.Sprintf("[%s]\n%s\n\n", lname, strings.TrimSpace(string(raw))))
			}
		}
		if !foundAny {
			if m.Path == "github.com/yeqown/reedsolomon" && m.Version == "v1.0.0" {
				b.WriteString("[LICENSE (upstream c5f4bc9af094852b52e593a5f964647c43028c51)]\n")
				b.WriteString(reedSolomonLicense + "\n")
			} else {
				return fmt.Errorf("missing license files for module %s %s", m.Path, m.Version)
			}
		}
	}
	return nil
}

// SHA256File returns the hex SHA-256 of a file.
func SHA256File(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// WriteSums writes "<sha256>  <name>" lines of the files of dir, sorted by
// name, to dir/sumsName and returns its content.
func WriteSums(dir, sumsName string, names []string) (string, error) {
	names = append([]string(nil), names...)
	sort.Strings(names)
	var lines []string
	for _, name := range names {
		sum, err := SHA256File(filepath.Join(dir, name))
		if err != nil {
			return "", fmt.Errorf("hash %s: %w", name, err)
		}
		lines = append(lines, fmt.Sprintf("%s  %s", sum, name))
	}
	content := strings.Join(lines, "\n") + "\n"
	return content, os.WriteFile(filepath.Join(dir, sumsName), []byte(content), 0o644)
}

// VerifySums checks the "<sha256>  <name>" lines of dir/sumsName.
func VerifySums(dir, sumsName string) ([]string, error) {
	raw, err := os.ReadFile(filepath.Join(dir, sumsName))
	if err != nil {
		return nil, err
	}
	var names []string
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 || !validBundleName(fields[1]) {
			return nil, fmt.Errorf("%s: invalid line %q", sumsName, line)
		}
		got, err := SHA256File(filepath.Join(dir, fields[1]))
		if err != nil {
			return nil, err
		}
		if got != fields[0] {
			return nil, fmt.Errorf("%s: %s does not match", sumsName, fields[1])
		}
		names = append(names, fields[1])
	}
	return names, nil
}

// CopyFile copies src to dst and syncs it.
func CopyFile(src, dst string) error { return copyFile(src, dst) }

func copiedFileMode(srcMode os.FileMode) os.FileMode {
	perm := srcMode.Perm()
	if perm == 0 {
		return 0o644
	}
	return (perm & 0o755) | 0o600
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	mode := os.FileMode(0o644)
	if st, err := in.Stat(); err == nil {
		mode = copiedFileMode(st.Mode())
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	if err := out.Sync(); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}
