package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"trace.invalid/trace/internal/appdirs"
	"trace.invalid/trace/tools/internal/build"
)

// Local delivery uses the regular per-user TRACE installation. The isolated
// test identity is reserved for automated installer rehearsals.
const (
	appIdentity        = appdirs.Slug
	appIdentifier      = appdirs.Identifier
	displayName        = appdirs.DisplayName
	exeName            = appdirs.Executable
	quitTimeout        = 30 * time.Second
	quitRequestTimeout = 15 * time.Second
	quitPoll           = 250 * time.Millisecond
	windowWait         = 10 * time.Minute
	windowPoll         = 2 * time.Second
	flagQuitUpdate     = "--quit-for-update"
	flagBackground     = "--background"
	installEnv         = "TRACE_AUTO_INSTALL"
	installResultTo    = "artifacts/package/install.json"
	installOnlyCommand = "go run ./tools/package -install-only"
)

// installEntry is what the uninstall entry of an identity says.
type installEntry struct {
	Location string
	Version  string
}

// uninstallReader reads HKCU\Software\Microsoft\Windows\CurrentVersion\Uninstall.
type uninstallReader interface {
	Lookup(identifier string) (installEntry, bool, error)
}

// processes finds, asks to quit and launches TRACE by its executable.
// There is deliberately no way to kill a process. WindowOpen reports whether
// a window of it can be seen (minimized counts, hidden to the tray does
// not). Launch reports whether the new process stayed inside this tool's job
// object, where it may end when the command that ran the tool ends.
type processes interface {
	Running(exe string) (bool, error)
	WindowOpen(exe string) (bool, error)
	RequestQuit(exe string) error
	Launch(exe string, args []string) (inJob bool, err error)
}

// desktopInstaller holds what an install depends on, so tests can replace the
// registry, the processes, the installer and the clock.
type desktopInstaller struct {
	LocalAppData  string
	Setup         string
	Version       string
	Registry      uninstallReader
	Procs         processes
	RunSetup      func(setup string) error
	Now           func() time.Time
	Sleep         func(time.Duration)
	Timeout       time.Duration // waiting for TRACE to quit
	WindowWait    time.Duration // waiting for its window to close
	WindowPoll    time.Duration
	SourceBinding build.SourceBinding
	Logf          func(format string, args ...any)
}

// nullableString marshals an empty or whitespace-only string as JSON null
// instead of "", keeping every unified receipt field present without omitempty.
type nullableString string

func (s nullableString) MarshalJSON() ([]byte, error) {
	if strings.TrimSpace(string(s)) == "" {
		return []byte("null"), nil
	}
	return json.Marshal(string(s))
}

func (s *nullableString) UnmarshalJSON(data []byte) error {
	if strings.TrimSpace(string(data)) == "null" {
		*s = ""
		return nil
	}
	var v string
	if err := json.Unmarshal(data, &v); err != nil {
		return err
	}
	*s = nullableString(v)
	return nil
}

// installResult is artifacts/package/install.json, in the camelCase
// fields every desktop app of this author writes for its local install.
type installResult struct {
	Identity     string         `json:"identity"`
	Installed    bool           `json:"installed"`
	Skipped      bool           `json:"skipped"`
	Reason       nullableString `json:"reason"`
	Error        nullableString `json:"error"`
	Guidance     nullableString `json:"guidance"`
	FirstInstall bool           `json:"firstInstall"`
	OldVersion   nullableString `json:"oldVersion"`
	NewVersion   nullableString `json:"newVersion"`
	Location     nullableString `json:"installLocation"`
	WasRunning   bool           `json:"wasRunning"`
	WindowOpen   bool           `json:"windowOpen"`
	Deferred     bool           `json:"deferred"`
	DeferMs      int64          `json:"deferMs"`
	QuitMs       int64          `json:"quitMs"`
	Relaunched   bool           `json:"relaunched"`
	Background   bool           `json:"background"`
	// InJob: the started TRACE could not leave the job object of the
	// command that ran this tool and may end with it.
	InJob             bool           `json:"inJob"`
	GitHeadSHA        nullableString `json:"gitHeadSha"`
	SourceFingerprint nullableString `json:"sourceFingerprint"`
	Dirty             bool           `json:"dirty"`
	ElapsedMs         int64          `json:"elapsedMs"`
	At                string         `json:"at"`
}

// installFailure is a failed install: Reason is the receipt's reason code.
type installFailure struct {
	Reason string
	Err    error
}

func (f *installFailure) Error() string { return f.Err.Error() }
func (f *installFailure) Unwrap() error { return f.Err }

func failure(reason string, format string, args ...any) error {
	return &installFailure{Reason: reason, Err: fmt.Errorf(format, args...)}
}

// skipReason tells why the automatic install does not run: a reason code
// and what to tell the user, or "".
func skipReason(getenv func(string) string) (reason, guidance string) {
	if strings.TrimSpace(getenv(installEnv)) == "0" {
		return "disabled", installEnv + "=0：跳过本机正式版自动安装"
	}
	if strings.EqualFold(strings.TrimSpace(getenv("CI")), "true") {
		return "ci", "CI 上不安装正式版"
	}
	return "", ""
}

func (d *desktopInstaller) logf(format string, args ...any) {
	if d.Logf != nil {
		d.Logf(format, args...)
	}
}

// Run installs the stable package. A skip is not a failure; a failed
// install returns the error with the result.
func (d *desktopInstaller) Run() (installResult, error) {
	start := d.Now()
	res := installResult{
		Identity:          appIdentity,
		NewVersion:        nullableString(d.Version),
		GitHeadSHA:        nullableString(d.SourceBinding.GitHeadSHA),
		SourceFingerprint: nullableString(d.SourceBinding.SourceFingerprint),
		Dirty:             d.SourceBinding.Dirty,
		At:                start.UTC().Format(time.RFC3339),
	}
	finish := func(err error) (installResult, error) {
		res.ElapsedMs = d.Now().Sub(start).Milliseconds()
		if err != nil {
			res.Error = nullableString(err.Error())
			var f *installFailure
			if errors.As(err, &f) {
				res.Reason = nullableString(f.Reason)
			}
		}
		return res, err
	}

	entry, ok, err := d.Registry.Lookup(appIdentifier)
	if err != nil {
		return finish(failure("entry_read_failed", "读取 %s 的卸载项：%w", displayName, err))
	}
	res.FirstInstall = !ok || strings.TrimSpace(entry.Location) == ""
	if !res.FirstInstall {
		res.OldVersion, res.Location = nullableString(entry.Version), nullableString(entry.Location)
		if err := d.closeInstalled(&res, filepath.Join(entry.Location, exeName)); err != nil || res.Skipped {
			return finish(err)
		}
	}

	pending := false
	if d.LocalAppData != "" {
		pending, err = appdirs.LegacyDataPending(d.LocalAppData)
		if err != nil {
			return finish(failure("migration_failed", "检查旧版数据：%w", err))
		}
		if pending {
			legacyExe := filepath.Join(d.LocalAppData, "Programs", "trace-dev", "trace.exe")
			if err := d.closeInstalled(&res, legacyExe); err != nil || res.Skipped {
				return finish(err)
			}
		}
	}
	if res.FirstInstall {
		d.logf("==> [install] 本机没有 %s，静默完成首次安装 %s…", displayName, d.Version)
	} else {
		d.logf("==> [install] 静默安装 %s %s…", displayName, d.Version)
	}
	if err := d.RunSetup(d.Setup); err != nil {
		return finish(failure("installer_failed", "静默安装失败：%w", err))
	}
	after, ok, err := d.Registry.Lookup(appIdentifier)
	if err != nil || !ok || strings.TrimSpace(after.Location) == "" {
		return finish(failure("entry_missing", "安装后读不到 %s 的卸载项：%v", displayName, err))
	}
	if after.Version != d.Version {
		return finish(failure("version_mismatch", "安装后的版本是 %q，不是 %s", after.Version, d.Version))
	}
	res.Installed, res.Location = true, nullableString(after.Location)

	if pending {
		d.logf("==> [install] 正在导入 TRACE Dev 的数据…")
		if err := appdirs.ImportLegacyData(d.LocalAppData); err != nil {
			return finish(failure("migration_failed", "导入旧版数据：%w", err))
		}
	}
	inJob, err := d.Procs.Launch(filepath.Join(after.Location, exeName), []string{flagBackground, "--local-install"})
	if err != nil {
		return finish(failure("launch_failed", "已安装 %s，在托盘打开失败：%w", d.Version, err))
	}
	res.Relaunched, res.Background, res.InJob = true, true, inJob
	return finish(nil)
}

// closeInstalled gets the installed TRACE out of the way: it waits while
// its window is open (skipping the install when that lasts), then asks it to
// save and quit. It never ends it by force.
func (d *desktopInstaller) closeInstalled(res *installResult, exe string) error {
	running, err := d.Procs.Running(exe)
	if err != nil {
		return failure("process_check_failed", "检查 %s 是否在运行：%w", displayName, err)
	}
	res.WasRunning = running
	if !running {
		return nil
	}

	open, err := d.Procs.WindowOpen(exe)
	if err != nil {
		return failure("process_check_failed", "检查 %s 的窗口：%w", displayName, err)
	}
	if open {
		res.WindowOpen, res.Deferred = true, true
		wait, poll := d.WindowWait, d.WindowPoll
		if wait <= 0 {
			wait = windowWait
		}
		if poll <= 0 {
			poll = windowPoll
		}
		d.logf("==> [install] %s 的窗口开着，等它关闭或隐藏到托盘（最多 %d 分钟）…", displayName, int(wait/time.Minute))
		deferStart := d.Now()
		for open && running {
			if d.Now().Sub(deferStart) >= wait {
				res.DeferMs = d.Now().Sub(deferStart).Milliseconds()
				res.Skipped, res.Reason = true, "window_open"
				res.Guidance = nullableString(fmt.Sprintf("%s 的窗口开着（你可能正在用），等了 %d 分钟仍没关闭，这次没有安装；关掉窗口或隐藏到托盘后运行 %s", displayName, int(wait/time.Minute), installOnlyCommand))
				return nil
			}
			d.Sleep(poll)
			if running, err = d.Procs.Running(exe); err != nil {
				return failure("process_check_failed", "检查 %s 是否在运行：%w", displayName, err)
			}
			if running {
				if open, err = d.Procs.WindowOpen(exe); err != nil {
					return failure("process_check_failed", "检查 %s 的窗口：%w", displayName, err)
				}
			}
		}
		res.DeferMs = d.Now().Sub(deferStart).Milliseconds()
		// It may have exited between the last two checks.
		if running {
			if running, err = d.Procs.Running(exe); err != nil {
				return failure("process_check_failed", "检查 %s 是否在运行：%w", displayName, err)
			}
		}
		if !running {
			return nil
		}
	}

	d.logf("==> [install] 请托盘里的 %s 保存并退出…", displayName)
	quitStart := d.Now()
	if err := d.Procs.RequestQuit(exe); err != nil {
		return failure("quit_failed", "请 %s 退出：%w，这次没有安装", displayName, err)
	}
	timeout := d.Timeout
	if timeout <= 0 {
		timeout = quitTimeout
	}
	for {
		still, err := d.Procs.Running(exe)
		if err != nil {
			return failure("process_check_failed", "检查 %s 是否已退出：%w，这次没有安装", displayName, err)
		}
		if !still {
			break
		}
		if d.Now().Sub(quitStart) >= timeout {
			return failure("quit_timeout", "%s 正在收尾（缓存或录制），%d 秒内没有退出，这次没有安装；没有强制结束它", displayName, int(timeout/time.Second))
		}
		d.Sleep(quitPoll)
	}
	res.QuitMs = d.Now().Sub(quitStart).Milliseconds()
	return nil
}

func writeInstallResult(path string, res installResult) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(res, "", "  ")
	if err != nil {
		return err
	}
	safe := appdirs.SanitizeTerminalJSON(raw)
	return os.WriteFile(path, append(safe, '\n'), 0o644)
}

var errUnsupported = errors.New("本机自动安装只支持 Windows")
