package download

import (
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/Eyevinn/mp4ff/mp4"
)

func TestTrackLengthsDisagreeScalesWithLength(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		duration float64
		diff     float64
		want     bool
	}{
		// Real case (2026-11-23): 564.0 s video, 569.1 s audio.
		{"long video, 5.1 s drift (0.9 %)", 569.1, 5.1, false},
		{"long video, 20 s drift (3.5 %)", 569.1, 20, true},
		{"short video keeps the 2 s limit", 60, 2.5, true},
		{"short video within 2 s", 60, 1.9, false},
		{"unknown duration keeps the 2 s limit", 0, 2.5, true},
	}
	for _, tc := range cases {
		got := trackLengthsDisagree(MuxTrackSummary{DurationSec: tc.duration, MaxTrackDiffSec: tc.diff})
		if got != tc.want {
			t.Errorf("%s: trackLengthsDisagree = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestInspectMP4StructureContextMatchesFullInspectAndRejectsInvalid(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	vBytes, err := BuildSyntheticVideoM4S(30, 30)
	if err != nil {
		t.Fatalf("BuildSyntheticVideoM4S: %v", err)
	}
	aBytes, err := BuildSyntheticAudioM4S(47)
	if err != nil {
		t.Fatalf("BuildSyntheticAudioM4S: %v", err)
	}
	vPath := filepath.Join(dir, "v.m4s")
	aPath := filepath.Join(dir, "a.m4s")
	outPath := filepath.Join(dir, "out.mp4")
	if err := os.WriteFile(vPath, vBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(aPath, aBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := MuxDASHFiles(vPath, aPath, outPath); err != nil {
		t.Fatalf("MuxDASHFiles: %v", err)
	}

	full, err := InspectMP4FileContext(context.Background(), outPath)
	if err != nil {
		t.Fatalf("InspectMP4FileContext: %v", err)
	}
	structure, err := InspectMP4StructureContext(context.Background(), outPath)
	if err != nil {
		t.Fatalf("InspectMP4StructureContext: %v", err)
	}
	if full.SHA256 == "" {
		t.Fatal("InspectMP4FileContext returned empty SHA256")
	}
	if structure.SHA256 != "" {
		t.Fatalf("InspectMP4StructureContext returned non-empty SHA256 %q", structure.SHA256)
	}
	fullWithoutHash := full
	fullWithoutHash.SHA256 = ""
	if !reflect.DeepEqual(structure, fullWithoutHash) {
		t.Fatalf("InspectMP4StructureContext mismatch:\ngot:  %+v\nwant: %+v", structure, fullWithoutHash)
	}
	if !structure.MoovBeforeMdat || structure.TrackCount != 2 || structure.FileBytes <= 0 || structure.DurationSec <= 0 {
		t.Fatalf("unexpected structure summary: %+v", structure)
	}

	// Truncated MP4 must be rejected.
	raw, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	truncPath := filepath.Join(dir, "truncated.mp4")
	if err := os.WriteFile(truncPath, raw[:len(raw)-16], 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := InspectMP4StructureContext(context.Background(), truncPath); err == nil {
		t.Fatal("InspectMP4StructureContext accepted truncated MP4")
	}

	// Corrupt non-MP4 payload must be rejected.
	badPath := filepath.Join(dir, "corrupt.mp4")
	if err := os.WriteFile(badPath, []byte("not-an-mp4-container"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := InspectMP4StructureContext(context.Background(), badPath); err == nil {
		t.Fatal("InspectMP4StructureContext accepted corrupt payload")
	}

	// Cancelled context must fail promptly.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := InspectMP4StructureContext(canceledCtx, outPath); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled context err = %v, want context.Canceled", err)
	}
}

func TestMuxTrackSummaryProbesFPSBitrateAndGuardsDegenerateSTTS(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	// 1. 30fps and 60fps MP4s report accurate probed FPS and measured FileBytes*8/DurationSec bitrate.
	for _, wantFPS := range []int{30, 60} {
		raw := buildProgressiveMP4WithSpecs(t, 1280, 720, wantFPS, 64*1024)
		p := filepath.Join(dir, "clip_"+string(rune('0'+wantFPS/10))+"0.mp4")
		if err := os.WriteFile(p, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		summary, err := InspectMP4StructureContext(context.Background(), p)
		if err != nil {
			t.Fatalf("InspectMP4StructureContext(%dfps): %v", wantFPS, err)
		}
		if summary.FPS != wantFPS {
			t.Fatalf("probed FPS = %d, want %d (summary=%+v)", summary.FPS, wantFPS, summary)
		}
		wantBR := int64(math.Round(float64(summary.FileBytes) * 8.0 / summary.DurationSec))
		if summary.Bitrate != wantBR || summary.Bitrate <= 0 {
			t.Fatalf("measured Bitrate = %d, want %d (bytes=%d dur=%.3f)", summary.Bitrate, wantBR, summary.FileBytes, summary.DurationSec)
		}
	}

	// 2. Guard degenerate stts (nil, empty, zero delta, mismatched lengths, absurd FPS) -> FPS == 0 without panic.
	if got := probeVideoTrackFPS(nil); got != 0 {
		t.Fatalf("probeVideoTrackFPS(nil) = %d, want 0", got)
	}
	makeTrak := func(handler string, ts uint32, counts, deltas []uint32) *mp4.TrakBox {
		return &mp4.TrakBox{
			Mdia: &mp4.MdiaBox{
				Hdlr: &mp4.HdlrBox{HandlerType: handler},
				Mdhd: &mp4.MdhdBox{Timescale: ts},
				Minf: &mp4.MinfBox{
					Stbl: &mp4.StblBox{
						Stts: &mp4.SttsBox{
							SampleCount:     counts,
							SampleTimeDelta: deltas,
						},
					},
				},
			},
		}
	}
	for _, tc := range []struct {
		name    string
		handler string
		ts      uint32
		counts  []uint32
		deltas  []uint32
		want    int
	}{
		{"non-video track", "soun", 48000, []uint32{48}, []uint32{1024}, 0},
		{"zero timescale", "vide", 0, []uint32{30}, []uint32{3000}, 0},
		{"empty stts", "vide", 90000, nil, nil, 0},
		{"zero delta", "vide", 90000, []uint32{30}, []uint32{0}, 0},
		{"zero count", "vide", 90000, []uint32{0}, []uint32{3000}, 0},
		{"absurd high fps", "vide", 90000, []uint32{10}, []uint32{1}, 0},
		{"24fps nominal", "vide", 24000, []uint32{48}, []uint32{1001}, 24},
		{"60fps exact", "vide", 90000, []uint32{120}, []uint32{1500}, 60},
	} {
		if got := probeVideoTrackFPS(makeTrak(tc.handler, tc.ts, tc.counts, tc.deltas)); got != tc.want {
			t.Errorf("%s: probeVideoTrackFPS = %d, want %d", tc.name, got, tc.want)
		}
	}
}
