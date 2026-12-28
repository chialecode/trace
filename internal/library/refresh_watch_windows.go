package library

import (
	"encoding/binary"
	"path/filepath"
	"runtime"
	"strings"
	"unicode/utf16"

	"golang.org/x/sys/windows"
)

// Keep a single overlapped read outstanding per local root. Windows buffers
// subsequent notifications on the handle until the next read. No polling or
// background goroutine is needed between refreshes.
type directoryWatch struct {
	handle  windows.Handle
	op      windows.Overlapped
	buffer  [64 * 1024]byte
	pin     runtime.Pinner
	pending bool
}

func watchRoot(root string) rootChanges {
	volume := filepath.VolumeName(root)
	if len(volume) != 2 || !filepath.IsAbs(root) {
		return nil
	}
	drive, err := windows.UTF16PtrFromString(volume + "\\")
	if err != nil || windows.GetDriveType(drive) != windows.DRIVE_FIXED {
		return nil
	}
	path, err := windows.UTF16PtrFromString(root)
	if err != nil {
		return nil
	}
	const share = windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE
	const flags = windows.FILE_FLAG_BACKUP_SEMANTICS | windows.FILE_FLAG_OPEN_REPARSE_POINT | windows.FILE_FLAG_OVERLAPPED
	h, err := windows.CreateFile(path, windows.FILE_LIST_DIRECTORY, share, nil, windows.OPEN_EXISTING, flags, 0)
	if err != nil {
		return nil
	}
	event, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		windows.CloseHandle(h)
		return nil
	}
	w := &directoryWatch{handle: h}
	w.op.HEvent = event
	w.pin.Pin(w)
	if !w.start() {
		w.close()
		return nil
	}
	return w
}

func (w *directoryWatch) start() bool {
	const mask = windows.FILE_NOTIFY_CHANGE_FILE_NAME | windows.FILE_NOTIFY_CHANGE_DIR_NAME |
		windows.FILE_NOTIFY_CHANGE_ATTRIBUTES | windows.FILE_NOTIFY_CHANGE_SIZE | windows.FILE_NOTIFY_CHANGE_LAST_WRITE |
		windows.FILE_NOTIFY_CHANGE_CREATION | windows.FILE_NOTIFY_CHANGE_SECURITY
	w.op = windows.Overlapped{HEvent: w.op.HEvent}
	err := windows.ReadDirectoryChanges(w.handle, &w.buffer[0], uint32(len(w.buffer)), true, mask, nil, &w.op, 0)
	w.pending = err == nil || err == windows.ERROR_IO_PENDING
	return w.pending
}

func (w *directoryWatch) close() {
	if w.pending {
		_ = windows.CancelIoEx(w.handle, &w.op)
		var n uint32
		_ = windows.GetOverlappedResult(w.handle, &w.op, &n, true)
	}
	w.pin.Unpin()
	windows.CloseHandle(w.op.HEvent)
	windows.CloseHandle(w.handle)
}

func (w *directoryWatch) changedPaths() ([]string, bool) {
	var paths []string
	// Continuous churn or notification overflow means we need a new baseline.
	for range 4 {
		var n uint32
		err := windows.GetOverlappedResult(w.handle, &w.op, &n, false)
		if err == windows.ERROR_IO_INCOMPLETE {
			return paths, true
		}
		w.pending = false
		if err != nil || n == 0 || n > uint32(len(w.buffer)) {
			return nil, false
		}
		changes, ok := decodeChanges(w.buffer[:n])
		if !ok || !w.start() {
			return nil, false
		}
		paths = append(paths, changes...)
	}
	return nil, false
}

// FILE_NOTIFY_INFORMATION is a chain of variable-size UTF-16 records. A
// short-name alias cannot reliably identify an entry from a long-name listing.
func decodeChanges(data []byte) ([]string, bool) {
	var paths []string
	for len(data) >= 12 {
		next := int(binary.LittleEndian.Uint32(data))
		n := int(binary.LittleEndian.Uint32(data[8:]))
		if n <= 0 || n%2 != 0 || n > len(data)-12 {
			return nil, false
		}
		chars := make([]uint16, n/2)
		for i := range chars {
			chars[i] = binary.LittleEndian.Uint16(data[12+i*2:])
		}
		path := string(utf16.Decode(chars))
		if !filepath.IsLocal(path) || filepath.Clean(path) != path || strings.ContainsAny(path, "~\x00\ufffd:") {
			return nil, false
		}
		paths = append(paths, path)
		if next == 0 {
			return paths, true
		}
		if next < 12+n || next > len(data) {
			return nil, false
		}
		data = data[next:]
	}
	return nil, false
}
