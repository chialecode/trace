package live

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/chialecode/trace/internal/site"
)

type testLiveHTTPClient struct {
	baseURL        string
	authed         bool
	allowLocalhost bool
	apiClient      *http.Client
	mediaClient    *http.Client
	idleTimeout    time.Duration
	mu             sync.Mutex
	cachedMaxQN    map[int64]int
	authExpired    func()
}

var (
	_ site.LiveStreamClient  = (*testLiveHTTPClient)(nil)
	_ site.CreatorFeedClient = (*testLiveHTTPClient)(nil)
)

func newTestLiveHTTPClient(baseURL string) *testLiveHTTPClient {
	spec := site.BilibiliLiveTransport(true)
	mediaClient := &http.Client{
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return &site.Error{Site: site.Bilibili, Kind: site.ErrKindNetwork, Message: "too many redirects"}
			}
			return spec.ValidateRedirectURL(req.URL.String())
		},
	}
	return &testLiveHTTPClient{
		baseURL:        strings.TrimRight(baseURL, "/"),
		authed:         true,
		allowLocalhost: true,
		apiClient:      &http.Client{},
		mediaClient:    mediaClient,
		idleTimeout:    20 * time.Second,
		cachedMaxQN:    make(map[int64]int),
	}
}

func (c *testLiveHTTPClient) HasAuth() bool {
	return c != nil && c.authed
}

func (c *testLiveHTTPClient) RequireAuth(endpoint string) error {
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

func (c *testLiveHTTPClient) AllowLocalhost() bool {
	return c != nil && c.allowLocalhost
}

func (c *testLiveHTTPClient) ReportAutomaticError(_ context.Context, _ error) {}

func (c *testLiveHTTPClient) SetAuthExpiredHandler(handler func()) {
	c.mu.Lock()
	c.authExpired = handler
	c.mu.Unlock()
}

func (c *testLiveHTTPClient) notifyAuthExpired() {
	c.mu.Lock()
	h := c.authExpired
	c.mu.Unlock()
	if h != nil {
		h()
	}
}

func (c *testLiveHTTPClient) doJSON(ctx context.Context, fullURL string, dest any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fullURL, nil)
	if err != nil {
		return &site.Error{Site: site.Bilibili, Kind: site.ErrKindNetwork, Endpoint: site.SanitizeEndpoint(fullURL), Err: err}
	}
	resp, err := c.apiClient.Do(req)
	if err != nil {
		return &site.Error{Site: site.Bilibili, Kind: site.ErrKindNetwork, Endpoint: site.SanitizeEndpoint(fullURL), Err: site.UnwrapURLError(err)}
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8*1024*1024))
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
		c.notifyAuthExpired()
		return &site.Error{Site: site.Bilibili, Kind: site.ErrKindAuthRequired, HTTPStatus: resp.StatusCode, Endpoint: site.SanitizeEndpoint(fullURL), Message: "unauthorized"}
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
			c.notifyAuthExpired()
		case -403:
			kind = site.ErrKindForbidden
		}
		return &site.Error{Site: site.Bilibili, Kind: kind, Code: env.Code, Endpoint: site.SanitizeEndpoint(fullURL), Message: env.Message}
	}
	if dest != nil {
		trimmed := strings.TrimSpace(string(env.Data))
		if trimmed != "" && trimmed != "null" && trimmed != "[]" {
			if err := json.Unmarshal(env.Data, dest); err != nil {
				return &site.Error{Site: site.Bilibili, Kind: site.ErrKindSchemaChanged, Endpoint: site.SanitizeEndpoint(fullURL), Err: err}
			}
		}
	}
	return nil
}

func (c *testLiveHTTPClient) RoomInit(ctx context.Context, roomOrShortID int64) (site.LiveRoomInit, error) {
	if err := c.RequireAuth("/room/v1/Room/room_init"); err != nil {
		return site.LiveRoomInit{}, err
	}
	if roomOrShortID <= 0 {
		return site.LiveRoomInit{}, &site.Error{Site: site.Bilibili, Kind: site.ErrKindBadRequest, Message: "无效的直播间房间号"}
	}
	q := url.Values{}
	q.Set("id", strconv.FormatInt(roomOrShortID, 10))
	fullURL := c.baseURL + "/room/v1/Room/room_init?" + q.Encode()
	var raw struct {
		RoomID      int64 `json:"room_id"`
		ShortID     int64 `json:"short_id"`
		UID         int64 `json:"uid"`
		LiveStatus  int   `json:"live_status"`
		Encrypted   bool  `json:"encrypted"`
		IsLocked    bool  `json:"is_locked"`
		IsSP        int   `json:"is_sp"`
		SpecialType int   `json:"special_type"`
		LiveTime    int64 `json:"live_time"`
	}
	if err := c.doJSON(ctx, fullURL, &raw); err != nil {
		return site.LiveRoomInit{}, err
	}
	if raw.Encrypted || raw.IsLocked {
		return site.LiveRoomInit{}, &site.Error{Site: site.Bilibili, Kind: site.ErrKindBlocked, Code: 203, Endpoint: site.SanitizeEndpoint(fullURL), Message: "该直播间已加密或封禁，不支持打开或录制"}
	}
	if raw.IsSP == 1 || raw.SpecialType == 1 {
		return site.LiveRoomInit{}, &site.Error{Site: site.Bilibili, Kind: site.ErrKindBlocked, Code: 203, Endpoint: site.SanitizeEndpoint(fullURL), Message: "该直播间为付费/加密直播间，不支持打开或录制"}
	}
	if raw.RoomID <= 0 {
		return site.LiveRoomInit{}, &site.Error{Site: site.Bilibili, Kind: site.ErrKindUnavailable, Endpoint: site.SanitizeEndpoint(fullURL), Message: "未找到对应的直播间"}
	}
	return site.LiveRoomInit{
		RoomID:     raw.RoomID,
		ShortID:    raw.ShortID,
		UID:        raw.UID,
		LiveStatus: raw.LiveStatus,
		Encrypted:  raw.Encrypted,
		Locked:     raw.IsLocked,
		LiveTime:   raw.LiveTime,
	}, nil
}

func (c *testLiveHTTPClient) LiveStatusByUIDs(ctx context.Context, uids []int64) (map[int64]site.LiveUserStatus, error) {
	if err := c.RequireAuth("/room/v1/Room/get_status_info_by_uids"); err != nil {
		return nil, err
	}
	out := make(map[int64]site.LiveUserStatus, len(uids))
	if len(uids) == 0 {
		return out, nil
	}
	seen := make(map[int64]bool, len(uids))
	unique := make([]int64, 0, len(uids))
	for _, u := range uids {
		if u > 0 && !seen[u] {
			seen[u] = true
			unique = append(unique, u)
		}
	}
	for start := 0; start < len(unique); start += 50 {
		end := min(start+50, len(unique))
		q := url.Values{}
		for _, id := range unique[start:end] {
			q.Add("uids[]", strconv.FormatInt(id, 10))
		}
		fullURL := c.baseURL + "/room/v1/Room/get_status_info_by_uids?" + q.Encode()
		var rawMap map[string]struct {
			UID        int64  `json:"uid"`
			RoomID     int64  `json:"room_id"`
			ShortID    int64  `json:"short_id"`
			Title      string `json:"title"`
			Uname      string `json:"uname"`
			Face       string `json:"face"`
			Cover      string `json:"cover_from_user"`
			Keyframe   string `json:"keyframe"`
			AreaName   string `json:"area_v2_name"`
			LiveStatus int    `json:"live_status"`
			LiveTime   int64  `json:"live_time"`
			Online     int    `json:"online"`
		}
		if err := c.doJSON(ctx, fullURL, &rawMap); err != nil {
			return nil, err
		}
		for k, v := range rawMap {
			uid := v.UID
			if uid <= 0 {
				uid, _ = strconv.ParseInt(k, 10, 64)
			}
			if uid <= 0 {
				continue
			}
			cover := v.Cover
			if cover == "" {
				cover = v.Keyframe
			}
			out[uid] = site.LiveUserStatus{
				UID:        uid,
				RoomID:     v.RoomID,
				ShortID:    v.ShortID,
				Title:      v.Title,
				Uname:      v.Uname,
				Face:       site.NormalizeBilibiliImageURL(v.Face),
				Cover:      site.NormalizeBilibiliImageURL(cover),
				AreaName:   v.AreaName,
				LiveStatus: v.LiveStatus,
				LiveTime:   v.LiveTime,
				Online:     v.Online,
			}
		}
	}
	return out, nil
}

type testRawLivePlayInfo struct {
	RoomID          int64 `json:"room_id"`
	ShortID         int64 `json:"short_id"`
	UID             int64 `json:"uid"`
	LiveStatus      int   `json:"live_status"`
	LiveTime        int64 `json:"live_time"`
	Encrypted       bool  `json:"encrypted"`
	AllSpecialTypes []int `json:"all_special_types"`
	PlayurlInfo     *struct {
		Playurl *struct {
			GQnDesc []struct {
				Qn   int    `json:"qn"`
				Desc string `json:"desc"`
			} `json:"g_qn_desc"`
			Stream []struct {
				ProtocolName string `json:"protocol_name"`
				Format       []struct {
					FormatName string `json:"format_name"`
					Codec      []struct {
						CodecName string `json:"codec_name"`
						CurrentQn int    `json:"current_qn"`
						AcceptQn  []int  `json:"accept_qn"`
						BaseURL   string `json:"base_url"`
						URLInfo   []struct {
							Host  string `json:"host"`
							Extra string `json:"extra"`
						} `json:"url_info"`
					} `json:"codec"`
				} `json:"format"`
			} `json:"stream"`
		} `json:"playurl"`
	} `json:"playurl_info"`
}

func (c *testLiveHTTPClient) fetchPlayInfo(ctx context.Context, roomID int64, qn int) (testRawLivePlayInfo, string, error) {
	q := url.Values{}
	q.Set("room_id", strconv.FormatInt(roomID, 10))
	q.Set("protocol", "0,1")
	q.Set("format", "0,1,2")
	q.Set("codec", "0,1,2")
	q.Set("qn", strconv.Itoa(qn))
	q.Set("platform", "web")
	fullURL := c.baseURL + "/xlive/web-room/v2/index/getRoomPlayInfo?" + q.Encode()
	var raw testRawLivePlayInfo
	if err := c.doJSON(ctx, fullURL, &raw); err != nil {
		return testRawLivePlayInfo{}, fullURL, err
	}
	return raw, fullURL, nil
}

func (c *testLiveHTTPClient) LiveRoomPlayInfo(ctx context.Context, roomID int64, codecOrder []string) (site.LivePlaySelection, error) {
	if err := c.RequireAuth("/xlive/web-room/v2/index/getRoomPlayInfo"); err != nil {
		return site.LivePlaySelection{}, err
	}
	if roomID <= 0 {
		return site.LivePlaySelection{}, &site.Error{Site: site.Bilibili, Kind: site.ErrKindBadRequest, Message: "无效的直播间房间号"}
	}
	c.mu.Lock()
	initialQN := 10000
	if cached := c.cachedMaxQN[roomID]; cached > 10000 {
		initialQN = cached
	}
	c.mu.Unlock()

	raw, fullURL, err := c.fetchPlayInfo(ctx, roomID, initialQN)
	if err != nil {
		return site.LivePlaySelection{}, err
	}
	blocked := raw.Encrypted
	for _, s := range raw.AllSpecialTypes {
		blocked = blocked || s == 203
	}
	if blocked {
		return site.LivePlaySelection{}, &site.Error{Site: site.Bilibili, Kind: site.ErrKindBlocked, Code: 203, Endpoint: site.SanitizeEndpoint(fullURL), Message: "该直播间已加密 (203)，不支持打开或录制"}
	}
	canonicalRoomID := raw.RoomID
	if canonicalRoomID <= 0 {
		canonicalRoomID = roomID
	}
	if raw.LiveStatus != 1 || raw.PlayurlInfo == nil || raw.PlayurlInfo.Playurl == nil {
		return site.LivePlaySelection{RoomID: canonicalRoomID, UID: raw.UID, LiveStatus: raw.LiveStatus, LiveTime: raw.LiveTime}, nil
	}

	type cand struct {
		protocol, format, codec       string
		qn, protoPri, formatPri, cPri int
		urls                          []string
	}
	extract := func(r testRawLivePlayInfo) ([]cand, int) {
		order := codecOrder
		if len(order) == 0 {
			order = []string{"avc", "av1", "hevc"}
		}
		rank := make(map[string]int, len(order))
		for i, co := range order {
			rank[strings.ToLower(strings.TrimSpace(co))] = len(order) - i + 10
		}
		var out []cand
		maxAccept := 0
		for _, st := range r.PlayurlInfo.Playurl.Stream {
			pName := strings.ToLower(strings.TrimSpace(st.ProtocolName))
			pPri := 0
			switch pName {
			case "http_hls":
				pPri = 20
			case "http_stream":
				pPri = 10
			default:
				continue
			}
			for _, fm := range st.Format {
				fName := strings.ToLower(strings.TrimSpace(fm.FormatName))
				fPri := 0
				switch {
				case pName == "http_hls" && fName == "fmp4":
					fPri = 30
				case pName == "http_stream" && fName == "flv":
					fPri = 10
				default:
					continue
				}
				for _, cd := range fm.Codec {
					cName := strings.ToLower(strings.TrimSpace(cd.CodecName))
					if fName == "flv" && cName != "avc" && cName != "hevc" {
						continue
					}
					var urls []string
					for _, ui := range cd.URLInfo {
						host := strings.TrimRight(strings.TrimSpace(ui.Host), "/")
						parsed, pErr := url.Parse(host)
						if pErr != nil || parsed.Host == "" || parsed.User != nil {
							continue
						}
						if !strings.EqualFold(parsed.Scheme, "http") && !strings.EqualFold(parsed.Scheme, "https") {
							continue
						}
						urls = append(urls, host+cd.BaseURL+ui.Extra)
					}
					if len(urls) == 0 {
						continue
					}
					for _, aq := range cd.AcceptQn {
						if aq > maxAccept {
							maxAccept = aq
						}
					}
					out = append(out, cand{
						protocol: pName, format: fName, codec: cName,
						qn: cd.CurrentQn, protoPri: pPri, formatPri: fPri, cPri: rank[cName], urls: urls,
					})
				}
			}
		}
		sort.SliceStable(out, func(i, j int) bool {
			a, b := out[i], out[j]
			if a.qn != b.qn {
				return a.qn > b.qn
			}
			if a.protoPri != b.protoPri {
				return a.protoPri > b.protoPri
			}
			if a.formatPri != b.formatPri {
				return a.formatPri > b.formatPri
			}
			return a.cPri > b.cPri
		})
		return out, maxAccept
	}

	cands, maxAccept := extract(raw)
	qnDescs := make(map[int]string)
	for _, d := range raw.PlayurlInfo.Playurl.GQnDesc {
		if strings.TrimSpace(d.Desc) != "" {
			qnDescs[d.Qn] = strings.TrimSpace(d.Desc)
		}
	}
	if maxAccept > 10000 {
		c.mu.Lock()
		c.cachedMaxQN[canonicalRoomID] = maxAccept
		c.cachedMaxQN[roomID] = maxAccept
		c.mu.Unlock()
	}
	if maxAccept > 10000 && initialQN != maxAccept && (len(cands) == 0 || cands[0].qn < maxAccept) {
		if followRaw, _, fErr := c.fetchPlayInfo(ctx, roomID, maxAccept); fErr == nil && followRaw.LiveStatus == 1 && !followRaw.Encrypted && followRaw.PlayurlInfo != nil && followRaw.PlayurlInfo.Playurl != nil {
			if followRaw.LiveTime > 0 && raw.LiveTime <= 0 {
				raw.LiveTime = followRaw.LiveTime
			}
			for _, d := range followRaw.PlayurlInfo.Playurl.GQnDesc {
				if strings.TrimSpace(d.Desc) != "" {
					qnDescs[d.Qn] = strings.TrimSpace(d.Desc)
				}
			}
			if followCands, _ := extract(followRaw); len(followCands) > 0 && (len(cands) == 0 || followCands[0].qn > cands[0].qn) {
				cands = followCands
			}
		}
	}
	if len(cands) == 0 {
		return site.LivePlaySelection{}, &site.Error{Site: site.Bilibili, Kind: site.ErrKindUnavailable, Endpoint: site.SanitizeEndpoint(fullURL), Message: "这个直播间现在没有提供可录制的流格式"}
	}
	best := cands[0]
	qDesc := qnDescs[best.qn]
	if qDesc == "" {
		qDesc = site.BilibiliLiveQualityFallbackName(best.qn)
	}
	return site.LivePlaySelection{
		RoomID:      canonicalRoomID,
		UID:         raw.UID,
		LiveStatus:  raw.LiveStatus,
		LiveTime:    raw.LiveTime,
		Protocol:    best.protocol,
		Format:      best.format,
		Codec:       best.codec,
		Quality:     best.qn,
		QualityName: qDesc,
		URLs:        best.urls,
	}, nil
}

func (c *testLiveHTTPClient) FetchImage(ctx context.Context, rawURL string) ([]byte, error) {
	if err := c.RequireAuth("image"); err != nil {
		return nil, err
	}
	if err := site.BilibiliMediaTransport(c.allowLocalhost).ValidateURL(rawURL); err != nil {
		return nil, &site.Error{Site: site.Bilibili, Kind: site.ErrKindBadRequest, Message: "图片地址不受支持"}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, &site.Error{Site: site.Bilibili, Kind: site.ErrKindNetwork, Err: err}
	}
	resp, err := c.mediaClient.Do(req)
	if err != nil {
		return nil, &site.Error{Site: site.Bilibili, Kind: site.ErrKindNetwork, Err: site.UnwrapURLError(err)}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, &site.Error{Site: site.Bilibili, Kind: site.ErrKindNetwork, HTTPStatus: resp.StatusCode}
	}
	return io.ReadAll(io.LimitReader(resp.Body, site.DefaultMaxImageBytes))
}

func (c *testLiveHTTPClient) LiveMediaHTTPClient() (*http.Client, time.Duration) {
	return c.mediaClient, c.idleTimeout
}

func (c *testLiveHTTPClient) ValidateLiveMediaURL(rawURL string, allowScheduled bool) error {
	spec := site.BilibiliLiveTransport(c.allowLocalhost)
	if allowScheduled {
		return spec.ValidateRedirectURL(rawURL)
	}
	return spec.ValidateURL(rawURL)
}

func (c *testLiveHTTPClient) WrapMediaReader(rc io.ReadCloser) io.ReadCloser {
	return rc
}

func (c *testLiveHTTPClient) UserVideos(_ context.Context, _ int64, _, _ int, _, _ string, _ ...int) (site.UserVideosPage, error) {
	return site.UserVideosPage{}, nil
}

func (c *testLiveHTTPClient) UserDynamics(_ context.Context, _ int64, _ string) (site.UserDynamicsPage, error) {
	return site.UserDynamicsPage{}, nil
}
