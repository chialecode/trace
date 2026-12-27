package library

import (
	"fmt"
	"slices"
	"strings"
)

// SaveLiveItem persists a live recording item without re-hashing finalized
// segments whose SHA-256 was already computed during conversion; it still
// validates symlink/junction safety, regular-file mode, and exact byte sizes.
func (s *Store) SaveLiveItem(itemDir string, meta ItemMetadata) (ItemMetadata, error) {
	if meta.Kind != "live" {
		return ItemMetadata{}, fmt.Errorf("library: 无效的直播条目")
	}
	return s.saveItem(itemDir, meta, false)
}

// SaveRecordingCheckpoint writes the fsynced fragment boundary to both disk
// item.json and the SQLite index. Finished media has already been hashed during
// finalization; only size/path checks are needed here, avoiding a reread of
// every prior recording segment once per fragment.
func (s *Store) SaveRecordingCheckpoint(itemDir string, meta ItemMetadata) (ItemMetadata, error) {
	if meta.Kind != "live" || meta.Status != "recording" || meta.Live == nil {
		return ItemMetadata{}, fmt.Errorf("library: 无效的录制断点")
	}
	return s.saveItem(itemDir, meta, false)
}

// SaveRecordingCheckpointIndexOnly persists the fsynced fragment boundary
// directly into the local SQLite index (library.db on local SSD) without
// reading item.json, running verifyItemFiles Lstats, or executing synchronous
// WriteJSONAtomic/f.Sync() on the target media drive, and without waiting on
// the per-itemDir lock held by an in-flight SaveLiveItem on a slow HDD/USB
// volume.
//
// If the item is not yet present in the SQLite index, it falls back to
// SaveRecordingCheckpoint. If the indexed item has already left "recording"
// status or moved directories, it returns cleanly as a no-op so stale
// checkpoints never resurrect finalized items.
func (s *Store) SaveRecordingCheckpointIndexOnly(itemDir string, meta ItemMetadata) (ItemMetadata, error) {
	if meta.Kind != "live" || meta.Status != "recording" || meta.Live == nil {
		return ItemMetadata{}, fmt.Errorf("library: 无效的录制断点")
	}
	baseMeta := normalizeItemMetadataForSave(itemDir, meta)

	s.mu.Lock()
	cur, ok, err := s.getItemLocked(baseMeta.ItemKey)
	if err != nil {
		s.mu.Unlock()
		return ItemMetadata{}, err
	}
	if !ok {
		s.mu.Unlock()
		return s.SaveRecordingCheckpoint(itemDir, meta)
	}
	if cur.Status != "recording" || pathKey(cur.ItemDir) != pathKey(baseMeta.ItemDir) {
		s.mu.Unlock()
		return cur, nil
	}

	updated := cur
	var liveCopy LiveRecordingInfo
	if cur.Live != nil {
		liveCopy = *cur.Live
		liveCopy.Segments = slices.Clone(cur.Live.Segments)
	} else {
		liveCopy = *baseMeta.Live
		liveCopy.Segments = slices.Clone(baseMeta.Live.Segments)
	}
	liveCopy.PendingFile = baseMeta.Live.PendingFile
	liveCopy.PendingBytes = baseMeta.Live.PendingBytes
	liveCopy.PendingDuration = baseMeta.Live.PendingDuration
	liveCopy.LastSequence = baseMeta.Live.LastSequence
	liveCopy.HasSequence = baseMeta.Live.HasSequence
	liveCopy.LastSequenceAt = baseMeta.Live.LastSequenceAt
	if baseMeta.Live.Codec != "" {
		liveCopy.Codec = baseMeta.Live.Codec
	}
	liveCopy.Incidents = slices.Clone(baseMeta.Live.Incidents)
	updated.Live = &liveCopy

	if err := s.upsertItemRowLocked(updated); err != nil {
		s.mu.Unlock()
		return ItemMetadata{}, err
	}
	// Intentionally bump mutationSeq without catalogSeq: index-only live
	// checkpoints only refresh pending segment progress on an existing live
	// item and never change site/kind/author/via/archivedOf/pub_ts/total_bytes,
	// so memoized catalog aggregates (Statistics, CountCachedWorks) stay warm.
	s.mutationSeq++
	callbacks := slices.Clone(s.onSaved)
	s.mu.Unlock()

	for _, fn := range callbacks {
		fn(updated)
	}
	return updated, nil
}

func livePendingPartNumber(name string) (int, bool) {
	var n int
	if count, _ := fmt.Sscanf(strings.TrimSpace(name), "part-%d.mp4.part", &n); count == 1 && n > 0 {
		return n, true
	}
	return 0, false
}

// preserveNewerLiveCheckpoint keeps an active live recording's newer SQLite
// index-only checkpoint intact when a slower concurrent SaveLiveItem or
// RefreshIndex upserts an older on-disk manifest snapshot for the same item.
// It clones dst.Live before mutating so caller structs are never aliased.
func preserveNewerLiveCheckpoint(dst *ItemMetadata, cur ItemMetadata) bool {
	if dst == nil || dst.Kind != "live" || dst.Status != "recording" || dst.Live == nil {
		return false
	}
	if cur.Kind != "live" || cur.Status != "recording" || cur.Live == nil {
		return false
	}
	if dst.ItemDir != "" && cur.ItemDir != "" && pathKey(dst.ItemDir) != pathKey(cur.ItemDir) {
		return false
	}
	curFile := strings.TrimSpace(cur.Live.PendingFile)
	if curFile == "" || !slices.Contains(dst.PendingParts, curFile) {
		return false
	}
	dstFile := strings.TrimSpace(dst.Live.PendingFile)
	takeCur := false
	switch {
	case dstFile == "":
		takeCur = true
	case dstFile == curFile:
		takeCur = cur.Live.PendingBytes > dst.Live.PendingBytes
	case !slices.Contains(dst.PendingParts, dstFile):
		takeCur = true
	default:
		curNum, curOK := livePendingPartNumber(curFile)
		dstNum, dstOK := livePendingPartNumber(dstFile)
		if curOK && dstOK && curNum > dstNum {
			takeCur = true
		}
	}
	if !takeCur {
		return false
	}

	liveCopy := *dst.Live
	liveCopy.Segments = slices.Clone(dst.Live.Segments)
	liveCopy.Incidents = slices.Clone(dst.Live.Incidents)
	liveCopy.PendingFile = cur.Live.PendingFile
	liveCopy.PendingBytes = cur.Live.PendingBytes
	liveCopy.PendingDuration = cur.Live.PendingDuration
	liveCopy.HasSequence = cur.Live.HasSequence
	liveCopy.LastSequence = cur.Live.LastSequence
	liveCopy.LastSequenceAt = cur.Live.LastSequenceAt
	if liveCopy.Codec == "" && cur.Live.Codec != "" {
		liveCopy.Codec = cur.Live.Codec
	}
	dst.Live = &liveCopy
	return true
}

// ClearRecordingIncidents changes only incident history, keeping the latest
// registered files, checkpoint and status, including orphaned recordings.
func (s *Store) ClearRecordingIncidents(key, dir string) error {
	_, _, err := s.mutateItemManifest(key, manifestMutateOptions{RequireIndexed: true, LoadDiskManifest: true}, func(_ int, state manifestMutateState) (ItemMetadata, manifestCommitAction, error) {
		meta := state.Store.Indexed
		if meta.Kind != "live" || meta.Live == nil || pathKey(meta.ItemDir) != pathKey(dir) {
			return ItemMetadata{}, manifestCommitSkip, fmt.Errorf("录像条目已变更")
		}
		if !state.HasDisk || state.Disk.ItemKey != key || state.Disk.Live == nil {
			return ItemMetadata{}, manifestCommitSkip, fmt.Errorf("录像清单不可用")
		}
		if len(meta.Live.Incidents) == 0 && len(state.Disk.Live.Incidents) == 0 {
			return ItemMetadata{}, manifestCommitSkip, nil
		}
		meta = state.Disk
		preserveNewerLiveCheckpoint(&meta, state.Store.Indexed)
		meta.Live.Incidents = nil
		return meta, manifestCommitDiskAndIndex, nil
	})
	return err
}
