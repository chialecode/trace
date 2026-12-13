package download

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"trace.invalid/trace/internal/site"
)

type testDanmakuElem struct {
	ID       int64
	IDStr    string
	Progress int32
	Mode     int32
	Fontsize int32
	Color    uint32
	MidHash  string
	Content  string
	Ctime    int64
	Weight   int32
	Pool     int32
}

// testEncodeDmSegMobileReply encodes testDanmakuElem items in the same protobuf
// wire format as Bilibili's DmSegMobileReply for hermetic download tests.
func testEncodeDmSegMobileReply(elems []testDanmakuElem) []byte {
	var out []byte
	for _, e := range elems {
		var eb []byte
		if e.ID != 0 {
			eb = appendProtoVarintField(eb, 1, uint64(e.ID))
		}
		if e.Progress != 0 {
			eb = appendProtoVarintField(eb, 2, uint64(e.Progress))
		}
		if e.Mode != 0 {
			eb = appendProtoVarintField(eb, 3, uint64(e.Mode))
		}
		if e.Fontsize != 0 {
			eb = appendProtoVarintField(eb, 4, uint64(e.Fontsize))
		}
		if e.Color != 0 {
			eb = appendProtoVarintField(eb, 5, uint64(e.Color))
		}
		if e.MidHash != "" {
			eb = appendProtoBytesField(eb, 6, []byte(e.MidHash))
		}
		if e.Content != "" {
			eb = appendProtoBytesField(eb, 7, []byte(e.Content))
		}
		if e.Ctime != 0 {
			eb = appendProtoVarintField(eb, 8, uint64(e.Ctime))
		}
		if e.Weight != 0 {
			eb = appendProtoVarintField(eb, 9, uint64(e.Weight))
		}
		if e.Pool != 0 {
			eb = appendProtoVarintField(eb, 11, uint64(e.Pool))
		}
		if e.IDStr != "" {
			eb = appendProtoBytesField(eb, 12, []byte(e.IDStr))
		}
		out = appendProtoBytesField(out, 1, eb)
	}
	return out
}

func appendProtoVarintField(b []byte, fieldNum int, v uint64) []byte {
	b = binary.AppendUvarint(b, uint64(fieldNum<<3))
	return binary.AppendUvarint(b, v)
}

func appendProtoBytesField(b []byte, fieldNum int, data []byte) []byte {
	b = binary.AppendUvarint(b, uint64((fieldNum<<3)|2))
	b = binary.AppendUvarint(b, uint64(len(data)))
	return append(b, data...)
}

func testDecodeDmSegMobileReply(data []byte) ([]testDanmakuElem, error) {
	var elems []testDanmakuElem
	pos := 0
	for pos < len(data) {
		tag, n := binary.Uvarint(data[pos:])
		if n <= 0 {
			return nil, fmt.Errorf("invalid varint tag")
		}
		pos += n
		fieldNum := int(tag >> 3)
		wireType := int(tag & 7)
		if fieldNum == 1 && wireType == 2 {
			ln, m := binary.Uvarint(data[pos:])
			if m <= 0 || pos+m+int(ln) > len(data) {
				return nil, fmt.Errorf("invalid elem length")
			}
			pos += m
			el, err := decodeTestDanmakuElem(data[pos : pos+int(ln)])
			if err != nil {
				return nil, err
			}
			elems = append(elems, el)
			pos += int(ln)
			continue
		}
		nextPos, err := skipProtoField(data, pos, wireType)
		if err != nil {
			return nil, err
		}
		pos = nextPos
	}
	return elems, nil
}

func decodeTestDanmakuElem(data []byte) (testDanmakuElem, error) {
	var e testDanmakuElem
	pos := 0
	for pos < len(data) {
		tag, n := binary.Uvarint(data[pos:])
		if n <= 0 {
			return e, fmt.Errorf("invalid elem tag")
		}
		pos += n
		fieldNum := int(tag >> 3)
		wireType := int(tag & 7)
		switch wireType {
		case 0:
			v, m := binary.Uvarint(data[pos:])
			if m <= 0 {
				return e, fmt.Errorf("invalid varint")
			}
			pos += m
			switch fieldNum {
			case 1:
				e.ID = int64(v)
			case 2:
				e.Progress = int32(v)
			case 3:
				e.Mode = int32(v)
			case 4:
				e.Fontsize = int32(v)
			case 5:
				e.Color = uint32(v)
			case 8:
				e.Ctime = int64(v)
			case 9:
				e.Weight = int32(v)
			case 11:
				e.Pool = int32(v)
			}
		case 2:
			ln, m := binary.Uvarint(data[pos:])
			if m <= 0 || pos+m+int(ln) > len(data) {
				return e, fmt.Errorf("invalid bytes")
			}
			pos += m
			val := string(data[pos : pos+int(ln)])
			pos += int(ln)
			switch fieldNum {
			case 6:
				e.MidHash = val
			case 7:
				e.Content = val
			case 12:
				e.IDStr = val
			}
		default:
			nextPos, err := skipProtoField(data, pos, wireType)
			if err != nil {
				return e, err
			}
			pos = nextPos
		}
	}
	return e, nil
}

func skipProtoField(data []byte, pos, wireType int) (int, error) {
	switch wireType {
	case 0:
		_, m := binary.Uvarint(data[pos:])
		if m <= 0 {
			return 0, fmt.Errorf("bad varint")
		}
		return pos + m, nil
	case 1:
		return pos + 8, nil
	case 2:
		ln, m := binary.Uvarint(data[pos:])
		if m <= 0 {
			return 0, fmt.Errorf("bad len")
		}
		return pos + m + int(ln), nil
	case 5:
		return pos + 4, nil
	default:
		return 0, fmt.Errorf("unsupported wire type %d", wireType)
	}
}

type testDownloadHTTPClient struct {
	baseURL        string
	authed         bool
	allowLocalhost bool
	idleTimeout    time.Duration
	apiClient      *http.Client
	mediaClient    *http.Client
}

var _ site.VideoDownloadClient = (*testDownloadHTTPClient)(nil)

func newTestDownloadHTTPClient(baseURL string, idleTimeout time.Duration) *testDownloadHTTPClient {
	if idleTimeout <= 0 {
		idleTimeout = 20 * time.Second
	}
	c := &testDownloadHTTPClient{
		baseURL:        strings.TrimRight(baseURL, "/"),
		authed:         true,
		allowLocalhost: true,
		idleTimeout:    idleTimeout,
	}
	apiTransport := http.DefaultTransport.(*http.Transport).Clone()
	mediaTransport := http.DefaultTransport.(*http.Transport).Clone()
	c.apiClient = &http.Client{
		Transport: site.LoopbackTransport(apiTransport),
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	c.mediaClient = &http.Client{
		Timeout:   0,
		Transport: site.LoopbackTransport(mediaTransport),
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 3 {
				return &site.Error{Site: site.Bilibili, Kind: site.ErrKindBlocked, Message: "媒体重定向超过 3 跳上限"}
			}
			req.Header.Del("Cookie")
			req.Header.Del("Authorization")
			req.Header.Del("X-Csrf-Token")
			return c.ValidateMediaURL(req.URL.String())
		},
	}
	return c
}

func (c *testDownloadHTTPClient) HasAuth() bool { return c != nil && c.authed }

func (c *testDownloadHTTPClient) RequireAuth(endpoint string) error {
	if c == nil || !c.authed {
		return &site.Error{
			Site:     site.Bilibili,
			Kind:     site.ErrKindAuthRequired,
			Endpoint: endpoint,
			Message:  "当前处于未登录状态，请先扫码或导入 Cookie 登录哔哩哔哩",
		}
	}
	return nil
}

func (c *testDownloadHTTPClient) AllowLocalhost() bool { return c != nil && c.allowLocalhost }

func (c *testDownloadHTTPClient) ReportAutomaticError(_ context.Context, _ error) {}

func (c *testDownloadHTTPClient) MediaHTTPClient() (*http.Client, time.Duration) {
	return c.mediaClient, c.idleTimeout
}

func (c *testDownloadHTTPClient) ValidateMediaURL(rawURL string) error {
	return site.BilibiliMediaTransport(c.allowLocalhost).ValidateURL(rawURL)
}

func (c *testDownloadHTTPClient) WrapMediaReader(rc io.ReadCloser) io.ReadCloser {
	if rc == nil || c.idleTimeout <= 0 {
		return rc
	}
	return site.WrapIdleReadCloser(rc, c.idleTimeout, func() error {
		return &site.Error{
			Site:    site.Bilibili,
			Kind:    site.ErrKindNetwork,
			Message: "媒体读取空闲超时",
		}
	})
}

func (c *testDownloadHTTPClient) doBiliJSON(ctx context.Context, pathWithQuery string, dest any) error {
	fullURL := c.baseURL + pathWithQuery
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fullURL, nil)
	if err != nil {
		return &site.Error{Site: site.Bilibili, Kind: site.ErrKindNetwork, Endpoint: site.SanitizeEndpoint(fullURL), Err: err}
	}
	resp, err := c.apiClient.Do(req)
	if err != nil {
		return &site.Error{Site: site.Bilibili, Kind: site.ErrKindNetwork, Endpoint: site.SanitizeEndpoint(fullURL), Err: site.UnwrapURLError(err)}
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 16*1024*1024))
	if err != nil {
		return &site.Error{Site: site.Bilibili, Kind: site.ErrKindNetwork, Endpoint: site.SanitizeEndpoint(fullURL), Err: err}
	}
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusPreconditionFailed:
		return &site.Error{Site: site.Bilibili, Kind: site.ErrKindRiskControl, HTTPStatus: resp.StatusCode, Endpoint: site.SanitizeEndpoint(fullURL), Message: "risk control"}
	case http.StatusTooManyRequests:
		return &site.Error{Site: site.Bilibili, Kind: site.ErrKindRateLimited, HTTPStatus: resp.StatusCode, Endpoint: site.SanitizeEndpoint(fullURL), Message: "rate limited"}
	case http.StatusUnauthorized:
		return &site.Error{Site: site.Bilibili, Kind: site.ErrKindAuthRequired, HTTPStatus: resp.StatusCode, Endpoint: site.SanitizeEndpoint(fullURL), Message: "unauthorized"}
	case http.StatusForbidden:
		return &site.Error{Site: site.Bilibili, Kind: site.ErrKindForbidden, HTTPStatus: resp.StatusCode, Endpoint: site.SanitizeEndpoint(fullURL), Message: "forbidden"}
	case http.StatusNotFound, http.StatusGone:
		return &site.Error{Site: site.Bilibili, Kind: site.ErrKindUnavailable, HTTPStatus: resp.StatusCode, Endpoint: site.SanitizeEndpoint(fullURL), Message: "not found"}
	default:
		return &site.Error{Site: site.Bilibili, Kind: site.ErrKindNetwork, HTTPStatus: resp.StatusCode, Endpoint: site.SanitizeEndpoint(fullURL), Message: "http error"}
	}
	var env struct {
		Code    int             `json:"code"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return &site.Error{Site: site.Bilibili, Kind: site.ErrKindSchemaChanged, Endpoint: site.SanitizeEndpoint(fullURL), Err: err}
	}
	if env.Code != 0 {
		kind := site.ErrKindUnavailable
		switch env.Code {
		case -352, -412, -509, -799:
			kind = site.ErrKindRiskControl
		case -101, -111:
			kind = site.ErrKindAuthRequired
		case -403:
			kind = site.ErrKindForbidden
		case -404, 62002, 62004, 62012:
			kind = site.ErrKindUnavailable
		}
		return &site.Error{Site: site.Bilibili, Kind: kind, Code: env.Code, Endpoint: site.SanitizeEndpoint(fullURL), Message: env.Message}
	}
	if dest != nil {
		trimmed := strings.TrimSpace(string(env.Data))
		if trimmed != "" && trimmed != "null" {
			if err := json.Unmarshal(env.Data, dest); err != nil {
				return &site.Error{Site: site.Bilibili, Kind: site.ErrKindSchemaChanged, Endpoint: site.SanitizeEndpoint(fullURL), Err: err}
			}
		}
	}
	return nil
}

func (c *testDownloadHTTPClient) VideoDetail(ctx context.Context, bvid string) (site.VideoDetail, error) {
	if err := c.RequireAuth("/x/web-interface/wbi/view"); err != nil {
		return site.VideoDetail{}, err
	}
	q := url.Values{}
	q.Set("bvid", bvid)
	var raw struct {
		BVID   string `json:"bvid"`
		AID    int64  `json:"aid"`
		Title  string `json:"title"`
		Desc   string `json:"desc"`
		DescV2 []struct {
			RawText string `json:"raw_text"`
			Type    int    `json:"type"`
			BizID   int64  `json:"biz_id"`
		} `json:"desc_v2"`
		Pic               string `json:"pic"`
		Pubdate           int64  `json:"pubdate"`
		Duration          int    `json:"duration"`
		IsUpowerExclusive bool   `json:"is_upower_exclusive"`
		IsUpowerPlay      bool   `json:"is_upower_play"`
		Owner             struct {
			Mid  int64  `json:"mid"`
			Name string `json:"name"`
			Face string `json:"face"`
		} `json:"owner"`
		Staff []struct {
			Mid   int64  `json:"mid"`
			Name  string `json:"name"`
			Title string `json:"title"`
			Face  string `json:"face"`
		} `json:"staff"`
		Pages []struct {
			CID       int64  `json:"cid"`
			Page      int    `json:"page"`
			Part      string `json:"part"`
			Duration  int    `json:"duration"`
			Dimension struct {
				Width  int `json:"width"`
				Height int `json:"height"`
			} `json:"dimension"`
		} `json:"pages"`
	}
	if err := c.doBiliJSON(ctx, "/x/web-interface/wbi/view?"+q.Encode(), &raw); err != nil {
		return site.VideoDetail{}, err
	}
	if raw.BVID == "" {
		raw.BVID = bvid
	}
	var pages []site.VideoPage
	for _, p := range raw.Pages {
		pages = append(pages, site.VideoPage{
			CID:      p.CID,
			Page:     p.Page,
			Title:    p.Part,
			Duration: p.Duration,
			Width:    p.Dimension.Width,
			Height:   p.Dimension.Height,
		})
	}
	var staff []site.VideoStaffMember
	for _, s := range raw.Staff {
		staff = append(staff, site.VideoStaffMember{Mid: s.Mid, Name: s.Name, Title: s.Title, Face: site.NormalizeBilibiliImageURL(s.Face)})
	}
	var links []site.TextLink
	for _, seg := range raw.DescV2 {
		if seg.Type == 2 && seg.BizID > 0 {
			label := strings.TrimSpace(seg.RawText)
			if label != "" && !strings.HasPrefix(label, "@") {
				label = "@" + label
			}
			links = append(links, site.TextLink{
				Label: label,
				URL:   fmt.Sprintf("https://space.bilibili.com/%d", seg.BizID),
			})
		}
	}
	return site.VideoDetail{
		BVID:              raw.BVID,
		AID:               raw.AID,
		Title:             raw.Title,
		Desc:              raw.Desc,
		Links:             links,
		Cover:             site.NormalizeBilibiliImageURL(raw.Pic),
		PubTs:             raw.Pubdate,
		Duration:          raw.Duration,
		IsUpowerExclusive: raw.IsUpowerExclusive,
		IsUpowerPlay:      raw.IsUpowerPlay,
		Author:            site.AuthorInfo{Mid: raw.Owner.Mid, Name: raw.Owner.Name, Face: site.NormalizeBilibiliImageURL(raw.Owner.Face)},
		Staff:             staff,
		Pages:             pages,
		CanonicalURL:      "https://www.bilibili.com/video/" + raw.BVID,
	}, nil
}

type testRawDashTrack struct {
	ID        int      `json:"id"`
	BaseURL   string   `json:"baseUrl"`
	BaseURL2  string   `json:"base_url"`
	BackupURL []string `json:"backupUrl"`
	Backup2   []string `json:"backup_url"`
	Bandwidth int      `json:"bandwidth"`
	Codecs    string   `json:"codecs"`
	Width     int      `json:"width"`
	Height    int      `json:"height"`
	FrameRate string   `json:"frameRate"`
	Frame2    string   `json:"frame_rate"`
	CodecID   int      `json:"codecid"`
}

func (t testRawDashTrack) urls() []string {
	var out []string
	seen := map[string]bool{}
	add := func(u string) {
		u = strings.TrimSpace(u)
		if u != "" && !seen[u] {
			seen[u] = true
			out = append(out, u)
		}
	}
	add(t.BaseURL)
	add(t.BaseURL2)
	for _, u := range t.BackupURL {
		add(u)
	}
	for _, u := range t.Backup2 {
		add(u)
	}
	return out
}

func (c *testDownloadHTTPClient) PlayURL(ctx context.Context, bvid string, cid int64, opts site.PlaySelectionOptions) (site.PlayPlan, error) {
	if err := c.RequireAuth("/x/player/wbi/playurl"); err != nil {
		return site.PlayPlan{}, err
	}
	targetQn := opts.TargetQn
	if targetQn <= 0 {
		targetQn = 127
	}
	q := url.Values{}
	q.Set("bvid", bvid)
	q.Set("cid", strconv.FormatInt(cid, 10))
	q.Set("qn", strconv.Itoa(targetQn))
	q.Set("fnval", "4048")
	q.Set("fnver", "0")
	q.Set("fourk", "1")
	var raw struct {
		IsPreview     bool   `json:"is_preview"`
		TimeLength    int64  `json:"timelength"`
		Quality       int    `json:"quality"`
		AcceptFormat  string `json:"accept_format"`
		AcceptQuality []int  `json:"accept_quality"`
		Dash          *struct {
			Duration int                `json:"duration"`
			Video    []testRawDashTrack `json:"video"`
			Audio    []testRawDashTrack `json:"audio"`
			Dolby    *struct {
				Type  int                `json:"type"`
				Audio []testRawDashTrack `json:"audio"`
			} `json:"dolby"`
			Flac *struct {
				Display bool              `json:"display"`
				Audio   *testRawDashTrack `json:"audio"`
			} `json:"flac"`
		} `json:"dash"`
		Durl []struct {
			Order     int      `json:"order"`
			Length    int      `json:"length"`
			Size      int64    `json:"size"`
			URL       string   `json:"url"`
			BackupURL []string `json:"backup_url"`
		} `json:"durl"`
	}
	if err := c.doBiliJSON(ctx, "/x/player/wbi/playurl?"+q.Encode(), &raw); err != nil {
		return site.PlayPlan{}, err
	}
	if raw.IsPreview {
		return site.PlayPlan{}, &site.Error{Site: site.Bilibili, Kind: site.ErrKindUnavailable, Endpoint: "/x/player/wbi/playurl", Message: "当前账号只能获得试看，不缓存试看片段"}
	}
	var formats []string
	if raw.AcceptFormat != "" {
		formats = strings.Split(raw.AcceptFormat, ",")
	}
	avail := site.AvailableStreams{
		AcceptQuality: raw.AcceptQuality,
		Formats:       formats,
		ProbedAt:      time.Now().UTC().Format(time.RFC3339),
	}
	if raw.Dash != nil && len(raw.Dash.Video) > 0 {
		durationSec := float64(raw.Dash.Duration)
		if raw.TimeLength > 0 {
			durationSec = float64(raw.TimeLength) / 1000.0
		}
		if site.BilibiliIsPreviewDuration(durationSec, opts.ExpectedDurationSec) {
			return site.PlayPlan{}, &site.Error{Site: site.Bilibili, Kind: site.ErrKindUnavailable, Endpoint: "/x/player/wbi/playurl", Message: "疑似试看片段，不缓存试看片段"}
		}
		returnedSet := map[int]bool{}
		bestVideoQn := 0
		var bestRank site.BilibiliVideoRankKey
		for _, vt := range raw.Dash.Video {
			if len(vt.urls()) == 0 {
				continue
			}
			if !returnedSet[vt.ID] {
				returnedSet[vt.ID] = true
				avail.Returned = append(avail.Returned, vt.ID)
			}
			rk := site.BilibiliTrackRankKey(vt.ID, vt.Width, vt.Height)
			if bestVideoQn == 0 || site.CompareBilibiliVideoRankKey(rk, bestRank) > 0 {
				bestVideoQn = vt.ID
				bestRank = rk
			}
		}
		sort.Sort(sort.Reverse(sort.IntSlice(avail.Returned)))
		avail.BestVideo = bestVideoQn

		hasFlac := raw.Dash.Flac != nil && raw.Dash.Flac.Audio != nil && len(raw.Dash.Flac.Audio.urls()) > 0
		hasDolby := false
		if raw.Dash.Dolby != nil {
			for _, dt := range raw.Dash.Dolby.Audio {
				if len(dt.urls()) > 0 {
					hasDolby = true
					break
				}
			}
		}
		avail.HasFlac = hasFlac
		avail.HasDolby = hasDolby

		codecOrder := opts.CodecOrder
		if len(codecOrder) == 0 {
			pref := strings.ToLower(strings.TrimSpace(opts.PreferredCodec))
			if pref == "" {
				pref = "avc"
			}
			codecOrder = []string{pref, "avc", "hevc", "av1"}
		}
		codecRankOf := func(codecid int, codecs string) int {
			name := testCodecFamily(codecid, codecs)
			for i, c := range codecOrder {
				if strings.EqualFold(strings.TrimSpace(c), name) {
					return len(codecOrder) - i + 10
				}
			}
			return 0
		}
		var allowed, allValid []testRawDashTrack
		for _, vt := range raw.Dash.Video {
			if len(vt.urls()) == 0 {
				continue
			}
			allValid = append(allValid, vt)
			okCap := site.BilibiliVideoAllowedByTargetQn(vt.ID, vt.Width, vt.Height, opts.TargetQn)
			if opts.PreserveVideoCeiling != nil {
				okCap = site.BilibiliCompareVideoQuality(vt.ID, vt.Width, vt.Height, opts.PreserveVideoCeiling.Quality, opts.PreserveVideoCeiling.Width, opts.PreserveVideoCeiling.Height) <= 0
			}
			if okCap {
				allowed = append(allowed, vt)
			}
		}
		pool := allowed
		if len(pool) == 0 {
			pool = allValid
		}
		sort.SliceStable(pool, func(i, j int) bool {
			a, b := pool[i], pool[j]
			if cmp := site.BilibiliCompareVideoQuality(a.ID, a.Width, a.Height, b.ID, b.Width, b.Height); cmp != 0 {
				return cmp > 0
			}
			ca, cb := codecRankOf(a.CodecID, a.Codecs), codecRankOf(b.CodecID, b.Codecs)
			if ca != cb {
				return ca > cb
			}
			return a.Bandwidth > b.Bandwidth
		})
		if len(pool) == 0 {
			return site.PlayPlan{}, &site.Error{Site: site.Bilibili, Kind: site.ErrKindUnavailable, Message: "接口未返回可用的视频流"}
		}
		toVideo := func(vt testRawDashTrack) site.SelectedVideoStream {
			fr := vt.FrameRate
			if fr == "" {
				fr = vt.Frame2
			}
			return site.SelectedVideoStream{
				Quality:     vt.ID,
				QualityName: site.BilibiliQualityName(vt.ID),
				CodecID:     vt.CodecID,
				CodecName:   testCodecFamily(vt.CodecID, vt.Codecs),
				Codecs:      vt.Codecs,
				Width:       vt.Width,
				Height:      vt.Height,
				FrameRate:   fr,
				Bandwidth:   vt.Bandwidth,
				URLs:        vt.urls(),
			}
		}
		selVideo := toVideo(pool[0])
		var fbVideos []site.SelectedVideoStream
		for _, vt := range pool[1:] {
			if site.BilibiliCompareVideoQuality(vt.ID, vt.Width, vt.Height, pool[0].ID, pool[0].Width, pool[0].Height) == 0 {
				fbVideos = append(fbVideos, toVideo(vt))
			}
		}

		// Audio selection
		var bestAudioID int
		toAudio := func(at testRawDashTrack) *site.SelectedAudioStream {
			name, ext := site.BilibiliAudioQualityInfo(at.ID)
			return &site.SelectedAudioStream{
				Quality:   at.ID,
				Name:      name,
				Codecs:    at.Codecs,
				SavedExt:  ext,
				Bandwidth: at.Bandwidth,
				URLs:      at.urls(),
			}
		}
		var stdAudio []testRawDashTrack
		for _, at := range raw.Dash.Audio {
			if len(at.urls()) == 0 {
				continue
			}
			stdAudio = append(stdAudio, at)
			if site.BilibiliAudioRank(at.ID) > site.BilibiliAudioRank(bestAudioID) {
				bestAudioID = at.ID
			}
		}
		sort.SliceStable(stdAudio, func(i, j int) bool {
			ra, rb := site.BilibiliAudioRank(stdAudio[i].ID), site.BilibiliAudioRank(stdAudio[j].ID)
			if ra != rb {
				return ra > rb
			}
			return stdAudio[i].Bandwidth > stdAudio[j].Bandwidth
		})
		if hasDolby && site.BilibiliAudioRank(30250) > site.BilibiliAudioRank(bestAudioID) {
			bestAudioID = 30250
		}
		if hasFlac && site.BilibiliAudioRank(30251) > site.BilibiliAudioRank(bestAudioID) {
			bestAudioID = 30251
		}
		avail.BestAudio = bestAudioID

		var uniqueStdAudio []site.SelectedAudioStream
		seenAudioIDs := make(map[int]bool, len(stdAudio))
		for _, at := range stdAudio {
			if seenAudioIDs[at.ID] {
				continue
			}
			seenAudioIDs[at.ID] = true
			uniqueStdAudio = append(uniqueStdAudio, *toAudio(at))
		}

		var selAudio, fbAudio *site.SelectedAudioStream
		var fbAudios []site.SelectedAudioStream
		if opts.PreferLosslessAudio && hasFlac {
			fa := *raw.Dash.Flac.Audio
			if fa.ID == 0 {
				fa.ID = 30251
			}
			selAudio = toAudio(fa)
			if len(uniqueStdAudio) > 0 {
				cp := uniqueStdAudio[0]
				fbAudio = &cp
				if len(uniqueStdAudio) > 1 {
					fbAudios = append(fbAudios, uniqueStdAudio[1:]...)
				}
			}
		} else if opts.PreferDolbyAudio && hasDolby {
			for _, dt := range raw.Dash.Dolby.Audio {
				if len(dt.urls()) > 0 {
					if dt.ID == 0 {
						dt.ID = 30250
					}
					selAudio = toAudio(dt)
					break
				}
			}
			if len(uniqueStdAudio) > 0 {
				cp := uniqueStdAudio[0]
				fbAudio = &cp
				if len(uniqueStdAudio) > 1 {
					fbAudios = append(fbAudios, uniqueStdAudio[1:]...)
				}
			}
		} else if len(uniqueStdAudio) > 0 {
			cp := uniqueStdAudio[0]
			selAudio = &cp
			if len(uniqueStdAudio) > 1 {
				fbAudios = append(fbAudios, uniqueStdAudio[1:]...)
			}
		}

		// Mark Downgraded when accept_quality advertises a higher allowed tier than returned.
		for _, aq := range raw.AcceptQuality {
			if returnedSet[aq] {
				continue
			}
			if !site.BilibiliAdvertisedQnAllowedByCap(aq, raw.AcceptQuality, opts.TargetQn) {
				continue
			}
			if site.BilibiliCompareVideoQuality(aq, 0, 0, selVideo.Quality, selVideo.Width, selVideo.Height) > 0 {
				avail.Downgraded = true
				avail.DowngradeHint = fmt.Sprintf("源站提供 %s，当前账号实际仅返回 %s", site.BilibiliQualityName(aq), selVideo.QualityName)
				break
			}
		}

		return site.PlayPlan{
			Mode:           "dash",
			Duration:       durationSec,
			Video:          selVideo,
			FallbackVideos: fbVideos,
			Audio:          selAudio,
			FallbackAudio:  fbAudio,
			FallbackAudios: fbAudios,
			Available:      avail,
		}, nil
	}
	if len(raw.Durl) > 0 {
		if len(raw.Durl) != 1 {
			return site.PlayPlan{}, &site.Error{Site: site.Bilibili, Kind: site.ErrKindBlocked, Message: "站点只返回了分段旧格式，无法保存为完整 MP4"}
		}
		durationSec := float64(raw.TimeLength) / 1000.0
		if durationSec <= 0 && raw.Durl[0].Length > 0 {
			durationSec = float64(raw.Durl[0].Length) / 1000.0
		}
		if site.BilibiliIsPreviewDuration(durationSec, opts.ExpectedDurationSec) {
			return site.PlayPlan{}, &site.Error{Site: site.Bilibili, Kind: site.ErrKindUnavailable, Endpoint: "/x/player/wbi/playurl", Message: "疑似试看片段"}
		}
		urls := []string{raw.Durl[0].URL}
		urls = append(urls, raw.Durl[0].BackupURL...)
		qn := raw.Quality
		avail.Returned = []int{qn}
		avail.BestVideo = qn
		return site.PlayPlan{
			Mode:     "durl",
			Duration: durationSec,
			Video: site.SelectedVideoStream{
				Quality:     qn,
				QualityName: site.BilibiliQualityName(qn),
				URLs:        urls,
			},
			Available: avail,
		}, nil
	}
	return site.PlayPlan{}, &site.Error{Site: site.Bilibili, Kind: site.ErrKindUnavailable, Message: "接口未返回可用的视频流"}
}

func testCodecFamily(codecid int, codecs string) string {
	lower := strings.ToLower(codecs)
	switch {
	case codecid == 13 || strings.HasPrefix(lower, "av01"):
		return "av1"
	case codecid == 12 || strings.HasPrefix(lower, "hev") || strings.HasPrefix(lower, "hvc"):
		return "hevc"
	default:
		return "avc"
	}
}

type testRawDynamicItem struct {
	IDStr string `json:"id_str"`
	Type  string `json:"type"`
	Basic struct {
		IsOnlyFans bool `json:"is_only_fans"`
	} `json:"basic"`
	Modules struct {
		ModuleAuthor struct {
			Mid       int64  `json:"mid"`
			Name      string `json:"name"`
			Face      string `json:"face"`
			PubTs     int64  `json:"pub_ts"`
			PubAction string `json:"pub_action"`
		} `json:"module_author"`
		ModuleDynamic struct {
			Topic *struct {
				ID      int64  `json:"id"`
				Name    string `json:"name"`
				JumpURL string `json:"jump_url"`
			} `json:"topic"`
			Desc *struct {
				Text          string `json:"text"`
				RichTextNodes []struct {
					Type    string `json:"type"`
					Text    string `json:"text"`
					RID     string `json:"rid"`
					JumpURL string `json:"jump_url"`
				} `json:"rich_text_nodes"`
			} `json:"desc"`
			Additional *struct {
				Type string `json:"type"`
				Vote *struct {
					Desc    string `json:"desc"`
					JumpURL string `json:"jump_url"`
				} `json:"vote"`
			} `json:"additional"`
			Major *struct {
				Type    string `json:"type"`
				Blocked *struct {
					HintMessage string `json:"hint_message"`
				} `json:"blocked"`
				Draw *struct {
					Items []struct {
						Src     string  `json:"src"`
						Width   int     `json:"width"`
						Height  int     `json:"height"`
						Size    float64 `json:"size"`
						LiveURL string  `json:"live_url"`
					} `json:"items"`
				} `json:"draw"`
				Archive *struct {
					BVID  string `json:"bvid"`
					AID   string `json:"aid"`
					Title string `json:"title"`
					Desc  string `json:"desc"`
					Cover string `json:"cover"`
				} `json:"archive"`
				Opus *struct {
					Title   string `json:"title"`
					Summary struct {
						Text string `json:"text"`
					} `json:"summary"`
					Pics []struct {
						URL     string  `json:"url"`
						Width   int     `json:"width"`
						Height  int     `json:"height"`
						Size    float64 `json:"size"`
						LiveURL string  `json:"live_url"`
					} `json:"pics"`
				} `json:"opus"`
			} `json:"major"`
		} `json:"module_dynamic"`
	} `json:"modules"`
	Orig *testRawDynamicItem `json:"orig"`
}

func parseTestDynamicItem(raw testRawDynamicItem) site.DynamicItem {
	item := site.DynamicItem{
		ID:           raw.IDStr,
		Type:         raw.Type,
		IsOnlyFans:   raw.Basic.IsOnlyFans,
		PubTs:        raw.Modules.ModuleAuthor.PubTs,
		PubAction:    raw.Modules.ModuleAuthor.PubAction,
		CanonicalURL: "https://t.bilibili.com/" + raw.IDStr,
		Author: site.AuthorInfo{
			Mid:  raw.Modules.ModuleAuthor.Mid,
			Name: raw.Modules.ModuleAuthor.Name,
			Face: site.NormalizeBilibiliImageURL(raw.Modules.ModuleAuthor.Face),
		},
	}
	md := raw.Modules.ModuleDynamic
	if md.Desc != nil {
		item.Text = md.Desc.Text
		for _, n := range md.Desc.RichTextNodes {
			switch n.Type {
			case "RICH_TEXT_NODE_TYPE_AT":
				if strings.TrimSpace(n.RID) != "" {
					item.Links = append(item.Links, site.TextLink{
						Label: n.Text,
						URL:   "https://space.bilibili.com/" + strings.TrimSpace(n.RID),
					})
				}
			case "RICH_TEXT_NODE_TYPE_WEB":
				if u := normalizeTestHTTPS(n.JumpURL); u != "" {
					item.Links = append(item.Links, site.TextLink{Label: n.Text, URL: u})
				}
			}
		}
	}
	if md.Topic != nil && strings.TrimSpace(md.Topic.Name) != "" {
		if u := normalizeTestHTTPS(md.Topic.JumpURL); u != "" {
			item.Links = append(item.Links, site.TextLink{
				Label: "#" + strings.TrimSpace(md.Topic.Name) + "#",
				URL:   u,
			})
		}
	}
	if md.Additional != nil && md.Additional.Vote != nil {
		u := normalizeTestHTTPS(md.Additional.Vote.JumpURL)
		if u != "" {
			item.Links = append(item.Links, site.TextLink{Label: md.Additional.Vote.Desc, URL: u})
		}
		item.Card = &site.RichCardSummary{Kind: "vote", Title: md.Additional.Vote.Desc, URL: u}
	}
	if md.Major != nil {
		if md.Major.Type == "MAJOR_TYPE_BLOCKED" || md.Major.Blocked != nil {
			item.Blocked = true
			if md.Major.Blocked != nil {
				item.BlockedHint = md.Major.Blocked.HintMessage
			}
		}
		if md.Major.Draw != nil {
			for _, p := range md.Major.Draw.Items {
				item.Images = append(item.Images, site.DynamicMedia{
					URL:     site.NormalizeBilibiliImageURL(p.Src),
					Width:   p.Width,
					Height:  p.Height,
					SizeKB:  p.Size,
					LiveURL: normalizeTestHTTPS(p.LiveURL),
				})
			}
		}
		if md.Major.Opus != nil {
			if item.Title == "" {
				item.Title = md.Major.Opus.Title
			}
			if item.Text == "" {
				item.Text = md.Major.Opus.Summary.Text
			}
			for _, p := range md.Major.Opus.Pics {
				item.Images = append(item.Images, site.DynamicMedia{
					URL:     site.NormalizeBilibiliImageURL(p.URL),
					Width:   p.Width,
					Height:  p.Height,
					SizeKB:  p.Size,
					LiveURL: normalizeTestHTTPS(p.LiveURL),
				})
			}
		}
		if md.Major.Archive != nil && md.Major.Archive.BVID != "" {
			if item.Title == "" {
				item.Title = md.Major.Archive.Title
			}
			item.Videos = append(item.Videos, site.DynamicVideoRef{
				BVID:  md.Major.Archive.BVID,
				Title: md.Major.Archive.Title,
				Desc:  md.Major.Archive.Desc,
				Cover: site.NormalizeBilibiliImageURL(md.Major.Archive.Cover),
			})
		}
	}
	if raw.Orig != nil && raw.Orig.IDStr != "" {
		orig := parseTestDynamicItem(*raw.Orig)
		item.Origin = &orig
	}
	return item
}

func normalizeTestHTTPS(raw string) string {
	s := strings.TrimSpace(raw)
	if strings.HasPrefix(s, "//") {
		return "https:" + s
	}
	return s
}

func (c *testDownloadHTTPClient) DynamicDetail(ctx context.Context, dynID string) (site.DynamicItem, error) {
	if err := c.RequireAuth("/x/polymer/web-dynamic/v1/detail"); err != nil {
		return site.DynamicItem{}, err
	}
	q := url.Values{}
	q.Set("id", dynID)
	var raw struct {
		Item *testRawDynamicItem `json:"item"`
	}
	if err := c.doBiliJSON(ctx, "/x/polymer/web-dynamic/v1/detail?"+q.Encode(), &raw); err != nil {
		return site.DynamicItem{}, err
	}
	if raw.Item == nil {
		return site.DynamicItem{}, &site.Error{Site: site.Bilibili, Kind: site.ErrKindUnavailable, Message: "动态不存在或已删除"}
	}
	item := parseTestDynamicItem(*raw.Item)
	if item.ID == "" {
		item.ID = dynID
		item.CanonicalURL = "https://t.bilibili.com/" + dynID
	}
	return item, nil
}

func (c *testDownloadHTTPClient) DanmakuXMLWithOptions(ctx context.Context, cid int64, _ int, opts site.DanmakuOptions) ([]byte, error) {
	if err := c.RequireAuth("/x/v2/dm/web/seg.so"); err != nil {
		return nil, err
	}
	q := url.Values{}
	q.Set("type", "1")
	q.Set("oid", strconv.FormatInt(cid, 10))
	q.Set("segment_index", "1")
	if opts.AID > 0 {
		q.Set("pid", strconv.FormatInt(opts.AID, 10))
	}
	fetchRaw := func(path string) (int, []byte, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+path, nil)
		if err != nil {
			return 0, nil, &site.Error{Site: site.Bilibili, Kind: site.ErrKindNetwork, Err: err}
		}
		resp, err := c.apiClient.Do(req)
		if err != nil {
			return 0, nil, &site.Error{Site: site.Bilibili, Kind: site.ErrKindNetwork, Err: site.UnwrapURLError(err)}
		}
		defer resp.Body.Close()
		body, rErr := io.ReadAll(io.LimitReader(resp.Body, 8*1024*1024))
		return resp.StatusCode, body, rErr
	}
	status, body, err := fetchRaw("/x/v2/dm/web/seg.so?" + q.Encode())
	if err != nil {
		return nil, err
	}
	if status == http.StatusOK && len(body) > 0 && body[0] == '{' {
		var env struct {
			Code int `json:"code"`
		}
		if json.Unmarshal(body, &env) == nil && env.Code == -352 {
			status, body, err = fetchRaw("/x/v2/dm/wbi/web/seg.so?" + q.Encode())
			if err != nil {
				return nil, err
			}
		}
	}
	if status == http.StatusNotFound {
		status, body, err = fetchRaw("/x/v1/dm/list.so?oid=" + strconv.FormatInt(cid, 10))
		if err != nil {
			return nil, err
		}
		if status == http.StatusOK && bytes.Contains(body, []byte("<i")) {
			return body, nil
		}
	}
	if status == http.StatusPreconditionFailed {
		return nil, &site.Error{Site: site.Bilibili, Kind: site.ErrKindRiskControl, HTTPStatus: status}
	}
	if status == http.StatusTooManyRequests {
		return nil, &site.Error{Site: site.Bilibili, Kind: site.ErrKindRateLimited, HTTPStatus: status}
	}
	if status == http.StatusUnauthorized {
		return nil, &site.Error{Site: site.Bilibili, Kind: site.ErrKindAuthRequired, HTTPStatus: status}
	}
	if status != http.StatusOK {
		return nil, &site.Error{Site: site.Bilibili, Kind: site.ErrKindUnavailable, HTTPStatus: status}
	}
	if len(body) > 0 && body[0] == '<' {
		return body, nil
	}
	elems, err := testDecodeDmSegMobileReply(body)
	if err != nil {
		return nil, &site.Error{Site: site.Bilibili, Kind: site.ErrKindSchemaChanged, Err: err}
	}
	var xmlBuf bytes.Buffer
	xmlBuf.WriteString("<?xml version=\"1.0\" encoding=\"UTF-8\"?><i><chatid>")
	xmlBuf.WriteString(strconv.FormatInt(cid, 10))
	xmlBuf.WriteString("</chatid>")
	for _, e := range elems {
		pAttr := fmt.Sprintf("%.5f,%d,%d,%d,%d,%d,%s,%d,%d",
			float64(e.Progress)/1000.0, e.Mode, e.Fontsize, e.Color, e.Ctime, e.Pool, e.MidHash, e.ID, e.Weight)
		xmlBuf.WriteString(`<d p="`)
		xmlBuf.WriteString(pAttr)
		xmlBuf.WriteString(`">`)
		_ = xml.EscapeText(&xmlBuf, []byte(e.Content))
		xmlBuf.WriteString(`</d>`)
	}
	xmlBuf.WriteString("</i>")
	return xmlBuf.Bytes(), nil
}

func (c *testDownloadHTTPClient) MissingSubtitlesAndChapters(ctx context.Context, bvid string, cid int64, includeAI bool, savedLanguages []string, fetchSubtitles ...bool) (site.PlayerPartExtras, error) {
	if err := c.RequireAuth("/x/player/wbi/v2"); err != nil {
		return site.PlayerPartExtras{}, err
	}
	wantSubs := true
	if len(fetchSubtitles) > 0 {
		wantSubs = fetchSubtitles[0]
	}
	q := url.Values{}
	q.Set("bvid", bvid)
	q.Set("cid", strconv.FormatInt(cid, 10))
	var raw struct {
		ViewPoints []struct {
			Type    int    `json:"type"`
			From    int    `json:"from"`
			To      int    `json:"to"`
			Content string `json:"content"`
		} `json:"view_points"`
		Subtitle struct {
			Subtitles []struct {
				Lan         string `json:"lan"`
				LanDoc      string `json:"lan_doc"`
				SubtitleURL string `json:"subtitle_url"`
				Type        int    `json:"type"`
				AIType      int    `json:"ai_type"`
			} `json:"subtitles"`
		} `json:"subtitle"`
	}
	if err := c.doBiliJSON(ctx, "/x/player/wbi/v2?"+q.Encode(), &raw); err != nil {
		return site.PlayerPartExtras{}, err
	}
	var extras site.PlayerPartExtras
	for _, vp := range raw.ViewPoints {
		if vp.Type != 0 && vp.Type != 2 {
			continue
		}
		if title := strings.TrimSpace(vp.Content); title != "" && vp.To > vp.From && vp.From >= 0 {
			extras.Chapters = append(extras.Chapters, site.VideoChapter{
				FromSec: vp.From,
				ToSec:   vp.To,
				Title:   title,
			})
		}
	}
	sort.SliceStable(extras.Chapters, func(i, j int) bool {
		if extras.Chapters[i].FromSec != extras.Chapters[j].FromSec {
			return extras.Chapters[i].FromSec < extras.Chapters[j].FromSec
		}
		return extras.Chapters[i].ToSec < extras.Chapters[j].ToSec
	})
	if !wantSubs {
		return extras, nil
	}
	savedSet := make(map[string]bool, len(savedLanguages))
	for _, lang := range savedLanguages {
		savedSet[strings.TrimSpace(lang)] = true
	}
	for _, sub := range raw.Subtitle.Subtitles {
		lan := strings.TrimSpace(sub.Lan)
		if lan == "" || savedSet[lan] {
			continue
		}
		isAI := strings.HasPrefix(strings.ToLower(lan), "ai-") || sub.Type == 1 || sub.AIType != 0
		if isAI && !includeAI {
			continue
		}
		subURL := normalizeTestHTTPS(sub.SubtitleURL)
		if subURL == "" {
			continue
		}
		tr := site.SubtitleTrack{Lan: lan, LanDoc: sub.LanDoc, SubtitleURL: subURL, AI: isAI}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, subURL, nil)
		if err != nil {
			tr.ErrorKind = site.ErrKindNetwork
			extras.Subtitles = append(extras.Subtitles, tr)
			continue
		}
		resp, err := c.mediaClient.Do(req)
		if err != nil {
			tr.ErrorKind = site.ErrKindNetwork
			extras.Subtitles = append(extras.Subtitles, tr)
			continue
		}
		body, rErr := io.ReadAll(io.LimitReader(resp.Body, 8*1024*1024))
		_ = resp.Body.Close()
		if rErr != nil || resp.StatusCode != http.StatusOK {
			tr.ErrorKind = site.ErrKindNetwork
			if resp.StatusCode == http.StatusNotFound {
				tr.ErrorKind = site.ErrKindUnavailable
			}
			extras.Subtitles = append(extras.Subtitles, tr)
			continue
		}
		var subDoc struct {
			Body []struct {
				From    float64 `json:"from"`
				To      float64 `json:"to"`
				Content string  `json:"content"`
			} `json:"body"`
		}
		if err := json.Unmarshal(body, &subDoc); err != nil {
			tr.ErrorKind = site.ErrKindSchemaChanged
			extras.Subtitles = append(extras.Subtitles, tr)
			continue
		}
		var vtt, srt strings.Builder
		vtt.WriteString("WEBVTT\n\n")
		for idx, cue := range subDoc.Body {
			vtt.WriteString(fmt.Sprintf("%s --> %s\n%s\n\n", formatTestVTTTime(cue.From), formatTestVTTTime(cue.To), cue.Content))
			srt.WriteString(fmt.Sprintf("%d\n%s --> %s\n%s\n\n", idx+1, formatTestSRTTime(cue.From), formatTestSRTTime(cue.To), cue.Content))
		}
		tr.VTT = []byte(vtt.String())
		tr.SRT = []byte(srt.String())
		extras.Subtitles = append(extras.Subtitles, tr)
	}
	return extras, nil
}

func formatTestVTTTime(sec float64) string {
	ms := int64(sec*1000 + 0.5)
	h := ms / 3600000
	ms %= 3600000
	m := ms / 60000
	ms %= 60000
	s := ms / 1000
	ms %= 1000
	return fmt.Sprintf("%02d:%02d:%02d.%03d", h, m, s, ms)
}

func formatTestSRTTime(sec float64) string {
	return strings.ReplaceAll(formatTestVTTTime(sec), ".", ",")
}
