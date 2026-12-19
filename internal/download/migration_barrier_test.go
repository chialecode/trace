package download

import (
	"net/http"
	"testing"
	"time"

	"trace.invalid/trace/internal/testutil"
)

func TestAcquireIdleBarrierBlocksNewWorkWithoutDeadlockingReadsOrPauseAll(t *testing.T) {
	t.Parallel()
	mgr, _, _ := setupDownloadEnv(t, http.NotFoundHandler(), 1)
	pausedTask, err := mgr.enqueueSingleTask(Task{Kind: "video", TargetID: "BV1barrier001"})
	testutil.NoError(t, err)
	if _, err := mgr.Pause(pausedTask.TaskID); err != nil {
		t.Fatal(err)
	}

	release, err := mgr.AcquireIdleBarrier()
	if err != nil {
		t.Fatalf("AcquireIdleBarrier on idle manager: %v", err)
	}
	defer release()

	// Second barrier acquisition fails immediately.
	if _, err := mgr.AcquireIdleBarrier(); err == nil {
		t.Fatal("expected second AcquireIdleBarrier to fail while first is active")
	}

	// Enqueue, Resume, and RetryActionable are rejected while barrier is held.
	if _, err := mgr.enqueueSingleTask(Task{Kind: "video", TargetID: "BV1barrier002"}); err == nil {
		t.Fatal("expected enqueueSingleTask rejected during migration barrier")
	}
	if _, err := mgr.Resume(pausedTask.TaskID); err == nil {
		t.Fatal("expected Resume rejected during migration barrier")
	}
	if _, err := mgr.RetryActionable(map[string]bool{"bilibili": true}); err == nil {
		t.Fatal("expected RetryActionable rejected during migration barrier")
	}

	// Read queries and PauseAll must NOT deadlock while barrier is held.
	done := make(chan struct{})
	go func() {
		defer close(done)
		if _, err := mgr.ListNonTerminalTasks(); err != nil {
			t.Errorf("ListNonTerminalTasks during barrier: %v", err)
		}
		mgr.PauseAll("app_closed", "已暂停（应用关闭）")
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("ListNonTerminalTasks / PauseAll deadlocked while AcquireIdleBarrier was held")
	}

	// Releasing restores normal enqueue & resume.
	release()
	if _, err := mgr.Resume(pausedTask.TaskID); err != nil {
		t.Fatalf("Resume after releasing barrier: %v", err)
	}
}
