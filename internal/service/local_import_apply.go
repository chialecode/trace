package service

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/chialecode/trace/internal/download"
	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/site"
	"github.com/chialecode/trace/internal/storage"
	"github.com/chialecode/trace/internal/transfer"
)

var (
	reSRTTimestampLine = regexp.MustCompile(`^(\d{1,2}:)?\d{2}:\d{2}[,.]\d{3}\s*-->\s*(\d{1,2}:)?\d{2}:\d{2}[,.]\d{3}(?:[ \t].*)?$`)
	reSRTTimeToken     = regexp.MustCompile(`(\d{1,2}:)?(\d{2}):(\d{2})[,.](\d{3})`)
	reDigitsOnly       = regexp.MustCompile(`^\d+$`)
)

// ApplyLocalBilibiliImport stages selected candidates into an isolated temporary
// directory (losslessly relocating moov before mdat, converting video-only .m4s
// into silent progressive MP4, converting .srt to WebVTT while preserving .srt,
// and extracting a cover frame when missing), then imports them atomically into
// the active library via transfer.Scan + transfer.Apply with DeleteSource=false.
// The user's source directory is never modified.
func (b *Backend) ApplyLocalBilibiliImport(
	ctx context.Context,
	plan LocalBilibiliScanPlan,
	opts LocalBilibiliImportOptions,
	progress func(transfer.Progress),
) (LocalBilibiliImportSummary, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return LocalBilibiliImportSummary{}, err
	}
	if progress == nil {
		progress = func(transfer.Progress) {}
	}

	var selectedSet map[string]bool
	if opts.SelectedIDs != nil {
		selectedSet = make(map[string]bool, len(opts.SelectedIDs))
		for _, id := range opts.SelectedIDs {
			selectedSet[id] = true
		}
	}

	var toStage []LocalBilibiliCandidate
	var res LocalBilibiliImportSummary
	for _, cand := range plan.Candidates {
		if !cand.IsImportable() {
			res.Skipped++
			continue
		}
		if selectedSet != nil {
			if !selectedSet[cand.ID] {
				res.Skipped++
				continue
			}
		} else if cand.Status != LocalImportStatusReady || !cand.Selected {
			res.Skipped++
			continue
		}
		toStage = append(toStage, cand)
	}
	if len(toStage) == 0 {
		return res, nil
	}

	stageRoot, err := os.MkdirTemp("", "trace-local-import-*")
	if err != nil {
		return res, fmt.Errorf("创建临时暂存目录失败：%w", err)
	}
	defer os.RemoveAll(stageRoot)

	overrides := normalizeAuthorOverrides(opts.AuthorUIDOverrides)
	extractor := opts.FrameExtractor
	if extractor == nil {
		extractor = b.frameExtractor
	}

	var totalStageBytes int64
	for _, c := range toStage {
		totalStageBytes += c.TotalBytes
	}

	stagedCount := 0
	var stagedBytes int64
	for i, cand := range toStage {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		progress(transfer.Progress{
			Phase:      "stage",
			Done:       i,
			Total:      len(toStage),
			Bytes:      stagedBytes,
			TotalBytes: totalStageBytes,
			Current:    cand.Title,
		})
		stats, err := b.stageOneLocalCandidate(ctx, stageRoot, cand, overrides, extractor)
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return res, err
			}
			res.Errors = append(res.Errors, cand.RelDir+"："+err.Error())
			continue
		}
		stagedCount++
		stagedBytes += cand.TotalBytes
		res.SilentM4SConverted += stats.silentM4S
		res.FastStartRelocated += stats.fastStart
		res.CoversExtracted += stats.coverExtracted
		res.SubtitlesConverted += stats.subtitlesConverted
	}

	if stagedCount == 0 {
		return res, nil
	}

	tPlan, err := transfer.Scan(ctx, stageRoot, b.lib, nil)
	if err != nil {
		return res, err
	}
	tSum, err := transfer.Apply(ctx, tPlan, transfer.Choices{
		AllConflicts: library.MergeKeepLocal,
		DeleteSource: false,
	}, b.lib, func(p transfer.Progress) {
		p.Phase = "copy"
		progress(p)
	})
	res.Imported += tSum.Imported
	res.Supplemented += tSum.Supplemented
	res.Skipped += tSum.Skipped
	res.Files += tSum.Files
	res.Bytes += tSum.Bytes
	if len(tSum.Errors) > 0 {
		res.Errors = append(res.Errors, tSum.Errors...)
	}
	if res.Imported > 0 || res.Supplemented > 0 {
		b.events.Publish(EventLibraryChanged, "local_import")
	}
	return res, err
}

type stageCandidateStats struct {
	silentM4S          int
	fastStart          int
	coverExtracted     int
	subtitlesConverted int
}

func (b *Backend) stageOneLocalCandidate(
	ctx context.Context,
	stageRoot string,
	cand LocalBilibiliCandidate,
	overrides map[string]int64,
	extractor func(ctx context.Context, videoPath, outJPEGPath string, atSec float64) error,
) (stageCandidateStats, error) {
	var stats stageCandidateStats
	if err := library.RejectDirectoryLinks(cand.SourceDir); err != nil {
		return stats, errors.New("源目录含符号链接或目录联接")
	}

	authorUID := strings.TrimSpace(cand.AuthorUID)
	authorMid := cand.AuthorMid
	authorName := strings.TrimSpace(cand.AuthorName)
	if cand.FolderAuthor != "" {
		if ovMid, ok := overrides[strings.TrimSpace(cand.FolderAuthor)]; ok && ovMid > 0 {
			authorMid = ovMid
			authorUID = strconv.FormatInt(ovMid, 10)
			if authorName == "" {
				authorName = cand.FolderAuthor
			}
		}
	}
	if authorUID == "" {
		if authorMid > 0 {
			authorUID = strconv.FormatInt(authorMid, 10)
		} else if cand.FolderAuthor != "" {
			authorUID = syntheticLocalAuthorUID(cand.FolderAuthor)
		} else {
			authorUID = "unknown"
		}
	}
	if authorName == "" {
		if cand.FolderAuthor != "" {
			authorName = cand.FolderAuthor
		} else {
			authorName = "未知 UP 主"
		}
	}
	if err := library.ValidateSafeIDSegment(authorUID); err != nil {
		return stats, fmt.Errorf("作者目录标识无效：%w", err)
	}
	rawID := strings.TrimSpace(cand.RawID)
	if err := library.ValidateSafeIDSegment(rawID); err != nil {
		return stats, fmt.Errorf("视频标识无效：%w", err)
	}

	itemDir := filepath.Join(stageRoot, "bilibili", authorUID, "videos", rawID)
	if err := os.MkdirAll(itemDir, 0o700); err != nil {
		return stats, err
	}
	stagedOK := false
	defer func() {
		if !stagedOK {
			_ = os.RemoveAll(itemDir)
		}
	}()

	var (
		mediaFiles          []library.MediaFile
		partRecords         []library.VideoPartRecord
		expectedPages       []int
		totalDurationSec    float64
		anyPartSilentM4S    bool
		firstStagedVideo    string
		firstStagedDurSec   float64
		hasAnyDanmaku       bool
		coverExtractedOK    bool
		coverExtractAttempt bool
	)

	for _, part := range cand.Parts {
		if err := ctx.Err(); err != nil {
			return stats, err
		}
		if err := verifyRegularNonLinkFile(part.SourcePath); err != nil {
			return stats, fmt.Errorf("读取源文件失败：%w", err)
		}

		videoRel := fmt.Sprintf("P%02d.mp4", part.Page)
		stagedVideoPath := filepath.Join(itemDir, videoRel)

		var summary download.MuxTrackSummary
		var err error
		switch {
		case part.IsSilentM4S:
			summary, err = download.MuxDASHFilesContext(ctx, part.SourcePath, "", stagedVideoPath)
			if err != nil {
				return stats, fmt.Errorf("静音 .m4s 无损封装失败：%w", err)
			}
			stats.silentM4S++
			anyPartSilentM4S = true
		case part.IsFragmented:
			if len(part.Handlers) <= 1 {
				summary, err = download.MuxDASHFilesContext(ctx, part.SourcePath, "", stagedVideoPath)
			} else {
				var raw []byte
				raw, err = os.ReadFile(part.SourcePath)
				if err == nil {
					summary, err = download.DefragmentFMP4Bytes(raw, stagedVideoPath)
				}
			}
			if err != nil {
				return stats, fmt.Errorf("分片视频无损封装失败：%w", err)
			}
			if !hasHandler(summary.Handlers, "soun") {
				anyPartSilentM4S = true
			}
		default:
			if _, _, err = copyAndHashLocalFile(ctx, part.SourcePath, stagedVideoPath); err != nil {
				return stats, fmt.Errorf("复制视频文件失败：%w", err)
			}
			summary, err = download.EnsureSingleMP4Context(ctx, stagedVideoPath, 0)
			if err != nil {
				return stats, fmt.Errorf("MP4 校验与快启优化失败：%w", err)
			}
			if part.NeedsFastStart {
				stats.fastStart++
			}
		}

		if summary.Width == 0 && part.Width > 0 {
			summary.Width = part.Width
		}
		if summary.Height == 0 && part.Height > 0 {
			summary.Height = part.Height
		}

		if firstStagedVideo == "" {
			firstStagedVideo = stagedVideoPath
			firstStagedDurSec = summary.DurationSec
		}

		partDur := int(math.Round(summary.DurationSec))
		if partDur < 0 {
			partDur = 0
		}
		totalDurationSec += summary.DurationSec
		expectedPages = append(expectedPages, part.Page)

		vCodec := primaryVideoFourCC(summary)
		vInfo := library.PartVideoInfo{
			Quality:     0,
			QualityName: localVideoQualityLabel(summary.Width, summary.Height) + " (本地导入)",
			CodecID:     bilibiliCodecIDFromFourCC(vCodec),
			Codecs:      vCodec,
			Width:       summary.Width,
			Height:      summary.Height,
		}
		aInfo := library.PartAudioInfo{
			Quality: 0,
			Name:    localAudioDisplayName(summary),
		}

		partRec := library.VideoPartRecord{
			CID:       0,
			Page:      part.Page,
			Title:     firstNonEmpty(part.Title, cand.Title, fmt.Sprintf("P%d", part.Page)),
			Duration:  partDur,
			File:      videoRel,
			Video:     vInfo,
			Audio:     aInfo,
			Available: library.PartAvailableInfo{},
		}

		mediaFiles = append(mediaFiles, library.MediaFile{
			Role:     "video",
			Path:     videoRel,
			Bytes:    summary.FileBytes,
			SHA256:   summary.SHA256,
			Width:    summary.Width,
			Height:   summary.Height,
			Duration: partDur,
		})

		// Stage subtitles for this part (.srt converted losslessly to WebVTT + .srt preserved).
		if len(part.Subtitles) > 0 {
			subMedia, subPaths, subTracks, convCount, sErr := stagePartSubtitles(ctx, itemDir, part.Page, part.Subtitles)
			if sErr != nil {
				return stats, sErr
			}
			if len(subPaths) > 0 {
				partRec.Subtitles = subPaths
				partRec.SubtitleTracks = subTracks
				partRec.SubtitleState = "saved"
				for _, tr := range subTracks {
					if tr.AI {
						partRec.SubtitleIncludesAI = true
						break
					}
				}
				mediaFiles = append(mediaFiles, subMedia...)
				stats.subtitlesConverted += convCount
			}
		}

		// Stage danmaku XML if present.
		if part.DanmakuPath != "" {
			if err := verifyRegularNonLinkFile(part.DanmakuPath); err == nil {
				dmRel := fmt.Sprintf("P%02d.danmaku.xml", part.Page)
				dmBytes, dmSHA, cErr := copyAndHashLocalFile(ctx, part.DanmakuPath, filepath.Join(itemDir, dmRel))
				if cErr != nil {
					return stats, fmt.Errorf("复制弹幕文件失败：%w", cErr)
				}
				partRec.Danmaku = dmRel
				partRec.DanmakuState = "saved"
				hasAnyDanmaku = true
				mediaFiles = append(mediaFiles, library.MediaFile{
					Role:   "danmaku",
					Path:   dmRel,
					Bytes:  dmBytes,
					SHA256: dmSHA,
				})
			}
		}

		partRecords = append(partRecords, partRec)
	}

	// Stage cover image (existing cover file preferred; fallback to injected FrameExtractor).
	var coverMedia *library.MediaFile
	if cand.CoverSourcePath != "" {
		if err := verifyRegularNonLinkFile(cand.CoverSourcePath); err == nil {
			ext, sniffErr := site.SniffImageExtensionFile(cand.CoverSourcePath, "")
			if sniffErr == nil && ext != "" {
				coverRel := "cover" + ext
				coverDst := filepath.Join(itemDir, coverRel)
				cBytes, cSHA, cErr := copyAndHashLocalFile(ctx, cand.CoverSourcePath, coverDst)
				if cErr != nil {
					return stats, fmt.Errorf("复制封面文件失败：%w", cErr)
				}
				cw, ch := cand.CoverWidth, cand.CoverHeight
				if cw <= 0 || ch <= 0 {
					cw, ch = decodeLocalImageDims(coverDst)
				}
				coverMedia = &library.MediaFile{
					Role:   "cover",
					Path:   coverRel,
					Bytes:  cBytes,
					SHA256: cSHA,
					Width:  cw,
					Height: ch,
				}
			}
		}
	}
	if coverMedia == nil && firstStagedVideo != "" {
		coverExtractAttempt = true
		if extractor != nil {
			atSec := math.Min(firstStagedDurSec*0.1, 3.0)
			if firstStagedDurSec <= 1.0 {
				atSec = 0
			}
			coverDst := filepath.Join(itemDir, "cover.jpg")
			if err := extractor(ctx, firstStagedVideo, coverDst, atSec); err == nil {
				if _, sniffErr := site.SniffImageExtensionFile(coverDst, ""); sniffErr == nil {
					if cBytes, cSHA, hErr := hashLocalFile(ctx, coverDst); hErr == nil && cBytes > 0 {
						cw, ch := decodeLocalImageDims(coverDst)
						coverMedia = &library.MediaFile{
							Role:   "cover",
							Path:   "cover.jpg",
							Bytes:  cBytes,
							SHA256: cSHA,
							Width:  cw,
							Height: ch,
						}
						coverExtractedOK = true
						stats.coverExtracted++
					} else {
						_ = os.Remove(coverDst)
					}
				} else {
					_ = os.Remove(coverDst)
				}
			} else {
				_ = os.Remove(coverDst)
			}
		}
	}
	if coverMedia != nil {
		mediaFiles = append([]library.MediaFile{*coverMedia}, mediaFiles...)
	}

	// Record transparent ignoredMissing notes without triggering yellow dot warnings.
	var ignoredMissing []library.MissingRecord
	if anyPartSilentM4S {
		ignoredMissing = append(ignoredMissing, library.MissingRecord{
			Item:   "audio",
			Reason: "原本地文件仅存视频流（.m4s），已无损封装为静音 MP4",
		})
	}
	if coverExtractAttempt {
		if coverExtractedOK {
			ignoredMissing = append(ignoredMissing, library.MissingRecord{
				Item:   "cover",
				Reason: "原本地目录缺封面，已从视频首段抽帧生成",
			})
		} else {
			ignoredMissing = append(ignoredMissing, library.MissingRecord{
				Item:   "cover",
				Reason: "原本地目录缺封面",
			})
		}
	}
	if cand.IDKind == "synthetic_hash" {
		reason := "本地视频目录导入（无原站 BV 号、简介与弹幕）"
		if hasAnyDanmaku {
			reason = "本地视频目录导入（无原站 BV 号与简介）"
		}
		ignoredMissing = append(ignoredMissing, library.MissingRecord{
			Item:   "metadata",
			Reason: reason,
		})
	}

	itemURL := ""
	if cand.IDKind != "synthetic_hash" {
		itemURL = "https://www.bilibili.com/video/" + rawID
	}

	meta := library.ItemMetadata{
		Version:  1,
		ID:       "video:" + rawID,
		Site:     "bilibili",
		Kind:     "video",
		Status:   "complete",
		Title:    firstNonEmpty(cand.Title, rawID),
		Desc:     cand.Desc,
		URL:      itemURL,
		PubTs:    cand.PubTs,
		CachedAt: time.Now().UTC().Format(time.RFC3339),
		Duration: int(math.Round(totalDurationSec)),
		Author: library.ItemAuthor{
			Site: "bilibili",
			UID:  authorUID,
			Mid:  authorMid,
			Name: authorName,
		},
		Media:                  mediaFiles,
		Parts:                  partRecords,
		ExpectedPages:          expectedPages,
		IgnoredMissing:         ignoredMissing,
		SkipAutoRecheck:        true,
		SkipAutoRecheckVersion: library.SiteCacheStandardVersion("bilibili", "video"),
		DirectCached:           true,
		CacheStandardVersion:   0,
	}

	rawManifest, err := library.PortableManifest(meta)
	if err != nil {
		return stats, fmt.Errorf("生成 item.json 失败：%w", err)
	}
	if err := storage.WriteFileAtomic(filepath.Join(itemDir, "item.json"), rawManifest, 0o600); err != nil {
		return stats, fmt.Errorf("写入 item.json 失败：%w", err)
	}
	stagedOK = true
	return stats, nil
}

func stagePartSubtitles(
	ctx context.Context,
	itemDir string,
	page int,
	subs []LocalBilibiliSubtitle,
) ([]library.MediaFile, []string, []library.PartSubtitleInfo, int, error) {
	type langPair struct {
		lan  string
		name string
		ai   bool
		vtt  string
		srt  string
	}
	pairs := make(map[string]*langPair, len(subs))
	var order []string
	for _, s := range subs {
		lan := s.Language
		if lan == "" {
			lan = "zh-CN"
		}
		key := strings.ToLower(lan)
		p, ok := pairs[key]
		if !ok {
			p = &langPair{lan: lan, name: s.Name, ai: s.AI}
			pairs[key] = p
			order = append(order, key)
		}
		switch strings.ToLower(s.Ext) {
		case ".vtt":
			if p.vtt == "" {
				p.vtt = s.SourcePath
			}
		case ".srt":
			if p.srt == "" {
				p.srt = s.SourcePath
			}
		}
	}

	var (
		media     []library.MediaFile
		vttPaths  []string
		tracks    []library.PartSubtitleInfo
		converted int
	)

	for _, key := range order {
		if err := ctx.Err(); err != nil {
			return nil, nil, nil, converted, err
		}
		p := pairs[key]
		vttRel := fmt.Sprintf("P%02d.%s.vtt", page, p.lan)
		srtRel := fmt.Sprintf("P%02d.%s.srt", page, p.lan)

		var finalVTT, finalSRT string
		if p.srt != "" && verifyRegularNonLinkFile(p.srt) == nil {
			sBytes, sSHA, err := copyAndHashLocalFile(ctx, p.srt, filepath.Join(itemDir, srtRel))
			if err != nil {
				return nil, nil, nil, converted, fmt.Errorf("复制字幕文件失败：%w", err)
			}
			finalSRT = srtRel
			media = append(media, library.MediaFile{
				Role:   "subtitle",
				Path:   srtRel,
				Bytes:  sBytes,
				SHA256: sSHA,
			})
		}

		if p.vtt != "" && verifyRegularNonLinkFile(p.vtt) == nil {
			vBytes, vSHA, err := copyAndHashLocalFile(ctx, p.vtt, filepath.Join(itemDir, vttRel))
			if err != nil {
				return nil, nil, nil, converted, fmt.Errorf("复制 VTT 字幕失败：%w", err)
			}
			finalVTT = vttRel
			media = append(media, library.MediaFile{
				Role:   "subtitle",
				Path:   vttRel,
				Bytes:  vBytes,
				SHA256: vSHA,
			})
		} else if p.srt != "" && finalSRT != "" {
			rawSRT, err := os.ReadFile(p.srt)
			if err == nil {
				if vttBytes, cErr := convertSRTToWebVTT(rawSRT); cErr == nil && len(vttBytes) > 0 {
					vttDst := filepath.Join(itemDir, vttRel)
					if wErr := storage.WriteFileAtomic(vttDst, vttBytes, 0o600); wErr != nil {
						return nil, nil, nil, converted, fmt.Errorf("写入转换后 VTT 字幕失败：%w", wErr)
					}
					sum := sha256.Sum256(vttBytes)
					finalVTT = vttRel
					converted++
					media = append(media, library.MediaFile{
						Role:   "subtitle",
						Path:   vttRel,
						Bytes:  int64(len(vttBytes)),
						SHA256: hex.EncodeToString(sum[:]),
					})
				}
			}
		}

		if finalVTT != "" {
			vttPaths = append(vttPaths, finalVTT)
			tracks = append(tracks, library.PartSubtitleInfo{
				Language: p.lan,
				Name:     firstNonEmpty(p.name, p.lan),
				AI:       p.ai,
				VTT:      finalVTT,
				SRT:      finalSRT,
			})
		} else if finalSRT != "" {
			tracks = append(tracks, library.PartSubtitleInfo{
				Language: p.lan,
				Name:     firstNonEmpty(p.name, p.lan),
				AI:       p.ai,
				SRT:      finalSRT,
			})
		}
	}
	return media, vttPaths, tracks, converted, nil
}

// convertSRTToWebVTT losslessly converts SubRip (.srt) bytes into WebVTT (.vtt),
// preserving all cue text lines and converting timestamp comma separators to dots.
func convertSRTToWebVTT(raw []byte) ([]byte, error) {
	text := strings.TrimPrefix(string(raw), "\uFEFF")
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")

	var out bytes.Buffer
	out.WriteString("WEBVTT\n\n")

	lines := strings.Split(text, "\n")
	cues := 0
	var block []string
	flushBlock := func() {
		if len(block) == 0 {
			return
		}
		timeIdx := -1
		for i, line := range block {
			if reSRTTimestampLine.MatchString(strings.TrimSpace(line)) {
				timeIdx = i
				break
			}
		}
		if timeIdx >= 0 && timeIdx+1 < len(block) {
			timeLine := normalizeSRTTimeLine(strings.TrimSpace(block[timeIdx]))
			body := block[timeIdx+1:]
			// Skip empty body cues.
			hasText := false
			for _, bl := range body {
				if strings.TrimSpace(bl) != "" {
					hasText = true
					break
				}
			}
			if hasText {
				// Keep non-numeric identifier if present before timestamp line.
				if timeIdx == 1 {
					idLine := strings.TrimSpace(block[0])
					if idLine != "" && !reDigitsOnly.MatchString(idLine) {
						out.WriteString(idLine)
						out.WriteByte('\n')
					}
				}
				out.WriteString(timeLine)
				out.WriteByte('\n')
				for _, bl := range body {
					out.WriteString(bl)
					out.WriteByte('\n')
				}
				out.WriteByte('\n')
				cues++
			}
		}
		block = block[:0]
	}

	for _, line := range lines {
		if strings.TrimSpace(line) == "" {
			flushBlock()
			continue
		}
		block = append(block, line)
	}
	flushBlock()

	if cues == 0 {
		return nil, errors.New("未解析到有效的 SRT 字幕时间轴")
	}
	return out.Bytes(), nil
}

func normalizeSRTTimeLine(line string) string {
	return reSRTTimeToken.ReplaceAllStringFunc(line, func(tok string) string {
		tok = strings.ReplaceAll(tok, ",", ".")
		parts := strings.Split(tok, ":")
		if len(parts) == 3 && len(parts[0]) == 1 {
			return "0" + tok
		}
		return tok
	})
}

func verifyRegularNonLinkFile(path string) error {
	st, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !st.Mode().IsRegular() || library.IsLinkLike(st.Mode()) {
		return errors.New("不是普通文件或包含符号链接")
	}
	return nil
}

func copyAndHashLocalFile(ctx context.Context, src, dst string) (int64, string, error) {
	if err := verifyRegularNonLinkFile(src); err != nil {
		return 0, "", err
	}
	in, err := os.Open(src)
	if err != nil {
		return 0, "", err
	}
	defer in.Close()

	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return 0, "", err
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return 0, "", err
	}
	closed := false
	defer func() {
		if !closed {
			_ = out.Close()
			_ = os.Remove(dst)
		}
	}()

	bw := bufio.NewWriterSize(out, localImportStreamBuf)
	h := sha256.New()
	buf := make([]byte, localImportStreamBuf)
	var written int64
	for {
		if err := ctx.Err(); err != nil {
			return 0, "", err
		}
		n, rerr := in.Read(buf)
		if n > 0 {
			if _, werr := bw.Write(buf[:n]); werr != nil {
				return 0, "", werr
			}
			h.Write(buf[:n])
			written += int64(n)
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return 0, "", rerr
		}
	}
	if err := bw.Flush(); err != nil {
		return 0, "", err
	}
	if err := out.Sync(); err != nil {
		return 0, "", err
	}
	closed = true
	if err := out.Close(); err != nil {
		_ = os.Remove(dst)
		return 0, "", err
	}
	return written, hex.EncodeToString(h.Sum(nil)), nil
}

func hasHandler(handlers []string, want string) bool {
	for _, h := range handlers {
		if h == want {
			return true
		}
	}
	return false
}

func primaryVideoFourCC(s download.MuxTrackSummary) string {
	for i, h := range s.Handlers {
		if h == "vide" && i < len(s.Codecs) {
			return s.Codecs[i]
		}
	}
	for _, c := range s.Codecs {
		switch c {
		case "avc1", "avc3", "hvc1", "hev1", "av01":
			return c
		}
	}
	return ""
}

func bilibiliCodecIDFromFourCC(fourcc string) int {
	switch strings.ToLower(strings.TrimSpace(fourcc)) {
	case "avc1", "avc3":
		return 7
	case "hvc1", "hev1":
		return 12
	case "av01":
		return 13
	default:
		return 0
	}
}

func localVideoQualityLabel(width, height int) string {
	shortSide := min(width, height)
	longSide := max(width, height)
	switch {
	case shortSide >= 2160 || longSide >= 3840:
		return "4K"
	case shortSide >= 1440 || longSide >= 2560:
		return "2K"
	case shortSide >= 1080 || longSide >= 1920:
		return "1080P"
	case shortSide >= 720 || longSide >= 1280:
		return "720P"
	case shortSide >= 480 || longSide >= 854:
		return "480P"
	case shortSide > 0:
		return fmt.Sprintf("%dP", shortSide)
	default:
		return "视频"
	}
}

func localAudioDisplayName(s download.MuxTrackSummary) string {
	if !hasHandler(s.Handlers, "soun") {
		return "无音轨"
	}
	for i, h := range s.Handlers {
		if h == "soun" && i < len(s.Codecs) {
			switch strings.ToLower(s.Codecs[i]) {
			case "mp4a":
				return "AAC"
			case "flac", "fLaC":
				return "FLAC"
			case "ec-3", "ac-3":
				return "杜比音效"
			case "opus":
				return "Opus"
			}
		}
	}
	return "AAC"
}
