package download

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/mp4ff/aac"
	"github.com/Eyevinn/mp4ff/mp4"
	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/site"
	"trace.invalid/trace/internal/testutil"
)

type synthDeclaredDurOpts struct {
	mvhdSec        float64
	tkhdSec        float64
	mehdSec        float64
	sidxSec        float64
	addZeroLenElst bool
	movieTimescale uint32
	gaps           []float64
	skipSequence   bool
	startSec       float64
}

func buildSynthVideoM4SWithHeaders(t *testing.T, frameCount, fps int, opts synthDeclaredDurOpts) []byte {
	t.Helper()
	sps, _ := hex.DecodeString(synthAVCSPSHex)
	pps, _ := hex.DecodeString(synthAVCPPSHex)
	idr, _ := hex.DecodeString(synthAVCIDRHex)

	sampleData := make([]byte, 4+len(sps)+4+len(pps)+4+len(idr))
	off := 0
	for _, nalu := range [][]byte{sps, pps, idr} {
		binary.BigEndian.PutUint32(sampleData[off:off+4], uint32(len(nalu)))
		copy(sampleData[off+4:off+4+len(nalu)], nalu)
		off += 4 + len(nalu)
	}

	trackTS := uint32(fps * 1000)
	movieTS := opts.movieTimescale
	if movieTS == 0 {
		movieTS = trackTS
	}
	sampleDur := uint32(1000)

	init := mp4.CreateEmptyInit()
	init.Moov.Mvhd.Timescale = movieTS
	if opts.mvhdSec > 0 {
		init.Moov.Mvhd.Duration = uint64(math.Round(opts.mvhdSec * float64(movieTS)))
	}
	vTrak := init.AddEmptyTrack(trackTS, "video", "und")
	if err := vTrak.SetAVCDescriptor("avc1", [][]byte{sps}, [][]byte{pps}, true); err != nil {
		t.Fatalf("SetAVCDescriptor: %v", err)
	}
	if vTrak.Tkhd != nil {
		vTrak.Tkhd.Width = mp4.Fixed32(640 << 16)
		vTrak.Tkhd.Height = mp4.Fixed32(360 << 16)
		if opts.tkhdSec > 0 {
			vTrak.Tkhd.Duration = uint64(math.Round(opts.tkhdSec * float64(movieTS)))
		}
	}
	if opts.mehdSec > 0 {
		init.Moov.Mvex.AddChild(&mp4.MehdBox{
			Version:          0,
			FragmentDuration: int64(math.Round(opts.mehdSec * float64(movieTS))),
		})
	}
	if opts.addZeroLenElst {
		elst := &mp4.ElstBox{
			Entries: []mp4.ElstEntry{{SegmentDuration: 0, MediaTime: 0, MediaRateInteger: 1, MediaRateFraction: 0}},
		}
		edts := &mp4.EdtsBox{Elst: []*mp4.ElstBox{elst}}
		edts.AddChild(elst)
		vTrak.AddChild(edts)
	}

	var buf bytes.Buffer
	if err := init.Encode(&buf); err != nil {
		t.Fatalf("encode video init: %v", err)
	}
	if opts.sidxSec > 0 {
		sidx := &mp4.SidxBox{
			ReferenceID: 1,
			Timescale:   trackTS,
			SidxRefs: []mp4.SidxRef{
				{ReferenceType: 0, SubSegmentDuration: uint32(math.Round(opts.sidxSec * float64(trackTS)))},
			},
		}
		if err := sidx.Encode(&buf); err != nil {
			t.Fatalf("encode video sidx: %v", err)
		}
	}

	syncFlags := mp4.SampleFlags{SampleDependsOn: 2}.Encode()
	dts := uint64(math.Round(opts.startSec * float64(trackTS)))
	fragments := len(opts.gaps) + 1
	for part := 0; part < fragments; part++ {
		seq := uint32(part + 1)
		if part > 0 {
			dts += uint64(math.Round(opts.gaps[part-1] * float64(trackTS)))
			if opts.skipSequence {
				seq++
			}
		}
		frag, err := mp4.CreateFragment(seq, 1)
		testutil.NoError(t, err)
		for i := part * frameCount / fragments; i < (part+1)*frameCount/fragments; i++ {
			frag.AddFullSample(mp4.FullSample{
				Sample:     mp4.Sample{Flags: syncFlags, Dur: sampleDur, Size: uint32(len(sampleData))},
				DecodeTime: dts,
				Data:       sampleData,
			})
			dts += uint64(sampleDur)
		}
		testutil.NoError(t, frag.Encode(&buf))
	}
	return buf.Bytes()
}

func buildSynthAudioM4SWithHeaders(t *testing.T, frameCount int, opts synthDeclaredDurOpts) []byte {
	t.Helper()
	trackTS := uint32(48000)
	movieTS := opts.movieTimescale
	if movieTS == 0 {
		movieTS = trackTS
	}
	sampleDur := uint32(1024)
	aacSilentFrame := []byte{0x21, 0x10, 0x04, 0x60, 0x8c, 0x1c}

	init := mp4.CreateEmptyInit()
	init.Moov.Mvhd.Timescale = movieTS
	if opts.mvhdSec > 0 {
		init.Moov.Mvhd.Duration = uint64(math.Round(opts.mvhdSec * float64(movieTS)))
	}
	aTrak := init.AddEmptyTrack(trackTS, "audio", "und")
	if err := aTrak.SetAACDescriptor(aac.AAClc, int(trackTS)); err != nil {
		t.Fatalf("SetAACDescriptor: %v", err)
	}
	if aTrak.Tkhd != nil && opts.tkhdSec > 0 {
		aTrak.Tkhd.Duration = uint64(math.Round(opts.tkhdSec * float64(movieTS)))
	}
	if opts.mehdSec > 0 {
		init.Moov.Mvex.AddChild(&mp4.MehdBox{
			Version:          0,
			FragmentDuration: int64(math.Round(opts.mehdSec * float64(movieTS))),
		})
	}
	if opts.addZeroLenElst {
		elst := &mp4.ElstBox{
			Entries: []mp4.ElstEntry{{SegmentDuration: 0, MediaTime: 0, MediaRateInteger: 1, MediaRateFraction: 0}},
		}
		edts := &mp4.EdtsBox{Elst: []*mp4.ElstBox{elst}}
		edts.AddChild(elst)
		aTrak.AddChild(edts)
	}

	var buf bytes.Buffer
	if err := init.Encode(&buf); err != nil {
		t.Fatalf("encode audio init: %v", err)
	}
	if opts.sidxSec > 0 {
		sidx := &mp4.SidxBox{
			ReferenceID: 1,
			Timescale:   trackTS,
			SidxRefs: []mp4.SidxRef{
				{ReferenceType: 0, SubSegmentDuration: uint32(math.Round(opts.sidxSec * float64(trackTS)))},
			},
		}
		if err := sidx.Encode(&buf); err != nil {
			t.Fatalf("encode audio sidx: %v", err)
		}
	}

	frag, err := mp4.CreateFragment(1, 1)
	if err != nil {
		t.Fatalf("CreateFragment: %v", err)
	}
	syncFlags := mp4.SampleFlags{SampleDependsOn: 2}.Encode()
	for i := 0; i < frameCount; i++ {
		frag.AddFullSample(mp4.FullSample{
			Sample:     mp4.Sample{Flags: syncFlags, Dur: sampleDur, Size: uint32(len(aacSilentFrame))},
			DecodeTime: uint64(i) * uint64(sampleDur),
			Data:       aacSilentFrame,
		})
	}
	if err := frag.Encode(&buf); err != nil {
		t.Fatalf("encode audio frag: %v", err)
	}
	return buf.Bytes()
}

func assertSchemaChangedMP4Err(t *testing.T, err error, wantSubstrings ...string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error containing %v, got nil", wantSubstrings)
	}
	if !IsMP4ValidationError(err) {
		t.Fatalf("expected IsMP4ValidationError(err)=true, got %T: %v", err, err)
	}
	if got := classifyDownloadError(err); got != site.ErrKindSchemaChanged {
		t.Fatalf("classifyDownloadError(err) = %q, want %q (err=%v)", got, site.ErrKindSchemaChanged, err)
	}
	if got := site.KindOf(err); got != site.ErrKindSchemaChanged {
		t.Fatalf("site.KindOf(err) = %q, want %q (err=%v)", got, site.ErrKindSchemaChanged, err)
	}
	if !site.IsKind(err, site.ErrKindSchemaChanged) {
		t.Fatalf("site.IsKind(err, schema_changed) = false (err=%v)", err)
	}
	msg := err.Error()
	for _, sub := range wantSubstrings {
		if !strings.Contains(msg, sub) {
			t.Errorf("error %q missing expected detail %q", msg, sub)
		}
	}
}

func TestMuxDASHFragmentTimeline(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	src := filepath.Join(dir, "video.m4s")
	data := buildSynthVideoM4SWithHeaders(t, 90377, 50, synthDeclaredDurOpts{gaps: []float64{.82}, mvhdSec: 1808.36, sidxSec: 1807.54})
	testutil.NoError(t, os.WriteFile(src, data, 0o600))
	got, err := MuxDASHFiles(src, "", filepath.Join(dir, "output.mp4"))
	testutil.NoError(t, err)
	if math.Abs(got.SourceVideoDurSec-1807.54) > .001 || math.Abs(got.VideoDurSec-1808.36) > .001 {
		t.Fatalf("unexpected sample or playback duration: %+v", got)
	}
}

func TestMuxDASHDelayedVideoStart(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	video, audio := filepath.Join(dir, "v.m4s"), filepath.Join(dir, "a.m4s")
	testutil.NoError(t, os.WriteFile(video, buildSynthVideoM4SWithHeaders(t, 300, 30, synthDeclaredDurOpts{startSec: .82}), 0o600))
	testutil.NoError(t, os.WriteFile(audio, buildSynthAudioM4SWithHeaders(t, 507, synthDeclaredDurOpts{}), 0o600))
	got, err := MuxDASHFiles(video, audio, filepath.Join(dir, "out.mp4"))
	testutil.NoError(t, err)
	if math.Abs(got.VideoDurSec-10.82) > .001 || got.SourceVideoDurSec != 10 {
		t.Fatalf("lost alignment delay: %+v", got)
	}
}

func TestMuxDASHIntactShortAudioPassesAndMatchesClaimedDuration(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	// Video: 10.0 s @ 30 fps (movie timescale 16000 like real DASH encoders), mvhd + sidx = 10.0 s.
	vBytes := buildSynthVideoM4SWithHeaders(t, 300, 30, synthDeclaredDurOpts{
		movieTimescale: 16000,
		mvhdSec:        10.0,
		sidxSec:        10.0,
	})
	// Audio: 4.01 s (188 AAC frames @ 48 kHz), mvhd + tkhd + mehd + sidx = 4.01 s, elst=[(0,0,1,0)].
	// Audio ends 6.0 s earlier than video (legitimate silent tail, well beyond max(2s, 3%) = 2.0s).
	audioSec := float64(188*1024) / 48000.0
	aBytes := buildSynthAudioM4SWithHeaders(t, 188, synthDeclaredDurOpts{
		movieTimescale: 48000,
		mvhdSec:        audioSec,
		tkhdSec:        audioSec,
		mehdSec:        audioSec,
		sidxSec:        audioSec,
		addZeroLenElst: true,
	})

	vPath := filepath.Join(dir, "v.m4s")
	aPath := filepath.Join(dir, "a.m4s")
	outPath := filepath.Join(dir, "P01.mp4")
	testutil.NoError(t, os.WriteFile(vPath, vBytes, 0o600))
	testutil.NoError(t, os.WriteFile(aPath, aBytes, 0o600))

	summary, err := MuxDASHFilesContext(context.Background(), vPath, aPath, outPath)
	if err != nil {
		t.Fatalf("MuxDASHFilesContext rejected intact short-audio DASH: %v", err)
	}
	if !summary.MoovBeforeMdat || !summary.HasElst || !summary.ShortAudioVerified {
		t.Fatalf("unexpected summary flags: %+v", summary)
	}
	if math.Abs(summary.VideoDurSec-10.0) > 0.1 || math.Abs(summary.AudioDurSec-audioSec) > 0.1 || math.Abs(summary.DurationSec-10.0) > 0.1 {
		t.Fatalf("unexpected track durations: video=%.3f audio=%.3f dur=%.3f", summary.VideoDurSec, summary.AudioDurSec, summary.DurationSec)
	}
	if err := validateVideoOutput(summary, 10, true); err != nil {
		t.Fatalf("validateVideoOutput rejected intact short-audio DASH: %v", err)
	}

	// Claimed duration mismatch on video track must STILL be rejected with schema_changed.
	errMismatch := validateVideoOutput(summary, 60, true)
	assertSchemaChangedMP4Err(t, errMismatch, "10.0", "60.0", "超过允许容差")

	// Without ShortAudioVerified (e.g., non-DASH or re-inspected summary), validateVideoOutput must STILL reject.
	unverified := summary
	unverified.ShortAudioVerified = false
	errUnverified := validateVideoOutput(unverified, 10, true)
	assertSchemaChangedMP4Err(t, errUnverified, "10.0", "4.0", "6.0", "2.0")
}

func TestMuxDASHRejectsTruncatedHeaderMismatchLongerAudioAndHeaderlessShortAudio(t *testing.T) {
	t.Parallel()
	audio4s := float64(188*1024) / 48000.0  // ~4.01 s
	audio10s := float64(469*1024) / 48000.0 // ~10.005 s

	intactVideo10s := buildSynthVideoM4SWithHeaders(t, 300, 30, synthDeclaredDurOpts{
		mvhdSec: 10.0,
		sidxSec: 10.0,
	})
	intactVideo4s := buildSynthVideoM4SWithHeaders(t, 120, 30, synthDeclaredDurOpts{
		mvhdSec: 4.0,
		sidxSec: 4.0,
	})

	cases := []struct {
		name     string
		vBytes   []byte
		aBytes   []byte
		wantSubs []string
	}{
		{
			name:     "truncated_audio_mehd_declares_10s_samples_4s",
			vBytes:   intactVideo10s,
			aBytes:   buildSynthAudioM4SWithHeaders(t, 188, synthDeclaredDurOpts{mehdSec: 10.0}),
			wantSubs: []string{"音频源流疑似截断", "mehd", "10.0", "4.0", "6.0", "2.0"},
		},
		{
			name:     "truncated_audio_mvhd_declares_10s_samples_4s",
			vBytes:   intactVideo10s,
			aBytes:   buildSynthAudioM4SWithHeaders(t, 188, synthDeclaredDurOpts{mvhdSec: 10.0}),
			wantSubs: []string{"音频源流疑似截断", "mvhd", "10.0", "4.0", "6.0", "2.0"},
		},
		{
			name:     "truncated_audio_tkhd_declares_10s_samples_4s",
			vBytes:   intactVideo10s,
			aBytes:   buildSynthAudioM4SWithHeaders(t, 188, synthDeclaredDurOpts{tkhdSec: 10.0}),
			wantSubs: []string{"音频源流疑似截断", "tkhd", "10.0", "4.0", "6.0", "2.0"},
		},
		{
			name:     "truncated_audio_sidx_declares_10s_samples_4s",
			vBytes:   intactVideo10s,
			aBytes:   buildSynthAudioM4SWithHeaders(t, 188, synthDeclaredDurOpts{mvhdSec: audio4s, sidxSec: 10.0}),
			wantSubs: []string{"音频源流疑似截断", "sidx", "10.0", "4.0", "6.0", "2.0"},
		},
		{
			name:     "truncated_video_sidx_declares_10s_samples_4s",
			vBytes:   buildSynthVideoM4SWithHeaders(t, 120, 30, synthDeclaredDurOpts{sidxSec: 10.0}),
			aBytes:   buildSynthAudioM4SWithHeaders(t, 188, synthDeclaredDurOpts{mvhdSec: audio4s}),
			wantSubs: []string{"视频源流疑似截断", "sidx", "10.0", "4.0", "6.0", "2.0"},
		},
		{
			name:     "headerless_short_audio_rejected",
			vBytes:   intactVideo10s,
			aBytes:   buildSynthAudioM4SWithHeaders(t, 188, synthDeclaredDurOpts{}),
			wantSubs: []string{"音视频源流时长不一致", "10.0", "4.0", "6.0", "2.0", "容器时长声明"},
		},
		{
			name:   "audio_longer_than_video_still_rejected",
			vBytes: intactVideo4s,
			aBytes: buildSynthAudioM4SWithHeaders(t, 469, synthDeclaredDurOpts{
				mvhdSec: audio10s,
				mehdSec: audio10s,
				sidxSec: audio10s,
			}),
			wantSubs: []string{"音频长于视频", "4.0", "10.0", "6.0", "2.0"},
		},
		{
			name:     "unconfirmed_cumulative_gaps_rejected",
			vBytes:   buildSynthVideoM4SWithHeaders(t, 276, 30, synthDeclaredDurOpts{gaps: []float64{.4, .4}, sidxSec: 10}),
			aBytes:   buildSynthAudioM4SWithHeaders(t, 469, synthDeclaredDurOpts{mvhdSec: audio10s}),
			wantSubs: []string{"片段缺失", "0.800"},
		}, {
			name:     "missing_sequence_despite_matching_remaining_index",
			vBytes:   buildSynthVideoM4SWithHeaders(t, 276, 30, synthDeclaredDurOpts{gaps: []float64{.8}, skipSequence: true, sidxSec: 9.2}),
			aBytes:   buildSynthAudioM4SWithHeaders(t, 469, synthDeclaredDurOpts{mvhdSec: audio10s}),
			wantSubs: []string{"片段缺失", "序号"},
		}, {
			name:     "unconfirmed_gap_rejected",
			vBytes:   buildSynthVideoM4SWithHeaders(t, 300, 30, synthDeclaredDurOpts{gaps: []float64{.82}, sidxSec: 10.82}),
			aBytes:   buildSynthAudioM4SWithHeaders(t, 469, synthDeclaredDurOpts{mvhdSec: audio10s}),
			wantSubs: []string{"片段缺失", "0.820"},
		}, {
			name:     "video_missing_middle_fragments_gap_rejected",
			vBytes:   buildSynthVideoM4SWithHeaders(t, 120, 30, synthDeclaredDurOpts{gaps: []float64{6}}),
			aBytes:   buildSynthAudioM4SWithHeaders(t, 469, synthDeclaredDurOpts{mvhdSec: audio10s}),
			wantSubs: []string{"片段缺失", "10.0", "4.0", "6.0", "2.0"},
		},
		{
			name:     "truncated_trailing_box_bytes_rejected",
			vBytes:   intactVideo10s,
			aBytes:   buildSynthAudioM4SWithHeaders(t, 469, synthDeclaredDurOpts{mvhdSec: audio10s})[:len(buildSynthAudioM4SWithHeaders(t, 469, synthDeclaredDurOpts{mvhdSec: audio10s}))-12],
			wantSubs: []string{"顶层 box 总长"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			vp := filepath.Join(dir, "v.m4s")
			ap := filepath.Join(dir, "a.m4s")
			out := filepath.Join(dir, "out.mp4")
			testutil.NoError(t, os.WriteFile(vp, tc.vBytes, 0o600))
			testutil.NoError(t, os.WriteFile(ap, tc.aBytes, 0o600))
			_, err := MuxDASHFilesContext(context.Background(), vp, ap, out)
			assertSchemaChangedMP4Err(t, err, tc.wantSubs...)
			if _, statErr := os.Stat(out); !os.IsNotExist(statErr) {
				t.Fatalf("rejected mux left output file %s on disk", out)
			}
			if tc.name == "audio_longer_than_video_still_rejected" {
				sum, err := muxDASH(context.Background(), vp, ap, out, 10)
				testutil.NoError(t, err)
				testutil.NoError(t, validateVideoOutput(sum, 10, true))
				if !sum.keptAudioTail || math.Abs(sum.VideoDurSec-4) > .05 || math.Abs(sum.AudioDurSec-10) > .05 || math.Abs(sum.DurationSec-10) > .05 {
					t.Fatalf("unexpected audio tail: %+v", sum)
				}
			}
		})
	}
}

func TestValidateProgressiveOutputLayoutTrackAndSourceDriftErrors(t *testing.T) {
	t.Parallel()

	t.Run("BadLayoutMoovAfterMdat", func(t *testing.T) {
		err := validateProgressiveOutput(MuxTrackSummary{
			Handlers:       []string{"vide", "soun"},
			MoovBeforeMdat: false,
			DurationSec:    10.0,
			VideoDurSec:    10.0,
			AudioDurSec:    10.0,
		}, &dashMuxExpectation{videoDurSec: 10.0, audioDurSec: 10.0, hasAudio: true})
		assertSchemaChangedMP4Err(t, err, "布局错误", "moov 未位于 mdat 之前")
	})

	t.Run("MissingAudioTrack", func(t *testing.T) {
		err := validateProgressiveOutput(MuxTrackSummary{
			Handlers:       []string{"vide"},
			MoovBeforeMdat: true,
			DurationSec:    10.0,
			VideoDurSec:    10.0,
		}, &dashMuxExpectation{videoDurSec: 10.0, audioDurSec: 10.0, hasAudio: true})
		assertSchemaChangedMP4Err(t, err, "缺少有效音频轨")
	})

	t.Run("OutputAudioDriftsFromSourceEvenWithAllowShortAudio", func(t *testing.T) {
		err := validateProgressiveOutput(MuxTrackSummary{
			Handlers:        []string{"vide", "soun"},
			MoovBeforeMdat:  true,
			DurationSec:     10.0,
			VideoDurSec:     10.0,
			AudioDurSec:     2.0,
			MaxTrackDiffSec: 8.0,
		}, &dashMuxExpectation{videoDurSec: 10.0, audioDurSec: 4.0, hasAudio: true, allowShortAudio: true})
		assertSchemaChangedMP4Err(t, err, "音频轨时长与源流不一致", "2.0", "4.0", "0.5")
	})

	t.Run("OutputVideoDriftsFromSource", func(t *testing.T) {
		err := validateProgressiveOutput(MuxTrackSummary{
			Handlers:       []string{"vide", "soun"},
			MoovBeforeMdat: true,
			DurationSec:    8.0,
			VideoDurSec:    8.0,
			AudioDurSec:    4.0,
		}, &dashMuxExpectation{videoDurSec: 10.0, audioDurSec: 4.0, hasAudio: true, allowShortAudio: true})
		assertSchemaChangedMP4Err(t, err, "视频轨时长与源流不一致", "8.0", "10.0", "2.0", "0.5")
	})

	t.Run("SingleMP4ValidationErrorKindIsSchemaChanged", func(t *testing.T) {
		err := &SingleMP4ValidationError{Reason: "MP4 moov 未位于 mdat 之前"}
		if got := classifyDownloadError(err); got != site.ErrKindSchemaChanged {
			t.Fatalf("classifyDownloadError(SingleMP4ValidationError) = %q, want %q", got, site.ErrKindSchemaChanged)
		}
		if got := site.KindOf(err); got != site.ErrKindSchemaChanged {
			t.Fatalf("site.KindOf(SingleMP4ValidationError) = %q, want %q", got, site.ErrKindSchemaChanged)
		}
	})
}

func TestSingleStreamDefragmentFMP4TrackLengthsDisagreeStillRejected(t *testing.T) {
	t.Parallel()
	// Build a single combined two-track fragmented MP4 (video 10.0 s, audio 4.0 s)
	// and pass it to DefragmentFMP4Bytes (non-DASH path: no separate verified DASH source).
	sps, _ := hex.DecodeString(synthAVCSPSHex)
	pps, _ := hex.DecodeString(synthAVCPPSHex)
	idr, _ := hex.DecodeString(synthAVCIDRHex)
	vSample := make([]byte, 4+len(sps)+4+len(pps)+4+len(idr))
	off := 0
	for _, nalu := range [][]byte{sps, pps, idr} {
		binary.BigEndian.PutUint32(vSample[off:off+4], uint32(len(nalu)))
		copy(vSample[off+4:off+4+len(nalu)], nalu)
		off += 4 + len(nalu)
	}
	aacSilent := []byte{0x21, 0x10, 0x04, 0x60, 0x8c, 0x1c}

	init := mp4.CreateEmptyInit()
	init.Moov.Mvhd.Timescale = 30000
	vTrak := init.AddEmptyTrack(30000, "video", "und")
	testutil.NoError(t, vTrak.SetAVCDescriptor("avc1", [][]byte{sps}, [][]byte{pps}, true))
	aTrak := init.AddEmptyTrack(48000, "audio", "und")
	testutil.NoError(t, aTrak.SetAACDescriptor(aac.AAClc, 48000))

	var buf bytes.Buffer
	testutil.NoError(t, init.Encode(&buf))
	syncFlags := mp4.SampleFlags{SampleDependsOn: 2}.Encode()
	vFrag, err := mp4.CreateFragment(1, 1)
	testutil.NoError(t, err)
	for i := 0; i < 300; i++ { // 10.0 s @ 30fps
		vFrag.AddFullSample(mp4.FullSample{
			Sample:     mp4.Sample{Flags: syncFlags, Dur: 1000, Size: uint32(len(vSample))},
			DecodeTime: uint64(i) * 1000,
			Data:       vSample,
		})
	}
	testutil.NoError(t, vFrag.Encode(&buf))
	aFrag, err := mp4.CreateFragment(2, 2)
	testutil.NoError(t, err)
	for i := 0; i < 188; i++ { // 4.01 s @ 48kHz
		aFrag.AddFullSample(mp4.FullSample{
			Sample:     mp4.Sample{Flags: syncFlags, Dur: 1024, Size: uint32(len(aacSilent))},
			DecodeTime: uint64(i) * 1024,
			Data:       aacSilent,
		})
	}
	testutil.NoError(t, aFrag.Encode(&buf))

	outPath := filepath.Join(t.TempDir(), "single-disagree.mp4")
	_, err = DefragmentFMP4Bytes(buf.Bytes(), outPath)
	assertSchemaChangedMP4Err(t, err, "音视频轨时长不一致", "10.0", "4.0", "6.0", "2.0")
}

func TestVideoDownloadEndToEndShortAudioPassesAndTruncatedAudioReportsSchemaChanged(t *testing.T) {
	t.Parallel()
	audio4s := float64(188*1024) / 48000.0
	vBytes := buildSynthVideoM4SWithHeaders(t, 300, 30, synthDeclaredDurOpts{
		movieTimescale: 16000,
		mvhdSec:        10.0,
		sidxSec:        10.0,
	})
	intactShortAudio := buildSynthAudioM4SWithHeaders(t, 188, synthDeclaredDurOpts{
		movieTimescale: 48000,
		mvhdSec:        audio4s,
		tkhdSec:        audio4s,
		mehdSec:        audio4s,
		sidxSec:        audio4s,
		addZeroLenElst: true,
	})
	truncatedAudio := buildSynthAudioM4SWithHeaders(t, 188, synthDeclaredDurOpts{
		movieTimescale: 48000,
		mvhdSec:        10.0,
		mehdSec:        10.0,
		sidxSec:        10.0,
	})
	coverBytes := []byte("\xff\xd8\xff\xe0\x00\x10JFIF\x00\x01\x01\x00\x00\x01\x00\x01\x00\x00\xff\xd9")

	downloadPair := func(t *testing.T, bvid string, vBytes, audioPayload []byte) (*Manager, *library.Store, Task) {
		t.Helper()
		const aid, cid, mid = 91001, 910011, 81001
		const title = "合成音视频时长校验"
		mux := http.NewServeMux()
		var srvURL string
		mux.HandleFunc("/x/web-interface/wbi/view", func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"bvid":     bvid,
					"aid":      aid,
					"title":    title,
					"desc":     "合成测试视频",
					"pic":      srvURL + "/media/cover.jpg",
					"pubdate":  1700000000,
					"duration": 10,
					"owner":    map[string]any{"mid": mid, "name": "SynthAuthor", "face": srvURL + "/media/cover.jpg"},
					"pages":    []map[string]any{{"cid": cid, "page": 1, "part": "P1", "duration": 10}},
				},
			})
		})
		mux.HandleFunc("/x/player/wbi/playurl", func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"accept_quality": []int{80},
					"support_formats": []map[string]any{
						{"quality": 80, "new_description": "1080P 高清"},
					},
					"dash": map[string]any{
						"duration": 10,
						"video": []map[string]any{
							{
								"id":        80,
								"baseUrl":   srvURL + "/media/video.m4s",
								"codecid":   7,
								"codecs":    "avc1.64001e",
								"width":     640,
								"height":    360,
								"frameRate": "30.0",
								"bandwidth": 500000,
							},
						},
						"audio": []map[string]any{
							{
								"id":        30280,
								"baseUrl":   srvURL + "/media/audio.m4s",
								"codecs":    "mp4a.40.2",
								"bandwidth": 192000,
							},
						},
					},
				},
			})
		})
		mux.HandleFunc("/x/player/wbi/v2", func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{"bvid": bvid, "cid": cid, "subtitle": map[string]any{"subtitles": []any{}}},
			})
		})
		mux.HandleFunc("/media/cover.jpg", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(coverBytes)
		})
		mux.HandleFunc("/media/video.m4s", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", strconv.Itoa(len(vBytes)))
			_, _ = w.Write(vBytes)
		})
		mux.HandleFunc("/media/audio.m4s", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", strconv.Itoa(len(audioPayload)))
			_, _ = w.Write(audioPayload)
		})
		mgr, libStore, srv := setupDownloadEnv(t, mux, 2)
		srvURL = srv.URL
		dlCfg := mgr.dlSettings
		dlCfg.SaveDanmaku = false
		dlCfg.SaveSubtitles = false
		mgr.UpdateSettings(dlCfg)

		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		t.Cleanup(cancel)
		if err := mgr.Start(ctx); err != nil {
			t.Fatalf("mgr.Start: %v", err)
		}
		t.Cleanup(func() { mgr.Stop() })

		tasks, err := mgr.EnqueueVideo(ctx, VideoEnqueueRequest{BVID: bvid})
		if err != nil || len(tasks) != 1 {
			t.Fatalf("EnqueueVideo: tasks=%+v err=%v", tasks, err)
		}
		finalTask := waitForTaskTerminal(t, mgr, tasks[0].TaskID, 12*time.Second)
		return mgr, libStore, finalTask
	}

	t.Run("LongAudioNeedsExplicitRetry", func(t *testing.T) {
		t.Parallel()
		const id = "BV1SynthTail003"
		short := buildSynthVideoM4SWithHeaders(t, 120, 30, synthDeclaredDurOpts{sidxSec: 4})
		audio := buildSynthAudioM4SWithHeaders(t, 469, synthDeclaredDurOpts{mvhdSec: 10})
		mgr, lib, failed := downloadPair(t, id, short, audio)
		if !failed.CanKeepAudioTail() {
			t.Fatalf("expected retryable mismatch: %+v", failed)
		}
		_, err := mgr.RetryWithAudioTail(failed.TaskID)
		testutil.NoError(t, err)
		done := waitForTaskTerminal(t, mgr, failed.TaskID, 12*time.Second)
		meta, ok, err := lib.GetItem(id)
		if err != nil || !ok || done.Status != "completed" || meta.Status != "complete" || len(meta.Parts) != 1 {
			t.Fatalf("task=%s %s item=%s %v", done.Status, done.ErrorMessage, meta.Status, err)
		}
		sum, err := InspectMP4File(filepath.Join(meta.ItemDir, meta.Parts[0].File))
		testutil.NoError(t, err)
		if math.Abs(sum.AudioDurSec-10) > .05 || math.Abs(sum.VideoDurSec-4) > .05 {
			t.Fatalf("incorrect output: %+v", sum)
		}
	})
	t.Run("IntactShortAudioCompletesCleanly", func(t *testing.T) {
		t.Parallel()
		bvid := "BV1SynthShortA01"
		_, libStore, finalTask := downloadPair(t, bvid, vBytes, intactShortAudio)
		if finalTask.Status != "completed" {
			t.Fatalf("final task status=%q errKind=%q err=%q, want completed", finalTask.Status, finalTask.ErrorKind, finalTask.ErrorMessage)
		}
		meta, ok, err := libStore.GetItem(bvid)
		if err != nil || !ok {
			t.Fatalf("GetItem: ok=%v err=%v", ok, err)
		}
		if meta.Status != "complete" || len(meta.Parts) != 1 || meta.Parts[0].File != "P01.mp4" {
			t.Fatalf("unexpected meta after short-audio mux: status=%q parts=%+v missing=%+v", meta.Status, meta.Parts, meta.Missing)
		}
		if !library.CanKeepLocalOnDisk(meta, "video") {
			t.Fatalf("completed video should satisfy CanKeepLocalOnDisk")
		}
	})

	t.Run("TruncatedAudioFailsAsSchemaChangedNotNetwork", func(t *testing.T) {
		t.Parallel()
		bvid := "BV1SynthTruncA02"
		mgr, libStore, finalTask := downloadPair(t, bvid, vBytes, truncatedAudio)
		if _, err := mgr.RetryWithAudioTail(finalTask.TaskID); err == nil {
			t.Fatal("truncated audio must not be accepted")
		}
		if finalTask.Status != "failed" {
			t.Fatalf("final task status=%q, want failed", finalTask.Status)
		}
		if finalTask.ErrorKind != site.ErrKindSchemaChanged {
			t.Fatalf("finalTask.ErrorKind = %q, want %q (must never misclassify as network)", finalTask.ErrorKind, site.ErrKindSchemaChanged)
		}
		if !strings.Contains(finalTask.ErrorMessage, "疑似截断") || !strings.Contains(finalTask.ErrorMessage, "10.0") || !strings.Contains(finalTask.ErrorMessage, "4.0") {
			t.Fatalf("finalTask.ErrorMessage = %q, want detailed DEC-060 truncation message", finalTask.ErrorMessage)
		}
		meta, ok, err := libStore.GetItem(bvid)
		if err != nil || !ok {
			t.Fatalf("GetItem: ok=%v err=%v", ok, err)
		}
		if meta.Status != "partial" || len(meta.Parts) != 0 {
			t.Fatalf("expected partial zero-part manifest, got status=%q parts=%+v", meta.Status, meta.Parts)
		}
		if len(meta.Missing) == 0 || !strings.Contains(meta.Missing[0].Reason, "(schema_changed)") {
			t.Fatalf("meta.Missing = %+v, want (schema_changed) instead of (network)", meta.Missing)
		}
		if library.CanKeepLocalMeta(meta, "video") || library.CanKeepLocalOnDisk(meta, "video") {
			t.Fatalf("zero-MP4 partial video item must NOT be keepable: meta=%+v", meta)
		}
	})
}

func buildMultiSegmentSidxVideoM4S(t *testing.T, segFrames []int, fps int, daisyChain bool, extraDeclaredTailSec float64) []byte {
	t.Helper()
	sps, _ := hex.DecodeString(synthAVCSPSHex)
	pps, _ := hex.DecodeString(synthAVCPPSHex)
	idr, _ := hex.DecodeString(synthAVCIDRHex)
	sampleData := make([]byte, 4+len(sps)+4+len(pps)+4+len(idr))
	off := 0
	for _, nalu := range [][]byte{sps, pps, idr} {
		binary.BigEndian.PutUint32(sampleData[off:off+4], uint32(len(nalu)))
		copy(sampleData[off+4:off+4+len(nalu)], nalu)
		off += 4 + len(nalu)
	}
	trackTS := uint32(fps * 1000)
	sampleDur := uint32(1000)
	init := mp4.CreateEmptyInit()
	init.Moov.Mvhd.Timescale = trackTS
	vTrak := init.AddEmptyTrack(trackTS, "video", "und")
	testutil.NoError(t, vTrak.SetAVCDescriptor("avc1", [][]byte{sps}, [][]byte{pps}, true))
	vTrak.Tkhd.Width = mp4.Fixed32(640 << 16)
	vTrak.Tkhd.Height = mp4.Fixed32(360 << 16)

	var buf bytes.Buffer
	testutil.NoError(t, init.Encode(&buf))
	syncFlags := mp4.SampleFlags{SampleDependsOn: 2}.Encode()
	var totalRemaining uint32
	for _, n := range segFrames {
		totalRemaining += uint32(n) * sampleDur
	}
	totalRemaining += uint32(math.Round(extraDeclaredTailSec * float64(trackTS)))
	var dts uint64
	for idx, n := range segFrames {
		segDur := uint32(n) * sampleDur
		var refs []mp4.SidxRef
		if daisyChain && idx == 0 {
			tailDur := totalRemaining - segDur
			refs = []mp4.SidxRef{
				{ReferenceType: 0, SubSegmentDuration: segDur},
				{ReferenceType: 1, SubSegmentDuration: tailDur},
			}
		} else {
			refs = []mp4.SidxRef{
				{ReferenceType: 0, SubSegmentDuration: segDur},
			}
		}
		sidx := &mp4.SidxBox{
			ReferenceID: 1,
			Timescale:   trackTS,
			SidxRefs:    refs,
		}
		testutil.NoError(t, sidx.Encode(&buf))
		frag, err := mp4.CreateFragment(uint32(idx+1), 1)
		testutil.NoError(t, err)
		for i := 0; i < n; i++ {
			frag.AddFullSample(mp4.FullSample{
				Sample:     mp4.Sample{Flags: syncFlags, Dur: sampleDur, Size: uint32(len(sampleData))},
				DecodeTime: dts,
				Data:       sampleData,
			})
			dts += uint64(sampleDur)
		}
		testutil.NoError(t, frag.Encode(&buf))
	}
	return buf.Bytes()
}

func buildMultiSegmentSidxAudioM4S(t *testing.T, segFrames []int, daisyChain bool, extraDeclaredTailSec float64) []byte {
	t.Helper()
	trackTS := uint32(48000)
	sampleDur := uint32(1024)
	aacSilentFrame := []byte{0x21, 0x10, 0x04, 0x60, 0x8c, 0x1c}

	init := mp4.CreateEmptyInit()
	init.Moov.Mvhd.Timescale = trackTS
	aTrak := init.AddEmptyTrack(trackTS, "audio", "und")
	testutil.NoError(t, aTrak.SetAACDescriptor(aac.AAClc, int(trackTS)))

	var buf bytes.Buffer
	testutil.NoError(t, init.Encode(&buf))
	syncFlags := mp4.SampleFlags{SampleDependsOn: 2}.Encode()
	var totalRemaining uint32
	for _, n := range segFrames {
		totalRemaining += uint32(n) * sampleDur
	}
	totalRemaining += uint32(math.Round(extraDeclaredTailSec * float64(trackTS)))
	var dts uint64
	for idx, n := range segFrames {
		segDur := uint32(n) * sampleDur
		var refs []mp4.SidxRef
		if daisyChain && idx == 0 {
			tailDur := totalRemaining - segDur
			refs = []mp4.SidxRef{
				{ReferenceType: 0, SubSegmentDuration: segDur},
				{ReferenceType: 1, SubSegmentDuration: tailDur},
			}
		} else {
			refs = []mp4.SidxRef{
				{ReferenceType: 0, SubSegmentDuration: segDur},
			}
		}
		sidx := &mp4.SidxBox{
			ReferenceID: 1,
			Timescale:   trackTS,
			SidxRefs:    refs,
		}
		testutil.NoError(t, sidx.Encode(&buf))
		frag, err := mp4.CreateFragment(uint32(idx+1), 1)
		testutil.NoError(t, err)
		for i := 0; i < n; i++ {
			frag.AddFullSample(mp4.FullSample{
				Sample:     mp4.Sample{Flags: syncFlags, Dur: sampleDur, Size: uint32(len(aacSilentFrame))},
				DecodeTime: dts,
				Data:       aacSilentFrame,
			})
			dts += uint64(sampleDur)
		}
		testutil.NoError(t, frag.Encode(&buf))
	}
	return buf.Bytes()
}

func TestMuxDASHMultiSegmentSidxWithoutStypAndDaisyChainSidx(t *testing.T) {
	t.Parallel()

	t.Run("MultiSegmentSidxWithoutStypSumsAllTopLevelSidxBoxes", func(t *testing.T) {
		t.Parallel()
		// Two segments without styp: ftyp + moov + sidx1(5s) + moof1 + mdat1 + sidx2(5s) + moof2 + mdat2.
		// Video = 10.0 s (150 + 150 frames @ 30fps); Audio = ~4.01 s (94 + 94 AAC frames @ 48kHz).
		// Only sidx declares duration (mvhd/tkhd/mehd durations are 0).
		vBytes := buildMultiSegmentSidxVideoM4S(t, []int{150, 150}, 30, false, 0)
		aBytes := buildMultiSegmentSidxAudioM4S(t, []int{94, 94}, false, 0)

		// Verify mp4ff places sidx1 on file.Sidxs and sidx2 on file.Segments[1].Sidxs
		// so this test genuinely exercises the file.Children collection path.
		decoded, err := mp4.DecodeFile(bytes.NewReader(vBytes))
		if err != nil {
			t.Fatalf("DecodeFile: %v", err)
		}
		if len(decoded.Sidxs) != 1 || len(decoded.Segments) < 2 || len(decoded.Segments[1].Sidxs) != 1 {
			t.Fatalf("expected mp4ff split sidx layout (file.Sidxs=1, seg[1].Sidxs=1), got file.Sidxs=%d segs=%d",
				len(decoded.Sidxs), len(decoded.Segments))
		}
		gotSec, ok := sidxDeclaredDurationSec(decoded)
		if !ok || math.Abs(gotSec-10.0) > 0.05 {
			t.Fatalf("sidxDeclaredDurationSec = (%.3f, %v), want (~10.0, true)", gotSec, ok)
		}

		dir := t.TempDir()
		vp := filepath.Join(dir, "v.m4s")
		ap := filepath.Join(dir, "a.m4s")
		out := filepath.Join(dir, "out.mp4")
		testutil.NoError(t, os.WriteFile(vp, vBytes, 0o600))
		testutil.NoError(t, os.WriteFile(ap, aBytes, 0o600))
		summary, err := MuxDASHFilesContext(context.Background(), vp, ap, out)
		if err != nil {
			t.Fatalf("MuxDASHFilesContext rejected intact multi-segment sidx DASH: %v", err)
		}
		if !summary.ShortAudioVerified {
			t.Fatalf("expected ShortAudioVerified=true, got %+v", summary)
		}
		if err := validateVideoOutput(summary, 10, true); err != nil {
			t.Fatalf("validateVideoOutput rejected intact multi-segment sidx DASH: %v", err)
		}
	})

	t.Run("DaisyChainMixedReferenceType0And1SumsFullStreamWithoutDoubleCount", func(t *testing.T) {
		t.Parallel()
		// sidx1 carries ReferenceType==0 (first subsegment) + ReferenceType==1 (tail sidx),
		// followed by sidx2 with ReferenceType==0 (tail subsegment).
		vBytes := buildMultiSegmentSidxVideoM4S(t, []int{120, 180}, 30, true, 0)
		aBytes := buildMultiSegmentSidxAudioM4S(t, []int{94, 94}, true, 0)

		decodedV, err := mp4.DecodeFile(bytes.NewReader(vBytes))
		if err != nil {
			t.Fatalf("DecodeFile video: %v", err)
		}
		gotV, ok := sidxDeclaredDurationSec(decodedV)
		if !ok || math.Abs(gotV-10.0) > 0.05 {
			t.Fatalf("daisy-chain video sidxDeclaredDurationSec = (%.3f, %v), want (~10.0, true)", gotV, ok)
		}
		decodedA, err := mp4.DecodeFile(bytes.NewReader(aBytes))
		if err != nil {
			t.Fatalf("DecodeFile audio: %v", err)
		}
		wantA := float64(188*1024) / 48000.0
		gotA, ok := sidxDeclaredDurationSec(decodedA)
		if !ok || math.Abs(gotA-wantA) > 0.05 {
			t.Fatalf("daisy-chain audio sidxDeclaredDurationSec = (%.3f, %v), want (~%.3f, true)", gotA, ok, wantA)
		}

		dir := t.TempDir()
		vp := filepath.Join(dir, "v.m4s")
		ap := filepath.Join(dir, "a.m4s")
		out := filepath.Join(dir, "out.mp4")
		testutil.NoError(t, os.WriteFile(vp, vBytes, 0o600))
		testutil.NoError(t, os.WriteFile(ap, aBytes, 0o600))
		summary, err := MuxDASHFilesContext(context.Background(), vp, ap, out)
		if err != nil {
			t.Fatalf("MuxDASHFilesContext rejected intact daisy-chain sidx DASH: %v", err)
		}
		if !summary.ShortAudioVerified {
			t.Fatalf("expected ShortAudioVerified=true, got %+v", summary)
		}
		if err := validateVideoOutput(summary, 10, true); err != nil {
			t.Fatalf("validateVideoOutput rejected intact daisy-chain sidx DASH: %v", err)
		}

		// Truncated daisy-chain audio (declares +6s extra tail beyond actual samples) MUST be rejected.
		truncAudio := buildMultiSegmentSidxAudioM4S(t, []int{94}, true, 6.0)
		apTrunc := filepath.Join(dir, "a-trunc.m4s")
		outTrunc := filepath.Join(dir, "out-trunc.mp4")
		testutil.NoError(t, os.WriteFile(apTrunc, truncAudio, 0o600))
		_, err = MuxDASHFilesContext(context.Background(), vp, apTrunc, outTrunc)
		assertSchemaChangedMP4Err(t, err, "音频源流疑似截断", "sidx", "8.0", "2.0")
	})
}

func TestRescaleTrackElstRoundsAndGuardsPositiveFromZero(t *testing.T) {
	t.Parallel()
	elst := &mp4.ElstBox{
		Entries: []mp4.ElstEntry{
			{SegmentDuration: 0, MediaTime: 0, MediaRateInteger: 1},
			{SegmentDuration: 1, MediaTime: -1, MediaRateInteger: 1},
			{SegmentDuration: 30, MediaTime: -1, MediaRateInteger: 1},
			{SegmentDuration: 48000, MediaTime: 0, MediaRateInteger: 1},
		},
	}
	trak := &mp4.TrakBox{Edts: &mp4.EdtsBox{Elst: []*mp4.ElstBox{elst}}}
	rescaleTrackElst(trak, 48000, 1000)
	if elst.Entries[0].SegmentDuration != 0 {
		t.Fatalf("entry 0 (play-to-end) = %d, want 0", elst.Entries[0].SegmentDuration)
	}
	if elst.Entries[1].SegmentDuration != 1 {
		t.Fatalf("entry 1 (tiny positive duration) = %d, want 1 (must not collapse to 0)", elst.Entries[1].SegmentDuration)
	}
	if elst.Entries[2].SegmentDuration != 1 {
		t.Fatalf("entry 2 (rounded 0.625) = %d, want 1", elst.Entries[2].SegmentDuration)
	}
	if elst.Entries[3].SegmentDuration != 1000 {
		t.Fatalf("entry 3 (1.0 s) = %d, want 1000", elst.Entries[3].SegmentDuration)
	}
}

func TestMuxDASHRejectsZeroTimescaleOrMissingMvhdWithoutPanic(t *testing.T) {
	t.Parallel()
	vBytes := buildSynthVideoM4SWithHeaders(t, 60, 30, synthDeclaredDurOpts{mvhdSec: 2.0})
	// Decode and strip mvhd from moov to simulate malformed input.
	parsed, err := mp4.DecodeFile(bytes.NewReader(vBytes))
	testutil.NoError(t, err)
	parsed.Init.Moov.Mvhd = nil
	var filtered []mp4.Box
	for _, ch := range parsed.Init.Moov.Children {
		if ch.Type() != "mvhd" {
			filtered = append(filtered, ch)
		}
	}
	parsed.Init.Moov.Children = filtered
	var malformed bytes.Buffer
	testutil.NoError(t, parsed.Encode(&malformed))
	dir := t.TempDir()
	vp := filepath.Join(dir, "v-no-mvhd.m4s")
	out := filepath.Join(dir, "out.mp4")
	testutil.NoError(t, os.WriteFile(vp, malformed.Bytes(), 0o600))
	_, err = MuxDASHFilesContext(context.Background(), vp, "", out)
	assertSchemaChangedMP4Err(t, err, "初始化轨道不完整")
}
