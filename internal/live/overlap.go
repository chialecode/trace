package live

import (
	"github.com/Eyevinn/mp4ff/mp4"
	"trace.invalid/trace/internal/hlsremux"
)

// trimFragmentOverlaps delegates to the shared Layer 1 fMP4 overlap trimmer.
func trimFragmentOverlaps(f *mp4.File) int {
	return hlsremux.TrimFragmentOverlaps(f)
}

// fragmentTimelineSec delegates to the shared Layer 1 fMP4 timeline calculator.
func fragmentTimelineSec(f *mp4.File) float64 {
	return hlsremux.FragmentTimelineSec(f)
}
