package download

import (
	"context"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"

	"github.com/Eyevinn/mp4ff/mp4"
)

type diskSample struct {
	sample mp4.Sample
	offset int64
	dts    uint64
}

type diskTrack struct {
	source              *os.File
	file                *mp4.File
	samples             []diskSample
	timescale           uint32
	origin, duration    uint64
	actualSec           float64
	hasDeclaredDuration bool
}

type declaredTrackDuration struct {
	box          string
	sec          float64
	presentation bool
}

func trackKindLabel(handler string) string {
	switch handler {
	case "vide":
		return "视频"
	case "soun":
		return "音频"
	default:
		return handler
	}
}

func isUnknownMP4Duration(version byte, dur uint64) bool {
	if dur == 0 {
		return true
	}
	if version == 0 && dur == math.MaxUint32 {
		return true
	}
	if version == 1 && dur == math.MaxUint64 {
		return true
	}
	return false
}

func emptyEditOffsetSec(trak *mp4.TrakBox, movieTS uint32) float64 {
	if trak == nil || trak.Edts == nil || len(trak.Edts.Elst) == 0 || movieTS == 0 {
		return 0
	}
	var ticks uint64
	for _, elst := range trak.Edts.Elst {
		if elst == nil {
			continue
		}
		for _, e := range elst.Entries {
			if e.MediaTime == -1 && e.SegmentDuration > 0 {
				ticks += e.SegmentDuration
			}
		}
	}
	if ticks == 0 {
		return 0
	}
	return float64(ticks) / float64(movieTS)
}

func sidxDeclaredDurationSec(file *mp4.File) (float64, bool) {
	if file == nil {
		return 0, false
	}
	// Prefer file.Children so multi-segment .m4s files without styp (where mp4ff
	// puts the first sidx in file.Sidxs and subsequent sidx boxes on later
	// file.Segments[i].Sidxs while recording all top-level boxes in Children)
	// never drop trailing sidx durations.
	var sidxs []*mp4.SidxBox
	for _, ch := range file.Children {
		if sb, ok := ch.(*mp4.SidxBox); ok && sb != nil {
			sidxs = append(sidxs, sb)
		}
	}
	if len(sidxs) == 0 {
		for _, sb := range file.Sidxs {
			if sb != nil {
				sidxs = append(sidxs, sb)
			}
		}
	}
	if len(sidxs) == 0 && file.Sidx != nil {
		sidxs = []*mp4.SidxBox{file.Sidx}
	}
	if len(sidxs) == 0 {
		return 0, false
	}
	// Hierarchical or daisy-chained sidx (ISO/IEC 14496-12 §8.16.3): when the
	// first sidx contains any ReferenceType == 1 entry, its SidxRefs (both
	// direct ReferenceType == 0 subsegments and ReferenceType == 1 referenced
	// sidx subtrees) already span the indexed stream; sum all positive
	// SubSegmentDuration entries on first without adding child sidx boxes.
	first := sidxs[0]
	if first != nil && first.Timescale > 0 {
		hasNested := false
		var nestedTotalTicks uint64
		for _, ref := range first.SidxRefs {
			if ref.ReferenceType == 1 {
				hasNested = true
			}
			if ref.SubSegmentDuration > 0 {
				nestedTotalTicks += uint64(ref.SubSegmentDuration)
			}
		}
		if hasNested && nestedTotalTicks > 0 {
			return float64(nestedTotalTicks) / float64(first.Timescale), true
		}
	}
	var totalSec float64
	found := false
	for _, sidx := range sidxs {
		if sidx == nil || sidx.Timescale == 0 {
			continue
		}
		var ticks uint64
		for _, ref := range sidx.SidxRefs {
			if ref.ReferenceType == 0 && ref.SubSegmentDuration > 0 {
				ticks += uint64(ref.SubSegmentDuration)
			}
		}
		if ticks > 0 {
			totalSec += float64(ticks) / float64(sidx.Timescale)
			found = true
		}
	}
	return totalSec, found
}

func collectSourceDeclaredDurations(file *mp4.File, trak *mp4.TrakBox) []declaredTrackDuration {
	if file == nil || file.Init == nil || file.Init.Moov == nil {
		return nil
	}
	moov := file.Init.Moov
	var movieTS uint32
	if moov.Mvhd != nil {
		movieTS = moov.Mvhd.Timescale
	}
	var out []declaredTrackDuration
	if moov.Mvex != nil && moov.Mvex.Mehd != nil && movieTS > 0 {
		mehd := moov.Mvex.Mehd
		if mehd.FragmentDuration > 0 && !isUnknownMP4Duration(mehd.Version, uint64(mehd.FragmentDuration)) {
			out = append(out, declaredTrackDuration{
				box:          "mehd",
				sec:          float64(mehd.FragmentDuration) / float64(movieTS),
				presentation: true,
			})
		}
	}
	if moov.Mvhd != nil && movieTS > 0 && !isUnknownMP4Duration(moov.Mvhd.Version, moov.Mvhd.Duration) {
		out = append(out, declaredTrackDuration{
			box:          "mvhd",
			sec:          float64(moov.Mvhd.Duration) / float64(movieTS),
			presentation: true,
		})
	}
	if trak != nil && trak.Tkhd != nil && movieTS > 0 && !isUnknownMP4Duration(trak.Tkhd.Version, trak.Tkhd.Duration) {
		out = append(out, declaredTrackDuration{
			box:          "tkhd",
			sec:          float64(trak.Tkhd.Duration) / float64(movieTS),
			presentation: true,
		})
	}
	if trak != nil && trak.Mdia != nil && trak.Mdia.Mdhd != nil && trak.Mdia.Mdhd.Timescale > 0 &&
		!isUnknownMP4Duration(trak.Mdia.Mdhd.Version, trak.Mdia.Mdhd.Duration) {
		out = append(out, declaredTrackDuration{
			box: "mdhd",
			sec: float64(trak.Mdia.Mdhd.Duration) / float64(trak.Mdia.Mdhd.Timescale),
		})
	}
	if sidxSec, ok := sidxDeclaredDurationSec(file); ok && sidxSec > 0 {
		out = append(out, declaredTrackDuration{
			box: "sidx",
			sec: sidxSec,
		})
	}
	return out
}

type diskChunk struct {
	track      *diskTrack
	first, end int
	id         uint32
}

type contextIO struct {
	*os.File
	ctx context.Context
}

func (f contextIO) Read(p []byte) (int, error) {
	if err := f.ctx.Err(); err != nil {
		return 0, err
	}
	return f.File.Read(p)
}
func (f contextIO) Write(p []byte) (int, error) {
	if err := f.ctx.Err(); err != nil {
		return 0, err
	}
	return f.File.Write(p)
}
func (f contextIO) Seek(offset int64, whence int) (int64, error) {
	if err := f.ctx.Err(); err != nil {
		return 0, err
	}
	return f.File.Seek(offset, whence)
}

// MuxDASHFilesContext keeps media on disk. Only sample tables and a fixed copy
// buffer are in memory, including when input/output offsets require co64.
func MuxDASHFilesContext(ctx context.Context, videoPath, audioPath, outPath string) (MuxTrackSummary, error) {
	return muxDASH(ctx, videoPath, audioPath, outPath, 0)
}

// A positive page duration is provided only on a user-approved retry, after
// checking alternate video streams. Each track must still match its source.
func muxDASH(ctx context.Context, videoPath, audioPath, outPath string, audioTailPageDuration int) (MuxTrackSummary, error) {
	video, err := readDiskTrack(ctx, videoPath, "vide", 1)
	if err != nil {
		return MuxTrackSummary{}, err
	}
	defer video.source.Close()
	tracks := []*diskTrack{video}
	expect := &dashMuxExpectation{
		tables: make(map[string]dashSampleTable),
	}
	if audioPath != "" {
		audio, err := readDiskTrack(ctx, audioPath, "soun", 2)
		if err != nil {
			return MuxTrackSummary{}, err
		}
		defer audio.source.Close()
		tracks = append(tracks, audio)
		expect.hasAudio = true
		longAudio := audio.actualSec > video.actualSec+durationTolerance(audio.actualSec)
		expect.keepAudioTail = longAudio && audioTailPageDuration > 0 && durationMismatch(audio.actualSec, float64(audioTailPageDuration)) == ""
		if longAudio && !expect.keepAudioTail {
			tol := durationTolerance(audio.actualSec)
			return MuxTrackSummary{}, &MP4ValidationError{
				videoSec: video.actualSec, audioSec: audio.actualSec,
				Reason: fmt.Sprintf("DASH 音视频源流时长不一致：视频 %.1f 秒，音频 %.1f 秒，音频长于视频 %.1f 秒，超过允许容差 %.1f 秒",
					video.actualSec, audio.actualSec, audio.actualSec-video.actualSec, tol),
			}
		}
		// Allow legitimately shorter audio only when both source .m4s streams
		// passed full box/sample/header integrity checks and the audio container
		// carries positive declared duration(s) matching its actual sample sum.
		if audio.actualSec > 0 && audio.actualSec < video.actualSec && audio.hasDeclaredDuration {
			expect.allowShortAudio = true
		}
		if video.actualSec-audio.actualSec > durationTolerance(video.actualSec) && !expect.allowShortAudio {
			tol := durationTolerance(video.actualSec)
			return MuxTrackSummary{}, &MP4ValidationError{
				videoSec: video.actualSec, audioSec: audio.actualSec,
				Reason: fmt.Sprintf("DASH 音视频源流时长不一致：视频 %.1f 秒，音频 %.1f 秒，相差 %.1f 秒，超过允许容差 %.1f 秒（音频源流缺少可证实完整性的容器时长声明）",
					video.actualSec, audio.actualSec, video.actualSec-audio.actualSec, tol),
			}
		}
	}
	init := video.file.Init
	var targetMovieTS uint32
	if init.Moov != nil && init.Moov.Mvhd != nil {
		targetMovieTS = init.Moov.Mvhd.Timescale
	}
	// mp4ff pads forward tfdt gaps and aligns later tracks with an empty edit.
	// Compare playback to that timeline, while retaining the source sample sums.
	earliest := float64(video.origin) / float64(video.timescale)
	for _, track := range tracks[1:] {
		earliest = min(earliest, float64(track.origin)/float64(track.timescale))
	}
	var chunks []diskChunk
	for i, track := range tracks {
		trak := track.file.Init.Moov.Traks[0]
		if i > 0 && track.file.Init.Moov.Mvhd != nil {
			rescaleTrackElst(trak, track.file.Init.Moov.Mvhd.Timescale, targetMovieTS)
		}
		// Defragment shifts the media edit by the first tfdt; preserve that origin
		// when synthesizing a new edit list without clobbering an existing elst.
		ensureTrackElst(init.Moov, trak, track.duration, int64(track.origin))
		expect.tables[trak.Mdia.Hdlr.HandlerType] = dashSampleTable{count: len(track.samples), ticks: track.duration, timescale: track.timescale}
		delay := float64(track.origin)/float64(track.timescale) - earliest
		playback := float64(track.duration)/float64(track.timescale) + emptyEditOffsetSec(trak, targetMovieTS) + delay
		if i == 0 {
			expect.videoDurSec = playback
		} else {
			expect.audioDurSec = playback
		}
		if i > 0 {
			init.Moov.AddChild(trak)
			init.Moov.Mvex.AddChild(track.file.Init.Moov.Mvex.Trexs[0])
		}
		first := 0
		for n := 1; n <= len(track.samples); n++ {
			atEnd := n == len(track.samples)
			if !atEnd && track.samples[n].dts-track.samples[first].dts < uint64(track.timescale) && track.samples[n].dts == track.samples[n-1].dts+uint64(track.samples[n-1].sample.Dur) {
				continue
			}
			chunks = append(chunks, diskChunk{track: track, first: first, end: n, id: uint32(i + 1)})
			first = n
		}
	}
	init.Moov.Mvhd.NextTrackID = uint32(len(tracks) + 1)
	sort.SliceStable(chunks, func(i, j int) bool {
		return float64(chunks[i].track.samples[chunks[i].first].dts)/float64(chunks[i].track.timescale) < float64(chunks[j].track.samples[chunks[j].first].dts)/float64(chunks[j].track.timescale)
	})
	combined, err := os.CreateTemp(filepath.Dir(outPath), ".trace-mux-*.part")
	if err != nil {
		return MuxTrackSummary{}, err
	}
	combinedPath := combined.Name()
	writer := contextIO{File: combined, ctx: ctx}
	if err := init.Encode(writer); err != nil {
		_ = combined.Close()
		_ = os.Remove(combinedPath)
		return MuxTrackSummary{}, err
	}
	copyBuffer := make([]byte, 64*1024)
	for i, chunk := range chunks {
		fragment, err := mp4.CreateFragment(uint32(i+1), chunk.id)
		if err != nil {
			_ = combined.Close()
			_ = os.Remove(combinedPath)
			return MuxTrackSummary{}, err
		}
		var payload uint64
		for _, sample := range chunk.track.samples[chunk.first:chunk.end] {
			fragment.AddSample(sample.sample, sample.dts)
			payload += uint64(sample.sample.Size)
		}
		fragment.Mdat.SetLazyDataSize(payload)
		if err := fragment.Encode(writer); err != nil {
			_ = combined.Close()
			_ = os.Remove(combinedPath)
			return MuxTrackSummary{}, err
		}
		for _, sample := range chunk.track.samples[chunk.first:chunk.end] {
			if err := ctx.Err(); err != nil {
				_ = combined.Close()
				_ = os.Remove(combinedPath)
				return MuxTrackSummary{}, err
			}
			if _, err := io.CopyBuffer(writer, io.NewSectionReader(chunk.track.source, sample.offset, int64(sample.sample.Size)), copyBuffer); err != nil {
				_ = combined.Close()
				_ = os.Remove(combinedPath)
				return MuxTrackSummary{}, err
			}
		}
	}
	if err := combined.Sync(); err != nil {
		_ = combined.Close()
		_ = os.Remove(combinedPath)
		return MuxTrackSummary{}, err
	}
	summary, err := writeProgressiveDisk(ctx, combined, combinedPath, outPath, expect)
	if err == nil {
		summary.SourceVideoDurSec = video.actualSec
		if expect.hasAudio {
			summary.SourceAudioDurSec = tracks[1].actualSec
		}
	}
	return summary, err
}

func readDiskTrack(ctx context.Context, path, handler string, id uint32) (*diskTrack, error) {
	source, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	fail := func(err error) (*diskTrack, error) { source.Close(); return nil, err }
	label := trackKindLabel(handler)
	info, err := source.Stat()
	if err != nil {
		return fail(err)
	}
	if info.Size() <= 0 {
		return fail(&MP4ValidationError{Reason: fmt.Sprintf("DASH %s源流文件为空", label)})
	}
	file, err := mp4.DecodeFile(contextIO{File: source, ctx: ctx}, mp4.WithDecodeMode(mp4.DecModeLazyMdat), mp4.WithDecodeFlags(mp4.DecStartOnMoof))
	if err != nil {
		return fail(wrapMP4ValidationErr(ctx, fmt.Sprintf("解析 DASH %s容器失败", label), err))
	}
	if file == nil {
		return fail(&MP4ValidationError{Reason: fmt.Sprintf("解析 DASH %s容器结果为空", label)})
	}
	var declaredBytes uint64
	for _, ch := range file.Children {
		declaredBytes += ch.Size()
	}
	if declaredBytes != uint64(info.Size()) {
		return fail(&MP4ValidationError{
			Reason: fmt.Sprintf("DASH %s源流顶层 box 总长 %d 与文件字节数 %d 不一致", label, declaredBytes, info.Size()),
		})
	}
	if file.Init == nil || file.Init.Moov == nil || file.Init.Moov.Mvhd == nil || file.Init.Moov.Mvhd.Timescale == 0 || len(file.Init.Moov.Traks) != 1 || file.Init.Moov.Mvex == nil || len(file.Init.Moov.Mvex.Trexs) != 1 {
		return fail(&MP4ValidationError{Reason: fmt.Sprintf("DASH %s初始化轨道不完整", label)})
	}
	track := file.Init.Moov.Traks[0]
	if track.Mdia == nil || track.Mdia.Hdlr == nil || track.Mdia.Hdlr.HandlerType != handler || track.Mdia.Mdhd == nil || track.Mdia.Mdhd.Timescale == 0 {
		return fail(&MP4ValidationError{Reason: fmt.Sprintf("DASH %s轨道类型或时基错误", label)})
	}
	setSingleTrackID(file, id)
	result := &diskTrack{source: source, file: file, timescale: track.Mdia.Mdhd.Timescale}
	trex := file.Init.Moov.Mvex.Trexs[0]
	var previousEnd uint64
	var sampleDurSum uint64
	var previousHeader *mp4.MfhdBox
	for _, segment := range file.Segments {
		for _, fragment := range segment.Fragments {
			if fragment.Moof == nil || fragment.Mdat == nil || len(fragment.Moof.Trafs) != 1 {
				return fail(&MP4ValidationError{Reason: fmt.Sprintf("DASH %s媒体片段结构不完整", label)})
			}
			traf := fragment.Moof.Traf
			if traf.Tfhd == nil || traf.Tfdt == nil {
				return fail(&MP4ValidationError{Reason: fmt.Sprintf("DASH %s片段缺少轨道或解码时间", label)})
			}
			dts := traf.Tfdt.BaseMediaDecodeTime()
			header := fragment.Moof.Mfhd
			if dts > previousEnd && previousHeader != nil && header != nil && uint64(header.SequenceNumber) > uint64(previousHeader.SequenceNumber)+1 {
				return fail(&MP4ValidationError{Reason: fmt.Sprintf("DASH %s源流疑似片段缺失：时间戳不连续且片段序号从 %d 跳至 %d", label, previousHeader.SequenceNumber, header.SequenceNumber)})
			}
			previousHeader = header
			base := fragment.Moof.StartPos
			if traf.Tfhd.HasBaseDataOffset() {
				base = traf.Tfhd.BaseDataOffset
			}
			payloadStart, payloadEnd := fragment.Mdat.PayloadAbsoluteOffset(), fragment.Mdat.StartPos+fragment.Mdat.Size()
			offset := int64(payloadStart)
			for _, run := range traf.Truns {
				run.AddSampleDefaultValues(traf.Tfhd, trex)
				if run.HasDataOffset() {
					offset = int64(base) + int64(run.DataOffset)
				}
				for _, sample := range run.Samples {
					if sample.Dur == 0 || sample.Size == 0 || offset < int64(payloadStart) || uint64(offset)+uint64(sample.Size) > payloadEnd {
						return fail(&MP4ValidationError{Reason: fmt.Sprintf("DASH %s样本长度或范围错误", label)})
					}
					if len(result.samples) == 0 {
						result.origin = dts
					}
					if dts < previousEnd {
						return fail(&MP4ValidationError{Reason: fmt.Sprintf("DASH %s解码时间重叠", label)})
					}
					result.samples = append(result.samples, diskSample{sample: sample, offset: offset, dts: dts})
					offset += int64(sample.Size)
					dts += uint64(sample.Dur)
					sampleDurSum += uint64(sample.Dur)
					previousEnd = dts
				}
			}
		}
	}
	if len(result.samples) == 0 {
		return fail(&MP4ValidationError{Reason: fmt.Sprintf("DASH %s媒体没有样本", label)})
	}
	result.duration = previousEnd - result.origin
	actualSampleSec := float64(sampleDurSum) / float64(result.timescale)
	spanSec := float64(result.duration) / float64(result.timescale)
	if spanSec > actualSampleSec {
		gap := spanSec - actualSampleSec
		tol := durationTolerance(spanSec)
		if gap > tol {
			return fail(&MP4ValidationError{
				Reason: fmt.Sprintf("DASH %s源流存在片段缺失：时间跨度 %.1f 秒，实际样本总时长 %.1f 秒，相差 %.1f 秒，超过允许容差 %.1f 秒",
					label, spanSec, actualSampleSec, gap, tol),
			})
		}
	}
	declaredDurs := collectSourceDeclaredDurations(file, track)
	var movieTS uint32
	if file.Init.Moov.Mvhd != nil {
		movieTS = file.Init.Moov.Mvhd.Timescale
	}
	emptyOffsetSec := emptyEditOffsetSec(track, movieTS)
	sampleSumConfirmed := false
	for _, decl := range declaredDurs {
		tol := durationTolerance(decl.sec)
		diff := math.Abs(decl.sec - actualSampleSec)
		if !decl.presentation && diff <= muxSourceTrackToleranceSec {
			sampleSumConfirmed = true
		}
		if decl.presentation && emptyOffsetSec > 0 {
			if altDiff := math.Abs(decl.sec - (actualSampleSec + emptyOffsetSec)); altDiff < diff {
				diff = altDiff
			}
		}
		if diff > tol {
			return fail(&MP4ValidationError{
				Reason: fmt.Sprintf("DASH %s源流疑似截断或时长不完整：容器 %s 声明 %.1f 秒，实际样本时长 %.1f 秒，相差 %.1f 秒，超过允许容差 %.1f 秒",
					label, decl.box, decl.sec, actualSampleSec, diff, tol),
			})
		}
	}
	// Padding can hide multiple missing fragments. Require independent media
	// duration evidence for the cumulative gap, even for small individual gaps.
	if spanSec-actualSampleSec > muxSourceTrackToleranceSec && !sampleSumConfirmed {
		return fail(&MP4ValidationError{Reason: fmt.Sprintf("DASH %s源流疑似片段缺失：时间戳累计间隔 %.3f 秒，缺少匹配样本总时长的媒体声明", label, spanSec-actualSampleSec)})
	}
	result.actualSec = actualSampleSec
	result.hasDeclaredDuration = len(declaredDurs) > 0
	return result, nil
}

// writeProgressiveDisk defragments source into outPath and takes ownership of
// closing and removing sourcePath as soon as defragmentation finishes so peak
// disk usage stays bounded before optional edit-list rewriting.
func writeProgressiveDisk(ctx context.Context, source *os.File, sourcePath, outPath string, expect *dashMuxExpectation) (MuxTrackSummary, error) {
	cleanupSource := func() {
		if source != nil {
			_ = source.Close()
			source = nil
		}
		if sourcePath != "" {
			_ = os.Remove(sourcePath)
			sourcePath = ""
		}
	}
	defer cleanupSource()

	if _, err := source.Seek(0, io.SeekStart); err != nil {
		return MuxTrackSummary{}, err
	}
	reader := contextIO{File: source, ctx: ctx}
	file, err := mp4.DecodeFile(reader, mp4.WithDecodeMode(mp4.DecModeLazyMdat), mp4.WithDecodeFlags(mp4.DecStartOnMoof))
	if err != nil {
		return MuxTrackSummary{}, wrapMP4ValidationErr(ctx, "解析分片 MP4 失败", err)
	}
	out, err := os.CreateTemp(filepath.Dir(outPath), ".trace-progressive-*.part")
	if err != nil {
		return MuxTrackSummary{}, err
	}
	defer os.Remove(out.Name())
	if err := mp4.Defragment(file, reader, contextIO{File: out, ctx: ctx}); err != nil {
		_ = out.Close()
		return MuxTrackSummary{}, wrapMP4ValidationErr(ctx, "MP4 反分片失败", err)
	}
	// Release the combined fragmented staging file before addProgressiveEdits
	// so at most two copies exist on disk instead of three.
	cleanupSource()

	if err := out.Sync(); err != nil {
		_ = out.Close()
		return MuxTrackSummary{}, err
	}
	if err := out.Close(); err != nil {
		return MuxTrackSummary{}, err
	}
	if err := addProgressiveEdits(ctx, out.Name(), expect); err != nil {
		return MuxTrackSummary{}, err
	}
	summary, err := InspectMP4FileContext(ctx, out.Name())
	if err != nil {
		return summary, err
	}
	if err := validateProgressiveOutput(summary, expect); err != nil {
		return summary, err
	}
	if expect != nil {
		summary.ShortAudioVerified = expect.allowShortAudio
		summary.keptAudioTail = expect.keepAudioTail
	}
	if err := os.Rename(out.Name(), outPath); err != nil {
		return summary, err
	}
	return summary, nil
}

// Check the decoded sample table independently of edits, which can hide lost samples.
func validateDASHSampleTables(moov *mp4.MoovBox, tables map[string]dashSampleTable) error {
	for _, trak := range moov.Traks {
		m := trak.Mdia
		if m == nil || m.Hdlr == nil || m.Mdhd == nil || m.Minf == nil || m.Minf.Stbl == nil || m.Minf.Stbl.Stts == nil {
			return &MP4ValidationError{Reason: "合并后的 MP4 缺少轨道样本时间表"}
		}
		want := tables[m.Hdlr.HandlerType]
		stts := m.Minf.Stbl.Stts
		var count, ticks uint64
		for i, n := range stts.SampleCount {
			count += uint64(n)
			ticks += uint64(n) * uint64(stts.SampleTimeDelta[i])
		}
		if count != uint64(want.count) || ticks != want.ticks || m.Mdhd.Timescale != want.timescale {
			return &MP4ValidationError{Reason: fmt.Sprintf("合并后的 MP4 %s 轨样本数或解码时长与源流不一致", m.Hdlr.HandlerType)}
		}
	}
	return nil
}

// Keep required edit lists while moving only metadata. Use co64 for offsets so
// growing moov can never wrap a 32-bit chunk offset near the 4 GiB boundary.
func addProgressiveEdits(ctx context.Context, path string, expect *dashMuxExpectation) error {
	source, err := os.Open(path)
	if err != nil {
		return err
	}
	reader := contextIO{File: source, ctx: ctx}
	file, err := mp4.DecodeFile(reader, mp4.WithDecodeMode(mp4.DecModeLazyMdat))
	if err != nil {
		_ = source.Close()
		return wrapMP4ValidationErr(ctx, "解析合并后的 MP4 失败", err)
	}
	if file.Moov == nil || file.Mdat == nil {
		_ = source.Close()
		return &MP4ValidationError{Reason: "合并后缺少 moov 或 mdat 结构"}
	}
	if expect != nil {
		if err := validateDASHSampleTables(file.Moov, expect.tables); err != nil {
			_ = source.Close()
			return err
		}
	}
	oldSize := file.Moov.Size()
	needsRewrite := false
	for _, track := range file.Moov.Traks {
		if track.Edts == nil || len(track.Edts.Elst) == 0 {
			var mediaDur uint64
			if track.Mdia != nil && track.Mdia.Mdhd != nil {
				mediaDur = track.Mdia.Mdhd.Duration
			}
			if ensureTrackElst(file.Moov, track, mediaDur, 0) {
				needsRewrite = true
			}
		}
	}
	if !needsRewrite {
		return source.Close()
	}
	for _, track := range file.Moov.Traks {
		if track.Mdia == nil || track.Mdia.Minf == nil || track.Mdia.Minf.Stbl == nil {
			continue
		}
		stbl := track.Mdia.Minf.Stbl
		if stbl.Stco != nil {
			co64 := &mp4.Co64Box{Version: stbl.Stco.Version, Flags: stbl.Stco.Flags}
			for _, offset := range stbl.Stco.ChunkOffset {
				co64.ChunkOffset = append(co64.ChunkOffset, uint64(offset))
			}
			for i, child := range stbl.Children {
				if child == stbl.Stco {
					stbl.Children[i] = co64
				}
			}
			stbl.Stco, stbl.Co64 = nil, co64
		}
	}
	delta := file.Moov.Size() - oldSize
	for _, track := range file.Moov.Traks {
		if track.Mdia == nil || track.Mdia.Minf == nil || track.Mdia.Minf.Stbl == nil {
			continue
		}
		if offsets := track.Mdia.Minf.Stbl.Co64; offsets != nil {
			for i := range offsets.ChunkOffset {
				offsets.ChunkOffset[i] += delta
			}
		}
	}
	out, err := os.CreateTemp(filepath.Dir(path), ".trace-edits-*.part")
	if err != nil {
		_ = source.Close()
		return err
	}
	defer os.Remove(out.Name())
	writer := contextIO{File: out, ctx: ctx}
	for _, child := range file.Children {
		if err = child.Encode(writer); err != nil {
			break
		}
		if mdat, ok := child.(*mp4.MdatBox); ok {
			_, err = io.Copy(writer, io.NewSectionReader(source, int64(mdat.PayloadAbsoluteOffset()), int64(mdat.Size()-mdat.HeaderSize())))
			if err != nil {
				break
			}
		}
	}
	closeSource := source.Close()
	if err == nil {
		err = closeSource
	}
	if err == nil {
		err = out.Sync()
	}
	closeOutput := out.Close()
	if err == nil {
		err = closeOutput
	}
	if err != nil {
		return err
	}
	return os.Rename(out.Name(), path)
}

func checkAudioMP4NotEncrypted(parsed *mp4.File, moov *mp4.MoovBox) error {
	for _, ch := range parsed.Children {
		if ch.Type() == "pssh" {
			return &EncryptedMediaError{BoxType: "pssh", Reason: "顶层包含 CENC pssh 加密信息"}
		}
	}
	if moov != nil {
		for _, ch := range moov.Children {
			if ch.Type() == "pssh" {
				return &EncryptedMediaError{BoxType: "pssh", Reason: "moov 包含 CENC pssh 加密信息"}
			}
		}
		for _, trak := range moov.Traks {
			if trak == nil {
				continue
			}
			var trackID uint32
			if trak.Tkhd != nil {
				trackID = trak.Tkhd.TrackID
			}
			if err := checkTrackNotEncrypted(moov, trak, trackID); err != nil {
				return err
			}
		}
	}
	for _, seg := range parsed.Segments {
		for _, frag := range seg.Fragments {
			if frag.Moof == nil {
				continue
			}
			for _, traf := range frag.Moof.Trafs {
				var trackID uint32
				if traf.Tfhd != nil {
					trackID = traf.Tfhd.TrackID
				}
				for _, ch := range traf.Children {
					switch ch.Type() {
					case "senc", "saiz", "saio":
						return &EncryptedMediaError{
							TrackID: trackID,
							BoxType: ch.Type(),
							Reason:  "音频分片包含 CENC 加密索引",
						}
					}
				}
			}
		}
	}
	return nil
}

func hasAudioHandler(handlers []string) bool {
	for _, h := range handlers {
		if h == "soun" {
			return true
		}
	}
	return false
}

func moovHasAudioTrack(moov *mp4.MoovBox) bool {
	if moov == nil {
		return false
	}
	for _, trak := range moov.Traks {
		if trak != nil && trak.Mdia != nil && trak.Mdia.Hdlr != nil && trak.Mdia.Hdlr.HandlerType == "soun" {
			return true
		}
	}
	return false
}

// NeedsAudioM4SDefragment lazily inspects an audio MP4/M4A file on disk and
// reports whether it is still fragmented (contains moof/segments) and therefore
// needs lossless defragmentation via DefragmentAudioM4SContext.
func NeedsAudioM4SDefragment(path string) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return false, err
	}
	if info.Size() <= 0 {
		return false, fmt.Errorf("download: 音频文件为空")
	}
	parsed, err := mp4.DecodeFile(f, mp4.WithDecodeMode(mp4.DecModeLazyMdat), mp4.WithDecodeFlags(mp4.DecStartOnMoof))
	if err != nil || parsed == nil {
		return false, fmt.Errorf("download: 解析音频 MP4 失败: %w", err)
	}
	var declared uint64
	moovIdx, mdatIdx := -1, -1
	hasMoof := false
	for idx, ch := range parsed.Children {
		declared += ch.Size()
		switch ch.Type() {
		case "moov":
			if moovIdx == -1 {
				moovIdx = idx
			}
		case "mdat":
			if mdatIdx == -1 {
				mdatIdx = idx
			}
		case "moof":
			hasMoof = true
		}
	}
	if declared != uint64(info.Size()) {
		return false, fmt.Errorf("download: 音频 MP4 box 长度与文件大小不一致")
	}
	moov := parsed.Moov
	if moov == nil && parsed.Init != nil {
		moov = parsed.Init.Moov
	}
	if err := checkAudioMP4NotEncrypted(parsed, moov); err != nil {
		return false, err
	}
	if !moovHasAudioTrack(moov) {
		return false, fmt.Errorf("download: 音频 MP4 缺少有效的 soun 轨道")
	}
	if parsed.IsFragmented() || hasMoof || len(parsed.Segments) > 0 {
		return true, nil
	}
	if moovIdx >= 0 && mdatIdx > moovIdx {
		return false, nil
	}
	return false, fmt.Errorf("download: 非分片音频 MP4 缺少前置 moov/mdat 结构")
}

// DefragmentAudioM4SContext losslessly converts a fragmented DASH audio .m4s
// file (such as Bilibili Hi-Res FLAC 30251 or Dolby Audio 30250 sidecars) into
// a standard progressive moov-before-mdat .m4a file at outPath using pure-Go
// mp4.Defragment, then verifies at least one soun track, MoovBeforeMdat, and
// positive duration before atomically replacing outPath. Safe for in-place
// conversion (srcPath == outPath) on Windows and idempotent for already
// progressive audio files.
func DefragmentAudioM4SContext(ctx context.Context, srcPath, outPath string) (MuxTrackSummary, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return MuxTrackSummary{}, err
	}
	source, err := os.Open(srcPath)
	if err != nil {
		return MuxTrackSummary{}, err
	}
	sourceClosed := false
	closeSource := func() error {
		if sourceClosed {
			return nil
		}
		sourceClosed = true
		return source.Close()
	}
	defer func() {
		_ = closeSource()
	}()

	info, err := source.Stat()
	if err != nil {
		return MuxTrackSummary{}, err
	}
	if info.Size() <= 0 {
		return MuxTrackSummary{}, &MP4ValidationError{Reason: "音频文件为空"}
	}

	reader := contextIO{File: source, ctx: ctx}
	parsed, err := mp4.DecodeFile(reader, mp4.WithDecodeMode(mp4.DecModeLazyMdat), mp4.WithDecodeFlags(mp4.DecStartOnMoof))
	if err != nil || parsed == nil {
		return MuxTrackSummary{}, wrapMP4ValidationErr(ctx, "解析音频 MP4 失败", err)
	}

	var declared uint64
	moovIdx, mdatIdx := -1, -1
	hasMoof := false
	for idx, ch := range parsed.Children {
		declared += ch.Size()
		switch ch.Type() {
		case "moov":
			if moovIdx == -1 {
				moovIdx = idx
			}
		case "mdat":
			if mdatIdx == -1 {
				mdatIdx = idx
			}
		case "moof":
			hasMoof = true
		}
	}
	if declared != uint64(info.Size()) {
		return MuxTrackSummary{}, &MP4ValidationError{
			Reason: fmt.Sprintf("音频 MP4 顶层 box 总长 %d 与文件字节数 %d 不一致", declared, info.Size()),
		}
	}
	moov := parsed.Moov
	if moov == nil && parsed.Init != nil {
		moov = parsed.Init.Moov
	}
	if err := checkAudioMP4NotEncrypted(parsed, moov); err != nil {
		return MuxTrackSummary{}, err
	}
	if !moovHasAudioTrack(moov) {
		return MuxTrackSummary{}, &MP4ValidationError{Reason: "音频 MP4 缺少有效的 soun 轨道"}
	}

	isFragmented := parsed.IsFragmented() || hasMoof || len(parsed.Segments) > 0
	if !isFragmented {
		if moovIdx < 0 || mdatIdx <= moovIdx {
			return MuxTrackSummary{}, &MP4ValidationError{Reason: "非分片音频 MP4 缺少前置 moov/mdat 结构"}
		}
		if filepath.Clean(srcPath) == filepath.Clean(outPath) {
			if err := closeSource(); err != nil {
				return MuxTrackSummary{}, err
			}
			summary, err := InspectMP4FileContext(ctx, outPath)
			if err != nil {
				return summary, err
			}
			if err := validateAudioProgressiveSummary(summary, false); err != nil {
				return summary, err
			}
			return summary, nil
		}
		if err := os.MkdirAll(filepath.Dir(outPath), 0o700); err != nil {
			return MuxTrackSummary{}, err
		}
		if _, err := source.Seek(0, io.SeekStart); err != nil {
			return MuxTrackSummary{}, err
		}
		out, err := os.CreateTemp(filepath.Dir(outPath), ".trace-audio-defrag-*.part")
		if err != nil {
			return MuxTrackSummary{}, err
		}
		tmpPath := out.Name()
		defer os.Remove(tmpPath)
		if _, err := io.CopyBuffer(contextIO{File: out, ctx: ctx}, reader, make([]byte, 256*1024)); err != nil {
			_ = out.Close()
			return MuxTrackSummary{}, err
		}
		if err := out.Sync(); err != nil {
			_ = out.Close()
			return MuxTrackSummary{}, err
		}
		if err := out.Close(); err != nil {
			return MuxTrackSummary{}, err
		}
		if err := closeSource(); err != nil {
			return MuxTrackSummary{}, err
		}
		summary, err := InspectMP4FileContext(ctx, tmpPath)
		if err != nil {
			return summary, err
		}
		if err := validateAudioProgressiveSummary(summary, false); err != nil {
			return summary, err
		}
		if err := os.Rename(tmpPath, outPath); err != nil {
			return summary, err
		}
		return summary, nil
	}

	if parsed.Init == nil || parsed.Init.Moov == nil || len(parsed.Segments) == 0 {
		return MuxTrackSummary{}, &MP4ValidationError{Reason: "音频分片缺少初始化段或媒体片段"}
	}
	if err := os.MkdirAll(filepath.Dir(outPath), 0o700); err != nil {
		return MuxTrackSummary{}, err
	}
	out, err := os.CreateTemp(filepath.Dir(outPath), ".trace-audio-defrag-*.part")
	if err != nil {
		return MuxTrackSummary{}, err
	}
	tmpPath := out.Name()
	defer os.Remove(tmpPath)

	if err := mp4.Defragment(parsed, reader, contextIO{File: out, ctx: ctx}); err != nil {
		_ = out.Close()
		return MuxTrackSummary{}, wrapMP4ValidationErr(ctx, "音频反分片失败", err)
	}
	if err := out.Sync(); err != nil {
		_ = out.Close()
		return MuxTrackSummary{}, err
	}
	if err := out.Close(); err != nil {
		return MuxTrackSummary{}, err
	}
	// Close source before rename so in-place defragmentation (srcPath == outPath)
	// never fails with a file lock on Windows.
	if err := closeSource(); err != nil {
		return MuxTrackSummary{}, err
	}
	if err := addProgressiveEdits(ctx, tmpPath, nil); err != nil {
		return MuxTrackSummary{}, err
	}
	summary, err := InspectMP4FileContext(ctx, tmpPath)
	if err != nil {
		return summary, err
	}
	if err := validateAudioProgressiveSummary(summary, true); err != nil {
		return summary, err
	}
	if err := os.Rename(tmpPath, outPath); err != nil {
		return summary, err
	}
	return summary, nil
}

func validateAudioProgressiveSummary(summary MuxTrackSummary, defragmented bool) error {
	prefix := "音频 MP4"
	if defragmented {
		prefix = "音频反分片后 MP4"
	}
	switch {
	case !summary.MoovBeforeMdat:
		return &MP4ValidationError{Reason: prefix + "布局错误：moov 未位于 mdat 之前或仍包含分片结构"}
	case !hasAudioHandler(summary.Handlers):
		return &MP4ValidationError{Reason: prefix + "缺少有效音频轨"}
	case summary.DurationSec <= 0:
		return &MP4ValidationError{Reason: prefix + "时长为 0"}
	default:
		return nil
	}
}
