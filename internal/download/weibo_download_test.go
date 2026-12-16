package download

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"image"
	"image/color"
	"image/gif"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Eyevinn/mp4ff/mp4"
	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/settings"
	"trace.invalid/trace/internal/site"
	"trace.invalid/trace/internal/storage"
)

type fakeWeiboSitePlanner struct {
	mu       sync.Mutex
	plans    map[string]func(call int) (site.DownloadPlan, error)
	calls    map[string]int
	authErr  error
	reported []error
}

func newFakeWeiboSitePlanner() *fakeWeiboSitePlanner {
	return &fakeWeiboSitePlanner{
		plans: make(map[string]func(call int) (site.DownloadPlan, error)),
		calls: make(map[string]int),
	}
}

func (p *fakeWeiboSitePlanner) SiteID() site.ID { return site.Weibo }

func (p *fakeWeiboSitePlanner) RequireAuth(_ string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.authErr
}

func (p *fakeWeiboSitePlanner) ReportAutomaticError(_ context.Context, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.reported = append(p.reported, err)
}

func (p *fakeWeiboSitePlanner) setPlan(targetID string, fn func(call int) (site.DownloadPlan, error)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.plans[targetID] = fn
}

func (p *fakeWeiboSitePlanner) callCount(targetID string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls[targetID]
}

func (p *fakeWeiboSitePlanner) reportedCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.reported)
}

func (p *fakeWeiboSitePlanner) PlanDownload(_ context.Context, targetID string, _ int) (site.DownloadPlan, error) {
	p.mu.Lock()
	p.calls[targetID]++
	call := p.calls[targetID]
	fn := p.plans[targetID]
	p.mu.Unlock()
	if fn == nil {
		return site.DownloadPlan{}, &site.Error{Site: site.Weibo, Kind: site.ErrKindUnavailable, Message: "微博内容不存在"}
	}
	return fn(call)
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

// syntheticGIFMini returns a valid minimal animated GIF89a image.
func syntheticGIFMini() []byte {
	return []byte{
		'G', 'I', 'F', '8', '9', 'a',
		0x01, 0x00, 0x01, 0x00, 0x80, 0x00, 0x00,
		0x00, 0x00, 0x00, 0xFF, 0xFF, 0xFF,
		0x21, 0xF9, 0x04, 0x04, 0x0A, 0x00, 0x00, 0x00,
		0x2C, 0x00, 0x00, 0x00, 0x00, 0x01, 0x00, 0x01, 0x00, 0x00,
		0x02, 0x02, 0x44, 0x01, 0x00,
		0x3B,
	}
}

// buildSyntheticQuickTimeLivePhotoMov constructs a realistic QuickTime .mov (ftyp="qt  ",
// wide placeholder, mdat before moov, QuickTime mhlr handlers, QuickTime v1 wave-wrapped mp4a,
// and real synthetic H.264 + AAC sample payloads).
func buildSyntheticQuickTimeLivePhotoMov(t *testing.T, withAudio bool, moovAfterMdat bool) ([]byte, [][]byte) {
	t.Helper()
	baseBytes := buildProgressiveWithoutElst(t, withAudio, false, 0)
	parsed, err := mp4.DecodeFile(bytes.NewReader(baseBytes))
	if err != nil {
		t.Fatalf("DecodeFile base progressive mp4: %v", err)
	}

	// Capture every track's sample payloads before modifying container boxes so we can
	// prove bit-exact lossless preservation after repackaging.
	origSamples := extractTrackSamplePayloads(t, baseBytes, parsed)

	// Convert moov tracks into QuickTime .mov dialect (mhlr handlers + v1 wave-wrapped mp4a).
	for _, trak := range parsed.Moov.Traks {
		if trak == nil || trak.Mdia == nil {
			continue
		}
		if hdlr := trak.Mdia.Hdlr; hdlr != nil {
			// QuickTime sets PreDefined="mhlr" (0x6d686c72) and Pascal-length component name.
			hdlr.PreDefined = 0x6d686c72
			hdlr.Name = "\x12Core Media Handler"
			hdlr.LacksNullTermination = true
		}
		if trak.Mdia.Minf != nil && trak.Mdia.Minf.Stbl != nil && trak.Mdia.Minf.Stbl.Stsd != nil {
			for _, ch := range trak.Mdia.Minf.Stbl.Stsd.Children {
				if ase, ok := ch.(*mp4.AudioSampleEntryBox); ok && ase.Esds != nil {
					esds := ase.Esds
					wave := &mp4.WaveBox{}
					wave.AddChild(&mp4.FrmaBox{DataFormat: "mp4a"})
					wave.AddChild(esds)
					// Remove top-level esds and attach wave box with QuickTime v1 extension.
					var filtered []mp4.Box
					for _, sub := range ase.Children {
						if sub != esds {
							filtered = append(filtered, sub)
						}
					}
					ase.Children = filtered
					ase.Esds = nil
					ase.QuickTimeVersion = 1
					ase.QuickTimeV1 = &mp4.QuickTimeV1SoundDescription{
						SamplesPerPacket: 1024,
						BytesPerSample:   2,
					}
					ase.AddChild(wave)
				}
			}
		}
	}

	qtFtyp := mp4.NewFtyp("qt  ", 0x00000200, []string{"qt  "})
	wideBox := mp4.CreateUnknownBox("wide", 8, nil)

	oldMdatPayload := parsed.Mdat.PayloadAbsoluteOffset()
	var boxes []mp4.Box
	if moovAfterMdat {
		boxes = []mp4.Box{qtFtyp, wideBox, parsed.Mdat, parsed.Moov}
	} else {
		boxes = []mp4.Box{qtFtyp, wideBox, parsed.Moov, parsed.Mdat}
	}

	var pos uint64
	var newMdatPayload uint64
	for _, b := range boxes {
		if mdat, ok := b.(*mp4.MdatBox); ok {
			newMdatPayload = pos + mdat.HeaderSize()
		}
		pos += b.Size()
	}
	delta := int64(newMdatPayload) - int64(oldMdatPayload)
	for _, trak := range parsed.Moov.Traks {
		stbl := trak.Mdia.Minf.Stbl
		if stbl.Stco != nil {
			for i := range stbl.Stco.ChunkOffset {
				stbl.Stco.ChunkOffset[i] = uint32(int64(stbl.Stco.ChunkOffset[i]) + delta)
			}
		}
		if stbl.Co64 != nil {
			for i := range stbl.Co64.ChunkOffset {
				stbl.Co64.ChunkOffset[i] = uint64(int64(stbl.Co64.ChunkOffset[i]) + delta)
			}
		}
	}

	var out bytes.Buffer
	for _, b := range boxes {
		if err := b.Encode(&out); err != nil {
			t.Fatalf("encode qt box %s: %v", b.Type(), err)
		}
	}
	return out.Bytes(), origSamples
}

func extractTrackSamplePayloads(t *testing.T, raw []byte, parsed *mp4.File) [][]byte {
	t.Helper()
	var payloads [][]byte
	for _, trak := range parsed.Moov.Traks {
		stbl := trak.Mdia.Minf.Stbl
		var offsets []uint64
		if stbl.Stco != nil {
			for _, o := range stbl.Stco.ChunkOffset {
				offsets = append(offsets, uint64(o))
			}
		} else if stbl.Co64 != nil {
			offsets = append(offsets, stbl.Co64.ChunkOffset...)
		}
		sampleIdx := 0
		for chunkIdx, chunkOff := range offsets {
			chunkNum := uint32(chunkIdx + 1)
			spc := samplesInChunk(stbl.Stsc, chunkNum)
			cur := chunkOff
			for s := uint32(0); s < spc && sampleIdx < int(stbl.Stsz.SampleNumber); s++ {
				sz := uint64(stbl.Stsz.GetSampleSize(sampleIdx + 1))
				if cur+sz > uint64(len(raw)) {
					t.Fatalf("sample %d out of bounds: off=%d sz=%d len=%d", sampleIdx, cur, sz, len(raw))
				}
				cp := make([]byte, sz)
				copy(cp, raw[cur:cur+sz])
				payloads = append(payloads, cp)
				cur += sz
				sampleIdx++
			}
		}
	}
	return payloads
}

func samplesInChunk(stsc *mp4.StscBox, chunkNum uint32) uint32 {
	if stsc == nil || len(stsc.Entries) == 0 {
		return 0
	}
	var spc uint32
	for _, e := range stsc.Entries {
		if e.FirstChunk <= chunkNum {
			spc = e.SamplesPerChunk
		} else {
			break
		}
	}
	return spc
}

func TestLivePhotoQuickTimeMovLosslessRepackaging(t *testing.T) {
	t.Parallel()
	t.Run("repackages QuickTime qt mov with wide mdat-first mhlr and v1 wave mp4a losslessly", func(t *testing.T) {
		movBytes, origSamples := buildSyntheticQuickTimeLivePhotoMov(t, true, true)
		if len(origSamples) == 0 {
			t.Fatal("expected synthetic QuickTime .mov samples")
		}
		p := filepath.Join(t.TempDir(), "livephoto.mov")
		if err := os.WriteFile(p, movBytes, 0o600); err != nil {
			t.Fatalf("write mov: %v", err)
		}

		summary, repackaged, err := EnsureLivePhotoMP4Context(context.Background(), p, 2.0)
		if err != nil {
			t.Fatalf("EnsureLivePhotoMP4Context: %v", err)
		}
		if !repackaged {
			t.Fatal("expected QuickTime .mov to be losslessly repackaged")
		}
		if !summary.MoovBeforeMdat {
			t.Fatal("expected moov before mdat after repackaging")
		}
		if summary.Width <= 0 || summary.Height <= 0 || summary.DurationSec <= 0 {
			t.Fatalf("unexpected summary dimensions/duration: %+v", summary)
		}

		repackagedBytes, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("read repackaged mp4: %v", err)
		}
		parsed, err := mp4.DecodeFile(bytes.NewReader(repackagedBytes))
		if err != nil {
			t.Fatalf("DecodeFile repackaged mp4: %v", err)
		}
		if parsed.Ftyp == nil || parsed.Ftyp.MajorBrand() != "mp42" {
			t.Fatalf("ftyp major brand = %v, want mp42", parsed.Ftyp)
		}
		for _, ch := range parsed.Children {
			if ch.Type() == "wide" {
				t.Fatal("expected QuickTime wide box to be dropped")
			}
		}
		if needsQuickTimeRepackage(parsed) {
			t.Fatal("repackaged mp4 should no longer require QuickTime repackaging")
		}
		for _, trak := range parsed.Moov.Traks {
			if trak.Mdia.Hdlr.QuickTimeComponentType() != "" || trak.Mdia.Hdlr.PreDefined != 0 {
				t.Fatalf("expected normalized hdlr, got preDefined=%d qtType=%q", trak.Mdia.Hdlr.PreDefined, trak.Mdia.Hdlr.QuickTimeComponentType())
			}
			for _, ch := range trak.Mdia.Minf.Stbl.Stsd.Children {
				if ase, ok := ch.(*mp4.AudioSampleEntryBox); ok {
					if ase.QuickTimeVersion != 0 || ase.Wave != nil || ase.Esds == nil {
						t.Fatalf("expected normalized ISO mp4a with hoisted esds, got qtVer=%d wave=%v esds=%v", ase.QuickTimeVersion, ase.Wave != nil, ase.Esds != nil)
					}
				}
			}
		}

		afterSamples := extractTrackSamplePayloads(t, repackagedBytes, parsed)
		if len(afterSamples) != len(origSamples) {
			t.Fatalf("sample count changed: got %d, want %d", len(afterSamples), len(origSamples))
		}
		for i := range origSamples {
			if !bytes.Equal(afterSamples[i], origSamples[i]) {
				t.Fatalf("sample %d payload changed during lossless repackaging", i)
			}
		}

		// Standard EnsureSingleMP4 must also accept the repackaged file cleanly.
		if _, err := EnsureSingleMP4(p, 2.0); err != nil {
			t.Fatalf("EnsureSingleMP4 on repackaged clip: %v", err)
		}
	})

	t.Run("repackages QuickTime qt mov when moov is already before mdat", func(t *testing.T) {
		movBytes, origSamples := buildSyntheticQuickTimeLivePhotoMov(t, true, false)
		p := filepath.Join(t.TempDir(), "livephoto_moov_first.mov")
		if err := os.WriteFile(p, movBytes, 0o600); err != nil {
			t.Fatalf("write mov: %v", err)
		}
		summary, repackaged, err := EnsureLivePhotoMP4Context(context.Background(), p, 2.0)
		if err != nil {
			t.Fatalf("EnsureLivePhotoMP4Context: %v", err)
		}
		if !repackaged || !summary.MoovBeforeMdat {
			t.Fatalf("expected repackaged moov-first mp4, got repackaged=%v summary=%+v", repackaged, summary)
		}
		outBytes, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("read repackaged: %v", err)
		}
		parsed, err := mp4.DecodeFile(bytes.NewReader(outBytes))
		if err != nil {
			t.Fatalf("decode repackaged: %v", err)
		}
		afterSamples := extractTrackSamplePayloads(t, outBytes, parsed)
		if len(afterSamples) != len(origSamples) {
			t.Fatalf("sample count mismatch: got %d want %d", len(afterSamples), len(origSamples))
		}
		for i := range origSamples {
			if !bytes.Equal(afterSamples[i], origSamples[i]) {
				t.Fatalf("sample %d payload mismatch", i)
			}
		}
	})

	t.Run("standard moov-first ISO MP4 fast path skips repackaging", func(t *testing.T) {
		raw := buildProgressiveWithoutElst(t, true, false, 0)
		p := filepath.Join(t.TempDir(), "standard.mp4")
		if err := os.WriteFile(p, raw, 0o600); err != nil {
			t.Fatalf("write mp4: %v", err)
		}
		origSum := sha256.Sum256(raw)

		summary, repackaged, err := EnsureLivePhotoMP4Context(context.Background(), p, 2.0)
		if err != nil {
			t.Fatalf("EnsureLivePhotoMP4Context: %v", err)
		}
		if repackaged {
			t.Fatal("expected standard ISO MP4 to skip repackaging")
		}
		if summary.SHA256 != hex.EncodeToString(origSum[:]) {
			t.Fatalf("expected file untouched on fast path")
		}
	})

	t.Run("rejects encrypted and audio-only QuickTime mov", func(t *testing.T) {
		movBytes, _ := buildSyntheticQuickTimeLivePhotoMov(t, true, true)
		parsed, err := mp4.DecodeFile(bytes.NewReader(movBytes))
		if err != nil {
			t.Fatalf("decode mov: %v", err)
		}
		// Inject CENC encv into video track stsd.
		for _, trak := range parsed.Moov.Traks {
			if trak.Mdia.Hdlr.HandlerType == "vide" {
				stsd := trak.Mdia.Minf.Stbl.Stsd
				encv := mp4.CreateVisualSampleEntryBox("encv", 640, 360, nil)
				stsd.Children = []mp4.Box{encv}
				stsd.SampleCount = 1
			}
		}
		var encBuf bytes.Buffer
		if err := parsed.Encode(&encBuf); err != nil {
			t.Fatalf("encode encv mov: %v", err)
		}
		encPath := filepath.Join(t.TempDir(), "enc.mov")
		if err := os.WriteFile(encPath, encBuf.Bytes(), 0o600); err != nil {
			t.Fatalf("write enc.mov: %v", err)
		}
		if _, _, err := EnsureLivePhotoMP4Context(context.Background(), encPath, 2.0); !IsEncryptedMedia(err) {
			t.Fatalf("expected EncryptedMediaError, got %v", err)
		}

		// Audio-only QuickTime mov must be rejected.
		parsed2, err := mp4.DecodeFile(bytes.NewReader(movBytes))
		if err != nil {
			t.Fatalf("decode mov2: %v", err)
		}
		var onlyAudio []mp4.Box
		var audioTraks []*mp4.TrakBox
		for _, ch := range parsed2.Moov.Children {
			if tr, ok := ch.(*mp4.TrakBox); ok && tr.Mdia.Hdlr.HandlerType == "vide" {
				continue
			}
			onlyAudio = append(onlyAudio, ch)
			if tr, ok := ch.(*mp4.TrakBox); ok {
				audioTraks = append(audioTraks, tr)
			}
		}
		parsed2.Moov.Children = onlyAudio
		parsed2.Moov.Traks = audioTraks
		var audioBuf bytes.Buffer
		if err := parsed2.Encode(&audioBuf); err != nil {
			t.Fatalf("encode audio-only mov: %v", err)
		}
		audioPath := filepath.Join(t.TempDir(), "audio_only.mov")
		if err := os.WriteFile(audioPath, audioBuf.Bytes(), 0o600); err != nil {
			t.Fatalf("write audio_only.mov: %v", err)
		}
		if _, _, err := EnsureLivePhotoMP4Context(context.Background(), audioPath, 2.0); !IsSingleMP4ValidationError(err) {
			t.Fatalf("expected SingleMP4ValidationError for audio-only mov, got %v", err)
		}
	})
}

func TestWeiboSingleVideoAndStandaloneVideoExpiryRangeResumeAndZeroSignedLeak(t *testing.T) {
	t.Parallel()
	mp4Payload := buildProgressiveWithoutElst(t, true, true, 12*1024) // mdat-before-moov, >12 KiB for multi-range chunks
	jpegPayload := syntheticJPEGMini()

	const (
		expiredSig = "ExpiredSigSentinel0001"
		freshSig   = "FreshSigSentinel0002"
		standalone = "StandaloneSigSentinel0003"
		cookieVal  = "SecretWeiboSubSentinel99"
	)

	var (
		mu             sync.Mutex
		seenCookies    []string
		seenReferers   []string
		freshRangeHdrs []string
		expiredHits    atomic.Int32
	)

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		if c := r.Header.Get("Cookie"); c != "" {
			seenCookies = append(seenCookies, c)
		}
		seenReferers = append(seenReferers, r.Header.Get("Referer"))
		mu.Unlock()

		host := strings.ToLower(r.Host)
		if host == "" {
			host = strings.ToLower(r.URL.Host)
		}
		switch {
		case host == "wx1.sinaimg.cn" && r.URL.Path == "/orj360/cover01.jpg":
			w.Header().Set("Content-Type", "image/jpeg")
			w.Header().Set("Content-Length", strconv.Itoa(len(jpegPayload)))
			_, _ = w.Write(jpegPayload)

		case host == "f.video.weibocdn.com" && r.URL.Path == "/o0/post_video_expired.mp4":
			hit := expiredHits.Add(1)
			if hit == 1 {
				// First segment succeeds (bytes 0-4095), then subsequent range hits 403 expiry.
				serveRangeBytes(w, r, mp4Payload, "video/mp4", 0, nil)
				return
			}
			w.WriteHeader(http.StatusForbidden)

		case host == "f.video.weibocdn.com" && r.URL.Path == "/o0/post_video_fresh.mp4":
			mu.Lock()
			freshRangeHdrs = append(freshRangeHdrs, r.Header.Get("Range"))
			mu.Unlock()
			serveRangeBytes(w, r, mp4Payload, "video/mp4", 0, nil)

		case host == "f.video.weibocdn.com" && r.URL.Path == "/o0/standalone_video.mp4":
			serveRangeBytes(w, r, mp4Payload, "video/mp4", 0, nil)

		case host == "f.video.weibocdn.com" && r.URL.Path == "/o0/always_403.mp4":
			w.WriteHeader(http.StatusForbidden)

		case host == "f.video.weibocdn.com" && r.URL.Path == "/o0/disguised_html.mp4":
			body := []byte("<!DOCTYPE html><html><body>Access Denied</body></html>")
			w.Header().Set("Content-Type", "video/mp4")
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
			_, _ = w.Write(body)

		case host == "f.video.weibocdn.com" && r.URL.Path == "/o0/disguised_json.mp4":
			body := []byte(`{"status":403,"message":"expired","ok":0,"msg":"token expired"}`)
			w.Header().Set("Content-Type", "video/mp4")
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
			_, _ = w.Write(body)

		case host == "f.video.weibocdn.com" && r.URL.Path == "/o0/redirect_evil.mp4":
			http.Redirect(w, r, "https://evil.example/hijack.mp4", http.StatusFound)

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	mgr, libStore, _, dbPath, eventBuf := setupDouyinDownloadTestEnv(t, http.NotFoundHandler(), 2)
	mgr.SetChunkSize(4096)
	mgr.SetMediaTransportWrap(func(_ http.RoundTripper) http.RoundTripper {
		return roundTripFunc(func(req *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			resp := rec.Result()
			resp.Request = req
			return resp, nil
		})
	})

	planner := newFakeWeiboSitePlanner()
	mgr.RegisterSitePlanner(planner)

	strictTransport := site.WeiboMediaTransport("TRACE-Test-UA", false)

	// 1. Single-video Weibo post -> weibo:dynamic:<mid>, 403 mid-file expiry -> refresh once -> Range resume.
	const postMid = "5000000000000001"
	planner.setPlan(postMid, func(call int) (site.DownloadPlan, error) {
		videoURL := "https://f.video.weibocdn.com/o0/post_video_expired.mp4?ssig=" + expiredSig + "&Expires=1763700000&KID=unistore,video"
		if call >= 2 {
			videoURL = "https://f.video.weibocdn.com/o0/post_video_fresh.mp4?ssig=" + freshSig + "&Expires=1763703600&KID=unistore,video"
		}
		return site.DownloadPlan{
			Site:         site.Weibo,
			ItemKey:      "weibo:dynamic:" + postMid,
			TargetID:     postMid,
			Kind:         "single_mp4",
			CanonicalURL: "https://weibo.com/1000000001/Q00000001?ssig=" + expiredSig,
			AuthorUID:    "001000000001", // verifies leading-zero stripping
			AuthorName:   "合成博主",
			AuthorFace:   "https://wx1.sinaimg.cn/orj360/avatar.jpg?SUB=" + cookieVal,
			Title:        "单视频微博测试",
			Desc:         "单视频微博完整正文",
			PubTs:        1763700000,
			DurationSec:  2,
			VideoCodec:   "avc",
			QualityLabel: "1080P",
			Width:        1920,
			Height:       1080,
			VideoURLs:    []string{videoURL},
			CoverURLs:    []string{"https://wx1.sinaimg.cn/orj360/cover01.jpg?ssig=" + expiredSig + "&Expires=1763700000&KID=unistore,video"},
			Media:        strictTransport,
		}, nil
	})

	task1, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{TargetID: postMid})
	if err != nil {
		t.Fatalf("EnqueueWeiboWork single-video post: %v", err)
	}
	done1 := waitForTaskTerminal(t, mgr, task1.TaskID, 10*time.Second)
	if done1.Status != "completed" {
		t.Fatalf("single-video post status=%s err=%s", done1.Status, done1.ErrorMessage)
	}
	if planner.callCount(postMid) != 2 {
		t.Fatalf("expected 1 initial plan + 1 refresh on 403, got %d calls", planner.callCount(postMid))
	}

	mu.Lock()
	if len(seenCookies) > 0 {
		t.Fatalf("CDN requests must never send Cookie, saw: %v", seenCookies)
	}
	if len(seenReferers) == 0 {
		t.Fatal("expected CDN requests")
	}
	for _, ref := range seenReferers {
		if ref != "https://weibo.com/" {
			t.Fatalf("CDN Referer = %q, want https://weibo.com/", ref)
		}
	}
	if len(freshRangeHdrs) == 0 || !strings.HasPrefix(freshRangeHdrs[0], "bytes=4096-") {
		t.Fatalf("expected Range resume from byte 4096 after 403 refresh, got %v", freshRangeHdrs)
	}
	mu.Unlock()

	meta1, exists, err := libStore.GetItem("weibo:dynamic:" + postMid)
	if err != nil || !exists {
		t.Fatalf("GetItem(weibo:dynamic:%s): exists=%v err=%v", postMid, exists, err)
	}
	wantDir1 := filepath.Join(libStore.CacheDir(), "weibo", "1000000001", "posts", postMid)
	if filepath.Clean(meta1.ItemDir) != filepath.Clean(wantDir1) {
		t.Fatalf("ItemDir = %q, want %q", meta1.ItemDir, wantDir1)
	}
	if meta1.Kind != "dynamic" || meta1.Status != "complete" || meta1.Author.UID != "1000000001" {
		t.Fatalf("unexpected meta1: kind=%q status=%q uid=%q", meta1.Kind, meta1.Status, meta1.Author.UID)
	}
	if meta1.DouyinVideo == nil || meta1.DouyinVideo.File != "video.mp4" {
		t.Fatalf("expected DouyinVideo metadata for video.mp4, got %+v", meta1.DouyinVideo)
	}
	summary1, err := InspectMP4File(filepath.Join(meta1.ItemDir, "video.mp4"))
	if err != nil || !summary1.MoovBeforeMdat {
		t.Fatalf("expected relocated moov-first video.mp4, err=%v summary=%+v", err, summary1)
	}
	if _, err := os.Stat(filepath.Join(meta1.ItemDir, "cover.jpg")); err != nil {
		t.Fatalf("expected cover.jpg: %v", err)
	}

	// 2. Standalone 1034: video with no host post -> weibo:video:1034_<id>.
	const standaloneOID = "1034:5000000000000002"
	planner.setPlan(standaloneOID, func(_ int) (site.DownloadPlan, error) {
		return site.DownloadPlan{
			Site:         site.Weibo,
			ItemKey:      "weibo:video:1034_5000000000000002",
			TargetID:     standaloneOID,
			Kind:         "single_mp4",
			CanonicalURL: "https://weibo.com/tv/show/" + standaloneOID,
			AuthorUID:    "1000000001",
			AuthorName:   "合成博主",
			Title:        "独立视频对象",
			DurationSec:  2,
			VideoCodec:   "avc",
			QualityLabel: "720P",
			VideoURLs:    []string{"https://f.video.weibocdn.com/o0/standalone_video.mp4?ssig=" + standalone + "&Expires=1763703600&KID=unistore,video"},
			Media:        strictTransport,
		}, nil
	})
	task2, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{TargetID: standaloneOID})
	if err != nil {
		t.Fatalf("EnqueueWeiboWork standalone video: %v", err)
	}
	done2 := waitForTaskTerminal(t, mgr, task2.TaskID, 10*time.Second)
	if done2.Status != "completed" {
		t.Fatalf("standalone video status=%s err=%s", done2.Status, done2.ErrorMessage)
	}
	meta2, exists, err := libStore.GetItem("weibo:video:1034_5000000000000002")
	if err != nil || !exists {
		t.Fatalf("GetItem standalone video: exists=%v err=%v", exists, err)
	}
	wantDir2 := filepath.Join(libStore.CacheDir(), "weibo", "1000000001", "posts", "1034_5000000000000002")
	if filepath.Clean(meta2.ItemDir) != filepath.Clean(wantDir2) {
		t.Fatalf("standalone ItemDir = %q, want %q", meta2.ItemDir, wantDir2)
	}
	if meta2.Kind != "video" || meta2.URL != "https://weibo.com/tv/show/1034:5000000000000002" {
		t.Fatalf("unexpected standalone meta: kind=%q url=%q", meta2.Kind, meta2.URL)
	}

	// 3. Persistent 403 refreshes at most ONCE and fails cleanly.
	const mid403 = "5000000000000003"
	planner.setPlan(mid403, func(_ int) (site.DownloadPlan, error) {
		return site.DownloadPlan{
			Site:        site.Weibo,
			ItemKey:     "weibo:dynamic:" + mid403,
			TargetID:    mid403,
			Kind:        "single_mp4",
			AuthorUID:   "1000000001",
			AuthorName:  "合成博主",
			Title:       "持续403测试",
			DurationSec: 2,
			VideoURLs:   []string{"https://f.video.weibocdn.com/o0/always_403.mp4?ssig=" + expiredSig},
			Media:       strictTransport,
		}, nil
	})
	t403, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{TargetID: mid403})
	if err != nil {
		t.Fatalf("EnqueueWeiboWork 403: %v", err)
	}
	done403 := waitForTaskTerminal(t, mgr, t403.TaskID, 10*time.Second)
	if done403.Status != "failed" {
		t.Fatalf("persistent 403 status=%s, want failed", done403.Status)
	}
	if planner.callCount(mid403) != 2 {
		t.Fatalf("persistent 403 planner calls = %d, want 2 (1 initial + at most 1 refresh)", planner.callCount(mid403))
	}

	// 4. Reject disguised HTML, disguised JSON, non-whitelist host, non-whitelist redirect,
	// video.weibo.com/media/play on regular video, and duration mismatch (> max(2s, 3%)).
	rejectCases := []struct {
		name        string
		mid         string
		videoURL    string
		durationSec int
	}{
		{"disguised HTML", "5000000000000004", "https://f.video.weibocdn.com/o0/disguised_html.mp4", 2},
		{"disguised JSON", "5000000000000005", "https://f.video.weibocdn.com/o0/disguised_json.mp4", 2},
		{"non-whitelist host", "5000000000000006", "https://evil.example/video.mp4", 2},
		{"non-whitelist redirect", "5000000000000007", "https://f.video.weibocdn.com/o0/redirect_evil.mp4", 2},
		{"livephoto redirector rejected on regular video", "5000000000000008", "https://video.weibo.com/media/play?livephoto=https%3A%2F%2Flivephoto.us.sinaimg.cn%2F001.mov", 2},
		{"duration mismatch", "5000000000000009", "https://f.video.weibocdn.com/o0/standalone_video.mp4", 120},
	}
	for _, tc := range rejectCases {
		tc := tc
		planner.setPlan(tc.mid, func(_ int) (site.DownloadPlan, error) {
			return site.DownloadPlan{
				Site:        site.Weibo,
				ItemKey:     "weibo:dynamic:" + tc.mid,
				TargetID:    tc.mid,
				Kind:        "single_mp4",
				AuthorUID:   "1000000001",
				AuthorName:  "合成博主",
				Title:       tc.name,
				DurationSec: tc.durationSec,
				VideoURLs:   []string{tc.videoURL},
				// Intentionally pass LivePhoto transport + PublicRedirects=true to verify
				// normalizeWeiboMediaTransport strips both for regular single videos.
				Media: func() site.MediaTransportSpec {
					sp := site.WeiboLivePhotoMediaTransport("TRACE-Test-UA", false)
					sp.PublicRedirects = true
					return sp
				}(),
			}, nil
		})
		tk, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{TargetID: tc.mid})
		if err != nil {
			t.Fatalf("enqueue %s: %v", tc.name, err)
		}
		done := waitForTaskTerminal(t, mgr, tk.TaskID, 10*time.Second)
		if done.Status != "failed" {
			t.Fatalf("%s: status=%s, want failed", tc.name, done.Status)
		}
	}

	// 5. Verify ZERO signed URL sentinels or cookie markers leaked into item.json, library.db, or task logs.
	assertNoSentinelsInTreeAndDB(
		t,
		libStore.CacheDir(),
		dbPath,
		eventBuf.String(),
		[]string{expiredSig, freshSig, standalone, cookieVal, "ssig=", "Expires=", "KID=", "post_video_expired.mp4", "post_video_fresh.mp4"},
		[]string{"weibocdn.com", "video.weibo.com"},
	)
}

func TestWeiboMultiImageGifLivePhotoMixedMediaPartialAndForwards(t *testing.T) {
	t.Parallel()
	jpegBytes := syntheticJPEGMini()
	pngBytes := syntheticPNGMini()
	webpBytes := syntheticWEBPMini()
	gifBytes := syntheticGIFMini()
	movBytes, origLiveSamples := buildSyntheticQuickTimeLivePhotoMov(t, true, true)
	mixedMP4Bytes := buildProgressiveWithoutElst(t, true, true, 0)

	const (
		liveSig = "LivePhotoSigSentinel0004"
		mixSig  = "MixedVideoSigSentinel0005"
	)

	var (
		liveInitialHits atomic.Int32
		liveCDNHits     atomic.Int32
	)

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := strings.ToLower(r.Host)
		if host == "" {
			host = strings.ToLower(r.URL.Host)
		}
		switch {
		case host == "wx1.sinaimg.cn" && strings.HasPrefix(r.URL.Path, "/large/pic_"):
			// Serve extension-less URLs with different magic headers to verify magic sniffing.
			switch {
			case strings.HasSuffix(r.URL.Path, "_png"):
				w.Header().Set("Content-Type", "application/octet-stream")
				w.Header().Set("Content-Length", strconv.Itoa(len(pngBytes)))
				_, _ = w.Write(pngBytes)
			case strings.HasSuffix(r.URL.Path, "_webp"):
				w.Header().Set("Content-Type", "application/octet-stream")
				w.Header().Set("Content-Length", strconv.Itoa(len(webpBytes)))
				_, _ = w.Write(webpBytes)
			case strings.HasSuffix(r.URL.Path, "_gif"):
				w.Header().Set("Content-Type", "image/gif")
				w.Header().Set("Content-Length", strconv.Itoa(len(gifBytes)))
				_, _ = w.Write(gifBytes)
			case strings.HasSuffix(r.URL.Path, "_missing"):
				w.WriteHeader(http.StatusNotFound)
			default:
				w.Header().Set("Content-Type", "image/jpeg")
				w.Header().Set("Content-Length", strconv.Itoa(len(jpegBytes)))
				_, _ = w.Write(jpegBytes)
			}

		case host == "video.weibo.com" && r.URL.Path == "/media/play":
			liveInitialHits.Add(1)
			mode := r.URL.Query().Get("mode")
			switch mode {
			case "loop":
				// Second hop back to video.weibo.com/media/play must be blocked by ValidateRedirectURL!
				http.Redirect(w, r, "https://video.weibo.com/media/play?mode=final", http.StatusFound)
			case "evil":
				// Redirect off CDN allowlist must be blocked!
				http.Redirect(w, r, "https://evil.example/live.mov", http.StatusFound)
			default:
				http.Redirect(w, r, "https://livephoto.us.sinaimg.cn/001live.mov?Expires=1763703600&ssig="+liveSig+"&KID=unistore,video", http.StatusFound)
			}

		case host == "livephoto.us.sinaimg.cn" && r.URL.Path == "/001live.mov":
			liveCDNHits.Add(1)
			serveRangeBytes(w, r, movBytes, "video/quicktime", 0, nil)

		case host == "f.video.weibocdn.com" && r.URL.Path == "/o0/mixed_10.mp4":
			serveRangeBytes(w, r, mixedMP4Bytes, "video/mp4", 0, nil)

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	mgr, libStore, _, dbPath, eventBuf := setupDouyinDownloadTestEnv(t, http.NotFoundHandler(), 2)
	mgr.SetMediaTransportWrap(func(_ http.RoundTripper) http.RoundTripper {
		return roundTripFunc(func(req *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			resp := rec.Result()
			resp.Request = req
			return resp, nil
		})
	})
	planner := newFakeWeiboSitePlanner()
	mgr.RegisterSitePlanner(planner)

	strictTransport := site.WeiboMediaTransport("TRACE-Test-UA", false)

	// Subtest A: >9 images (11 ordered items) + GIF + LivePhoto (.mov -> .mp4) + mixed-media video + long text.
	const richMid = "5000000000000020"
	longText := strings.Repeat("这是一条包含长文、超过九图、动图、实况和混排视频的合成微博正文。", 20)
	livePlayURL := "https://video.weibo.com/media/play?livephoto=https%3A%2F%2Flivephoto.us.sinaimg.cn%2F001live.mov%3FExpires%3D1763703600%26ssig%3D" + liveSig + "%26KID%3Dunistore%2Cvideo"
	assets := []site.MediaImageAsset{
		{Index: 1, MediaRole: "image", ImageURLs: []string{"https://wx1.sinaimg.cn/large/pic_01_jpg"}},
		{Index: 2, MediaRole: "image", ImageURLs: []string{"https://wx1.sinaimg.cn/large/pic_02_png"}},
		{Index: 3, MediaRole: "image", ImageURLs: []string{"https://wx1.sinaimg.cn/large/pic_03_webp"}},
		{Index: 4, MediaRole: "image", ImageURLs: []string{"https://wx1.sinaimg.cn/large/pic_04_jpg"}},
		{Index: 5, MediaRole: "image", ImageURLs: []string{"https://wx1.sinaimg.cn/large/pic_05_jpg"}},
		{Index: 6, MediaRole: "image", ImageURLs: []string{"https://wx1.sinaimg.cn/large/pic_06_jpg"}},
		{Index: 7, MediaRole: "image", ImageURLs: []string{"https://wx1.sinaimg.cn/large/pic_07_jpg"}},
		{Index: 8, MediaRole: "gif", ImageURLs: []string{"https://wx1.sinaimg.cn/large/pic_08_gif"}},
		{Index: 9, MediaRole: "live_photo", DurationSec: 2, ImageURLs: []string{"https://wx1.sinaimg.cn/large/pic_09_jpg"}, VideoURLs: []string{livePlayURL}},
		{Index: 10, MediaRole: "video", DurationSec: 2, VideoCodec: "avc", QualityLabel: "720P", ImageURLs: []string{"https://wx1.sinaimg.cn/large/pic_10_jpg"}, VideoURLs: []string{"https://f.video.weibocdn.com/o0/mixed_10.mp4?ssig=" + mixSig + "&Expires=1763703600&KID=unistore,video"}},
		{Index: 11, MediaRole: "image", ImageURLs: []string{"https://wx1.sinaimg.cn/large/pic_11_jpg"}},
	}
	planner.setPlan(richMid, func(_ int) (site.DownloadPlan, error) {
		return site.DownloadPlan{
			Site:         site.Weibo,
			ItemKey:      "weibo:dynamic:" + richMid,
			TargetID:     richMid,
			Kind:         "image_note",
			CanonicalURL: "https://weibo.com/detail/" + richMid,
			AuthorUID:    "1000000001",
			AuthorName:   "合成博主",
			Title:        "十一项混排长文微博",
			Desc:         longText,
			PubTs:        1763700100,
			Images:       assets,
			Media:        site.WeiboLivePhotoMediaTransport("TRACE-Test-UA", false),
		}, nil
	})

	tkRich, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{TargetID: richMid})
	if err != nil {
		t.Fatalf("EnqueueWeiboWork rich post: %v", err)
	}
	doneRich := waitForTaskTerminal(t, mgr, tkRich.TaskID, 15*time.Second)
	if doneRich.Status != "completed" {
		t.Fatalf("rich post status=%s err=%s", doneRich.Status, doneRich.ErrorMessage)
	}
	if liveInitialHits.Load() == 0 || liveCDNHits.Load() == 0 {
		t.Fatalf("expected LivePhoto initial hop + CDN redirect hit, got init=%d cdn=%d", liveInitialHits.Load(), liveCDNHits.Load())
	}

	metaRich, exists, err := libStore.GetItem("weibo:dynamic:" + richMid)
	if err != nil || !exists {
		t.Fatalf("GetItem rich post: exists=%v err=%v", exists, err)
	}
	if metaRich.Text != longText || metaRich.Status != "complete" {
		t.Fatalf("rich post text/status mismatch: status=%q len(text)=%d want=%d", metaRich.Status, len(metaRich.Text), len(longText))
	}
	if len(metaRich.NotePages) != 11 {
		t.Fatalf("expected 11 ordered notePages, got %d", len(metaRich.NotePages))
	}
	expectedPaths := []string{
		"images/01.jpg",
		"images/02.png",
		"images/03.webp",
		"images/08.gif",
		"images/09.jpg",
		"images/09_live.mp4",
		"images/10.jpg",
		"images/10.mp4",
		"images/11.jpg",
	}
	for _, rel := range expectedPaths {
		if _, err := os.Stat(filepath.Join(metaRich.ItemDir, filepath.FromSlash(rel))); err != nil {
			t.Fatalf("expected cached file %s: %v", rel, err)
		}
	}
	// Verify GIF bytes preserved intact.
	savedGif, err := os.ReadFile(filepath.Join(metaRich.ItemDir, "images", "08.gif"))
	if err != nil || !bytes.Equal(savedGif, gifBytes) {
		t.Fatalf("GIF file not preserved verbatim: err=%v len=%d", err, len(savedGif))
	}
	// Verify LivePhoto motion clip is repackaged ISO MP4 with identical sample payloads.
	savedLive, err := os.ReadFile(filepath.Join(metaRich.ItemDir, "images", "09_live.mp4"))
	if err != nil {
		t.Fatalf("read 09_live.mp4: %v", err)
	}
	parsedLive, err := mp4.DecodeFile(bytes.NewReader(savedLive))
	if err != nil || parsedLive.Ftyp == nil || parsedLive.Ftyp.MajorBrand() != "mp42" {
		t.Fatalf("expected repackaged mp42 LivePhoto clip, err=%v ftyp=%v", err, parsedLive.Ftyp)
	}
	if gotSamples := extractTrackSamplePayloads(t, savedLive, parsedLive); len(gotSamples) != len(origLiveSamples) {
		t.Fatalf("LivePhoto sample count = %d, want %d", len(gotSamples), len(origLiveSamples))
	}
	if metaRich.NotePages[8].Kind != "motion" || metaRich.NotePages[8].Image != "images/09.jpg" || metaRich.NotePages[8].Motion != "images/09_live.mp4" {
		t.Fatalf("unexpected page 9 LivePhoto record: %+v", metaRich.NotePages[8])
	}
	if metaRich.NotePages[9].Kind != "video" || metaRich.NotePages[9].Video != "images/10.mp4" || metaRich.NotePages[9].Cover != "images/10.jpg" {
		t.Fatalf("unexpected page 10 mixed video record: %+v", metaRich.NotePages[9])
	}

	// Subtest B: LivePhoto redirect back to video.weibo.com/media/play OR to evil.example is blocked,
	// and single missing attachment marks yellow dot (partial) without failing remaining images.
	const partialMid = "5000000000000021"
	planner.setPlan(partialMid, func(_ int) (site.DownloadPlan, error) {
		return site.DownloadPlan{
			Site:       site.Weibo,
			ItemKey:    "weibo:dynamic:" + partialMid,
			TargetID:   partialMid,
			Kind:       "image_note",
			AuthorUID:  "1000000001",
			AuthorName: "合成博主",
			Title:      "单附件缺失黄点测试",
			PubTs:      1763700200,
			Images: []site.MediaImageAsset{
				{Index: 1, MediaRole: "image", ImageURLs: []string{"https://wx1.sinaimg.cn/large/pic_01_jpg"}},
				{Index: 2, MediaRole: "image", ImageURLs: []string{"https://wx1.sinaimg.cn/large/pic_02_missing"}},
				{Index: 3, MediaRole: "live_photo", DurationSec: 2, ImageURLs: []string{"https://wx1.sinaimg.cn/large/pic_03_jpg"}, VideoURLs: []string{"https://video.weibo.com/media/play?mode=loop"}},
			},
			Media: strictTransport,
		}, nil
	})
	tkPartial, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{TargetID: partialMid})
	if err != nil {
		t.Fatalf("EnqueueWeiboWork partial post: %v", err)
	}
	donePartial := waitForTaskTerminal(t, mgr, tkPartial.TaskID, 10*time.Second)
	if donePartial.Status != "partial" {
		t.Fatalf("partial post task status = %s, want partial (err=%s)", donePartial.Status, donePartial.ErrorMessage)
	}
	metaPartial, exists, err := libStore.GetItem("weibo:dynamic:" + partialMid)
	if err != nil || !exists {
		t.Fatalf("GetItem partial post: exists=%v err=%v", exists, err)
	}
	if metaPartial.Status != "partial" || len(metaPartial.Missing) != 2 {
		t.Fatalf("expected partial status with 2 missing records (404 img + blocked livephoto loop), got status=%q missing=%+v", metaPartial.Status, metaPartial.Missing)
	}
	if dot := library.ComputeDotState(metaPartial); dot.Dot != "yellow" {
		t.Fatalf("expected yellow dot for partial item, got %+v", dot)
	}
	if _, err := os.Stat(filepath.Join(metaPartial.ItemDir, "images", "01.jpg")); err != nil {
		t.Fatalf("expected non-missing image 01.jpg to still be saved: %v", err)
	}
	if _, err := os.Stat(filepath.Join(metaPartial.ItemDir, "images", "03.jpg")); err != nil {
		t.Fatalf("expected LivePhoto still 03.jpg to still be saved when motion redirect is blocked: %v", err)
	}

	// Subtest C: Forwarded post stored in weibo/<forwarder>/forwards/<mid>/ with via,
	// original author directory untouched, and re-caching never moves an existing directory.
	const fwdMid = "5000000000000030"
	const origAuthorUID = "3000000003"
	const forwarderUID = "2000000002"
	planner.setPlan(fwdMid, func(_ int) (site.DownloadPlan, error) {
		return site.DownloadPlan{
			Site:             site.Weibo,
			ItemKey:          "weibo:dynamic:" + fwdMid,
			TargetID:         fwdMid,
			Kind:             "image_note",
			AuthorUID:        origAuthorUID,
			AuthorName:       "原作者",
			Title:            "转发微博测试",
			Desc:             "转发微博正文",
			PubTs:            1763700300,
			IsForward:        true,
			OriginID:         "5000000000000099",
			OriginAuthorUID:  origAuthorUID,
			OriginAuthorName: "原作者",
			Images: []site.MediaImageAsset{
				{Index: 1, MediaRole: "image", ImageURLs: []string{"https://wx1.sinaimg.cn/large/pic_01_jpg"}},
			},
			Media: strictTransport,
		}, nil
	})
	tkFwd, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{
		TargetID: fwdMid,
		Via: &library.ItemVia{
			Reason:    library.ViaForward,
			Site:      string(site.Weibo),
			UID:       forwarderUID,
			Name:      "转发博主",
			DynamicID: fwdMid,
		},
	})
	if err != nil {
		t.Fatalf("EnqueueWeiboWork forward: %v", err)
	}
	doneFwd := waitForTaskTerminal(t, mgr, tkFwd.TaskID, 10*time.Second)
	if doneFwd.Status != "completed" {
		t.Fatalf("forward task status=%s err=%s", doneFwd.Status, doneFwd.ErrorMessage)
	}
	metaFwd, exists, err := libStore.GetItem("weibo:dynamic:" + fwdMid)
	if err != nil || !exists {
		t.Fatalf("GetItem forward: exists=%v err=%v", exists, err)
	}
	wantFwdDir := filepath.Join(libStore.CacheDir(), "weibo", forwarderUID, "forwards", fwdMid)
	if filepath.Clean(metaFwd.ItemDir) != filepath.Clean(wantFwdDir) {
		t.Fatalf("forward ItemDir = %q, want %q", metaFwd.ItemDir, wantFwdDir)
	}
	if metaFwd.Via == nil || metaFwd.Via.Reason != library.ViaForward || metaFwd.Via.UID != forwarderUID || metaFwd.Via.Site != "weibo" {
		t.Fatalf("unexpected forward via: %+v", metaFwd.Via)
	}
	if _, err := os.Stat(filepath.Join(libStore.CacheDir(), "weibo", origAuthorUID)); !os.IsNotExist(err) {
		t.Fatalf("original author folder must not be created for forwarded post, stat err=%v", err)
	}

	// Re-caching the already-cached forwarded post as a non-forward must stay in its existing folder.
	planner.setPlan(fwdMid, func(_ int) (site.DownloadPlan, error) {
		return site.DownloadPlan{
			Site:       site.Weibo,
			ItemKey:    "weibo:dynamic:" + fwdMid,
			TargetID:   fwdMid,
			Kind:       "image_note",
			AuthorUID:  origAuthorUID,
			AuthorName: "原作者",
			Title:      "转发微博重缓存不移动",
			PubTs:      1763700300,
			IsForward:  false,
			Images: []site.MediaImageAsset{
				{Index: 1, MediaRole: "image", ImageURLs: []string{"https://wx1.sinaimg.cn/large/pic_01_jpg"}},
			},
			Media: strictTransport,
		}, nil
	})
	tkRecache, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{TargetID: fwdMid})
	if err != nil {
		t.Fatalf("re-enqueue forward: %v", err)
	}
	doneRecache := waitForTaskTerminal(t, mgr, tkRecache.TaskID, 10*time.Second)
	if doneRecache.Status != "completed" {
		t.Fatalf("recache status=%s err=%s", doneRecache.Status, doneRecache.ErrorMessage)
	}
	metaRecache, _, err := libStore.GetItem("weibo:dynamic:" + fwdMid)
	if err != nil {
		t.Fatalf("GetItem after recache: %v", err)
	}
	if filepath.Clean(metaRecache.ItemDir) != filepath.Clean(wantFwdDir) {
		t.Fatalf("already-cached entry moved from %q to %q", wantFwdDir, metaRecache.ItemDir)
	}
	if metaRecache.DynamicType != "forward" || metaRecache.TypeLabel != "转发" || metaRecache.Via == nil || metaRecache.Via.UID != forwarderUID {
		t.Fatalf("re-caching already-cached forward lost forward classification or via: dt=%q label=%q via=%+v", metaRecache.DynamicType, metaRecache.TypeLabel, metaRecache.Via)
	}

	// Subtest D: Original post cached first, then re-enqueued via fast-retweet must NOT
	// overwrite its directory, via (stays nil), dynamicType (stays "draw"), or author ownership.
	const origFirstMid = "5000000000000031"
	planner.setPlan(origFirstMid, func(_ int) (site.DownloadPlan, error) {
		return site.DownloadPlan{
			Site:       site.Weibo,
			ItemKey:    "weibo:dynamic:" + origFirstMid,
			TargetID:   origFirstMid,
			Kind:       "image_note",
			AuthorUID:  origAuthorUID,
			AuthorName: "原作者",
			Title:      "原帖先缓存",
			Desc:       "原帖正文",
			PubTs:      1763700350,
			Images: []site.MediaImageAsset{
				{Index: 1, MediaRole: "image", ImageURLs: []string{"https://wx1.sinaimg.cn/large/pic_01_jpg"}},
			},
			Media: strictTransport,
		}, nil
	})
	tkOrig, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{TargetID: origFirstMid})
	if err != nil {
		t.Fatalf("EnqueueWeiboWork origFirst: %v", err)
	}
	if doneOrig := waitForTaskTerminal(t, mgr, tkOrig.TaskID, 10*time.Second); doneOrig.Status != "completed" {
		t.Fatalf("origFirst status=%s err=%s", doneOrig.Status, doneOrig.ErrorMessage)
	}
	wantOrigDir := filepath.Join(libStore.CacheDir(), "weibo", origAuthorUID, "posts", origFirstMid)

	// Now re-enqueue the exact same post via a fast-retweet with forwarder via.
	planner.setPlan(origFirstMid, func(_ int) (site.DownloadPlan, error) {
		return site.DownloadPlan{
			Site:          site.Weibo,
			ItemKey:       "weibo:dynamic:" + origFirstMid,
			TargetID:      origFirstMid,
			Kind:          "image_note",
			AuthorUID:     origAuthorUID,
			AuthorName:    "原作者",
			Title:         "快转重入队测试",
			Desc:          "原帖正文",
			PubTs:         1763700350,
			IsForward:     true,
			IsFastRetweet: true,
			Images: []site.MediaImageAsset{
				{Index: 1, MediaRole: "image", ImageURLs: []string{"https://wx1.sinaimg.cn/large/pic_01_jpg"}},
			},
			Media: strictTransport,
		}, nil
	})
	tkFastRetweet, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{
		TargetID: origFirstMid,
		Via: &library.ItemVia{
			Reason:    library.ViaForward,
			Site:      string(site.Weibo),
			UID:       forwarderUID,
			Name:      "转发博主",
			DynamicID: origFirstMid,
		},
	})
	if err != nil {
		t.Fatalf("re-enqueue origFirst via fast-retweet: %v", err)
	}
	if doneFR := waitForTaskTerminal(t, mgr, tkFastRetweet.TaskID, 10*time.Second); doneFR.Status != "completed" {
		t.Fatalf("fast-retweet recache status=%s err=%s", doneFR.Status, doneFR.ErrorMessage)
	}
	metaOrigAfter, exists, err := libStore.GetItem("weibo:dynamic:" + origFirstMid)
	if err != nil || !exists {
		t.Fatalf("GetItem origFirst after fast-retweet: exists=%v err=%v", exists, err)
	}
	if filepath.Clean(metaOrigAfter.ItemDir) != filepath.Clean(wantOrigDir) {
		t.Fatalf("origFirst moved from %q to %q", wantOrigDir, metaOrigAfter.ItemDir)
	}
	if metaOrigAfter.Via != nil {
		t.Fatalf("fast-retweet overwrote original post via: %+v", metaOrigAfter.Via)
	}
	if metaOrigAfter.DynamicType == "forward" || metaOrigAfter.DynamicType != "draw" || metaOrigAfter.TypeLabel != "图文" {
		t.Fatalf("fast-retweet corrupted original post dynamicType/typeLabel: dt=%q label=%q", metaOrigAfter.DynamicType, metaOrigAfter.TypeLabel)
	}
	counts, err := libStore.CountCachedWorks([]library.AuthorRef{
		{Site: "weibo", UID: origAuthorUID},
		{Site: "weibo", UID: forwarderUID},
	})
	if err != nil {
		t.Fatalf("CountCachedWorks: %v", err)
	}
	if counts["weibo:"+origAuthorUID] != 1 || counts["weibo:"+forwarderUID] != 1 {
		t.Fatalf("unexpected CountCachedWorks after fast-retweet recache: %+v (want orig=1, forwarder=1)", counts)
	}

	// RebuildIndex + media library filters must include Weibo posts, mixed video, and forwards.
	if _, err := libStore.RebuildIndex(); err != nil {
		t.Fatalf("RebuildIndex: %v", err)
	}
	vidItems, err := libStore.ListItems(library.FeedFilter{Site: "weibo", Kind: "video", Limit: 20})
	if err != nil || len(vidItems) != 1 || vidItems[0].ItemKey != "weibo:dynamic:"+richMid {
		t.Fatalf("weibo video filter after rebuild = %+v err=%v", vidItems, err)
	}
	fwdItems, err := libStore.ListItems(library.FeedFilter{Site: "weibo", Kind: "forward", Limit: 20})
	if err != nil || len(fwdItems) != 1 || fwdItems[0].ItemKey != "weibo:dynamic:"+fwdMid {
		t.Fatalf("weibo forward filter after rebuild = %+v err=%v", fwdItems, err)
	}

	// Zero signed-URL sentinels persisted anywhere.
	assertNoSentinelsInTreeAndDB(
		t,
		libStore.CacheDir(),
		dbPath,
		eventBuf.String(),
		[]string{liveSig, mixSig, "ssig=", "Expires=", "KID=", "ssig%3D", "Expires%3D", "KID%3D", "001live.mov", "mixed_10.mp4"},
		[]string{"video.weibo.com", "weibocdn.com"},
	)
}

func TestMultiSiteDispatchUnknownRejectionAndWeiboCircuitBreakerIsolation(t *testing.T) {
	t.Parallel()
	mp4Bytes := buildProgressiveWithoutElst(t, true, false, 0)
	douyinStarted := make(chan struct{}, 1)
	douyinRelease := make(chan struct{})

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/weibo/risk.mp4":
			w.WriteHeader(http.StatusTeapot) // 418 -> ErrKindRiskControl
		case "/douyin/ok.mp4":
			select {
			case douyinStarted <- struct{}{}:
			default:
			}
			<-douyinRelease
			serveRangeBytes(w, r, mp4Bytes, "video/mp4", 0, nil)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	mgr, _, srv, _, _ := setupDouyinDownloadTestEnv(t, handler, 2)
	wbPlanner := newFakeWeiboSitePlanner()
	dyPlanner := newFakeDouyinWorkPlanner()
	mgr.RegisterSitePlanner(wbPlanner)
	mgr.RegisterWorkPlanner(dyPlanner)

	// 1. Unknown site rejected explicitly in enqueueSingleTaskWithPlan AND runTask (never falls back to Bilibili).
	if _, err := mgr.enqueueSingleTaskWithPlan(Task{
		Site:     "unknown_site",
		Kind:     "video",
		TargetID: "12345",
		Title:    "未知站点",
	}, nil); err == nil || !site.IsKind(err, site.ErrKindBadRequest) {
		t.Fatalf("enqueueSingleTaskWithPlan unknown site = %v, want ErrKindBadRequest", err)
	}

	badTask := Task{
		TaskID:   "task-unknown-direct",
		Site:     "unknown_site",
		Kind:     "video",
		TargetID: "12345",
		Status:   "running",
	}
	// Persist row so finishTaskUpdate can mark it failed cleanly without touching Bilibili.
	now := time.Now().UTC().Format(time.RFC3339)
	if _, err := mgr.db.Exec(`INSERT INTO download_tasks (task_id, site, kind, source, target_id, page, title, status, created_at, updated_at) VALUES (?, ?, ?, 'manual', ?, 1, 'bad', 'running', ?, ?)`,
		badTask.TaskID, badTask.Site, badTask.Kind, badTask.TargetID, now, now); err != nil {
		t.Fatalf("insert unknown task row: %v", err)
	}
	mgr.runTask(context.Background(), badTask, false)
	detailBad, ok, err := mgr.TaskDetail(badTask.TaskID)
	if err != nil || !ok {
		t.Fatalf("TaskDetail(bad): ok=%v err=%v", ok, err)
	}
	if detailBad.Task.Status != "failed" || detailBad.Task.ErrorKind != site.ErrKindBadRequest {
		t.Fatalf("unknown site runTask got status=%q kind=%q, want failed/bad_request", detailBad.Task.Status, detailBad.Task.ErrorKind)
	}

	// 2. Weibo risk_control pauses ONLY Weibo tasks, leaving Douyin task unaffected and completing.
	wbLocal := site.WeiboMediaTransport("TRACE-Test-UA", true)
	dyLocal := site.DouyinVODTransport("TRACE-Test-UA", true)

	const dyID = "7400000000000000101"
	const dyUID = "MS4wLjABAAAA_test_douyin_isolation_001"
	dyPlanner.setPlan(dyID, func(_ int) (WorkDownloadPlan, error) {
		return WorkDownloadPlan{
			Site:        site.Douyin,
			Kind:        "video",
			TargetID:    dyID,
			AuthorUID:   dyUID,
			AuthorName:  "抖音合成作者",
			Title:       "并发隔离抖音视频",
			DurationSec: 2,
			VideoURLs:   []string{srv.URL + "/douyin/ok.mp4"},
			Transport:   dyLocal,
		}, nil
	})
	tDouyin, err := mgr.EnqueueDouyinWork(context.Background(), DouyinWorkEnqueueRequest{AwemeID: dyID})
	if err != nil {
		t.Fatalf("EnqueueDouyinWork: %v", err)
	}
	select {
	case <-douyinStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Douyin task to start")
	}

	// With MaxConcurrentTasks=2 and Douyin occupying 1 slot, wb1 runs immediately while wb2 stays queued.
	const wbMid1 = "5000000000000041"
	const wbMid2 = "5000000000000042"
	wbPlanner.setPlan(wbMid1, func(_ int) (site.DownloadPlan, error) {
		return site.DownloadPlan{
			Site:        site.Weibo,
			ItemKey:     "weibo:dynamic:" + wbMid1,
			TargetID:    wbMid1,
			Kind:        "single_mp4",
			AuthorUID:   "1000000001",
			AuthorName:  "合成博主",
			Title:       "风控触发微博1",
			DurationSec: 2,
			VideoURLs:   []string{srv.URL + "/weibo/risk.mp4"},
			Media:       wbLocal,
		}, nil
	})
	wbPlanner.setPlan(wbMid2, func(_ int) (site.DownloadPlan, error) {
		return site.DownloadPlan{
			Site:        site.Weibo,
			ItemKey:     "weibo:dynamic:" + wbMid2,
			TargetID:    wbMid2,
			Kind:        "single_mp4",
			AuthorUID:   "1000000001",
			AuthorName:  "合成博主",
			Title:       "风控排队微博2",
			DurationSec: 2,
			VideoURLs:   []string{srv.URL + "/weibo/risk.mp4"},
			Media:       wbLocal,
		}, nil
	})

	tWB1, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{TargetID: wbMid1})
	if err != nil {
		t.Fatalf("EnqueueWeiboWork wb1: %v", err)
	}
	tWB2, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{TargetID: wbMid2})
	if err != nil {
		t.Fatalf("EnqueueWeiboWork wb2: %v", err)
	}

	doneWB1 := waitForTaskTerminal(t, mgr, tWB1.TaskID, 10*time.Second)
	doneWB2 := waitForTaskTerminal(t, mgr, tWB2.TaskID, 10*time.Second)
	if doneWB1.Status != "paused" || doneWB1.PauseReason != site.ErrKindRiskControl {
		t.Fatalf("wb1 status=%q pauseReason=%q, want paused/risk_control", doneWB1.Status, doneWB1.PauseReason)
	}
	if doneWB2.Status != "paused" || doneWB2.PauseReason != site.ErrKindRiskControl {
		t.Fatalf("wb2 status=%q pauseReason=%q, want paused/risk_control", doneWB2.Status, doneWB2.PauseReason)
	}
	if wbPlanner.reportedCount() == 0 {
		t.Fatal("expected Weibo risk_control error to be reported to Weibo planner")
	}

	// Release Douyin task and confirm it completes unaffected by Weibo's circuit break.
	close(douyinRelease)
	doneDY := waitForTaskTerminal(t, mgr, tDouyin.TaskID, 10*time.Second)
	if doneDY.Status != "completed" {
		t.Fatalf("Douyin task affected by Weibo risk_control: status=%q pauseReason=%q err=%q", doneDY.Status, doneDY.PauseReason, doneDY.ErrorMessage)
	}
}

func TestWeiboRetweetOriginMetadataAndForwarderDirectoryPlacement(t *testing.T) {
	t.Parallel()
	mp4Payload := buildProgressiveWithoutElst(t, true, true, 8*1024)
	jpegPayload := syntheticJPEGMini()
	qtMovPayload, _ := buildSyntheticQuickTimeLivePhotoMov(t, true, true)

	const (
		subUID  = "1000000051"
		origUID = "1000000099"
		sigTok  = "RetweetSecretSig9988"
		subTok  = "RetweetCookieSub7766"
	)

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/large/outer.jpg", "/large/orig1.jpg", "/large/orig2.jpg", "/large/vcover.jpg", "/large/fast1.jpg":
			w.Header().Set("Content-Type", "image/jpeg")
			w.Header().Set("Content-Length", strconv.Itoa(len(jpegPayload)))
			_, _ = w.Write(jpegPayload)
		case "/orig2.mov":
			serveRangeBytes(w, r, qtMovPayload, "video/quicktime", 0, nil)
		case "/o0/rt_video.mp4":
			serveRangeBytes(w, r, mp4Payload, "video/mp4", 0, nil)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	mgr, libStore, _, dbPath, eventBuf := setupDouyinDownloadTestEnv(t, http.NotFoundHandler(), 2)
	mgr.SetMediaTransportWrap(func(_ http.RoundTripper) http.RoundTripper {
		return roundTripFunc(func(req *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			resp := rec.Result()
			resp.Request = req
			return resp, nil
		})
	})

	planner := newFakeWeiboSitePlanner()
	mgr.RegisterSitePlanner(planner)
	strictTransport := site.WeiboMediaTransport("TRACE-Test-UA", false)

	// Case A: Regular retweet with outer comment image + origin image + origin LivePhoto + origin article card.
	const midRegImages = "5000000000005101"
	planner.setPlan(midRegImages, func(_ int) (site.DownloadPlan, error) {
		return site.DownloadPlan{
			Site:               site.Weibo,
			ItemKey:            "weibo:dynamic:" + midRegImages,
			TargetID:           midRegImages,
			Kind:               "image_note",
			CanonicalURL:       "https://weibo.com/" + subUID + "/Q5101",
			AuthorUID:          subUID,
			AuthorName:         "订阅转发者",
			Title:              "外层转发评语",
			Desc:               "外层转发评语",
			PubTs:              1763800100,
			IsForward:          true,
			OriginID:           "5000000000009901",
			OriginMblogID:      "Q9901",
			OriginCanonicalURL: "https://weibo.com/" + origUID + "/Q9901?ssig=" + sigTok,
			OriginAuthorUID:    origUID,
			OriginAuthorName:   "原博主甲",
			OriginAuthorFace:   "https://tvax1.sinaimg.cn/orig.jpg?Expires=1999999999&ssig=" + sigTok,
			OriginPubTs:        1763790000,
			OriginText:         "完整的原博长文正文内容 https://f.video.weibocdn.com/x.mp4?ssig=" + sigTok + " SUB=" + subTok,
			OriginCard: &site.RichCardSummary{
				Kind:  "article",
				Label: "头条文章",
				Title: "原博头条文章",
				Desc:  "文章简介",
				URL:   "https://weibo.com/ttarticle/p/show?id=2309405000009901",
			},
			Images: []site.MediaImageAsset{
				{Index: 1, MediaRole: "image", FromOrigin: false, Width: 800, Height: 600, ImageURLs: []string{"https://wx1.sinaimg.cn/large/outer.jpg"}},
				{Index: 2, MediaRole: "image", FromOrigin: true, Width: 1200, Height: 900, ImageURLs: []string{"https://wx1.sinaimg.cn/large/orig1.jpg"}},
				{Index: 3, MediaRole: "live_photo", FromOrigin: true, Width: 1080, Height: 1440, DurationSec: 2, ImageURLs: []string{"https://wx1.sinaimg.cn/large/orig2.jpg"}, VideoURLs: []string{"https://livephoto.us.sinaimg.cn/orig2.mov?ssig=" + sigTok}},
			},
			Media: strictTransport,
		}, nil
	})

	tA, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{TargetID: midRegImages})
	if err != nil {
		t.Fatalf("EnqueueWeiboWork(regular images retweet): %v", err)
	}
	doneA := waitForTaskTerminal(t, mgr, tA.TaskID, 10*time.Second)
	if doneA.Status != "completed" {
		t.Fatalf("Case A status=%s err=%s", doneA.Status, doneA.ErrorMessage)
	}
	metaA, ok, err := libStore.GetItem("weibo:dynamic:" + midRegImages)
	if err != nil || !ok {
		t.Fatalf("GetItem(Case A): ok=%v err=%v", ok, err)
	}
	wantDirA := filepath.Join(libStore.CacheDir(), "weibo", subUID, "forwards", midRegImages)
	if filepath.Clean(metaA.ItemDir) != filepath.Clean(wantDirA) {
		t.Fatalf("Case A ItemDir=%q, want %q", metaA.ItemDir, wantDirA)
	}
	if metaA.Via == nil || metaA.Via.Reason != library.ViaForward || metaA.Via.UID != subUID {
		t.Fatalf("Case A Via=%+v, want forward/%s", metaA.Via, subUID)
	}
	if metaA.Origin == nil || metaA.Origin.Author.UID != origUID || !strings.Contains(metaA.Origin.Text, "完整的原博长文正文内容") || metaA.Origin.Card == nil || metaA.Origin.Card.Kind != "article" {
		t.Fatalf("Case A Origin=%+v", metaA.Origin)
	}
	if len(metaA.NotePages) != 3 || metaA.NotePages[0].FromOrigin || !metaA.NotePages[1].FromOrigin || !metaA.NotePages[2].FromOrigin {
		t.Fatalf("Case A NotePages FromOrigin mismatch: %+v", metaA.NotePages)
	}

	// Case B: Regular retweet of single video -> video.mp4 & cover.jpg under subUID/forwards/, Origin.VideoFromOrigin=true.
	const midRegVideo = "5000000000005102"
	planner.setPlan(midRegVideo, func(_ int) (site.DownloadPlan, error) {
		return site.DownloadPlan{
			Site:             site.Weibo,
			ItemKey:          "weibo:dynamic:" + midRegVideo,
			TargetID:         midRegVideo,
			Kind:             "single_mp4",
			CanonicalURL:     "https://weibo.com/" + subUID + "/Q5102",
			AuthorUID:        subUID,
			AuthorName:       "订阅转发者",
			Title:            "转发微博",
			Desc:             "转发微博",
			PubTs:            1763800200,
			DurationSec:      2,
			VideoCodec:       "avc",
			QualityLabel:     "1080P",
			Width:            1920,
			Height:           1080,
			IsForward:        true,
			OriginID:         "5000000000009902",
			OriginAuthorUID:  origUID,
			OriginAuthorName: "原视频作者",
			OriginPubTs:      1763795000,
			OriginText:       "原视频完整文字描述",
			OriginVideoTitle: "原视频清晰标题",
			VideoFromOrigin:  true,
			VideoURLs:        []string{"https://f.video.weibocdn.com/o0/rt_video.mp4?ssig=" + sigTok + "&Expires=1999999999&KID=unistore,video"},
			CoverURLs:        []string{"https://wx1.sinaimg.cn/large/vcover.jpg"},
			Media:            strictTransport,
		}, nil
	})
	tB, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{TargetID: midRegVideo})
	if err != nil {
		t.Fatalf("EnqueueWeiboWork(regular video retweet): %v", err)
	}
	doneB := waitForTaskTerminal(t, mgr, tB.TaskID, 10*time.Second)
	if doneB.Status != "completed" {
		t.Fatalf("Case B status=%s err=%s", doneB.Status, doneB.ErrorMessage)
	}
	metaB, ok, err := libStore.GetItem("weibo:dynamic:" + midRegVideo)
	if err != nil || !ok {
		t.Fatalf("GetItem(Case B): ok=%v err=%v", ok, err)
	}
	wantDirB := filepath.Join(libStore.CacheDir(), "weibo", subUID, "forwards", midRegVideo)
	if filepath.Clean(metaB.ItemDir) != filepath.Clean(wantDirB) {
		t.Fatalf("Case B ItemDir=%q, want %q", metaB.ItemDir, wantDirB)
	}
	if metaB.Origin == nil || !metaB.Origin.VideoFromOrigin || metaB.Origin.Title != "原视频清晰标题" || metaB.Origin.Text != "原视频完整文字描述" {
		t.Fatalf("Case B Origin=%+v", metaB.Origin)
	}
	var sawOrigVideoMedia bool
	for _, mf := range metaB.Media {
		if mf.Role == "video" && mf.FromOrigin {
			sawOrigVideoMedia = true
		}
	}
	if !sawOrigVideoMedia {
		t.Fatalf("Case B expected video MediaFile.FromOrigin=true, got %+v", metaB.Media)
	}

	// Case C: Fast-retweet (plan.AuthorUID = origUID, req.Via = {ViaForward, UID = subUID}) MUST land under subUID/forwards/, NEVER origUID!
	const midFast = "5000000000005103"
	planner.setPlan(midFast, func(_ int) (site.DownloadPlan, error) {
		return site.DownloadPlan{
			Site:          site.Weibo,
			ItemKey:       "weibo:dynamic:" + midFast,
			TargetID:      midFast,
			Kind:          "image_note",
			CanonicalURL:  "https://weibo.com/" + origUID + "/Q5103",
			AuthorUID:     origUID, // fast-retweet carries original author on post.Author!
			AuthorName:    "原博主甲",
			Title:         "快转的完整图文正文",
			Desc:          "快转的完整图文正文",
			PubTs:         1763800300,
			IsForward:     true,
			IsFastRetweet: true,
			OriginID:      "5000000000009903",
			Images: []site.MediaImageAsset{
				{Index: 1, MediaRole: "image", Width: 800, Height: 600, ImageURLs: []string{"https://wx1.sinaimg.cn/large/fast1.jpg"}},
			},
			Media: strictTransport,
		}, nil
	})
	tC, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{
		TargetID: midFast,
		Via:      &library.ItemVia{Reason: library.ViaForward, Site: "weibo", UID: subUID, Name: "订阅转发者", DynamicID: midFast},
	})
	if err != nil {
		t.Fatalf("EnqueueWeiboWork(fast-retweet): %v", err)
	}
	doneC := waitForTaskTerminal(t, mgr, tC.TaskID, 10*time.Second)
	if doneC.Status != "completed" {
		t.Fatalf("Case C status=%s err=%s", doneC.Status, doneC.ErrorMessage)
	}
	metaC, ok, err := libStore.GetItem("weibo:dynamic:" + midFast)
	if err != nil || !ok {
		t.Fatalf("GetItem(Case C): ok=%v err=%v", ok, err)
	}
	wantDirC := filepath.Join(libStore.CacheDir(), "weibo", subUID, "forwards", midFast)
	if filepath.Clean(metaC.ItemDir) != filepath.Clean(wantDirC) {
		t.Fatalf("Case C ItemDir=%q, want %q", metaC.ItemDir, wantDirC)
	}
	if metaC.Via == nil || metaC.Via.Reason != library.ViaForward || metaC.Via.UID != subUID {
		t.Fatalf("Case C Via=%+v, want forward/%s", metaC.Via, subUID)
	}

	// Verify ZERO files or directories were ever created under the original author's folder!
	origAuthorDir := filepath.Join(libStore.CacheDir(), "weibo", origUID)
	if _, statErr := os.Stat(origAuthorDir); !os.IsNotExist(statErr) {
		t.Fatalf("retweet caching MUST NEVER create original author folder %q (statErr=%v)", origAuthorDir, statErr)
	}

	assertNoSentinelsInTreeAndDB(t, libStore.CacheDir(), dbPath, eventBuf.String(),
		[]string{sigTok, subTok},
		[]string{"ssig=", "Expires=", "KID=", "weibocdn.com"},
	)
}

func waitForTaskTerminal(t *testing.T, mgr *Manager, taskID string, timeout time.Duration) Task {
	t.Helper()
	if timeout < 30*time.Second {
		timeout = 30 * time.Second
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		detail, ok, err := mgr.TaskDetail(taskID)
		if err == nil && ok {
			switch detail.Task.Status {
			case "completed", "partial", "failed", "paused", "canceled":
				mgr.mu.Lock()
				_, stillActive := mgr.activeRun[taskID]
				mgr.mu.Unlock()
				if !stillActive {
					return detail.Task
				}
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	detail, _, _ := mgr.TaskDetail(taskID)
	t.Fatalf("timed out waiting for task %s to finish; last status=%q err=%q", taskID, detail.Task.Status, detail.Task.ErrorMessage)
	return Task{}
}

func assertNoSentinelsInTreeAndDB(t *testing.T, cacheDir, dbPath, eventLog string, globalSentinels, manifestOnlySentinels []string) {
	t.Helper()
	checkContent := func(label, text string, list []string) {
		for _, s := range list {
			if strings.Contains(text, s) {
				t.Errorf("leaked sentinel %q in %s", s, label)
			}
		}
	}
	checkContent("task event log", eventLog, globalSentinels)

	if err := filepath.WalkDir(cacheDir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if strings.EqualFold(filepath.Base(path), "item.json") {
			raw, rErr := os.ReadFile(path)
			if rErr != nil {
				return rErr
			}
			checkContent(path, string(raw), globalSentinels)
			checkContent(path, string(raw), manifestOnlySentinels)
		}
		return nil
	}); err != nil {
		t.Fatalf("walk cacheDir: %v", err)
	}

	// Scan raw SQLite file (including WAL if present) for leaked sentinels.
	for _, p := range []string{dbPath, dbPath + "-wal"} {
		f, err := os.Open(p)
		if err != nil {
			continue
		}
		raw, rErr := io.ReadAll(f)
		_ = f.Close()
		if rErr == nil {
			checkContent(p, string(raw), globalSentinels)
		}
	}
}

func syntheticWeiboPlaceholderGIF480x360(t *testing.T) []byte {
	t.Helper()
	palette := color.Palette{
		color.RGBA{R: 240, G: 240, B: 240, A: 255},
		color.RGBA{R: 180, G: 180, B: 180, A: 255},
		color.RGBA{R: 120, G: 120, B: 120, A: 255},
	}
	img := image.NewPaletted(image.Rect(0, 0, 480, 360), palette)
	for y := 150; y < 210; y++ {
		for x := 180; x < 300; x++ {
			img.SetColorIndex(x, y, 2)
		}
	}
	var buf bytes.Buffer
	if err := gif.Encode(&buf, img, nil); err != nil {
		t.Fatalf("encode placeholder gif: %v", err)
	}
	return buf.Bytes()
}

func TestWeiboPlaceholderGIFDetectionFallbackAndGenuineGIFPreservation(t *testing.T) {
	t.Parallel()
	placeholderGIF := syntheticWeiboPlaceholderGIF480x360(t)
	genuineGIF := syntheticGIFMini()
	realJPEG := syntheticJPEGMini()

	var (
		fallbackWX1Hits atomic.Int32
		fallbackWX2Hits atomic.Int32
		allDeadHits     atomic.Int32
	)

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := strings.ToLower(r.Host)
		if host == "" {
			host = strings.ToLower(r.URL.Host)
		}
		switch {
		// Case (a): primary wx1 returns Sina 480x360 deleted-image placeholder GIF, fallback wx2 returns real JPEG.
		case host == "wx1.sinaimg.cn" && r.URL.Path == "/large/fallback_pic.jpg":
			fallbackWX1Hits.Add(1)
			w.Header().Set("Content-Type", "image/gif")
			w.Header().Set("Content-Length", strconv.Itoa(len(placeholderGIF)))
			_, _ = w.Write(placeholderGIF)

		case host == "wx2.sinaimg.cn" && r.URL.Path == "/large/fallback_pic.jpg":
			fallbackWX2Hits.Add(1)
			w.Header().Set("Content-Type", "image/jpeg")
			w.Header().Set("Content-Length", strconv.Itoa(len(realJPEG)))
			_, _ = w.Write(realJPEG)

		// Case (b): ALL hosts and size tiers return the 480x360 deleted-image placeholder GIF.
		case strings.HasSuffix(host, ".sinaimg.cn") && strings.HasSuffix(r.URL.Path, "/purged_pic.jpg"):
			allDeadHits.Add(1)
			w.Header().Set("Content-Type", "image/gif")
			w.Header().Set("Content-Length", strconv.Itoa(len(placeholderGIF)))
			_, _ = w.Write(placeholderGIF)

		// Case (c): genuine Weibo GIF slot returns GIF89a (must NEVER be rejected).
		case host == "wx1.sinaimg.cn" && r.URL.Path == "/large/genuine_anim.gif":
			w.Header().Set("Content-Type", "image/gif")
			w.Header().Set("Content-Length", strconv.Itoa(len(genuineGIF)))
			_, _ = w.Write(genuineGIF)

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	mgr, libStore, _, _, _ := setupDouyinDownloadTestEnv(t, http.NotFoundHandler(), 2)
	mgr.SetMediaTransportWrap(func(_ http.RoundTripper) http.RoundTripper {
		return roundTripFunc(func(req *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			resp := rec.Result()
			resp.Request = req
			return resp, nil
		})
	})

	planner := newFakeWeiboSitePlanner()
	mgr.RegisterSitePlanner(planner)
	strictTransport := site.WeiboMediaTransport("TRACE-Test-UA", false)

	// (a) Placeholder GIF on primary wx1 rotates to fallback host wx2 and saves real JPEG cleanly.
	const midFallback = "5000000000006001"
	planner.setPlan(midFallback, func(_ int) (site.DownloadPlan, error) {
		return site.DownloadPlan{
			Site:       site.Weibo,
			ItemKey:    "weibo:dynamic:" + midFallback,
			TargetID:   midFallback,
			Kind:       "image_note",
			AuthorUID:  "1000000001",
			AuthorName: "合成博主",
			Title:      "占位图切换节点成功",
			PubTs:      1763820100,
			Images: []site.MediaImageAsset{
				{Index: 1, MediaRole: "image", Width: 1440, Height: 1080, ImageURLs: []string{"https://wx1.sinaimg.cn/large/fallback_pic.jpg"}},
			},
			Media: strictTransport,
		}, nil
	})
	tA, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{TargetID: midFallback})
	if err != nil {
		t.Fatalf("EnqueueWeiboWork(fallback): %v", err)
	}
	doneA := waitForTaskTerminal(t, mgr, tA.TaskID, 10*time.Second)
	if doneA.Status != "completed" {
		t.Fatalf("case (a) status=%s err=%s, want completed", doneA.Status, doneA.ErrorMessage)
	}
	if fallbackWX1Hits.Load() == 0 || fallbackWX2Hits.Load() == 0 {
		t.Fatalf("expected wx1 placeholder hit + wx2 fallback hit, got wx1=%d wx2=%d", fallbackWX1Hits.Load(), fallbackWX2Hits.Load())
	}
	metaA, ok, err := libStore.GetItem("weibo:dynamic:" + midFallback)
	if err != nil || !ok || metaA.Status != "complete" || len(metaA.NotePages) != 1 || metaA.NotePages[0].Image != "images/01.jpg" {
		t.Fatalf("case (a) unexpected meta: ok=%v err=%v status=%q pages=%+v", ok, err, metaA.Status, metaA.NotePages)
	}

	// (b) All tiers/hosts + 1x GetPost refresh return placeholder GIF -> recorded as missing ("图片已在源站失效"), partial yellow dot, NEVER fake complete!
	const midPurged = "5000000000006002"
	planner.setPlan(midPurged, func(_ int) (site.DownloadPlan, error) {
		return site.DownloadPlan{
			Site:       site.Weibo,
			ItemKey:    "weibo:dynamic:" + midPurged,
			TargetID:   midPurged,
			Kind:       "image_note",
			AuthorUID:  "1000000001",
			AuthorName: "合成博主",
			Title:      "全部占位图记缺失",
			PubTs:      1763820200,
			Images: []site.MediaImageAsset{
				{Index: 1, MediaRole: "image", Width: 1440, Height: 1080, ImageURLs: []string{"https://wx1.sinaimg.cn/large/purged_pic.jpg"}},
			},
			Media: strictTransport,
		}, nil
	})
	tB, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{TargetID: midPurged})
	if err != nil {
		t.Fatalf("EnqueueWeiboWork(purged): %v", err)
	}
	doneB := waitForTaskTerminal(t, mgr, tB.TaskID, 10*time.Second)
	if doneB.Status != "partial" {
		t.Fatalf("case (b) status=%s err=%s, want partial (never fake complete)", doneB.Status, doneB.ErrorMessage)
	}
	if planner.callCount(midPurged) != 2 {
		t.Fatalf("case (b) expected 1 initial + 1 GetPost refresh, got %d calls", planner.callCount(midPurged))
	}
	if allDeadHits.Load() < 2 {
		t.Fatalf("case (b) expected fallback candidates to be tried, got %d hits", allDeadHits.Load())
	}
	metaB, ok, err := libStore.GetItem("weibo:dynamic:" + midPurged)
	if err != nil || !ok || metaB.Status != "partial" || len(metaB.Missing) != 1 || !strings.Contains(metaB.Missing[0].Reason, WeiboImageUnavailableReason) {
		t.Fatalf("case (b) unexpected meta: ok=%v err=%v status=%q missing=%+v", ok, err, metaB.Status, metaB.Missing)
	}
	if dot := library.ComputeDotState(metaB); dot.Dot != "yellow" {
		t.Fatalf("case (b) expected yellow dot, got %+v", dot)
	}
	if _, err := os.Stat(filepath.Join(metaB.ItemDir, "images", "01.gif")); !os.IsNotExist(err) {
		t.Fatalf("case (b) placeholder GIF must NOT be saved as images/01.gif (stat err=%v)", err)
	}

	// (c) Genuine Weibo GIF slot (MediaRole="gif") must NEVER be rejected.
	const midGenuineGIF = "5000000000006003"
	planner.setPlan(midGenuineGIF, func(_ int) (site.DownloadPlan, error) {
		return site.DownloadPlan{
			Site:       site.Weibo,
			ItemKey:    "weibo:dynamic:" + midGenuineGIF,
			TargetID:   midGenuineGIF,
			Kind:       "image_note",
			AuthorUID:  "1000000001",
			AuthorName: "合成博主",
			Title:      "真实动图保留",
			PubTs:      1763820300,
			Images: []site.MediaImageAsset{
				{Index: 1, MediaRole: "gif", Width: 480, Height: 360, ImageURLs: []string{"https://wx1.sinaimg.cn/large/genuine_anim.gif"}},
			},
			Media: strictTransport,
		}, nil
	})
	tC, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{TargetID: midGenuineGIF})
	if err != nil {
		t.Fatalf("EnqueueWeiboWork(genuine gif): %v", err)
	}
	doneC := waitForTaskTerminal(t, mgr, tC.TaskID, 10*time.Second)
	if doneC.Status != "completed" {
		t.Fatalf("case (c) status=%s err=%s, want completed", doneC.Status, doneC.ErrorMessage)
	}
	metaC, ok, err := libStore.GetItem("weibo:dynamic:" + midGenuineGIF)
	if err != nil || !ok || metaC.Status != "complete" || len(metaC.NotePages) != 1 || metaC.NotePages[0].Image != "images/01.gif" {
		t.Fatalf("case (c) unexpected meta: ok=%v err=%v status=%q pages=%+v", ok, err, metaC.Status, metaC.NotePages)
	}
	savedBytes, err := os.ReadFile(filepath.Join(metaC.ItemDir, "images", "01.gif"))
	if err != nil || !bytes.Equal(savedBytes, genuineGIF) {
		t.Fatalf("case (c) genuine GIF not preserved verbatim: err=%v len=%d", err, len(savedBytes))
	}
}

func TestWeiboLivePhotoPlaceholderStillFrameStillDownloadsMotionClip(t *testing.T) {
	t.Parallel()
	placeholderGIF := syntheticWeiboPlaceholderGIF480x360(t)
	movBytes, origSamples := buildSyntheticQuickTimeLivePhotoMov(t, true, true)
	const liveSig = "LivePhotoMotionKeepSig001"

	var liveClipHits atomic.Int32
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := strings.ToLower(r.Host)
		if host == "" {
			host = strings.ToLower(r.URL.Host)
		}
		switch {
		case strings.HasSuffix(host, ".sinaimg.cn") && strings.HasSuffix(r.URL.Path, "/purged_live_still.jpg"):
			w.Header().Set("Content-Type", "image/gif")
			w.Header().Set("Content-Length", strconv.Itoa(len(placeholderGIF)))
			_, _ = w.Write(placeholderGIF)

		case host == "video.weibo.com" && r.URL.Path == "/media/play":
			http.Redirect(w, r, "https://livephoto.us.sinaimg.cn/kept_motion.mov?Expires=1763703600&ssig="+liveSig+"&KID=unistore,video", http.StatusFound)

		case host == "livephoto.us.sinaimg.cn" && r.URL.Path == "/kept_motion.mov":
			liveClipHits.Add(1)
			serveRangeBytes(w, r, movBytes, "video/quicktime", 0, nil)

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	mgr, libStore, _, _, _ := setupDouyinDownloadTestEnv(t, http.NotFoundHandler(), 2)
	mgr.SetMediaTransportWrap(func(_ http.RoundTripper) http.RoundTripper {
		return roundTripFunc(func(req *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			resp := rec.Result()
			resp.Request = req
			return resp, nil
		})
	})

	planner := newFakeWeiboSitePlanner()
	mgr.RegisterSitePlanner(planner)
	strictTransport := site.WeiboMediaTransport("TRACE-Test-UA", false)

	const midLive = "5000000000006004"
	planner.setPlan(midLive, func(_ int) (site.DownloadPlan, error) {
		return site.DownloadPlan{
			Site:       site.Weibo,
			ItemKey:    "weibo:dynamic:" + midLive,
			TargetID:   midLive,
			Kind:       "image_note",
			AuthorUID:  "1000000001",
			AuthorName: "合成博主",
			Title:      "实况静帧失效仍缓存动态视频",
			PubTs:      1763820400,
			Images: []site.MediaImageAsset{
				{
					Index:       1,
					MediaRole:   "live_photo",
					Width:       1080,
					Height:      1440,
					DurationSec: 2,
					ImageURLs:   []string{"https://wx1.sinaimg.cn/large/purged_live_still.jpg"},
					VideoURLs:   []string{"https://video.weibo.com/media/play?livephoto=https%3A%2F%2Flivephoto.us.sinaimg.cn%2Fkept_motion.mov"},
				},
			},
			Media: strictTransport,
		}, nil
	})

	tk, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{TargetID: midLive})
	if err != nil {
		t.Fatalf("EnqueueWeiboWork(livephoto placeholder still): %v", err)
	}
	done := waitForTaskTerminal(t, mgr, tk.TaskID, 10*time.Second)
	if done.Status != "partial" {
		t.Fatalf("status=%s err=%s, want partial", done.Status, done.ErrorMessage)
	}
	if liveClipHits.Load() == 0 {
		t.Fatalf("expected motion clip download to still be attempted when still frame is placeholder GIF")
	}

	meta, ok, err := libStore.GetItem("weibo:dynamic:" + midLive)
	if err != nil || !ok {
		t.Fatalf("GetItem: ok=%v err=%v", ok, err)
	}
	if meta.Status != "partial" {
		t.Fatalf("meta.Status=%q, want partial", meta.Status)
	}
	if dot := library.ComputeDotState(meta); dot.Dot != "yellow" {
		t.Fatalf("expected yellow dot, got %+v", dot)
	}
	if len(meta.Missing) != 1 || meta.Missing[0].Item != "page_01" || !strings.Contains(meta.Missing[0].Reason, WeiboImageUnavailableReason) {
		t.Fatalf("expected single missing still-frame reason %q, got %+v", WeiboImageUnavailableReason, meta.Missing)
	}
	if len(meta.NotePages) != 1 || meta.NotePages[0].Kind != "motion" || meta.NotePages[0].Image != "" || meta.NotePages[0].Motion != "images/01_live.mp4" {
		t.Fatalf("unexpected NotePages: %+v", meta.NotePages)
	}
	if _, statErr := os.Stat(filepath.Join(meta.ItemDir, "images", "01.gif")); !os.IsNotExist(statErr) {
		t.Fatalf("placeholder GIF must not be saved as images/01.gif (statErr=%v)", statErr)
	}

	savedClip, err := os.ReadFile(filepath.Join(meta.ItemDir, "images", "01_live.mp4"))
	if err != nil {
		t.Fatalf("expected images/01_live.mp4 to be saved: %v", err)
	}
	parsedClip, err := mp4.DecodeFile(bytes.NewReader(savedClip))
	if err != nil {
		t.Fatalf("decode saved images/01_live.mp4: %v", err)
	}
	if gotSamples := extractTrackSamplePayloads(t, savedClip, parsedClip); len(gotSamples) != len(origSamples) {
		t.Fatalf("saved motion clip sample count=%d, want %d", len(gotSamples), len(origSamples))
	}
}

// A placeholder GIF saved by a build before the placeholder check (seen in
// real use, 2026-11-23) must not be reused on retry: it is removed and the
// picture is fetched again.
func TestWeiboRetryDropsPreviouslySavedPlaceholderGIF(t *testing.T) {
	t.Parallel()
	placeholderGIF := syntheticWeiboPlaceholderGIF480x360(t)
	realJPEG := syntheticJPEGMini()

	var stillHits atomic.Int32
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/restored_still.jpg") {
			stillHits.Add(1)
			w.Header().Set("Content-Type", "image/jpeg")
			w.Header().Set("Content-Length", strconv.Itoa(len(realJPEG)))
			_, _ = w.Write(realJPEG)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	})

	mgr, libStore, _, _, _ := setupDouyinDownloadTestEnv(t, http.NotFoundHandler(), 2)
	cacheDir := libStore.CacheDir()
	mgr.SetMediaTransportWrap(func(_ http.RoundTripper) http.RoundTripper {
		return roundTripFunc(func(req *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			resp := rec.Result()
			resp.Request = req
			return resp, nil
		})
	})

	const mid = "5000000000006099"
	itemKey := "weibo:dynamic:" + mid
	itemDir := filepath.Join(cacheDir, "weibo", "1000000001", "posts", mid)
	if err := os.MkdirAll(filepath.Join(itemDir, "images"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(itemDir, "images", "01.gif"), placeholderGIF, 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(placeholderGIF)
	if _, err := libStore.SaveItem(itemDir, library.ItemMetadata{
		Version: 1, ID: "dynamic:" + mid, Site: "weibo", Kind: "dynamic", Status: "complete",
		Title:  "旧版保存的占位图",
		Author: library.ItemAuthor{Site: "weibo", UID: "1000000001", Name: "合成博主"},
		Media: []library.MediaFile{{
			Role: "image", Path: "images/01.gif", Bytes: int64(len(placeholderGIF)),
			SHA256: hex.EncodeToString(sum[:]),
		}},
		NotePages: []library.NotePageRecord{{Index: 1, Kind: "image", Image: "images/01.gif", Width: 1080, Height: 1440}},
	}); err != nil {
		t.Fatalf("seed placeholder item: %v", err)
	}

	planner := newFakeWeiboSitePlanner()
	mgr.RegisterSitePlanner(planner)
	strictTransport := site.WeiboMediaTransport("TRACE-Test-UA", false)
	planner.setPlan(mid, func(_ int) (site.DownloadPlan, error) {
		return site.DownloadPlan{
			Site: site.Weibo, ItemKey: itemKey, TargetID: mid, Kind: "image_note",
			AuthorUID: "1000000001", AuthorName: "合成博主", Title: "旧版保存的占位图", PubTs: 1763820400,
			Images: []site.MediaImageAsset{{
				Index: 1, MediaRole: "image", Width: 1080, Height: 1440,
				ImageURLs: []string{"https://wx1.sinaimg.cn/large/restored_still.jpg"},
			}},
			Media: strictTransport,
		}, nil
	})

	tk, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{TargetID: mid})
	if err != nil {
		t.Fatalf("EnqueueWeiboWork: %v", err)
	}
	done := waitForTaskTerminal(t, mgr, tk.TaskID, 10*time.Second)
	if done.Status != "completed" {
		t.Fatalf("status=%s err=%s, want completed", done.Status, done.ErrorMessage)
	}
	if stillHits.Load() == 0 {
		t.Fatalf("placeholder GIF was reused; the picture was never fetched again")
	}
	if _, statErr := os.Stat(filepath.Join(itemDir, "images", "01.gif")); !os.IsNotExist(statErr) {
		t.Fatalf("old placeholder images/01.gif must be removed (statErr=%v)", statErr)
	}
	meta, ok, err := libStore.GetItem(itemKey)
	if err != nil || !ok {
		t.Fatalf("GetItem: ok=%v err=%v", ok, err)
	}
	if len(meta.NotePages) != 1 || meta.NotePages[0].Image != "images/01.jpg" {
		t.Fatalf("expected images/01.jpg after retry, got %+v", meta.NotePages)
	}
}

// Originals only (user request 2026-11-24): the retry expansion may switch
// CDN hosts and upgrade to /large/, but never downgrade to a recompressed tier.
func TestExpandWeiboImageCandidatesNeverDowngrades(t *testing.T) {
	t.Parallel()
	got := expandWeiboImageCandidates([]string{
		"https://wx2.sinaimg.cn/large/SynthPid0002.jpg",
		"https://wx3.sinaimg.cn/mw2000/SynthPid0002.jpg",
	})
	sawUpgrade := false
	for _, u := range got {
		for _, bad := range []string{"/bmiddle/", "/orj1080/", "/orj360/", "/mw690/"} {
			if strings.Contains(u, bad) {
				t.Fatalf("candidate %q downgrades to a compressed tier; all=%v", u, got)
			}
		}
		if u == "https://wx3.sinaimg.cn/large/SynthPid0002.jpg" {
			sawUpgrade = true
		}
	}
	if !sawUpgrade {
		t.Fatalf("expected /mw2000/ to be upgraded to /large/; got %v", got)
	}
	if !strings.Contains(strings.Join(got, " "), "https://wx1.sinaimg.cn/large/SynthPid0002.jpg") {
		t.Fatalf("expected alternate CDN host for /large/; got %v", got)
	}
}

func TestWeiboCardCoverOffAllowlistSkipRetryHealAndRedirectDegrade(t *testing.T) {
	t.Parallel()

	var (
		totalMediaHits  atomic.Int32
		thirdPartyHits  atomic.Int32
		sinaimgRedirHit atomic.Int32
	)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		totalMediaHits.Add(1)
		host := strings.ToLower(r.Host)
		if host == "" {
			host = strings.ToLower(r.URL.Host)
		}
		switch {
		case strings.HasSuffix(host, ".sinaimg.cn") && r.URL.Path == "/large/card_redir.jpg":
			sinaimgRedirHit.Add(1)
			http.Redirect(w, r, "https://cdn.thirdparty.example/card_cover.jpg", http.StatusFound)
		case strings.HasSuffix(host, ".sinaimg.cn") && r.URL.Path == "/large/primary_redir.jpg":
			sinaimgRedirHit.Add(1)
			http.Redirect(w, r, "https://cdn.thirdparty.example/primary_img.jpg", http.StatusFound)
		case host == "cdn.thirdparty.example":
			thirdPartyHits.Add(1)
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	mgr, libStore, _, _, _ := setupDouyinDownloadTestEnv(t, http.NotFoundHandler(), 2)
	mgr.SetMediaTransportWrap(func(_ http.RoundTripper) http.RoundTripper {
		return roundTripFunc(func(req *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			resp := rec.Result()
			resp.Request = req
			return resp, nil
		})
	})
	planner := newFakeWeiboSitePlanner()
	mgr.RegisterSitePlanner(planner)
	strictTransport := site.WeiboMediaTransport("TRACE-Test-UA", false)

	// 1. Direct WorkDownloadPlan for a card-only post with off-allowlist CoverURLs
	//    must skip the cover cleanly with 0 HTTP requests and complete at standard v6.
	const midDirect = "5000000000000501"
	directPlan := WorkDownloadPlan{
		Site:         site.Weibo,
		ItemKey:      "weibo:dynamic:" + midDirect,
		TargetID:     midDirect,
		Kind:         "dynamic",
		CanonicalURL: "https://weibo.com/1000000001/O00000501",
		AuthorUID:    "1000000001",
		AuthorName:   "合成博主",
		Title:        "外链文章分享",
		Desc:         "分享一篇外部专栏文章",
		PubTs:        1765100001,
		Card: &site.RichCardSummary{
			Kind:  "webpage",
			Label: "网页链接",
			Title: "合成外部专栏",
			URL:   "https://example.com/column/501",
		},
		CoverURLs: []string{
			"https://img.t.sinajs.cn/t6/style/images/face/face_card_longwb.png",
			"https://pic1.zhimg.com/v2-synth501.jpg",
		},
		Transport: strictTransport,
	}
	tkDirect, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{
		TargetID: midDirect,
		Plan:     &directPlan,
	})
	if err != nil {
		t.Fatalf("EnqueueWeiboWork(direct): %v", err)
	}
	if tkDirect.CoverURL != "" {
		t.Fatalf("enqueued card-only task kept off-allowlist cover_url: %q", tkDirect.CoverURL)
	}
	doneDirect := waitForTaskTerminal(t, mgr, tkDirect.TaskID, 10*time.Second)
	if doneDirect.Status != "completed" || doneDirect.Progress != 1.0 || doneDirect.CoverURL != "" || doneDirect.ErrorMessage != "" {
		t.Fatalf("direct off-allowlist card task = %+v, want completed/1.0/empty cover/empty err", doneDirect)
	}
	if totalMediaHits.Load() != 0 {
		t.Fatalf("expected 0 HTTP requests for off-allowlist card covers, got %d", totalMediaHits.Load())
	}
	metaDirect, ok, err := libStore.GetItem("weibo:dynamic:" + midDirect)
	if err != nil || !ok {
		t.Fatalf("GetItem(direct): ok=%v err=%v", ok, err)
	}
	if metaDirect.Status != "complete" || len(metaDirect.Missing) != 0 || metaDirect.CacheStandardVersion != library.WeiboCacheStandardVersion {
		t.Fatalf("direct meta = status=%q missing=%+v std=%d, want complete/empty/%d",
			metaDirect.Status, metaDirect.Missing, metaDirect.CacheStandardVersion, library.WeiboCacheStandardVersion)
	}

	// 2. Retrying a pre-existing partial Weibo card item (missing cover blocked)
	//    with the fixed planner heals both item and task cleanly with 0 HTTP requests.
	const midRetry = "5000000000000502"
	retryKey := "weibo:dynamic:" + midRetry
	retryDir, err := library.WeiboPostDir(libStore.CacheDir(), "1000000001", midRetry, false)
	if err != nil {
		t.Fatalf("WeiboPostDir: %v", err)
	}
	if _, err := libStore.SaveItem(retryDir, library.ItemMetadata{
		Version:     1,
		ID:          "dynamic:" + midRetry,
		Site:        string(site.Weibo),
		Kind:        "dynamic",
		Status:      "partial",
		Title:       "历史部分完成外链卡",
		Desc:        "历史部分完成外链卡",
		Text:        "历史部分完成外链卡",
		DynamicType: "word",
		TypeLabel:   "文字",
		URL:         "https://weibo.com/1000000001/O00000502",
		PubTs:       1765100002,
		CachedAt:    "2026-12-08T00:00:00Z",
		Author:      library.ItemAuthor{Site: string(site.Weibo), UID: "1000000001", Name: "合成博主"},
		Card: &library.ItemRichCard{
			Kind:  "webpage",
			Label: "网页链接",
			Title: "历史外链标题",
			URL:   "https://example.com/column/502",
		},
		Missing: []library.MissingRecord{{Item: "cover", Reason: "封面保存失败 (blocked)"}},
	}); err != nil {
		t.Fatalf("seed partial item: %v", err)
	}
	const retryTaskID = "dl-wb-partial-502"
	nowStr := time.Now().UTC().Format(time.RFC3339)
	if _, err := mgr.db.Exec(`
		INSERT INTO download_tasks (
			task_id, site, kind, source, target_id, cid, page, title, part_title,
			mid, author_uid, author_name, author_face, cover_url, cache_linked_videos,
			status, pause_reason, error_kind, error_message, quality_hint,
			bytes_downloaded, total_bytes, progress, item_key, item_dir,
			files_json, attempts_json, created_at, updated_at, via_json
		) VALUES (?, 'weibo', 'dynamic', 'queue', ?, 0, 1, '历史部分完成外链卡', '',
			0, '1000000001', '合成博主', '', 'https://img.t.sinajs.cn/t6/style/images/face/face_card_longwb.png', 0,
			'partial', '', '', '封面保存失败 (blocked)', '',
			0, 0, 0, ?, ?,
			'[{"role":"cover","path":"cover","status":"failed","error":"封面保存失败 (blocked)"}]', '[]', ?, ?, '')
	`, retryTaskID, midRetry, retryKey, retryDir, nowStr, nowStr); err != nil {
		t.Fatalf("seed partial task: %v", err)
	}
	planner.setPlan(midRetry, func(_ int) (site.DownloadPlan, error) {
		return site.DownloadPlan{
			Site:         site.Weibo,
			ItemKey:      retryKey,
			TargetID:     midRetry,
			Kind:         "image_note",
			CanonicalURL: "https://weibo.com/1000000001/O00000502",
			AuthorUID:    "1000000001",
			AuthorName:   "合成博主",
			Title:        "历史部分完成外链卡",
			Desc:         "历史部分完成外链卡",
			PubTs:        1765100002,
			Card: &site.RichCardSummary{
				Kind:  "webpage",
				Label: "网页链接",
				Title: "历史外链标题",
				URL:   "https://example.com/column/502",
			},
			Media: strictTransport,
		}, nil
	})
	if _, err := mgr.Retry(retryTaskID); err != nil {
		t.Fatalf("Retry: %v", err)
	}
	doneRetry := waitForTaskTerminal(t, mgr, retryTaskID, 10*time.Second)
	if doneRetry.Status != "completed" || doneRetry.Progress != 1.0 || doneRetry.CoverURL != "" || doneRetry.ErrorMessage != "" {
		t.Fatalf("retried card task = %+v, want completed/1.0/empty cover/empty err", doneRetry)
	}
	if totalMediaHits.Load() != 0 {
		t.Fatalf("expected 0 HTTP requests on fixed retry, got %d", totalMediaHits.Load())
	}
	metaRetry, ok, err := libStore.GetItem(retryKey)
	if err != nil || !ok {
		t.Fatalf("GetItem(retry): ok=%v err=%v", ok, err)
	}
	if metaRetry.Status != "complete" || len(metaRetry.Missing) != 0 || metaRetry.CacheStandardVersion != library.WeiboCacheStandardVersion {
		t.Fatalf("retried meta = status=%q missing=%+v std=%d, want complete/empty/%d",
			metaRetry.Status, metaRetry.Missing, metaRetry.CacheStandardVersion, library.WeiboCacheStandardVersion)
	}

	// 3. Card-only post whose valid sinaimg.cn cover 302-redirects to an off-allowlist host:
	//    strict redirect check blocks the third-party hop AND card-only post degrades cleanly.
	const midCardRedir = "5000000000000503"
	cardRedirPlan := WorkDownloadPlan{
		Site:         site.Weibo,
		ItemKey:      "weibo:dynamic:" + midCardRedir,
		TargetID:     midCardRedir,
		Kind:         "dynamic",
		CanonicalURL: "https://weibo.com/1000000001/O00000503",
		AuthorUID:    "1000000001",
		AuthorName:   "合成博主",
		Title:        "卡片封面302越界降级",
		Desc:         "卡片封面302越界降级",
		PubTs:        1765100003,
		Card: &site.RichCardSummary{
			Kind:  "webpage",
			Label: "网页链接",
			Title: "重定向测试卡",
			URL:   "https://example.com/column/503",
		},
		CoverURLs: []string{"https://wx1.sinaimg.cn/large/card_redir.jpg"},
		Transport: strictTransport,
	}
	tkCardRedir, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{
		TargetID: midCardRedir,
		Plan:     &cardRedirPlan,
	})
	if err != nil {
		t.Fatalf("EnqueueWeiboWork(cardRedir): %v", err)
	}
	doneCardRedir := waitForTaskTerminal(t, mgr, tkCardRedir.TaskID, 10*time.Second)
	if doneCardRedir.Status != "completed" || doneCardRedir.CoverURL != "" || doneCardRedir.ErrorMessage != "" {
		t.Fatalf("card redirect task = %+v, want completed with empty cover/err", doneCardRedir)
	}
	if thirdPartyHits.Load() != 0 {
		t.Fatalf("blocked third-party redirect target was contacted %d times!", thirdPartyHits.Load())
	}
	if sinaimgRedirHit.Load() == 0 {
		t.Fatal("expected initial sinaimg.cn hop before redirect block")
	}
	metaCardRedir, ok, err := libStore.GetItem("weibo:dynamic:" + midCardRedir)
	if err != nil || !ok {
		t.Fatalf("GetItem(cardRedir): ok=%v err=%v", ok, err)
	}
	if metaCardRedir.Status != "complete" || len(metaCardRedir.Missing) != 0 || metaCardRedir.CacheStandardVersion != library.WeiboCacheStandardVersion {
		t.Fatalf("cardRedir meta = status=%q missing=%+v std=%d, want complete/empty/%d",
			metaCardRedir.Status, metaCardRedir.Missing, metaCardRedir.CacheStandardVersion, library.WeiboCacheStandardVersion)
	}

	// 4. Primary media page (Pages) whose sinaimg.cn image 302-redirects off-allowlist MUST STILL
	//    be blocked and recorded truthfully as missing + partial!
	const midPrimaryRedir = "5000000000000504"
	primaryRedirPlan := WorkDownloadPlan{
		Site:         site.Weibo,
		ItemKey:      "weibo:dynamic:" + midPrimaryRedir,
		TargetID:     midPrimaryRedir,
		Kind:         "dynamic",
		CanonicalURL: "https://weibo.com/1000000001/O00000504",
		AuthorUID:    "1000000001",
		AuthorName:   "合成博主",
		Title:        "主图302越界必须拦截",
		Desc:         "主图302越界必须拦截",
		PubTs:        1765100004,
		Pages: []PlannedNotePage{{
			Index:     1,
			Kind:      "image",
			ImageURLs: []string{"https://wx1.sinaimg.cn/large/primary_redir.jpg"},
		}},
		Transport: strictTransport,
	}
	tkPrimary, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{
		TargetID: midPrimaryRedir,
		Plan:     &primaryRedirPlan,
	})
	if err != nil {
		t.Fatalf("EnqueueWeiboWork(primaryRedir): %v", err)
	}
	donePrimary := waitForTaskTerminal(t, mgr, tkPrimary.TaskID, 10*time.Second)
	if donePrimary.Status != "partial" {
		t.Fatalf("primary media blocked redirect task status = %q (%q), want partial", donePrimary.Status, donePrimary.ErrorMessage)
	}
	if thirdPartyHits.Load() != 0 {
		t.Fatalf("blocked third-party redirect target was contacted %d times!", thirdPartyHits.Load())
	}
	metaPrimary, ok, err := libStore.GetItem("weibo:dynamic:" + midPrimaryRedir)
	if err != nil || !ok {
		t.Fatalf("GetItem(primaryRedir): ok=%v err=%v", ok, err)
	}
	if metaPrimary.Status != "partial" || len(metaPrimary.Missing) != 1 {
		t.Fatalf("primaryRedir meta = status=%q missing=%+v, want partial with 1 missing record", metaPrimary.Status, metaPrimary.Missing)
	}
	sawBlockedAttempt := false
	for _, att := range donePrimary.Attempts {
		if att.ErrorKind == site.ErrKindBlocked && att.HTTPStatus == http.StatusFound && att.Host == "cdn.thirdparty.example" {
			sawBlockedAttempt = true
			break
		}
	}
	if !sawBlockedAttempt {
		t.Fatalf("primaryRedir attempts = %+v, want blocked 302 attempt against cdn.thirdparty.example", donePrimary.Attempts)
	}
}

func TestExpandWeiboImageCandidatesSkipsSignedAndNonRewritableHosts(t *testing.T) {
	t.Parallel()
	noExpandCases := []struct {
		name string
		raw  string
	}{
		{name: "signed_zzx_mw2000", raw: "https://zzx.sinaimg.cn/mw2000/001SynVPlus.jpg?KID=imgbed,tva&Expires=1900000000&ssig=SYNTH_SIG"},
		{name: "unsigned_zzx_mw2000", raw: "https://zzx.sinaimg.cn/mw2000/001SynVPlus.jpg"},
		{name: "trailing_dot_zzx_orj1080", raw: "https://zzx.sinaimg.cn./orj1080/001SynVPlus.jpg"},
		{name: "signed_wx1_mw2000", raw: "https://wx1.sinaimg.cn/mw2000/001SynSigned.jpg?KID=imgbed,tva&Expires=1900000000&ssig=SYNTH_SIG"},
		{name: "arbitrary_query_wx2", raw: "https://wx2.sinaimg.cn/orj1080/001SynQuery.jpg?v=1"},
		{name: "bare_query_wx2", raw: "https://wx2.sinaimg.cn/mw2000/001SynBare.jpg?"},
		{name: "percent_encoded_signed_marker", raw: "https://wx1.sinaimg.cn/mw2000/001SynEnc.jpg#ssig%3DSYNTH"},
		{name: "livephoto_us_sinaimg", raw: "https://livephoto.us.sinaimg.cn/mw2000/001SynLP.jpg"},
		{name: "avatar_tvax_sinaimg", raw: "https://tvax1.sinaimg.cn/orj960/001SynAva.jpg"},
	}
	for _, tc := range noExpandCases {
		t.Run(tc.name, func(t *testing.T) {
			got := expandWeiboImageCandidates([]string{tc.raw})
			if len(got) != 1 || got[0] != tc.raw {
				t.Fatalf("expandWeiboImageCandidates([%q]) = %v, want exact single input without path/host rewrites", tc.raw, got)
			}
		})
	}

	// Mixed slice: signed zzx stays untouched while unsigned wx2 still expands host & /large/.
	const signedZzx = "https://zzx.sinaimg.cn/mw2000/001SynMixZzx.jpg?KID=imgbed,tva&Expires=1900000000&ssig=SYNTH_SIG"
	const unsignedWx = "https://wx2.sinaimg.cn/mw2000/001SynMixPub.jpg"
	mixed := expandWeiboImageCandidates([]string{signedZzx, unsignedWx})
	sawWxLarge := false
	sawWxAltHost := false
	for _, cand := range mixed {
		if strings.Contains(cand, "001SynMixZzx.jpg") && cand != signedZzx {
			t.Fatalf("signed zzx URL was unexpectedly rewritten: %q (all=%v)", cand, mixed)
		}
		if cand == "https://wx2.sinaimg.cn/large/001SynMixPub.jpg" {
			sawWxLarge = true
		}
		if cand == "https://wx1.sinaimg.cn/mw2000/001SynMixPub.jpg" {
			sawWxAltHost = true
		}
	}
	if !sawWxLarge || !sawWxAltHost {
		t.Fatalf("unsigned wx2 expansion missing expected candidates: large=%v altHost=%v all=%v", sawWxLarge, sawWxAltHost, mixed)
	}
}

func TestWeiboSignedZzxImageDoesNotRewritePathToLargeOn403(t *testing.T) {
	t.Parallel()
	validJPG := buildSynthJPEG(t, 24, 18)

	var (
		mu         sync.Mutex
		seenReqs   []string
		fail403Hit int
	)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := strings.ToLower(r.Host) + r.URL.Path
		mu.Lock()
		seenReqs = append(seenReqs, key)
		if strings.EqualFold(key, "zzx.sinaimg.cn/mw2000/001SynVPlus403.jpg") {
			fail403Hit++
		}
		mu.Unlock()

		if strings.EqualFold(r.Host, "zzx.sinaimg.cn") && r.URL.Path == "/mw2000/001SynVPlusOk.jpg" && r.URL.Query().Get("ssig") == "SYNTH_OK" {
			w.Header().Set("Content-Type", "image/jpeg")
			http.ServeContent(w, r, "001SynVPlusOk.jpg", time.Time{}, bytes.NewReader(validJPG))
			return
		}
		w.WriteHeader(http.StatusForbidden)
	})

	mgr, libStore, _, _, _ := setupDouyinDownloadTestEnv(t, http.NotFoundHandler(), 2)
	mgr.SetMediaTransportWrap(func(_ http.RoundTripper) http.RoundTripper {
		return roundTripFunc(func(req *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			resp := rec.Result()
			resp.Request = req
			return resp, nil
		})
	})
	planner := newFakeWeiboSitePlanner()
	mgr.RegisterSitePlanner(planner)
	strictTransport := site.WeiboMediaTransport("TRACE-Test-UA", false)

	const mid = "5000000000000511"
	plan := WorkDownloadPlan{
		Site:         site.Weibo,
		ItemKey:      "weibo:dynamic:" + mid,
		TargetID:     mid,
		Kind:         "dynamic",
		CanonicalURL: "https://weibo.com/1000000001/O00000511",
		AuthorUID:    "1000000001",
		AuthorName:   "合成博主",
		Title:        "签名图片禁止路径改写测试",
		Desc:         "签名图片禁止路径改写测试",
		PubTs:        1765100511,
		Pages: []PlannedNotePage{
			{
				Index:     1,
				Kind:      "image",
				MediaID:   "001SynVPlusOk",
				ImageURLs: []string{"https://zzx.sinaimg.cn/mw2000/001SynVPlusOk.jpg?KID=imgbed,tva&Expires=1900000000&ssig=SYNTH_OK"},
			},
			{
				Index:     2,
				Kind:      "image",
				MediaID:   "001SynVPlus403",
				ImageURLs: []string{"https://zzx.sinaimg.cn/mw2000/001SynVPlus403.jpg?KID=imgbed,tva&Expires=1900000000&ssig=SYNTH_403"},
			},
		},
		Transport: strictTransport,
	}

	tk, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{
		TargetID: mid,
		Plan:     &plan,
	})
	if err != nil {
		t.Fatalf("EnqueueWeiboWork: %v", err)
	}
	done := waitForTaskTerminal(t, mgr, tk.TaskID, 10*time.Second)
	if done.Status != "partial" {
		t.Fatalf("task status = %q (%q), want partial (1 ok, 1 remote 403)", done.Status, done.ErrorMessage)
	}

	mu.Lock()
	defer mu.Unlock()
	for _, reqKey := range seenReqs {
		if strings.Contains(reqKey, "/large/") || strings.Contains(reqKey, "/oslarge/") {
			t.Fatalf("signed zzx.sinaimg.cn URL triggered forbidden rewritten path request %q (all=%v)", reqKey, seenReqs)
		}
		if strings.HasPrefix(reqKey, "wx") {
			t.Fatalf("signed zzx.sinaimg.cn URL triggered unexpected wx host swap %q (all=%v)", reqKey, seenReqs)
		}
	}
	if fail403Hit != 1 {
		t.Fatalf("expected exactly 1 request to 403 signed URL (no rewritten fallback), got %d (all=%v)", fail403Hit, seenReqs)
	}
	meta, ok, err := libStore.GetItem("weibo:dynamic:" + mid)
	if err != nil || !ok {
		t.Fatalf("GetItem: ok=%v err=%v", ok, err)
	}
	if len(meta.NotePages) != 2 || meta.NotePages[0].Image == "" || meta.NotePages[1].Image != "" {
		t.Fatalf("unexpected NotePages: %+v", meta.NotePages)
	}
}

func TestWeiboMultiPagePartialKeepsRunningDuringEditHistoryAndCleansFilesJSON(t *testing.T) {
	t.Parallel()
	validJPG := buildSynthJPEG(t, 24, 18)

	cases := []struct {
		name            string
		editImgStatus   int
		wantEditImgFile bool
	}{
		{name: "edit_history_image_succeeds", editImgStatus: http.StatusOK, wantEditImgFile: true},
		{name: "edit_history_image_404_skipped", editImgStatus: http.StatusNotFound, wantEditImgFile: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tmp := t.TempDir()
			dbPath := filepath.Join(tmp, "library.db")
			db, _, _, err := storage.OpenSQLite(dbPath)
			if err != nil {
				t.Fatalf("OpenSQLite: %v", err)
			}
			t.Cleanup(func() { _ = db.Close() })

			cacheDir := filepath.Join(tmp, "cache")
			libStore, err := library.Open(db, cacheDir)
			if err != nil {
				t.Fatalf("library.Open: %v", err)
			}

			srv := httptest.NewServer(http.NotFoundHandler())
			t.Cleanup(srv.Close)

			var (
				eventMu                sync.Mutex
				partialBeforeCommit    bool
				partialEvents          []Task
				editReqObservedRunning atomic.Bool
				editReqHit             atomic.Bool
				editReqStartedAt       atomic.Int64
			)

			const mid = "5000000000000521"
			itemKey := "weibo:dynamic:" + mid
			itemDir := filepath.Join(cacheDir, "weibo", "1000000001", "posts", mid)

			dlCfg := settings.Default(cacheDir).Download
			dlCfg.MaxConcurrentTasks = 2
			var mgr *Manager
			mgr, err = NewManager(db, libStore, newTestDownloadHTTPClient(srv.URL, 0), dlCfg, func(tk Task) {
				if tk.Status == "partial" {
					_, statErr := os.Stat(filepath.Join(itemDir, "item.json"))
					eventMu.Lock()
					if statErr != nil {
						partialBeforeCommit = true
					}
					partialEvents = append(partialEvents, tk)
					eventMu.Unlock()
				}
			})
			if err != nil {
				t.Fatalf("NewManager: %v", err)
			}
			mgr.SetBackoffScale(2 * time.Millisecond)

			mgr.SetMediaTransportWrap(func(_ http.RoundTripper) http.RoundTripper {
				return roundTripFunc(func(req *http.Request) (*http.Response, error) {
					rec := httptest.NewRecorder()
					switch req.URL.Path {
					case "/large/page_ok.jpg":
						rec.Header().Set("Content-Type", "image/jpeg")
						http.ServeContent(rec, req, "page_ok.jpg", time.Time{}, bytes.NewReader(validJPG))
					case "/large/page_dead.jpg":
						rec.WriteHeader(http.StatusNotFound)
					case "/large/edit_v01.jpg":
						editReqHit.Store(true)
						editReqStartedAt.Store(time.Now().UTC().Truncate(time.Second).Unix())
						tasks, _ := mgr.ListTasks()
						if len(tasks) == 1 && tasks[0].Status == "running" {
							editReqObservedRunning.Store(true)
						}
						if tc.editImgStatus == http.StatusOK {
							rec.Header().Set("Content-Type", "image/jpeg")
							http.ServeContent(rec, req, "edit_v01.jpg", time.Time{}, bytes.NewReader(validJPG))
						} else {
							rec.WriteHeader(tc.editImgStatus)
						}
					default:
						rec.WriteHeader(http.StatusNotFound)
					}
					resp := rec.Result()
					resp.Request = req
					return resp, nil
				})
			})

			planner := newFakeWeiboSitePlanner()
			mgr.RegisterSitePlanner(planner)
			if err := mgr.Start(context.Background()); err != nil {
				t.Fatalf("mgr.Start: %v", err)
			}
			t.Cleanup(mgr.Stop)

			strictTransport := site.WeiboMediaTransport("TRACE-Test-UA", false)
			plan := WorkDownloadPlan{
				Site:         site.Weibo,
				ItemKey:      itemKey,
				TargetID:     mid,
				Kind:         "dynamic",
				CanonicalURL: "https://weibo.com/1000000001/O00000521",
				AuthorUID:    "1000000001",
				AuthorName:   "合成博主",
				Title:        "多图部分缺失含编辑历史测试",
				Desc:         "多图部分缺失含编辑历史测试",
				PubTs:        1765100521,
				EditCount:    1,
				Pages: []PlannedNotePage{
					{Index: 1, Kind: "image", MediaID: "page_ok", ImageURLs: []string{"https://wx1.sinaimg.cn/large/page_ok.jpg"}},
					{Index: 2, Kind: "image", MediaID: "page_dead", ImageURLs: []string{"https://wx1.sinaimg.cn/large/page_dead.jpg"}},
				},
				EditHistory: []PlannedEditRevision{{
					Version: 1,
					EditTs:  1765100000,
					Text:    "编辑前旧版本",
					Images: []PlannedEditImage{{
						PicID:     "edit_v01",
						Kind:      "image",
						ImageURLs: []string{"https://wx1.sinaimg.cn/large/edit_v01.jpg"},
					}},
				}},
				Transport: strictTransport,
			}

			tk, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{
				TargetID: mid,
				Plan:     &plan,
			})
			if err != nil {
				t.Fatalf("EnqueueWeiboWork: %v", err)
			}
			done := waitForTaskTerminal(t, mgr, tk.TaskID, 10*time.Second)
			if done.Status != "partial" {
				t.Fatalf("terminal status = %q (%q), want partial", done.Status, done.ErrorMessage)
			}
			if !editReqHit.Load() {
				t.Fatal("expected edit-history image request to run")
			}
			if !editReqObservedRunning.Load() {
				t.Fatal("task row in SQLite was NOT 'running' while materializeWeiboEditHistory fetched edit image")
			}

			eventMu.Lock()
			gotPremature := partialBeforeCommit
			gotPartialCount := len(partialEvents)
			var lastPartialEvent Task
			if gotPartialCount > 0 {
				lastPartialEvent = partialEvents[gotPartialCount-1]
			}
			eventMu.Unlock()
			if gotPremature {
				t.Fatal("emitted partial task update BEFORE item.json was committed on disk")
			}
			if gotPartialCount == 0 {
				t.Fatal("expected final partial task update event after commit")
			}
			for _, f := range lastPartialEvent.Files {
				if strings.HasSuffix(f.Path, ".part") || f.Status == "waiting" || strings.TrimSpace(f.Role) == "" {
					t.Fatalf("final partial update event leaked ghost/temp entry: %+v", f)
				}
			}

			// Re-read persisted SQLite task row to confirm zero ghost .img.part / waiting entries.
			persisted, ok, err := mgr.GetTask(tk.TaskID)
			if err != nil || !ok {
				t.Fatalf("GetTask(%s): ok=%v err=%v", tk.TaskID, ok, err)
			}
			if persisted.Status != "partial" || strings.TrimSpace(persisted.ErrorMessage) == "" {
				t.Fatalf("persisted task = status=%q err=%q, want partial with missing summary", persisted.Status, persisted.ErrorMessage)
			}
			updatedAt, parseErr := time.Parse(time.RFC3339, persisted.UpdatedAt)
			if parseErr != nil {
				t.Fatalf("parse persisted.UpdatedAt %q: %v", persisted.UpdatedAt, parseErr)
			}
			editStarted := time.Unix(editReqStartedAt.Load(), 0).UTC()
			if updatedAt.Before(editStarted) {
				t.Fatalf("persisted UpdatedAt=%s precedes edit-history request %s", updatedAt.Format(time.RFC3339), editStarted.Format(time.RFC3339))
			}
			sawFinalEditFile := false
			for _, f := range persisted.Files {
				if strings.HasSuffix(f.Path, ".part") || f.Status == "waiting" || strings.TrimSpace(f.Role) == "" {
					t.Fatalf("persisted files_json leaked ghost/temp entry: %+v (all=%+v)", f, persisted.Files)
				}
				if f.Role == "edit_image" && f.Path == "images/edit_v01_01.jpg" && f.Status == "completed" {
					sawFinalEditFile = true
				}
			}
			if tc.wantEditImgFile && !sawFinalEditFile {
				t.Fatalf("expected finalized edit_image entry in persisted files_json, got %+v", persisted.Files)
			}

			meta, exists, err := libStore.GetItem(itemKey)
			if err != nil || !exists {
				t.Fatalf("GetItem(%s): exists=%v err=%v", itemKey, exists, err)
			}
			if meta.Status != "partial" || len(meta.Missing) != 1 || len(meta.EditHistory) != 1 {
				t.Fatalf("unexpected committed meta: status=%q missing=%+v editHistory=%+v", meta.Status, meta.Missing, meta.EditHistory)
			}
		})
	}
}

func TestExecuteWeiboPostTaskInMemoryStatusDuringEditHistoryAndCancel(t *testing.T) {
	t.Parallel()
	validJPG := buildSynthJPEG(t, 24, 18)

	// Directly invoke executeWeiboPostTask to verify in-memory t.Status itself remains
	// "running" throughout materializeWeiboEditHistory (independent of task_store guards)
	// and is NOT mutated to "partial" when edit-history materialization fails/cancels.
	runCase := func(t *testing.T, cancelInEdit bool) {
		t.Helper()
		mgr, libStore, _, _, _ := setupDouyinDownloadTestEnv(t, http.NotFoundHandler(), 1)
		const mid = "5000000000000522"
		itemKey := "weibo:dynamic:" + mid
		itemDir := filepath.Join(libStore.CacheDir(), "weibo", "1000000001", "posts", mid)
		if err := os.MkdirAll(itemDir, 0o700); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		task := &Task{
			TaskID:     "direct-s5-" + mid,
			Site:       string(site.Weibo),
			Kind:       "dynamic",
			ItemKey:    itemKey,
			TargetID:   mid,
			AuthorUID:  "1000000001",
			AuthorName: "合成博主",
			ItemDir:    itemDir,
			Status:     "running",
		}

		var observedStatusInEdit string
		var seenPaths []string
		mgr.SetMediaTransportWrap(func(_ http.RoundTripper) http.RoundTripper {
			return roundTripFunc(func(req *http.Request) (*http.Response, error) {
				seenPaths = append(seenPaths, req.URL.Path)
				rec := httptest.NewRecorder()
				switch req.URL.Path {
				case "/large/page_ok.jpg":
					rec.Header().Set("Content-Type", "image/jpeg")
					http.ServeContent(rec, req, "page_ok.jpg", time.Time{}, bytes.NewReader(validJPG))
				case "/large/page_dead.jpg":
					rec.WriteHeader(http.StatusNotFound)
				case "/large/edit_v01.jpg":
					observedStatusInEdit = task.Status
					if cancelInEdit {
						cancel()
						return nil, context.Canceled
					}
					rec.Header().Set("Content-Type", "image/jpeg")
					http.ServeContent(rec, req, "edit_v01.jpg", time.Time{}, bytes.NewReader(validJPG))
				default:
					rec.WriteHeader(http.StatusNotFound)
				}
				resp := rec.Result()
				resp.Request = req
				return resp, nil
			})
		})

		plan := WorkDownloadPlan{
			Site:         site.Weibo,
			ItemKey:      itemKey,
			TargetID:     mid,
			Kind:         "dynamic",
			CanonicalURL: "https://weibo.com/1000000001/O00000522",
			AuthorUID:    "1000000001",
			AuthorName:   "合成博主",
			Title:        "直接执行器状态时序测试",
			Desc:         "直接执行器状态时序测试",
			PubTs:        1765100522,
			EditCount:    1,
			Pages: []PlannedNotePage{
				{Index: 1, Kind: "image", MediaID: "page_ok", ImageURLs: []string{"https://wx1.sinaimg.cn/large/page_ok.jpg"}},
				{Index: 2, Kind: "image", MediaID: "page_dead", ImageURLs: []string{"https://wx1.sinaimg.cn/large/page_dead.jpg"}},
			},
			EditHistory: []PlannedEditRevision{{
				Version: 1,
				EditTs:  1765100000,
				Text:    "编辑前旧版本",
				Images: []PlannedEditImage{{
					PicID:     "edit_v01",
					Kind:      "image",
					ImageURLs: []string{"https://wx1.sinaimg.cn/large/edit_v01.jpg"},
				}},
			}},
			Transport: site.WeiboMediaTransport("TRACE-Test-UA", false),
		}

		err := mgr.executeWeiboPostTask(ctx, task, plan, nil, "dynamic", mid, library.ItemMetadata{}, false, itemDir, false, nil)
		if observedStatusInEdit != "running" {
			t.Fatalf("in-memory task.Status during materializeWeiboEditHistory = %q (err=%v, seenPaths=%v, attempts=%+v), want \"running\"", observedStatusInEdit, err, seenPaths, task.Attempts)
		}
		if cancelInEdit {
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("expected context.Canceled, got %v", err)
			}
			if task.Status != "running" {
				t.Fatalf("task.Status mutated to %q on canceled edit history, want \"running\"", task.Status)
			}
			return
		}
		if err != nil {
			t.Fatalf("executeWeiboPostTask unexpected error: %v", err)
		}
		if task.Status != "partial" || strings.TrimSpace(task.ErrorMessage) == "" {
			t.Fatalf("post-commit task = (status=%q, err=%q), want partial with missing summary", task.Status, task.ErrorMessage)
		}
	}

	t.Run("running_during_edit_then_partial_after_commit", func(t *testing.T) {
		t.Parallel()
		runCase(t, false)
	})
	t.Run("cancel_during_edit_does_not_mutate_status_to_partial", func(t *testing.T) {
		t.Parallel()
		runCase(t, true)
	})
}

func TestExpandWeiboImageCandidatesAllowlistAndNonPhotoHosts(t *testing.T) {
	t.Parallel()

	// Non-Weibo-photo sinaimg.cn hosts (Sina Blog s1..s16, portal n/k/p/r*, zzx,
	// avatar tva*/tvax*/eva*, *.us, h5, apex, out-of-range/nested hosts) and non-443
	// ports must NEVER be rewritten to /large/ or swapped to wx1..wx4.
	nonExpandURLs := []string{
		"https://s6.sinaimg.cn/bmiddle/001SynBlog01",
		"https://s6.sinaimg.cn/small/001SynBlog02.jpg",
		"https://s1.sinaimg.cn/mw690/001SynBlog03.jpg",
		"https://s16.sinaimg.cn/orj960/001SynBlog04.jpg",
		"https://n.sinaimg.cn/mw690/001SynNews01.jpg",
		"https://k.sinaimg.cn/bmiddle/001SynPortal01.jpg",
		"https://p.sinaimg.cn/mw2000/001SynPortal02.jpg",
		"https://r.sinaimg.cn/orj1080/001SynPortal03.jpg",
		"https://r3.sinaimg.cn/mw690/001SynPortal04.jpg",
		"https://zzx.sinaimg.cn/mw2000/001SynZzx01.jpg",
		"https://tva1.sinaimg.cn/mw690/001SynTva01.jpg",
		"https://tvax2.sinaimg.cn/bmiddle/001SynTvax01.jpg",
		"https://eva1.sinaimg.cn/orj960/001SynEva01.jpg",
		"https://livephoto.us.sinaimg.cn/mw2000/001SynLP01.jpg",
		"https://h5.sinaimg.cn/bmiddle/001SynH501.jpg",
		"https://sinaimg.cn/bmiddle/001SynApex01.jpg",
		"https://wx0.sinaimg.cn/mw2000/001SynOut01.jpg",
		"https://wx5.sinaimg.cn/mw2000/001SynOut02.jpg",
		"https://sub.wx1.sinaimg.cn/mw2000/001SynSub01.jpg",
		"https://wx1.sinaimg.cn:8443/mw2000/001SynPort01.jpg",
	}
	for _, raw := range nonExpandURLs {
		t.Run("no_expand_"+raw, func(t *testing.T) {
			got := expandWeiboImageCandidates([]string{raw})
			if len(got) != 1 || got[0] != raw {
				t.Fatalf("expandWeiboImageCandidates([%q]) = %v, want exact single input untouched", raw, got)
			}
		})
	}

	// All 16 explicit Weibo photo hosts (wx/ww/ws/wt[1-4].sinaimg.cn) still expand
	// same-family 1..4 mirrors and /large/ upgrade when unsigned, and skip when signed.
	for _, fam := range []string{"wx", "ww", "ws", "wt"} {
		for d := 1; d <= 4; d++ {
			host := fam + string(rune('0'+d)) + ".sinaimg.cn"
			t.Run("expand_"+host, func(t *testing.T) {
				raw := "https://" + host + "/mw2000/001SynAllow.jpg"
				got := expandWeiboImageCandidates([]string{raw})
				wantLarge := "https://" + host + "/large/001SynAllow.jpg"
				sawLarge := false
				altHostCount := 0
				for _, cand := range got {
					if cand == raw {
						continue
					}
					if cand == wantLarge {
						sawLarge = true
						continue
					}
					if strings.HasPrefix(cand, "https://"+fam) && strings.HasSuffix(cand, ".sinaimg.cn/mw2000/001SynAllow.jpg") {
						altHostCount++
						continue
					}
					t.Fatalf("unexpected expanded candidate %q for %q (all=%v)", cand, raw, got)
				}
				if !sawLarge || altHostCount != 3 {
					t.Fatalf("expandWeiboImageCandidates([%q]) sawLarge=%v altHostCount=%d (all=%v)", raw, sawLarge, altHostCount, got)
				}

				signed := raw + "?KID=imgbed,tva&Expires=1900000000&ssig=SYNTH_SIG"
				gotSigned := expandWeiboImageCandidates([]string{signed})
				if len(gotSigned) != 1 || gotSigned[0] != signed {
					t.Fatalf("expandWeiboImageCandidates(signed %q) = %v, want untouched", signed, gotSigned)
				}
			})
		}
	}
}

func TestWeiboLegacySinaBlogCardCoverDownloadsUnrewrittenAndReportsRealSchemaChanged(t *testing.T) {
	t.Parallel()
	validJPG := buildSynthJPEG(t, 24, 18)

	var (
		mu       sync.Mutex
		seenReqs []string
	)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := strings.ToLower(r.Host) + r.URL.Path
		mu.Lock()
		seenReqs = append(seenReqs, key)
		mu.Unlock()

		// Simulate Sina Blog CDN (s6.sinaimg.cn):
		// - /bmiddle/synthblog_ok returns valid JPEG.
		// - /large/* or /bmiddle/synthblog_broken returns HTTP 206 text/plain (schema_changed).
		if strings.EqualFold(r.Host, "s6.sinaimg.cn") && r.URL.Path == "/bmiddle/synthblog_ok" {
			w.Header().Set("Content-Type", "image/jpeg")
			http.ServeContent(w, r, "synthblog_ok.jpg", time.Time{}, bytes.NewReader(validJPG))
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Content-Range", "bytes 0-11/12")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte("invalid path"))
	})

	mgr, libStore, _, _, _ := setupDouyinDownloadTestEnv(t, http.NotFoundHandler(), 2)
	mgr.SetMediaTransportWrap(func(_ http.RoundTripper) http.RoundTripper {
		return roundTripFunc(func(req *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			resp := rec.Result()
			resp.Request = req
			return resp, nil
		})
	})
	planner := newFakeWeiboSitePlanner()
	mgr.RegisterSitePlanner(planner)
	strictTransport := site.WeiboMediaTransport("TRACE-Test-UA", false)

	// 1. Intact legacy Sina Blog article card cover on s6.sinaimg.cn/bmiddle/* downloads
	//    unrewritten and completes with 0 /large/ or wx* requests.
	const midOK = "5000000000000531"
	okPlan := WorkDownloadPlan{
		Site:         site.Weibo,
		ItemKey:      "weibo:dynamic:" + midOK,
		TargetID:     midOK,
		Kind:         "dynamic",
		CanonicalURL: "https://weibo.com/1000000001/O00000531",
		AuthorUID:    "1000000001",
		AuthorName:   "合成博主",
		Title:        "新浪博客文章卡片正常封面",
		Desc:         "新浪博客文章卡片正常封面",
		PubTs:        1765100531,
		Card: &site.RichCardSummary{
			Kind:  "article",
			Label: "头条文章",
			Title: "合成历史博文",
			URL:   "https://blog.sina.com.cn/s/blog_synth001.html",
		},
		CoverURLs: []string{"https://s6.sinaimg.cn/bmiddle/synthblog_ok"},
		Transport: strictTransport,
	}
	tkOK, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{
		TargetID: midOK,
		Plan:     &okPlan,
	})
	if err != nil {
		t.Fatalf("EnqueueWeiboWork(s6 ok): %v", err)
	}
	doneOK := waitForTaskTerminal(t, mgr, tkOK.TaskID, 10*time.Second)
	if doneOK.Status != "completed" || doneOK.ErrorMessage != "" || doneOK.CoverURL != "https://s6.sinaimg.cn/bmiddle/synthblog_ok" {
		t.Fatalf("s6 ok task = (status=%q err=%q cover=%q), want completed with unrewritten s6 cover URL", doneOK.Status, doneOK.ErrorMessage, doneOK.CoverURL)
	}
	metaOK, ok, err := libStore.GetItem("weibo:dynamic:" + midOK)
	if err != nil || !ok {
		t.Fatalf("GetItem(s6 ok): ok=%v err=%v", ok, err)
	}
	if metaOK.Status != "complete" || len(metaOK.Missing) != 0 {
		t.Fatalf("s6 ok meta = (status=%q missing=%+v), want complete with no missing", metaOK.Status, metaOK.Missing)
	}
	foundCover := false
	for _, mf := range metaOK.Media {
		if mf.Role == "cover" && mf.Path == "cover.jpg" && mf.Width == 24 && mf.Height == 18 {
			foundCover = true
			break
		}
	}
	if !foundCover {
		t.Fatalf("expected saved cover.jpg media record (24x18), got %+v", metaOK.Media)
	}

	// 2. Genuine non-media HTTP 206 text/plain on an unrewritten card cover MUST STILL
	//    report schema_changed truthfully (never silently dropped, and never rewritten to /large/).
	const midBroken = "5000000000000532"
	brokenPlan := WorkDownloadPlan{
		Site:         site.Weibo,
		ItemKey:      "weibo:dynamic:" + midBroken,
		TargetID:     midBroken,
		Kind:         "dynamic",
		CanonicalURL: "https://weibo.com/1000000001/O00000532",
		AuthorUID:    "1000000001",
		AuthorName:   "合成博主",
		Title:        "新浪博客异常非媒体封面如实报错",
		Desc:         "新浪博客异常非媒体封面如实报错",
		PubTs:        1765100532,
		Card: &site.RichCardSummary{
			Kind:  "article",
			Label: "头条文章",
			Title: "合成损坏博文",
			URL:   "https://blog.sina.com.cn/s/blog_synth002.html",
		},
		CoverURLs: []string{"https://s6.sinaimg.cn/bmiddle/synthblog_broken"},
		Transport: strictTransport,
	}
	tkBroken, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{
		TargetID: midBroken,
		Plan:     &brokenPlan,
	})
	if err != nil {
		t.Fatalf("EnqueueWeiboWork(s6 broken): %v", err)
	}
	doneBroken := waitForTaskTerminal(t, mgr, tkBroken.TaskID, 10*time.Second)
	if doneBroken.Status != "partial" || !strings.Contains(doneBroken.ErrorMessage, "schema_changed") {
		t.Fatalf("s6 broken task = (status=%q err=%q), want partial with schema_changed", doneBroken.Status, doneBroken.ErrorMessage)
	}
	metaBroken, ok, err := libStore.GetItem("weibo:dynamic:" + midBroken)
	if err != nil || !ok {
		t.Fatalf("GetItem(s6 broken): ok=%v err=%v", ok, err)
	}
	if metaBroken.Status != "partial" || len(metaBroken.Missing) != 1 || metaBroken.Missing[0].Item != "cover" || !strings.Contains(metaBroken.Missing[0].Reason, "schema_changed") {
		t.Fatalf("s6 broken meta = (status=%q missing=%+v), want partial with cover schema_changed", metaBroken.Status, metaBroken.Missing)
	}

	mu.Lock()
	defer mu.Unlock()
	var sawOKReq, sawBrokenReq bool
	for _, reqKey := range seenReqs {
		if reqKey == "s6.sinaimg.cn/bmiddle/synthblog_ok" {
			sawOKReq = true
		}
		if reqKey == "s6.sinaimg.cn/bmiddle/synthblog_broken" {
			sawBrokenReq = true
		}
		if strings.Contains(reqKey, "/large/") || strings.Contains(reqKey, "/oslarge/") {
			t.Fatalf("s6.sinaimg.cn cover triggered forbidden rewritten path request %q (all=%v)", reqKey, seenReqs)
		}
		if strings.HasPrefix(reqKey, "wx") || strings.HasPrefix(reqKey, "ww") || strings.HasPrefix(reqKey, "ws") || strings.HasPrefix(reqKey, "wt") {
			t.Fatalf("s6.sinaimg.cn cover triggered forbidden Weibo photo host swap %q (all=%v)", reqKey, seenReqs)
		}
	}
	if !sawOKReq || !sawBrokenReq {
		t.Fatalf("expected unrewritten requests for both ok (%v) and broken (%v) s6 covers, got %v", sawOKReq, sawBrokenReq, seenReqs)
	}
}

func TestWeiboEditHistoryDeduplicatesFailedMainAndRevisionImagesAndSkipsCDNFallback(t *testing.T) {
	t.Parallel()
	validJPG := buildSynthJPEG(t, 48, 36)
	placeholderGIF := syntheticWeiboPlaceholderGIF480x360(t)

	var (
		mu             sync.Mutex
		directHits     = make(map[string]int)
		fallbackHitsBy = make(map[string]int)
	)
	recordDirect := func(key string) {
		mu.Lock()
		directHits[key]++
		mu.Unlock()
	}
	recordFallback := func(key string) {
		mu.Lock()
		fallbackHitsBy[key]++
		mu.Unlock()
	}

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := strings.ToLower(r.Host)
		if host == "" {
			host = strings.ToLower(r.URL.Host)
		}
		if strings.HasSuffix(host, ".fallback-cdn.example") {
			rawOrigin := strings.TrimPrefix(r.URL.Path, "/web/0id_/")
			if q := r.URL.Query().Get("url"); q != "" {
				rawOrigin = q
			}
			recordFallback(rawOrigin)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		switch r.URL.Path {
		case "/large/picMainOk.jpg":
			recordDirect("picMainOk")
			w.Header().Set("Content-Type", "image/jpeg")
			w.Header().Set("Content-Length", strconv.Itoa(len(validJPG)))
			_, _ = w.Write(validJPG)
		case "/large/picMainDead.jpg":
			recordDirect("picMainDead")
			w.Header().Set("Content-Type", "image/gif")
			w.Header().Set("Content-Length", strconv.Itoa(len(placeholderGIF)))
			_, _ = w.Write(placeholderGIF)
		case "/large/picLiveDead.jpg":
			recordDirect("picLiveDead")
			w.WriteHeader(http.StatusNotFound)
		case "/large/picHistDead.jpg":
			recordDirect("picHistDead")
			w.Header().Set("Content-Type", "image/gif")
			w.Header().Set("Content-Length", strconv.Itoa(len(placeholderGIF)))
			_, _ = w.Write(placeholderGIF)
		case "/large/picHistNoID.jpg":
			recordDirect("picHistNoID")
			w.WriteHeader(http.StatusNotFound)
		case "/large/picHistOk.jpg":
			recordDirect("picHistOk")
			w.Header().Set("Content-Type", "image/jpeg")
			w.Header().Set("Content-Length", strconv.Itoa(len(validJPG)))
			_, _ = w.Write(validJPG)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	mgr, libStore, _, _, _ := setupDouyinDownloadTestEnv(t, http.NotFoundHandler(), 2)
	mgr.SetMediaTransportWrap(func(_ http.RoundTripper) http.RoundTripper {
		return roundTripFunc(func(req *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			resp := rec.Result()
			resp.Request = req
			return resp, nil
		})
	})
	mgr.SetImageCDNFallbackProviders([]site.PublicImageCDNProvider{
		{
			Name:           "wayback-test",
			AllowedDomains: []string{"fallback-cdn.example"},
			MaxRedirects:   1,
			BuildURL: func(_ *url.URL, clean string) (string, bool) {
				return "https://wayback.fallback-cdn.example/web/0id_/" + clean, true
			},
		},
	})

	const mid = "5000000000000599"
	plan := WorkDownloadPlan{
		Site:         site.Weibo,
		ItemKey:      "weibo:dynamic:" + mid,
		TargetID:     mid,
		Kind:         "dynamic",
		CanonicalURL: "https://weibo.com/1000000001/O00000599",
		AuthorUID:    "1000000001",
		AuthorName:   "合成博主",
		Title:        "编辑历史去重失败图且跳过第三方回退",
		Desc:         "编辑历史去重失败图且跳过第三方回退",
		PubTs:        1765100599,
		EditCount:    2,
		Pages: []PlannedNotePage{
			{Index: 1, Kind: "image", MediaID: "picMainOk", Width: 48, Height: 36, ImageURLs: []string{"https://wx1.sinaimg.cn/large/picMainOk.jpg"}},
			{Index: 2, Kind: "image", MediaID: "picMainDead", Width: 1080, Height: 1440, ImageURLs: []string{"https://wx1.sinaimg.cn/large/picMainDead.jpg"}},
			{Index: 3, Kind: "live_photo", MediaID: "picLiveDead", Width: 1080, Height: 1440, ImageURLs: []string{"https://wx1.sinaimg.cn/large/picLiveDead.jpg"}},
		},
		EditHistory: []PlannedEditRevision{
			{
				Version: 3,
				EditTs:  1765100599,
				Text:    "当前版本 v3",
				Images: []PlannedEditImage{
					{PicID: "picMainOk", Kind: "image", Width: 48, Height: 36, ImageURLs: []string{"https://wx1.sinaimg.cn/large/picMainOk.jpg"}},
					// Already failed in main post -> MUST make 0 requests in v3!
					{PicID: "picMainDead", Kind: "image", Width: 1080, Height: 1440, ImageURLs: []string{"https://wx1.sinaimg.cn/large/picMainDead.jpg"}},
					{PicID: "picLiveDead", Kind: "image", Width: 1080, Height: 1440, ImageURLs: []string{"https://wx1.sinaimg.cn/large/picLiveDead.jpg"}},
				},
			},
			{
				Version: 2,
				EditTs:  1765100300,
				Text:    "历史版本 v2",
				Images: []PlannedEditImage{
					// Already failed in main post -> 0 requests in v2!
					{PicID: "picMainDead", Kind: "image", Width: 1080, Height: 1440, ImageURLs: []string{"https://wx2.sinaimg.cn/large/picMainDead.jpg"}},
					// Unique deleted historical image -> attempted ONCE on origin in v2, 0 CDN fallback hits!
					{PicID: "picHistDead", Kind: "image", Width: 1080, Height: 1440, ImageURLs: []string{"https://wx1.sinaimg.cn/large/picHistDead.jpg"}},
					// Failed historical image with empty PicID -> attempted ONCE in v2, 0 CDN fallback hits!
					{PicID: "", Kind: "image", Width: 1080, Height: 1440, ImageURLs: []string{"https://wx1.sinaimg.cn/large/picHistNoID.jpg"}},
					// Valid historical image -> downloaded once and reused in v1!
					{PicID: "picHistOk", Kind: "image", Width: 48, Height: 36, ImageURLs: []string{"https://wx1.sinaimg.cn/large/picHistOk.jpg"}},
				},
			},
			{
				Version: 1,
				EditTs:  1765100000,
				Text:    "初始版本 v1",
				Images: []PlannedEditImage{
					// Already failed in main post -> 0 requests in v1!
					{PicID: "picMainDead", Kind: "image", Width: 1080, Height: 1440, ImageURLs: []string{"https://wx3.sinaimg.cn/large/picMainDead.jpg"}},
					// Already failed in v2 -> 0 duplicate requests in v1!
					{PicID: "picHistDead", Kind: "image", Width: 1080, Height: 1440, ImageURLs: []string{"https://wx2.sinaimg.cn/large/picHistDead.jpg"}},
					// Same canonical path as failed v2 empty-PicID image on different mirror host -> 0 duplicate requests in v1!
					{PicID: "", Kind: "image", Width: 1080, Height: 1440, ImageURLs: []string{"https://wx3.sinaimg.cn/large/picHistNoID.jpg"}},
					// Already downloaded in v2 -> reused with 0 duplicate requests!
					{PicID: "picHistOk", Kind: "image", Width: 48, Height: 36, ImageURLs: []string{"https://wx1.sinaimg.cn/large/picHistOk.jpg"}},
				},
			},
		},
		Transport: site.WeiboMediaTransport("TRACE-Test-UA", false),
	}

	tk, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{
		TargetID: mid,
		Plan:     &plan,
	})
	if err != nil {
		t.Fatalf("EnqueueWeiboWork: %v", err)
	}
	done := waitForTaskTerminal(t, mgr, tk.TaskID, 10*time.Second)
	if done.Status != "partial" {
		t.Fatalf("status = %q (%q), want partial", done.Status, done.ErrorMessage)
	}

	mu.Lock()
	gotDirect := make(map[string]int, len(directHits))
	for k, v := range directHits {
		gotDirect[k] = v
	}
	gotFB := make(map[string]int, len(fallbackHitsBy))
	for k, v := range fallbackHitsBy {
		gotFB[k] = v
	}
	mu.Unlock()

	// Main post valid image & historical valid image downloaded exactly once each.
	if gotDirect["picMainOk"] != 1 {
		t.Fatalf("picMainOk direct hits = %d, want 1", gotDirect["picMainOk"])
	}
	if gotDirect["picHistOk"] != 1 {
		t.Fatalf("picHistOk direct hits = %d, want 1", gotDirect["picHistOk"])
	}
	// Main post failed images tried ONLY during main post (4 direct mirror hosts wx1..wx4),
	// NEVER retried across v3/v2/v1 in materializeWeiboEditHistory!
	if gotDirect["picMainDead"] != 4 {
		t.Fatalf("picMainDead direct hits = %d, want 4 (main post wx1..wx4 only, 0 editHistory retries)", gotDirect["picMainDead"])
	}
	if gotDirect["picLiveDead"] != 4 {
		t.Fatalf("picLiveDead direct hits = %d, want 4 (main post wx1..wx4 only, 0 editHistory retries)", gotDirect["picLiveDead"])
	}
	// Historical failed images tried ONCE on direct origin in v2 (4 mirrors wx1..wx4), NEVER retried in v1!
	if gotDirect["picHistDead"] != 4 {
		t.Fatalf("picHistDead direct hits = %d, want 4 (v2 once only, 0 v1 retries)", gotDirect["picHistDead"])
	}
	if gotDirect["picHistNoID"] != 4 {
		t.Fatalf("picHistNoID direct hits = %d, want 4 (v2 once only, 0 v1 mirror retries)", gotDirect["picHistNoID"])
	}

	// Main post failed images get exactly 1 canonical CDN fallback query each (no wx2..wx4 multiplication).
	if gotFB["https://wx1.sinaimg.cn/large/picMainDead.jpg"] != 1 {
		t.Fatalf("picMainDead fallback hits = %d (all=%v), want 1", gotFB["https://wx1.sinaimg.cn/large/picMainDead.jpg"], gotFB)
	}
	if gotFB["https://wx1.sinaimg.cn/large/picLiveDead.jpg"] != 1 {
		t.Fatalf("picLiveDead fallback hits = %d (all=%v), want 1", gotFB["https://wx1.sinaimg.cn/large/picLiveDead.jpg"], gotFB)
	}
	// Best-effort edit_image slots MUST make 0 third-party public CDN fallback requests!
	for originURL, cnt := range gotFB {
		if strings.Contains(originURL, "picHistDead") || strings.Contains(originURL, "picHistNoID") {
			t.Fatalf("best-effort edit_image unexpectedly triggered public CDN fallback (%s -> %d hits)", originURL, cnt)
		}
	}
	if len(gotFB) != 2 {
		t.Fatalf("unexpected fallback origin set: %v, want only picMainDead and picLiveDead", gotFB)
	}

	meta, ok, err := libStore.GetItem("weibo:dynamic:" + mid)
	if err != nil || !ok {
		t.Fatalf("GetItem: ok=%v err=%v", ok, err)
	}
	if meta.Status != "partial" || len(meta.EditHistory) != 3 {
		t.Fatalf("unexpected meta: status=%q editHistory=%+v", meta.Status, meta.EditHistory)
	}
	if len(meta.EditHistory[0].MediaPaths) != 1 || meta.EditHistory[0].MediaPaths[0] != "images/01.jpg" {
		t.Fatalf("v3 MediaPaths = %+v, want [images/01.jpg]", meta.EditHistory[0].MediaPaths)
	}
	if len(meta.EditHistory[1].MediaPaths) != 1 || meta.EditHistory[1].MediaPaths[0] != "images/edit_v02_04.jpg" {
		t.Fatalf("v2 MediaPaths = %+v, want [images/edit_v02_04.jpg]", meta.EditHistory[1].MediaPaths)
	}
	if len(meta.EditHistory[2].MediaPaths) != 1 || meta.EditHistory[2].MediaPaths[0] != "images/edit_v02_04.jpg" {
		t.Fatalf("v1 MediaPaths = %+v, want reused [images/edit_v02_04.jpg]", meta.EditHistory[2].MediaPaths)
	}
}

func TestWeiboHLSOnlyLiveReplayDegradesCleanlyToPartial(t *testing.T) {
	t.Parallel()
	validJPG := buildSynthJPEG(t, 32, 24)
	validMP4 := buildProgressiveWithoutElst(t, true, false, 0)
	hlsBody := []byte("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:10\n#EXTINF:10.0,\nseg001.ts\n#EXT-X-ENDLIST\n")

	var (
		mu             sync.Mutex
		videoHits      int
		opaqueMimeHits int
		opaqueBodyHits int
		opaqueFLVHits  int
	)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/large/hls_cover.jpg", "/large/hls_edit_v1.jpg", "/large/mix_img_01.jpg", "/large/mix_vid_cover.jpg":
			w.Header().Set("Content-Type", "image/jpeg")
			http.ServeContent(w, r, filepath.Base(r.URL.Path), time.Time{}, bytes.NewReader(validJPG))
		case "/synth/valid_v1.mp4":
			w.Header().Set("Content-Type", "video/mp4")
			http.ServeContent(w, r, "valid_v1.mp4", time.Time{}, bytes.NewReader(validMP4))
		case "/synth/replay_hd.m3u8", "/synth/replay_sd.flv":
			mu.Lock()
			videoHits++
			mu.Unlock()
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			w.Header().Set("Content-Length", strconv.Itoa(len(hlsBody)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(hlsBody)
		case "/synth/opaque_hls_mime":
			mu.Lock()
			opaqueMimeHits++
			mu.Unlock()
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl; charset=utf-8")
			w.Header().Set("Content-Length", strconv.Itoa(len(hlsBody)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(hlsBody)
		case "/synth/opaque_hls_body":
			mu.Lock()
			opaqueBodyHits++
			mu.Unlock()
			// Pathless endpoint returning octet-stream with #EXTM3U playlist payload (matching live replay symptom).
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Length", strconv.Itoa(len(hlsBody)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(hlsBody)
		case "/synth/opaque_flv_mime":
			mu.Lock()
			opaqueFLVHits++
			mu.Unlock()
			flvStub := []byte("FLV\x01\x05\x00\x00\x00\x09\x00\x00\x00\x00")
			w.Header().Set("Content-Type", "video/x-flv")
			w.Header().Set("Content-Length", strconv.Itoa(len(flvStub)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(flvStub)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	mgr, libStore, _, _, _ := setupDouyinDownloadTestEnv(t, http.NotFoundHandler(), 2)
	mgr.SetMediaTransportWrap(func(_ http.RoundTripper) http.RoundTripper {
		return roundTripFunc(func(req *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			resp := rec.Result()
			resp.Request = req
			return resp, nil
		})
	})
	planner := newFakeWeiboSitePlanner()
	mgr.RegisterSitePlanner(planner)
	strictTransport := site.WeiboMediaTransport("TRACE-Test-UA", false)

	// 1. Single-video HLS-only plan (converted via WorkDownloadPlanFromSite with Kind="hls_only")
	//    saves cover + metadata + editHistory, commits partial with WeiboHLSOnlyMissingReason,
	//    issues 0 video CDN requests, and never emits schema_changed.
	const midHLS = "5000000000000911"
	sitePlanHLS := site.DownloadPlan{
		Site:         site.Weibo,
		ItemKey:      "weibo:dynamic:" + midHLS,
		TargetID:     midHLS,
		Kind:         "hls_only",
		CanonicalURL: "https://weibo.com/1000000001/O00000911",
		AuthorUID:    "1000000001",
		AuthorName:   "合成主播",
		Title:        "仅分段流直播回放",
		Desc:         "仅分段流直播回放正文",
		PubTs:        1765200911,
		DurationSec:  6240,
		CoverURLs:    []string{"https://wx1.sinaimg.cn/large/hls_cover.jpg"},
		Media:        strictTransport,
	}
	planHLS := WorkDownloadPlanFromSite(sitePlanHLS)
	if !planHLS.HLSOnly {
		t.Fatalf("WorkDownloadPlanFromSite(weibo hls_only) must set HLSOnly=true")
	}
	planHLS.MediaID = "1022_2321325000000000000911"
	planHLS.AssetIDs = []string{planHLS.MediaID}
	planHLS.EditHistory = []PlannedEditRevision{
		{
			Version: 1,
			EditTs:  1765200900,
			Text:    "回放首发版本",
			Images: []PlannedEditImage{
				{PicID: "hls_edit_v1", Kind: "image", Width: 32, Height: 24, ImageURLs: []string{"https://wx1.sinaimg.cn/large/hls_edit_v1.jpg"}},
			},
		},
	}

	tkHLS, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{
		TargetID: midHLS,
		Plan:     &planHLS,
	})
	if err != nil {
		t.Fatalf("EnqueueWeiboWork(hls_only): %v", err)
	}
	doneHLS := waitForTaskTerminal(t, mgr, tkHLS.TaskID, 10*time.Second)
	if doneHLS.Status != "partial" || strings.Contains(doneHLS.ErrorMessage, "schema_changed") || !strings.Contains(doneHLS.ErrorMessage, WeiboHLSOnlyMissingReason) {
		t.Fatalf("hls_only task = (status=%q err=%q), want partial with %q and no schema_changed", doneHLS.Status, doneHLS.ErrorMessage, WeiboHLSOnlyMissingReason)
	}
	metaHLS, ok, err := libStore.GetItem("weibo:dynamic:" + midHLS)
	if err != nil || !ok {
		t.Fatalf("GetItem(hls_only): ok=%v err=%v", ok, err)
	}
	if metaHLS.Status != "partial" || len(metaHLS.Missing) != 1 || metaHLS.Missing[0].Item != "video.mp4" || metaHLS.Missing[0].Reason != WeiboHLSOnlyMissingReason {
		t.Fatalf("hls_only meta = (status=%q missing=%+v), want partial with video.mp4 HLS missing", metaHLS.Status, metaHLS.Missing)
	}
	if !mediaIsValid(metaHLS, "cover.jpg") {
		t.Fatalf("hls_only meta missing valid cover.jpg: %+v", metaHLS.Media)
	}
	if len(metaHLS.EditHistory) != 1 || metaHLS.EditHistory[0].Text != "回放首发版本" || len(metaHLS.EditHistory[0].MediaPaths) != 1 {
		t.Fatalf("hls_only meta EditHistory not preserved: %+v", metaHLS.EditHistory)
	}
	// Follow-up EvaluateWorkPlan (manifest scan mode) against unchanged HLS-only plan must return NoOp (no re-enqueue loop),
	// whereas a later progressive MP4 plan must trigger SafeUpgrade.
	repNoOp := EvaluateWorkPlan(metaHLS, planHLS, WorkEvalOptions{ItemKey: metaHLS.ItemKey, RawID: midHLS, TrustManifestMedia: true})
	if repNoOp.Verdict != WorkVerdictNoOp {
		t.Fatalf("EvaluateWorkPlan(same HLS-only) verdict = %q, want noop", repNoOp.Verdict)
	}
	upgradedPlan := planHLS
	upgradedPlan.HLSOnly = false
	upgradedPlan.VideoURLs = []string{"https://f.video.weibocdn.com/synth/valid_v1.mp4"}
	repUpgrade := EvaluateWorkPlan(metaHLS, upgradedPlan, WorkEvalOptions{ItemKey: metaHLS.ItemKey, RawID: midHLS, TrustManifestMedia: true})
	if repUpgrade.Verdict != WorkVerdictSafeUpgrade {
		t.Fatalf("EvaluateWorkPlan(upgraded to MP4) verdict = %q, want safe_upgrade", repUpgrade.Verdict)
	}

	// 2. Plan carrying raw .m3u8/.flv URLs (without HLSOnly pre-set) also issues 0 video requests and commits partial.
	const midRawM3U8 = "5000000000000912"
	planRawM3U8 := WorkDownloadPlan{
		Site:         site.Weibo,
		ItemKey:      "weibo:dynamic:" + midRawM3U8,
		TargetID:     midRawM3U8,
		Kind:         "dynamic",
		CanonicalURL: "https://weibo.com/1000000001/O00000912",
		AuthorUID:    "1000000001",
		AuthorName:   "合成主播",
		Title:        "原始 M3U8 列表兜底过滤",
		Desc:         "原始 M3U8 列表兜底过滤",
		PubTs:        1765200912,
		DurationSec:  180,
		CoverURLs:    []string{"https://wx1.sinaimg.cn/large/hls_cover.jpg"},
		VideoURLs:    []string{"https://live.video.weibocdn.com/synth/replay_hd.m3u8", "https://live.video.weibocdn.com/synth/replay_sd.flv"},
		Transport:    strictTransport,
	}
	tkRaw, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{
		TargetID: midRawM3U8,
		Plan:     &planRawM3U8,
	})
	if err != nil {
		t.Fatalf("EnqueueWeiboWork(raw m3u8): %v", err)
	}
	doneRaw := waitForTaskTerminal(t, mgr, tkRaw.TaskID, 10*time.Second)
	if doneRaw.Status != "partial" || strings.Contains(doneRaw.ErrorMessage, "schema_changed") {
		t.Fatalf("raw m3u8 task = (status=%q err=%q), want partial without schema_changed", doneRaw.Status, doneRaw.ErrorMessage)
	}
	mu.Lock()
	gotVideoHits := videoHits
	mu.Unlock()
	if gotVideoHits != 0 {
		t.Fatalf("expected 0 CDN requests to .m3u8/.flv URLs, got %d", gotVideoHits)
	}

	// 3. Protected local valid MP4 MUST NOT be overwritten when remote degrades to HLS-only.
	const midProtected = "5000000000000913"
	planValid := WorkDownloadPlan{
		Site:         site.Weibo,
		ItemKey:      "weibo:dynamic:" + midProtected,
		TargetID:     midProtected,
		Kind:         "dynamic",
		CanonicalURL: "https://weibo.com/1000000001/O00000913",
		AuthorUID:    "1000000001",
		AuthorName:   "合成主播",
		Title:        "本地有效 MP4 防降级保护",
		Desc:         "本地有效 MP4 防降级保护",
		PubTs:        1765200913,
		DurationSec:  2,
		MediaID:      "1034_5000000000000913",
		AssetIDs:     []string{"1034_5000000000000913"},
		CoverURLs:    []string{"https://wx1.sinaimg.cn/large/hls_cover.jpg"},
		VideoURLs:    []string{"https://f.video.weibocdn.com/synth/valid_v1.mp4"},
		Transport:    strictTransport,
	}
	tkV1, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{TargetID: midProtected, Plan: &planValid})
	if err != nil {
		t.Fatalf("EnqueueWeiboWork(valid v1): %v", err)
	}
	if doneV1 := waitForTaskTerminal(t, mgr, tkV1.TaskID, 10*time.Second); doneV1.Status != "completed" {
		t.Fatalf("valid v1 task = (status=%q err=%q), want completed", doneV1.Status, doneV1.ErrorMessage)
	}
	metaV1, ok, err := libStore.GetItem("weibo:dynamic:" + midProtected)
	if err != nil || !ok || !mediaIsValid(metaV1, "video.mp4") {
		t.Fatalf("expected valid local video.mp4 before HLS downgrade: ok=%v err=%v meta=%+v", ok, err, metaV1)
	}
	origSHA := ""
	for _, mf := range metaV1.Media {
		if mf.Path == "video.mp4" {
			origSHA = mf.SHA256
		}
	}
	degradedHLSPlan := planValid
	degradedHLSPlan.HLSOnly = true
	degradedHLSPlan.VideoURLs = nil
	degradedHLSPlan.ForceOverwrite = true
	repDeg := EvaluateWorkPlan(metaV1, degradedHLSPlan, WorkEvalOptions{ItemKey: metaV1.ItemKey, RawID: midProtected})
	if repDeg.Verdict != WorkVerdictDegraded || len(repDeg.Downgrades) != 1 || !repDeg.Downgrades[0].HLSOnly {
		t.Fatalf("EvaluateWorkPlan(protected -> HLS-only) = (verdict=%q downgrades=%+v), want degraded HLSOnly", repDeg.Verdict, repDeg.Downgrades)
	}
	tkDeg, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{TargetID: midProtected, Plan: &degradedHLSPlan})
	if err != nil {
		t.Fatalf("EnqueueWeiboWork(degraded HLS): %v", err)
	}
	doneDeg := waitForTaskTerminal(t, mgr, tkDeg.TaskID, 10*time.Second)
	if doneDeg.Status != "failed" || !strings.Contains(doneDeg.ErrorMessage, "已保留本地 MP4") {
		t.Fatalf("degraded HLS overwrite task = (status=%q err=%q), want failed preserving local MP4", doneDeg.Status, doneDeg.ErrorMessage)
	}
	metaAfterDeg, ok, err := libStore.GetItem("weibo:dynamic:" + midProtected)
	if err != nil || !ok || metaAfterDeg.Status != "complete" || !mediaIsValid(metaAfterDeg, "video.mp4") {
		t.Fatalf("local MP4 must remain complete & valid after HLS refusal: ok=%v err=%v meta=%+v", ok, err, metaAfterDeg)
	}
	for _, mf := range metaAfterDeg.Media {
		if mf.Path == "video.mp4" && mf.SHA256 != origSHA {
			t.Fatalf("local MP4 SHA256 changed: got %q want %q", mf.SHA256, origSHA)
		}
	}

	// 4. Defense-in-depth sniff & range_download rejection on pathless URLs:
	//    (a) Content-Type: application/vnd.apple.mpegurl, and (b) application/octet-stream with #EXTM3U body.
	//    Must return ErrHLSPlaylistStream (ErrKindUnavailable, Unsupported=true, NOT ErrKindSchemaChanged),
	//    skip refreshURLs retry, and degrade task cleanly to partial with cover preserved.
	for _, tc := range []struct {
		name      string
		mid       string
		videoPath string
		hitCount  *int
	}{
		{name: "opaque_mime", mid: "5000000000000914", videoPath: "/synth/opaque_hls_mime", hitCount: &opaqueMimeHits},
		{name: "opaque_body_extm3u", mid: "5000000000000915", videoPath: "/synth/opaque_hls_body", hitCount: &opaqueBodyHits},
		{name: "opaque_flv_mime", mid: "5000000000000917", videoPath: "/synth/opaque_flv_mime", hitCount: &opaqueFLVHits},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Direct unit assertion on downloadRangeWithRefresh typed error & zero refresh call.
			refreshCalls := 0
			partDir := t.TempDir()
			dest := filepath.Join(partDir, "video.mp4.stage.part")
			dummyTask := &Task{TaskID: "sniff_" + tc.name, Site: string(site.Weibo), ItemDir: partDir}
			_, _, _, dlErr := mgr.downloadRangeWithRefresh(
				context.Background(),
				mgr.transportRangeSpec(strictTransport, "video", false),
				[]string{"https://f.video.weibocdn.com" + tc.videoPath},
				dest,
				dummyTask,
				func() ([]string, error) {
					refreshCalls++
					return []string{"https://f.video.weibocdn.com" + tc.videoPath + "?retry=1"}, nil
				},
			)
			if !IsHLSPlaylistStreamError(dlErr) {
				t.Fatalf("expected IsHLSPlaylistStreamError, got %v", dlErr)
			}
			if site.IsKind(dlErr, site.ErrKindSchemaChanged) || !site.IsKind(dlErr, site.ErrKindUnavailable) {
				t.Fatalf("err kind mismatch: %v (want ErrKindUnavailable, NOT ErrKindSchemaChanged)", dlErr)
			}
			var se *site.Error
			if !errors.As(dlErr, &se) || !se.Unsupported || se.Site != site.Weibo {
				t.Fatalf("expected site.Error{Site: weibo, Unsupported: true}, got %+v", se)
			}
			if refreshCalls != 0 {
				t.Fatalf("ErrHLSPlaylistStream must not trigger refreshURLs, got %d calls", refreshCalls)
			}
			if fileOrPartExists(dest) {
				t.Fatalf("rejected HLS playlist must not leave .part file behind at %s", dest)
			}

			// End-to-end Weibo single-video task on the same opaque URL commits partial cleanly.
			planner.setPlan(tc.mid, func(_ int) (site.DownloadPlan, error) {
				t.Fatalf("opaque HLS playlist must not re-invoke site planner refresh for %s", tc.mid)
				return site.DownloadPlan{}, nil
			})
			opaquePlan := WorkDownloadPlan{
				Site:         site.Weibo,
				ItemKey:      "weibo:dynamic:" + tc.mid,
				TargetID:     tc.mid,
				Kind:         "dynamic",
				CanonicalURL: "https://weibo.com/1000000001/O" + tc.mid[len(tc.mid)-8:],
				AuthorUID:    "1000000001",
				AuthorName:   "合成主播",
				Title:        "无后缀分段流兜底测试 " + tc.name,
				Desc:         "无后缀分段流兜底测试",
				PubTs:        1765200914,
				DurationSec:  300,
				CoverURLs:    []string{"https://wx1.sinaimg.cn/large/hls_cover.jpg"},
				VideoURLs:    []string{"https://f.video.weibocdn.com" + tc.videoPath},
				Transport:    strictTransport,
			}
			tk, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{
				TargetID: tc.mid,
				Plan:     &opaquePlan,
			})
			if err != nil {
				t.Fatalf("EnqueueWeiboWork(%s): %v", tc.name, err)
			}
			done := waitForTaskTerminal(t, mgr, tk.TaskID, 10*time.Second)
			if done.Status != "partial" || strings.Contains(done.ErrorMessage, "schema_changed") || !strings.Contains(done.ErrorMessage, WeiboHLSOnlyMissingReason) {
				t.Fatalf("%s task = (status=%q err=%q), want partial with %q", tc.name, done.Status, done.ErrorMessage, WeiboHLSOnlyMissingReason)
			}
			meta, ok, err := libStore.GetItem("weibo:dynamic:" + tc.mid)
			if err != nil || !ok {
				t.Fatalf("GetItem(%s): ok=%v err=%v", tc.name, ok, err)
			}
			if meta.Status != "partial" || !mediaIsValid(meta, "cover.jpg") ||
				len(meta.Missing) != 1 || meta.Missing[0].Item != "video.mp4" || meta.Missing[0].Reason != WeiboHLSOnlyMissingReason {
				t.Fatalf("%s meta = (status=%q missing=%+v media=%+v)", tc.name, meta.Status, meta.Missing, meta.Media)
			}
		})
	}

	// 5. Mixed-media Weibo post (page 1 image + page 2 HLSOnly video + page 3 opaque #EXTM3U video):
	//    saves page 1 image and video covers, records WeiboHLSOnlyMissingReason on pages 2 & 3, commits partial, 0 schema_changed.
	const midMixed = "5000000000000916"
	sitePlanMixed := site.DownloadPlan{
		Site:         site.Weibo,
		ItemKey:      "weibo:dynamic:" + midMixed,
		TargetID:     midMixed,
		Kind:         "image_note",
		CanonicalURL: "https://weibo.com/1000000001/O00000916",
		AuthorUID:    "1000000001",
		AuthorName:   "合成博主",
		Title:        "混排含分段流视频",
		Desc:         "混排含分段流视频",
		PubTs:        1765200916,
		Media:        strictTransport,
		Images: []site.MediaImageAsset{
			{
				Index:     1,
				MediaRole: "image",
				Width:     32,
				Height:    24,
				ImageURLs: []string{"https://wx1.sinaimg.cn/large/mix_img_01.jpg"},
			},
			{
				Index:       2,
				MediaRole:   "hls_only",
				DurationSec: 90,
				ImageURLs:   []string{"https://wx1.sinaimg.cn/large/mix_vid_cover.jpg"},
			},
			{
				Index:       3,
				MediaRole:   "video",
				DurationSec: 120,
				ImageURLs:   []string{"https://wx1.sinaimg.cn/large/mix_vid_cover.jpg"},
				VideoURLs:   []string{"https://f.video.weibocdn.com/synth/opaque_hls_body"},
			},
		},
	}
	planMixed := WorkDownloadPlanFromSite(sitePlanMixed)
	if len(planMixed.Pages) != 3 || !planMixed.Pages[1].HLSOnly {
		t.Fatalf("WorkDownloadPlanFromSite(mixed hls_only) pages = %+v", planMixed.Pages)
	}
	tkMixed, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{
		TargetID: midMixed,
		Plan:     &planMixed,
	})
	if err != nil {
		t.Fatalf("EnqueueWeiboWork(mixed hls): %v", err)
	}
	doneMixed := waitForTaskTerminal(t, mgr, tkMixed.TaskID, 10*time.Second)
	if doneMixed.Status != "partial" || strings.Contains(doneMixed.ErrorMessage, "schema_changed") {
		t.Fatalf("mixed hls task = (status=%q err=%q), want partial without schema_changed", doneMixed.Status, doneMixed.ErrorMessage)
	}
	metaMixed, ok, err := libStore.GetItem("weibo:dynamic:" + midMixed)
	if err != nil || !ok {
		t.Fatalf("GetItem(mixed hls): ok=%v err=%v", ok, err)
	}
	if metaMixed.Status != "partial" || len(metaMixed.NotePages) != 3 {
		t.Fatalf("mixed hls meta = (status=%q pages=%+v)", metaMixed.Status, metaMixed.NotePages)
	}
	if !mediaIsValid(metaMixed, "images/01.jpg") || !mediaIsValid(metaMixed, "images/02.jpg") || !mediaIsValid(metaMixed, "images/03.jpg") {
		t.Fatalf("expected page 1 image and page 2/3 video covers saved, media=%+v", metaMixed.Media)
	}
	if len(metaMixed.Missing) != 2 ||
		metaMixed.Missing[0].Item != "images/02.mp4" || metaMixed.Missing[0].Reason != WeiboHLSOnlyMissingReason ||
		metaMixed.Missing[1].Item != "images/03.mp4" || metaMixed.Missing[1].Reason != WeiboHLSOnlyMissingReason {
		t.Fatalf("mixed hls missing = %+v, want images/02.mp4 and images/03.mp4 with %q", metaMixed.Missing, WeiboHLSOnlyMissingReason)
	}
	if planner.reportedCount() != 0 {
		t.Fatalf("HLS-only degradations must not report automatic site errors, got %d", planner.reportedCount())
	}
}

func TestWeiboSingleVideoHLSOnlyPreservesProtectedNonVideoLocalMedia(t *testing.T) {
	t.Parallel()
	validJPG := buildSynthJPEG(t, 48, 36)
	hlsBody := []byte("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:10\n#EXTINF:10.0,\nseg001.ts\n#EXT-X-ENDLIST\n")

	var (
		mu       sync.Mutex
		m3u8Hits int
	)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/large/v1_photo.jpg", "/large/v2_hls_cover.jpg":
			w.Header().Set("Content-Type", "image/jpeg")
			http.ServeContent(w, r, filepath.Base(r.URL.Path), time.Time{}, bytes.NewReader(validJPG))
		case "/synth/v2_raw.m3u8":
			mu.Lock()
			m3u8Hits++
			mu.Unlock()
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			w.Header().Set("Content-Length", strconv.Itoa(len(hlsBody)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(hlsBody)
		case "/synth/v2_opaque_hls":
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Length", strconv.Itoa(len(hlsBody)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(hlsBody)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	mgr, libStore, _, _, _ := setupDouyinDownloadTestEnv(t, http.NotFoundHandler(), 2)
	mgr.SetMediaTransportWrap(func(_ http.RoundTripper) http.RoundTripper {
		return roundTripFunc(func(req *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			resp := rec.Result()
			resp.Request = req
			return resp, nil
		})
	})
	planner := newFakeWeiboSitePlanner()
	mgr.RegisterSitePlanner(planner)
	strictTransport := site.WeiboMediaTransport("TRACE-Test-UA", false)

	// 1. Seed a protected local V1 image post (complete, valid images/01.jpg, NO video.mp4).
	const midImg = "5000000000000921"
	planV1Img := WorkDownloadPlan{
		Site:         site.Weibo,
		ItemKey:      "weibo:dynamic:" + midImg,
		TargetID:     midImg,
		Kind:         "dynamic",
		CanonicalURL: "https://weibo.com/1000000001/O00000921",
		AuthorUID:    "1000000001",
		AuthorName:   "合成博主",
		Title:        "本地有效图文 V1",
		Desc:         "本地有效图文 V1",
		PubTs:        1765200921,
		Transport:    strictTransport,
		Pages: []PlannedNotePage{
			{
				Index:     1,
				Kind:      "image",
				MediaID:   "pic_v1_01",
				Width:     48,
				Height:    36,
				ImageURLs: []string{"https://wx1.sinaimg.cn/large/v1_photo.jpg"},
			},
		},
	}
	tkV1, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{TargetID: midImg, Plan: &planV1Img})
	if err != nil {
		t.Fatalf("EnqueueWeiboWork(v1 image): %v", err)
	}
	if doneV1 := waitForTaskTerminal(t, mgr, tkV1.TaskID, 10*time.Second); doneV1.Status != "completed" {
		t.Fatalf("v1 image task = (status=%q err=%q), want completed", doneV1.Status, doneV1.ErrorMessage)
	}
	metaV1, ok, err := libStore.GetItem("weibo:dynamic:" + midImg)
	if err != nil || !ok || !mediaIsValid(metaV1, "images/01.jpg") {
		t.Fatalf("expected valid local images/01.jpg in V1: ok=%v err=%v meta=%+v", ok, err, metaV1)
	}
	origPhotoSHA := ""
	for _, mf := range metaV1.Media {
		if mf.Path == "images/01.jpg" {
			origPhotoSHA = mf.SHA256
		}
	}

	// 1a. ForceOverwrite with raw .m3u8 URLs must refuse (Hard Invariant #2) and preserve V1 images/01.jpg.
	planV2RawM3U8 := WorkDownloadPlan{
		Site:           site.Weibo,
		ItemKey:        "weibo:dynamic:" + midImg,
		TargetID:       midImg,
		Kind:           "dynamic",
		CanonicalURL:   "https://weibo.com/1000000001/O00000921",
		AuthorUID:      "1000000001",
		AuthorName:     "合成博主",
		Title:          "远端改为仅分段流",
		Desc:           "远端改为仅分段流",
		PubTs:          1765200921,
		DurationSec:    120,
		CoverURLs:      []string{"https://wx1.sinaimg.cn/large/v2_hls_cover.jpg"},
		VideoURLs:      []string{"https://live.video.weibocdn.com/synth/v2_raw.m3u8"},
		ForceOverwrite: true,
		Transport:      strictTransport,
	}
	tkRaw, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{TargetID: midImg, Plan: &planV2RawM3U8})
	if err != nil {
		t.Fatalf("EnqueueWeiboWork(v2 raw m3u8 overwrite): %v", err)
	}
	doneRaw := waitForTaskTerminal(t, mgr, tkRaw.TaskID, 10*time.Second)
	if doneRaw.Status != "failed" || !strings.Contains(doneRaw.ErrorMessage, "已拒绝覆盖本地有效媒体") {
		t.Fatalf("v2 raw m3u8 overwrite = (status=%q err=%q), want failed refusing overwrite", doneRaw.Status, doneRaw.ErrorMessage)
	}
	mu.Lock()
	gotM3U8Hits := m3u8Hits
	mu.Unlock()
	if gotM3U8Hits != 0 {
		t.Fatalf("expected 0 CDN requests to raw .m3u8 URL, got %d", gotM3U8Hits)
	}
	metaAfterRaw, ok, err := libStore.GetItem("weibo:dynamic:" + midImg)
	if err != nil || !ok || metaAfterRaw.Status != "complete" || !mediaIsValid(metaAfterRaw, "images/01.jpg") {
		t.Fatalf("V1 images/01.jpg must stay complete & valid after raw m3u8 refusal: ok=%v err=%v meta=%+v", ok, err, metaAfterRaw)
	}
	for _, mf := range metaAfterRaw.Media {
		if mf.Path == "images/01.jpg" && mf.SHA256 != origPhotoSHA {
			t.Fatalf("V1 images/01.jpg SHA256 changed after raw m3u8 refusal: got %q want %q", mf.SHA256, origPhotoSHA)
		}
	}

	// 1b. ConflictResolveUseRemote with pathless URL returning #EXTM3U must also refuse and preserve V1 images/01.jpg.
	planV2Opaque := planV2RawM3U8
	planV2Opaque.ForceOverwrite = false
	planV2Opaque.ConflictResolution = ConflictResolveUseRemote
	planV2Opaque.VideoURLs = []string{"https://f.video.weibocdn.com/synth/v2_opaque_hls"}
	tkOpaque, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{TargetID: midImg, Plan: &planV2Opaque})
	if err != nil {
		t.Fatalf("EnqueueWeiboWork(v2 opaque hls conflict): %v", err)
	}
	doneOpaque := waitForTaskTerminal(t, mgr, tkOpaque.TaskID, 10*time.Second)
	if doneOpaque.Status != "failed" || strings.Contains(doneOpaque.ErrorMessage, "schema_changed") {
		t.Fatalf("v2 opaque hls conflict = (status=%q err=%q), want failed (degraded refused) without schema_changed", doneOpaque.Status, doneOpaque.ErrorMessage)
	}
	metaAfterOpaque, ok, err := libStore.GetItem("weibo:dynamic:" + midImg)
	if err != nil || !ok || metaAfterOpaque.Status != "complete" || !mediaIsValid(metaAfterOpaque, "images/01.jpg") {
		t.Fatalf("V1 images/01.jpg must stay complete & valid after opaque #EXTM3U refusal: ok=%v err=%v meta=%+v", ok, err, metaAfterOpaque)
	}

	// 2. Contrast: protected pure-text V1 (Status="complete", 0 media files) accepting a newly added HLS-only video
	//    via ForceOverwrite still succeeds cleanly as partial with cover + WeiboHLSOnlyMissingReason.
	const midText = "5000000000000922"
	planV1Text := WorkDownloadPlan{
		Site:         site.Weibo,
		ItemKey:      "weibo:dynamic:" + midText,
		TargetID:     midText,
		Kind:         "dynamic",
		CanonicalURL: "https://weibo.com/1000000001/O00000922",
		AuthorUID:    "1000000001",
		AuthorName:   "合成博主",
		Title:        "纯文本帖 V1",
		Desc:         "纯文本帖 V1",
		PubTs:        1765200922,
		Transport:    strictTransport,
	}
	tkTextV1, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{TargetID: midText, Plan: &planV1Text})
	if err != nil {
		t.Fatalf("EnqueueWeiboWork(v1 text): %v", err)
	}
	if doneTextV1 := waitForTaskTerminal(t, mgr, tkTextV1.TaskID, 10*time.Second); doneTextV1.Status != "completed" {
		t.Fatalf("v1 text task = (status=%q err=%q), want completed", doneTextV1.Status, doneTextV1.ErrorMessage)
	}
	planTextToHLS := WorkDownloadPlan{
		Site:           site.Weibo,
		ItemKey:        "weibo:dynamic:" + midText,
		TargetID:       midText,
		Kind:           "dynamic",
		CanonicalURL:   "https://weibo.com/1000000001/O00000922",
		AuthorUID:      "1000000001",
		AuthorName:     "合成博主",
		Title:          "纯文本帖新增分段流视频",
		Desc:           "纯文本帖新增分段流视频",
		PubTs:          1765200922,
		DurationSec:    90,
		HLSOnly:        true,
		CoverURLs:      []string{"https://wx1.sinaimg.cn/large/v2_hls_cover.jpg"},
		ForceOverwrite: true,
		Transport:      strictTransport,
	}
	tkTextV2, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{TargetID: midText, Plan: &planTextToHLS})
	if err != nil {
		t.Fatalf("EnqueueWeiboWork(text -> hls): %v", err)
	}
	doneTextV2 := waitForTaskTerminal(t, mgr, tkTextV2.TaskID, 10*time.Second)
	if doneTextV2.Status != "partial" || !strings.Contains(doneTextV2.ErrorMessage, WeiboHLSOnlyMissingReason) {
		t.Fatalf("text -> hls task = (status=%q err=%q), want partial with %q", doneTextV2.Status, doneTextV2.ErrorMessage, WeiboHLSOnlyMissingReason)
	}
	metaTextV2, ok, err := libStore.GetItem("weibo:dynamic:" + midText)
	if err != nil || !ok || metaTextV2.Status != "partial" || !mediaIsValid(metaTextV2, "cover.jpg") ||
		len(metaTextV2.Missing) != 1 || metaTextV2.Missing[0].Reason != WeiboHLSOnlyMissingReason {
		t.Fatalf("text -> hls meta = (ok=%v err=%v status=%q missing=%+v)", ok, err, metaTextV2.Status, metaTextV2.Missing)
	}
}
