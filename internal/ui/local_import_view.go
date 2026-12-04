package ui

import (
	"fmt"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/chialecode/trace/internal/service"
	"github.com/chialecode/trace/internal/site"
	"github.com/egoist/mygo/ui"
)

// LocalImportUIState holds modal state for 媒体库 › ⋯ → 导入本地视频….
type LocalImportUIState struct {
	Open               bool
	Path               string
	LastScannedPath    string
	JobID              string
	Plan               *service.LocalBilibiliScanPlan
	Selected           map[string]bool
	Filter             string // "" | "ready" | "pending_auto" | "possible_dup" | "silent_m4s" | "already_cached" | "empty_dir" | "error"
	SubFilter          string // "" | "sub:<id>" | "unsubscribed"
	AuthorsExpanded    bool
	AuthorUIDOverrides map[string]string // exact folderAuthor -> numeric Bilibili UID
	EditingAuthor      string            // folderAuthor currently editing UID binding
	EditingUIDInput    string            // numeric UID input buffer
	EditingSubChoice   string            // selected subscribed Bilibili account dropdown label
	EditingErr         string            // inline validation error for UID binding
	Err                string
	Summary            *service.LocalBilibiliImportSummary
}

func cloneLocalImportOverrides(src map[string]string) map[string]string {
	if len(src) == 0 {
		return nil
	}
	out := make(map[string]string, len(src))
	for k, v := range src {
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if k != "" && v != "" {
			out[k] = v
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func (a *App) resetLocalImportOverrideEditor() {
	a.LocalImport.EditingAuthor = ""
	a.LocalImport.EditingUIDInput = ""
	a.LocalImport.EditingSubChoice = ""
	a.LocalImport.EditingErr = ""
}

type localImportSubAccountOpt struct {
	UID     string
	AccName string
	SubName string
	Label   string
}

func (a *App) subscribedBilibiliAccountsForLocalImport() []localImportSubAccountOpt {
	if len(a.Subscriptions) == 0 && a.backend != nil {
		if subs, err := a.backend.ListSubscriptions(); err == nil {
			a.Subscriptions = subs
		}
	}
	seen := make(map[string]bool)
	var out []localImportSubAccountOpt
	for _, sub := range a.Subscriptions {
		subName := strings.TrimSpace(sub.Name)
		for _, acc := range sub.Accounts {
			if !strings.EqualFold(strings.TrimSpace(acc.Site), string(site.Bilibili)) {
				continue
			}
			uid := strings.TrimSpace(acc.UID)
			if mid, err := strconv.ParseInt(uid, 10, 64); err != nil || mid <= 0 {
				continue
			}
			if seen[uid] {
				continue
			}
			seen[uid] = true
			accName := firstNonEmptyStrUI(strings.TrimSpace(acc.Name), subName, "UID "+uid)
			label := fmt.Sprintf("%s (UID %s)", accName, uid)
			if subName != "" && subName != accName {
				label = fmt.Sprintf("%s · 订阅：%s (UID %s)", accName, subName, uid)
			}
			out = append(out, localImportSubAccountOpt{
				UID:     uid,
				AccName: accName,
				SubName: subName,
				Label:   label,
			})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].AccName != out[j].AccName {
			return out[i].AccName < out[j].AccName
		}
		return out[i].UID < out[j].UID
	})
	return out
}

func (a *App) openLocalImportAuthorBindEditor(au service.LocalBilibiliAuthorSummary) {
	st := &a.LocalImport
	folder := strings.TrimSpace(au.FolderName)
	if folder == "" {
		return
	}
	if st.EditingAuthor == folder {
		a.resetLocalImportOverrideEditor()
		return
	}
	st.EditingAuthor = folder
	st.EditingErr = ""
	if ov := strings.TrimSpace(st.AuthorUIDOverrides[folder]); ov != "" {
		st.EditingUIDInput = ov
	} else if au.ResolvedMid > 0 {
		st.EditingUIDInput = strconv.FormatInt(au.ResolvedMid, 10)
	} else {
		st.EditingUIDInput = ""
	}
	st.EditingSubChoice = "选择已订阅 B 站账号…"
	if st.EditingUIDInput != "" {
		for _, opt := range a.subscribedBilibiliAccountsForLocalImport() {
			if opt.UID == st.EditingUIDInput {
				st.EditingSubChoice = opt.Label
				break
			}
		}
	}
}

func (a *App) commitLocalImportAuthorOverride(folderName, rawUID string) {
	st := &a.LocalImport
	folder := strings.TrimSpace(folderName)
	if folder == "" {
		return
	}
	normUID, err := site.NormalizeUID(site.Bilibili, strings.TrimSpace(rawUID))
	if err != nil {
		st.EditingErr = "请输入有效的正整数 B 站 UID"
		return
	}
	if mid, pErr := strconv.ParseInt(normUID, 10, 64); pErr != nil || mid <= 0 {
		st.EditingErr = "请输入有效的正整数 B 站 UID"
		return
	}
	nextOverrides := cloneLocalImportOverrides(st.AuthorUIDOverrides)
	if nextOverrides == nil {
		nextOverrides = make(map[string]string)
	}
	nextOverrides[folder] = normUID
	st.EditingErr = ""
	if a.applyLocalImportAuthorOverrides(nextOverrides) {
		st.AuthorUIDOverrides = nextOverrides
		a.resetLocalImportOverrideEditor()
	}
}

func (a *App) clearLocalImportAuthorOverride(folderName string) {
	st := &a.LocalImport
	folder := strings.TrimSpace(folderName)
	if folder == "" {
		return
	}
	nextOverrides := cloneLocalImportOverrides(st.AuthorUIDOverrides)
	delete(nextOverrides, folder)
	st.EditingErr = ""
	if a.applyLocalImportAuthorOverrides(nextOverrides) {
		if len(nextOverrides) == 0 {
			st.AuthorUIDOverrides = nil
		} else {
			st.AuthorUIDOverrides = nextOverrides
		}
		a.resetLocalImportOverrideEditor()
	}
}

func (a *App) applyLocalImportAuthorOverrides(overrides map[string]string) bool {
	st := &a.LocalImport
	if st.JobID == "" || st.Plan == nil {
		return true
	}
	prevByID := make(map[string]service.LocalBilibiliCandidate, len(st.Plan.Candidates))
	for _, c := range st.Plan.Candidates {
		prevByID[c.ID] = c
	}
	prevSel := make(map[string]bool, len(st.Selected))
	for k, v := range st.Selected {
		prevSel[k] = v
	}

	updated, err := a.backend.UpdateLocalBilibiliScanOverrides(st.JobID, cloneLocalImportOverrides(overrides))
	if err != nil {
		st.EditingErr = userErrorText(err)
		return false
	}

	st.Plan = &updated
	nextSel := make(map[string]bool, updated.ReadyCount)
	for _, c := range updated.Candidates {
		if !c.IsImportable() {
			continue
		}
		prev, hadPrev := prevByID[c.ID]
		becamePending := c.Status == service.LocalImportStatusPendingAutoCache && (!hadPrev || prev.Status != service.LocalImportStatusPendingAutoCache)
		becameDup := c.PossibleDuplicate && (!hadPrev || !prev.PossibleDuplicate)
		becameCleanReady := c.Status == service.LocalImportStatusReady && !c.PossibleDuplicate && hadPrev && (prev.Status != service.LocalImportStatusReady || prev.PossibleDuplicate)
		switch {
		case becamePending || becameDup:
			// Default unchecked when newly flagged pending auto-cache or possible duplicate.
		case becameCleanReady:
			nextSel[c.ID] = true
		case hadPrev:
			if prevSel[c.ID] {
				nextSel[c.ID] = true
			}
		case c.Status == service.LocalImportStatusReady && c.Selected:
			nextSel[c.ID] = true
		}
	}
	st.Selected = nextSel

	if st.SubFilter != "" {
		foundSub := false
		for _, sub := range updated.Subscriptions {
			if sub.Key == st.SubFilter {
				foundSub = true
				break
			}
		}
		if !foundSub {
			st.SubFilter = ""
		}
	}
	a.refreshTransferJobs()
	return true
}

func (a *App) openLocalImportDialog() {
	a.exitLibrarySelectMode()
	a.localImportGen++
	a.LocalImport.Open = true
	a.LocalImport.Err = ""
	if a.LocalImport.JobID != "" && a.LocalImport.Plan == nil {
		if job, ok := a.transferJob(a.LocalImport.JobID); ok && job.Status == service.TransferReady {
			a.loadLocalImportPlan(a.LocalImport.JobID)
		}
	}
}

func (a *App) openLocalImportJob(jobID string) {
	a.exitLibrarySelectMode()
	a.localImportGen++
	a.LocalImport.Open = true
	a.LocalImport.Err = ""
	a.LocalImport.Summary = nil
	a.resetLocalImportOverrideEditor()
	if a.LocalImport.JobID != jobID {
		a.LocalImport.JobID = jobID
		a.LocalImport.Plan = nil
		a.LocalImport.Selected = nil
		a.LocalImport.Filter = ""
		a.LocalImport.SubFilter = ""
		a.LocalImport.AuthorsExpanded = false
		a.LocalImport.AuthorUIDOverrides = nil
	}
	if job, ok := a.transferJob(jobID); ok {
		if job.Source != "" {
			a.LocalImport.Path = job.Source
			a.LocalImport.LastScannedPath = job.Source
		}
		if job.Status == service.TransferReady && a.LocalImport.Plan == nil {
			a.loadLocalImportPlan(jobID)
		}
		if job.Status == service.TransferDone && job.LocalSummary != nil {
			s := *job.LocalSummary
			a.LocalImport.Summary = &s
		}
	}
}

func (a *App) closeLocalImportDialog() {
	a.localImportGen++
	a.LocalImport.Open = false
	a.LocalImport.Err = ""
	a.resetLocalImportOverrideEditor()
	if a.LocalImport.Summary != nil {
		a.LocalImport.Summary = nil
		a.LocalImport.JobID = ""
		a.LocalImport.AuthorUIDOverrides = nil
	}
}

func (a *App) startLocalImportScan() {
	path := strings.Trim(strings.TrimSpace(a.LocalImport.Path), `"`)
	if !strings.EqualFold(path, strings.TrimSpace(a.LocalImport.LastScannedPath)) {
		a.LocalImport.AuthorUIDOverrides = nil
	}
	a.resetLocalImportOverrideEditor()
	job, err := a.backend.StartLocalBilibiliScan(path, service.LocalBilibiliScanOptions{
		AuthorUIDOverrides: cloneLocalImportOverrides(a.LocalImport.AuthorUIDOverrides),
	})
	if err != nil {
		a.LocalImport.Err = userErrorText(err)
		return
	}
	a.LocalImport.Err = ""
	a.LocalImport.LastScannedPath = path
	a.LocalImport.JobID = job.ID
	a.LocalImport.Plan = nil
	a.LocalImport.Selected = nil
	a.LocalImport.Filter = ""
	a.LocalImport.SubFilter = ""
	a.LocalImport.AuthorsExpanded = false
	a.LocalImport.Summary = nil
	a.refreshTransferJobs()
}

func (a *App) loadLocalImportPlan(jobID string) {
	plan, ok := a.backend.LocalBilibiliScanPlan(jobID)
	if !ok {
		return
	}
	a.LocalImport.Plan = &plan
	sel := make(map[string]bool, plan.ReadyCount)
	for _, c := range plan.Candidates {
		if c.Status == service.LocalImportStatusReady && c.Selected {
			sel[c.ID] = true
		}
	}
	a.LocalImport.Selected = sel
	rebuilt := make(map[string]string)
	for _, au := range plan.Authors {
		folder := strings.TrimSpace(au.FolderName)
		if au.UIDSource == service.LocalUIDSourceOverride && folder != "" && au.ResolvedMid > 0 {
			rebuilt[folder] = strconv.FormatInt(au.ResolvedMid, 10)
		}
	}
	if len(rebuilt) > 0 {
		a.LocalImport.AuthorUIDOverrides = rebuilt
	} else {
		a.LocalImport.AuthorUIDOverrides = nil
	}
}

func (a *App) onLocalImportTransferUpdated(jobID string) {
	if jobID == "" || jobID != a.LocalImport.JobID {
		return
	}
	job, ok := a.transferJob(jobID)
	if !ok || job.Kind != service.TransferKindLocalImport {
		return
	}
	switch job.Status {
	case service.TransferReady:
		if a.LocalImport.Plan == nil {
			a.loadLocalImportPlan(jobID)
		}
	case service.TransferDone:
		if job.LocalSummary != nil {
			s := *job.LocalSummary
			a.LocalImport.Summary = &s
		}
		a.LocalImport.Plan = nil
		a.LocalImport.Selected = nil
		a.LocalImport.Filter = ""
		a.LocalImport.SubFilter = ""
		a.LocalImport.AuthorsExpanded = false
		a.LocalImport.AuthorUIDOverrides = nil
		a.resetLocalImportOverrideEditor()
	case service.TransferFailed:
		a.LocalImport.Err = job.Error
	}
}

func (a *App) localImportSelectedStats() (count int, totalBytes int64) {
	plan := a.LocalImport.Plan
	if plan == nil {
		return 0, 0
	}
	for _, c := range plan.Candidates {
		if c.IsImportable() && a.LocalImport.Selected[c.ID] {
			count++
			totalBytes += c.TotalBytes
		}
	}
	return count, totalBytes
}

func (a *App) selectAllLocalImportReady(selected bool) {
	plan := a.LocalImport.Plan
	if plan == nil {
		return
	}
	if a.LocalImport.Selected == nil {
		a.LocalImport.Selected = make(map[string]bool, plan.ReadyCount)
	}
	if !selected {
		clear(a.LocalImport.Selected)
		return
	}
	includePossibleDup := a.LocalImport.Filter == "possible_dup"
	for _, c := range plan.Candidates {
		if !c.IsImportable() {
			continue
		}
		if includePossibleDup {
			if c.PossibleDuplicate {
				a.LocalImport.Selected[c.ID] = true
			}
			continue
		}
		if c.Status == service.LocalImportStatusReady && !c.PossibleDuplicate {
			a.LocalImport.Selected[c.ID] = true
		}
	}
}

func (a *App) selectLocalImportSubscription(subFilter string, selected bool) {
	plan := a.LocalImport.Plan
	if plan == nil {
		return
	}
	if subFilter == "" {
		a.selectAllLocalImportReady(selected)
		return
	}
	if a.LocalImport.Selected == nil {
		a.LocalImport.Selected = make(map[string]bool, plan.ReadyCount)
	}
	if !selected {
		for _, c := range plan.Candidates {
			if localImportMatchesSubFilter(c, subFilter) {
				delete(a.LocalImport.Selected, c.ID)
			}
		}
		return
	}
	cleanReadyInSub := 0
	possibleDupInSub := 0
	pendingInSub := 0
	for _, c := range plan.Candidates {
		if !localImportMatchesSubFilter(c, subFilter) || !c.IsImportable() {
			continue
		}
		switch c.Status {
		case service.LocalImportStatusReady:
			if c.PossibleDuplicate {
				possibleDupInSub++
			} else {
				cleanReadyInSub++
			}
		case service.LocalImportStatusPendingAutoCache:
			pendingInSub++
		}
	}
	includePending := a.LocalImport.Filter == "pending_auto" || (cleanReadyInSub == 0 && possibleDupInSub == 0 && pendingInSub > 0)
	includePossibleDup := a.LocalImport.Filter == "possible_dup" || (cleanReadyInSub == 0 && possibleDupInSub > 0)
	for _, c := range plan.Candidates {
		if !localImportMatchesSubFilter(c, subFilter) || !c.IsImportable() {
			continue
		}
		if c.Status == service.LocalImportStatusReady {
			if !c.PossibleDuplicate || includePossibleDup {
				a.LocalImport.Selected[c.ID] = true
			}
		} else if includePending {
			a.LocalImport.Selected[c.ID] = true
		}
	}
}

func (a *App) startLocalImportApply() {
	plan := a.LocalImport.Plan
	if plan == nil {
		return
	}
	var ids []string
	for _, c := range plan.Candidates {
		if c.IsImportable() && a.LocalImport.Selected[c.ID] {
			ids = append(ids, c.ID)
		}
	}
	if len(ids) == 0 {
		a.LocalImport.Err = "请至少勾选 1 个待导入条目"
		return
	}
	if _, err := a.backend.StartLocalBilibiliImport(a.LocalImport.JobID, service.LocalBilibiliImportOptions{
		SelectedIDs:        ids,
		AuthorUIDOverrides: cloneLocalImportOverrides(a.LocalImport.AuthorUIDOverrides),
	}); err != nil {
		a.LocalImport.Err = userErrorText(err)
		return
	}
	a.LocalImport.Err = ""
	a.LocalImport.Summary = nil
	a.resetLocalImportOverrideEditor()
	a.refreshTransferJobs()
}

func localImportUIDSourceLabel(src string) string {
	switch src {
	case service.LocalUIDSourceOverride:
		return "手动指定"
	case service.LocalUIDSourceSidecar:
		return "旁车信息"
	case service.LocalUIDSourceLibrarySibling:
		return "兄弟匹配"
	case service.LocalUIDSourceSubscription:
		return "已匹配订阅"
	case service.LocalUIDSourceLibraryName:
		return "库内匹配"
	case service.LocalUIDSourceSynthetic:
		return "本地分组"
	default:
		return "未知作者"
	}
}

func localImportCandidateStatusBadge(c service.LocalBilibiliCandidate) (label string, bg, fg ui.Color) {
	switch c.Status {
	case service.LocalImportStatusReady:
		if c.SilentM4S {
			return "静音 .m4s", ColorWarnBg, ColorTextMain
		}
		return "待导入", ColorInfoBlueBg, ColorInfoBlue
	case service.LocalImportStatusPendingAutoCache:
		return "待自动缓存", ColorWarnBg, ColorTextMain
	case service.LocalImportStatusAlreadyCached:
		return "已缓存", ColorBgSecondary, ColorTextMuted
	case service.LocalImportStatusEmptyDir:
		return "空目录", ColorBgSecondary, ColorTextMuted
	default:
		return "异常", ColorWarnBg, ColorError
	}
}

func localImportMatchesFilter(c service.LocalBilibiliCandidate, filter string) bool {
	switch filter {
	case "":
		return true
	case "ready":
		return c.Status == service.LocalImportStatusReady
	case "pending_auto":
		return c.Status == service.LocalImportStatusPendingAutoCache
	case "possible_dup":
		return c.IsImportable() && c.PossibleDuplicate
	case "silent_m4s":
		return c.IsImportable() && c.SilentM4S
	case "already_cached":
		return c.Status == service.LocalImportStatusAlreadyCached
	case "empty_dir":
		return c.Status == service.LocalImportStatusEmptyDir
	case "error":
		return c.Status == service.LocalImportStatusError
	default:
		return true
	}
}

func localImportMatchesSubFilter(c service.LocalBilibiliCandidate, subFilter string) bool {
	if subFilter == "" {
		return true
	}
	return c.SubscriptionKey() == subFilter
}

func localImportMatchesFilters(c service.LocalBilibiliCandidate, statusFilter, subFilter string) bool {
	return localImportMatchesSubFilter(c, subFilter) && localImportMatchesFilter(c, statusFilter)
}

func (a *App) renderLocalImportOverlay(c *ui.Context, w, h float32) {
	st := &a.LocalImport
	cardW := min(float32(700), max(float32(340), w-40))
	cardH := min(float32(660), max(float32(380), h-60))

	computePhase := func() (job service.TransferJob, hasJob, scanning, running, ready, done bool) {
		job, hasJob = a.transferJob(st.JobID)
		if hasJob && job.Kind != service.TransferKindLocalImport {
			hasJob = false
		}
		scanning = hasJob && job.Status == service.TransferScanning
		running = hasJob && job.Status == service.TransferRunning
		ready = hasJob && job.Status == service.TransferReady && st.Plan != nil
		done = hasJob && job.Status == service.TransferDone && st.Summary != nil
		if !done && st.Summary != nil && !scanning && !running && !ready {
			done = true
		}
		return
	}

	renderDialog(c, &st.Open, "关闭导入本地视频对话框（点击空白处）", "导入本地视频对话框", cardW, cardH, a.closeLocalImportDialog, func() {
		_, _, scanning, running, ready, _ := computePhase()
		// Fixed header: title, read-only hint, folder picker + scan input.
		ui.Column(c).FillWidth().Gap(6).Shrink(0).ClipX().Children(func() {
			ui.Text(c, "导入本地视频").FontSize(18).FontWeight(600).TextColor(ColorTextMain).SingleLine()
			ui.Text(c, "只读扫描本地 B 站视频目录（支持多作者目录、单作者目录或单个视频目录），自动无损优化快启并将纯视频 .m4s 封装为静音 MP4；源目录文件绝不改动或删除。").
				FontSize(12).LineHeight(LineHeightCompact).TextColor(ColorTextMuted).MaxLines(3)
			ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).ClipX().Children(func() {
				ui.TextInput(c, &st.Path).Label("本地视频文件夹路径").Placeholder(`选择或输入本地视频目录路径`).Grow(1)
				picking := a.fileDialogBusy()
				busy := scanning || running
				if OutlinePillButton(c, "选择文件夹…", "选择本地视频文件夹").Shrink(0).Disabled(busy || picking).Clicked() && !busy && !picking {
					a.pickLocalImportDir()
				}
				scanLabel := "扫描"
				if scanning {
					scanLabel = "正在扫描…"
				}
				if ready {
					if OutlinePillButton(c, scanLabel, "扫描本地视频文件夹").Shrink(0).Disabled(busy).Clicked() && !busy {
						a.startLocalImportScan()
					}
				} else {
					if AccentPillButton(c, scanLabel, "扫描本地视频文件夹").Shrink(0).Disabled(busy).Clicked() && !busy {
						a.startLocalImportScan()
					}
				}
			})
			if st.Err != "" {
				ui.Text(c, st.Err).Label("本地导入错误").FontSize(12).TextColor(ColorError).MaxLines(3)
			}
		})

		// Recompute phase after header interactions (e.g., clicking "扫描" clears st.Summary / st.Plan).
		job, hasJob, scanning, running, ready, done := computePhase()

		// Scrollable body area for scanning / preview / running / done / empty states.
		ui.Scroll(c).Grow(1).FillWidth().ClipX().Children(func() {
			ui.Column(c).FillWidth().Padding(4, 2).Gap(12).ClipX().Children(func() {
				switch {
				case scanning:
					a.renderLocalImportScanningBody(c, job)
				case running:
					a.renderLocalImportRunningBody(c, job)
				case done && st.Summary != nil:
					a.renderLocalImportDoneBody(c, *st.Summary)
				case ready && st.Plan != nil:
					a.renderLocalImportPreviewBody(c, st.Plan)
				case hasJob && job.Status == service.TransferCanceled:
					ui.Text(c, "已取消本次扫描或导入。").FontSize(13).TextColor(ColorTextMuted).MaxLines(2)
				case hasJob && job.Status == service.TransferFailed:
					ui.Text(c, "操作失败："+job.Error).FontSize(13).TextColor(ColorError).MaxLines(3)
				default:
					ui.Column(c).FillWidth().Padding(24, 12).AlignItems(ui.Center).Gap(6).Children(func() {
						ui.Text(c, "选择目录后点击“扫描”生成导入预览").FontSize(14).FontWeight(600).TextColor(ColorTextMain).SingleLine()
						ui.Text(c, "扫描全程离线零网络请求，自动关联已有订阅/媒体库作者并跳过已缓存视频。").FontSize(12).TextColor(ColorTextMuted).MaxLines(2)
					})
				}
			})
		})

		// Fixed footer bar.
		ui.Column(c).FillWidth().Padding(8, 0, 0, 0).Gap(8).Shrink(0).BorderWidth(1, 0, 0, 0).BorderColor(ColorBorder).ClipX().Children(func() {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(8).Wrap().ClipX().Children(func() {
				ui.Text(c, "源目录只读：绝不修改或删除原始文件").FontSize(11).TextColor(ColorTextMuted).SingleLine()
				ui.Row(c).Gap(8).AlignItems(ui.Center).Shrink(0).Children(func() {
					switch {
					case ready && st.Plan != nil:
						selectedCount, _ := a.localImportSelectedStats()
						if OutlinePillButton(c, "放弃", "放弃本地导入").Clicked() {
							_ = a.backend.CancelTransfer(st.JobID)
							st.JobID = ""
							st.Plan = nil
							st.Selected = nil
							st.Filter = ""
							st.SubFilter = ""
							st.AuthorsExpanded = false
							st.AuthorUIDOverrides = nil
							a.resetLocalImportOverrideEditor()
							a.refreshTransferJobs()
							a.closeLocalImportDialog()
						}
						btnText := fmt.Sprintf("开始导入 (%d)", selectedCount)
						if AccentPillButton(c, btnText, "开始导入本地视频").Disabled(selectedCount == 0).Clicked() && selectedCount > 0 {
							a.startLocalImportApply()
						}
					case done && st.Summary != nil:
						if OutlinePillButton(c, "关闭", "关闭本地导入结果").Clicked() {
							a.closeLocalImportDialog()
						}
						if AccentPillButton(c, "查看媒体库", "导入后查看媒体库").Clicked() {
							a.closeLocalImportDialog()
							a.Navigate(RouteLibrary)
							a.reloadLibraryItems()
						}
					default:
						if OutlinePillButton(c, "关闭", "关闭本地导入对话框").Clicked() {
							a.closeLocalImportDialog()
						}
					}
				})
			})
		})
	})
}

func (a *App) renderLocalImportScanningBody(c *ui.Context, job service.TransferJob) {
	ui.Column(c).FillWidth().Padding(14).Radius(12).Background(ColorBgPanel).Border(1, ColorBorder).Gap(8).ClipX().Children(func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(8).ClipX().Children(func() {
			ui.Row(c).AlignItems(ui.Center).Gap(8).Grow(1).ClipX().Children(func() {
				ui.Spinner(c).Size(16, 16)
				msg := "正在扫描本地视频目录…"
				if job.Progress.Total > 0 {
					msg = fmt.Sprintf("正在扫描：%d / %d 个目录", job.Progress.Done, job.Progress.Total)
				} else if job.Progress.Done > 0 {
					msg = fmt.Sprintf("正在扫描：已检查 %d 个目录", job.Progress.Done)
				}
				ui.Text(c, msg).FontSize(13).FontWeight(600).TextColor(ColorTextMain).SingleLine().Grow(1)
			})
			if OutlinePillButton(c, "取消", "取消本地扫描").Shrink(0).Clicked() {
				if err := a.backend.CancelTransfer(job.ID); err != nil {
					a.showError(err)
				}
			}
		})
		if job.Progress.Current != "" {
			ui.Text(c, job.Progress.Current).FontSize(11).TextColor(ColorTextMuted).SingleLine()
		}
	})
}

func (a *App) renderLocalImportRunningBody(c *ui.Context, job service.TransferJob) {
	p := job.Progress
	phaseText := "正在无损整理与封装…"
	if p.Phase == "copy" {
		phaseText = "正在校验并写入媒体库…"
	}
	frac := float32(0)
	detail := fmt.Sprintf("%d / %d 个条目", p.Done, p.Total)
	if p.TotalBytes > 0 {
		frac = float32(float64(p.Bytes) / float64(p.TotalBytes))
		detail = fmt.Sprintf("%s / %s", FormatBytes(p.Bytes), FormatBytes(p.TotalBytes))
	} else if p.Total > 0 {
		frac = float32(p.Done) / float32(p.Total)
	}
	if job.SpeedBps > 0 {
		detail += " · " + FormatBytes(job.SpeedBps) + "/s"
	}

	ui.Column(c).FillWidth().Padding(14).Radius(12).Background(ColorBgPanel).Border(1, ColorBorder).Gap(8).ClipX().Children(func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(8).ClipX().Children(func() {
			ui.Text(c, phaseText).FontSize(13).FontWeight(600).TextColor(ColorTextMain).SingleLine().Grow(1)
			if OutlinePillButton(c, "取消", "取消本地导入").Shrink(0).Clicked() {
				if err := a.backend.CancelTransfer(job.ID); err != nil {
					a.showError(err)
				}
			}
		})
		ui.Box(c).FillWidth().Height(6).Radius(3).Background(ColorBorder).Clip().Draw(func(pt *ui.Painter, r ui.Rect) {
			f := max(float32(0), min(float32(1), frac))
			if f > 0 {
				pt.Fill(ui.Rect{X: r.X, Y: r.Y, W: r.W * f, H: r.H}, ColorInfoBlue, 3)
			}
		})
		ui.Text(c, detail).FontSize(12).TextColor(ColorTextMuted).SingleLine()
		if p.Current != "" {
			ui.Text(c, p.Current).FontSize(11).TextColor(ColorTextMuted).SingleLine()
		}
	})
}

func (a *App) renderLocalImportDoneBody(c *ui.Context, sum service.LocalBilibiliImportSummary) {
	ui.Column(c).Label("本地导入完成摘要").FillWidth().Padding(14).Radius(12).Background(ColorBgPanel).Border(1, ColorBorder).Gap(8).ClipX().Children(func() {
		ui.Text(c, fmt.Sprintf("导入完成：新增 %d · 补充 %d · 跳过 %d", sum.Imported, sum.Supplemented, sum.Skipped)).
			FontSize(14).FontWeight(600).TextColor(ColorTextMain).MaxLines(2)
		var details []string
		if sum.Files > 0 {
			details = append(details, fmt.Sprintf("写入 %d 个文件（%s）", sum.Files, FormatBytes(sum.Bytes)))
		}
		if sum.FastStartRelocated > 0 {
			details = append(details, fmt.Sprintf("快启优化 %d", sum.FastStartRelocated))
		}
		if sum.SilentM4SConverted > 0 {
			details = append(details, fmt.Sprintf("静音 .m4s 转换 %d", sum.SilentM4SConverted))
		}
		if sum.CoversExtracted > 0 {
			details = append(details, fmt.Sprintf("抽帧封面 %d", sum.CoversExtracted))
		}
		if sum.SubtitlesConverted > 0 {
			details = append(details, fmt.Sprintf("字幕转 WebVTT %d", sum.SubtitlesConverted))
		}
		if len(details) > 0 {
			ui.Text(c, strings.Join(details, " · ")).FontSize(12).TextColor(ColorTextMuted).MaxLines(3)
		}
		if len(sum.Errors) > 0 {
			ui.Text(c, fmt.Sprintf("%d 个条目未完成：%s", len(sum.Errors), joinLimited(sum.Errors, 3))).
				FontSize(12).TextColor(ColorError).MaxLines(4)
		}
	})
}

func (a *App) renderLocalImportPreviewBody(c *ui.Context, plan *service.LocalBilibiliScanPlan) {
	if len(plan.Candidates) == 0 {
		ui.Column(c).Label("本地导入空结果").FillWidth().Padding(24, 12).AlignItems(ui.Center).Gap(6).Children(func() {
			ui.Text(c, "未发现可导入的本地视频目录").FontSize(14).FontWeight(600).TextColor(ColorTextMain).SingleLine()
			ui.Text(c, "请确认所选目录包含 .mp4 或 .m4s 视频文件，或为其上级作者目录。").FontSize(12).TextColor(ColorTextMuted).MaxLines(2)
		})
		return
	}

	st := &a.LocalImport
	selectedCount, selectedBytes := a.localImportSelectedStats()

	// Precompute per-subscription selected counts and active-scope breakdown in a single pass.
	selectedBySub := make(map[string]int, len(plan.Subscriptions))
	var (
		scopeTotal       int
		scopeReady       int
		scopeSilent      int
		scopePending     int
		scopePossibleDup int
		scopeCached      int
		scopeEmpty       int
		scopeErr         int
		subSelected      int
		subImportable    int
	)
	for _, cand := range plan.Candidates {
		subKey := cand.SubscriptionKey()
		if cand.IsImportable() && st.Selected[cand.ID] {
			selectedBySub[subKey]++
		}
		if !localImportMatchesSubFilter(cand, st.SubFilter) {
			continue
		}
		scopeTotal++
		if cand.IsImportable() {
			subImportable++
			if st.Selected[cand.ID] {
				subSelected++
			}
			if cand.PossibleDuplicate {
				scopePossibleDup++
			}
		}
		switch cand.Status {
		case service.LocalImportStatusReady:
			scopeReady++
			if cand.SilentM4S {
				scopeSilent++
			}
		case service.LocalImportStatusPendingAutoCache:
			scopePending++
			if cand.SilentM4S {
				scopeSilent++
			}
		case service.LocalImportStatusAlreadyCached:
			scopeCached++
		case service.LocalImportStatusEmptyDir:
			scopeEmpty++
		case service.LocalImportStatusError:
			scopeErr++
		}
	}

	// 1. Summary counts, status filter chips & subscription filter chips.
	ui.Column(c).FillWidth().Gap(8).ClipX().Children(func() {
		summaryParts := []string{
			fmt.Sprintf("待导入 %d（约 %s）", plan.ReadyCount, FormatBytes(plan.ReadyBytes)),
			fmt.Sprintf("静音 .m4s 转换 %d", plan.SilentM4SCount),
		}
		if plan.PendingAutoCacheCount > 0 {
			summaryParts = append(summaryParts, fmt.Sprintf("待自动缓存 %d（默认不勾选）", plan.PendingAutoCacheCount))
		}
		if plan.PossibleDuplicateCount > 0 {
			summaryParts = append(summaryParts, fmt.Sprintf("疑似重复 %d（默认不勾选）", plan.PossibleDuplicateCount))
		}
		summaryParts = append(summaryParts,
			fmt.Sprintf("已缓存跳过 %d", plan.AlreadyCachedCount),
			fmt.Sprintf("空目录跳过 %d", plan.EmptyDirCount),
		)
		ui.Text(c, fmt.Sprintf("共发现 %d 个目录：%s", len(plan.Candidates), strings.Join(summaryParts, " · "))).
			Label("本地导入扫描摘要").FontSize(13).FontWeight(600).TextColor(ColorTextMain).MaxLines(3)

		ui.Row(c).FillWidth().Gap(6).Wrap().ClipX().Children(func() {
			chip := func(key, text string) {
				active := st.Filter == key
				btn := ui.ButtonBase(c).Label("本地导入筛选："+text).Padding(4, 10).Radius(999).Border(1, ColorBorder)
				if active {
					btn.Background(ColorAccentBg).BorderColor(ColorAccent)
				} else if btn.Hovered() {
					btn.Background(ColorHover)
				}
				btn.Children(func() {
					col := ColorTextMuted
					if active {
						col = ColorAccent
					}
					ui.Text(c, text).FontSize(12).FontWeight(600).TextColor(col).SingleLine()
				})
				if btn.Clicked() {
					st.Filter = key
				}
			}
			chip("", fmt.Sprintf("全部 %d", scopeTotal))
			chip("ready", fmt.Sprintf("待导入 %d", scopeReady))
			chip("silent_m4s", fmt.Sprintf("静音 .m4s 转换 %d", scopeSilent))
			if plan.PendingAutoCacheCount > 0 || scopePending > 0 || st.Filter == "pending_auto" {
				chip("pending_auto", fmt.Sprintf("待自动缓存 %d", scopePending))
			}
			if plan.PossibleDuplicateCount > 0 || scopePossibleDup > 0 || st.Filter == "possible_dup" {
				chip("possible_dup", fmt.Sprintf("疑似重复 %d", scopePossibleDup))
			}
			chip("already_cached", fmt.Sprintf("已缓存跳过 %d", scopeCached))
			chip("empty_dir", fmt.Sprintf("空目录跳过 %d", scopeEmpty))
			if plan.ErrorCount > 0 || scopeErr > 0 || st.Filter == "error" {
				chip("error", fmt.Sprintf("异常 %d", scopeErr))
			}
		})

		if len(plan.Subscriptions) > 0 {
			ui.Column(c).Label("本地导入按订阅筛选栏").FillWidth().Gap(4).ClipX().Children(func() {
				ui.Text(c, "按订阅筛选").FontSize(11).FontWeight(600).TextColor(ColorTextMuted).SingleLine()
				ui.Row(c).FillWidth().Gap(6).Wrap().ClipX().Children(func() {
					subChip := func(key, label, text string) {
						active := st.SubFilter == key
						btn := ui.ButtonBase(c).Label(label).Padding(4, 10).Radius(999).Border(1, ColorBorder).MaxWidth(260).ClipX()
						if active {
							btn.Background(ColorAccentBg).BorderColor(ColorAccent)
						} else if btn.Hovered() {
							btn.Background(ColorHover)
						}
						btn.Children(func() {
							col := ColorTextMuted
							if active {
								col = ColorAccent
							}
							ui.Text(c, text).FontSize(12).FontWeight(600).TextColor(col).SingleLine().Shrink(1)
						})
						if btn.Clicked() {
							if key == "" || st.SubFilter == key {
								st.SubFilter = ""
							} else {
								st.SubFilter = key
							}
						}
					}
					subChip("", "本地导入订阅筛选：全部订阅", fmt.Sprintf("全部订阅 (%d)", len(plan.Candidates)))
					seenSubLabels := make(map[string]int, len(plan.Subscriptions))
					for _, sub := range plan.Subscriptions {
						seenSubLabels[sub.Name]++
						chipLabel := "本地导入订阅筛选：" + sub.Name
						if seenSubLabels[sub.Name] > 1 {
							chipLabel = fmt.Sprintf("%s #%d", chipLabel, seenSubLabels[sub.Name])
						}
						chipText := fmt.Sprintf("%s %d", sub.Name, sub.TotalCount)
						if imp := sub.ImportableCount(); imp > 0 {
							chipText = fmt.Sprintf("%s %d/%d", sub.Name, selectedBySub[sub.Key], imp)
						}
						subChip(sub.Key, chipLabel, chipText)
					}
				})
			})
		}
	})

	// 2. Per-author breakdown (matched real UID vs local author bucket).
	if len(plan.Authors) > 0 {
		visibleAuthors := make([]service.LocalBilibiliAuthorSummary, 0, len(plan.Authors))
		for _, au := range plan.Authors {
			if st.SubFilter == "" || au.SubscriptionKey() == st.SubFilter {
				visibleAuthors = append(visibleAuthors, au)
			}
		}
		if len(visibleAuthors) > 0 {
			const defaultAuthorLimit = 12
			limit := len(visibleAuthors)
			if !st.AuthorsExpanded && limit > defaultAuthorLimit {
				limit = defaultAuthorLimit
			}
			ui.Column(c).Label("本地导入作者归属汇总").FillWidth().Padding(10, 12).Radius(12).Background(ColorBgPanel).Border(1, ColorBorder).Gap(6).ClipX().Children(func() {
				headerText := fmt.Sprintf("作者归属（%d 组）", len(visibleAuthors))
				if st.SubFilter != "" && len(visibleAuthors) != len(plan.Authors) {
					headerText = fmt.Sprintf("作者归属（当前筛选 %d / 共 %d 组）", len(visibleAuthors), len(plan.Authors))
				}
				ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(8).Wrap().ClipX().Children(func() {
					ui.Text(c, headerText).FontSize(12).FontWeight(600).TextColor(ColorTextMain).SingleLine()
					if len(visibleAuthors) > defaultAuthorLimit {
						toggleText := fmt.Sprintf("展开全部 %d 组作者", len(visibleAuthors))
						toggleLabel := "本地导入展开全部作者"
						if st.AuthorsExpanded {
							toggleText = "收起作者列表"
							toggleLabel = "本地导入收起作者列表"
						}
						toggleBtn := ui.ButtonBase(c).Label(toggleLabel).Padding(2, 8).Radius(999).Border(1, ColorBorder).Shrink(0)
						if toggleBtn.Hovered() {
							toggleBtn.Background(ColorHover)
						}
						toggleBtn.Children(func() {
							ui.Text(c, toggleText).FontSize(11).FontWeight(600).TextColor(ColorAccent).SingleLine()
						})
						if toggleBtn.Clicked() {
							st.AuthorsExpanded = !st.AuthorsExpanded
						}
					}
				})
				seenAuthorLabels := make(map[string]int, limit)
				subAccOpts := a.subscribedBilibiliAccountsForLocalImport()
				for i := 0; i < limit; i++ {
					au := visibleAuthors[i]
					subKey := au.SubscriptionKey()
					rowActive := st.SubFilter != "" && st.SubFilter == subKey
					baseLabel := firstNonEmptyStrUI(au.FolderName, au.ResolvedName)
					seenAuthorLabels[baseLabel]++
					rowLabel := "按订阅筛选作者：" + baseLabel
					if seenAuthorLabels[baseLabel] > 1 {
						rowLabel = fmt.Sprintf("%s #%d", rowLabel, seenAuthorLabels[baseLabel])
					}
					ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(6).ClipX().Children(func() {
						rowBtn := ui.ButtonBase(c).
							Label(rowLabel).
							Grow(1).
							Shrink(1).
							Padding(4, 6).
							Radius(8).
							AlignItems(ui.Center).
							Justify(ui.SpaceBetween).
							Gap(8).
							Wrap().
							ClipX()
						if rowActive {
							rowBtn.Background(ColorBgMain).Border(1, ColorAccent)
						} else if rowBtn.Hovered() {
							rowBtn.Background(ColorHover)
						}
						rowBtn.Children(func() {
							ui.Row(c).AlignItems(ui.Center).Gap(6).Wrap().Grow(1).Shrink(1).ClipX().Children(func() {
								nameText := au.ResolvedName
								if au.FolderName != "" && au.FolderName != au.ResolvedName {
									nameText = fmt.Sprintf("%s → %s", au.FolderName, au.ResolvedName)
								}
								ui.Text(c, nameText).FontSize(12).FontWeight(600).TextColor(ColorTextMain).SingleLine()

								if au.SubscriptionName != "" && au.SubscriptionName != au.ResolvedName {
									ui.Box(c).Padding(1, 6).Radius(4).Background(ColorAccentBg).Shrink(0).Children(func() {
										ui.Text(c, "订阅："+au.SubscriptionName).FontSize(11).FontWeight(600).TextColor(ColorAccent).SingleLine()
									})
								}

								badgeText := fmt.Sprintf("本地分组 · %s", au.ResolvedUID)
								badgeBg, badgeFg := ColorWarnBg, ColorTextMain
								if au.ResolvedMid > 0 {
									badgeText = fmt.Sprintf("UID %d · %s", au.ResolvedMid, localImportUIDSourceLabel(au.UIDSource))
									badgeBg, badgeFg = ColorInfoBlueBg, ColorInfoBlue
								}
								ui.Box(c).Padding(1, 6).Radius(4).Background(badgeBg).Shrink(0).Children(func() {
									ui.Text(c, badgeText).FontSize(11).FontWeight(600).TextColor(badgeFg).SingleLine()
								})
								if au.PendingAutoCache {
									ui.Box(c).Padding(1, 6).Radius(4).Background(ColorWarnBg).Shrink(0).Children(func() {
										ui.Text(c, "待自动缓存（默认不勾选）").FontSize(11).FontWeight(600).TextColor(ColorTextMain).SingleLine()
									})
								}
							})
							var cntParts []string
							if au.ReadyCount > 0 {
								cntParts = append(cntParts, fmt.Sprintf("待导入 %d", au.ReadyCount))
							}
							if au.PossibleDuplicateCount > 0 {
								cntParts = append(cntParts, fmt.Sprintf("疑似重复 %d", au.PossibleDuplicateCount))
							}
							if au.PendingAutoCacheCount > 0 {
								cntParts = append(cntParts, fmt.Sprintf("待自动缓存 %d", au.PendingAutoCacheCount))
							}
							if au.SilentM4SCount > 0 {
								cntParts = append(cntParts, fmt.Sprintf("静音 %d", au.SilentM4SCount))
							}
							if au.AlreadyCachedCount > 0 {
								cntParts = append(cntParts, fmt.Sprintf("已缓存 %d", au.AlreadyCachedCount))
							}
							if au.EmptyDirCount > 0 {
								cntParts = append(cntParts, fmt.Sprintf("空目录 %d", au.EmptyDirCount))
							}
							if len(cntParts) > 0 {
								ui.Text(c, strings.Join(cntParts, " · ")).FontSize(11).TextColor(ColorTextMuted).SingleLine().Shrink(0)
							}
						})
						if rowBtn.Clicked() {
							if st.SubFilter == subKey {
								st.SubFilter = ""
							} else {
								st.SubFilter = subKey
							}
						}

						if folder := strings.TrimSpace(au.FolderName); folder != "" {
							editingThis := st.EditingAuthor == folder
							hasOverride := strings.TrimSpace(st.AuthorUIDOverrides[folder]) != ""
							bindText := "绑定 UID"
							if editingThis {
								bindText = "收起"
							} else if hasOverride {
								bindText = "已绑定"
							} else if au.ResolvedMid > 0 {
								bindText = "改绑"
							}
							bindBtn := ui.ButtonBase(c).
								Label("绑定作者 UID："+folder).
								Padding(2, 8).
								Radius(999).
								Border(1, ColorBorder).
								Shrink(0)
							if editingThis || hasOverride {
								bindBtn.Background(ColorAccentBg).BorderColor(ColorAccent)
							} else if bindBtn.Hovered() {
								bindBtn.Background(ColorHover)
							}
							bindBtn.Children(func() {
								col := ColorTextMuted
								if editingThis || hasOverride || au.ResolvedMid <= 0 {
									col = ColorAccent
								}
								ui.Text(c, bindText).FontSize(11).FontWeight(600).TextColor(col).SingleLine()
							})
							if bindBtn.Clicked() {
								a.openLocalImportAuthorBindEditor(au)
							}
						}
					})

					if folder := strings.TrimSpace(au.FolderName); folder != "" && st.EditingAuthor == folder {
						a.renderLocalImportAuthorOverrideEditor(c, folder, subAccOpts)
					}
				}
				if !st.AuthorsExpanded && len(visibleAuthors) > defaultAuthorLimit {
					moreBtn := ui.ButtonBase(c).Label("本地导入展开剩余作者").Padding(4, 8).Radius(6).ClipX()
					if moreBtn.Hovered() {
						moreBtn.Background(ColorHover)
					}
					moreBtn.Children(func() {
						ui.Text(c, fmt.Sprintf("展开全部 %d 组作者（还有 %d 组）", len(visibleAuthors), len(visibleAuthors)-defaultAuthorLimit)).
							FontSize(11).FontWeight(600).TextColor(ColorAccent).SingleLine()
					})
					if moreBtn.Clicked() {
						st.AuthorsExpanded = true
					}
				}
			})
		}
	}

	// 3. Selection bar for importable items (global when SubFilter == "", scoped when a subscription is active).
	if plan.ReadyCount > 0 || plan.PendingAutoCacheCount > 0 {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(8).Wrap().ClipX().Children(func() {
			if st.SubFilter == "" {
				selText := fmt.Sprintf("已选 %d / %d 项待导入（约 %s）", selectedCount, plan.ReadyCount, FormatBytes(selectedBytes))
				if plan.PendingAutoCacheCount > 0 {
					selText = fmt.Sprintf("已选 %d 项（默认待导入 %d · 待自动缓存 %d · 约 %s）",
						selectedCount, plan.ReadyCount, plan.PendingAutoCacheCount, FormatBytes(selectedBytes))
				}
				ui.Text(c, selText).FontSize(12).FontWeight(600).TextColor(ColorTextMain).MaxLines(2)
				ui.Row(c).Gap(6).AlignItems(ui.Center).Wrap().ClipX().Children(func() {
					if plan.ReadyCount > 0 {
						if OutlinePillButton(c, "全选待导入", "本地导入全选待导入").Clicked() {
							a.selectAllLocalImportReady(true)
						}
					}
					if OutlinePillButton(c, "取消全选", "本地导入取消全选").Disabled(selectedCount == 0).Clicked() {
						a.selectAllLocalImportReady(false)
					}
				})
			} else {
				scopePrefix := "当前订阅"
				if st.SubFilter == service.LocalImportUnsubscribedFilterKey {
					scopePrefix = "未订阅"
				}
				selText := fmt.Sprintf("%s已选 %d / %d 项（总计已选 %d 项，约 %s）",
					scopePrefix, subSelected, subImportable, selectedCount, FormatBytes(selectedBytes))
				ui.Text(c, selText).FontSize(12).FontWeight(600).TextColor(ColorTextMain).MaxLines(2)
				ui.Row(c).Gap(6).AlignItems(ui.Center).Wrap().ClipX().Children(func() {
					if OutlinePillButton(c, "全选当前订阅", "本地导入全选当前订阅").Disabled(subImportable == 0).Clicked() && subImportable > 0 {
						a.selectLocalImportSubscription(st.SubFilter, true)
					}
					if OutlinePillButton(c, "取消当前订阅", "本地导入取消当前订阅").Disabled(subSelected == 0).Clicked() && subSelected > 0 {
						a.selectLocalImportSubscription(st.SubFilter, false)
					}
					if OutlinePillButton(c, "取消全选", "本地导入取消全选").Disabled(selectedCount == 0).Clicked() && selectedCount > 0 {
						a.selectAllLocalImportReady(false)
					}
				})
			}
		})
	}

	// 4. Candidate item list with checkbox toggles.
	const maxRows = 200
	shown := 0
	ui.Column(c).FillWidth().Gap(6).ClipX().Children(func() {
		for idx := range plan.Candidates {
			cand := plan.Candidates[idx]
			if !localImportMatchesFilters(cand, st.Filter, st.SubFilter) {
				continue
			}
			if shown >= maxRows {
				ui.Text(c, fmt.Sprintf("仅显示前 %d 条；导入会处理全部已选条目。", maxRows)).
					FontSize(12).TextColor(ColorTextMuted).SingleLine()
				break
			}
			shown++
			a.renderLocalImportCandidateRow(c, idx, cand)
		}
		if shown == 0 {
			ui.Text(c, "这一筛选下没有条目").FontSize(13).TextColor(ColorTextMuted).SingleLine()
		}
	})
}

func (a *App) renderLocalImportCandidateRow(c *ui.Context, idx int, cand service.LocalBilibiliCandidate) {
	st := &a.LocalImport
	selectable := cand.IsImportable()
	checked := selectable && st.Selected[cand.ID]

	badgeText, badgeBg, badgeFg := localImportCandidateStatusBadge(cand)

	ui.Column(c).Label(fmt.Sprintf("本地导入条目 %d", idx+1)).FillWidth().Padding(8, 10).Radius(10).Border(1, ColorBorder).Background(ColorBgMain).Gap(4).ClipX().Children(func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).ClipX().Children(func() {
			if selectable {
				box := ui.ButtonBase(c).
					Label("选择本地导入条目："+cand.ID).
					Size(18, 18).
					Radius(4).
					Shrink(0).
					Center()
				if checked {
					box.Background(ColorAccent).Border(1, ColorAccent)
					box.Draw(func(p *ui.Painter, r ui.Rect) {
						s := func(v float32) float32 { return v * r.W / 18.0 }
						mark := (&ui.Path{}).
							MoveTo(r.X+s(4.2), r.Y+s(9.2)).
							LineTo(r.X+s(7.6), r.Y+s(12.6)).
							LineTo(r.X+s(13.8), r.Y+s(5.6))
						p.StrokePath(mark, 2.0, ColorWhite)
					})
				} else {
					box.Background(ColorBgMain).Border(1.5, ColorBorderStrong)
				}
				if box.Clicked() {
					if st.Selected == nil {
						st.Selected = make(map[string]bool)
					}
					if checked {
						delete(st.Selected, cand.ID)
					} else {
						st.Selected[cand.ID] = true
					}
				}
			}
			ui.Box(c).Padding(1, 6).Radius(4).Background(badgeBg).Shrink(0).Children(func() {
				ui.Text(c, badgeText).FontSize(11).FontWeight(600).TextColor(badgeFg).SingleLine()
			})
			if cand.PossibleDuplicate {
				ui.Box(c).Padding(1, 6).Radius(4).Background(ColorWarnBg).Shrink(0).Children(func() {
					ui.Text(c, "疑似重复").FontSize(11).FontWeight(600).TextColor(ColorTextMain).SingleLine()
				})
			}
			if cand.Status == service.LocalImportStatusPendingAutoCache && cand.SilentM4S {
				ui.Box(c).Padding(1, 6).Radius(4).Background(ColorBgSecondary).Shrink(0).Children(func() {
					ui.Text(c, "静音 .m4s").FontSize(11).FontWeight(600).TextColor(ColorTextMuted).SingleLine()
				})
			}
			title := firstNonEmptyStrUI(cand.Title, filepath.Base(cand.SourceDir))
			ui.Text(c, title).FontSize(13).FontWeight(500).TextColor(ColorTextMain).SingleLine().Grow(1).Shrink(1)
			if cand.TotalBytes > 0 {
				ui.Text(c, FormatBytes(cand.TotalBytes)).FontSize(11).TextColor(ColorTextMuted).SingleLine().Shrink(0)
			}
		})

		var meta []string
		if cand.AuthorName != "" {
			if cand.AuthorMid > 0 {
				meta = append(meta, fmt.Sprintf("%s (UID %d)", cand.AuthorName, cand.AuthorMid))
			} else {
				meta = append(meta, cand.AuthorName+" (本地分组)")
			}
		}
		if cand.SubscriptionName != "" && cand.SubscriptionName != cand.AuthorName {
			meta = append(meta, "订阅："+cand.SubscriptionName)
		}
		if cand.PubDate != "" {
			meta = append(meta, cand.PubDate)
		}
		if len(cand.Parts) > 1 {
			meta = append(meta, fmt.Sprintf("%dP", len(cand.Parts)))
		}
		if cand.Duration > 0 {
			meta = append(meta, FormatDuration(cand.Duration))
		}
		if cand.NeedsFastStart {
			meta = append(meta, "快启优化")
		}
		if cand.NeedsFrameExtract {
			meta = append(meta, "抽帧封面")
		}
		if cand.SubtitleCount > 0 {
			meta = append(meta, fmt.Sprintf("字幕 %d", cand.SubtitleCount))
		}
		if cand.DanmakuCount > 0 {
			meta = append(meta, fmt.Sprintf("弹幕 %d", cand.DanmakuCount))
		}
		if cand.DuplicateHint != "" {
			meta = append(meta, cand.DuplicateHint)
		}
		if cand.Reason != "" {
			meta = append(meta, cand.Reason)
		}
		if len(meta) > 0 {
			ui.Text(c, strings.Join(meta, " · ")).FontSize(11).TextColor(ColorTextMuted).MaxLines(2)
		}
	})
}

func (a *App) renderLocalImportAuthorOverrideEditor(c *ui.Context, folder string, subAccOpts []localImportSubAccountOpt) {
	st := &a.LocalImport
	ui.Column(c).
		Label("作者 UID 绑定面板："+folder).
		FillWidth().
		Padding(8, 10).
		Radius(8).
		Background(ColorBgMain).
		Border(1, ColorBorder).
		Gap(6).
		ClipX().
		Children(func() {
			ui.Text(c, fmt.Sprintf("将文件夹「%s」绑定到指定 B 站 UP 主 UID（用于改名 UP 或未自动匹配的作者）：", folder)).
				FontSize(11).TextColor(ColorTextMuted).MaxLines(2)
			if len(subAccOpts) > 0 {
				const placeholderOpt = "选择已订阅 B 站账号…"
				labels := make([]string, 0, len(subAccOpts)+1)
				labels = append(labels, placeholderOpt)
				byLabel := make(map[string]string, len(subAccOpts))
				for _, opt := range subAccOpts {
					labels = append(labels, opt.Label)
					byLabel[opt.Label] = opt.UID
				}
				if st.EditingSubChoice == "" {
					st.EditingSubChoice = placeholderOpt
				}
				ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(6).Wrap().ClipX().Children(func() {
					ui.Text(c, "从已订阅选择").FontSize(11).TextColor(ColorTextMuted).SingleLine().Shrink(0)
					sel := ui.Select(c, &st.EditingSubChoice, labels).Label("选择关联订阅账号：" + folder)
					if sel.Changed() {
						if uid, ok := byLabel[st.EditingSubChoice]; ok {
							st.EditingUIDInput = uid
							st.EditingErr = ""
						}
					}
				})
			}
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(6).Wrap().ClipX().Children(func() {
				inp := ui.TextInput(c, &st.EditingUIDInput).
					Label("输入作者数字 UID：" + folder).
					Placeholder("输入 B 站数字 UID（例如 123456）").
					Grow(1)
				if inp.Submitted() && !inp.Composing() {
					a.commitLocalImportAuthorOverride(folder, st.EditingUIDInput)
				}
				if AccentPillButton(c, "确认绑定", "确认绑定作者 UID："+folder).Shrink(0).Clicked() {
					a.commitLocalImportAuthorOverride(folder, st.EditingUIDInput)
				}
				if strings.TrimSpace(st.AuthorUIDOverrides[folder]) != "" {
					if OutlinePillButton(c, "清除绑定", "清除作者 UID 绑定："+folder).Shrink(0).Clicked() {
						a.clearLocalImportAuthorOverride(folder)
					}
				}
				if OutlinePillButton(c, "取消", "取消绑定作者 UID").Shrink(0).Clicked() {
					a.resetLocalImportOverrideEditor()
				}
			})
			if st.EditingErr != "" {
				ui.Text(c, st.EditingErr).Label("作者 UID 绑定错误").FontSize(11).TextColor(ColorError).MaxLines(2)
			}
		})
}
