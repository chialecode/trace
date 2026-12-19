package ui

import (
	"strings"
	"time"

	"trace.invalid/trace/internal/download"
	"trace.invalid/trace/internal/service"
	"github.com/egoist/mygo/ui"
)

const (
	WatchLaterViewTime    = "time"
	WatchLaterViewAuthors = "authors"
)

// WatchLaterOrphanDeleteState holds state for the rescued-orphan delete protection modal.
type WatchLaterOrphanDeleteState struct {
	Open    bool
	Items   []service.WatchLaterItemDTO
	AllKeys []string
	Error   string
}

// WatchLaterCleanModalState holds state for the batch cleanup preview & confirm modal.
type WatchLaterCleanModalState struct {
	Open           bool
	Mode           string // service.WatchLaterCleanModeRemovedFromAccount
	Site           string
	IncludeOrphans bool
	Loading        bool
	Preview        service.WatchLaterCleanBatchResult
	HasPreview     bool
	Error          string
}

// WatchLaterAddLinkModalState holds state for manually adding a link to Watch Later.
type WatchLaterAddLinkModalState struct {
	Open      bool
	Input     string
	Composing bool
	Error     string
}

// WatchLaterNoteModalState holds state for editing a Watch-Later item's short note.
type WatchLaterNoteModalState struct {
	Open      bool
	ItemKey   string
	Title     string
	Input     string
	Composing bool
	Error     string
}

// WatchLaterAuthorCleanState holds state for confirming cleanup of all items by an author.
type WatchLaterAuthorCleanState struct {
	Open           bool
	Author         service.WatchLaterAuthorDTO
	IncludeOrphans bool
	Error          string
}

// WatchLaterReaderModalState holds state for viewing a cached text-only Watch-Later item offline.
type WatchLaterReaderModalState struct {
	Open bool
	Item service.WatchLaterItemDTO
}

// WatchLaterUIState holds UI state for the Watch Later ("稍后再看") route and modals.
type WatchLaterUIState struct {
	ViewMode         string // WatchLaterViewTime | WatchLaterViewAuthors
	Group            string // service.WatchLaterGroupTodo, Rescued, Removed, Caching, All
	SiteFilter       string // "all" | "bilibili" | "douyin" | "weibo" | "x"
	MediaKind        string // "" | "video" | "image" | "text"
	DurationBucket   string // "" | "short" | "medium" | "long"
	AuthorFilter     string
	AuthorFilterSite string
	AuthorFilterName string
	Sort             string // "bookmarked_desc" | "size_desc" | "duration_desc" | "duration_asc"
	SearchInput      string
	CommittedQuery   string
	SearchComposing  bool

	Items                 []service.WatchLaterItemDTO
	Total                 int
	HasMore               bool
	Loading               bool
	LoadError             string
	Authors               []service.WatchLaterAuthorDTO
	AuthorPreviews        map[string][]service.WatchLaterItemDTO
	ExpandedAuthor        string
	Stats                 service.WatchLaterStatsDTO
	SyncStates            []service.WatchLaterSyncSiteState
	VerifyStatus          service.WatchLaterVerifyStatusDTO
	VerifyDismissedTaskID string

	SelectedKey           string
	ItemMenuKey           string
	HeaderMenuOpen        bool
	ListState             *ui.ListState
	AuthorsListState      *ui.ListState
	PanelAuthorsListState *ui.ListState
	ProgressListState     *ui.ListState

	// Dedicated Watch-Later caching progress view ("缓存中 / 失败") state.
	TasksSnapshot     service.WatchLaterTasksSnapshot
	TasksLoading      bool
	TasksLoadError    string
	ExpandedTaskID    string
	TaskDetailID      string
	TaskDetail        *download.Task
	TaskDetailLoading bool
	TaskDetailError   string

	// Settings › 稍后再看 custom directory input.
	DirInput     string
	DirComposing bool
	DirError     string

	// Modals
	OrphanDelete WatchLaterOrphanDeleteState
	CleanModal   WatchLaterCleanModalState
	AddLinkModal WatchLaterAddLinkModalState
	NoteModal    WatchLaterNoteModalState
	AuthorClean  WatchLaterAuthorCleanState
	ReaderModal  WatchLaterReaderModalState

	// ForceContinueConfirmOpen shows the "全部继续缓存" confirmation dialog.
	ForceContinueConfirmOpen bool

	LastSyncNote string
	LastSyncAt   time.Time
}

func defaultWatchLaterUIState(dir string) WatchLaterUIState {
	return WatchLaterUIState{
		ViewMode:          WatchLaterViewTime,
		Group:             service.WatchLaterGroupTodo,
		SiteFilter:        "all",
		Sort:              "bookmarked_desc",
		DirInput:          strings.TrimSpace(dir),
		ListState:         &ui.ListState{},
		AuthorsListState:  &ui.ListState{},
		ProgressListState: &ui.ListState{},
	}
}

func (s *WatchLaterUIState) ensureListState() *ui.ListState {
	if s.ListState == nil {
		s.ListState = &ui.ListState{}
	}
	return s.ListState
}

func (s *WatchLaterUIState) ensureAuthorsListState() *ui.ListState {
	if s.AuthorsListState == nil {
		s.AuthorsListState = &ui.ListState{}
	}
	return s.AuthorsListState
}

func (s *WatchLaterUIState) ensureProgressListState() *ui.ListState {
	if s.ProgressListState == nil {
		s.ProgressListState = &ui.ListState{}
	}
	return s.ProgressListState
}

func normalizeWatchLaterViewMode(v string) string {
	if strings.EqualFold(strings.TrimSpace(v), WatchLaterViewAuthors) {
		return WatchLaterViewAuthors
	}
	return WatchLaterViewTime
}

func normalizeWatchLaterGroup(v string) string {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case service.WatchLaterGroupAll,
		service.WatchLaterGroupTodo,
		service.WatchLaterGroupRescued,
		service.WatchLaterGroupRemoved,
		service.WatchLaterGroupCaching:
		return strings.ToLower(strings.TrimSpace(v))
	default:
		return service.WatchLaterGroupTodo
	}
}

func normalizeWatchLaterSort(v string) string {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "bookmarked_desc", "size_desc", "duration_desc", "duration_asc":
		return strings.ToLower(strings.TrimSpace(v))
	default:
		return "bookmarked_desc"
	}
}

func watchLaterAuthorCacheKey(siteID, authorUID string) string {
	return normalizeSiteIDUI(siteID) + ":" + strings.TrimSpace(authorUID)
}

func (s *WatchLaterUIState) hasOpenModal() bool {
	return s.OrphanDelete.Open ||
		s.CleanModal.Open ||
		s.AddLinkModal.Open ||
		s.NoteModal.Open ||
		s.AuthorClean.Open ||
		s.ReaderModal.Open ||
		s.ForceContinueConfirmOpen
}

func (s *WatchLaterUIState) closeAllModals() {
	s.OrphanDelete.Open = false
	s.OrphanDelete.Error = ""
	s.CleanModal.Open = false
	s.CleanModal.Error = ""
	s.AddLinkModal.Open = false
	s.AddLinkModal.Error = ""
	s.AddLinkModal.Composing = false
	s.NoteModal.Open = false
	s.NoteModal.Error = ""
	s.NoteModal.Composing = false
	s.AuthorClean.Open = false
	s.AuthorClean.Error = ""
	s.ReaderModal.Open = false
	s.ForceContinueConfirmOpen = false
}

func (s *WatchLaterUIState) closeMenus() {
	s.HeaderMenuOpen = false
	s.ItemMenuKey = ""
}

func (s *WatchLaterUIState) showAuthorPanel() bool {
	return normalizeWatchLaterViewMode(s.ViewMode) == WatchLaterViewAuthors || s.AuthorFilter != ""
}
