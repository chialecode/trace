package x

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"

	"trace.invalid/trace/internal/site"
)

// Broadcast is the small, sanitized subset of X's legacy Broadcast response
// needed to record a public video Broadcast. Signed image and stream URLs are
// intentionally kept out of this type.
type Broadcast struct {
	ID                 string `json:"id"`
	State              string `json:"state"`
	MediaKey           string `json:"media_key"`
	UserID             string `json:"twitter_user_id"`
	Username           string `json:"twitter_username"`
	DisplayName        string `json:"user_display_name"`
	Title              string `json:"status"`
	StartMS            int64  `json:"start_ms"`
	Width              int    `json:"width"`
	Height             int    `json:"height"`
	AvailableForReplay bool   `json:"available_for_replay"`
	Locked             bool   `json:"is_locked"`
}

type liveStreamStatus struct {
	Source struct {
		StreamType string `json:"streamType"`
		Location   string `json:"location"`
		NoRedirect string `json:"noRedirectPlaybackUrl"`
	} `json:"source"`
}

func (c *Client) xAPIBase() string {
	u, err := url.Parse(c.endpoints.HomeURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "https://x.com"
	}
	return u.Scheme + "://" + u.Host
}

// GetBroadcast fetches one Broadcast's public metadata. The media key is
// passed through unchanged because X uses more than one prefix.
func (c *Client) GetBroadcast(ctx context.Context, id string) (Broadcast, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return Broadcast{}, &site.Error{Site: SiteID, Kind: site.ErrKindBadRequest, Message: "缺少 X Broadcast 标识"}
	}
	raw, err := c.ProbeRaw(ctx, "GET", "BroadcastShow", c.xAPIBase()+"/i/api/1.1/broadcasts/show.json", url.Values{"ids": []string{id}}, false)
	if err != nil {
		return Broadcast{}, err
	}
	var envelope struct {
		Broadcasts map[string]Broadcast `json:"broadcasts"`
	}
	if err := json.Unmarshal(raw.Body, &envelope); err != nil {
		return Broadcast{}, &site.Error{Site: SiteID, Kind: site.ErrKindSchemaChanged, Message: "X Broadcast 响应格式异常", Err: err}
	}
	b, ok := envelope.Broadcasts[id]
	if !ok && len(envelope.Broadcasts) == 1 {
		for _, candidate := range envelope.Broadcasts {
			b = candidate
			ok = true
		}
	}
	if !ok || strings.TrimSpace(b.MediaKey) == "" {
		return Broadcast{}, &site.Error{Site: SiteID, Kind: site.ErrKindUnavailable, Message: "X Broadcast 不存在或没有可用视频流"}
	}
	if b.ID == "" {
		b.ID = id
	}
	if b.Locked {
		return b, &site.Error{Site: SiteID, Kind: site.ErrKindBlocked, Message: "该 X Broadcast 受限，无法录制"}
	}
	return b, nil
}

func (c *Client) getLiveVideoStreamStatus(ctx context.Context, mediaKey string) (string, error) {
	mediaKey = strings.TrimSpace(mediaKey)
	if mediaKey == "" {
		return "", fmt.Errorf("empty X media key")
	}
	raw, err := c.ProbeRaw(ctx, "GET", "LiveVideoStreamStatus", c.xAPIBase()+"/i/api/1.1/live_video_stream/status/"+url.PathEscape(mediaKey), nil, false)
	if err != nil {
		return "", err
	}
	var st liveStreamStatus
	if err := json.Unmarshal(raw.Body, &st); err != nil {
		return "", &site.Error{Site: SiteID, Kind: site.ErrKindSchemaChanged, Message: "X 直播流响应格式异常", Err: err}
	}
	if !strings.EqualFold(st.Source.StreamType, "HLS") {
		return "", &site.Error{Site: SiteID, Kind: site.ErrKindUnavailable, Unsupported: true, Message: "X Broadcast 当前没有可录制的 HLS 视频流"}
	}
	streamURL := strings.TrimSpace(st.Source.NoRedirect)
	if streamURL == "" {
		streamURL = strings.TrimSpace(st.Source.Location)
	}
	if streamURL == "" {
		return "", &site.Error{Site: SiteID, Kind: site.ErrKindUnavailable, Message: "X Broadcast 缺少直播流地址"}
	}
	return streamURL, nil
}

// CheckBroadcastStatus resolves a Broadcast ID and normalizes its state.
func (c *Client) CheckBroadcastStatus(ctx context.Context, id string) (site.LiveStatus, error) {
	b, err := c.GetBroadcast(ctx, id)
	if err != nil {
		return site.LiveStatus{Site: SiteID, RoomID: strings.TrimSpace(id)}, err
	}
	status := site.LiveStateOffline
	if strings.EqualFold(b.State, "RUNNING") {
		status = site.LiveStateLive
	}
	return site.LiveStatus{Site: SiteID, AccountUID: b.UserID, RoomID: b.ID, Status: status, Title: b.Title, Uname: firstNonEmpty(b.DisplayName, b.Username), LiveSince: b.StartMS / 1000}, nil
}

// SelectBroadcastStream returns a cookieless HLS plan for a Broadcast ID.
func (c *Client) SelectBroadcastStream(ctx context.Context, id string, codecOrder []string) (site.LiveStreamPlan, error) {
	b, err := c.GetBroadcast(ctx, id)
	if err != nil {
		return site.LiveStreamPlan{}, err
	}
	if !strings.EqualFold(b.State, "RUNNING") {
		return site.LiveStreamPlan{Site: SiteID, RoomID: b.ID, Status: site.LiveStateOffline}, &site.Error{Site: SiteID, Kind: site.ErrKindUnavailable, Message: "X Broadcast 当前未开播"}
	}
	streamURL, err := c.getLiveVideoStreamStatus(ctx, b.MediaKey)
	if err != nil {
		return site.LiveStreamPlan{}, err
	}
	return site.LiveStreamPlan{Site: SiteID, AccountUID: b.UserID, RoomID: b.ID, Status: site.LiveStateLive, Protocol: "hls", Format: "ts", Codec: "avc", Quality: b.Width * b.Height, QualityName: fmt.Sprintf("%dx%d", b.Width, b.Height), URLs: []string{streamURL}, Transport: site.LiveTransportHLSTS, Media: site.XLiveTransport(c.profile.UserAgent, c.allowLocalhost)}, nil
}
