//go:build windows

package player

import (
	"context"
	"fmt"
	"image/jpeg"
	"os"
	"path/filepath"
	"time"
)

// ExtractVideoFrameJPEG decodes a single video frame near atSec using Windows
// Media Foundation (video stream only, without opening any audio device) and
// writes it atomically as JPEG to outJPEGPath.
func ExtractVideoFrameJPEG(ctx context.Context, videoPath, outJPEGPath string, atSec float64) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	dec, err := openMFReader(videoPath, true)
	if err != nil {
		return err
	}
	defer dec.Close()
	if !dec.HasVideo() {
		return fmt.Errorf("player: no video stream in %s", filepath.Base(videoPath))
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	pos := time.Duration(0)
	if atSec > 0 {
		pos = time.Duration(atSec * float64(time.Second))
		if dur := dec.Duration(); dur > 0 && pos >= dur {
			pos = dur / 4
		}
	}
	frame, _, err := dec.DecodeVideoFrameAt(pos, nil)
	if (err != nil || frame == nil || frame.Bounds().Empty()) && pos > 0 {
		frame, _, err = dec.DecodeVideoFrameAt(0, nil)
	}
	if err != nil {
		return err
	}
	if frame == nil || frame.Bounds().Empty() {
		return fmt.Errorf("player: decoded empty video frame")
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	outDir := filepath.Dir(outJPEGPath)
	if err := os.MkdirAll(outDir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(outDir, ".trace-frame-*.part")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	closed := false
	defer func() {
		if !closed {
			_ = tmp.Close()
		}
		if tmpPath != "" {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := jpeg.Encode(tmp, frame, &jpeg.Options{Quality: 88}); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	closed = true
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, outJPEGPath); err != nil {
		return err
	}
	tmpPath = ""
	return nil
}
