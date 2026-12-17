package live

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"trace.invalid/trace/internal/hlsremux"
	"trace.invalid/trace/internal/site"
)

// liveTSConverter remuxes consecutive live MPEG-TS segments into one
// continuous fMP4 stream (init + moof/mdat fragments) with internal/hlsremux.
// It is used by exactly one goroutine at a time: the bootstrap poll loop until
// the first segment is accepted, then the steady pipeline consumer.
type liveTSConverter struct {
	buf     bytes.Buffer
	remux   *hlsremux.TSRemuxer
	lastSeq int64
	hasSeq  bool
}

func newLiveTSConverter() *liveTSConverter {
	c := &liveTSConverter{}
	c.remux = hlsremux.NewTSRemuxer(&c.buf, hlsremux.FMP4WriterOptions{})
	return c
}

// feed demuxes one TS segment and returns the fMP4 bytes it produced (the
// first output starts with ftyp+moov). Output is empty while the remuxer is
// still waiting for video parameter sets and a keyframe.
func (c *liveTSConverter) feed(ctx context.Context, seq int64, data []byte) ([]byte, error) {
	c.buf.Reset()
	err := c.remux.FeedSegment(ctx, data, false)
	c.lastSeq, c.hasSeq = seq, true
	if err != nil {
		c.buf.Reset()
		return nil, err
	}
	out := bytes.Clone(c.buf.Bytes())
	c.buf.Reset()
	return out, nil
}

func (c *liveTSConverter) codec() string {
	switch c.remux.State().FMP4.VideoCodec {
	case hlsremux.VideoCodecHEVC:
		return "hevc"
	case hlsremux.VideoCodecAVC:
		return "avc"
	}
	return ""
}

// splitFMP4Init splits remuxer output into the leading init boxes (everything
// before the first styp/moof) and the media fragments that follow.
func splitFMP4Init(raw []byte) (initPart, fragments []byte) {
	off := 0
	for off+8 <= len(raw) {
		size := uint64(binary.BigEndian.Uint32(raw[off : off+4]))
		boxType := string(raw[off+4 : off+8])
		if boxType == "moof" || boxType == "styp" {
			return raw[:off], raw[off:]
		}
		switch size {
		case 0:
			return raw, nil
		case 1:
			if off+16 > len(raw) {
				return raw, nil
			}
			size = binary.BigEndian.Uint64(raw[off+8 : off+16])
		}
		if size < 8 || uint64(off)+size > uint64(len(raw)) {
			return raw, nil
		}
		off += int(size)
	}
	return raw[:off], raw[off:]
}

func (r *hlsSegmentRecorder) closeTransport() {
	if r.mediaTr != nil {
		r.mediaTr.CloseIdleConnections()
	}
}

// validateMediaURL checks a playlist-referenced URL (variant or segment) with
// the session's transport; Bilibili keeps its scheduled-CDN validation.
func (r *hlsSegmentRecorder) validateMediaURL(raw string) error {
	if r.transport != nil {
		return r.transport.ValidateRedirectURL(raw)
	}
	return r.m.client.ValidateLiveMediaURL(raw, true)
}

func (r *hlsSegmentRecorder) fetchBytes(ctx context.Context, targetURL string) ([]byte, error) {
	if r.transport == nil {
		return r.m.fetchLiveBytes(ctx, targetURL, true)
	}
	_, segTimeout, idleTimeout, _ := r.m.hlsTimeouts()
	data, _, err := r.fetchViaTransport(ctx, targetURL, 32*1024*1024, segTimeout, idleTimeout, true)
	return data, err
}

func (r *hlsSegmentRecorder) fetchPlaylist(ctx context.Context, targetURL string, timeout time.Duration) ([]byte, string, error) {
	if r.transport == nil {
		return r.m.fetchLivePlaylistBytesWithTimeout(ctx, targetURL, maxM3U8PlaylistBytes, timeout, r.followedVariant)
	}
	_, _, idleTimeout, _ := r.m.hlsTimeouts()
	return r.fetchViaTransport(ctx, targetURL, maxM3U8PlaylistBytes, timeout, idleTimeout, r.followedVariant)
}

// fetchViaTransport performs one bounded GET through the site's live media
// transport (guarded dialer, redirect validation, site headers, no Cookie).
func (r *hlsSegmentRecorder) fetchViaTransport(ctx context.Context, targetURL string, maxBytes int64, totalTimeout, idleTimeout time.Duration, referenced bool) ([]byte, string, error) {
	spec := *r.transport
	var vErr error
	if referenced {
		vErr = spec.ValidateRedirectURL(targetURL)
	} else {
		vErr = spec.ValidateURL(targetURL)
	}
	if vErr != nil {
		return nil, targetURL, wrapLiveEdgeBlockedError(vErr)
	}
	if r.mediaClient == nil {
		playlistTimeout, _, _, _ := r.m.hlsTimeouts()
		r.mediaClient, r.mediaTr = newLiveTransportClientWithTransport(spec, playlistTimeout)
	}
	reqCtx := ctx
	if totalTimeout > 0 {
		var cancel context.CancelFunc
		reqCtx, cancel = context.WithTimeout(ctx, totalTimeout)
		defer cancel()
	}
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, targetURL, nil)
	if err != nil {
		return nil, targetURL, &site.Error{Site: spec.Site, Kind: site.ErrKindNetwork, Message: "创建直播流请求失败", Err: site.UnwrapURLError(err)}
	}
	spec.ApplyHeaders(req)
	resp, err := r.mediaClient.Do(req)
	if err != nil {
		var se *site.Error
		if errors.As(err, &se) {
			return nil, targetURL, wrapLiveEdgeBlockedError(se)
		}
		return nil, targetURL, &site.Error{Site: spec.Site, Kind: site.ErrKindNetwork, Message: "请求直播流节点失败", Err: site.UnwrapURLError(err)}
	}
	defer resp.Body.Close()
	finalURL := targetURL
	if resp.Request != nil && resp.Request.URL != nil {
		finalURL = resp.Request.URL.String()
	}
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil, finalURL, mapLiveHTTPStatus(spec.Site, resp.StatusCode)
	}
	var reader io.ReadCloser = resp.Body
	if idleTimeout > 0 {
		timeoutSec := max(1, int(idleTimeout.Seconds()))
		reader = site.WrapIdleReadCloser(reader, idleTimeout, func() error {
			return &site.Error{Site: spec.Site, Kind: site.ErrKindNetwork, Message: fmt.Sprintf("直播分片超过 %d 秒无数据返回", timeoutSec)}
		})
	}
	defer reader.Close()
	data, err := io.ReadAll(io.LimitReader(reader, maxBytes+1))
	if err != nil {
		var se *site.Error
		if errors.As(err, &se) {
			return nil, finalURL, se
		}
		return nil, finalURL, &site.Error{Site: spec.Site, Kind: site.ErrKindNetwork, Message: "读取直播流数据失败", Err: site.UnwrapURLError(err)}
	}
	if int64(len(data)) > maxBytes {
		return nil, finalURL, &site.Error{Site: spec.Site, Kind: site.ErrKindSchemaChanged, Message: "直播响应超过大小上限"}
	}
	return data, finalURL, nil
}

func (r *hlsSegmentRecorder) tsSchemaError(convErr error) error {
	if hlsremux.IsUnsupported(convErr) || hlsremux.IsEncrypted(convErr) {
		return &site.Error{Site: r.siteID, Kind: site.ErrKindBlocked, Message: "直播 MPEG-TS 分片的编码或加密方式不受支持", Err: convErr}
	}
	return &transientHLSSchemaError{
		err: &site.Error{Site: r.siteID, Kind: site.ErrKindSchemaChanged, Message: "直播 MPEG-TS 分片无法解析", Err: convErr},
	}
}

// handleBootstrapTSSegment is the MPEG-TS counterpart of handleBootstrapSegment:
// segments are remuxed in order until the first fMP4 output with a video track
// and video samples appears, which is written together with its init header.
func (r *hlsSegmentRecorder) handleBootstrapTSSegment(
	segment m3u8Segment,
	idx int,
	playlist m3u8Playlist,
	effectivePlaylistURL string,
) (step hlsBootstrapStep, written int64, err error) {
	if err := r.ensureWriter(); err != nil {
		return hlsBootstrapAbort, 0, err
	}
	if r.tsConv == nil || segment.discontinuity || (r.tsConv.hasSeq && segment.seq != r.tsConv.lastSeq+1) {
		r.tsConv = newLiveTSConverter()
		r.tsBufferedSq = 0
	}
	failCandidate := func(reason string, failErr error, checkExpired bool) (hlsBootstrapStep, int64, error) {
		r.tsConv = nil
		r.tsBufferedSq = 0
		switched, wBytes, retErr := r.handleCandidateFailure(segment.uri, reason, failErr, checkExpired)
		if switched {
			return hlsBootstrapSwitchedCandidate, 0, nil
		}
		return hlsBootstrapAbort, wBytes, retErr
	}

	data, fetchStart, fetchEnd, segErr := r.fetchSegmentWithRetry(r.ctx, segment)
	if segErr != nil {
		outcome := r.evaluateSegmentOutcome(&r.polled, segment, nil, segErr, idx+1 < len(playlist.segments), nil)
		if outcome.action == hlsSegmentSkip {
			r.tsConv = nil
			return hlsBootstrapContinue, 0, nil
		}
		return failCandidate(outcome.failReason, outcome.err, outcome.failReason == "segment_fetch")
	}
	out, convErr := r.tsConv.feed(r.ctx, segment.seq, data)
	if convErr != nil {
		if r.ctx.Err() != nil {
			wBytes, _ := r.finishPartIO(true)
			return hlsBootstrapAbort, wBytes, r.ctx.Err()
		}
		return failCandidate("invalid_ts", r.tsSchemaError(convErr), false)
	}
	initPart, frag := splitFMP4Init(out)
	if len(initPart) == 0 || len(frag) == 0 {
		r.tsBufferedSq++
		if r.tsBufferedSq > maxPreVideoAudioFragments {
			return failCandidate("no_video_samples", &transientHLSSchemaError{
				err: &site.Error{Site: r.siteID, Kind: site.ErrKindSchemaChanged, Message: "直播媒体分片缺少视频样本"},
			}, false)
		}
		r.bufferedPreVideoSeq = segment.seq
		return hlsBootstrapContinue, 0, nil
	}
	handlers, hasVideo := liveInitTrackHandlers(initPart)
	valid, hasVideoSample, _ := inspectLiveFragment(frag, handlers)
	if !hasVideo || !valid || !hasVideoSample {
		return failCandidate("no_video_samples", &transientHLSSchemaError{
			err: &site.Error{Site: r.siteID, Kind: site.ErrKindSchemaChanged, Message: "直播媒体分片缺少视频样本"},
		}, false)
	}

	r.polled.skippedZeroSeq = -1
	r.bufferedPreVideoSeq = -1
	r.tsBufferedSq = 0
	r.initTrackHandlers = handlers
	if c := r.tsConv.codec(); c != "" {
		r.m.mu.Lock()
		r.sess.codec = c
		r.m.mu.Unlock()
	}
	incidentRecorded := r.recordValidatedSegment(segment, playlist.targetDuration, frag, fetchStart, fetchEnd, r.polled.seq, r.polled.hasSeq, r.lastSeqAt)
	r.m.noteSessionHealthyHost(r.sess, effectivePlaylistURL)
	if r.urls[r.urlIdx] != effectivePlaylistURL {
		r.m.noteSessionHealthyHost(r.sess, r.urls[r.urlIdx])
	}
	if err := r.writer.Enqueue(r.ctx, hlsWriteItem{
		initBytes:       initPart,
		fragment:        frag,
		seq:             segment.seq,
		hasSeq:          true,
		seqAt:           fetchEnd,
		segDur:          segment.duration,
		forceCheckpoint: incidentRecorded,
	}); err != nil {
		wBytes, _ := r.finishPartIO(true)
		return hlsBootstrapAbort, wBytes, err
	}
	r.firstSegValidated = true
	r.polled.seq, r.polled.hasSeq, r.lastSeqAt = segment.seq, true, fetchEnd
	r.seqIdentities.remember(segment.seq, segment.uri)
	r.startSteadyPipeline(segment.seq, fetchEnd, r.urls[r.urlIdx])
	return hlsBootstrapAdvanced, 0, nil
}

// convertSteadyTS remuxes one in-order steady-state TS segment. It returns
// (nil, nil) when the segment produced no media yet, errSegmentRollover when
// the stream's codec parameters changed (a new part starts with a new init).
func (r *hlsSegmentRecorder) convertSteadyTS(ctx context.Context, seg m3u8Segment, data []byte) ([]byte, error) {
	out, convErr := r.tsConv.feed(ctx, seg.seq, data)
	if convErr != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if hlsremux.IsUnsupported(convErr) {
			r.m.logEvent("INFO", "live hls rollover: site=%s room=%s part=%s reason=ts_params_changed seq=%d",
				liveLogSite(r.sess), liveLogRoom(r.sess), r.partBase, seg.seq)
			return nil, errSegmentRollover
		}
		return nil, r.tsSchemaError(convErr)
	}
	initPart, frag := splitFMP4Init(out)
	if len(initPart) > 0 {
		// The init header is written only once per remuxer; a second one means
		// the stream restarted and must begin a new part.
		return nil, errSegmentRollover
	}
	return frag, nil
}
