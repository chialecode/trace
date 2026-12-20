package companionclient

import (
	"sync"
	"sync/atomic"
	"time"

	"trace.invalid/trace/internal/companionapi"
)

type transferCategory uint8

const (
	transferCatAPI transferCategory = iota
	transferCatImage
	transferCatMedia
)

// TransferSnapshot captures lock-free, privacy-safe transfer metrics for the
// active companion session (no URLs, paths, tokens, or PII).
type TransferSnapshot struct {
	TotalBytes         int64
	APIBytes           int64
	ImageBytes         int64
	MediaBytes         int64
	ActiveTransfers    int64
	TotalRequests      int64
	RetriedRequests    int64
	CoalescedRequests  int64
	RangeResumes       int64
	ThroughputBytesSec float64
	LastLatencyMs      int64
}

// TransferStats tracks transfer throughput, active concurrency, retries,
// request coalescing, and Range resumes across a companion client or proxy.
type TransferStats struct {
	logMu             sync.Mutex
	events            []companionapi.MobileLogEvent
	totalBytes        atomic.Int64
	apiBytes          atomic.Int64
	imageBytes        atomic.Int64
	mediaBytes        atomic.Int64
	activeTransfers   atomic.Int64
	totalRequests     atomic.Int64
	retriedRequests   atomic.Int64
	coalescedRequests atomic.Int64
	rangeResumes      atomic.Int64
	lastLatencyMs     atomic.Int64

	rateMu      sync.Mutex
	ewmaBytesS  float64
	lastSampleT time.Time
}

func (s *TransferStats) begin() time.Time {
	if s == nil {
		return time.Time{}
	}
	s.activeTransfers.Add(1)
	s.totalRequests.Add(1)
	return time.Now()
}

func (s *TransferStats) end(start time.Time, cat transferCategory, n int64) {
	if s == nil {
		return
	}
	if s.activeTransfers.Add(-1) < 0 {
		s.activeTransfers.Store(0)
	}
	if !start.IsZero() {
		dur := time.Since(start)
		s.lastLatencyMs.Store(dur.Milliseconds())
		if n > 0 {
			s.recordBytes(cat, n, dur)
		}
	} else if n > 0 {
		s.recordBytes(cat, n, 0)
	}
}

func (s *TransferStats) recordBytes(cat transferCategory, n int64, dur time.Duration) {
	if s == nil || n <= 0 {
		return
	}
	s.totalBytes.Add(n)
	switch cat {
	case transferCatAPI:
		s.apiBytes.Add(n)
	case transferCatImage:
		s.imageBytes.Add(n)
	case transferCatMedia:
		s.mediaBytes.Add(n)
	}

	if dur <= 0 {
		return
	}
	sec := dur.Seconds()
	if sec < 0.001 {
		sec = 0.001
	}
	instRate := float64(n) / sec
	now := time.Now()

	s.rateMu.Lock()
	if s.lastSampleT.IsZero() || now.Sub(s.lastSampleT) > 5*time.Second || s.ewmaBytesS <= 0 {
		s.ewmaBytesS = instRate
	} else {
		const alpha = 0.35
		s.ewmaBytesS = alpha*instRate + (1-alpha)*s.ewmaBytesS
	}
	s.lastSampleT = now
	s.rateMu.Unlock()
}

func (s *TransferStats) recordRetry() {
	if s != nil {
		s.retriedRequests.Add(1)
	}
}

func (s *TransferStats) recordCoalesced() {
	if s != nil {
		s.coalescedRequests.Add(1)
	}
}

func (s *TransferStats) recordRangeResume() {
	if s != nil {
		s.rangeResumes.Add(1)
	}
}

// Snapshot returns a point-in-time copy of all transfer counters.
func (s *TransferStats) Snapshot() TransferSnapshot {
	if s == nil {
		return TransferSnapshot{}
	}
	s.rateMu.Lock()
	rate := s.ewmaBytesS
	if !s.lastSampleT.IsZero() && time.Since(s.lastSampleT) > 10*time.Second && s.activeTransfers.Load() == 0 {
		rate = 0
	}
	s.rateMu.Unlock()

	return TransferSnapshot{
		TotalBytes:         s.totalBytes.Load(),
		APIBytes:           s.apiBytes.Load(),
		ImageBytes:         s.imageBytes.Load(),
		MediaBytes:         s.mediaBytes.Load(),
		ActiveTransfers:    s.activeTransfers.Load(),
		TotalRequests:      s.totalRequests.Load(),
		RetriedRequests:    s.retriedRequests.Load(),
		CoalescedRequests:  s.coalescedRequests.Load(),
		RangeResumes:       s.rangeResumes.Load(),
		ThroughputBytesSec: rate,
		LastLatencyMs:      s.lastLatencyMs.Load(),
	}
}

// Reset clears all counters (called when a session closes).
func (s *TransferStats) Reset() {
	if s == nil {
		return
	}
	s.totalBytes.Store(0)
	s.apiBytes.Store(0)
	s.imageBytes.Store(0)
	s.mediaBytes.Store(0)
	s.activeTransfers.Store(0)
	s.totalRequests.Store(0)
	s.retriedRequests.Store(0)
	s.coalescedRequests.Store(0)
	s.rangeResumes.Store(0)
	s.lastLatencyMs.Store(0)
	s.rateMu.Lock()
	s.ewmaBytesS = 0
	s.lastSampleT = time.Time{}
	s.rateMu.Unlock()
}
