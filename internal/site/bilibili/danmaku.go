package bilibili

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"github.com/chialecode/trace/internal/site"
	"google.golang.org/protobuf/encoding/protowire"
)

// DanmakuElem represents a single Bilibili danmaku item decoded from DmSegMobileReply.
type DanmakuElem struct {
	ID       int64  `json:"id"`
	Progress int32  `json:"progress"` // milliseconds
	Mode     int32  `json:"mode"`
	Fontsize int32  `json:"fontsize"`
	Color    uint32 `json:"color"`
	MidHash  string `json:"midHash"`
	Content  string `json:"content"`
	Ctime    int64  `json:"ctime"`
	Weight   int32  `json:"weight"`
	Action   string `json:"action,omitempty"`
	Pool     int32  `json:"pool"`
	IDStr    string `json:"idStr"`
	Attr     int32  `json:"attr,omitempty"`
}

// DanmakuOptions configures optional metadata for fetching Bilibili danmaku segments.
type DanmakuOptions struct {
	BVID string // optional video BVID used for Referer header
	AID  int64  // optional aid passed as pid query parameter (docs/research/bilibili.md §18)
}

// DanmakuXML fetches all 6-minute protobuf danmaku segments for cid, deduplicates by idStr,
// sorts by progress ascending, and returns standard Bilibili XML bytes.
func (c *Client) DanmakuXML(ctx context.Context, cid int64, durationSec int, bvid ...string) ([]byte, error) {
	var opts DanmakuOptions
	if len(bvid) > 0 {
		opts.BVID = strings.TrimSpace(bvid[0])
	}
	return c.DanmakuXMLWithOptions(ctx, cid, durationSec, opts)
}

// DanmakuXMLWithOptions fetches all 6-minute protobuf danmaku segments for cid with optional
// BVID (Referer) and AID (pid). If unsigned /x/v2/dm/web/seg.so returns -352 (without v_voucher),
// it automatically falls back to WBI-signed /x/v2/dm/wbi/web/seg.so for the failing and remaining segments.
func (c *Client) DanmakuXMLWithOptions(ctx context.Context, cid int64, durationSec int, opts DanmakuOptions) ([]byte, error) {
	if err := c.RequireAuth("/x/v2/dm/web/seg.so"); err != nil {
		return nil, err
	}
	if cid <= 0 {
		return nil, &SiteError{
			Kind:    ErrKindBadRequest,
			Message: "获取弹幕需要有效的 cid",
		}
	}

	videoID := strings.TrimSpace(opts.BVID)
	segCount := 1
	if durationSec > 0 {
		segCount = (durationSec + 359) / 360
	}
	if segCount < 1 {
		segCount = 1
	}

	var all []DanmakuElem
	useWBI := c.shouldUseDanmakuWBI()
	for segIdx := 1; segIdx <= segCount; segIdx++ {
		q := url.Values{}
		q.Set("type", "1")
		q.Set("oid", strconv.FormatInt(cid, 10))
		if opts.AID > 0 {
			q.Set("pid", strconv.FormatInt(opts.AID, 10))
		}
		q.Set("segment_index", strconv.Itoa(segIdx))

		raw, safeEndpoint, done, nextWBI, err := c.fetchDanmakuSegment(ctx, q, videoID, segIdx, useWBI)
		useWBI = nextWBI
		if err != nil {
			return nil, err
		}
		if done {
			break
		}

		elems, err := DecodeDmSegMobileReply(raw)
		if err != nil {
			return nil, &SiteError{
				Kind:     ErrKindSchemaChanged,
				Endpoint: safeEndpoint,
				Message:  "解析弹幕 protobuf 分片失败",
				Err:      err,
			}
		}
		all = append(all, elems...)
	}

	return FormatDanmakuXML(cid, all), nil
}

func isRetryableWBI352(err error) bool {
	var se *SiteError
	return errors.As(err, &se) && se.Code == -352 && !strings.Contains(se.Message, "v_voucher")
}

func (c *Client) fetchDanmakuSegment(ctx context.Context, q url.Values, videoID string, segIdx int, useWBI bool) ([]byte, string, bool, bool, error) {
	reqOpts := apiRequestOptions{
		referer: c.videoReferer(videoID),
		kind:    reqKindBinary,
	}

	if !useWBI {
		fullURL := strings.TrimRight(c.endpoints.APIBase, "/") + "/x/v2/dm/web/seg.so?" + q.Encode()
		safeEndpoint := site.SanitizeEndpoint(fullURL)
		resp, raw, err := c.doAPIRequestWithOptions(ctx, http.MethodGet, fullURL, nil, "", true, reqOpts)
		if err != nil {
			if segIdx > 1 && resp != nil && resp.StatusCode == http.StatusNotFound {
				return nil, safeEndpoint, true, false, nil
			}
			c.ReportAutomaticError(ctx, err)
			return nil, safeEndpoint, false, false, err
		}
		if len(raw) == 0 {
			return nil, safeEndpoint, true, false, nil
		}
		if raw[0] == '{' && bytes.Contains(raw, []byte(`"code"`)) {
			if _, envErr := c.decodeBiliEnvelope(raw, safeEndpoint, true); envErr != nil {
				if isRetryableWBI352(envErr) {
					// Remember WBI requirement on Client so subsequent videos go WBI-first
					// instead of hitting a guaranteed -352 on every video's segment 1.
					c.markDanmakuUseWBI()
					wbiRaw, wbiEndpoint, wbiDone, wbiErr := c.fetchDanmakuSegmentWBI(ctx, q, reqOpts, segIdx)
					return wbiRaw, wbiEndpoint, wbiDone, true, wbiErr
				}
				c.ReportAutomaticError(ctx, envErr)
				return nil, safeEndpoint, false, false, envErr
			}
			return nil, safeEndpoint, false, false, &SiteError{
				Kind:     ErrKindUnavailable,
				Endpoint: safeEndpoint,
				Message:  "弹幕接口返回错误响应",
			}
		}
		return raw, safeEndpoint, false, false, nil
	}

	raw, safeEndpoint, done, err := c.fetchDanmakuSegmentWBI(ctx, q, reqOpts, segIdx)
	return raw, safeEndpoint, done, true, err
}

func (c *Client) fetchDanmakuSegmentWBI(ctx context.Context, baseParams url.Values, reqOpts apiRequestOptions, segIdx int) ([]byte, string, bool, error) {
	wq := make(url.Values, len(baseParams)+1)
	for k, vals := range baseParams {
		wq[k] = append([]string(nil), vals...)
	}
	wq.Set("web_location", "1315873")

	// Obtain WBI key outside the request retry helper so a nav error (e.g. -352,
	// 412, or v_voucher) stops immediately without retrying nav or double-reporting
	// to the automatic breaker (fetchNav already reports its own error).
	mixin, fromCache, keyAge, err := c.ensureMixinKeyWithAge(ctx, false)
	if err != nil {
		return nil, "/x/web-interface/nav", false, err
	}

	doRequest := func(key string) ([]byte, string, bool, error) {
		signed := SignWBIParams(wq, key, c.nowFunc().Unix())
		fullURL := strings.TrimRight(c.endpoints.APIBase, "/") + "/x/v2/dm/wbi/web/seg.so?" + EncodeWBIQuery(signed)
		safeEndpoint := site.SanitizeEndpoint(fullURL)

		resp, raw, reqErr := c.doAPIRequestWithOptions(ctx, http.MethodGet, fullURL, nil, "", true, reqOpts)
		if reqErr != nil {
			if segIdx > 1 && resp != nil && resp.StatusCode == http.StatusNotFound {
				return nil, safeEndpoint, true, nil
			}
			return nil, safeEndpoint, false, reqErr
		}
		if len(raw) == 0 {
			return nil, safeEndpoint, true, nil
		}
		if raw[0] == '{' && bytes.Contains(raw, []byte(`"code"`)) {
			if _, envErr := c.decodeBiliEnvelope(raw, safeEndpoint, true); envErr != nil {
				return nil, safeEndpoint, false, envErr
			}
			return nil, safeEndpoint, false, &SiteError{
				Kind:     ErrKindUnavailable,
				Endpoint: safeEndpoint,
				Message:  "弹幕接口返回错误响应",
			}
		}
		return raw, safeEndpoint, false, nil
	}

	raw, safeEndpoint, done, err := doRequest(mixin)
	if err == nil {
		return raw, safeEndpoint, done, nil
	}
	// Only refresh nav and retry once when wbi/web/seg.so itself returned a retryable -352
	// AND the first attempt used a cached WBI key older than wbiRetryMinKeyAge (60s).
	if isRetryableWBI352(err) && fromCache && keyAge > wbiRetryMinKeyAge {
		mixin2, rErr := c.ensureMixinKey(ctx, true)
		if rErr != nil {
			// fetchNav already reported risk_control / rate_limited errors.
			if kind := KindOf(rErr); kind != ErrKindRiskControl && kind != ErrKindRateLimited {
				c.ReportAutomaticError(ctx, err)
				return nil, safeEndpoint, false, err
			}
			return nil, "/x/web-interface/nav", false, rErr
		}
		raw2, ep2, done2, err2 := doRequest(mixin2)
		if err2 != nil {
			c.ReportAutomaticError(ctx, err2)
			return nil, ep2, false, err2
		}
		return raw2, ep2, done2, nil
	}
	c.ReportAutomaticError(ctx, err)
	return nil, safeEndpoint, false, err
}

// DecodeDmSegMobileReply decodes a Bilibili DmSegMobileReply protobuf payload using protowire.
func DecodeDmSegMobileReply(b []byte) ([]DanmakuElem, error) {
	var elems []DanmakuElem
	for len(b) > 0 {
		num, wtype, n := protowire.ConsumeTag(b)
		if n < 0 {
			return nil, protowire.ParseError(n)
		}
		b = b[n:]

		if num == 1 && wtype == protowire.BytesType {
			msgBytes, m := protowire.ConsumeBytes(b)
			if m < 0 {
				return nil, protowire.ParseError(m)
			}
			b = b[m:]
			elem, err := decodeDanmakuElem(msgBytes)
			if err != nil {
				return nil, err
			}
			elems = append(elems, elem)
		} else {
			m := protowire.ConsumeFieldValue(num, wtype, b)
			if m < 0 {
				return nil, protowire.ParseError(m)
			}
			b = b[m:]
		}
	}
	return elems, nil
}

func decodeDanmakuElem(b []byte) (DanmakuElem, error) {
	var e DanmakuElem
	e.Mode = 1
	e.Fontsize = 25
	e.Color = 0xFFFFFF
	for len(b) > 0 {
		num, wtype, n := protowire.ConsumeTag(b)
		if n < 0 {
			return e, protowire.ParseError(n)
		}
		b = b[n:]

		switch {
		case num == 1 && wtype == protowire.VarintType:
			v, m := protowire.ConsumeVarint(b)
			if m < 0 {
				return e, protowire.ParseError(m)
			}
			e.ID = int64(v)
			b = b[m:]
		case num == 2 && wtype == protowire.VarintType:
			v, m := protowire.ConsumeVarint(b)
			if m < 0 {
				return e, protowire.ParseError(m)
			}
			e.Progress = int32(v)
			b = b[m:]
		case num == 3 && wtype == protowire.VarintType:
			v, m := protowire.ConsumeVarint(b)
			if m < 0 {
				return e, protowire.ParseError(m)
			}
			e.Mode = int32(v)
			b = b[m:]
		case num == 4 && wtype == protowire.VarintType:
			v, m := protowire.ConsumeVarint(b)
			if m < 0 {
				return e, protowire.ParseError(m)
			}
			e.Fontsize = int32(v)
			b = b[m:]
		case num == 5 && wtype == protowire.VarintType:
			v, m := protowire.ConsumeVarint(b)
			if m < 0 {
				return e, protowire.ParseError(m)
			}
			e.Color = uint32(v)
			b = b[m:]
		case num == 6 && wtype == protowire.BytesType:
			v, m := protowire.ConsumeString(b)
			if m < 0 {
				return e, protowire.ParseError(m)
			}
			e.MidHash = v
			b = b[m:]
		case num == 7 && wtype == protowire.BytesType:
			v, m := protowire.ConsumeString(b)
			if m < 0 {
				return e, protowire.ParseError(m)
			}
			e.Content = v
			b = b[m:]
		case num == 8 && wtype == protowire.VarintType:
			v, m := protowire.ConsumeVarint(b)
			if m < 0 {
				return e, protowire.ParseError(m)
			}
			e.Ctime = int64(v)
			b = b[m:]
		case num == 9 && wtype == protowire.VarintType:
			v, m := protowire.ConsumeVarint(b)
			if m < 0 {
				return e, protowire.ParseError(m)
			}
			e.Weight = int32(v)
			b = b[m:]
		case num == 10 && wtype == protowire.BytesType:
			v, m := protowire.ConsumeString(b)
			if m < 0 {
				return e, protowire.ParseError(m)
			}
			e.Action = v
			b = b[m:]
		case num == 11 && wtype == protowire.VarintType:
			v, m := protowire.ConsumeVarint(b)
			if m < 0 {
				return e, protowire.ParseError(m)
			}
			e.Pool = int32(v)
			b = b[m:]
		case num == 12 && wtype == protowire.BytesType:
			v, m := protowire.ConsumeString(b)
			if m < 0 {
				return e, protowire.ParseError(m)
			}
			e.IDStr = v
			b = b[m:]
		case num == 13 && wtype == protowire.VarintType:
			v, m := protowire.ConsumeVarint(b)
			if m < 0 {
				return e, protowire.ParseError(m)
			}
			e.Attr = int32(v)
			b = b[m:]
		default:
			m := protowire.ConsumeFieldValue(num, wtype, b)
			if m < 0 {
				return e, protowire.ParseError(m)
			}
			b = b[m:]
		}
	}
	if e.IDStr == "" && e.ID != 0 {
		e.IDStr = strconv.FormatInt(e.ID, 10)
	}
	return e, nil
}

// EncodeDmSegMobileReply encodes DanmakuElem items into a DmSegMobileReply protobuf payload (used by tests/fixtures).
func EncodeDmSegMobileReply(elems []DanmakuElem) []byte {
	var out []byte
	for _, e := range elems {
		var msg []byte
		msg = protowire.AppendTag(msg, 1, protowire.VarintType)
		msg = protowire.AppendVarint(msg, uint64(e.ID))
		msg = protowire.AppendTag(msg, 2, protowire.VarintType)
		msg = protowire.AppendVarint(msg, uint64(e.Progress))
		msg = protowire.AppendTag(msg, 3, protowire.VarintType)
		msg = protowire.AppendVarint(msg, uint64(e.Mode))
		msg = protowire.AppendTag(msg, 4, protowire.VarintType)
		msg = protowire.AppendVarint(msg, uint64(e.Fontsize))
		msg = protowire.AppendTag(msg, 5, protowire.VarintType)
		msg = protowire.AppendVarint(msg, uint64(e.Color))
		msg = protowire.AppendTag(msg, 6, protowire.BytesType)
		msg = protowire.AppendString(msg, e.MidHash)
		msg = protowire.AppendTag(msg, 7, protowire.BytesType)
		msg = protowire.AppendString(msg, e.Content)
		msg = protowire.AppendTag(msg, 8, protowire.VarintType)
		msg = protowire.AppendVarint(msg, uint64(e.Ctime))
		msg = protowire.AppendTag(msg, 9, protowire.VarintType)
		msg = protowire.AppendVarint(msg, uint64(e.Weight))
		msg = protowire.AppendTag(msg, 11, protowire.VarintType)
		msg = protowire.AppendVarint(msg, uint64(e.Pool))
		idStr := e.IDStr
		if idStr == "" && e.ID != 0 {
			idStr = strconv.FormatInt(e.ID, 10)
		}
		msg = protowire.AppendTag(msg, 12, protowire.BytesType)
		msg = protowire.AppendString(msg, idStr)

		out = protowire.AppendTag(out, 1, protowire.BytesType)
		out = protowire.AppendBytes(out, msg)
	}
	return out
}

// FormatDanmakuXML deduplicates danmaku elements by idStr, sorts by progress ascending, and formats Bilibili XML.
func FormatDanmakuXML(cid int64, elems []DanmakuElem) []byte {
	seen := make(map[string]bool, len(elems))
	dedup := make([]DanmakuElem, 0, len(elems))
	for _, e := range elems {
		key := e.IDStr
		if key == "" && e.ID != 0 {
			key = strconv.FormatInt(e.ID, 10)
		}
		if key != "" {
			if seen[key] {
				continue
			}
			seen[key] = true
		}
		e.IDStr = key
		dedup = append(dedup, e)
	}

	sort.SliceStable(dedup, func(i, j int) bool {
		if dedup[i].Progress != dedup[j].Progress {
			return dedup[i].Progress < dedup[j].Progress
		}
		return dedup[i].IDStr < dedup[j].IDStr
	})

	var buf bytes.Buffer
	buf.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n")
	buf.WriteString("<i>\n")
	buf.WriteString("<chatserver>chat.bilibili.com</chatserver>\n")
	buf.WriteString(fmt.Sprintf("<chatid>%d</chatid>\n", cid))
	buf.WriteString("<mission>0</mission>\n")
	buf.WriteString("<maxlimit>3000</maxlimit>\n")
	buf.WriteString("<state>0</state>\n")
	buf.WriteString("<real_name>0</real_name>\n")
	buf.WriteString("<source>k-v</source>\n")

	for _, e := range dedup {
		sec := float64(e.Progress) / 1000.0
		mode := e.Mode
		if mode == 0 {
			mode = 1
		}
		fontsize := e.Fontsize
		if fontsize == 0 {
			fontsize = 25
		}
		color := e.Color
		if color == 0 {
			color = 16777215
		}
		pAttr := fmt.Sprintf("%.5f,%d,%d,%d,%d,%d,%s,%s",
			sec, mode, fontsize, color, e.Ctime, e.Pool, e.MidHash, e.IDStr)
		buf.WriteString(`<d p="`)
		_ = xml.EscapeText(&buf, []byte(pAttr))
		buf.WriteString(`">`)
		_ = xml.EscapeText(&buf, []byte(sanitizeXMLChars(e.Content)))
		buf.WriteString("</d>\n")
	}
	buf.WriteString("</i>\n")
	return buf.Bytes()
}

func sanitizeXMLChars(s string) string {
	return strings.Map(func(r rune) rune {
		if r == 0x09 || r == 0x0A || r == 0x0D ||
			(r >= 0x20 && r <= 0xD7FF) ||
			(r >= 0xE000 && r <= 0xFFFD) ||
			(r >= 0x10000 && r <= 0x10FFFF) {
			return r
		}
		return -1
	}, s)
}
