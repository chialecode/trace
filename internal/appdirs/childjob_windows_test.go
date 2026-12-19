//go:build windows

package appdirs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"trace.invalid/trace/internal/testutil"
)

// TestChildJobHelperProcess acts as a controlled subprocess target for the
// Windows Job Object tests below; it exits immediately during normal `go test`.
func TestChildJobHelperProcess(t *testing.T) {
	mode := os.Getenv("TRACE_CHILDJOB_HELPER_MODE")
	if mode == "" {
		return
	}
	switch mode {
	case "echo":
		fmt.Fprint(os.Stdout, "OUT:"+strings.Join(os.Args[len(os.Args)-2:], "|"))
		fmt.Fprint(os.Stderr, "ERR:ok")
		os.Exit(0)
	case "exit7":
		fmt.Fprint(os.Stderr, "failing with 7")
		os.Exit(7)
	case "sleep":
		fmt.Fprintln(os.Stdout, "READY")
		time.Sleep(60 * time.Second)
		os.Exit(0)
	}
}

func TestBuildWindowsCommandLineRoundTrip(t *testing.T) {
	argv := []string{
		`C:\Program Files\My App\rclone.exe`,
		`copy`,
		`hello world`,
		`quote"inside`,
		`trailing\slash\`,
		`slash\"quote`,
		``,
		`plain-arg`,
	}
	cmdLine := buildWindowsCommandLine(argv)
	ptr, err := windows.UTF16PtrFromString(cmdLine)
	testutil.NoError(t, err)
	var argc int32
	parsedPtr, err := windows.CommandLineToArgv(ptr, &argc)
	if err != nil {
		t.Fatalf("CommandLineToArgv(%q): %v", cmdLine, err)
	}
	defer windows.LocalFree(windows.Handle(unsafe.Pointer(parsedPtr)))

	if int(argc) != len(argv) {
		t.Fatalf("argc = %d, want %d (cmdLine=%q)", argc, len(argv), cmdLine)
	}
	for i := 0; i < len(argv); i++ {
		got := windows.UTF16ToString(parsedPtr[i][:])
		if got != argv[i] {
			t.Errorf("arg[%d] = %q, want %q (cmdLine=%q)", i, got, argv[i], cmdLine)
		}
	}
}

func TestRunCommandInJobOutputAndExitCode(t *testing.T) {
	t.Run("captures stdout and stderr with quoted args", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		cmd := exec.Command(os.Args[0], "-test.run=^TestChildJobHelperProcess$", "--", `hello "world"`, `path\with spaces\`)
		cmd.Env = append(os.Environ(), "TRACE_CHILDJOB_HELPER_MODE=echo")
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := RunCommandInJob(context.Background(), cmd); err != nil {
			t.Fatalf("RunCommandInJob: %v", err)
		}
		wantOut := `OUT:hello "world"|path\with spaces\`
		if !strings.Contains(stdout.String(), wantOut) {
			t.Fatalf("stdout = %q, want substring %q", stdout.String(), wantOut)
		}
		if !strings.Contains(stderr.String(), "ERR:ok") {
			t.Fatalf("stderr = %q, want ERR:ok", stderr.String())
		}
	})

	t.Run("shared Stdout and Stderr buffer uses single pipe without race", func(t *testing.T) {
		var combined bytes.Buffer
		cmd := exec.Command(os.Args[0], "-test.run=^TestChildJobHelperProcess$", "--", "a1", "b2")
		cmd.Env = append(os.Environ(), "TRACE_CHILDJOB_HELPER_MODE=echo")
		cmd.Stdout = &combined
		cmd.Stderr = &combined
		if err := RunCommandInJob(context.Background(), cmd); err != nil {
			t.Fatalf("RunCommandInJob shared writer: %v", err)
		}
		got := combined.String()
		if !strings.Contains(got, "OUT:a1|b2") || !strings.Contains(got, "ERR:ok") {
			t.Fatalf("combined output = %q, want both OUT:a1|b2 and ERR:ok", got)
		}
	})

	t.Run("propagates non-zero exit code", func(t *testing.T) {
		var stderr bytes.Buffer
		cmd := exec.Command(os.Args[0], "-test.run=^TestChildJobHelperProcess$")
		cmd.Env = append(os.Environ(), "TRACE_CHILDJOB_HELPER_MODE=exit7")
		cmd.Stderr = &stderr
		err := RunCommandInJob(context.Background(), cmd)
		var ce *ChildExitError
		if !errors.As(err, &ce) || ce.ExitCode() != 7 {
			t.Fatalf("err = %v, want *ChildExitError{Code: 7}", err)
		}
		if !strings.Contains(stderr.String(), "failing with 7") {
			t.Fatalf("stderr = %q", stderr.String())
		}
	})
}

func TestStartCommandInJobKillsChildOnJobClose(t *testing.T) {
	var stdout bytes.Buffer
	cmd := exec.Command(os.Args[0], "-test.run=^TestChildJobHelperProcess$")
	cmd.Env = append(os.Environ(), "TRACE_CHILDJOB_HELPER_MODE=sleep")
	cmd.Stdout = &stdout
	child, err := StartCommandInJob(context.Background(), cmd)
	if err != nil {
		t.Fatalf("StartCommandInJob: %v", err)
	}
	pid := uint32(child.PID())
	if pid == 0 {
		_ = child.Close()
		t.Fatal("expected non-zero child PID")
	}

	// Open an independent SYNCHRONIZE handle to observe OS-level child termination.
	obsHandle, err := windows.OpenProcess(windows.SYNCHRONIZE, false, pid)
	if err != nil {
		_ = child.Close()
		t.Fatalf("OpenProcess(%d): %v", pid, err)
	}
	defer windows.CloseHandle(obsHandle)

	// Closing the Job Object (without calling Wait) must reap the child within 1s
	// AND release all parent-side stdio pipes cleanly.
	t0 := time.Now()
	if err := child.Close(); err != nil {
		t.Fatalf("child.Close: %v", err)
	}
	ev, waitErr := windows.WaitForSingleObject(obsHandle, 1000)
	if waitErr != nil || ev != windows.WAIT_OBJECT_0 {
		t.Fatalf("child pid %d did not exit within 1s after Job close (ev=%d err=%v elapsed=%s)", pid, ev, waitErr, time.Since(t0))
	}
	// Verify parent pipe handles were closed (subsequent Close returns os.ErrClosed).
	for _, cl := range child.parentClose {
		if cerr := cl.Close(); !errors.Is(cerr, os.ErrClosed) {
			t.Fatalf("expected parent pipe already closed after child.Close(), got: %v", cerr)
		}
	}
}
