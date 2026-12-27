package download

import (
	"testing"

	"trace.invalid/trace/internal/settings"
)

func TestSharedSlotsPrioritizeWatchLaterAndReleaseCapacity(t *testing.T) {
	normal := &Manager{dlSettings: settings.DownloadSettings{MaxConcurrentTasks: 1}}
	priority := &Manager{dlSettings: settings.DownloadSettings{MaxConcurrentTasks: 2}}
	ShareSlots(normal, priority)
	later := Task{Site: "bilibili", ItemKey: "bilibili:video:BV1", TaskID: "wl"}
	regular := Task{Site: "bilibili", ItemKey: "bilibili:video:BV2", TaskID: "main"}
	if !priority.slots.acquire(priority, later) {
		t.Fatal("watch-later task did not acquire a free slot")
	}
	if normal.slots.acquire(normal, regular) {
		t.Fatal("standard queue exceeded shared concurrency")
	}
	priority.slots.release(later)
	if !normal.slots.acquire(normal, regular) {
		t.Fatal("released slot was not available to the standard queue")
	}
	if priority.slots.acquire(priority, regular) {
		t.Fatal("the same item was scheduled twice")
	}
	if priority.slots.acquire(priority, later) {
		t.Fatal("exceeded limit")
	}
	normal.slots.release(regular)
	if normal.slots.acquire(normal, regular) {
		t.Fatal("first wake stole priority slot")
	}
	for i := 0; i < 4; i++ {
		if !priority.slots.acquire(priority, later) {
			t.Fatal("lost priority")
		}
		priority.slots.release(later)
	}
	if priority.slots.acquire(priority, later) || !normal.slots.acquire(normal, regular) {
		t.Fatal("ordinary task starved")
	}
	normal.slots.release(regular)
}
