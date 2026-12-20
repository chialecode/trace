package service

import (
	"errors"
	"reflect"
	"slices"

	"trace.invalid/trace/internal/library"
)

func (b *Backend) KeepTextOnly(plan library.DeletePlan) error {
	if err := b.requireDesktop(); err != nil {
		return err
	}
	if err := b.requireAnyLogin(); err != nil {
		return err
	}
	if err := b.cacheMigrationBlockErr(); err != nil {
		return err
	}
	current, err := b.lib.PlanDelete(plan.TargetKey)
	if err != nil {
		return err
	}
	if !slices.Equal(current.ItemKeys, plan.ItemKeys) || !slices.Equal(current.RegisteredFiles, plan.RegisteredFiles) {
		return errors.New("条目已变化，请重新确认")
	}
	item, found, err := b.lib.GetItemMetaOnly(plan.TargetKey)
	if err != nil {
		return err
	}
	if !found || item.Kind == "live" || item.IsArchivedSnapshot() || item.IsSyntheticLocal() {
		return errors.New("此条目不支持仅保留文字")
	}
	tasks, err := b.dl.ListNonTerminalTasks()
	if err != nil {
		return err
	}
	for _, task := range tasks {
		if (isActiveDownloadStatus(task.Status) || task.Status == "paused") && slices.Contains(current.ItemKeys, canonicalTaskItemKey(task)) {
			return errors.New("请先结束该条目的下载任务")
		}
	}
	dirs := []string{item.ItemDir}
	for _, key := range current.ItemKeys[1:] {
		linked, ok, err := b.lib.GetItemMetaOnly(key)
		if err != nil {
			return err
		}
		if !ok {
			return errors.New("关联视频已变化，请重新确认")
		}
		dirs = append(dirs, linked.ItemDir)
	}
	if b.conflictStager != nil {
		b.conflictStager.CancelItemKeysAndWait(current.ItemKeys)
	}
	removed, err := b.commitTextOnly(current, item)
	if len(removed.ItemKeys) == 0 {
		return err
	}
	b.cleanupConflictStagesForDeletedItems(removed.ItemKeys, true)
	for _, dir := range dirs {
		b.removeAllConflictStageDirsInItemDir(dir)
	}
	_, cleanupErr := b.dl.RemoveNonActiveByItemKeys(removed.ItemKeys)
	b.events.PublishSite(EventLibraryChanged, item.Site, item.ItemKey)
	b.events.PublishSite(EventTaskUpdated, item.Site, item.ItemKey)
	return errors.Join(err, cleanupErr)
}

// Keep download-manager callbacks and conflict worker waits outside this lock.
func (b *Backend) commitTextOnly(plan library.DeletePlan, item library.ItemMetadata) (library.DeletePlan, error) {
	b.textModeMu.Lock()
	defer b.textModeMu.Unlock()
	fresh, ok, err := b.lib.GetItemMetaOnly(item.ItemKey)
	if err != nil {
		return library.DeletePlan{}, err
	}
	if !ok || !reflect.DeepEqual(fresh, item) {
		return library.DeletePlan{}, errors.New("条目已变化，请重新确认")
	}
	if err = b.subs.SaveTextItem(item, plan.ItemKeys); err != nil {
		return library.DeletePlan{}, err
	}
	removed, err := b.lib.DeleteAfterSnapshot(plan, item)
	if len(removed.ItemKeys) == 0 {
		err = errors.Join(err, b.subs.CompleteTextItem(item.ItemKey))
	}
	return removed, err
}

// An old completion event may arrive after the user has removed the media.
// Check the exact key and retire the text copy in the same critical section.
func (b *Backend) completeTextRecache(key string) {
	b.textModeMu.Lock()
	defer b.textModeMu.Unlock()
	meta, found, err := b.lib.GetItemMetaOnly(key)
	if err != nil || !found || meta.ItemKey != key || meta.Status != "complete" {
		return
	}
	if err := b.subs.CompleteTextItem(key); err != nil {
		b.logError("CompleteTextItem", err)
	}
}

func (b *Backend) RestoreAutoCache(key string) error {
	if err := b.requireDesktop(); err != nil {
		return err
	}
	if err := b.requireAnyLogin(); err != nil {
		return err
	}
	b.textModeMu.Lock()
	defer b.textModeMu.Unlock()
	return b.subs.RestoreTextItem(key)
}
