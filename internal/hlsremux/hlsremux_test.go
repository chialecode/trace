package hlsremux

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"math"
	"testing"

	"github.com/Eyevinn/mp4ff/mp4"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/mpeg4audio"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/mpegts"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/mpegts/codecs"
)

const (
	testAVCSPSHex   = "6764001eacd940a02ff9610000030001000003003c8f162d96"
	testAVCPPSHex   = "68ebecb22c"
	testAVCIDRHex   = "658884004ffede23c0a6109524aac694"
	testAVCPSlice   = "419a246c4211223344556677"
	testHEVCVPSHex  = "40010c01ffff016000000300900000030000030078959809"
	testHEVCSPS1Hex = "420101016000000300900000030000030078a00502016965959a4932bc05a80808082000000300200000030321"
	testHEVCSPS2Hex = "420101022000000300b0000003000003007ba0078200887db6718b92448053888892cf24a69272c9124922dc91aa48fca223ff000100016a02020201"
	testHEVCPPSHex  = "4401c172b46240"
	testHEVCIDRHex  = "2601af0940a1b2c3d4e5f601"
	testHEVCTrail   = "0201d0094011223344556677"
)

var testAACFrame = []byte{0x21, 0x10, 0x04, 0x60, 0x8c, 0x1c}

func mustDecodeHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatalf("hex.DecodeString: %v", err)
	}
	return b
}

func buildSynthTSSegmentH264(
	t *testing.T,
	start90k int64,
	videoFrames int,
	frameStep90k int64,
	audioSampleRate int,
	withBFrameCTS bool,
	includeAudio bool,
) []byte {
	t.Helper()
	sps := mustDecodeHex(t, testAVCSPSHex)
	pps := mustDecodeHex(t, testAVCPPSHex)
	idr := mustDecodeHex(t, testAVCIDRHex)
	pslice := mustDecodeHex(t, testAVCPSlice)

	vTrack := &mpegts.Track{PID: 256, Codec: &codecs.H264{}}
	tracks := []*mpegts.Track{vTrack}
	var aTrack *mpegts.Track
	if includeAudio {
		aTrack = &mpegts.Track{
			PID: 257,
			Codec: &codecs.MPEG4Audio{
				Config: mpeg4audio.Config{
					Type:          mpeg4audio.ObjectTypeAACLC,
					SampleRate:    audioSampleRate,
					ChannelConfig: 2,
				},
			},
		}
		tracks = append(tracks, aTrack)
	}

	var buf bytes.Buffer
	w := &mpegts.Writer{W: &buf, Tracks: tracks}
	if err := w.Initialize(); err != nil {
		t.Fatalf("mpegts.Writer.Initialize: %v", err)
	}
	for i := 0; i < videoFrames; i++ {
		dts := (start90k + int64(i)*frameStep90k) & ts33Mask
		pts := dts
		if withBFrameCTS {
			switch i % 3 {
			case 0:
				pts = (dts + frameStep90k) & ts33Mask
			case 1:
				pts = (dts + 2*frameStep90k) & ts33Mask
			case 2:
				pts = dts
			}
		}
		var au [][]byte
		if i == 0 {
			au = [][]byte{sps, pps, idr}
		} else {
			au = [][]byte{pslice}
		}
		if err := w.WriteH264(vTrack, pts, dts, au); err != nil {
			t.Fatalf("WriteH264(%d): %v", i, err)
		}
	}
	if includeAudio {
		totalDur90k := int64(videoFrames) * frameStep90k
		audioFrames := int(mulDiv64(uint64(totalDur90k), uint64(audioSampleRate), uint64(VideoTimescale)) / 1024)
		if audioFrames < 1 {
			audioFrames = 1
		}
		for i := 0; i < audioFrames; i++ {
			aOffset90k := int64(mulDiv64(uint64(i)*1024, uint64(VideoTimescale), uint64(audioSampleRate)))
			aPTS := (start90k + 540 + aOffset90k) & ts33Mask // +6ms initial offset like real Weibo replay
			if err := w.WriteMPEG4Audio(aTrack, aPTS, [][]byte{testAACFrame}); err != nil {
				t.Fatalf("WriteMPEG4Audio(%d): %v", i, err)
			}
		}
	}
	return buf.Bytes()
}

func buildSynthTSSegmentH265(
	t *testing.T,
	start90k int64,
	videoFrames int,
	frameStep90k int64,
	spsHex string,
	audioSampleRate int,
) []byte {
	t.Helper()
	vps := mustDecodeHex(t, testHEVCVPSHex)
	sps := mustDecodeHex(t, spsHex)
	pps := mustDecodeHex(t, testHEVCPPSHex)
	idr := mustDecodeHex(t, testHEVCIDRHex)
	trail := mustDecodeHex(t, testHEVCTrail)

	vTrack := &mpegts.Track{PID: 256, Codec: &codecs.H265{}}
	aTrack := &mpegts.Track{
		PID: 257,
		Codec: &codecs.MPEG4Audio{
			Config: mpeg4audio.Config{
				Type:          mpeg4audio.ObjectTypeAACLC,
				SampleRate:    audioSampleRate,
				ChannelConfig: 2,
			},
		},
	}
	var buf bytes.Buffer
	w := &mpegts.Writer{W: &buf, Tracks: []*mpegts.Track{vTrack, aTrack}}
	if err := w.Initialize(); err != nil {
		t.Fatalf("mpegts.Writer.Initialize: %v", err)
	}
	for i := 0; i < videoFrames; i++ {
		dts := (start90k + int64(i)*frameStep90k) & ts33Mask
		var au [][]byte
		if i == 0 {
			au = [][]byte{vps, sps, pps, idr}
		} else {
			au = [][]byte{trail}
		}
		if err := w.WriteH265(vTrack, dts, dts, au); err != nil {
			t.Fatalf("WriteH265(%d): %v", i, err)
		}
	}
	totalDur90k := int64(videoFrames) * frameStep90k
	audioFrames := int(mulDiv64(uint64(totalDur90k), uint64(audioSampleRate), uint64(VideoTimescale)) / 1024)
	for i := 0; i < audioFrames; i++ {
		aOffset90k := int64(mulDiv64(uint64(i)*1024, uint64(VideoTimescale), uint64(audioSampleRate)))
		aPTS := (start90k + aOffset90k) & ts33Mask
		if err := w.WriteMPEG4Audio(aTrack, aPTS, [][]byte{testAACFrame}); err != nil {
			t.Fatalf("WriteMPEG4Audio(%d): %v", i, err)
		}
	}
	return buf.Bytes()
}

func TestParseM3U8MasterAndMedia(t *testing.T) {
	t.Parallel()
	master := "\uFEFF#EXTM3U\r\n" +
		"#EXT-X-VERSION:7\r\n" +
		"#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"aac\",NAME=\"Main\",LANGUAGE=\"en\",DEFAULT=NO,AUTOSELECT=YES,URI=\"audio/alt.m3u8\"\r\n" +
		"#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"aac\",NAME=\"Default\",LANGUAGE=\"zh\",DEFAULT=YES,AUTOSELECT=YES,URI=\"audio/main.m3u8\"\r\n" +
		"#EXT-X-STREAM-INF:BANDWIDTH=800000,RESOLUTION=640x360,CODECS=\"avc1.64001e,mp4a.40.2\",AUDIO=\"aac\"\r\n" +
		"low/index.m3u8\r\n" +
		"#EXT-X-STREAM-INF:BANDWIDTH=3200000,RESOLUTION=1280x720,FRAME-RATE=30.000,CODECS=\"avc1.64001f,mp4a.40.2\",AUDIO=\"aac\"\r\n" +
		"high/index.m3u8\r\n"

	mp := ParseM3U8(master, "https://video.twimg.com/ext_tw_video/1/pl/master.m3u8")
	if !mp.Valid || !mp.IsMaster() {
		t.Fatalf("expected valid master playlist: %+v", mp)
	}
	best, ok := mp.BestVariant()
	if !ok || best.Bandwidth != 3200000 || best.Width != 1280 || best.Height != 720 {
		t.Fatalf("unexpected best variant: ok=%v v=%+v", ok, best)
	}
	if best.URI != "https://video.twimg.com/ext_tw_video/1/pl/high/index.m3u8" {
		t.Fatalf("unexpected resolved variant URI: %q", best.URI)
	}
	aud, ok := mp.AudioRenditionFor(best)
	if !ok || !aud.Default || aud.URI != "https://video.twimg.com/ext_tw_video/1/pl/audio/main.m3u8" {
		t.Fatalf("unexpected audio rendition: ok=%v aud=%+v", ok, aud)
	}

	media := "#EXTM3U\n" +
		"#EXT-X-VERSION:4\n" +
		"#EXT-X-TARGETDURATION:6\n" +
		"#EXT-X-MEDIA-SEQUENCE:10\n" +
		"#EXT-X-MAP:URI=\"init.mp4\",BYTERANGE=\"720@0\"\n" +
		"#EXT-X-BYTERANGE:1000@720\n" +
		"#EXTINF:2.500,\n" +
		"all.m4s\n" +
		"#EXT-X-DISCONTINUITY\n" +
		"#EXT-X-BYTERANGE:1200\n" +
		"#EXTINF:3.500,\n" +
		"all.m4s\n" +
		"#EXT-X-ENDLIST\n"

	pl := ParseM3U8(media, "https://live.video.weibocdn.com/replay/index.m3u8")
	if !pl.Valid || pl.IsMaster() || !pl.EndList || !pl.HasInitMap() || !pl.HasDiscontinuity {
		t.Fatalf("unexpected media playlist: %+v", pl)
	}
	if len(pl.Segments) != 2 || pl.Segments[0].Seq != 10 || pl.Segments[1].Seq != 11 || !pl.Segments[1].Discontinuity {
		t.Fatalf("unexpected segments: %+v", pl.Segments)
	}
	if pl.Segments[0].ByteRange == nil || pl.Segments[0].ByteRange.Offset != 720 || pl.Segments[0].ByteRange.Length != 1000 {
		t.Fatalf("unexpected seg0 byte range: %+v", pl.Segments[0].ByteRange)
	}
	if pl.Segments[1].ByteRange == nil || pl.Segments[1].ByteRange.Offset != 1720 || pl.Segments[1].ByteRange.Length != 1200 {
		t.Fatalf("unexpected implicit continuation byte range: %+v", pl.Segments[1].ByteRange)
	}
	if math.Abs(pl.TotalDurationSec()-6.0) > 1e-6 {
		t.Fatalf("TotalDurationSec = %v, want 6.0", pl.TotalDurationSec())
	}

	enc := ParseM3U8("#EXTM3U\n#EXT-X-KEY:METHOD=AES-128,URI=\"k.key\"\n#EXT-X-KEY:METHOD=NONE\n#EXTINF:2.0,\ns.ts\n#EXT-X-ENDLIST\n", "https://cdn.example/p.m3u8")
	if !enc.Encrypted || enc.KeyMethod != "AES-128" {
		t.Fatalf("expected sticky encrypted flag: %+v", enc)
	}
}

func TestTSRemuxerH264AACWithBFramesAndFinalize(t *testing.T) {
	t.Parallel()
	const fps = 30
	const step = int64(VideoTimescale / fps) // 3000 ticks

	// Match real Weibo replay characteristics: non-zero initial PTS (1.5s),
	// 44.1kHz AAC-LC, B-frame CTS offsets, plus a tiny 2-frame tail segment.
	seg0 := buildSynthTSSegmentH264(t, 135000, 30, step, 44100, true, true)
	seg1 := buildSynthTSSegmentH264(t, 135000+30*step, 30, step, 44100, true, true)
	seg2 := buildSynthTSSegmentH264(t, 135000+60*step, 2, step, 44100, false, false)

	var fmp4Buf bytes.Buffer
	rm := NewTSRemuxer(&fmp4Buf, FMP4WriterOptions{})
	for i, seg := range [][]byte{seg0, seg1, seg2} {
		if err := rm.FeedSegment(context.Background(), seg, false); err != nil {
			t.Fatalf("FeedSegment(%d): %v", i, err)
		}
	}
	if err := rm.Finish(); err != nil {
		t.Fatalf("Finish: %v", err)
	}

	var progBuf bytes.Buffer
	res, err := FinalizeFMP4(context.Background(), bytes.NewReader(fmp4Buf.Bytes()), &progBuf, FinalizeOptions{})
	if err != nil {
		t.Fatalf("FinalizeFMP4: %v", err)
	}
	if !res.HasVideo || !res.HasAudio || res.SHA256 == "" || res.WrittenBytes != int64(progBuf.Len()) {
		t.Fatalf("unexpected FinalizeResult: %+v", res)
	}

	parsed, err := mp4.DecodeFile(bytes.NewReader(progBuf.Bytes()))
	if err != nil {
		t.Fatalf("DecodeFile(progressive): %v", err)
	}
	if parsed.IsFragmented() || parsed.Moov == nil || parsed.Mdat == nil || len(parsed.Moov.Traks) != 2 {
		t.Fatalf("unexpected progressive MP4 layout: frag=%v traks=%d", parsed.IsFragmented(), len(parsed.Moov.Traks))
	}
	if parsed.Moov.StartPos >= parsed.Mdat.StartPos {
		t.Fatalf("moov (%d) must precede mdat (%d)", parsed.Moov.StartPos, parsed.Mdat.StartPos)
	}
	durSec := float64(parsed.Moov.Mvhd.Duration) / float64(parsed.Moov.Mvhd.Timescale)
	if math.Abs(durSec-2.066) > 0.15 {
		t.Fatalf("progressive duration = %.3fs, want ~2.067s", durSec)
	}
	if parsed.Moov.Traks[0].Mdia.Minf.Stbl.Ctts == nil {
		t.Fatalf("expected ctts box for B-frame CTS offsets")
	}
}

func TestTSRemuxerH265AACAndFinalize(t *testing.T) {
	t.Parallel()
	const step = int64(VideoTimescale / 25) // 3600 ticks
	seg0 := buildSynthTSSegmentH265(t, 90000, 25, step, testHEVCSPS1Hex, 48000)
	seg1 := buildSynthTSSegmentH265(t, 90000+25*step, 25, step, testHEVCSPS1Hex, 48000)

	var fmp4Buf bytes.Buffer
	rm := NewTSRemuxer(&fmp4Buf, FMP4WriterOptions{})
	for i, seg := range [][]byte{seg0, seg1} {
		if err := rm.FeedSegment(context.Background(), seg, false); err != nil {
			t.Fatalf("FeedSegment(%d): %v", i, err)
		}
	}
	if err := rm.Finish(); err != nil {
		t.Fatalf("Finish: %v", err)
	}

	var progBuf bytes.Buffer
	res, err := FinalizeFMP4(context.Background(), bytes.NewReader(fmp4Buf.Bytes()), &progBuf, FinalizeOptions{})
	if err != nil {
		t.Fatalf("FinalizeFMP4: %v", err)
	}
	if !res.HasVideo || !res.HasAudio {
		t.Fatalf("unexpected FinalizeResult: %+v", res)
	}
	parsed, err := mp4.DecodeFile(bytes.NewReader(progBuf.Bytes()))
	if err != nil {
		t.Fatalf("DecodeFile: %v", err)
	}
	stsd := parsed.Moov.Traks[0].Mdia.Minf.Stbl.Stsd
	if stsd == nil || stsd.HvcX == nil || stsd.HvcX.Type() != "hvc1" {
		t.Fatalf("expected hvc1 video sample entry, got %+v", stsd)
	}
	durSec := float64(parsed.Moov.Mvhd.Duration) / float64(parsed.Moov.Mvhd.Timescale)
	if math.Abs(durSec-2.0) > 0.15 {
		t.Fatalf("H265 duration = %.3fs, want ~2.0s", durSec)
	}
}

func TestTSRemuxer33BitPTSDTSWrap(t *testing.T) {
	t.Parallel()
	const step = int64(3000) // 30 fps
	// Start 0.5s before the 33-bit 90kHz wrap boundary so segment 0 wraps right through 0!
	startNearWrap := ts33Modulus - 45000
	seg0 := buildSynthTSSegmentH264(t, startNearWrap, 30, step, 48000, true, true)
	seg1 := buildSynthTSSegmentH264(t, (startNearWrap+30*step)&ts33Mask, 30, step, 48000, true, true)

	var fmp4Buf bytes.Buffer
	rm := NewTSRemuxer(&fmp4Buf, FMP4WriterOptions{})
	if err := rm.FeedSegment(context.Background(), seg0, false); err != nil {
		t.Fatalf("FeedSegment(0): %v", err)
	}
	if err := rm.FeedSegment(context.Background(), seg1, false); err != nil {
		t.Fatalf("FeedSegment(1): %v", err)
	}
	if err := rm.Finish(); err != nil {
		t.Fatalf("Finish: %v", err)
	}

	var progBuf bytes.Buffer
	if _, err := FinalizeFMP4(context.Background(), bytes.NewReader(fmp4Buf.Bytes()), &progBuf, FinalizeOptions{}); err != nil {
		t.Fatalf("FinalizeFMP4 across 33-bit wrap: %v", err)
	}
	parsed, err := mp4.DecodeFile(bytes.NewReader(progBuf.Bytes()))
	if err != nil {
		t.Fatalf("DecodeFile: %v", err)
	}
	durSec := float64(parsed.Moov.Mvhd.Duration) / float64(parsed.Moov.Mvhd.Timescale)
	if math.Abs(durSec-2.0) > 0.15 {
		t.Fatalf("wrapped duration = %.3fs, want ~2.0s", durSec)
	}
}

func TestTSRemuxerDiscontinuityAndIncompatibleCodecRejection(t *testing.T) {
	t.Parallel()
	const step = int64(3000)
	seg0 := buildSynthTSSegmentH264(t, 135000, 30, step, 44100, false, true)
	// Discontinuity resets TS clock back to 90000 (1.0s) with same codec/SPS/PPS.
	seg1 := buildSynthTSSegmentH264(t, 90000, 30, step, 44100, false, true)
	// Second discontinuity resets back to 0.
	seg2 := buildSynthTSSegmentH264(t, 0, 30, step, 44100, false, true)

	var fmp4Buf bytes.Buffer
	rm := NewTSRemuxer(&fmp4Buf, FMP4WriterOptions{})
	if err := rm.FeedSegment(context.Background(), seg0, false); err != nil {
		t.Fatalf("FeedSegment(0): %v", err)
	}
	if err := rm.FeedSegment(context.Background(), seg1, true); err != nil {
		t.Fatalf("FeedSegment(1 disc): %v", err)
	}
	if err := rm.FeedSegment(context.Background(), seg2, true); err != nil {
		t.Fatalf("FeedSegment(2 disc): %v", err)
	}
	if err := rm.Finish(); err != nil {
		t.Fatalf("Finish: %v", err)
	}

	var progBuf bytes.Buffer
	if _, err := FinalizeFMP4(context.Background(), bytes.NewReader(fmp4Buf.Bytes()), &progBuf, FinalizeOptions{}); err != nil {
		t.Fatalf("FinalizeFMP4 after discontinuities: %v", err)
	}
	parsed, err := mp4.DecodeFile(bytes.NewReader(progBuf.Bytes()))
	if err != nil {
		t.Fatalf("DecodeFile: %v", err)
	}
	durSec := float64(parsed.Moov.Mvhd.Duration) / float64(parsed.Moov.Mvhd.Timescale)
	if math.Abs(durSec-3.0) > 0.2 {
		t.Fatalf("discontinuity combined duration = %.3fs, want ~3.0s", durSec)
	}

	// Incompatible mid-stream resolution/SPS change must be rejected cleanly with *UnsupportedError.
	segHevcRes1 := buildSynthTSSegmentH265(t, 0, 15, 3600, testHEVCSPS1Hex, 48000)
	segHevcRes2 := buildSynthTSSegmentH265(t, 0, 15, 3600, testHEVCSPS2Hex, 48000)
	var badBuf bytes.Buffer
	rmBad := NewTSRemuxer(&badBuf, FMP4WriterOptions{})
	if err := rmBad.FeedSegment(context.Background(), segHevcRes1, false); err != nil {
		t.Fatalf("FeedSegment(res1): %v", err)
	}
	if err := rmBad.FeedSegment(context.Background(), segHevcRes2, true); !IsUnsupported(err) {
		t.Fatalf("expected *UnsupportedError on mid-stream resolution switch, got %v", err)
	}
}

func TestFMP4SegmentDiscontinuityRebaseAndEncryptionRejection(t *testing.T) {
	t.Parallel()
	sps := mustDecodeHex(t, testAVCSPSHex)
	pps := mustDecodeHex(t, testAVCPPSHex)
	idr := mustDecodeHex(t, testAVCIDRHex)
	sampleData := PackLengthPrefixedNALUs([][]byte{idr})

	vCfg, err := NewAVCVideoConfig([][]byte{sps}, [][]byte{pps})
	if err != nil {
		t.Fatal(err)
	}
	initBytes, vID, _, err := EncodeInitSegment(vCfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	info, err := ValidateFMP4Init(initBytes, false)
	if err != nil {
		t.Fatalf("ValidateFMP4Init: %v", err)
	}

	makeFrag := func(seq uint32, baseDTS uint64, frames int) []byte {
		frag, fErr := mp4.CreateFragment(seq, vID)
		if fErr != nil {
			t.Fatal(fErr)
		}
		for i := 0; i < frames; i++ {
			frag.AddFullSample(mp4.FullSample{
				Sample:     mp4.Sample{Flags: mp4.SyncSampleFlags, Dur: 3000, Size: uint32(len(sampleData))},
				DecodeTime: baseDTS + uint64(i)*3000,
				Data:       sampleData,
			})
		}
		var b bytes.Buffer
		if err := frag.Encode(&b); err != nil {
			t.Fatal(err)
		}
		return b.Bytes()
	}

	var combined bytes.Buffer
	combined.Write(initBytes)
	tl := FMP4SegmentTimeline{}

	f0, tl, err := ValidateAndNormalizeFMP4Segment(makeFrag(1, 0, 30), info, false, tl, nil)
	if err != nil {
		t.Fatalf("seg0: %v", err)
	}
	combined.Write(f0)

	// Discontinuity jumps forward to 500s, followed by a normal continuation segment at 501s.
	f1, tl, err := ValidateAndNormalizeFMP4Segment(makeFrag(1, 500*90000, 30), info, true, tl, nil)
	if err != nil {
		t.Fatalf("seg1 disc(500s): %v", err)
	}
	combined.Write(f1)

	f2, tl, err := ValidateAndNormalizeFMP4Segment(makeFrag(2, 501*90000, 30), info, false, tl, nil)
	if err != nil {
		t.Fatalf("seg2 cont(501s): %v", err)
	}
	combined.Write(f2)

	var prog bytes.Buffer
	if _, err := FinalizeFMP4(context.Background(), bytes.NewReader(combined.Bytes()), &prog, FinalizeOptions{}); err != nil {
		t.Fatalf("FinalizeFMP4(forward disc): %v", err)
	}
	parsed, err := mp4.DecodeFile(bytes.NewReader(prog.Bytes()))
	if err != nil {
		t.Fatalf("DecodeFile: %v", err)
	}
	durSec := float64(parsed.Moov.Mvhd.Duration) / float64(parsed.Moov.Mvhd.Timescale)
	if math.Abs(durSec-3.0) > 0.1 {
		t.Fatalf("rebased forward-disc fMP4 duration = %.3fs, want 3.0s", durSec)
	}

	// Short prefix (< 1s): 0..0.6s -> discontinuity -> 0..0.5s -> 0.5..1.0s (total 1.6s, zero overlap).
	var shortBuf bytes.Buffer
	shortBuf.Write(initBytes)
	shortTL := FMP4SegmentTimeline{}
	s0, shortTL, err := ValidateAndNormalizeFMP4Segment(makeFrag(1, 0, 18), info, false, shortTL, nil) // 0.6s
	if err != nil {
		t.Fatalf("short seg0: %v", err)
	}
	shortBuf.Write(s0)
	s1, shortTL, err := ValidateAndNormalizeFMP4Segment(makeFrag(1, 0, 15), info, true, shortTL, nil) // 0.5s
	if err != nil {
		t.Fatalf("short seg1: %v", err)
	}
	shortBuf.Write(s1)
	s2, shortTL, err := ValidateAndNormalizeFMP4Segment(makeFrag(2, 15*3000, 15), info, false, shortTL, nil) // 0.5s
	if err != nil {
		t.Fatalf("short seg2: %v", err)
	}
	shortBuf.Write(s2)
	var shortProg bytes.Buffer
	if _, err := FinalizeFMP4(context.Background(), bytes.NewReader(shortBuf.Bytes()), &shortProg, FinalizeOptions{}); err != nil {
		t.Fatalf("FinalizeFMP4(short-prefix disc): %v", err)
	}
	shortParsed, err := mp4.DecodeFile(bytes.NewReader(shortProg.Bytes()))
	if err != nil {
		t.Fatalf("DecodeFile(short-prefix): %v", err)
	}
	shortDur := float64(shortParsed.Moov.Mvhd.Duration) / float64(shortParsed.Moov.Mvhd.Timescale)
	if math.Abs(shortDur-1.6) > 0.1 {
		t.Fatalf("short-prefix rebased fMP4 duration = %.3fs, want 1.6s", shortDur)
	}

	// Reject CENC pssh box in init segment.
	encInit := append([]byte(nil), initBytes...)
	pssh := &mp4.PsshBox{SystemID: make([]byte, 16), Data: []byte{1, 2, 3, 4}}
	var pBuf bytes.Buffer
	if err := pssh.Encode(&pBuf); err != nil {
		t.Fatal(err)
	}
	encInit = append(encInit, pBuf.Bytes()...)
	if _, err := ValidateFMP4Init(encInit, false); !IsEncrypted(err) {
		t.Fatalf("expected *EncryptedError for pssh init, got %v", err)
	}
}

// virtualSparseFMP4 presents a valid >4 GiB fragmented MP4 over io.ReadSeeker
// without allocating 4 GiB of memory or writing 4 GiB to disk.
type virtualSparseFMP4 struct {
	spans []virtualSpan
	total int64
	pos   int64
}

type virtualSpan struct {
	start int64
	end   int64
	data  []byte // nil means virtual zero payload
}

func (v *virtualSparseFMP4) addBytes(b []byte) int64 {
	start := v.total
	v.spans = append(v.spans, virtualSpan{start: start, end: start + int64(len(b)), data: b})
	v.total += int64(len(b))
	return start
}

func (v *virtualSparseFMP4) addZeros(n int64) int64 {
	start := v.total
	v.spans = append(v.spans, virtualSpan{start: start, end: start + n, data: nil})
	v.total += n
	return start
}

func (v *virtualSparseFMP4) Read(p []byte) (int, error) {
	if v.pos >= v.total {
		return 0, io.EOF
	}
	for _, sp := range v.spans {
		if v.pos >= sp.start && v.pos < sp.end {
			avail := sp.end - v.pos
			n := int64(len(p))
			if n > avail {
				n = avail
			}
			if sp.data != nil {
				off := v.pos - sp.start
				copy(p[:n], sp.data[off:off+n])
			}
			// For virtual zero spans, avoid zeroing 1 MiB per call to stay fast under -race.
			v.pos += n
			return int(n), nil
		}
	}
	return 0, io.EOF
}

func (v *virtualSparseFMP4) Seek(offset int64, whence int) (int64, error) {
	var target int64
	switch whence {
	case io.SeekStart:
		target = offset
	case io.SeekCurrent:
		target = v.pos + offset
	case io.SeekEnd:
		target = v.total + offset
	default:
		return 0, errors.New("invalid whence")
	}
	if target < 0 {
		return 0, errors.New("negative seek")
	}
	v.pos = target
	return target, nil
}

type headCaptureSink struct {
	limit   int64
	head    []byte
	written int64
}

func (s *headCaptureSink) Write(p []byte) (int, error) {
	if s.written < s.limit {
		rem := s.limit - s.written
		take := int64(len(p))
		if take > rem {
			take = rem
		}
		s.head = append(s.head, p[:take]...)
	}
	s.written += int64(len(p))
	return len(p), nil
}

func TestFinalizeFMP4Over4GiBCo64(t *testing.T) {
	t.Parallel()
	sps := mustDecodeHex(t, testAVCSPSHex)
	pps := mustDecodeHex(t, testAVCPPSHex)
	idr := mustDecodeHex(t, testAVCIDRHex)
	realSample := PackLengthPrefixedNALUs([][]byte{idr})

	vCfg, err := NewAVCVideoConfig([][]byte{sps}, [][]byte{pps})
	if err != nil {
		t.Fatal(err)
	}
	initBytes, vID, _, err := EncodeInitSegment(vCfg, nil)
	if err != nil {
		t.Fatal(err)
	}

	// Build a fragmented MP4 whose combined sample payload exceeds 4 GiB:
	// Fragment 1 has two large 2.05 GiB samples (total > 4.1 GiB, each < MaxUint32),
	// Fragment 2 has a normal sample sitting strictly past 4 GiB.
	const bigSampleSize uint32 = 2_200_000_000 // ~2.05 GiB (< MaxUint32)
	const bigSamples = 2
	bigPayloadTotal := uint64(bigSampleSize) * bigSamples // 4,400,000,000 bytes (> 4 GiB!)

	frag1, err := mp4.CreateFragment(1, vID)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < bigSamples; i++ {
		frag1.AddSample(mp4.Sample{
			Flags: mp4.SyncSampleFlags,
			Dur:   3000,
			Size:  bigSampleSize,
		}, uint64(i)*3000)
	}
	frag1.Mdat.SetLazyDataSize(bigPayloadTotal)
	var frag1Hdr bytes.Buffer
	if err := frag1.Encode(&frag1Hdr); err != nil {
		t.Fatalf("encode frag1 header: %v", err)
	}

	frag2, err := mp4.CreateFragment(2, vID)
	if err != nil {
		t.Fatal(err)
	}
	frag2.AddFullSample(mp4.FullSample{
		Sample:     mp4.Sample{Flags: mp4.SyncSampleFlags, Dur: 3000, Size: uint32(len(realSample))},
		DecodeTime: uint64(bigSamples) * 3000,
		Data:       realSample,
	})
	var frag2Bytes bytes.Buffer
	if err := frag2.Encode(&frag2Bytes); err != nil {
		t.Fatalf("encode frag2: %v", err)
	}

	src := &virtualSparseFMP4{}
	src.addBytes(initBytes)
	src.addBytes(frag1Hdr.Bytes())
	src.addZeros(int64(bigPayloadTotal))
	src.addBytes(frag2Bytes.Bytes())

	sink := &headCaptureSink{limit: 64 << 10}
	res, err := FinalizeFMP4(context.Background(), src, sink, FinalizeOptions{
		SkipHash: true,
	})
	if err != nil {
		t.Fatalf("FinalizeFMP4(>4GiB): %v", err)
	}
	if res.WrittenBytes <= math.MaxUint32 {
		t.Fatalf("expected >4 GiB progressive output, got %d bytes", res.WrittenBytes)
	}

	// Re-mount the captured progressive header + virtual mdat payload and decode
	// with mp4.DecodeFile(DecModeLazyMdat) to verify co64 + 64-bit mdat header!
	outReader := &virtualSparseFMP4{}
	outReader.addBytes(sink.head)
	outReader.addZeros(res.WrittenBytes - int64(len(sink.head)))

	parsed, err := mp4.DecodeFile(outReader, mp4.WithDecodeMode(mp4.DecModeLazyMdat))
	if err != nil {
		t.Fatalf("DecodeFile(>4GiB progressive): %v", err)
	}
	if parsed.IsFragmented() || parsed.Moov == nil || parsed.Mdat == nil {
		t.Fatalf("expected progressive moov+mdat, got frag=%v moov=%v mdat=%v", parsed.IsFragmented(), parsed.Moov != nil, parsed.Mdat != nil)
	}
	if parsed.Moov.StartPos >= parsed.Mdat.StartPos {
		t.Fatalf("moov (%d) must precede mdat (%d)", parsed.Moov.StartPos, parsed.Mdat.StartPos)
	}
	if parsed.Mdat.HeaderSize() != 16 || parsed.Mdat.Size() <= math.MaxUint32 {
		t.Fatalf("expected 64-bit mdat header (16B) and >4GiB size, got hdr=%d size=%d", parsed.Mdat.HeaderSize(), parsed.Mdat.Size())
	}
	stbl := parsed.Moov.Traks[0].Mdia.Minf.Stbl
	if stbl.Stco != nil {
		t.Fatalf("expected stco to be replaced by co64 for >4GiB output")
	}
	if stbl.Co64 == nil || len(stbl.Co64.ChunkOffset) != 2 {
		t.Fatalf("expected 2 co64 chunk offsets, got %+v", stbl.Co64)
	}
	if stbl.Co64.ChunkOffset[1] <= math.MaxUint32 {
		t.Fatalf("expected second chunk offset > 4 GiB, got %d", stbl.Co64.ChunkOffset[1])
	}
	// Verify raw 64-bit mdat largesize bytes directly in captured header.
	mdatStart := int(parsed.Mdat.StartPos)
	if string(sink.head[mdatStart+4:mdatStart+8]) != "mdat" {
		t.Fatalf("expected mdat fourcc at %d", mdatStart)
	}
	if binary.BigEndian.Uint32(sink.head[mdatStart:mdatStart+4]) != 1 {
		t.Fatalf("expected mdat 32-bit size == 1 (largesize sentinel)")
	}
	if gotLarge := binary.BigEndian.Uint64(sink.head[mdatStart+8 : mdatStart+16]); gotLarge != parsed.Mdat.Size() {
		t.Fatalf("mdat largesize = %d, want %d", gotLarge, parsed.Mdat.Size())
	}
}

func TestTSRemuxerAudioOnlyRendition(t *testing.T) {
	t.Parallel()
	aTrack := &mpegts.Track{
		PID: 257,
		Codec: &codecs.MPEG4Audio{
			Config: mpeg4audio.Config{
				Type:          mpeg4audio.ObjectTypeAACLC,
				SampleRate:    48000,
				ChannelConfig: 2,
			},
		},
	}
	var segBuf bytes.Buffer
	w := &mpegts.Writer{W: &segBuf, Tracks: []*mpegts.Track{aTrack}}
	if err := w.Initialize(); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 47; i++ {
		pts := int64(90000) + int64(mulDiv64(uint64(i)*1024, uint64(VideoTimescale), 48000))
		if err := w.WriteMPEG4Audio(aTrack, pts, [][]byte{testAACFrame}); err != nil {
			t.Fatal(err)
		}
	}

	var fmp4Buf bytes.Buffer
	rm := NewTSRemuxer(&fmp4Buf, FMP4WriterOptions{AudioOnly: true})
	if err := rm.FeedSegment(context.Background(), segBuf.Bytes(), false); err != nil {
		t.Fatalf("FeedSegment(audio-only): %v", err)
	}
	if err := rm.Finish(); err != nil {
		t.Fatalf("Finish: %v", err)
	}
	var prog bytes.Buffer
	res, err := FinalizeFMP4(context.Background(), bytes.NewReader(fmp4Buf.Bytes()), &prog, FinalizeOptions{AllowAudioOnly: true})
	if err != nil {
		t.Fatalf("FinalizeFMP4(audio-only): %v", err)
	}
	if res.HasVideo || !res.HasAudio {
		t.Fatalf("expected audio-only result, got %+v", res)
	}
}

func TestFMP4MultiTrackTfdtV0ToV1DataOffsetExactness(t *testing.T) {
	t.Parallel()
	sps := mustDecodeHex(t, testAVCSPSHex)
	pps := mustDecodeHex(t, testAVCPPSHex)
	vCfg, err := NewAVCVideoConfig([][]byte{sps}, [][]byte{pps})
	if err != nil {
		t.Fatal(err)
	}
	aCfg, err := AudioConfigFromMPEG4Audio(mpeg4audio.Config{
		Type:          mpeg4audio.ObjectTypeAACLC,
		SampleRate:    48000,
		ChannelConfig: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	initBytes, vID, aID, err := EncodeInitSegment(vCfg, aCfg)
	if err != nil {
		t.Fatal(err)
	}
	info, err := ValidateFMP4Init(initBytes, false)
	if err != nil {
		t.Fatalf("ValidateFMP4Init: %v", err)
	}

	// Distinct recognizable payloads so any 4-byte or 8-byte DataOffset shift is caught immediately.
	wantVideo0 := PackLengthPrefixedNALUs([][]byte{[]byte{0x65, 0xAA, 0xBB, 0xCC, 0xDD, 0x11, 0x22, 0x33}})
	wantVideo1 := PackLengthPrefixedNALUs([][]byte{[]byte{0x65, 0x55, 0x66, 0x77, 0x88, 0x99, 0x0A, 0x0B}})
	wantAudio0 := []byte{0x21, 0x10, 0xA1, 0xA2, 0xA3, 0xA4, 0xA5, 0xA6}
	wantAudio1 := []byte{0x21, 0x10, 0xB1, 0xB2, 0xB3, 0xB4, 0xB5, 0xB6}

	buildMultiTrackFrag := func(seq uint32, vDTS, aDTS uint64, vData, aData []byte, vTfdtVer, aTfdtVer byte) []byte {
		frag, fErr := mp4.CreateMultiTrackFragment(seq, []uint32{vID, aID})
		if fErr != nil {
			t.Fatal(fErr)
		}
		if err := frag.AddFullSampleToTrack(mp4.FullSample{
			Sample:     mp4.Sample{Flags: mp4.SyncSampleFlags, Dur: 3000, Size: uint32(len(vData))},
			DecodeTime: vDTS,
			Data:       vData,
		}, vID); err != nil {
			t.Fatal(err)
		}
		if err := frag.AddFullSampleToTrack(mp4.FullSample{
			Sample:     mp4.Sample{Flags: mp4.SyncSampleFlags, Dur: 1024, Size: uint32(len(aData))},
			DecodeTime: aDTS,
			Data:       aData,
		}, aID); err != nil {
			t.Fatal(err)
		}
		for _, traf := range frag.Moof.Trafs {
			if traf.Tfhd.TrackID == vID && traf.Tfdt != nil {
				traf.Tfdt.Version = vTfdtVer
			}
			if traf.Tfhd.TrackID == aID && traf.Tfdt != nil {
				traf.Tfdt.Version = aTfdtVer
			}
		}
		var buf bytes.Buffer
		if err := frag.Encode(&buf); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}

	// Seg 0 ends past math.MaxUint32 on BOTH tracks (tfdt version 1), while Seg 1 starts at 0
	// with tfdt version 0 -> rebasing Seg 1 widens BOTH tracks v0 -> v1 (+8 bytes in moof!).
	baseV := uint64(math.MaxUint32) + 90000
	baseA := uint64(math.MaxUint32) + 48000
	seg0 := buildMultiTrackFrag(1, baseV, baseA, wantVideo0, wantAudio0, 1, 1)
	seg1 := buildMultiTrackFrag(1, 0, 0, wantVideo1, wantAudio1, 0, 0)

	var combined bytes.Buffer
	combined.Write(initBytes)
	tl := FMP4SegmentTimeline{}
	n0, tl, err := ValidateAndNormalizeFMP4Segment(seg0, info, false, tl, nil)
	if err != nil {
		t.Fatalf("seg0: %v", err)
	}
	combined.Write(n0)
	n1, tl, err := ValidateAndNormalizeFMP4Segment(seg1, info, true, tl, nil)
	if err != nil {
		t.Fatalf("seg1(v0->v1): %v", err)
	}
	combined.Write(n1)

	var prog bytes.Buffer
	if _, err := FinalizeFMP4(context.Background(), bytes.NewReader(combined.Bytes()), &prog, FinalizeOptions{}); err != nil {
		t.Fatalf("FinalizeFMP4: %v", err)
	}
	parsed, err := mp4.DecodeFile(bytes.NewReader(prog.Bytes()))
	if err != nil {
		t.Fatalf("DecodeFile: %v", err)
	}
	rawProg := prog.Bytes()
	readTrackSamples := func(trak *mp4.TrakBox) [][]byte {
		stbl := trak.Mdia.Minf.Stbl
		var out [][]byte
		var offsets []uint64
		if stbl.Stco != nil {
			for _, o := range stbl.Stco.ChunkOffset {
				offsets = append(offsets, uint64(o))
			}
		} else if stbl.Co64 != nil {
			offsets = append(offsets, stbl.Co64.ChunkOffset...)
		}
		for cIdx, off := range offsets {
			chunk, cErr := stbl.Stsc.GetChunk(uint32(cIdx + 1))
			if cErr != nil {
				t.Fatalf("Stsc.GetChunk(%d): %v", cIdx+1, cErr)
			}
			cur := off
			for k := uint32(0); k < chunk.NrSamples; k++ {
				sz := uint64(stbl.Stsz.GetSampleSize(int(chunk.StartSampleNr + k)))
				out = append(out, append([]byte(nil), rawProg[cur:cur+sz]...))
				cur += sz
			}
		}
		return out
	}

	var gotV, gotA [][]byte
	for _, trak := range parsed.Moov.Traks {
		switch trak.Mdia.Hdlr.HandlerType {
		case "vide":
			gotV = readTrackSamples(trak)
		case "soun":
			gotA = readTrackSamples(trak)
		}
	}
	if len(gotV) != 2 || !bytes.Equal(gotV[0], wantVideo0) || !bytes.Equal(gotV[1], wantVideo1) {
		t.Fatalf("video samples corrupted after v0->v1 rebase: got=%x,%x want=%x,%x", gotV[0], gotV[1], wantVideo0, wantVideo1)
	}
	if len(gotA) != 2 || !bytes.Equal(gotA[0], wantAudio0) || !bytes.Equal(gotA[1], wantAudio1) {
		t.Fatalf("audio samples corrupted after v0->v1 rebase: got=%x,%x want=%x,%x", gotA[0], gotA[1], wantAudio0, wantAudio1)
	}
}

func TestFMP4WriterDelayedAudioPreservedAndEmptyAudioTrackStripped(t *testing.T) {
	t.Parallel()
	sps := mustDecodeHex(t, testAVCSPSHex)
	pps := mustDecodeHex(t, testAVCPPSHex)
	idr := mustDecodeHex(t, testAVCIDRHex)
	vSample := PackLengthPrefixedNALUs([][]byte{idr})
	vCfg, err := NewAVCVideoConfig([][]byte{sps}, [][]byte{pps})
	if err != nil {
		t.Fatal(err)
	}
	aCfg, err := AudioConfigFromMPEG4Audio(mpeg4audio.Config{
		Type:          mpeg4audio.ObjectTypeAACLC,
		SampleRate:    48000,
		ChannelConfig: 2,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Case 1: SetAudioConfig before first GOP flush, but audio samples only arrive in GOP 2.
	var delayedBuf bytes.Buffer
	w1 := NewFMP4Writer(&delayedBuf, FMP4WriterOptions{})
	if err := w1.SetVideoConfig(vCfg); err != nil {
		t.Fatal(err)
	}
	if err := w1.SetAudioConfig(aCfg); err != nil {
		t.Fatal(err)
	}
	// GOP 1 (video only -> triggers writeInitSegment before any audio sample arrives).
	for i := 0; i < 30; i++ {
		if err := w1.AddVideoSample(uint64(i)*3000, 0, i == 0, vSample); err != nil {
			t.Fatal(err)
		}
	}
	if err := w1.Flush(); err != nil {
		t.Fatal(err)
	}
	// GOP 2 (video + audio).
	for i := 30; i < 60; i++ {
		if err := w1.AddVideoSample(uint64(i)*3000, 0, i == 30, vSample); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 47; i++ {
		if err := w1.AddAudioSample(48000+uint64(i)*1024, testAACFrame); err != nil {
			t.Fatal(err)
		}
	}
	if err := w1.Flush(); err != nil {
		t.Fatal(err)
	}

	var prog1 bytes.Buffer
	res1, err := FinalizeFMP4(context.Background(), bytes.NewReader(delayedBuf.Bytes()), &prog1, FinalizeOptions{})
	if err != nil {
		t.Fatalf("FinalizeFMP4(delayed audio): %v", err)
	}
	if !res1.HasVideo || !res1.HasAudio {
		t.Fatalf("delayed audio was dropped: %+v", res1)
	}

	// Case 2: SetAudioConfig called (e.g. PMT declared AAC), yet zero audio samples ever arrive ->
	// FinalizeFMP4 strips the empty audio track cleanly.
	var emptyAudBuf bytes.Buffer
	w2 := NewFMP4Writer(&emptyAudBuf, FMP4WriterOptions{})
	if err := w2.SetVideoConfig(vCfg); err != nil {
		t.Fatal(err)
	}
	if err := w2.SetAudioConfig(aCfg); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 30; i++ {
		if err := w2.AddVideoSample(uint64(i)*3000, 0, i == 0, vSample); err != nil {
			t.Fatal(err)
		}
	}
	if err := w2.Flush(); err != nil {
		t.Fatal(err)
	}
	var prog2 bytes.Buffer
	res2, err := FinalizeFMP4(context.Background(), bytes.NewReader(emptyAudBuf.Bytes()), &prog2, FinalizeOptions{})
	if err != nil {
		t.Fatalf("FinalizeFMP4(zero-sample audio track): %v", err)
	}
	if !res2.HasVideo || res2.HasAudio {
		t.Fatalf("expected empty audio track stripped cleanly, got %+v", res2)
	}
}

func TestFinalizeFMP4_OnProgressReportsMonotonicBytesAndCompletion(t *testing.T) {
	t.Parallel()
	sps := mustDecodeHex(t, testAVCSPSHex)
	pps := mustDecodeHex(t, testAVCPPSHex)
	idr := mustDecodeHex(t, testAVCIDRHex)
	vSample := PackLengthPrefixedNALUs([][]byte{idr})

	vCfg, err := NewAVCVideoConfig([][]byte{sps}, [][]byte{pps})
	if err != nil {
		t.Fatal(err)
	}
	var srcBuf bytes.Buffer
	w := NewFMP4Writer(&srcBuf, FMP4WriterOptions{})
	if err := w.SetVideoConfig(vCfg); err != nil {
		t.Fatal(err)
	}
	for gop := 0; gop < 4; gop++ {
		for i := 0; i < 30; i++ {
			dts := uint64(gop*30+i) * 3000
			if err := w.AddVideoSample(dts, 0, i == 0, vSample); err != nil {
				t.Fatal(err)
			}
		}
		if err := w.Flush(); err != nil {
			t.Fatal(err)
		}
	}

	type tick struct{ written, total int64 }
	var ticks []tick
	var out bytes.Buffer
	res, err := FinalizeFMP4(context.Background(), bytes.NewReader(srcBuf.Bytes()), &out, FinalizeOptions{
		OnProgress: func(writtenBytes, totalBytes int64) {
			ticks = append(ticks, tick{written: writtenBytes, total: totalBytes})
		},
	})
	if err != nil {
		t.Fatalf("FinalizeFMP4: %v", err)
	}
	if len(ticks) == 0 {
		t.Fatal("expected OnProgress to be called at least once")
	}
	var prev int64
	for i, tk := range ticks {
		if tk.written <= 0 || tk.written < prev || tk.total < tk.written {
			t.Fatalf("tick[%d] invalid monotonicity/bounds: %+v (prev=%d)", i, tk, prev)
		}
		prev = tk.written
	}
	last := ticks[len(ticks)-1]
	if last.written != res.WrittenBytes || last.total != res.WrittenBytes {
		t.Fatalf("final tick = %+v, want written=total=%d", last, res.WrittenBytes)
	}
}
