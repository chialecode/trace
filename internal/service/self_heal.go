package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/chialecode/trace/internal/download"
	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/site"
)

type swapSelfHealStats struct {
	repaired       int
	restored       int
	adopted        int
	quarantined    int
	stillMissing   int
	protectedStage int
	saveFailed     int
}

type adoptedMediaProbe struct {
	bytes       int64
	sha256      string
	width       int
	height      int
	durationSec float64
	bitrate     int64
	fps         int
	codec       string
}

const (
	swapSelfHealInvalidMediaReason = "本地文件校验无效（已保留原文件）"
	maxSelfHealDecodePixels        = 100_000_000
)

// runStartupSwapRecoveryAndSelfHeal runs offline startup swap recovery on every
// launch and the one-time stock self-heal scan (gated by self-heal.json marker
// "swap_recovery_v1") strictly BEFORE download.Manager starts dispatching, while
// holding the same per-item lock used by download workers.
//
// Invariants:
//   - Strictly offline: zero network requests.
//   - Never deletes user files or unmatched swap leftovers (quarantines into
//     ".trace-quarantine-<ts>-<8hex>/" instead and records a Tasks › 待处理 notice).
//   - Never touches ".trace-stage-*" belonging to active or paused download tasks.
//   - Emits a sanitized diagnostic summary containing counts only (no URLs/IDs/paths).
func (b *Backend) runStartupSwapRecoveryAndSelfHeal() {
	if b == nil || b.lib == nil {
		return
	}
	defer b.lib.SetDeferSwapRecovery(false)

	runFullStockHeal := b.selfHeal != nil && !b.selfHeal.hasMarker(selfHealMarkerSwapV1)
	items, err := b.lib.ListAllItemsMetaOnly()
	if err != nil {
		b.writeLogLine("WARN", "self-heal swap_recovery_v1 skipped: unable to enumerate library index")
		return
	}

	now := time.Now().UTC()
	if b.selfHeal != nil && b.selfHeal.clock != nil {
		now = b.selfHeal.clock.Now().UTC()
	}

	var stats swapSelfHealStats
	for _, meta := range items {
		if strings.TrimSpace(meta.ItemDir) == "" || meta.Status == "recording" {
			continue
		}
		if !runFullStockHeal && !library.HasInterruptedSwapDirs(meta.ItemDir) {
			continue
		}
		b.healSingleItemAtStartup(meta, runFullStockHeal, now, &stats)
	}

	if runFullStockHeal && b.selfHeal != nil {
		summaryCounts := map[string]int{
			"repaired":       stats.repaired,
			"restored":       stats.restored,
			"adopted":        stats.adopted,
			"quarantined":    stats.quarantined,
			"stillMissing":   stats.stillMissing,
			"protectedStage": stats.protectedStage,
		}
		if stats.saveFailed > 0 {
			summaryCounts["saveFailed"] = stats.saveFailed
		}
		_ = b.selfHeal.markCompleted(selfHealMarkerSwapV1, summaryCounts)
	}

	if runFullStockHeal || stats.repaired > 0 || stats.quarantined > 0 || stats.stillMissing > 0 || stats.protectedStage > 0 || stats.saveFailed > 0 {
		if stats.saveFailed > 0 {
			b.writeLogLine("WARN", fmt.Sprintf(
				"self-heal swap_recovery_v1 summary: fullScan=%t repaired=%d restored=%d adopted=%d quarantined=%d stillMissing=%d protectedStages=%d saveFailed=%d",
				runFullStockHeal, stats.repaired, stats.restored, stats.adopted, stats.quarantined, stats.stillMissing, stats.protectedStage, stats.saveFailed,
			))
		} else {
			b.logInfo(fmt.Sprintf(
				"self-heal swap_recovery_v1 summary: fullScan=%t repaired=%d restored=%d adopted=%d quarantined=%d stillMissing=%d protectedStages=%d",
				runFullStockHeal, stats.repaired, stats.restored, stats.adopted, stats.quarantined, stats.stillMissing, stats.protectedStage,
			))
		}
	}
}

func (b *Backend) healSingleItemAtStartup(
	indexed library.ItemMetadata,
	runFullStockHeal bool,
	now time.Time,
	stats *swapSelfHealStats,
) {
	if b.dl != nil {
		unlock, lErr := b.dl.LockItem(context.Background(), indexed.ItemKey)
		if lErr != nil {
			return
		}
		defer unlock()
	}

	meta := indexed
	if fresh, ok, err := b.lib.GetItemMetaOnly(indexed.ItemKey); err == nil && ok {
		meta = fresh
	}
	if strings.TrimSpace(meta.ItemDir) == "" || meta.Status == "recording" {
		return
	}
	// Prefer disk item.json as source of truth when readable.
	if raw, rErr := os.ReadFile(filepath.Join(meta.ItemDir, "item.json")); rErr == nil {
		if diskMeta, pErr := library.ParseItemMetadata(raw); pErr == nil {
			diskMeta.ItemDir = meta.ItemDir
			diskMeta.ItemKey = meta.ItemKey
			diskMeta.RawID = meta.RawID
			meta = diskMeta
		}
	}

	nowStr := now.UTC().Format(time.RFC3339)
	metaChanged := false
	itemRestored := 0
	itemAdopted := 0
	itemStillMissing := 0

	// 1. Recover .trace-prev-* / unowned .trace-stage-* without deleting unmatched files.
	if library.HasInterruptedSwapDirs(meta.ItemDir) {
		var protectFn func(itemDir, stageDir string) bool
		if b.dl != nil {
			protectFn = b.dl.IsStageDirOwnedByTask
		}
		recRes, rErr := library.RecoverInterruptedItemSwapWithOptions(meta.ItemDir, meta, library.SwapRecoveryOptions{
			ProtectStageDir:     protectFn,
			QuarantineUnmatched: true,
			Now:                 now,
		})
		if rErr == nil {
			stats.protectedStage += len(recRes.ProtectedStage)
			if len(recRes.RestoredFiles) > 0 {
				itemRestored += len(recRes.RestoredFiles)
				for _, rel := range recRes.RestoredFiles {
					meta.Missing = removeMissingRecordByItem(meta.Missing, rel)
					meta.RepairRecords = append(meta.RepairRecords, library.ItemRepairRecord{
						At:     nowStr,
						Action: "restored_prev",
						Path:   rel,
						Reason: "启动自愈已从中断替换备份恢复本地文件",
					})
				}
				metaChanged = true
			}
			if len(recRes.Quarantined) > 0 && recRes.QuarantineDir != "" {
				stats.quarantined += len(recRes.Quarantined)
				for _, qRel := range recRes.Quarantined {
					meta.RepairRecords = append(meta.RepairRecords, library.ItemRepairRecord{
						At:     nowStr,
						Action: "quarantined_leftover",
						Path:   qRel,
						Reason: "中断替换残留未匹配文件已移入隔离目录（未删除）",
					})
				}
				metaChanged = true
				if b.selfHeal != nil {
					title := firstNonEmpty(meta.Title, meta.Desc, meta.Text, meta.Kind)
					_, _, _ = b.selfHeal.addQuarantineNotice(QuarantineNoticeDTO{
						ItemKey:       meta.ItemKey,
						Site:          meta.Site,
						Kind:          meta.Kind,
						Title:         title,
						QuarantineDir: recRes.QuarantineDir,
						Files:         recRes.Quarantined,
						Reason:        "检测到上次替换中断残留的未匹配文件，已原样移入条目隔离目录（未删除）",
						Source:        QuarantineNoticeSourceSwapRecovery,
						DetectedAt:    nowStr,
					})
				}
			}
		}
	}

	// 2 & 3. One-time stock self-heal: check manifest-registered files for
	// missing files and SHA-256 mismatches (never run on remote moved-file mode).
	itemHasStillMissing := false
	if runFullStockHeal && !b.lib.AllowMovedFiles() {
		regFiles := library.RegisteredFiles(meta)
		for _, mf := range regFiles {
			liveFull, pErr := library.ResolveItemPath(meta.ItemDir, mf.Path)
			if pErr != nil {
				continue
			}
			info, sErr := os.Lstat(liveFull)
			if os.IsNotExist(sErr) {
				itemHasStillMissing = true
				itemStillMissing++
				meta.Missing = upsertMissingRecord(meta.Missing, mf.Path, library.SwapLostMissingReason)
				meta.Status = "missing_files"
				meta.RepairRecords = append(meta.RepairRecords, library.ItemRepairRecord{
					At:     nowStr,
					Action: "marked_missing",
					Path:   mf.Path,
					Reason: library.SwapLostMissingReason,
				})
				metaChanged = true
				continue
			}
			if sErr != nil || library.IsLinkLike(info.Mode()) || !info.Mode().IsRegular() {
				continue
			}

			actualBytes := info.Size()
			actualSHA, hErr := hashFileSHA256SelfHeal(liveFull)
			if hErr != nil {
				continue
			}
			sizeMismatch := mf.Bytes > 0 && actualBytes != mf.Bytes
			hashMismatch := strings.TrimSpace(mf.SHA256) != "" && !strings.EqualFold(actualSHA, mf.SHA256)
			emptyFile := actualBytes == 0
			if !sizeMismatch && !hashMismatch && !emptyFile {
				continue
			}

			// Formal-path file mismatches manifest: probe validity WITHOUT deleting.
			probe, valid := probeOnDiskMediaForAdopt(context.Background(), meta, mf, liveFull, actualBytes, actualSHA)
			if valid {
				applyAdoptedMediaProbe(&meta, mf.Path, probe)
				meta.Missing = removeMissingRecordByItem(meta.Missing, mf.Path)
				meta.RepairRecords = append(meta.RepairRecords, library.ItemRepairRecord{
					At:     nowStr,
					Action: "adopted_media",
					Path:   mf.Path,
					Reason: "正式位置文件与清单 SHA-256 不符但为完整有效媒体，已按实际内容更新清单",
				})
				itemAdopted++
				metaChanged = true
			} else {
				// Invalid/corrupt media: NEVER delete; record missing truthfully.
				itemHasStillMissing = true
				itemStillMissing++
				meta.Missing = upsertMissingRecord(meta.Missing, mf.Path, swapSelfHealInvalidMediaReason)
				meta.Status = "missing_files"
				meta.RepairRecords = append(meta.RepairRecords, library.ItemRepairRecord{
					At:     nowStr,
					Action: "marked_missing",
					Path:   mf.Path,
					Reason: swapSelfHealInvalidMediaReason,
				})
				metaChanged = true
			}
		}
	}

	if !metaChanged {
		return
	}
	if !itemHasStillMissing && len(meta.Missing) == 0 && meta.Status == "missing_files" {
		meta.Status = "complete"
	}
	if _, saveErr := b.lib.SaveItem(meta.ItemDir, meta); saveErr != nil {
		stats.saveFailed++
		b.writeLogLine("WARN", fmt.Sprintf("self-heal swap_recovery_v1 save item failed (site=%s kind=%s)", meta.Site, meta.Kind))
		return
	}
	stats.restored += itemRestored
	stats.adopted += itemAdopted
	stats.repaired += itemRestored + itemAdopted
	stats.stillMissing += itemStillMissing
}

func hashFileSHA256SelfHeal(fullPath string) (string, error) {
	f, err := os.Open(fullPath)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func upsertMissingRecord(records []library.MissingRecord, itemRel, reason string) []library.MissingRecord {
	norm := strings.ToLower(strings.TrimSpace(filepath.ToSlash(itemRel)))
	for i := range records {
		if strings.ToLower(strings.TrimSpace(filepath.ToSlash(records[i].Item))) == norm {
			if strings.TrimSpace(records[i].Reason) == "" {
				records[i].Reason = reason
			}
			return records
		}
	}
	return append(records, library.MissingRecord{Item: itemRel, Reason: reason})
}

func removeMissingRecordByItem(records []library.MissingRecord, itemRel string) []library.MissingRecord {
	if len(records) == 0 {
		return nil
	}
	norm := strings.ToLower(strings.TrimSpace(filepath.ToSlash(itemRel)))
	out := make([]library.MissingRecord, 0, len(records))
	for _, r := range records {
		if strings.ToLower(strings.TrimSpace(filepath.ToSlash(r.Item))) == norm {
			continue
		}
		out = append(out, r)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func probeOnDiskMediaForAdopt(
	ctx context.Context,
	meta library.ItemMetadata,
	mf library.ManifestFile,
	fullPath string,
	actualBytes int64,
	actualSHA string,
) (adoptedMediaProbe, bool) {
	if actualBytes <= 0 || actualSHA == "" {
		return adoptedMediaProbe{}, false
	}
	role := strings.ToLower(strings.TrimSpace(mf.Role))
	ext := strings.ToLower(filepath.Ext(mf.Path))

	switch {
	case role == "image" || role == "image_nowm" || role == "cover" || role == "edit_image" ||
		ext == ".jpg" || ext == ".jpeg" || ext == ".png" || ext == ".gif" || ext == ".webp" || ext == ".avif" || ext == ".heic":
		return probeImageForAdopt(meta, mf, fullPath, actualBytes, actualSHA)
	case role == "video" || role == "motion" || role == "live_segment" ||
		ext == ".mp4" || ext == ".m4v" || ext == ".mov":
		return probeMP4VideoForAdopt(ctx, fullPath, actualBytes, actualSHA)
	case role == "audio" || ext == ".m4a" || ext == ".mp3" || ext == ".flac" || ext == ".wav" || ext == ".aac":
		return probeAudioForAdopt(ctx, fullPath, ext, actualBytes, actualSHA)
	case role == "danmaku" || ext == ".xml":
		return probeXMLForAdopt(fullPath, actualBytes, actualSHA)
	case role == "subtitle" || ext == ".vtt" || ext == ".srt":
		return probeSubtitleForAdopt(fullPath, ext, actualBytes, actualSHA)
	case role == "snapshot" || ext == ".json":
		return probeJSONForAdopt(fullPath, actualBytes, actualSHA)
	default:
		return adoptedMediaProbe{}, false
	}
}

func probeImageForAdopt(
	meta library.ItemMetadata,
	mf library.ManifestFile,
	fullPath string,
	actualBytes int64,
	actualSHA string,
) (adoptedMediaProbe, bool) {
	// Determine GIF slot strictly from manifest slot semantics (Media[].GIF,
	// NotePages[].GIF / Kind=="gif", or explicit .gif/format=gif source URL),
	// matching image_guard_fallback.go — NEVER from filepath.Ext(mf.Path) alone,
	// so Sina's 480x360/360x480 grayscale placeholder GIF stored as images/01.gif
	// on a non-GIF Weibo slot is properly rejected rather than adopted.
	normPath := strings.ToLower(filepath.ToSlash(strings.TrimSpace(mf.Path)))
	isGIFSlot := false
	requestedURL := ""
	for _, m := range meta.Media {
		if strings.ToLower(filepath.ToSlash(strings.TrimSpace(m.Path))) == normPath {
			if m.GIF {
				isGIFSlot = true
			}
			if requestedURL == "" && strings.TrimSpace(m.Source) != "" {
				requestedURL = strings.TrimSpace(m.Source)
			}
		}
	}
	for _, np := range meta.NotePages {
		if strings.ToLower(filepath.ToSlash(strings.TrimSpace(np.Image))) == normPath ||
			strings.ToLower(filepath.ToSlash(strings.TrimSpace(np.Cover))) == normPath {
			if np.GIF || strings.EqualFold(strings.TrimSpace(np.Kind), "gif") {
				isGIFSlot = true
			}
		}
	}
	if site.URLExplicitlyNamesGIFImage(requestedURL) {
		isGIFSlot = true
	}
	// Apply site-scoped expired-placeholder heuristic (#293) with source URL so
	// both Signal 1 (non-GIF URL returning static GIF) and Signal 3 (Weibo
	// non-GIF slot 480x360/360x480 grayscale placeholder GIF) stay active.
	sniffedExt, _, _, valid := site.ValidateExistingImageFileForSite(site.ID(meta.Site), fullPath, requestedURL, 0, 0, isGIFSlot)
	if !valid {
		return adoptedMediaProbe{}, false
	}
	var w, h int
	switch sniffedExt {
	case ".jpg", ".png", ".gif", ".webp":
		f, err := os.Open(fullPath)
		if err != nil {
			return adoptedMediaProbe{}, false
		}
		defer f.Close()
		cfg, _, err := image.DecodeConfig(f)
		if err != nil || cfg.Width <= 0 || cfg.Height <= 0 || int64(cfg.Width)*int64(cfg.Height) > maxSelfHealDecodePixels {
			return adoptedMediaProbe{}, false
		}
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return adoptedMediaProbe{}, false
		}
		if _, _, err := image.Decode(f); err != nil {
			return adoptedMediaProbe{}, false
		}
		w, h = cfg.Width, cfg.Height
	default:
		// AVIF / HEIC: stdlib does not decode full pixels; accept validated header + optional dims.
		if dw, dh, ok := download.DecodeImageDimensions(fullPath); ok {
			w, h = dw, dh
		}
	}
	return adoptedMediaProbe{
		bytes:  actualBytes,
		sha256: actualSHA,
		width:  w,
		height: h,
	}, true
}

func probeMP4VideoForAdopt(ctx context.Context, fullPath string, actualBytes int64, actualSHA string) (adoptedMediaProbe, bool) {
	summary, err := download.InspectMP4StructureContext(ctx, fullPath)
	if err != nil || summary.FileBytes <= 0 || summary.DurationSec <= 0 {
		return adoptedMediaProbe{}, false
	}
	if !slices.Contains(summary.Handlers, "vide") {
		return adoptedMediaProbe{}, false
	}
	for _, c := range summary.Codecs {
		lc := strings.ToLower(strings.TrimSpace(c))
		if lc == "encv" || lc == "enca" || lc == "sinf" {
			return adoptedMediaProbe{}, false
		}
	}
	return adoptedMediaProbe{
		bytes:       actualBytes,
		sha256:      actualSHA,
		width:       summary.Width,
		height:      summary.Height,
		durationSec: summary.DurationSec,
		bitrate:     summary.Bitrate,
		fps:         summary.FPS,
		codec:       canonicalMP4VideoCodec(summary.Codecs),
	}, true
}

func probeAudioForAdopt(ctx context.Context, fullPath, ext string, actualBytes int64, actualSHA string) (adoptedMediaProbe, bool) {
	if ext == ".m4a" || ext == ".mp4" {
		summary, err := download.InspectMP4StructureContext(ctx, fullPath)
		if err != nil || summary.FileBytes <= 0 || summary.DurationSec <= 0 || !slices.Contains(summary.Handlers, "soun") {
			return adoptedMediaProbe{}, false
		}
		return adoptedMediaProbe{
			bytes:       actualBytes,
			sha256:      actualSHA,
			durationSec: summary.DurationSec,
			bitrate:     summary.Bitrate,
		}, true
	}
	f, err := os.Open(fullPath)
	if err != nil {
		return adoptedMediaProbe{}, false
	}
	defer f.Close()
	var head [16]byte
	n, _ := io.ReadFull(f, head[:])
	if n < 4 {
		return adoptedMediaProbe{}, false
	}
	b := head[:n]
	validHeader := false
	switch ext {
	case ".flac":
		validHeader = bytes.HasPrefix(b, []byte("fLaC"))
	case ".wav":
		validHeader = n >= 12 && bytes.HasPrefix(b, []byte("RIFF")) && bytes.Equal(b[8:12], []byte("WAVE"))
	case ".mp3":
		validHeader = bytes.HasPrefix(b, []byte("ID3")) || (b[0] == 0xFF && (b[1]&0xE0) == 0xE0)
	case ".aac":
		validHeader = b[0] == 0xFF && (b[1]&0xF0) == 0xF0
	}
	if !validHeader {
		return adoptedMediaProbe{}, false
	}
	return adoptedMediaProbe{bytes: actualBytes, sha256: actualSHA}, true
}

func probeXMLForAdopt(fullPath string, actualBytes int64, actualSHA string) (adoptedMediaProbe, bool) {
	f, err := os.Open(fullPath)
	if err != nil {
		return adoptedMediaProbe{}, false
	}
	defer f.Close()
	dec := xml.NewDecoder(f)
	sawElement := false
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return adoptedMediaProbe{}, false
		}
		if _, ok := tok.(xml.StartElement); ok {
			sawElement = true
		}
	}
	if !sawElement {
		return adoptedMediaProbe{}, false
	}
	return adoptedMediaProbe{bytes: actualBytes, sha256: actualSHA}, true
}

func probeSubtitleForAdopt(fullPath, ext string, actualBytes int64, actualSHA string) (adoptedMediaProbe, bool) {
	raw, err := os.ReadFile(fullPath)
	if err != nil || len(raw) == 0 || !utf8.Valid(raw) {
		return adoptedMediaProbe{}, false
	}
	trimmed := strings.TrimSpace(strings.TrimPrefix(string(raw), "\uFEFF"))
	if ext == ".vtt" && !strings.HasPrefix(trimmed, "WEBVTT") {
		return adoptedMediaProbe{}, false
	}
	if ext == ".srt" && !strings.Contains(trimmed, "-->") {
		return adoptedMediaProbe{}, false
	}
	return adoptedMediaProbe{bytes: actualBytes, sha256: actualSHA}, true
}

func probeJSONForAdopt(fullPath string, actualBytes int64, actualSHA string) (adoptedMediaProbe, bool) {
	raw, err := os.ReadFile(fullPath)
	if err != nil || len(raw) == 0 || !json.Valid(raw) {
		return adoptedMediaProbe{}, false
	}
	return adoptedMediaProbe{bytes: actualBytes, sha256: actualSHA}, true
}

func canonicalMP4VideoCodec(codecs []string) string {
	for _, c := range codecs {
		lc := strings.ToLower(strings.TrimSpace(c))
		switch {
		case strings.HasPrefix(lc, "avc"):
			return "avc"
		case strings.HasPrefix(lc, "hev"), strings.HasPrefix(lc, "hvc"):
			return "hevc"
		case strings.HasPrefix(lc, "av01"):
			return "av1"
		}
	}
	return ""
}

func applyAdoptedMediaProbe(meta *library.ItemMetadata, relPath string, probe adoptedMediaProbe) {
	norm := strings.ToLower(filepath.ToSlash(strings.TrimSpace(relPath)))
	durSec := int(math.Round(probe.durationSec))

	for i := range meta.Media {
		if strings.ToLower(filepath.ToSlash(strings.TrimSpace(meta.Media[i].Path))) == norm {
			meta.Media[i].Bytes = probe.bytes
			meta.Media[i].SHA256 = probe.sha256
			if probe.width > 0 {
				meta.Media[i].Width = probe.width
			}
			if probe.height > 0 {
				meta.Media[i].Height = probe.height
			}
			if durSec > 0 {
				meta.Media[i].Duration = durSec
			}
		}
	}
	for i := range meta.Parts {
		if strings.ToLower(filepath.ToSlash(strings.TrimSpace(meta.Parts[i].File))) == norm {
			if probe.width > 0 {
				meta.Parts[i].Video.Width = probe.width
			}
			if probe.height > 0 {
				meta.Parts[i].Video.Height = probe.height
			}
			if probe.bitrate > 0 {
				meta.Parts[i].Video.Bitrate = probe.bitrate
			}
			if probe.fps > 0 {
				meta.Parts[i].Video.FrameRate = strconv.Itoa(probe.fps)
			}
			if probe.codec != "" {
				meta.Parts[i].Video.Codecs = probe.codec
			}
			if durSec > 0 {
				meta.Parts[i].Duration = durSec
			}
		}
	}
	if meta.DouyinVideo != nil && strings.ToLower(filepath.ToSlash(strings.TrimSpace(meta.DouyinVideo.File))) == norm {
		if probe.width > 0 {
			meta.DouyinVideo.Width = probe.width
		}
		if probe.height > 0 {
			meta.DouyinVideo.Height = probe.height
		}
		if probe.bitrate > 0 {
			meta.DouyinVideo.Bitrate = probe.bitrate
		}
		if probe.fps > 0 {
			meta.DouyinVideo.FPS = probe.fps
		}
		if probe.codec != "" {
			meta.DouyinVideo.Codec = probe.codec
		}
	}
	for i := range meta.NotePages {
		np := &meta.NotePages[i]
		matchImage := strings.ToLower(filepath.ToSlash(strings.TrimSpace(np.Image))) == norm
		matchCover := strings.ToLower(filepath.ToSlash(strings.TrimSpace(np.Cover))) == norm
		matchVideo := strings.ToLower(filepath.ToSlash(strings.TrimSpace(np.Video))) == norm
		matchMotion := strings.ToLower(filepath.ToSlash(strings.TrimSpace(np.Motion))) == norm
		matchVideoInfo := np.VideoInfo != nil && strings.ToLower(filepath.ToSlash(strings.TrimSpace(np.VideoInfo.File))) == norm

		// NotePageRecord.Width/Height stores the primary slot's dimensions:
		//   - mixed video page (np.Video != ""): video resolution, NOT cover dims
		//   - live photo page (np.Image != "" && np.Motion != ""): still image dims,
		//     while motion clip dims live in np.VideoInfo
		//   - cover-only page (np.Video == "" && np.Image == ""): cover dims
		if matchImage || (matchCover && strings.TrimSpace(np.Video) == "" && strings.TrimSpace(np.Image) == "") {
			if probe.width > 0 {
				np.Width = probe.width
			}
			if probe.height > 0 {
				np.Height = probe.height
			}
		}
		if matchVideo || matchMotion || matchVideoInfo {
			if matchVideo || ((matchMotion || matchVideoInfo) && strings.TrimSpace(np.Image) == "") {
				if probe.width > 0 {
					np.Width = probe.width
				}
				if probe.height > 0 {
					np.Height = probe.height
				}
			}
			if durSec > 0 {
				np.Duration = durSec
			}
			if np.VideoInfo != nil {
				if probe.width > 0 {
					np.VideoInfo.Width = probe.width
				}
				if probe.height > 0 {
					np.VideoInfo.Height = probe.height
				}
				if probe.bitrate > 0 {
					np.VideoInfo.Bitrate = probe.bitrate
				}
				if probe.fps > 0 {
					np.VideoInfo.FPS = probe.fps
				}
				if probe.codec != "" {
					np.VideoInfo.Codec = probe.codec
				}
			}
		}
	}
	if meta.Live != nil {
		for i := range meta.Live.Segments {
			if strings.ToLower(filepath.ToSlash(strings.TrimSpace(meta.Live.Segments[i].File))) == norm {
				meta.Live.Segments[i].Bytes = probe.bytes
				meta.Live.Segments[i].SHA256 = probe.sha256
				if probe.width > 0 {
					meta.Live.Segments[i].Width = probe.width
				}
				if probe.height > 0 {
					meta.Live.Segments[i].Height = probe.height
				}
				if probe.durationSec > 0 {
					meta.Live.Segments[i].DurationSec = probe.durationSec
				}
				if probe.codec != "" {
					meta.Live.Segments[i].Codec = probe.codec
				}
			}
		}
	}
}
