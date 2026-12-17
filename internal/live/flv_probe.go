package live

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"trace.invalid/trace/internal/site"
)

// Douyin "真原画" (real_origin) probe bounds: one connection, at most 6 seconds
// and 8 MiB before the first coded video frame must have arrived. The bytes read
// while probing are replayed to the recorder so the connection is reused.
const (
	defaultRealOriginProbeTimeout  = 6 * time.Second
	defaultRealOriginProbeMaxBytes = 8 << 20
	// realOriginAudioOnlySpanMs ends the probe early once this much audio has
	// arrived without any video configuration or frame (an audio-only stream).
	realOriginAudioOnlySpanMs = 3000
	// realOriginRetryCooldown suppresses re-probing after a rejection or failure
	// so every reconnect of a broken real_origin line does not add probe latency.
	defaultRealOriginRetryCooldown = 10 * time.Minute
	// realOriginResolutionTolerance treats pixel counts within 2% as equal
	// (coded 1088 vs nominal 1080 lines and similar padding differences).
	realOriginResolutionTolerance = 0.02
)

var (
	realOriginProbeTimeout        = defaultRealOriginProbeTimeout
	realOriginProbeMaxBytes int64 = defaultRealOriginProbeMaxBytes
	realOriginRetryCooldown       = defaultRealOriginRetryCooldown
)

var errFLVProbeCap = errors.New("flv probe byte cap reached")

// flvProbeResult is the outcome of probeFLVFirstVideoFrame. conn is non-nil only
// when a video configuration followed by a coded video frame was observed.
type flvProbeResult struct {
	conn   *activeFLVConn
	codec  string // "avc" or "hevc"
	width  int
	height int
	reason string // failure reason for logs (no URLs)
	err    error  // round-stop site error (risk control, rate limit, login) to propagate
}

// cappedTeeReader records everything read from r up to max bytes and fails
// once the cap is reached, bounding probe memory.
type cappedTeeReader struct {
	r   io.Reader
	buf bytes.Buffer
	max int64
}

func (t *cappedTeeReader) Read(p []byte) (int, error) {
	remaining := t.max - int64(t.buf.Len())
	if remaining <= 0 {
		return 0, errFLVProbeCap
	}
	if int64(len(p)) > remaining {
		p = p[:remaining]
	}
	n, err := t.r.Read(p)
	if n > 0 {
		t.buf.Write(p[:n])
	}
	return n, err
}

// replayReadCloser serves the probed prefix and then the live body; Close
// releases the body and the probe context.
type replayReadCloser struct {
	io.Reader
	body      io.Closer
	cancel    context.CancelFunc
	closeOnce sync.Once
	closeErr  error
}

func (r *replayReadCloser) Close() error {
	r.closeOnce.Do(func() {
		if r.body != nil {
			r.closeErr = r.body.Close()
		}
		if r.cancel != nil {
			r.cancel()
		}
	})
	return r.closeErr
}

func flvVideoCodecName(c VideoCodec) string {
	switch c {
	case VideoCodecHEVC:
		return "hevc"
	case VideoCodecAVC:
		return "avc"
	}
	return ""
}

// probeFLVFirstVideoFrame opens exactly one HTTP-FLV connection to rawURL and
// reads tags until a video sequence header followed by a coded video frame is
// seen, within timeout and maxBytes. On success
// the returned connection replays the probed bytes so recording continues on
// the same connection; on any failure the connection is closed.
func (m *Manager) probeFLVFirstVideoFrame(ctx context.Context, transport site.MediaTransportSpec, rawURL string, timeout time.Duration, maxBytes int64) flvProbeResult {
	if timeout <= 0 {
		timeout = defaultRealOriginProbeTimeout
	}
	if maxBytes <= 0 {
		maxBytes = defaultRealOriginProbeMaxBytes
	}
	probeCtx, cancel := context.WithCancel(ctx)
	var timedOut atomic.Bool
	timer := time.AfterFunc(timeout, func() {
		timedOut.Store(true)
		cancel()
	})
	fail := func(reason string, body io.Closer, err error) flvProbeResult {
		timer.Stop()
		if body != nil {
			_ = body.Close()
		}
		cancel()
		if timedOut.Load() && ctx.Err() == nil {
			reason = "timeout"
		}
		return flvProbeResult{reason: reason, err: err}
	}

	m.mu.Lock()
	idle := m.flvIdleTimeout
	m.mu.Unlock()
	body, openedURL, err := openHTTPFLVStreamWithCallback(probeCtx, transport, []string{rawURL}, idle, nil)
	if err != nil {
		var roundStop error
		if site.IsRoundStop(err) {
			roundStop = err
		}
		return fail("connect_"+firstNonEmpty(site.KindOf(err), "network"), nil, roundStop)
	}

	tee := &cappedTeeReader{r: body, max: maxBytes}
	fr := NewFLVReader(tee)
	var (
		vcfg          *VideoConfig
		sawAudio      bool
		firstAudioTS  uint32
		lastAudioTS   uint32
		sawVideoFrame bool
	)
	for !sawVideoFrame {
		tag, tagErr := fr.NextTag()
		if tagErr != nil {
			switch {
			case errors.Is(tagErr, errFLVProbeCap):
				return fail("byte_cap", body, nil)
			case errors.Is(tagErr, io.EOF), errors.Is(tagErr, ErrFLVTruncated):
				return fail("eof", body, nil)
			case IsUnsupportedCodec(tagErr), IsFLVFormatError(tagErr):
				return fail("format", body, nil)
			default:
				return fail("read", body, nil)
			}
		}
		parsed, parseErr := ParseFLVTag(tag)
		if parseErr != nil {
			return fail("format", body, nil)
		}
		switch parsed.Kind {
		case ParsedTagVideoConfig:
			vcfg = parsed.VideoConfig
		case ParsedTagVideoFrame:
			if vcfg != nil && parsed.VideoCodec == vcfg.Codec && len(parsed.RawPayload) > 0 {
				sawVideoFrame = true
			}
		case ParsedTagAudioConfig, ParsedTagAudioFrame:
			if !sawAudio {
				sawAudio = true
				firstAudioTS = parsed.Timestamp
			}
			lastAudioTS = parsed.Timestamp
			if vcfg == nil && lastAudioTS >= firstAudioTS && lastAudioTS-firstAudioTS >= realOriginAudioOnlySpanMs {
				return fail("audio_only", body, nil)
			}
		}
	}
	if !timer.Stop() {
		return fail("timeout", body, nil)
	}
	codec := flvVideoCodecName(vcfg.Codec)
	rc := &replayReadCloser{
		Reader: io.MultiReader(bytes.NewReader(tee.buf.Bytes()), body),
		body:   body,
		cancel: cancel,
	}
	return flvProbeResult{
		conn: &activeFLVConn{
			body:            rc,
			remuxer:         NewFLVRemuxer(bufio.NewReaderSize(rc, flvReadBufferSize), FLVRemuxOptions{}),
			sourceURL:       openedURL,
			needsReconnMark: true,
		},
		codec:  codec,
		width:  vcfg.Width,
		height: vcfg.Height,
	}
}

// codecPreferenceRank returns the position of codec in the user's codecOrder
// (aliases normalized); codecs not listed rank after all listed ones.
func codecPreferenceRank(codec string, order []string) int {
	target := normalizeCodecName(codec)
	for i, c := range order {
		if normalizeCodecName(c) == target {
			return i
		}
	}
	return len(order)
}

// chooseRealOrigin decides whether a successfully probed real_origin stream
// replaces the fallback plan. Picture size wins first (never trade down to a
// smaller picture, always take a strictly larger one); at equal or unknown
// nominal size the user's codecOrder decides, as with every other live choice.
func chooseRealOrigin(probeCodec string, probeW, probeH int, fallback site.LiveStreamPlan, codecOrder []string) (bool, string) {
	if probeW <= 0 || probeH <= 0 {
		return false, "no_resolution"
	}
	if fallback.NominalWidth > 0 && fallback.NominalHeight > 0 {
		probePx := float64(probeW) * float64(probeH)
		nominalPx := float64(fallback.NominalWidth) * float64(fallback.NominalHeight)
		switch {
		case probePx < nominalPx*(1-realOriginResolutionTolerance):
			return false, "lower_resolution"
		case probePx > nominalPx*(1+realOriginResolutionTolerance):
			return true, "higher_resolution"
		}
	}
	fbCodec := normalizeCodecName(fallback.Codec)
	if fbCodec == "" || fbCodec == normalizeCodecName(probeCodec) {
		return true, "same_codec"
	}
	if codecPreferenceRank(probeCodec, codecOrder) <= codecPreferenceRank(fbCodec, codecOrder) {
		return true, "codec_preference"
	}
	return false, "codec_preference"
}

func normalizeCodecName(c string) string {
	switch strings.ToLower(strings.TrimSpace(c)) {
	case "hevc", "h265", "hev1", "hvc1", "bytevc1":
		return "hevc"
	case "avc", "h264", "avc1":
		return "avc"
	case "av1", "av01":
		return "av1"
	}
	return strings.ToLower(strings.TrimSpace(c))
}
