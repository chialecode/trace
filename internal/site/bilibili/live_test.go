package bilibili

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/chialecode/trace/internal/site"
)

func TestLivePlayInfoHTTPFLVFallbackAndCDNOrdering(t *testing.T) {
	t.Parallel()
	client, _, _ := newTestLoggedClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/room/v1/Room/room_init":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"room_id":     9201,
					"uid":         10001,
					"live_status": 1,
					"live_time":   1700001000,
				},
			})
		case "/xlive/web-room/v2/index/getRoomPlayInfo":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"room_id":     9201,
					"uid":         10001,
					"live_status": 1,
					"playurl_info": map[string]any{
						"playurl": map[string]any{
							"g_qn_desc": []map[string]any{
								{"qn": 10000, "desc": "原画"},
							},
							"stream": []map[string]any{
								{
									"protocol_name": "http_stream",
									"format": []map[string]any{
										{
											"format_name": "flv",
											"codec": []map[string]any{
												{
													"codec_name": "hevc",
													"current_qn": 10000,
													"base_url":   "/live-bvc/stream_9201.flv",
													"url_info": []map[string]string{
														{"host": "https://xy123.mcdn.bilivideo.cn", "extra": "?tok=mcdn"},
														{"host": "https://cn-gdgz-fx-01.bilivideo.cn", "extra": "?tok=other"},
														{"host": "https://d1--cn-gotcha04.bilivideo.com", "extra": "?tok=official"},
													},
												},
											},
										},
									},
								},
							},
						},
					},
				},
			})
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
	}), -1)

	sel, err := client.LiveRoomPlayInfo(context.Background(), 9201, []string{"avc", "hevc"})
	if err != nil {
		t.Fatalf("LiveRoomPlayInfo FLV fallback: %v", err)
	}
	if sel.Protocol != "http_stream" || sel.Format != "flv" || sel.Codec != "hevc" || sel.Quality != 10000 || sel.QualityName != "原画" {
		t.Fatalf("unexpected FLV selection: %+v", sel)
	}
	if len(sel.URLs) != 3 {
		t.Fatalf("expected 2 official URLs followed by 1 deprioritized mcdn URL, got %v", sel.URLs)
	}
	if !strings.HasPrefix(sel.URLs[0], "https://cn-gdgz-fx-01.bilivideo.cn/") || !strings.HasPrefix(sel.URLs[1], "https://d1--cn-gotcha04.bilivideo.com/") || !strings.Contains(sel.URLs[2], ".mcdn.") {
		t.Fatalf("official CDN order should be preserved with mcdn moved to tail, got %v", sel.URLs)
	}

	adapter := NewAdapter(client)
	plan, err := adapter.SelectLiveStream(context.Background(), "10001", "9201", []string{"avc", "hevc"})
	if err != nil {
		t.Fatalf("Adapter.SelectLiveStream: %v", err)
	}
	if plan.Transport != site.LiveTransportHTTPFLV {
		t.Fatalf("expected LiveTransportHTTPFLV, got %q", plan.Transport)
	}
	req, _ := http.NewRequest(http.MethodGet, "https://d1--cn-gotcha04.bilivideo.com/live-bvc/stream_9201.flv", nil)
	req.Header.Set("Cookie", "SESSDATA=secret")
	plan.Media.ApplyHeaders(req)
	if plan.Media.Referer != "https://live.bilibili.com/" || plan.Media.Origin != "https://live.bilibili.com" || req.Header.Get("Cookie") != "" {
		t.Fatalf("unexpected live media transport spec/headers: spec=%+v headers=%+v", plan.Media, req.Header)
	}
}

func TestLivePlayInfoPrefersHLSFMP4OverHTTPFLV(t *testing.T) {
	t.Parallel()
	client, _, _ := newTestLoggedClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/room/v1/Room/room_init":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{"room_id": 9202, "uid": 10001, "live_status": 1, "live_time": 1700002000},
			})
		case "/xlive/web-room/v2/index/getRoomPlayInfo":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"room_id":     9202,
					"uid":         10001,
					"live_status": 1,
					"playurl_info": map[string]any{
						"playurl": map[string]any{
							"g_qn_desc": []map[string]any{
								{"qn": 10000, "desc": "原画"},
								{"qn": 400, "desc": "蓝光"},
							},
							"stream": []map[string]any{
								{
									"protocol_name": "http_stream",
									"format": []map[string]any{{
										"format_name": "flv",
										"codec": []map[string]any{{
											"codec_name": "hevc",
											"current_qn": 10000,
											"base_url":   "/live-bvc/9202.flv",
											"url_info":   []map[string]string{{"host": "https://d1--cn-gotcha04.bilivideo.com", "extra": "?tok=flv"}},
										}},
									}},
								},
								{
									"protocol_name": "http_hls",
									"format": []map[string]any{{
										"format_name": "fmp4",
										"codec": []map[string]any{{
											"codec_name": "avc",
											"current_qn": 10000,
											"base_url":   "/live-bvc/9202.m3u8",
											"url_info":   []map[string]string{{"host": "https://d1--cn-gotcha04.bilivideo.com", "extra": "?tok=hls"}},
										}},
									}},
								},
							},
						},
					},
				},
			})
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
	}), -1)

	sel, err := client.LiveRoomPlayInfo(context.Background(), 9202, []string{"hevc", "avc"})
	if err != nil {
		t.Fatalf("LiveRoomPlayInfo: %v", err)
	}
	if sel.Protocol != "http_hls" || sel.Format != "fmp4" {
		t.Fatalf("expected http_hls+fmp4 to beat http_stream+flv, got %+v", sel)
	}

	plan, err := NewAdapter(client).SelectLiveStream(context.Background(), "10001", "9202", []string{"hevc", "avc"})
	if err != nil {
		t.Fatalf("Adapter.SelectLiveStream: %v", err)
	}
	if plan.Transport != site.LiveTransportHLSFMP4 {
		t.Fatalf("expected LiveTransportHLSFMP4, got %q", plan.Transport)
	}
}

func TestLivePlayInfoRejectsUnsupportedFormatsAndKeepsMCDNOnlyFallback(t *testing.T) {
	t.Parallel()
	// 1. Unsupported HLS-TS only is still rejected.
	clientTS, _, _ := newTestLoggedClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"room_id":     9203,
				"uid":         10001,
				"live_status": 1,
				"playurl_info": map[string]any{
					"playurl": map[string]any{"stream": []map[string]any{{
						"protocol_name": "http_hls",
						"format": []map[string]any{{
							"format_name": "ts",
							"codec": []map[string]any{{
								"codec_name": "avc",
								"current_qn": 10000,
								"base_url":   "/live-bvc/9203.m3u8",
								"url_info":   []map[string]string{{"host": "https://d1--cn-gotcha04.bilivideo.com", "extra": "?tok=ts"}},
							}},
						}},
					}}},
				},
			},
		})
	}), -1)
	if _, err := clientTS.LiveRoomPlayInfo(context.Background(), 9203, []string{"avc", "hevc"}); err == nil || KindOf(err) != ErrKindUnavailable || !strings.Contains(err.Error(), "没有提供可录制的流格式") {
		t.Fatalf("expected unavailable error for hls ts only, got %v", err)
	}

	// 2. FLV with mcdn-only hosts is retained as last-resort fallback instead of failing.
	clientMCDN, _, _ := newTestLoggedClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"room_id":     9203,
				"uid":         10001,
				"live_status": 1,
				"playurl_info": map[string]any{
					"playurl": map[string]any{"stream": []map[string]any{{
						"protocol_name": "http_stream",
						"format": []map[string]any{{
							"format_name": "flv",
							"codec": []map[string]any{{
								"codec_name": "avc",
								"current_qn": 10000,
								"base_url":   "/live-bvc/9203.flv",
								"url_info":   []map[string]string{{"host": "https://xy1.mcdn.bilivideo.cn", "extra": "?tok=mcdn"}},
							}},
						}},
					}}},
				},
			},
		})
	}), -1)
	sel, err := clientMCDN.LiveRoomPlayInfo(context.Background(), 9203, []string{"avc", "hevc"})
	if err != nil {
		t.Fatalf("expected mcdn-only FLV stream to succeed as fallback, got %v", err)
	}
	if sel.Protocol != "http_stream" || sel.Format != "flv" || len(sel.URLs) != 1 || !strings.Contains(sel.URLs[0], ".mcdn.") {
		t.Fatalf("unexpected mcdn-only fallback selection: %+v", sel)
	}
}
