//go:build windows

package player

import (
	"context"
	"image/jpeg"
	"os"
	"path/filepath"
	"testing"

	"github.com/chialecode/trace/internal/download"
)

func TestExtractVideoFrameJPEG(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	rawM4S, err := download.BuildSyntheticVideoM4S(30, 30)
	if err != nil {
		t.Fatalf("BuildSyntheticVideoM4S: %v", err)
	}
	m4sPath := filepath.Join(dir, "video.m4s")
	if err := os.WriteFile(m4sPath, rawM4S, 0o600); err != nil {
		t.Fatalf("write m4s: %v", err)
	}
	mp4Path := filepath.Join(dir, "video.mp4")
	if _, err := download.MuxDASHFiles(m4sPath, "", mp4Path); err != nil {
		t.Fatalf("MuxDASHFiles: %v", err)
	}

	outJPG := filepath.Join(dir, "cover.jpg")
	if err := ExtractVideoFrameJPEG(context.Background(), mp4Path, outJPG, 0.2); err != nil {
		t.Fatalf("ExtractVideoFrameJPEG: %v", err)
	}
	f, err := os.Open(outJPG)
	if err != nil {
		t.Fatalf("open cover.jpg: %v", err)
	}
	defer f.Close()
	cfg, err := jpeg.DecodeConfig(f)
	if err != nil {
		t.Fatalf("jpeg.DecodeConfig: %v", err)
	}
	if cfg.Width != 640 || cfg.Height != 360 {
		t.Fatalf("decoded cover dimensions = %dx%d, want 640x360", cfg.Width, cfg.Height)
	}
}
