package douyin

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"

	"trace.invalid/trace/internal/site"
	"trace.invalid/trace/internal/site/douyin/sign"
)

type liveQualityTierSpec struct {
	sdkKey    string
	legacyKey string
	qualityID int
	label     string
	rank      int
}

var douyinLiveTiers = []liveQualityTierSpec{
	{sdkKey: "origin", legacyKey: "ORIGIN", qualityID: 10000, label: "原画", rank: 500},
	{sdkKey: "uhd", legacyKey: "FULL_HD1", qualityID: 400, label: "蓝光", rank: 400},
	{sdkKey: "hd", legacyKey: "HD1", qualityID: 300, label: "超清", rank: 300},
	{sdkKey: "sd", legacyKey: "SD1", qualityID: 200, label: "高清", rank: 200},
	{sdkKey: "ld", legacyKey: "SD2", qualityID: 150, label: "标清", rank: 100},
}

// LiveRoomDetail holds normalized room, anchor, and raw stream metadata from web/enter or reflow/info.
type LiveRoomDetail struct {
	OwnerSecUID      string
	OwnerUID         string
	OwnerNickname    string
	OwnerAvatar      string
	OwnerShortID     string
	QueriedWebRID    string
	ResponseWebRID   string
	ConfirmedShortID bool
	RoomID           string
	RoomStatus       int // 2 = live, 4 = offline
	Title            string
	CoverURL         string
	AreaName         string
	LiveSince        int64
	AudioOnly        bool
	StreamURL        *rawLiveStreamURL
}

// PreferredWebRID returns the confirmed numeric short_id when available, falling back to ResponseWebRID.
func (r *LiveRoomDetail) PreferredWebRID() string {
	if r == nil {
		return ""
	}
	if r.ConfirmedShortID && r.OwnerShortID != "" && r.OwnerShortID != "0" {
		return r.OwnerShortID
	}
	if r.ResponseWebRID != "" {
		return r.ResponseWebRID
	}
	return r.QueriedWebRID
}

// LiveDedupeKey returns the canonical single-session recording deduplication key ("douyin:live:<room_id>").
func (r *LiveRoomDetail) LiveDedupeKey() string {
	if r == nil || r.RoomID == "" {
		return ""
	}
	return "douyin:live:" + r.RoomID
}

type rawLiveQualityOption struct {
	Name       string      `json:"name"`
	SDKKey     string      `json:"sdk_key"`
	Level      int         `json:"level"`
	VBitRate   json.Number `json:"v_bit_rate"`
	Disable    int         `json:"disable"`
	FPS        int         `json:"fps"`
	Resolution string      `json:"resolution"`
}

type rawLivePullData struct {
	StreamData string `json:"stream_data"`
	Options    *struct {
		DefaultQuality *rawLiveQualityOption  `json:"default_quality"`
		Qualities      []rawLiveQualityOption `json:"qualities"`
	} `json:"options"`
}

type rawLiveStreamURL struct {
	FLVPullURL    map[string]string `json:"flv_pull_url"`
	HLSPullURLMap map[string]string `json:"hls_pull_url_map"`
	HLSPullURL    string            `json:"hls_pull_url"`
	LiveCoreSDK   *struct {
		PullData *rawLivePullData `json:"pull_data"`
	} `json:"live_core_sdk_data"`
	PullDatas map[string]*rawLivePullData `json:"pull_datas"`
}

type rawLiveRoomNode struct {
	ID            json.RawMessage   `json:"id"`
	IDStr         string            `json:"id_str"`
	Status        int               `json:"status"`
	Title         string            `json:"title"`
	CreateTime    int64             `json:"create_time"`
	StartTime     int64             `json:"start_time"`
	LiveRoomMode  int               `json:"live_room_mode"`
	LiveTypeAudio bool              `json:"live_type_audio"`
	Cover         *rawURLContainer  `json:"cover"`
	Owner         *rawLiveOwnerNode `json:"owner"`
	StreamURL     *rawLiveStreamURL `json:"stream_url"`
	RoomViewStats *struct {
		DisplayValue int64 `json:"display_value"`
	} `json:"room_view_stats"`
}

type rawLiveOwnerNode struct {
	IDStr       string           `json:"id_str"`
	SecUID      string           `json:"sec_uid"`
	Nickname    string           `json:"nickname"`
	ShortID     json.RawMessage  `json:"short_id"`
	DisplayID   string           `json:"display_id"`
	WebRID      string           `json:"web_rid"`
	AvatarThumb *rawURLContainer `json:"avatar_thumb"`
	AvatarLarge *rawURLContainer `json:"avatar_large"`
}

type webEnterEnvelope struct {
	StatusCode int `json:"status_code"`
	Data       *struct {
		Data             []rawLiveRoomNode `json:"data"`
		User             *rawLiveOwnerNode `json:"user"`
		RoomStatus       int               `json:"room_status"`
		EnterMode        int               `json:"enter_mode"`
		WebRID           string            `json:"web_rid"`
		PartitionRoadMap *struct {
			Partition *struct {
				Title string `json:"title"`
			} `json:"partition"`
			SubPartition *struct {
				Partition *struct {
					Title string `json:"title"`
				} `json:"partition"`
			} `json:"sub_partition"`
		} `json:"partition_road_map"`
	} `json:"data"`
}

type reflowInfoEnvelope struct {
	StatusCode int `json:"status_code"`
	Data       *struct {
		Room *rawLiveRoomNode `json:"room"`
	} `json:"data"`
}

// CachedWebRID returns the currently cached web_rid for secUID, or empty string if none/invalidated.
func (c *Client) CachedWebRID(secUID string) string {
	c.liveCacheMu.RLock()
	entry := c.webRIDByUser[strings.TrimSpace(secUID)]
	c.liveCacheMu.RUnlock()
	return entry.webRID
}

func (c *Client) rememberWebRID(secUID, webRID string, confirmedShortID bool) {
	secUID = strings.TrimSpace(secUID)
	webRID = strings.TrimSpace(webRID)
	if !reValidSecUID.MatchString(secUID) || !reRoomDigits.MatchString(webRID) {
		return
	}
	c.liveCacheMu.Lock()
	prev, exists := c.webRIDByUser[secUID]
	// Never overwrite a confirmed permanent short_id with a transient web_rid!
	if exists && prev.confirmedShortID && !confirmedShortID {
		c.liveCacheMu.Unlock()
		return
	}
	c.webRIDByUser[secUID] = liveWebRIDEntry{
		webRID:           webRID,
		confirmedShortID: confirmedShortID || prev.confirmedShortID && prev.webRID == webRID,
	}
	c.liveCacheMu.Unlock()
}

func (c *Client) clearCachedWebRID(secUID string) {
	c.liveCacheMu.Lock()
	delete(c.webRIDByUser, strings.TrimSpace(secUID))
	c.liveCacheMu.Unlock()
}

// EnterLiveRoom queries live.douyin.com/webcast/room/web/enter/ by web_rid and verifies expectedSecUID when non-empty.
func (c *Client) EnterLiveRoom(ctx context.Context, webRID string, expectedSecUID string) (*LiveRoomDetail, error) {
	webRID = strings.TrimSpace(webRID)
	expectedSecUID = strings.TrimSpace(expectedSecUID)
	if !reRoomDigits.MatchString(webRID) {
		return nil, &site.Error{
			Site:    site.Douyin,
			Kind:    site.ErrKindBadRequest,
			Message: "无效的抖音直播间号 web_rid",
		}
	}

	params := c.profile.CommonLiveEnterParams(webRID, "")
	rawResp, err := c.doAPIRequest(ctx, apiRequestSpec{
		endpoint:    c.endpoints.LiveWebEnter,
		referer:     DefaultLiveReferer,
		params:      params,
		requireSign: true,
	})
	if err != nil {
		return nil, err
	}

	var env webEnterEnvelope
	dec := json.NewDecoder(bytes.NewReader(rawResp.body))
	dec.UseNumber()
	if err := dec.Decode(&env); err != nil {
		return nil, &site.Error{
			Site:     site.Douyin,
			Kind:     site.ErrKindSchemaChanged,
			Endpoint: c.endpoints.LiveWebEnter,
			Message:  "解析抖音直播间 web/enter JSON 失败",
			Err:      err,
		}
	}
	if env.Data == nil {
		return nil, &site.Error{
			Site:     site.Douyin,
			Kind:     site.ErrKindUnavailable,
			Endpoint: c.endpoints.LiveWebEnter,
			Message:  "抖音直播间数据为空或不存在",
		}
	}

	var roomNode *rawLiveRoomNode
	if len(env.Data.Data) > 0 {
		roomNode = &env.Data.Data[0]
	}

	var owner *rawLiveOwnerNode
	if env.Data.User != nil && strings.TrimSpace(env.Data.User.SecUID) != "" {
		owner = env.Data.User
	} else if roomNode != nil && roomNode.Owner != nil {
		owner = roomNode.Owner
	}

	ownerSecUID := ""
	ownerUID := ""
	ownerNick := ""
	ownerShortID := ""
	ownerAvatar := ""
	respWebRID := strings.TrimSpace(env.Data.WebRID)
	if owner != nil {
		ownerSecUID = strings.TrimSpace(owner.SecUID)
		ownerUID = strings.TrimSpace(owner.IDStr)
		ownerNick = strings.TrimSpace(owner.Nickname)
		ownerShortID = rawNumberOrString(owner.ShortID)
		ownerAvatar = pickLiveOwnerAvatar(owner, c.allowLocalhost)
		if respWebRID == "" {
			respWebRID = strings.TrimSpace(owner.WebRID)
		}
	}
	if roomNode != nil && roomNode.Owner != nil {
		if ownerSecUID == "" {
			ownerSecUID = strings.TrimSpace(roomNode.Owner.SecUID)
		}
		if ownerShortID == "" || ownerShortID == "0" {
			ownerShortID = rawNumberOrString(roomNode.Owner.ShortID)
		}
		if respWebRID == "" {
			respWebRID = strings.TrimSpace(roomNode.Owner.WebRID)
		}
		if ownerAvatar == "" {
			ownerAvatar = pickLiveOwnerAvatar(roomNode.Owner, c.allowLocalhost)
		}
		if ownerNick == "" {
			ownerNick = strings.TrimSpace(roomNode.Owner.Nickname)
		}
	}

	if !reValidSecUID.MatchString(ownerSecUID) {
		return nil, &site.Error{
			Site:     site.Douyin,
			Kind:     site.ErrKindUnavailable,
			Endpoint: c.endpoints.LiveWebEnter,
			Message:  "该直播间不存在或未返回有效主播标识",
		}
	}

	// Strict anchor sec_uid ownership check: reject recycled/mismatched web_rid.
	if expectedSecUID != "" && ownerSecUID != expectedSecUID {
		return nil, &site.Error{
			Site:     site.Douyin,
			Kind:     site.ErrKindUnavailable,
			Endpoint: c.endpoints.LiveWebEnter,
			Message:  "缓存的直播间号已不再指向原订阅主播",
		}
	}

	roomID := ""
	roomStatus := 4
	title := ""
	coverURL := ""
	var liveSince int64
	var streamNode *rawLiveStreamURL

	if roomNode != nil {
		roomID = firstNonEmpty(roomNode.IDStr, rawNumberOrString(roomNode.ID))
		if roomID == "0" {
			roomID = ""
		}
		if roomNode.Status != 0 {
			roomStatus = roomNode.Status
		}
		title = strings.TrimSpace(roomNode.Title)
		if roomNode.Cover != nil {
			covers := filterNoteImageURLs(roomNode.Cover.URLList, c.allowLocalhost)
			if len(covers) > 0 {
				coverURL = covers[0]
			}
		}
		liveSince = roomNode.StartTime
		if liveSince == 0 {
			liveSince = roomNode.CreateTime
		}
		streamNode = roomNode.StreamURL
	}

	var areaName string
	if env.Data.PartitionRoadMap != nil {
		if env.Data.PartitionRoadMap.SubPartition != nil && env.Data.PartitionRoadMap.SubPartition.Partition != nil {
			areaName = strings.TrimSpace(env.Data.PartitionRoadMap.SubPartition.Partition.Title)
		}
		if areaName == "" && env.Data.PartitionRoadMap.Partition != nil {
			areaName = strings.TrimSpace(env.Data.PartitionRoadMap.Partition.Title)
		}
	}

	audioOnly := isRoomAudioOnly(env.Data.RoomStatus, roomNode)

	confirmedShort := ownerShortID != "" && ownerShortID != "0" && reRoomDigits.MatchString(ownerShortID) &&
		(webRID == ownerShortID || respWebRID == ownerShortID)

	// Preserve previously confirmed short_id for this anchor if already cached!
	c.liveCacheMu.RLock()
	prevEntry, hadPrev := c.webRIDByUser[ownerSecUID]
	c.liveCacheMu.RUnlock()
	if hadPrev && prevEntry.confirmedShortID && prevEntry.webRID != "" {
		ownerShortID = prevEntry.webRID
		confirmedShort = true
	}

	if respWebRID == "" {
		respWebRID = webRID
	}

	detail := &LiveRoomDetail{
		OwnerSecUID:      ownerSecUID,
		OwnerUID:         ownerUID,
		OwnerNickname:    ownerNick,
		OwnerAvatar:      ownerAvatar,
		OwnerShortID:     ownerShortID,
		QueriedWebRID:    webRID,
		ResponseWebRID:   respWebRID,
		ConfirmedShortID: confirmedShort,
		RoomID:           roomID,
		RoomStatus:       roomStatus,
		Title:            title,
		CoverURL:         coverURL,
		AreaName:         areaName,
		LiveSince:        liveSince,
		AudioOnly:        audioOnly,
		StreamURL:        streamNode,
	}

	c.rememberWebRID(ownerSecUID, detail.PreferredWebRID(), confirmedShort)
	return detail, nil
}

// ReflowRoomInfo queries webcast.amemv.com/webcast/room/reflow/info/ by single-session room_id.
func (c *Client) ReflowRoomInfo(ctx context.Context, roomID, secUID string) (*LiveRoomDetail, error) {
	roomID = strings.TrimSpace(roomID)
	secUID = strings.TrimSpace(secUID)
	if !reReflowRoomDigits.MatchString(roomID) {
		return nil, &site.Error{
			Site:    site.Douyin,
			Kind:    site.ErrKindBadRequest,
			Message: "无效的抖音直播场次 room_id",
		}
	}

	params := []sign.Pair{
		{Key: "type_id", Value: "0"},
		{Key: "live_id", Value: "1"},
		{Key: "room_id", Value: roomID},
		{Key: "sec_user_id", Value: secUID},
		{Key: "version_code", Value: "99.99.99"},
		{Key: "app_id", Value: "1128"},
		{Key: "aid", Value: "6383"},
	}

	rawResp, err := c.doAPIRequest(ctx, apiRequestSpec{
		endpoint:    c.endpoints.LiveReflowInfo,
		referer:     DefaultLiveReferer,
		origin:      DefaultLiveOrigin,
		params:      params,
		requireSign: false,
		omitCookie:  true,
	})
	if err != nil {
		return nil, err
	}

	var env reflowInfoEnvelope
	dec := json.NewDecoder(bytes.NewReader(rawResp.body))
	dec.UseNumber()
	if err := dec.Decode(&env); err != nil {
		return nil, &site.Error{
			Site:     site.Douyin,
			Kind:     site.ErrKindSchemaChanged,
			Endpoint: c.endpoints.LiveReflowInfo,
			Message:  "解析抖音直播 reflow/info JSON 失败",
			Err:      err,
		}
	}
	if env.Data == nil || env.Data.Room == nil {
		return nil, &site.Error{
			Site:     site.Douyin,
			Kind:     site.ErrKindUnavailable,
			Endpoint: c.endpoints.LiveReflowInfo,
			Message:  "抖音直播场次不存在或已结束",
		}
	}

	rm := env.Data.Room
	ownerSec := ""
	ownerUID := ""
	ownerNick := ""
	ownerShort := ""
	ownerAvatar := ""
	respWebRID := ""
	if rm.Owner != nil {
		ownerSec = strings.TrimSpace(rm.Owner.SecUID)
		ownerUID = strings.TrimSpace(rm.Owner.IDStr)
		ownerNick = strings.TrimSpace(rm.Owner.Nickname)
		ownerShort = rawNumberOrString(rm.Owner.ShortID)
		ownerAvatar = pickLiveOwnerAvatar(rm.Owner, c.allowLocalhost)
		respWebRID = strings.TrimSpace(rm.Owner.WebRID)
	}
	if secUID != "" && ownerSec != "" && ownerSec != secUID {
		return nil, &site.Error{
			Site:     site.Douyin,
			Kind:     site.ErrKindUnavailable,
			Endpoint: c.endpoints.LiveReflowInfo,
			Message:  "直播场次归属主播 sec_uid 不匹配",
		}
	}
	if ownerSec == "" {
		ownerSec = secUID
	}

	gotRoomID := firstNonEmpty(rm.IDStr, rawNumberOrString(rm.ID), roomID)
	var coverURL string
	if rm.Cover != nil {
		if list := filterNoteImageURLs(rm.Cover.URLList, c.allowLocalhost); len(list) > 0 {
			coverURL = list[0]
		}
	}

	audioOnly := isRoomAudioOnly(-1, rm)
	confirmedShort := ownerShort != "" && ownerShort != "0" && reRoomDigits.MatchString(ownerShort) && respWebRID == ownerShort

	detail := &LiveRoomDetail{
		OwnerSecUID:      ownerSec,
		OwnerUID:         ownerUID,
		OwnerNickname:    ownerNick,
		OwnerAvatar:      ownerAvatar,
		OwnerShortID:     ownerShort,
		ResponseWebRID:   respWebRID,
		ConfirmedShortID: confirmedShort,
		RoomID:           gotRoomID,
		RoomStatus:       rm.Status,
		Title:            strings.TrimSpace(rm.Title),
		CoverURL:         coverURL,
		LiveSince:        firstNonZeroInt64(rm.StartTime, rm.CreateTime),
		AudioOnly:        audioOnly,
		StreamURL:        rm.StreamURL,
	}
	if ownerSec != "" && detail.PreferredWebRID() != "" {
		c.rememberWebRID(ownerSec, detail.PreferredWebRID(), confirmedShort)
	}
	return detail, nil
}

// CheckRoomsAlive batch-checks whether known active 19-digit session room_ids are still live.
// Uses json.Decoder.UseNumber() to preserve 64-bit room_id precision and maps results by room_id key (douyin.md §8.6).
func (c *Client) CheckRoomsAlive(ctx context.Context, roomIDs []string) (map[string]bool, error) {
	var validIDs []string
	seen := make(map[string]bool, len(roomIDs))
	for _, raw := range roomIDs {
		id := strings.TrimSpace(raw)
		if id == "" || seen[id] {
			continue
		}
		if !reRoomDigits.MatchString(id) {
			return nil, &site.Error{
				Site:    site.Douyin,
				Kind:    site.ErrKindBadRequest,
				Message: "无效的抖音 room_id",
			}
		}
		seen[id] = true
		validIDs = append(validIDs, id)
	}
	result := make(map[string]bool, len(validIDs))
	for _, id := range validIDs {
		result[id] = false
	}
	if len(validIDs) == 0 {
		return result, nil
	}

	params := []sign.Pair{
		{Key: "aid", Value: "6383"},
		{Key: "device_platform", Value: "web"},
		{Key: "room_ids", Value: strings.Join(validIDs, ",")},
	}

	rawResp, err := c.doAPIRequest(ctx, apiRequestSpec{
		endpoint:    c.endpoints.LiveCheckAlive,
		referer:     DefaultLiveReferer,
		origin:      DefaultLiveOrigin,
		params:      params,
		requireSign: false,
		omitCookie:  true,
	})
	if err != nil {
		return nil, err
	}

	var env struct {
		StatusCode int `json:"status_code"`
		Data       []struct {
			RoomID    json.Number `json:"room_id"`
			RoomIDStr string      `json:"room_id_str"`
			Alive     bool        `json:"alive"`
		} `json:"data"`
	}
	dec := json.NewDecoder(bytes.NewReader(rawResp.body))
	dec.UseNumber()
	if err := dec.Decode(&env); err != nil {
		return nil, &site.Error{
			Site:     site.Douyin,
			Kind:     site.ErrKindSchemaChanged,
			Endpoint: c.endpoints.LiveCheckAlive,
			Message:  "解析抖音 check_alive JSON 失败",
			Err:      err,
		}
	}

	for _, item := range env.Data {
		id := strings.TrimSpace(item.RoomIDStr)
		if id == "" {
			id = strings.TrimSpace(item.RoomID.String())
		}
		if id != "" {
			result[id] = item.Alive
		}
	}
	return result, nil
}

// CheckLiveStatus checks a subscribed creator's live state by sec_uid and optional cachedWebRID.
// If cachedWebRID is stale, unavailable (4001038), or belongs to another sec_uid, it clears the cache
// and falls back to the room_id route with AT MOST 1 extra request while preserving AccountUID = sec_uid.
func (c *Client) CheckLiveStatus(ctx context.Context, secUID string, cachedWebRID string) (site.LiveStatus, error) {
	st, _, err := c.CheckLiveStatusWithStream(ctx, secUID, cachedWebRID, nil)
	return st, err
}

// CheckLiveStatusWithStream checks a creator's live status and, when live with an HTTP-FLV
// stream present in the same response, returns the selected LiveStreamPlan with 0 extra requests.
func (c *Client) CheckLiveStatusWithStream(ctx context.Context, secUID string, cachedWebRID string, codecOrder []string) (site.LiveStatus, site.LiveStreamPlan, error) {
	secUID = strings.TrimSpace(secUID)
	if !reValidSecUID.MatchString(secUID) {
		return site.LiveStatus{}, site.LiveStreamPlan{}, &site.Error{
			Site:    site.Douyin,
			Kind:    site.ErrKindBadRequest,
			Message: "无效的抖音主播 sec_uid",
		}
	}

	webRID := strings.TrimSpace(cachedWebRID)
	if webRID == "" {
		webRID = c.CachedWebRID(secUID)
	}

	if webRID != "" {
		room, err := c.EnterLiveRoom(ctx, webRID, secUID)
		if err == nil {
			st, plan := c.roomToLiveStatusAndPlan(secUID, room, false, codecOrder)
			return st, plan, nil
		}
		// Propagate round-stop, quota/backoff, schema, or transient network errors without wiping cached web_rid.
		if site.IsRoundStop(err) || site.IsKind(err, site.ErrKindNetwork) || site.IsKind(err, site.ErrKindQuota) || site.IsKind(err, site.ErrKindBackoff) || site.IsKind(err, site.ErrKindSchemaChanged) {
			return site.LiveStatus{}, site.LiveStreamPlan{}, err
		}

		// Invalidated or mismatched web_rid -> clear cache and fall back to profile/other (<= 1 extra request!).
		c.clearCachedWebRID(secUID)
		return c.checkLiveViaProfileWithStream(ctx, secUID, true, false, codecOrder)
	}

	// No cached web_rid yet -> check via profile/other; if live and missing web_rid, allow <= 1 reflow/info request.
	return c.checkLiveViaProfileWithStream(ctx, secUID, false, true, codecOrder)
}

func (c *Client) checkLiveViaProfileWithStream(ctx context.Context, secUID string, invalidated bool, allowReflowLookup bool, codecOrder []string) (site.LiveStatus, site.LiveStreamPlan, error) {
	prof, err := c.GetUserProfile(ctx, secUID)
	if err != nil {
		return site.LiveStatus{}, site.LiveStreamPlan{}, err
	}

	if prof.RoomID == "" || prof.RoomID == "0" {
		return site.LiveStatus{
			Site:              site.Douyin,
			AccountUID:        secUID,
			WebRID:            prof.WebRID,
			RoomID:            "",
			Status:            site.LiveStateOffline,
			Uname:             prof.Nickname,
			Face:              prof.AvatarURL,
			InvalidatedWebRID: invalidated,
		}, site.LiveStreamPlan{}, nil
	}

	// Try parsing embedded room_data first (0 extra requests!).
	if strings.TrimSpace(prof.RoomData) != "" {
		var embedded rawLiveRoomNode
		dec := json.NewDecoder(strings.NewReader(prof.RoomData))
		dec.UseNumber()
		if dec.Decode(&embedded) == nil {
			webRID := prof.WebRID
			if webRID != "" {
				c.rememberWebRID(secUID, webRID, prof.ShortID != "" && prof.ShortID == webRID)
			}
			var cover string
			if embedded.Cover != nil {
				if list := filterNoteImageURLs(embedded.Cover.URLList, c.allowLocalhost); len(list) > 0 {
					cover = list[0]
				}
			}
			audioOnly := isRoomAudioOnly(-1, &embedded)
			state := site.LiveStateLive
			if audioOnly {
				state = site.LiveStateAudioOnly
			}
			var qID int
			var qLabel, codec string
			var plan site.LiveStreamPlan
			if embedded.StreamURL != nil {
				if p, sErr := selectLiveStreamFromURL(embedded.StreamURL, codecOrder, c.LiveTransport(), c.allowLocalhost, audioOnly); sErr == nil {
					p.AccountUID = secUID
					p.WebRID = webRID
					p.RoomID = prof.RoomID
					p.Status = site.LiveStateLive
					if p.AudioOnly {
						p.Status = site.LiveStateAudioOnly
						state = site.LiveStateAudioOnly
					}
					plan = p
					qID = p.Quality
					qLabel = p.QualityName
					codec = p.Codec
				}
			}
			return site.LiveStatus{
				Site:              site.Douyin,
				AccountUID:        secUID,
				WebRID:            webRID,
				RoomID:            prof.RoomID,
				Status:            state,
				Title:             strings.TrimSpace(embedded.Title),
				Uname:             prof.Nickname,
				Face:              prof.AvatarURL,
				Cover:             cover,
				LiveSince:         firstNonZeroInt64(embedded.StartTime, embedded.CreateTime),
				Quality:           qID,
				QualityName:       qLabel,
				Codec:             codec,
				InvalidatedWebRID: invalidated,
			}, plan, nil
		}
	}

	if allowReflowLookup && c.canCallEndpoint(c.endpoints.LiveReflowInfo) {
		reflowRoom, rErr := c.ReflowRoomInfo(ctx, prof.RoomID, secUID)
		if rErr == nil {
			st, plan := c.roomToLiveStatusAndPlan(secUID, reflowRoom, invalidated, codecOrder)
			return st, plan, nil
		}
		if site.IsRoundStop(rErr) {
			return site.LiveStatus{}, site.LiveStreamPlan{}, rErr
		}
	}

	return site.LiveStatus{
		Site:              site.Douyin,
		AccountUID:        secUID,
		WebRID:            prof.WebRID,
		RoomID:            prof.RoomID,
		Status:            site.LiveStateLive,
		Uname:             prof.Nickname,
		Face:              prof.AvatarURL,
		InvalidatedWebRID: invalidated,
	}, site.LiveStreamPlan{}, nil
}

func (c *Client) roomToLiveStatus(secUID string, room *LiveRoomDetail, invalidated bool) site.LiveStatus {
	st, _ := c.roomToLiveStatusAndPlan(secUID, room, invalidated, nil)
	return st
}

func (c *Client) roomToLiveStatusAndPlan(secUID string, room *LiveRoomDetail, invalidated bool, codecOrder []string) (site.LiveStatus, site.LiveStreamPlan) {
	if room == nil {
		return site.LiveStatus{
			Site:              site.Douyin,
			AccountUID:        secUID,
			Status:            site.LiveStateOffline,
			InvalidatedWebRID: invalidated,
		}, site.LiveStreamPlan{}
	}

	state := site.LiveStateOffline
	var qID int
	var qLabel, codec string
	var selectedPlan site.LiveStreamPlan
	if room.RoomStatus == 2 && room.RoomID != "" {
		state = site.LiveStateLive
		if room.AudioOnly {
			state = site.LiveStateAudioOnly
		}
		if room.StreamURL != nil {
			if plan, err := SelectFLVStreamFromRoom(room, codecOrder, c.LiveTransport(), c.allowLocalhost); err == nil {
				if plan.AccountUID == "" {
					plan.AccountUID = secUID
				}
				if plan.AudioOnly {
					state = site.LiveStateAudioOnly
				}
				selectedPlan = plan
				qID = plan.Quality
				qLabel = plan.QualityName
				codec = plan.Codec
			}
		}
	}

	return site.LiveStatus{
		Site:              site.Douyin,
		AccountUID:        firstNonEmpty(secUID, room.OwnerSecUID),
		WebRID:            room.PreferredWebRID(),
		RoomID:            room.RoomID,
		Status:            state,
		Title:             room.Title,
		Uname:             room.OwnerNickname,
		Face:              room.OwnerAvatar,
		Cover:             room.CoverURL,
		AreaName:          room.AreaName,
		LiveSince:         room.LiveSince,
		Quality:           qID,
		QualityName:       qLabel,
		Codec:             codec,
		InvalidatedWebRID: invalidated,
	}, selectedPlan
}

// SelectLiveStream resolves the target room and selects the highest-quality HTTP-FLV stream
// (origin > uhd > hd > sd > ld), excluding only_audio=1 (audio-only rooms get an
// audio-only plan instead, DEC-113) and reporting clear Chinese errors
// on rooms without a recordable stream (DEC-043).
func (c *Client) SelectLiveStream(ctx context.Context, secUID string, roomOrWebRID string, codecOrder []string) (site.LiveStreamPlan, error) {
	plan, _, err := c.SelectLiveStreamWithStatus(ctx, secUID, roomOrWebRID, codecOrder)
	return plan, err
}

// SelectLiveStreamWithStatus resolves the target room and returns BOTH the selected HTTP-FLV
// LiveStreamPlan and the parsed LiveStatus (Title, Cover, Uname, LiveSince, WebRID, Status)
// from a single live API response. When the room is offline or audio-only, LiveStatus reflects
// that state alongside the descriptive error so callers need not make a second CheckLiveStatus call.
func (c *Client) SelectLiveStreamWithStatus(ctx context.Context, secUID string, roomOrWebRID string, codecOrder []string) (site.LiveStreamPlan, site.LiveStatus, error) {
	secUID = strings.TrimSpace(secUID)
	target := strings.TrimSpace(roomOrWebRID)
	if target == "" && secUID != "" {
		target = c.CachedWebRID(secUID)
	}

	var room *LiveRoomDetail
	var err error

	switch {
	case rePure19Digits.MatchString(target) && c.canCallEndpoint(c.endpoints.LiveReflowInfo):
		room, err = c.ReflowRoomInfo(ctx, target, secUID)
		if err != nil && !site.IsRoundStop(err) && !site.IsKind(err, site.ErrKindNetwork) && !site.IsKind(err, site.ErrKindQuota) && !site.IsKind(err, site.ErrKindBackoff) && c.canCallEndpoint(c.endpoints.LiveWebEnter) {
			room, err = c.EnterLiveRoom(ctx, target, secUID)
		}

	case target != "":
		room, err = c.EnterLiveRoom(ctx, target, secUID)
		if err != nil && !site.IsRoundStop(err) && !site.IsKind(err, site.ErrKindNetwork) && !site.IsKind(err, site.ErrKindQuota) && !site.IsKind(err, site.ErrKindBackoff) && !site.IsKind(err, site.ErrKindSchemaChanged) && secUID != "" {
			c.clearCachedWebRID(secUID)
			prof, pErr := c.GetUserProfile(ctx, secUID)
			if pErr != nil {
				return site.LiveStreamPlan{}, site.LiveStatus{}, pErr
			}
			if prof.RoomID == "" || prof.RoomID == "0" {
				return site.LiveStreamPlan{}, site.LiveStatus{
					Site:              site.Douyin,
					AccountUID:        secUID,
					WebRID:            prof.WebRID,
					Status:            site.LiveStateOffline,
					Uname:             prof.Nickname,
					Face:              prof.AvatarURL,
					InvalidatedWebRID: true,
				}, &site.Error{
					Site:    site.Douyin,
					Kind:    site.ErrKindUnavailable,
					Message: "主播当前未开播",
				}
			}
			room, err = c.ReflowRoomInfo(ctx, prof.RoomID, secUID)
		}

	case secUID != "":
		prof, pErr := c.GetUserProfile(ctx, secUID)
		if pErr != nil {
			return site.LiveStreamPlan{}, site.LiveStatus{}, pErr
		}
		if prof.RoomID == "" || prof.RoomID == "0" {
			return site.LiveStreamPlan{}, site.LiveStatus{
				Site:       site.Douyin,
				AccountUID: secUID,
				WebRID:     prof.WebRID,
				Status:     site.LiveStateOffline,
				Uname:      prof.Nickname,
				Face:       prof.AvatarURL,
			}, &site.Error{
				Site:    site.Douyin,
				Kind:    site.ErrKindUnavailable,
				Message: "主播当前未开播",
			}
		}
		room, err = c.ReflowRoomInfo(ctx, prof.RoomID, secUID)

	default:
		return site.LiveStreamPlan{}, site.LiveStatus{}, &site.Error{
			Site:    site.Douyin,
			Kind:    site.ErrKindBadRequest,
			Message: "缺少抖音直播间标识或主播 sec_uid",
		}
	}

	if err != nil {
		return site.LiveStreamPlan{}, site.LiveStatus{}, err
	}

	status, _ := c.roomToLiveStatusAndPlan(secUID, room, false, codecOrder)
	plan, selErr := SelectFLVStreamFromRoom(room, codecOrder, c.LiveTransport(), c.allowLocalhost)
	if selErr != nil {
		return site.LiveStreamPlan{}, status, selErr
	}
	return plan, status, nil
}

// SelectFLVStreamFromRoom selects the best HTTP-FLV stream from a parsed LiveRoomDetail.
func SelectFLVStreamFromRoom(room *LiveRoomDetail, codecOrder []string, mediaSpec site.MediaTransportSpec, allowLocalhost bool) (site.LiveStreamPlan, error) {
	if room == nil || room.RoomStatus != 2 || room.RoomID == "" {
		return site.LiveStreamPlan{}, &site.Error{
			Site:    site.Douyin,
			Kind:    site.ErrKindUnavailable,
			Message: "主播当前未开播",
		}
	}
	if room.StreamURL == nil {
		return site.LiveStreamPlan{}, &site.Error{
			Site:    site.Douyin,
			Kind:    site.ErrKindUnavailable,
			Message: "抖音直播间未返回可用拉流地址",
		}
	}

	plan, err := selectLiveStreamFromURL(room.StreamURL, codecOrder, mediaSpec, allowLocalhost, room.AudioOnly)
	if err != nil {
		return site.LiveStreamPlan{}, err
	}
	plan.AccountUID = room.OwnerSecUID
	plan.WebRID = room.PreferredWebRID()
	plan.RoomID = room.RoomID
	plan.Status = site.LiveStateLive
	if plan.AudioOnly {
		plan.Status = site.LiveStateAudioOnly
	}
	return plan, nil
}

type rawSDKStreamData struct {
	Data map[string]map[string]struct {
		FLV       string `json:"flv"`
		HLS       string `json:"hls"`
		SDKParams string `json:"sdk_params"`
	} `json:"data"`
}

type flvTierCandidate struct {
	tier          liveQualityTierSpec
	codec         string
	optBitrateBps int64
	bitrateBps    int64
	width         int
	height        int
	urls          []string
}

// Douyin "真原画" (real_origin) is not an official tier: community recorders
// observed that the audio-only `ao` pull URL with its only_audio=1 query pair
// removed serves the untranscoded source stream. It is only offered as a probed
// candidate next to a normal FLV choice, never as the sole plan.
const (
	douyinRealOriginQualityID = 10001
	douyinRealOriginLabel     = "真原画"
)

// stripOnlyAudioParam removes every only_audio=1 pair from raw's query while
// keeping the remaining pairs byte-for-byte in their original order, so signed
// CDN parameters are never re-encoded. It returns "" when raw has no such pair.
func stripOnlyAudioParam(raw string) string {
	raw = strings.TrimSpace(raw)
	qIdx := strings.IndexByte(raw, '?')
	if qIdx < 0 {
		return ""
	}
	base, rest := raw[:qIdx], raw[qIdx+1:]
	frag := ""
	if h := strings.IndexByte(rest, '#'); h >= 0 {
		rest, frag = rest[:h], rest[h:]
	}
	pairs := strings.Split(rest, "&")
	kept := make([]string, 0, len(pairs))
	removed := false
	for _, p := range pairs {
		k, v, _ := strings.Cut(p, "=")
		if strings.EqualFold(k, "only_audio") && strings.TrimSpace(v) == "1" {
			removed = true
			continue
		}
		if p != "" {
			kept = append(kept, p)
		}
	}
	if !removed {
		return ""
	}
	out := base
	if len(kept) > 0 {
		out += "?" + strings.Join(kept, "&")
	}
	return out + frag
}

// parseLiveResolution parses "1920x1080" / "1080*1920" style nominal resolutions.
func parseLiveResolution(raw string) (int, int) {
	raw = strings.ToLower(strings.TrimSpace(raw))
	sep := strings.IndexAny(raw, "x*")
	if sep <= 0 {
		return 0, 0
	}
	w, errW := strconv.Atoi(strings.TrimSpace(raw[:sep]))
	h, errH := strconv.Atoi(strings.TrimSpace(raw[sep+1:]))
	if errW != nil || errH != nil || w <= 0 || h <= 0 || w > 16384 || h > 16384 {
		return 0, 0
	}
	return w, h
}

// parseSDKParamsResolution reads the nominal "resolution" field of sdk_params.
func parseSDKParamsResolution(raw string) (int, int) {
	if strings.TrimSpace(raw) == "" {
		return 0, 0
	}
	var sp struct {
		Resolution string `json:"resolution"`
	}
	if json.Unmarshal([]byte(raw), &sp) != nil {
		return 0, 0
	}
	return parseLiveResolution(sp.Resolution)
}

// excludeStrings returns in without any value present in drop, keeping order.
func excludeStrings(in, drop []string) []string {
	out := make([]string, 0, len(in))
	for _, v := range in {
		if !slices.Contains(drop, v) {
			out = append(out, v)
		}
	}
	return out
}

func selectFLVFromStreamURL(s *rawLiveStreamURL, codecOrder []string, mediaSpec site.MediaTransportSpec, allowLocalhost bool) (site.LiveStreamPlan, error) {
	return selectLiveStreamFromURL(s, codecOrder, mediaSpec, allowLocalhost, false)
}

// douyinAudioOnlyPlan builds the plan of an audio-only ("语音直播") room from
// its audio-only FLV URLs, kept exactly as served (only_audio=1 included).
func douyinAudioOnlyPlan(urls []string, mediaSpec site.MediaTransportSpec) site.LiveStreamPlan {
	return site.LiveStreamPlan{
		Site:        site.Douyin,
		Status:      site.LiveStateAudioOnly,
		Transport:   site.LiveTransportHTTPFLV,
		Protocol:    "http_stream",
		Format:      "flv",
		Codec:       "aac",
		QualityName: site.LiveAudioOnlyQualityName,
		URLs:        dedupStrings(urls),
		Media:       mediaSpec,
		AudioOnly:   true,
	}
}

func douyinNoAudioStreamError() error {
	return &site.Error{
		Site:        site.Douyin,
		Kind:        site.ErrKindUnavailable,
		Unsupported: true,
		Message:     "这个语音直播间没有可录制的音频流",
	}
}

// selectLiveStreamFromURL selects the recording plan. audioOnlyRoom forces the
// audio-only plan (DEC-113); otherwise a room whose only streams are
// audio-only also gets the audio-only plan, and video rooms are unaffected.
func selectLiveStreamFromURL(s *rawLiveStreamURL, codecOrder []string, mediaSpec site.MediaTransportSpec, allowLocalhost bool, audioOnlyRoom bool) (site.LiveStreamPlan, error) {
	prefCodec := preferredCodecFromOrder(codecOrder)
	var candidates []flvTierCandidate
	var realOriginURLs []string
	// aoTierURLs are the ao/audio tier FLV URLs; otherAudioURLs are only_audio=1
	// FLV URLs found under other tiers. Both are used only for audio-only plans.
	var aoTierURLs, otherAudioURLs []string
	sawAudioOnlyURL := false
	sawHLSURL := false
	collectedQualOpts := make(map[string]rawLiveQualityOption)
	flvCoveredSDK := make(map[string]bool)
	flvCoveredLegacy := make(map[string]bool)
	type hlsOnlySpec struct {
		tier          liveQualityTierSpec
		fromLegacyMap bool
	}
	var hlsOnlySpecs []hlsOnlySpec

	mergeQualOpts := func(opts map[string]rawLiveQualityOption) {
		for k, v := range opts {
			if _, exists := collectedQualOpts[k]; !exists {
				collectedQualOpts[k] = v
			}
		}
	}

	recordFLVCovered := func(spec liveQualityTierSpec) {
		if sdk := strings.ToLower(strings.TrimSpace(spec.sdkKey)); sdk != "" {
			flvCoveredSDK[sdk] = true
		}
		if leg := strings.ToUpper(strings.TrimSpace(spec.legacyKey)); leg != "" {
			flvCoveredLegacy[leg] = true
		}
	}

	recordHLSOnlyTier := func(spec liveQualityTierSpec, fromLegacyMap bool) {
		hlsOnlySpecs = append(hlsOnlySpecs, hlsOnlySpec{tier: spec, fromLegacyMap: fromLegacyMap})
	}

	checkURL := func(raw string) (string, bool) {
		uStr := upgradeDouyinHTTPS(raw, allowLocalhost)
		if uStr == "" {
			return "", false
		}
		if isAudioOnlyStreamURL(uStr) {
			sawAudioOnlyURL = true
			if mediaSpec.ValidateURL(uStr) == nil {
				otherAudioURLs = append(otherAudioURLs, uStr)
			}
			return "", false
		}
		if mediaSpec.ValidateURL(uStr) != nil {
			return "", false
		}
		return uStr, true
	}

	addAudioTierURL := func(raw string) {
		uStr := upgradeDouyinHTTPS(raw, allowLocalhost)
		if uStr == "" || mediaSpec.ValidateURL(uStr) != nil {
			return
		}
		aoTierURLs = append(aoTierURLs, uStr)
	}

	// addRealOriginURL derives a real_origin candidate URL from an audio-only
	// pull URL; it never changes how the regular tiers are chosen.
	addRealOriginURL := func(raw string) {
		uStr := upgradeDouyinHTTPS(raw, allowLocalhost)
		if uStr == "" || !isAudioOnlyStreamURL(uStr) {
			return
		}
		stripped := stripOnlyAudioParam(uStr)
		if stripped == "" || isAudioOnlyStreamURL(stripped) || mediaSpec.ValidateURL(stripped) != nil {
			return
		}
		realOriginURLs = append(realOriginURLs, stripped)
	}

	sameLiveTier := func(a, b liveQualityTierSpec) bool {
		if a.sdkKey != "" && b.sdkKey != "" {
			return strings.EqualFold(a.sdkKey, b.sdkKey)
		}
		if a.legacyKey != "" && b.legacyKey != "" && strings.EqualFold(a.legacyKey, b.legacyKey) {
			return a.rank == b.rank
		}
		return a.qualityID != 0 && a.qualityID == b.qualityID && a.rank == b.rank
	}

	// hlsTiers collects valid HLS pull URLs per tier: the backup line for the
	// chosen FLV tier, or the recording plan itself for HLS-only rooms.
	type hlsTierCandidate struct {
		tier  liveQualityTierSpec
		codec string
		urls  []string
	}
	var hlsTiers []hlsTierCandidate
	addHLSForTier := func(spec liveQualityTierSpec, raw, codec string) {
		uStr := upgradeDouyinHTTPS(raw, allowLocalhost)
		if uStr == "" || isAudioOnlyStreamURL(uStr) || mediaSpec.ValidateURL(uStr) != nil {
			return
		}
		for i := range hlsTiers {
			if sameLiveTier(hlsTiers[i].tier, spec) {
				hlsTiers[i].urls = dedupStrings(append(hlsTiers[i].urls, uStr))
				if hlsTiers[i].codec == "" {
					hlsTiers[i].codec = codec
				}
				return
			}
		}
		hlsTiers = append(hlsTiers, hlsTierCandidate{tier: spec, codec: codec, urls: []string{uStr}})
	}

	mergeBackupURLsForTier := func(spec liveQualityTierSpec, explicitCodec string, extraURLs []string) int {
		if len(extraURLs) == 0 {
			return 0
		}
		added := 0
		for i := range candidates {
			if !sameLiveTier(candidates[i].tier, spec) {
				continue
			}
			if explicitCodec != "" && candidates[i].codec != "" && !strings.EqualFold(explicitCodec, candidates[i].codec) {
				continue
			}
			before := len(candidates[i].urls)
			candidates[i].urls = dedupStrings(append(candidates[i].urls, extraURLs...))
			added += len(candidates[i].urls) - before
		}
		return added
	}

	collectPullData := func(pd *rawLivePullData, appendOnlyToExisting bool) int {
		if pd == nil || strings.TrimSpace(pd.StreamData) == "" {
			return 0
		}
		qualOpts := buildLiveQualityOptionMap(pd)
		if !appendOnlyToExisting {
			mergeQualOpts(qualOpts)
		}
		var sd rawSDKStreamData
		if json.Unmarshal([]byte(pd.StreamData), &sd) != nil || len(sd.Data) == 0 {
			return 0
		}
		tierKeys := make([]string, 0, len(sd.Data))
		for k := range sd.Data {
			tierKeys = append(tierKeys, k)
		}
		sort.Strings(tierKeys)

		added := 0
		for _, tierKey := range tierKeys {
			lineMap := sd.Data[tierKey]
			lowerTier := strings.ToLower(strings.TrimSpace(tierKey))
			if lowerTier == "ao" || lowerTier == "audio" {
				if !appendOnlyToExisting {
					sawAudioOnlyURL = true
				}
				for _, lineName := range []string{"main", "backup"} {
					if line, exists := lineMap[lineName]; exists {
						addRealOriginURL(line.FLV)
						addAudioTierURL(line.FLV)
					}
				}
				continue
			}
			spec, optBitrateBps, ok := resolveLiveTierSpec(lowerTier, qualOpts)
			if !ok {
				continue
			}

			// Group main + backup lines first, then any extra named lines deterministically.
			lineOrder := []string{"main", "backup"}
			extraLines := make([]string, 0, len(lineMap))
			for ln := range lineMap {
				if ln != "main" && ln != "backup" {
					extraLines = append(extraLines, ln)
				}
			}
			sort.Strings(extraLines)
			lineOrder = append(lineOrder, extraLines...)

			var urls []string
			codec := ""
			var bitrateBps int64
			var width, height int
			tierHasHLS := false
			for _, lineName := range lineOrder {
				line, exists := lineMap[lineName]
				if !exists {
					continue
				}
				if !appendOnlyToExisting && strings.TrimSpace(line.HLS) != "" && !isAudioOnlyStreamURL(line.HLS) {
					sawHLSURL = true
					tierHasHLS = true
				}
				if strings.TrimSpace(line.HLS) != "" {
					hlsCodec, _ := parseSDKParamsCodecAndBitrate(line.SDKParams)
					addHLSForTier(spec, line.HLS, hlsCodec)
				}
				if uStr, valid := checkURL(line.FLV); valid {
					urls = append(urls, uStr)
					if codec == "" || bitrateBps == 0 || width == 0 {
						cName, br := parseSDKParamsCodecAndBitrate(line.SDKParams)
						if codec == "" {
							codec = cName
						}
						if bitrateBps == 0 {
							bitrateBps = br
						}
						if width == 0 {
							width, height = parseSDKParamsResolution(line.SDKParams)
						}
					}
				}
			}
			urls = dedupStrings(urls)
			if len(urls) > 0 {
				if appendOnlyToExisting {
					explicitCodec := codec
					if explicitCodec == "" && inferLiveURLCodec(urls[0]) == "hevc" {
						explicitCodec = "hevc"
					}
					added += mergeBackupURLsForTier(spec, explicitCodec, urls)
					continue
				}
				if codec == "" {
					codec = inferLiveURLCodec(urls[0])
				}
				if bitrateBps == 0 && optBitrateBps > 0 {
					bitrateBps = optBitrateBps
				}
				if width == 0 {
					if opt, hasOpt := qualOpts[lowerTier]; hasOpt {
						width, height = parseLiveResolution(opt.Resolution)
					}
				}
				candidates = append(candidates, flvTierCandidate{
					tier:          spec,
					codec:         codec,
					optBitrateBps: optBitrateBps,
					bitrateBps:    bitrateBps,
					width:         width,
					height:        height,
					urls:          urls,
				})
				recordFLVCovered(spec)
				added++
			} else if tierHasHLS {
				recordHLSOnlyTier(spec, false)
			}
		}
		return added
	}

	// 1. Parse live_core_sdk_data.pull_data.stream_data (double-escaped JSON).
	if s.LiveCoreSDK != nil && s.LiveCoreSDK.PullData != nil {
		collectPullData(s.LiveCoreSDK.PullData, false)
	}

	// 1b. Parse stream_url.pull_datas: when primary pull_data yielded no FLV candidates,
	// use the first pull_datas entry with FLV tiers; when primary already yielded candidates,
	// append deduplicated matching-tier backup URLs from pull_datas for CDN failover.
	if len(s.PullDatas) > 0 {
		pdKeys := make([]string, 0, len(s.PullDatas))
		for k := range s.PullDatas {
			pdKeys = append(pdKeys, k)
		}
		sort.Strings(pdKeys)
		if len(candidates) == 0 {
			for _, k := range pdKeys {
				if collectPullData(s.PullDatas[k], false) > 0 {
					break
				}
			}
		} else {
			for _, k := range pdKeys {
				collectPullData(s.PullDatas[k], true)
			}
		}
	}

	// 2. Parse legacy flv_pull_url map: fallback when stream_data yielded no FLV candidates,
	// or append deduplicated matching-tier backup URLs to existing candidates for CDN failover.
	if len(s.FLVPullURL) > 0 {
		hasPrimaryCandidates := len(candidates) > 0
		flvKeys := make([]string, 0, len(s.FLVPullURL))
		for k := range s.FLVPullURL {
			flvKeys = append(flvKeys, k)
		}
		sort.Strings(flvKeys)
		for _, legacyKey := range flvKeys {
			rawURL := s.FLVPullURL[legacyKey]
			upperKey := strings.ToUpper(strings.TrimSpace(legacyKey))
			if upperKey == "AO" || upperKey == "AUDIO" {
				if !hasPrimaryCandidates {
					sawAudioOnlyURL = true
				}
				addRealOriginURL(rawURL)
				addAudioTierURL(rawURL)
				continue
			}
			spec, ok := matchLiveTierByLegacyKey(upperKey)
			if ok && len(collectedQualOpts) > 0 {
				if optSpec, _, optOK := resolveLiveTierSpec(spec.sdkKey, collectedQualOpts); optOK {
					spec = optSpec
				}
			}
			if !ok {
				spec, _, ok = resolveLiveTierSpec(strings.ToLower(upperKey), collectedQualOpts)
			}
			if !ok {
				continue
			}
			if uStr, valid := checkURL(rawURL); valid {
				if hasPrimaryCandidates {
					explicitCodec := ""
					if inferLiveURLCodec(uStr) == "hevc" {
						explicitCodec = "hevc"
					}
					mergeBackupURLsForTier(spec, explicitCodec, []string{uStr})
					continue
				}
				candidates = append(candidates, flvTierCandidate{
					tier:  spec,
					codec: inferLiveURLCodec(uStr),
					urls:  []string{uStr},
				})
				recordFLVCovered(spec)
			}
		}
	}

	if len(s.HLSPullURLMap) > 0 || strings.TrimSpace(s.HLSPullURL) != "" {
		hlsKeys := make([]string, 0, len(s.HLSPullURLMap))
		for k := range s.HLSPullURLMap {
			hlsKeys = append(hlsKeys, k)
		}
		sort.Strings(hlsKeys)
		for _, k := range hlsKeys {
			u := s.HLSPullURLMap[k]
			if strings.TrimSpace(u) == "" || isAudioOnlyStreamURL(u) {
				continue
			}
			sawHLSURL = true
			upperKey := strings.ToUpper(strings.TrimSpace(k))
			if upperKey == "AO" || upperKey == "AUDIO" {
				continue
			}
			spec, ok := matchLiveTierByLegacyKey(upperKey)
			if ok && len(collectedQualOpts) > 0 {
				if optSpec, _, optOK := resolveLiveTierSpec(spec.sdkKey, collectedQualOpts); optOK {
					spec = optSpec
				}
			}
			if !ok {
				spec, _, ok = resolveLiveTierSpec(strings.ToLower(upperKey), collectedQualOpts)
			}
			if ok {
				recordHLSOnlyTier(spec, true)
				addHLSForTier(spec, u, inferLiveURLCodec(u))
			}
		}
		if strings.TrimSpace(s.HLSPullURL) != "" && !isAudioOnlyStreamURL(s.HLSPullURL) {
			sawHLSURL = true
		}
	}

	audioURLs := dedupStrings(append(append([]string(nil), aoTierURLs...), otherAudioURLs...))
	if audioOnlyRoom {
		if len(audioURLs) == 0 {
			return site.LiveStreamPlan{}, douyinNoAudioStreamError()
		}
		return douyinAudioOnlyPlan(audioURLs, mediaSpec), nil
	}
	if len(candidates) == 0 {
		if sawAudioOnlyURL && !sawHLSURL {
			if len(audioURLs) > 0 {
				return douyinAudioOnlyPlan(audioURLs, mediaSpec), nil
			}
			return site.LiveStreamPlan{}, douyinNoAudioStreamError()
		}
		if sawHLSURL {
			// HLS-only room: record the best HLS (MPEG-TS) tier instead (LOOP-008).
			if len(hlsTiers) == 0 && strings.TrimSpace(s.HLSPullURL) != "" {
				addHLSForTier(liveQualityTierSpec{label: "直播流", rank: 1}, s.HLSPullURL, inferLiveURLCodec(s.HLSPullURL))
			}
			if len(hlsTiers) > 0 {
				bestHLS := hlsTiers[0]
				for _, h := range hlsTiers[1:] {
					if h.tier.rank > bestHLS.tier.rank {
						bestHLS = h
					}
				}
				return site.LiveStreamPlan{
					Site:        site.Douyin,
					Transport:   site.LiveTransportHLSTS,
					Protocol:    "http_hls",
					Format:      "m3u8",
					Codec:       bestHLS.codec,
					Quality:     bestHLS.tier.qualityID,
					QualityName: bestHLS.tier.label,
					URLs:        bestHLS.urls,
					Media:       mediaSpec,
				}, nil
			}
			return site.LiveStreamPlan{}, &site.Error{
				Site:        site.Douyin,
				Kind:        site.ErrKindUnavailable,
				Unsupported: true,
				Message:     "该直播间的 HLS 流地址不可用，暂不支持录制",
			}
		}
		return site.LiveStreamPlan{}, &site.Error{
			Site:    site.Douyin,
			Kind:    site.ErrKindUnavailable,
			Message: "未找到可用的抖音 HTTP-FLV 直播流地址",
		}
	}

	sort.SliceStable(candidates, func(i, j int) bool {
		if candidates[i].tier.rank != candidates[j].tier.rank {
			return candidates[i].tier.rank > candidates[j].tier.rank
		}
		if candidates[i].optBitrateBps != candidates[j].optBitrateBps {
			return candidates[i].optBitrateBps > candidates[j].optBitrateBps
		}
		iPref := candidates[i].codec == prefCodec
		jPref := candidates[j].codec == prefCodec
		if iPref != jPref {
			return iPref
		}
		return candidates[i].bitrateBps > candidates[j].bitrateBps
	})

	best := candidates[0]
	var bestHLSOnlyTier *liveQualityTierSpec
	for _, entry := range hlsOnlySpecs {
		spec := entry.tier
		if sdk := strings.ToLower(strings.TrimSpace(spec.sdkKey)); sdk != "" && flvCoveredSDK[sdk] {
			continue
		}
		if entry.fromLegacyMap {
			if leg := strings.ToUpper(strings.TrimSpace(spec.legacyKey)); leg != "" && flvCoveredLegacy[leg] {
				continue
			}
		}
		if bestHLSOnlyTier == nil || spec.rank > bestHLSOnlyTier.rank {
			cp := spec
			bestHLSOnlyTier = &cp
		}
	}
	downgradeHint := ""
	if bestHLSOnlyTier != nil && bestHLSOnlyTier.rank > best.tier.rank {
		downgradeHint = fmt.Sprintf("该直播间最高档位（%s）仅提供 HLS 流，当前已降级录制 HTTP-FLV（%s）", bestHLSOnlyTier.label, best.tier.label)
	}
	var hlsBackup []string
	for _, h := range hlsTiers {
		if sameLiveTier(h.tier, best.tier) {
			hlsBackup = append([]string(nil), h.urls...)
			break
		}
	}
	var realOrigin *site.LiveStreamCandidate
	if roURLs := excludeStrings(dedupStrings(realOriginURLs), best.urls); len(roURLs) > 0 {
		realOrigin = &site.LiveStreamCandidate{
			Quality:     douyinRealOriginQualityID,
			QualityName: douyinRealOriginLabel,
			URLs:        roURLs,
		}
	}
	return site.LiveStreamPlan{
		Site:          site.Douyin,
		Transport:     site.LiveTransportHTTPFLV,
		Protocol:      "http_stream",
		Format:        "flv",
		Codec:         best.codec,
		Quality:       best.tier.qualityID,
		QualityName:   best.tier.label,
		BitrateBps:    best.bitrateBps,
		DowngradeHint: downgradeHint,
		URLs:          best.urls,
		Media:         mediaSpec,
		NominalWidth:  best.width,
		NominalHeight: best.height,
		RealOrigin:    realOrigin,
		HLSURLs:       hlsBackup,
	}, nil
}

func buildLiveQualityOptionMap(pd *rawLivePullData) map[string]rawLiveQualityOption {
	if pd == nil || pd.Options == nil {
		return nil
	}
	out := make(map[string]rawLiveQualityOption, len(pd.Options.Qualities)+1)
	if pd.Options.DefaultQuality != nil {
		k := strings.ToLower(strings.TrimSpace(pd.Options.DefaultQuality.SDKKey))
		if k != "" {
			out[k] = *pd.Options.DefaultQuality
		}
	}
	for _, q := range pd.Options.Qualities {
		k := strings.ToLower(strings.TrimSpace(q.SDKKey))
		if k != "" {
			out[k] = q
		}
	}
	return out
}

func normalizeLiveOptionBitrateBps(raw json.Number) int64 {
	v, err := raw.Int64()
	if err != nil || v <= 0 {
		return 0
	}
	// Douyin pull_data.options.qualities.v_bit_rate is frequently reported in kbps (e.g. 4000, 8000).
	if v < 100_000 {
		return v * 1000
	}
	return v
}

func resolveLiveTierSpec(lowerTier string, qualOpts map[string]rawLiveQualityOption) (liveQualityTierSpec, int64, bool) {
	lowerTier = strings.ToLower(strings.TrimSpace(lowerTier))
	if lowerTier == "" || lowerTier == "ao" || lowerTier == "audio" {
		return liveQualityTierSpec{}, 0, false
	}

	spec, matched := matchLiveTierBySDKKey(lowerTier)
	if !matched {
		switch {
		case lowerTier == "or4" || strings.HasPrefix(lowerTier, "origin_") || strings.HasPrefix(lowerTier, "origin"):
			spec = liveQualityTierSpec{sdkKey: lowerTier, legacyKey: "ORIGIN", qualityID: 10000, label: "原画", rank: 500}
			if strings.Contains(lowerTier, "60") || strings.Contains(lowerTier, "4k") || strings.Contains(lowerTier, "hdr") {
				spec.rank = 510
			}
			matched = true
		case strings.HasPrefix(lowerTier, "uhd_") || lowerTier == "full_hd1" || lowerTier == "fhd":
			spec = liveQualityTierSpec{sdkKey: lowerTier, legacyKey: "FULL_HD1", qualityID: 400, label: "蓝光", rank: 400}
			if strings.Contains(lowerTier, "60") || strings.Contains(lowerTier, "hdr") {
				spec.rank = 410
			}
			matched = true
		case strings.HasPrefix(lowerTier, "hd_") || lowerTier == "hd1":
			spec = liveQualityTierSpec{sdkKey: lowerTier, legacyKey: "HD1", qualityID: 300, label: "超清", rank: 300}
			if strings.Contains(lowerTier, "60") {
				spec.rank = 310
			}
			matched = true
		case strings.HasPrefix(lowerTier, "sd_") || lowerTier == "sd1":
			spec = liveQualityTierSpec{sdkKey: lowerTier, legacyKey: "SD1", qualityID: 200, label: "高清", rank: 200}
			if strings.Contains(lowerTier, "60") {
				spec.rank = 210
			}
			matched = true
		case strings.HasPrefix(lowerTier, "ld_") || lowerTier == "sd2":
			spec = liveQualityTierSpec{sdkKey: lowerTier, legacyKey: "SD2", qualityID: 150, label: "标清", rank: 100}
			if strings.Contains(lowerTier, "60") {
				spec.rank = 110
			}
			matched = true
		}
	}

	var optBitrateBps int64
	if opt, hasOpt := qualOpts[lowerTier]; hasOpt {
		optBitrateBps = normalizeLiveOptionBitrateBps(opt.VBitRate)
		if !matched {
			spec = liveQualityTierSpec{
				sdkKey: lowerTier,
				label:  firstNonEmpty(opt.Name, lowerTier),
			}
			matched = true
		} else if name := strings.TrimSpace(opt.Name); name != "" && lowerTier != "origin" {
			spec.label = name
		}
		if opt.Level > 0 {
			spec.rank = opt.Level * 100
			if opt.FPS >= 60 || strings.Contains(lowerTier, "60") {
				spec.rank += 10
			}
		}
		if spec.qualityID == 0 {
			switch {
			case opt.Level >= 5:
				spec.qualityID = 10000
			case opt.Level == 4:
				spec.qualityID = 400
			case opt.Level == 3:
				spec.qualityID = 300
			case opt.Level == 2:
				spec.qualityID = 200
			case opt.Level == 1:
				spec.qualityID = 150
			default:
				spec.qualityID = 300
			}
		}
	}

	return spec, optBitrateBps, matched
}

// isRoomAudioOnly determines whether a live room is an audio/radio-only broadcast.
// Per douyin.md §8.2, web/enter sets outer data.room_status == 1 for voice/radio broadcasts
// (0 = video live, 2 = offline; data.enter_mode == 1 is an entry-routing flag and MUST NOT
// mark a room_status == 0 video room as audio-only). In reflow/info and embedded room_data
// (outerRoomStatus < 0), room.live_type_audio == true or pure-audio stream_url (only_audio=1)
// indicates an audio-only room; live_room_mode == 2 is only used when no non-audio video stream exists.
func isRoomAudioOnly(outerRoomStatus int, rm *rawLiveRoomNode) bool {
	if outerRoomStatus == 1 {
		return true
	}
	if rm == nil {
		return false
	}
	if rm.LiveTypeAudio {
		return true
	}
	if rm.StreamURL != nil {
		return isStreamNodePureAudio(rm.StreamURL)
	}
	return rm.LiveRoomMode == 2
}

func isStreamNodePureAudio(s *rawLiveStreamURL) bool {
	if s == nil {
		return false
	}
	totalNonEmpty := 0
	nonAudioCount := 0

	check := func(raw string, isAudioKey bool) {
		if strings.TrimSpace(raw) == "" {
			return
		}
		totalNonEmpty++
		if !isAudioKey && !isAudioOnlyStreamURL(raw) {
			nonAudioCount++
		}
	}

	inspectPullData := func(pd *rawLivePullData) {
		if pd == nil || strings.TrimSpace(pd.StreamData) == "" {
			return
		}
		var sd rawSDKStreamData
		if json.Unmarshal([]byte(pd.StreamData), &sd) == nil {
			for tierKey, lineMap := range sd.Data {
				lt := strings.ToLower(strings.TrimSpace(tierKey))
				isAO := lt == "ao" || lt == "audio"
				for _, line := range lineMap {
					check(line.FLV, isAO)
					check(line.HLS, isAO)
				}
			}
		}
	}
	if s.LiveCoreSDK != nil {
		inspectPullData(s.LiveCoreSDK.PullData)
	}
	if len(s.PullDatas) > 0 {
		pdKeys := make([]string, 0, len(s.PullDatas))
		for k := range s.PullDatas {
			pdKeys = append(pdKeys, k)
		}
		sort.Strings(pdKeys)
		for _, k := range pdKeys {
			inspectPullData(s.PullDatas[k])
		}
	}
	for k, v := range s.FLVPullURL {
		uk := strings.ToUpper(strings.TrimSpace(k))
		check(v, uk == "AO" || uk == "AUDIO")
	}
	for k, v := range s.HLSPullURLMap {
		uk := strings.ToUpper(strings.TrimSpace(k))
		check(v, uk == "AO" || uk == "AUDIO")
	}
	check(s.HLSPullURL, false)

	return totalNonEmpty > 0 && nonAudioCount == 0
}

func isAudioOnlyStreamURL(raw string) bool {
	lower := strings.ToLower(raw)
	return strings.Contains(lower, "only_audio=1")
}

func matchLiveTierBySDKKey(key string) (liveQualityTierSpec, bool) {
	for _, spec := range douyinLiveTiers {
		if spec.sdkKey == key {
			return spec, true
		}
	}
	return liveQualityTierSpec{}, false
}

func matchLiveTierByLegacyKey(key string) (liveQualityTierSpec, bool) {
	if key == "LD" {
		return douyinLiveTiers[len(douyinLiveTiers)-1], true
	}
	for _, spec := range douyinLiveTiers {
		if spec.legacyKey == key {
			return spec, true
		}
	}
	return liveQualityTierSpec{}, false
}

func parseSDKParamsCodecAndBitrate(raw string) (string, int64) {
	if strings.TrimSpace(raw) == "" {
		return "", 0
	}
	var sp struct {
		VCodec   string      `json:"VCodec"`
		VBitrate json.Number `json:"vbitrate"`
	}
	if json.Unmarshal([]byte(raw), &sp) == nil {
		var bitrate int64
		if v, err := sp.VBitrate.Int64(); err == nil && v > 0 {
			bitrate = v
		}
		vc := strings.ToLower(strings.TrimSpace(sp.VCodec))
		if strings.Contains(vc, "265") || strings.Contains(vc, "hevc") || strings.Contains(vc, "bytevc1") {
			return "hevc", bitrate
		}
		if strings.Contains(vc, "264") || strings.Contains(vc, "avc") {
			return "avc", bitrate
		}
		return "", bitrate
	}
	return "", 0
}

func inferLiveURLCodec(raw string) string {
	u, err := url.Parse(raw)
	if err == nil {
		lower := strings.ToLower(u.Path + "?" + u.RawQuery)
		if strings.Contains(lower, "265") || strings.Contains(lower, "hevc") || strings.Contains(lower, "bytevc1") {
			return "hevc"
		}
	}
	return "avc"
}

func preferredCodecFromOrder(order []string) string {
	for _, c := range order {
		lc := strings.ToLower(strings.TrimSpace(c))
		switch lc {
		case "hevc", "h265", "hev1", "hvc1":
			return "hevc"
		case "avc", "h264", "avc1":
			return "avc"
		}
	}
	return "avc"
}

func pickLiveOwnerAvatar(o *rawLiveOwnerNode, allowLocalhost bool) string {
	if o == nil {
		return ""
	}
	for _, box := range []*rawURLContainer{o.AvatarLarge, o.AvatarThumb} {
		if box == nil {
			continue
		}
		if list := filterNoteImageURLs(box.URLList, allowLocalhost); len(list) > 0 {
			return list[0]
		}
	}
	return ""
}

func firstNonZeroInt64(vals ...int64) int64 {
	for _, v := range vals {
		if v != 0 {
			return v
		}
	}
	return 0
}
