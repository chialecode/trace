package service

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"trace.invalid/trace/internal/download"
	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/site"
	"trace.invalid/trace/internal/site/bilibili"
	"trace.invalid/trace/internal/site/weibo"
	"trace.invalid/trace/internal/site/x"
)

// --- 4-Site Quota-Safe fullCache & cache-queue Re-Inspection ---

type cachedInspectAction int

const (
	inspectSkipNoOp cachedInspectAction = iota
	inspectEnqueue
	inspectConflict
	inspectProbePaced
)

type cachedInspectDecision struct {
	action                  cachedInspectAction
	conflict                cacheConflictRecord
	enqueue                 func(ctx context.Context) (queueEnqueued, error)
	postInspect             func()
	postInspectRefreezeOnly bool
	qualityChecked          bool
}

// finalizeVersionReleasedInspectDecision ensures that when a version-released
// item (SkipAutoRecheck == true && SkipAutoRecheckVersion < targetStd) finishes
// inspection as a no-op or conflict, its SkipAutoRecheckVersion is silently
// advanced to the active SiteCacheStandardVersion in postInspect (keeping
// SkipAutoRecheck = true and IgnoredMissing intact) so subsequent sweeps never
// re-probe it in an infinite loop.
func (b *Backend) finalizeVersionReleasedInspectDecision(meta library.ItemMetadata, dec cachedInspectDecision) cachedInspectDecision {
	if b == nil || !library.IsAutoRecheckVersionReleased(meta) {
		return dec
	}
	if dec.action != inspectSkipNoOp && dec.action != inspectConflict {
		return dec
	}
	itemKey := strings.TrimSpace(meta.ItemKey)
	if itemKey == "" {
		return dec
	}
	origPost := dec.postInspect
	dec.postInspectRefreezeOnly = (origPost == nil)
	dec.postInspect = func() {
		if origPost != nil {
			origPost()
		}
		b.advanceVersionReleasedSkipAutoRecheck(itemKey)
	}
	return dec
}

// finalizeDelayedQualityRecheckDecision stamps QualityRecheckedAt in postInspect
// when a full_cache sweep inspects a recently cached item after its delayed
// quality window has elapsed, avoiding a redundant quality_recheck probe (#297).
func (b *Backend) finalizeDelayedQualityRecheckDecision(meta library.ItemMetadata, queueOrigin string, eligible bool, dec cachedInspectDecision) cachedInspectDecision {
	if b == nil || !eligible || queueOrigin != QueueOriginFullCache {
		return dec
	}
	if dec.action != inspectSkipNoOp && dec.action != inspectConflict {
		return dec
	}
	now := b.currentQualityRecheckNow()
	if !shouldStampQualityRecheckedAt(meta, now) {
		return dec
	}
	itemKey := strings.TrimSpace(meta.ItemKey)
	if itemKey == "" {
		return dec
	}
	origPost := dec.postInspect
	dec.postInspectRefreezeOnly = (origPost == nil || dec.postInspectRefreezeOnly)
	dec.postInspect = func() {
		if origPost != nil {
			origPost()
		}
		b.stampQualityRecheckedAtIfDue(itemKey, now)
	}
	return dec
}

func hasValidLocalCache(meta library.ItemMetadata) bool {
	if meta.Status == "complete" {
		return true
	}
	return hasValidLocalMedia(meta)
}

func hasValidLocalMedia(meta library.ItemMetadata) bool {
	for _, p := range meta.Parts {
		if strings.TrimSpace(p.File) != "" {
			return true
		}
	}
	if meta.DouyinVideo != nil && strings.TrimSpace(meta.DouyinVideo.File) != "" {
		return true
	}
	for _, np := range meta.NotePages {
		if strings.TrimSpace(np.Image) != "" || strings.TrimSpace(np.Video) != "" || strings.TrimSpace(np.Motion) != "" {
			return true
		}
	}
	for _, m := range meta.Media {
		if m.Role == "video" || m.Role == "image" || m.Role == "motion" {
			if strings.TrimSpace(m.Path) != "" {
				return true
			}
		}
	}
	return false
}

func hasSnapshotMedia(meta library.ItemMetadata, relPath string) bool {
	for _, m := range meta.Media {
		if m.Path == relPath {
			return true
		}
	}
	return false
}

func countMediaByRole(files []library.MediaFile, role string) int {
	n := 0
	for _, f := range files {
		if f.Role == role {
			n++
		}
	}
	return n
}

func absInt(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

func durationDiffExceeds(localSec, remoteSec int) bool {
	if localSec <= 0 || remoteSec <= 0 {
		return false
	}
	tol := max(2, int(float64(localSec)*0.03+0.5))
	return absInt(localSec-remoteSec) > tol
}

func normComparableText(s string) string {
	return download.NormalizeConflictText(s)
}

func substantiveTextChanged(localText, remoteText string) bool {
	return normComparableText(localText) != normComparableText(remoteText)
}

func metaVideoMediaID(meta library.ItemMetadata) string {
	return library.SingleVideoMediaID(meta)
}

func prepareMetaWithDerivedMediaIDs(meta library.ItemMetadata) (library.ItemMetadata, bool) {
	if !library.IsMediaIDProtectedSite(meta.Site) {
		return meta, false
	}
	cp := meta
	if len(meta.AssetIDs) > 0 {
		cp.AssetIDs = append([]string(nil), meta.AssetIDs...)
	}
	if meta.DouyinVideo != nil {
		dv := *meta.DouyinVideo
		cp.DouyinVideo = &dv
	}
	if len(meta.NotePages) > 0 {
		cp.NotePages = make([]library.NotePageRecord, len(meta.NotePages))
		for i, np := range meta.NotePages {
			if np.VideoInfo != nil {
				vi := *np.VideoInfo
				np.VideoInfo = &vi
			}
			cp.NotePages[i] = np
		}
	}
	changed, _ := library.DeriveMissingMediaIDsFromDiskIfMissing(&cp)
	return cp, changed
}

func (b *Backend) persistOfflineDerivedMediaIDs(siteID site.ID, itemKey string) {
	if b == nil || b.lib == nil || strings.TrimSpace(itemKey) == "" {
		return
	}
	fresh, ok, gErr := b.lib.GetItem(itemKey)
	if gErr != nil || !ok || strings.TrimSpace(fresh.ItemDir) == "" {
		return
	}
	changed, _ := library.DeriveMissingMediaIDsFromDiskIfMissing(&fresh)
	if !changed {
		return
	}
	if _, sErr := b.lib.SaveItemMetadataOnly(fresh.ItemDir, fresh); sErr == nil && b.events != nil {
		b.events.PublishSite(EventLibraryChanged, string(siteID), itemKey)
	}
}

func normalizeStoredNotePageKind(kind string, isGIF bool) string {
	k := strings.ToLower(strings.TrimSpace(kind))
	if isGIF || k == "gif" || k == "animated_gif" {
		return "gif"
	}
	switch k {
	case "live_photo", "motion":
		return "motion"
	case "video":
		return "video"
	case "unknown":
		return "unknown"
	default:
		return "image"
	}
}

func summarizeLocalItem(meta library.ItemMetadata) string {
	switch {
	case meta.Site == "bilibili" && meta.Kind == "video":
		if len(meta.Parts) == 0 {
			return "本地已缓存投稿视频"
		}
		var labels []string
		for i, p := range meta.Parts {
			if i >= 3 {
				labels = append(labels, fmt.Sprintf("等共 %dP", len(meta.Parts)))
				break
			}
			q := firstNonEmpty(p.Video.QualityName, bilibili.QualityName(p.Video.Quality))
			labels = append(labels, fmt.Sprintf("P%02d %s", p.Page, q))
		}
		return fmt.Sprintf("共 %dP（%s）", len(meta.Parts), strings.Join(labels, "、"))

	case meta.DouyinVideo != nil && len(meta.NotePages) == 0:
		q := firstNonEmpty(meta.DouyinVideo.QualityName, meta.DouyinVideo.Gear, "视频")
		if meta.Duration > 0 {
			return fmt.Sprintf("单段视频（%s，时长 %d 秒）", q, meta.Duration)
		}
		return fmt.Sprintf("单段视频（%s）", q)

	case len(meta.NotePages) > 0:
		var imgs, motions, vids int
		for _, pg := range meta.NotePages {
			switch normalizeStoredNotePageKind(pg.Kind, pg.GIF) {
			case "motion":
				motions++
			case "video":
				vids++
			default:
				imgs++
			}
		}
		var segs []string
		if imgs > 0 {
			segs = append(segs, fmt.Sprintf("%d 张图片", imgs))
		}
		if motions > 0 {
			segs = append(segs, fmt.Sprintf("%d 张实况", motions))
		}
		if vids > 0 {
			segs = append(segs, fmt.Sprintf("%d 段视频", vids))
		}
		return fmt.Sprintf("共 %d 项媒体（%s）", len(meta.NotePages), strings.Join(segs, "、"))

	case meta.Site == "bilibili" && meta.Kind == "dynamic":
		imgs := countMediaByRole(meta.Media, "image")
		dedupVideos, _ := library.DedupeVideoRefs(meta.Videos)
		if imgs > 0 || len(dedupVideos) > 0 {
			return fmt.Sprintf("动态附件（%d 张图片、%d 个关联视频）", imgs, len(dedupVideos))
		}
		return "纯文字动态"
	}
	return "本地已缓存版本"
}

type postInspectQueue struct {
	actions []func()
}

func (q *postInspectQueue) add(fn func()) {
	if fn != nil {
		q.actions = append(q.actions, fn)
	}
}

func (q *postInspectQueue) apply(dec cachedInspectDecision) cachedInspectDecision {
	if len(q.actions) == 1 {
		dec.postInspect = q.actions[0]
	} else if len(q.actions) > 1 {
		fns := q.actions
		dec.postInspect = func() {
			for _, fn := range fns {
				fn()
			}
		}
	}
	return dec
}

var (
	evalFallbackWeiboAdapter = sync.OnceValue(func() *weibo.Adapter {
		return weibo.NewAdapter(weibo.NewClient(weibo.ClientOptions{AllowLocalhost: true}))
	})
	evalFallbackXAdapter = sync.OnceValue(func() *x.Adapter {
		return x.NewAdapter(nil)
	})
)

func (b *Backend) conflictDecisionFromWorkReport(
	siteID site.ID,
	meta library.ItemMetadata,
	report download.WorkDiffReport,
	originTag, targetID, authorUID, authorName, title string,
	via *library.ItemVia,
) cachedInspectDecision {
	var notice download.ConflictNotice
	if report.Conflict != nil {
		notice = *report.Conflict
	}
	if via == nil && meta.Via != nil {
		cp := *meta.Via
		via = &cp
	}
	dec := cachedInspectDecision{
		action: inspectConflict,
		conflict: cacheConflictRecord{
			ItemKey:           firstNonEmpty(meta.ItemKey, notice.ItemKey),
			Site:              string(siteID),
			Kind:              firstNonEmpty(meta.Kind, notice.Kind),
			TargetID:          firstNonEmpty(targetID, notice.TargetID),
			AuthorUID:         firstNonEmpty(authorUID, notice.AuthorUID, itemAuthorUIDString(meta)),
			AuthorName:        firstNonEmpty(authorName, notice.AuthorName, meta.Author.Name),
			Title:             firstNonEmpty(title, notice.Title, meta.Title, targetID),
			Origin:            firstNonEmpty(originTag, notice.Origin, "cache_queue"),
			ReasonKind:        notice.ReasonKind,
			LocalSummary:      summarizeLocalItem(meta),
			RemoteSummary:     notice.RemoteSummary,
			RemoteFingerprint: firstNonEmpty(notice.RemoteFingerprint, report.RemoteFingerprint),
			Via:               via,
		},
	}
	if report.DerivedLocalMediaIDs && b != nil && b.lib != nil && strings.TrimSpace(meta.ItemKey) != "" {
		itemKeyCopy := meta.ItemKey
		dec.postInspect = func() {
			b.persistOfflineDerivedMediaIDs(siteID, itemKeyCopy)
		}
	}
	return dec
}

func hasMediaRole(media []library.MediaFile, role string) bool {
	for _, m := range media {
		if strings.EqualFold(strings.TrimSpace(m.Role), role) && strings.TrimSpace(m.Path) != "" {
			return true
		}
	}
	return false
}

func findMediaRoleFile(media []library.MediaFile, role string) (library.MediaFile, bool) {
	for _, m := range media {
		if strings.EqualFold(strings.TrimSpace(m.Role), role) && strings.TrimSpace(m.Path) != "" {
			return m, true
		}
	}
	return library.MediaFile{}, false
}

func findMediaPathFile(media []library.MediaFile, rel string) (library.MediaFile, bool) {
	for _, m := range media {
		if m.Path == rel {
			return m, true
		}
	}
	return library.MediaFile{}, false
}

// verifiedItemDirCache validates an item directory lazily at most once per item
// via library.ValidateItemDirRead (3s ancestor cache strictly above itemDir,
// fresh check on itemDir itself) so multi-image read-only inspections execute
// O(items) directory-link checks instead of O(images * path_depth).
type verifiedItemDirCache struct {
	rawDir   string
	checked  bool
	verified string
	err      error
}

func (c *verifiedItemDirCache) ensureVerified() (string, error) {
	if c == nil || strings.TrimSpace(c.rawDir) == "" {
		return "", fmt.Errorf("library: empty item directory")
	}
	if !c.checked {
		c.checked = true
		c.verified, c.err = library.ValidateItemDirRead(c.rawDir)
	}
	return c.verified, c.err
}

func (c *verifiedItemDirCache) resolveRead(relPath string) (string, error) {
	verified, err := c.ensureVerified()
	if err != nil {
		return "", err
	}
	return library.ResolveVerifiedItemPathRead(verified, relPath)
}

func minPositiveIntService(a, b int) int {
	if a <= 0 {
		return b
	}
	if b <= 0 || a < b {
		return a
	}
	return b
}

func siteLinksToLibraryLinks(in []site.TextLink) []library.ItemLink {
	if len(in) == 0 {
		return nil
	}
	raw := make([]library.ItemLink, 0, len(in))
	for _, l := range in {
		raw = append(raw, library.ItemLink{Label: l.Label, URL: l.URL})
	}
	return library.SanitizeItemLinks(raw)
}

func buildLibraryReplyTarget(rt *site.ReplyTarget, siteID string) *library.ItemReplyTarget {
	if rt == nil {
		return nil
	}
	return library.SanitizeItemReplyTarget(&library.ItemReplyTarget{
		StatusID:   rt.StatusID,
		UserID:     rt.UserID,
		ScreenName: rt.ScreenName,
	}, siteID)
}

func buildLibraryOriginFromNested(n *site.NestedOriginSummary) *library.ItemOrigin {
	if n == nil {
		return nil
	}
	var card *library.ItemRichCard
	if n.Card != nil {
		card = &library.ItemRichCard{
			Kind:  n.Card.Kind,
			Label: n.Card.Label,
			Title: n.Card.Title,
			Desc:  n.Card.Desc,
			URL:   n.Card.URL,
		}
	}
	return &library.ItemOrigin{
		Site:         string(n.Site),
		ID:           n.ID,
		CanonicalURL: n.CanonicalURL,
		Author: library.ItemAuthor{
			Site:     string(n.Site),
			UID:      n.AuthorUID,
			UniqueID: n.AuthorUniqueID,
			Name:     n.AuthorName,
			Face:     n.AuthorFace,
		},
		PubTs:             n.PubTs,
		Text:              n.Text,
		Links:             siteLinksToLibraryLinks(n.Links),
		Card:              card,
		InReplyTo:         buildLibraryReplyTarget(n.InReplyTo, string(n.Site)),
		Unavailable:       n.Unavailable,
		UnavailableReason: n.UnavailableReason,
	}
}

func strconvFormatPosInt64(v int64) string {
	if v <= 0 {
		return ""
	}
	return strconv.FormatInt(v, 10)
}

func firstPositiveInt(vals ...int) int {
	for _, v := range vals {
		if v > 0 {
			return v
		}
	}
	return 0
}

func latestCheckedTime(vals ...string) time.Time {
	var best time.Time
	for _, raw := range vals {
		if t, err := time.Parse(time.RFC3339, strings.TrimSpace(raw)); err == nil {
			if best.IsZero() || t.After(best) {
				best = t
			}
		}
	}
	return best
}
