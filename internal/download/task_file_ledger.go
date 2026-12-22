package download

import (
	"os"
	"path"
	"path/filepath"
	"strings"

	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/storage"
)

// taskFileLedger centralizes Task.Files and ProgressOwner/ProgressPrefix
// ownership checks, progress mutations, stage-subtask synchronization, and
// temporary file pruning/cleanup. A nil task pointer is safe for all methods.
type taskFileLedger struct {
	task *Task
}

func (t *Task) fileLedger() taskFileLedger {
	return taskFileLedger{task: t}
}

type taskLedgerFile struct {
	rel  string // slash-normalized path relative to this task (ProgressPrefix stripped for owner rows)
	root string // effective directory (f.ItemDir if non-empty, else owning task's ItemDir)
	file TaskFileProgress
}

func effectiveTaskFileDir(defaultDir string, f TaskFileProgress) string {
	if d := strings.TrimSpace(f.ItemDir); d != "" {
		return d
	}
	return strings.TrimSpace(defaultDir)
}

func sameTaskDir(a, b string) bool {
	a = strings.TrimSpace(a)
	b = strings.TrimSpace(b)
	if a == "" || b == "" {
		return false
	}
	return strings.EqualFold(filepath.Clean(a), filepath.Clean(b))
}

func taskOwnerID(t *Task) string {
	if t == nil {
		return ""
	}
	if id := strings.TrimSpace(t.TaskID); id != "" {
		return id
	}
	if t.ProgressOwner != nil {
		return strings.TrimSpace(t.ProgressOwner.TaskID)
	}
	return ""
}

func taskFileIdentity(rel string) string {
	return strings.TrimSuffix(filepath.ToSlash(rel), ".part")
}

func taskFileOwned(file TaskFileProgress) bool {
	// Pre-ownership task records can prove a written file through a durable
	// length checkpoint or hash. A waiting filename alone grants no ownership.
	return file.Owned || file.SHA256 != "" || file.DownloadedBytes > 0 && file.TotalBytes >= file.DownloadedBytes
}

func taskRelativePath(task *Task, filePath string) string {
	if task != nil && task.ItemDir != "" {
		if rel, err := filepath.Rel(task.ItemDir, filePath); err == nil {
			return filepath.ToSlash(rel)
		}
	}
	return filepath.Base(filePath)
}

func isStageSubpath(rel string) bool {
	return strings.Contains(filepath.ToSlash(rel), library.SwapStageDirPrefix)
}

func cleanLogicalTaskFilePath(rel string) string {
	p := filepath.ToSlash(strings.TrimSpace(rel))
	for strings.HasSuffix(p, storage.TempSuffix) {
		p = strings.TrimSuffix(p, storage.TempSuffix)
	}
	return p
}

func isTempStagingPath(rel string) bool {
	if strings.HasPrefix(path.Base(filepath.ToSlash(rel)), storage.TempPrefix) {
		return true
	}
	for _, marker := range stagingMarkers {
		if strings.HasSuffix(rel, marker) || strings.HasSuffix(rel, marker+".part") {
			return true
		}
	}
	return false
}

func stagingBaseRel(rel string) string {
	if !isTempStagingPath(rel) {
		return ""
	}
	if trimmed := trimStagingSuffixes(rel); trimmed != "" && trimmed != rel {
		return trimmed
	}
	return ""
}

func sanitizeTaskFileError(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	cleaned := library.SanitizeMissingRecords([]library.MissingRecord{{Reason: trimmed}})
	if len(cleaned) == 0 {
		return ""
	}
	return strings.TrimSpace(cleaned[0].Reason)
}

// stripLinkedTaskProgressPrefix strips a child task's ProgressPrefix
// ("videos/<bvid>/") from a slash-normalized relative path when the file entry
// carries its own ItemDir. Genuine subdirectories (e.g. "images/01.jpg") and
// traversal segments (".", "..") are never stripped.
func stripLinkedTaskProgressPrefix(rel string) (prefix, stripped string) {
	if !strings.HasPrefix(rel, "videos/") {
		return "", rel
	}
	rest := strings.TrimPrefix(rel, "videos/")
	slash := strings.IndexByte(rest, '/')
	if slash <= 0 || slash+1 >= len(rest) {
		return "", rel
	}
	seg := rest[:slash]
	if seg == "." || seg == ".." {
		return "", rel
	}
	return rel[:len("videos/")+slash+1], rest[slash+1:]
}

func taskFileDiskRootAndRel(itemDir string, f TaskFileProgress) (root, rel, prefix string) {
	root = strings.TrimSpace(itemDir)
	rel = filepath.ToSlash(strings.TrimSpace(f.Path))
	if fDir := strings.TrimSpace(f.ItemDir); fDir != "" {
		root = fDir
		prefix, rel = stripLinkedTaskProgressPrefix(rel)
	}
	return root, rel, prefix
}

func taskExactFileExistsOnDisk(itemDir string, f TaskFileProgress) bool {
	root, rel, _ := taskFileDiskRootAndRel(itemDir, f)
	if root == "" || isSwapStageDir(root) {
		return false
	}
	if rel == "" || isStageSubpath(rel) {
		return false
	}
	full, err := library.ResolveItemPath(root, rel)
	if err != nil {
		return false
	}
	info, sErr := os.Lstat(full)
	return sErr == nil && !info.IsDir()
}

func taskFileExistsOnDisk(itemDir string, f TaskFileProgress) bool {
	root, rel, _ := taskFileDiskRootAndRel(itemDir, f)
	if root == "" || isSwapStageDir(root) {
		return false
	}
	if rel == "" || isStageSubpath(rel) {
		return false
	}
	candidates := []string{rel}
	if !strings.HasSuffix(rel, storage.TempSuffix+storage.TempSuffix) {
		candidates = append(candidates, rel+storage.TempSuffix)
	}
	if !isTempStagingPath(rel) && !strings.HasSuffix(rel, storage.TempSuffix) && taskFileOwned(f) {
		candidates = append(candidates,
			rel+stageSuffix,
			rel+stageSuffix+storage.TempSuffix,
			rel+origSuffix,
			rel+origSuffix+storage.TempSuffix,
		)
	}
	for _, cand := range candidates {
		full, err := library.ResolveItemPath(root, cand)
		if err != nil {
			continue
		}
		if info, sErr := os.Lstat(full); sErr == nil && !info.IsDir() {
			return true
		}
	}
	return false
}

// walkOwned visits every owned TaskFileProgress in t.Files and, when
// t.ProgressOwner is set, in t.ProgressOwner.Files whose path starts with
// t.ProgressPrefix (stripping that prefix before passing rel to fn).
//
// When requireDir is true, entries on t.Files must have a non-empty effective
// directory matching targetDir; when requireDir is false, entries on t.Files
// with an empty effective directory (both t.ItemDir and f.ItemDir empty) also
// match. Entries on t.ProgressOwner.Files always require a matching non-empty
// directory. Returning false from fn stops iteration immediately.
func (l taskFileLedger) walkOwned(targetDir string, requireDir bool, fn func(entry taskLedgerFile) bool) {
	if l.task == nil {
		return
	}
	t := l.task
	visitSlice := func(files []TaskFileProgress, defaultRoot, stripPrefix string, strictDir bool) bool {
		normPrefix := filepath.ToSlash(stripPrefix)
		for _, f := range files {
			if !taskFileOwned(f) {
				continue
			}
			fileRoot := effectiveTaskFileDir(defaultRoot, f)
			if strictDir {
				if fileRoot == "" || !sameTaskDir(fileRoot, targetDir) {
					continue
				}
			} else if fileRoot != "" && !sameTaskDir(fileRoot, targetDir) {
				continue
			}
			rel := filepath.ToSlash(strings.TrimSpace(f.Path))
			if normPrefix != "" {
				if !strings.HasPrefix(rel, normPrefix) {
					continue
				}
				rel = strings.TrimPrefix(rel, normPrefix)
			}
			if !fn(taskLedgerFile{rel: rel, root: fileRoot, file: f}) {
				return false
			}
		}
		return true
	}
	if !visitSlice(t.Files, t.ItemDir, "", requireDir) {
		return
	}
	if t.ProgressOwner != nil && t.ProgressOwner != t {
		visitSlice(t.ProgressOwner.Files, t.ProgressOwner.ItemDir, t.ProgressPrefix, true)
	}
}

func (l taskFileLedger) ownsRel(targetDir, rel string) bool {
	return l.ownsFileOrBase(targetDir, rel, "")
}

func (l taskFileLedger) ownsFileOrBase(targetDir, rel, baseRel string) bool {
	if l.task == nil || strings.TrimSpace(rel) == "" {
		return false
	}
	relID := taskFileIdentity(rel)
	baseID := ""
	if strings.TrimSpace(baseRel) != "" {
		baseID = taskFileIdentity(baseRel)
	}
	owned := false
	l.walkOwned(targetDir, false, func(entry taskLedgerFile) bool {
		id := taskFileIdentity(entry.rel)
		if id == relID || (baseID != "" && id == baseID) {
			owned = true
			return false
		}
		return true
	})
	return owned
}

func (l taskFileLedger) ownedMatchingRels(itemDir string, match func(cleanRel string) bool) []string {
	if l.task == nil || strings.TrimSpace(itemDir) == "" {
		return nil
	}
	var out []string
	var seen map[string]bool
	l.walkOwned(itemDir, true, func(entry taskLedgerFile) bool {
		rel := taskFileIdentity(entry.rel)
		if match != nil && !match(rel) {
			return true
		}
		if seen[rel] {
			return true
		}
		if seen == nil {
			seen = make(map[string]bool)
		}
		seen[rel] = true
		out = append(out, rel)
		return true
	})
	return out
}

func (l taskFileLedger) hasOwnedPrefix(prefix string) bool {
	if l.task == nil || prefix == "" {
		return false
	}
	for _, f := range l.task.Files {
		if !taskFileOwned(f) {
			continue
		}
		if strings.HasPrefix(filepath.ToSlash(f.Path), prefix) {
			return true
		}
	}
	return false
}

func (l taskFileLedger) ownsSiblingFile(root, rel, baseRel string) bool {
	if l.task == nil || strings.TrimSpace(root) == "" || strings.TrimSpace(rel) == "" {
		return false
	}
	relID := taskFileIdentity(rel)
	baseID := ""
	if strings.TrimSpace(baseRel) != "" {
		baseID = taskFileIdentity(baseRel)
	}
	matches := func(p string) bool {
		id := taskFileIdentity(p)
		return id == relID || (baseID != "" && id == baseID)
	}
	linkedPrefix := ""
	if base := filepath.Base(filepath.Clean(root)); base != "" && base != "." && base != string(filepath.Separator) {
		linkedPrefix = "videos/" + base + "/"
	}
	owned := false
	l.walkOwned(root, true, func(entry taskLedgerFile) bool {
		if matches(entry.rel) {
			owned = true
			return false
		}
		if entry.file.ItemDir != "" {
			if linkedPrefix != "" && strings.HasPrefix(entry.rel, linkedPrefix) && matches(strings.TrimPrefix(entry.rel, linkedPrefix)) {
				owned = true
				return false
			}
			if _, stripped := stripLinkedTaskProgressPrefix(entry.rel); stripped != entry.rel && matches(stripped) {
				owned = true
				return false
			}
		}
		return true
	})
	return owned
}

func siblingTaskOwnsFile(sibling Task, root, rel, baseRel string) bool {
	return sibling.fileLedger().ownsSiblingFile(root, rel, baseRel)
}

func (l taskFileLedger) findOwnedIndex(rel string) int {
	if l.task == nil {
		return -1
	}
	targetID := taskFileIdentity(rel)
	for i := range l.task.Files {
		if taskFileIdentity(l.task.Files[i].Path) == targetID && taskFileOwned(l.task.Files[i]) {
			return i
		}
	}
	return -1
}

func (l taskFileLedger) markOwned(rel string) {
	if l.task == nil {
		return
	}
	relID := taskFileIdentity(rel)
	found := false
	for i := range l.task.Files {
		if taskFileIdentity(l.task.Files[i].Path) == relID {
			l.task.Files[i].Owned = true
			found = true
		}
	}
	if !found {
		l.task.Files = append(l.task.Files, TaskFileProgress{Path: rel, Status: "waiting", Owned: true})
	}
}

func (l taskFileLedger) clearSpeedForRel(relPath string) {
	if l.task == nil {
		return
	}
	relID := taskFileIdentity(relPath)
	for i := range l.task.Files {
		fid := taskFileIdentity(l.task.Files[i].Path)
		if fid == relID || trimStagingSuffixes(l.task.Files[i].Path) == relID {
			l.task.Files[i].SpeedBps = 0
		}
	}
}

func (l taskFileLedger) syncStageProgressToOwner() {
	if l.task == nil || l.task.ProgressOwner == nil || !isSwapStageDir(l.task.ItemDir) {
		return
	}
	l.task.ProgressOwner.BytesDownloaded = l.task.BytesDownloaded
	l.task.ProgressOwner.TotalBytes = l.task.TotalBytes
	l.task.ProgressOwner.Progress = l.task.Progress
	l.task.ProgressOwner.SpeedBps = l.task.SpeedBps
	l.task.ProgressOwner.PhaseHint = l.task.PhaseHint
}

func resetMatchingTaskFiles(files []TaskFileProgress, targetID string) {
	for i := range files {
		if taskFileIdentity(files[i].Path) != targetID {
			continue
		}
		files[i].DownloadedBytes = 0
		files[i].TotalBytes = 0
		files[i].SpeedBps = 0
		if files[i].Status == "downloading" || files[i].Status == "verifying" {
			files[i].Status = "waiting"
		}
	}
}

func (l taskFileLedger) resetFile(relPath string) {
	if l.task == nil {
		return
	}
	t := l.task
	resetMatchingTaskFiles(t.Files, taskFileIdentity(relPath))
	if t.ProgressOwner != nil && t.ProgressOwner != t {
		resetMatchingTaskFiles(t.ProgressOwner.Files, taskFileIdentity(t.ProgressPrefix+relPath))
	}
	recalculateTaskProgress(t)
	l.syncStageProgressToOwner()
}

func (l taskFileLedger) setProgress(role, relPath, status string, downloaded, total, speed int64) {
	if l.task == nil {
		return
	}
	t := l.task
	inStage := isSwapStageDir(t.ItemDir)
	relID := taskFileIdentity(relPath)
	found := false
	for i := range t.Files {
		if t.Files[i].Path == relPath || (inStage && taskFileIdentity(t.Files[i].Path) == relID) {
			t.Files[i].Path = relPath
			t.Files[i].Role = role
			t.Files[i].Status = status
			t.Files[i].DownloadedBytes = downloaded
			if total > 0 {
				t.Files[i].TotalBytes = total
			} else if status == "failed" {
				t.Files[i].TotalBytes = 0
			}
			t.Files[i].SpeedBps = speed
			if status == "completed" || status == "downloading" || status == "verifying" {
				t.Files[i].Error = ""
			}
			found = true
			break
		}
	}
	if !found {
		t.Files = append(t.Files, TaskFileProgress{
			Role:            role,
			Path:            relPath,
			Status:          status,
			DownloadedBytes: downloaded,
			TotalBytes:      total,
			SpeedBps:        speed,
		})
	}
	if status == "completed" && (downloaded > 0 || total > 0) {
		recalculateTaskProgress(t)
		l.syncStageProgressToOwner()
	}
}

func (l taskFileLedger) setError(role, relPath, rawErr string) {
	if l.task == nil {
		return
	}
	t := l.task
	cleanErr := sanitizeTaskFileError(rawErr)
	inStage := isSwapStageDir(t.ItemDir)
	relID := taskFileIdentity(relPath)
	found := false
	for i := range t.Files {
		if t.Files[i].Path == relPath || (inStage && taskFileIdentity(t.Files[i].Path) == relID) {
			t.Files[i].Path = relPath
			if role != "" {
				t.Files[i].Role = role
			}
			t.Files[i].Status = "failed"
			t.Files[i].DownloadedBytes = 0
			t.Files[i].TotalBytes = 0
			t.Files[i].SpeedBps = 0
			t.Files[i].Error = cleanErr
			found = true
			break
		}
	}
	if !found {
		t.Files = append(t.Files, TaskFileProgress{
			Role:   role,
			Path:   relPath,
			Status: "failed",
			Error:  cleanErr,
		})
	}
	recalculateTaskProgress(t)
	l.syncStageProgressToOwner()
}

func (l taskFileLedger) removeTemp(tempRel string) {
	if l.task == nil {
		return
	}
	t := l.task
	targetID := taskFileIdentity(tempRel)
	filtered := t.Files[:0]
	for _, f := range t.Files {
		if taskFileIdentity(f.Path) != targetID {
			filtered = append(filtered, f)
		}
	}
	t.Files = filtered
	if t.ProgressOwner != nil && t.ProgressOwner != t {
		ownerTargetID := taskFileIdentity(t.ProgressPrefix + tempRel)
		ownerFiltered := t.ProgressOwner.Files[:0]
		for _, f := range t.ProgressOwner.Files {
			if taskFileIdentity(f.Path) == ownerTargetID {
				continue
			}
			if isSwapStageDir(f.ItemDir) || isStageSubpath(f.Path) {
				continue
			}
			ownerFiltered = append(ownerFiltered, f)
		}
		t.ProgressOwner.Files = ownerFiltered
	}
	recalculateTaskProgress(t)
	l.syncStageProgressToOwner()
}

// mergeIntoOwner merges this subtask's Files, progress totals, and Attempts
// into t.ProgressOwner (applying ProgressPrefix and stage-subtask filtering)
// and returns t.ProgressOwner, or nil when t has no distinct ProgressOwner.
func (l taskFileLedger) mergeIntoOwner() *Task {
	if l.task == nil || l.task.ProgressOwner == nil || l.task.ProgressOwner == l.task {
		return nil
	}
	t := l.task
	owner := t.ProgressOwner
	stagedSub := isSwapStageDir(t.ItemDir)
	if stagedSub {
		cleaned := owner.Files[:0]
		for _, f := range owner.Files {
			if !isSwapStageDir(f.ItemDir) && !isStageSubpath(f.Path) {
				cleaned = append(cleaned, f)
			}
		}
		owner.Files = cleaned
	}
	for _, file := range t.Files {
		if stagedSub {
			if isTempStagingPath(file.Path) || isStageSubpath(file.Path) {
				continue
			}
			if strings.HasSuffix(filepath.ToSlash(file.Path), storage.TempSuffix) && file.Status == "waiting" && file.DownloadedBytes == 0 && file.TotalBytes == 0 && strings.TrimSpace(file.Error) == "" {
				continue
			}
			file.Path = t.ProgressPrefix + cleanLogicalTaskFilePath(file.Path)
			file.ItemDir = ""
			file.Owned = false
		} else {
			file.Path = t.ProgressPrefix + file.Path
			file.ItemDir = t.ItemDir
		}
		file.Error = sanitizeTaskFileError(file.Error)
		found := false
		for i := range owner.Files {
			if owner.Files[i].Path == file.Path || (stagedSub && taskFileIdentity(owner.Files[i].Path) == taskFileIdentity(file.Path)) {
				owner.Files[i], found = file, true
				break
			}
		}
		if !found {
			owner.Files = append(owner.Files, file)
		}
	}
	if stagedSub || t.BytesDownloaded > 0 || t.TotalBytes > 0 {
		owner.BytesDownloaded = t.BytesDownloaded
		owner.TotalBytes = t.TotalBytes
		owner.Progress = t.Progress
	}
	owner.SpeedBps = t.SpeedBps
	owner.PhaseHint = t.PhaseHint
	owner.Attempts = t.Attempts
	return owner
}

// inheritRetryableFiles collects owned on-disk resumable file rows from
// superseded failed/partial prior tasks in the same directory onto l.task.
func (l taskFileLedger) inheritRetryableFiles(priorRows []Task) (map[string]bool, bool) {
	if l.task == nil {
		return nil, false
	}
	in := l.task
	keptIdentities := make(map[string]bool, len(in.Files))
	for _, f := range in.Files {
		keptIdentities[taskFileIdentity(f.Path)] = true
	}
	inheritedFiles := false
	for _, old := range priorRows {
		if old.ItemDir == "" || (in.ItemDir != "" && !sameTaskDir(old.ItemDir, in.ItemDir)) {
			continue
		}
		pruned, _ := pruneTaskFilesForRetry(old)
		for _, f := range pruned {
			if !taskFileOwned(f) || !taskFileExistsOnDisk(old.ItemDir, f) {
				continue
			}
			id := taskFileIdentity(f.Path)
			if keptIdentities[id] {
				continue
			}
			if in.ItemDir == "" {
				in.ItemDir = old.ItemDir
			}
			in.Files = append(in.Files, f)
			keptIdentities[id] = true
			inheritedFiles = true
		}
	}
	return keptIdentities, inheritedFiles
}

func (m *Manager) resetFileProgress(t *Task, relPath string) {
	t.fileLedger().resetFile(relPath)
}

func (m *Manager) setFileProgress(t *Task, role, relPath, status string, downloaded, total, speed int64) {
	t.fileLedger().setProgress(role, relPath, status, downloaded, total, speed)
}

func (m *Manager) setFileError(t *Task, role, relPath, rawErr string) {
	t.fileLedger().setError(role, relPath, rawErr)
}

func (m *Manager) removeTempTaskProgress(t *Task, tempRel string) {
	t.fileLedger().removeTemp(tempRel)
}

// adoptLegacyStaging renames the staging files an earlier build left for
// base (base+legacy and its ".part") to the current names, so a download
// that was in progress during an upgrade resumes. Only files this task
// registered are renamed; its progress record follows the new name.
func (m *Manager) adoptLegacyStaging(t *Task, itemDir, base, legacy, current string) {
	m.adoptLegacyName(t, itemDir, base+legacy, base+current)
}

// adoptLegacyName moves a file this task owns from the name an older
// version used (oldRel, and its .part) to newRel, so a download paused
// before the upgrade resumes instead of starting over.
func (m *Manager) adoptLegacyName(t *Task, itemDir, oldRel, newRel string) {
	if t == nil || itemDir == "" || oldRel == newRel {
		return
	}
	idx := t.fileLedger().findOwnedIndex(oldRel)
	if idx < 0 || !taskOwnsRel(t, itemDir, oldRel) {
		return
	}
	// Never transfer ownership if either destination already exists. Create
	// exclusive links before retiring the old names, so a racing writer wins
	// safely and a failed checkpoint can leave the original pair in place.
	type move struct{ from, to string }
	var moves []move
	for _, suffix := range []string{"", ".part"} {
		from, err1 := library.ResolveItemPath(itemDir, oldRel+suffix)
		to, err2 := library.ResolveItemPath(itemDir, newRel+suffix)
		if err1 != nil || err2 != nil {
			return
		}
		if _, err := os.Lstat(to); !os.IsNotExist(err) {
			return
		}
		info, err := os.Lstat(from)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil || !info.Mode().IsRegular() {
			return
		}
		moves = append(moves, move{from, to})
	}
	if len(moves) == 0 {
		return
	}
	for i, pair := range moves {
		if err := os.Link(pair.from, pair.to); err != nil {
			for _, linked := range moves[:i] {
				_ = os.Remove(linked.to)
			}
			return
		}
	}
	t.Files[idx].Path = newRel
	if err := m.saveRunningTaskProgress(*t); err != nil {
		t.Files[idx].Path = oldRel
		for _, linked := range moves {
			_ = os.Remove(linked.to)
		}
		return
	}
	for _, pair := range moves {
		_ = os.Remove(pair.from)
	}
}

func recalculateTaskProgress(t *Task) {
	if t == nil {
		return
	}
	var downloaded, total int64
	var activeDownloaded, activeTotal int64
	var completedFiles, activeFiles, unknownActiveFiles, failedFiles, waitingFiles int
	for _, f := range t.Files {
		if isSwapStageDir(f.ItemDir) || isStageSubpath(f.Path) {
			continue
		}
		if isTempStagingPath(f.Path) {
			if (f.Status == "downloading" || f.Status == "verifying") && (f.DownloadedBytes > 0 || f.TotalBytes > 0) {
				downloaded += f.DownloadedBytes
				ft := f.TotalBytes
				if ft < f.DownloadedBytes {
					ft = f.DownloadedBytes
				}
				total += ft
				activeDownloaded += f.DownloadedBytes
				activeTotal += ft
				activeFiles++
			}
			continue
		}
		if strings.HasSuffix(filepath.ToSlash(f.Path), storage.TempSuffix) && f.Status == "waiting" && f.DownloadedBytes == 0 && f.TotalBytes == 0 {
			continue
		}
		switch f.Status {
		case "completed":
			sz := f.DownloadedBytes
			if sz <= 0 {
				sz = f.TotalBytes
			}
			if sz > 0 {
				downloaded += sz
				total += sz
			}
			completedFiles++
		case "downloading", "verifying":
			if f.DownloadedBytes > 0 || f.TotalBytes > 0 {
				downloaded += f.DownloadedBytes
				ft := f.TotalBytes
				if ft < f.DownloadedBytes {
					ft = f.DownloadedBytes
				}
				total += ft
				activeDownloaded += f.DownloadedBytes
				activeTotal += ft
			} else {
				unknownActiveFiles++
			}
			activeFiles++
		case "failed":
			failedFiles++
		case "waiting":
			waitingFiles++
		}
	}
	t.BytesDownloaded = downloaded
	t.TotalBytes = total
	totalCounted := completedFiles + activeFiles + failedFiles + waitingFiles
	switch {
	case totalCounted == 0 && total == 0:
		t.Progress = 0
	case failedFiles > 0 && completedFiles == 0 && activeFiles == 0:
		t.Progress = 0
	case total > 0:
		p := float64(downloaded) / float64(total)
		if totalCounted > 0 && (failedFiles > 0 || waitingFiles > 0 || unknownActiveFiles > 0) {
			var fileFrac float64
			if activeFiles == 0 {
				fileFrac = float64(completedFiles) / float64(totalCounted)
			} else {
				activeFrac := 0.0
				if activeTotal > 0 {
					activeFrac = float64(activeDownloaded) / float64(activeTotal)
				}
				knownActive := activeFiles - unknownActiveFiles
				fileFrac = (float64(completedFiles) + float64(knownActive)*activeFrac) / float64(totalCounted)
			}
			if p > fileFrac {
				p = fileFrac
			}
		}
		if p > 0.99 && (activeFiles > 0 || failedFiles > 0 || waitingFiles > 0) {
			p = 0.99
		}
		if p < 0 {
			p = 0
		}
		if p > 1.0 {
			p = 1.0
		}
		t.Progress = p
	case completedFiles > 0 && totalCounted > 0:
		p := float64(completedFiles) / float64(totalCounted)
		if p > 0.99 && (activeFiles > 0 || failedFiles > 0 || waitingFiles > 0) {
			p = 0.99
		}
		t.Progress = p
	default:
		t.Progress = 0
	}
}

// syncStageSubtaskToOwner copies attempts and clean logical file progress/errors
// from a temporary .trace-stage-* subtask back onto owner without leaking dead
// stage directory paths or temporary .part entries.
func syncStageSubtaskToOwner(owner, stageSub *Task, runErr error) {
	if owner == nil || stageSub == nil {
		return
	}
	owner.Attempts = stageSub.Attempts

	// Drop any stale .trace-stage-* or temp staging entries previously accumulated on owner.
	cleanedOwner := make([]TaskFileProgress, 0, len(owner.Files))
	for _, f := range owner.Files {
		if isSwapStageDir(f.ItemDir) || isStageSubpath(f.Path) || isTempStagingPath(f.Path) {
			continue
		}
		if strings.HasSuffix(filepath.ToSlash(f.Path), storage.TempSuffix) && !taskFileExistsOnDisk(owner.ItemDir, f) {
			continue
		}
		cleanedOwner = append(cleanedOwner, f)
	}
	owner.Files = cleanedOwner

	fallbackErr := ""
	if runErr != nil {
		fallbackErr = sanitizeTaskFileError(runErr.Error())
	}

	for _, f := range stageSub.Files {
		if isTempStagingPath(f.Path) || isStageSubpath(f.Path) {
			continue
		}
		logicalPath := cleanLogicalTaskFilePath(f.Path)
		if logicalPath == "" {
			continue
		}
		if f.Status == "waiting" && f.DownloadedBytes == 0 && f.TotalBytes == 0 && strings.TrimSpace(f.Error) == "" {
			continue
		}
		cp := f
		cp.Path = logicalPath
		cp.ItemDir = ""
		cp.Owned = false
		cp.Error = sanitizeTaskFileError(cp.Error)
		if runErr != nil && (cp.Status == "downloading" || cp.Status == "verifying") {
			cp.Status = "failed"
			cp.DownloadedBytes = 0
			cp.TotalBytes = 0
			cp.SpeedBps = 0
			if cp.Error == "" {
				cp.Error = fallbackErr
			}
		}
		if cp.Status == "failed" {
			cp.DownloadedBytes = 0
			cp.TotalBytes = 0
			cp.SpeedBps = 0
		}
		merged := false
		for i := range owner.Files {
			if taskFileIdentity(owner.Files[i].Path) == taskFileIdentity(cp.Path) {
				owner.Files[i] = cp
				merged = true
				break
			}
		}
		if !merged {
			owner.Files = append(owner.Files, cp)
		}
	}
	owner.SpeedBps = 0
	owner.PhaseHint = ""
	recalculateTaskProgress(owner)
}

// pruneTaskFilesForRetry removes stale .trace-stage-*, orphaned .part/temp rows,
// and dead downloading/waiting ghost rows from t.Files when resuming or retrying a
// task, while preserving valid completed rows and owned resumable .part checkpoints
// that still exist on disk.
func pruneTaskFilesForRetry(t Task) ([]TaskFileProgress, bool) {
	if len(t.Files) == 0 {
		return nil, false
	}
	isFailedOrPartial := t.Status == "failed" || t.Status == "partial"
	out := make([]TaskFileProgress, 0, len(t.Files))
	changed := false
	for _, f := range t.Files {
		if isSwapStageDir(f.ItemDir) || isStageSubpath(f.Path) {
			changed = true
			continue
		}
		onDisk := taskFileExistsOnDisk(t.ItemDir, f)
		if isTempStagingPath(f.Path) {
			if (!isFailedOrPartial || f.Status != "failed") && onDisk && taskFileOwned(f) {
				if !f.Owned || f.Status != "waiting" || f.SpeedBps != 0 || f.Error != "" {
					f.Owned = true
					f.Status = "waiting"
					f.SpeedBps = 0
					f.Error = ""
					changed = true
				}
				out = append(out, f)
			} else {
				changed = true
			}
			continue
		}
		if strings.HasSuffix(filepath.ToSlash(f.Path), storage.TempSuffix) && !onDisk {
			changed = true
			continue
		}
		if (f.Status == "waiting" || f.Status == "downloading" || f.Status == "verifying") && (isFailedOrPartial || !onDisk) {
			if onDisk && taskFileOwned(f) {
				f.Owned = true
				f.Status = "waiting"
				f.SpeedBps = 0
				f.Error = ""
				changed = true
				out = append(out, f)
			} else {
				changed = true
			}
			continue
		}
		if f.Status == "failed" {
			if onDisk && taskFileOwned(f) {
				f.Owned = true
				f.Status = "waiting"
				f.SpeedBps = 0
				f.Error = ""
				if !taskExactFileExistsOnDisk(t.ItemDir, f) {
					f.DownloadedBytes = 0
					f.TotalBytes = 0
				}
				changed = true
				out = append(out, f)
				continue
			}
			if isFailedOrPartial && !onDisk {
				changed = true
				continue
			}
			if f.Error != "" {
				f.Error = ""
				changed = true
			}
		}
		out = append(out, f)
	}
	return out, changed
}

// sanitizeAndRecomputeTerminalTask removes dead staging rows from a terminal
// task (failed, partial, completed) while keeping any owned on-disk temp files
// needed by cleanTaskPartFiles/claimTaskFile, then recalculates task-level
// bytes and progress.
func sanitizeAndRecomputeTerminalTask(t *Task) {
	if t == nil {
		return
	}
	if len(t.Files) > 0 {
		filtered := make([]TaskFileProgress, 0, len(t.Files))
		for _, f := range t.Files {
			if isSwapStageDir(f.ItemDir) || isStageSubpath(f.Path) {
				continue
			}
			if isTempStagingPath(f.Path) {
				if !taskFileExistsOnDisk(t.ItemDir, f) {
					continue
				}
				if f.Status == "downloading" || f.Status == "verifying" {
					f.Status = "waiting"
					f.SpeedBps = 0
				}
			}
			if strings.HasSuffix(filepath.ToSlash(f.Path), storage.TempSuffix) && !taskFileExistsOnDisk(t.ItemDir, f) {
				continue
			}
			if (f.Status == "waiting" || f.Status == "downloading" || f.Status == "verifying") && !taskFileExistsOnDisk(t.ItemDir, f) {
				continue
			}
			if f.Error != "" {
				f.Error = sanitizeTaskFileError(f.Error)
			}
			filtered = append(filtered, f)
		}
		t.Files = filtered
	}
	t.SpeedBps = 0
	t.PhaseHint = ""
	recalculateTaskProgress(t)
}

func cleanTaskPartFiles(t Task) {
	cleanTaskPartFilesExcluding(t, nil)
}

func cleanPrunedTaskPartFiles(before Task, kept []TaskFileProgress) {
	if len(before.Files) == 0 {
		return
	}
	keptIdentities := make(map[string]bool, len(kept))
	for _, f := range kept {
		keptIdentities[taskFileIdentity(f.Path)] = true
	}
	cleanTaskPartFilesExcluding(before, keptIdentities)
}

func cleanTaskPartFilesExcluding(t Task, excludeIdentities map[string]bool) {
	if len(t.Files) == 0 {
		return
	}
	for _, file := range t.Files {
		if len(excludeIdentities) > 0 && excludeIdentities[taskFileIdentity(file.Path)] {
			continue
		}
		root, rel, prefix := taskFileDiskRootAndRel(t.ItemDir, file)
		if root == "" || isSwapStageDir(root) || rel == "" || isStageSubpath(rel) {
			continue
		}
		rel = taskFileIdentity(rel)
		isTemp := isTempStagingPath(rel)
		// Always clean owned temporary staging files (e.g. .trace-*.m4s or *.stage.part)
		// even if they reached "completed" before the task was canceled or failed.
		if !taskFileOwned(file) || file.Status == "skipped" || (file.Status == "completed" && !isTemp) {
			continue
		}
		candidates := []string{
			rel + ".part",
			rel + ".part.part",
			rel + ".raw",
			rel + ".raw.part",
			rel + stageSuffix,
			rel + stageSuffix + ".part",
			rel + origSuffix,
			rel + origSuffix + ".part",
		}
		if isTemp {
			candidates = append(candidates, rel)
		}
		for _, pending := range candidates {
			pendingKey := pending
			if prefix != "" {
				pendingKey = prefix + pending
			}
			if len(excludeIdentities) > 0 && (excludeIdentities[taskFileIdentity(pendingKey)] || excludeIdentities[taskFileIdentity(taskFileIdentity(pendingKey))]) {
				continue
			}
			partPath, err := library.ResolveItemPath(root, pending)
			if err == nil {
				_ = os.Remove(partPath)
			}
		}
	}
}
