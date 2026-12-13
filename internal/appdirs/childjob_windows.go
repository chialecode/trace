//go:build windows

package appdirs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
)

// ChildExitError reports a non-zero exit code from a child process managed by
// StartCommandInJob / RunCommandInJob.
type ChildExitError struct {
	Code int
}

func (e *ChildExitError) Error() string {
	return fmt.Sprintf("exit status %d", e.Code)
}

// ExitCode returns the numeric process exit code.
func (e *ChildExitError) ExitCode() int {
	return e.Code
}

// ManagedChild represents a Windows child process atomically attached to a
// per-child Job Object configured with JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE via
// CREATE_SUSPENDED -> AssignProcessToJobObject -> ResumeThread.
type ManagedChild struct {
	pid     uint32
	proc    windows.Handle
	job     windows.Handle
	closeMu sync.Mutex
	closed  bool

	ioWG          sync.WaitGroup
	ioErrs        []error
	ioErrMu       sync.Mutex
	parentClose   []io.Closer
	pipeCloseOnce sync.Once
}

// PID returns the OS process identifier of the child process.
func (c *ManagedChild) PID() int {
	return int(c.pid)
}

func (c *ManagedChild) closeProcessHandles() error {
	c.closeMu.Lock()
	defer c.closeMu.Unlock()
	if c.closed {
		return nil
	}
	c.closed = true
	var firstErr error
	if c.job != 0 {
		if err := windows.CloseHandle(c.job); err != nil && firstErr == nil {
			firstErr = err
		}
		c.job = 0
	}
	if c.proc != 0 {
		if err := windows.CloseHandle(c.proc); err != nil && firstErr == nil {
			firstErr = err
		}
		c.proc = 0
	}
	return firstErr
}

func (c *ManagedChild) closeParentPipes() {
	c.pipeCloseOnce.Do(func() {
		for _, cl := range c.parentClose {
			_ = cl.Close()
		}
	})
}

// Close closes the Job Object handle (immediately terminating the child and
// any descendant processes owned by the job via JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE)
// and releases all parent-side stdio pipe handles idempotently even if Wait is
// never called.
func (c *ManagedChild) Close() error {
	err := c.closeProcessHandles()
	c.closeParentPipes()
	c.ioWG.Wait()
	return err
}

// Wait blocks until the child process exits or ctx is cancelled. If ctx is
// cancelled first, the per-child Job Object is closed immediately so the child
// process tree is atomically reaped by the OS kernel.
func (c *ManagedChild) Wait(ctx context.Context) error {
	done := make(chan struct{})
	var stopWatch sync.Once
	if ctx != nil && ctx.Done() != nil {
		go func() {
			select {
			case <-ctx.Done():
				c.terminateJob()
			case <-done:
			}
		}()
	}

	c.closeMu.Lock()
	proc := c.proc
	c.closeMu.Unlock()

	var waitErr error
	var exitCode uint32
	if proc != 0 {
		event, err := windows.WaitForSingleObject(proc, windows.INFINITE)
		if err != nil {
			waitErr = err
		} else if event != windows.WAIT_OBJECT_0 {
			waitErr = fmt.Errorf("WaitForSingleObject returned %d", event)
		} else if err := windows.GetExitCodeProcess(proc, &exitCode); err != nil {
			waitErr = err
		}
	}

	stopWatch.Do(func() { close(done) })
	_ = c.closeProcessHandles()

	// Drain stdout/stderr copy goroutines before closing parent pipe handles.
	c.ioWG.Wait()
	c.closeParentPipes()

	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if waitErr != nil {
		return waitErr
	}
	if exitCode != 0 {
		return &ChildExitError{Code: int(exitCode)}
	}
	c.ioErrMu.Lock()
	defer c.ioErrMu.Unlock()
	for _, err := range c.ioErrs {
		if err != nil {
			return err
		}
	}
	return nil
}

func (c *ManagedChild) terminateJob() {
	c.closeMu.Lock()
	job := c.job
	c.job = 0
	c.closeMu.Unlock()
	if job != 0 {
		_ = windows.CloseHandle(job)
	}
}

// buildWindowsCommandLine formats argv according to Microsoft's
// CommandLineToArgvW quoting rules (matching syscall/windows.EscapeArg).
func buildWindowsCommandLine(argv []string) string {
	if len(argv) == 0 {
		return ""
	}
	parts := make([]string, len(argv))
	for i, a := range argv {
		parts[i] = windows.EscapeArg(a)
	}
	return strings.Join(parts, " ")
}

func buildWindowsEnvBlock(env []string) ([]uint16, error) {
	if env == nil {
		env = os.Environ()
	}
	var block []uint16
	for _, kv := range env {
		if strings.IndexByte(kv, 0) >= 0 {
			return nil, errors.New("environment variable contains NUL byte")
		}
		block = append(block, utf16.Encode([]rune(kv))...)
		block = append(block, 0)
	}
	if len(block) == 0 {
		block = append(block, 0)
	}
	block = append(block, 0)
	return block, nil
}

func openDevNullInheritable(access uint32) (*os.File, windows.Handle, error) {
	p, err := windows.UTF16PtrFromString("NUL")
	if err != nil {
		return nil, 0, err
	}
	sa := &windows.SecurityAttributes{
		Length:        uint32(unsafe.Sizeof(windows.SecurityAttributes{})),
		InheritHandle: 1,
	}
	h, err := windows.CreateFile(p, access, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, sa, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return nil, 0, err
	}
	return os.NewFile(uintptr(h), "NUL"), h, nil
}

func makeInheritablePipe(forChildRead bool) (parent *os.File, child *os.File, childHandle windows.Handle, err error) {
	r, w, err := os.Pipe()
	if err != nil {
		return nil, nil, 0, err
	}
	if forChildRead {
		parent, child = w, r
	} else {
		parent, child = r, w
	}
	ch := windows.Handle(child.Fd())
	if err := windows.SetHandleInformation(ch, windows.HANDLE_FLAG_INHERIT, windows.HANDLE_FLAG_INHERIT); err != nil {
		_ = parent.Close()
		_ = child.Close()
		return nil, nil, 0, err
	}
	return parent, child, ch, nil
}

// StartCommandInJob starts cmd on Windows inside a dedicated non-inheritable
// per-child Job Object configured with JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE.
// The child is created with CREATE_SUSPENDED | CREATE_NO_WINDOW, atomically
// assigned to the Job Object before its first user instruction executes, and
// resumed via ResumeThread. If assignment fails, the suspended process is
// immediately terminated so no unmanaged orphan can escape.
func StartCommandInJob(ctx context.Context, cmd *exec.Cmd) (*ManagedChild, error) {
	if cmd == nil {
		return nil, errors.New("nil exec.Cmd")
	}
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}

	exePath := cmd.Path
	if exePath == "" && len(cmd.Args) > 0 {
		exePath = cmd.Args[0]
	}
	if exePath == "" {
		return nil, errors.New("empty executable path")
	}
	if !filepath.IsAbs(exePath) {
		resolved, err := exec.LookPath(exePath)
		if err != nil {
			return nil, err
		}
		exePath = resolved
	}

	argv := cmd.Args
	if len(argv) == 0 {
		argv = []string{exePath}
	}
	cmdLineStr := buildWindowsCommandLine(argv)

	appPtr, err := windows.UTF16PtrFromString(exePath)
	if err != nil {
		return nil, err
	}
	cmdLinePtr, err := windows.UTF16PtrFromString(cmdLineStr)
	if err != nil {
		return nil, err
	}
	var dirPtr *uint16
	if strings.TrimSpace(cmd.Dir) != "" {
		dirPtr, err = windows.UTF16PtrFromString(cmd.Dir)
		if err != nil {
			return nil, err
		}
	}
	envBlock, err := buildWindowsEnvBlock(cmd.Env)
	if err != nil {
		return nil, err
	}

	mc := &ManagedChild{}
	var childClose []io.Closer
	cleanupHandles := func() {
		for _, cl := range childClose {
			_ = cl.Close()
		}
		for _, cl := range mc.parentClose {
			_ = cl.Close()
		}
	}

	// Setup stdin.
	var stdinH windows.Handle
	var stdinCopy func()
	if cmd.Stdin == nil {
		f, h, err := openDevNullInheritable(windows.GENERIC_READ)
		if err != nil {
			cleanupHandles()
			return nil, err
		}
		childClose = append(childClose, f)
		stdinH = h
	} else {
		p, ch, h, err := makeInheritablePipe(true)
		if err != nil {
			cleanupHandles()
			return nil, err
		}
		childClose = append(childClose, ch)
		mc.parentClose = append(mc.parentClose, p)
		stdinH = h
		src := cmd.Stdin
		stdinCopy = func() {
			_, copyErr := io.Copy(p, src)
			_ = p.Close()
			if copyErr != nil && !errors.Is(copyErr, os.ErrClosed) {
				mc.ioErrMu.Lock()
				mc.ioErrs = append(mc.ioErrs, copyErr)
				mc.ioErrMu.Unlock()
			}
		}
	}

	setupOutput := func(dst io.Writer) (windows.Handle, func(), error) {
		if dst == nil || dst == io.Discard {
			f, h, err := openDevNullInheritable(windows.GENERIC_WRITE)
			if err != nil {
				return 0, nil, err
			}
			childClose = append(childClose, f)
			return h, nil, nil
		}
		p, ch, h, err := makeInheritablePipe(false)
		if err != nil {
			return 0, nil, err
		}
		childClose = append(childClose, ch)
		mc.parentClose = append(mc.parentClose, p)
		copyFn := func() {
			_, copyErr := io.Copy(dst, p)
			if copyErr != nil && !errors.Is(copyErr, os.ErrClosed) {
				mc.ioErrMu.Lock()
				mc.ioErrs = append(mc.ioErrs, copyErr)
				mc.ioErrMu.Unlock()
			}
		}
		return h, copyFn, nil
	}

	stdoutH, stdoutCopy, err := setupOutput(cmd.Stdout)
	if err != nil {
		cleanupHandles()
		return nil, err
	}
	var stderrH windows.Handle
	var stderrCopy func()
	if sameOutputWriter(cmd.Stdout, cmd.Stderr) {
		// Mirror os/exec: share one pipe and one copy goroutine when Stdout == Stderr
		// to prevent concurrent unsynchronized writes to a shared *bytes.Buffer.
		stderrH = stdoutH
	} else {
		stderrH, stderrCopy, err = setupOutput(cmd.Stderr)
		if err != nil {
			cleanupHandles()
			return nil, err
		}
	}

	// Create dedicated non-inheritable Job Object with KILL_ON_JOB_CLOSE.
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		cleanupHandles()
		return nil, fmt.Errorf("CreateJobObject: %w", err)
	}
	var jobInfo windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	jobInfo.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(
		job,
		windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&jobInfo)),
		uint32(unsafe.Sizeof(jobInfo)),
	); err != nil {
		_ = windows.CloseHandle(job)
		cleanupHandles()
		return nil, fmt.Errorf("SetInformationJobObject: %w", err)
	}

	// Restrict inherited handles strictly to the 3 child stdio handles via
	// PROC_THREAD_ATTRIBUTE_HANDLE_LIST (deduplicated).
	inheritHandles := make([]windows.Handle, 0, 3)
	addUniqueHandle := func(h windows.Handle) {
		for _, existing := range inheritHandles {
			if existing == h {
				return
			}
		}
		inheritHandles = append(inheritHandles, h)
	}
	addUniqueHandle(stdinH)
	addUniqueHandle(stdoutH)
	addUniqueHandle(stderrH)

	attrList, err := windows.NewProcThreadAttributeList(1)
	if err != nil {
		_ = windows.CloseHandle(job)
		cleanupHandles()
		return nil, fmt.Errorf("NewProcThreadAttributeList: %w", err)
	}
	defer attrList.Delete()
	if err := attrList.Update(
		windows.PROC_THREAD_ATTRIBUTE_HANDLE_LIST,
		unsafe.Pointer(&inheritHandles[0]),
		uintptr(len(inheritHandles))*unsafe.Sizeof(inheritHandles[0]),
	); err != nil {
		_ = windows.CloseHandle(job)
		cleanupHandles()
		return nil, fmt.Errorf("UpdateProcThreadAttribute: %w", err)
	}

	var siEx windows.StartupInfoEx
	siEx.StartupInfo.Cb = uint32(unsafe.Sizeof(siEx))
	siEx.StartupInfo.Flags = windows.STARTF_USESTDHANDLES | windows.STARTF_USESHOWWINDOW
	siEx.StartupInfo.ShowWindow = windows.SW_HIDE
	siEx.StartupInfo.StdInput = stdinH
	siEx.StartupInfo.StdOutput = stdoutH
	siEx.StartupInfo.StdErr = stderrH
	siEx.ProcThreadAttributeList = attrList.List()

	flags := uint32(windows.CREATE_SUSPENDED |
		windows.CREATE_NO_WINDOW |
		windows.CREATE_UNICODE_ENVIRONMENT |
		windows.EXTENDED_STARTUPINFO_PRESENT |
		belowNormalPriorityClass)

	var pi windows.ProcessInformation
	createErr := windows.CreateProcess(
		appPtr,
		cmdLinePtr,
		nil,
		nil,
		true,
		flags,
		&envBlock[0],
		dirPtr,
		&siEx.StartupInfo,
		&pi,
	)
	runtime.KeepAlive(inheritHandles)
	runtime.KeepAlive(envBlock)
	if createErr != nil {
		_ = windows.CloseHandle(job)
		cleanupHandles()
		return nil, fmt.Errorf("CreateProcess: %w", createErr)
	}

	// Close child ends of stdio pipes in parent immediately after spawn.
	for _, cl := range childClose {
		_ = cl.Close()
	}

	// Atomically attach suspended process to per-child Job Object before resuming.
	if err := windows.AssignProcessToJobObject(job, pi.Process); err != nil {
		_ = windows.TerminateProcess(pi.Process, 1)
		_ = windows.CloseHandle(pi.Thread)
		_ = windows.CloseHandle(pi.Process)
		_ = windows.CloseHandle(job)
		for _, cl := range mc.parentClose {
			_ = cl.Close()
		}
		return nil, fmt.Errorf("AssignProcessToJobObject: %w", err)
	}

	if _, err := windows.ResumeThread(pi.Thread); err != nil {
		_ = windows.TerminateProcess(pi.Process, 1)
		_ = windows.CloseHandle(pi.Thread)
		_ = windows.CloseHandle(pi.Process)
		_ = windows.CloseHandle(job)
		for _, cl := range mc.parentClose {
			_ = cl.Close()
		}
		return nil, fmt.Errorf("ResumeThread: %w", err)
	}
	_ = windows.CloseHandle(pi.Thread)

	mc.pid = pi.ProcessId
	mc.proc = pi.Process
	mc.job = job

	for _, fn := range []func(){stdinCopy, stdoutCopy, stderrCopy} {
		if fn != nil {
			f := fn
			mc.ioWG.Add(1)
			go func() {
				defer mc.ioWG.Done()
				f()
			}()
		}
	}

	return mc, nil
}

// RunCommandInJob starts cmd inside a per-child KILL_ON_JOB_CLOSE Job Object
// and waits for it to finish (or cancels/reaps it cleanly when ctx ends).
func RunCommandInJob(ctx context.Context, cmd *exec.Cmd) error {
	child, err := StartCommandInJob(ctx, cmd)
	if err != nil {
		// Normalize ERROR_FILE_NOT_FOUND to exec.ErrNotFound when appropriate.
		var errno syscall.Errno
		if errors.As(err, &errno) && errno == windows.ERROR_FILE_NOT_FOUND {
			return fmt.Errorf("%w: %v", exec.ErrNotFound, err)
		}
		return err
	}
	return child.Wait(ctx)
}

func sameOutputWriter(a, b io.Writer) bool {
	if a == nil || b == nil || a == io.Discard || b == io.Discard {
		return false
	}
	ta, tb := reflect.TypeOf(a), reflect.TypeOf(b)
	if ta != tb || !ta.Comparable() {
		return false
	}
	return a == b
}
