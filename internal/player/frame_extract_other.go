//go:build !windows

package player

import "context"

// ExtractVideoFrameJPEG is unsupported on non-Windows builds without Media Foundation.
func ExtractVideoFrameJPEG(ctx context.Context, videoPath, outJPEGPath string, atSec float64) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	return ErrMissingCodec
}
