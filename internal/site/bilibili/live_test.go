package bilibili

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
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

func TestLivePlayInfoFiltersNonHTTPStreamHosts(t *testing.T) {
	t.Parallel()

	// 1. Higher-ranked http_hls/fmp4 candidate with ONLY bilipc:// / non-HTTP hosts
	// must NOT block fallback to a valid HTTPS http_stream/flv stream.
	t.Run("bilipc_only_hls_falls_back_to_https_flv", func(t *testing.T) {
		var playInfoCalls atomic.Int32
		client, _, _ := newTestLoggedClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			playInfoCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"room_id":     9210,
					"uid":         10001,
					"live_status": 1,
					"playurl_info": map[string]any{
						"playurl": map[string]any{
							"g_qn_desc": []map[string]any{{"qn": 10000, "desc": "原画"}},
							"stream": []map[string]any{
								{
									"protocol_name": "http_hls",
									"format": []map[string]any{{
										"format_name": "fmp4",
										"codec": []map[string]any{{
											"codec_name": "avc",
											"current_qn": 10000,
											"accept_qn":  []int{20000, 10000},
											"base_url":   "/live-bvc/9210.m3u8",
											"url_info": []map[string]string{
												{"host": "bilipc://p2p-edge.bilivideo.com", "extra": "?tok=bilipc"},
												{"host": "rtmp://rtmp-edge.bilivideo.com", "extra": "?tok=rtmp"},
												{"host": "https://user:pass@d1--cn-gotcha04.bilivideo.com", "extra": "?tok=cred"},
												{"host": "d1--cn-gotcha04.bilivideo.com", "extra": "?tok=noscheme"},
											},
										}},
									}},
								},
								{
									"protocol_name": "http_stream",
									"format": []map[string]any{{
										"format_name": "flv",
										"codec": []map[string]any{{
											"codec_name": "avc",
											"current_qn": 10000,
											"accept_qn":  []int{10000},
											"base_url":   "/live-bvc/9210.flv",
											"url_info": []map[string]string{
												{"host": "bilipc://p2p-flv.bilivideo.com", "extra": "?tok=drop"},
												{"host": "https://xy1.mcdn.bilivideo.cn", "extra": "?tok=mcdn"},
												{"host": "https://d1--cn-gotcha04.bilivideo.com", "extra": "?tok=official"},
												{"host": "http://cn-gdgz-ct-01.bilivideo.com", "extra": "?tok=http"},
											},
										}},
									}},
								},
							},
						},
					},
				},
			})
		}), -1)

		sel, err := client.LiveRoomPlayInfo(context.Background(), 9210, []string{"avc", "hevc"})
		if err != nil {
			t.Fatalf("LiveRoomPlayInfo failed: %v", err)
		}
		// Must not chase accept_qn=20000 from the bilipc://-only candidate.
		if got := playInfoCalls.Load(); got != 1 {
			t.Fatalf("getRoomPlayInfo calls = %d, want 1", got)
		}
		if sel.Protocol != "http_stream" || sel.Format != "flv" || sel.Codec != "avc" || sel.Quality != 10000 {
			t.Fatalf("expected fallback to http_stream/flv avc qn=10000, got %+v", sel)
		}
		if len(sel.URLs) != 3 {
			t.Fatalf("expected 3 HTTP(S) URLs with bilipc dropped, got %v", sel.URLs)
		}
		for _, u := range sel.URLs {
			if !strings.HasPrefix(u, "https://") && !strings.HasPrefix(u, "http://") {
				t.Fatalf("non-HTTP URL leaked into selection: %q", u)
			}
		}
		if !strings.HasPrefix(sel.URLs[0], "https://d1--cn-gotcha04.bilivideo.com/") ||
			!strings.HasPrefix(sel.URLs[1], "http://cn-gdgz-ct-01.bilivideo.com/") ||
			!strings.Contains(sel.URLs[2], ".mcdn.") {
			t.Fatalf("unexpected filtered CDN URL order: %v", sel.URLs)
		}
	})

	// 2. Higher-qn candidate with only bilipc:// hosts falls back to lower-qn valid HTTPS candidate.
	t.Run("bilipc_only_higher_qn_falls_back_to_lower_qn_https", func(t *testing.T) {
		client, _, _ := newTestLoggedClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"room_id":     9211,
					"uid":         10001,
					"live_status": 1,
					"playurl_info": map[string]any{
						"playurl": map[string]any{
							"g_qn_desc": []map[string]any{
								{"qn": 15000, "desc": "2K"},
								{"qn": 10000, "desc": "原画"},
							},
							"stream": []map[string]any{{
								"protocol_name": "http_hls",
								"format": []map[string]any{{
									"format_name": "fmp4",
									"codec": []map[string]any{
										{
											"codec_name": "hevc",
											"current_qn": 15000,
											"base_url":   "/live-bvc/9211_2k.m3u8",
											"url_info":   []map[string]string{{"host": "bilipc://p2p-2k.bilivideo.com", "extra": "?k=1"}},
										},
										{
											"codec_name": "avc",
											"current_qn": 10000,
											"base_url":   "/live-bvc/9211_10k.m3u8",
											"url_info":   []map[string]string{{"host": "https://d1--cn-gotcha04.bilivideo.com", "extra": "?k=2"}},
										},
									},
								}},
							}},
						},
					},
				},
			})
		}), -1)

		sel, err := client.LiveRoomPlayInfo(context.Background(), 9211, []string{"hevc", "avc"})
		if err != nil {
			t.Fatalf("LiveRoomPlayInfo failed: %v", err)
		}
		if sel.Quality != 10000 || sel.Codec != "avc" || len(sel.URLs) != 1 || !strings.HasPrefix(sel.URLs[0], "https://") {
			t.Fatalf("expected fallback to avc qn=10000 HTTPS stream, got %+v", sel)
		}
	})

	// 3. All candidates containing only non-HTTP custom schemes return ErrKindUnavailable.
	t.Run("all_bilipc_only_returns_unavailable", func(t *testing.T) {
		client, _, _ := newTestLoggedClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"room_id":     9212,
					"uid":         10001,
					"live_status": 1,
					"playurl_info": map[string]any{
						"playurl": map[string]any{
							"stream": []map[string]any{{
								"protocol_name": "http_hls",
								"format": []map[string]any{{
									"format_name": "fmp4",
									"codec": []map[string]any{{
										"codec_name": "avc",
										"current_qn": 10000,
										"base_url":   "/live-bvc/9212.m3u8",
										"url_info":   []map[string]string{{"host": "bilipc://p2p-only.bilivideo.com", "extra": "?k=1"}},
									}},
								}},
							}},
						},
					},
				},
			})
		}), -1)

		if _, err := client.LiveRoomPlayInfo(context.Background(), 9212, []string{"avc"}); !IsKind(err, ErrKindUnavailable) {
			t.Fatalf("expected ErrKindUnavailable for bilipc-only room, got %v", err)
		}
	})

	// 4. Follow-up accept_qn query returning only bilipc:// keeps initial valid HTTPS selection.
	t.Run("followup_bilipc_only_preserves_initial_https", func(t *testing.T) {
		client, _, _ := newTestLoggedClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			qn := r.URL.Query().Get("qn")
			host := "https://d1--cn-gotcha04.bilivideo.com"
			curQn := 10000
			if qn == "20000" {
				host = "bilipc://p2p-4k.bilivideo.com"
				curQn = 20000
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"room_id":     9213,
					"uid":         10001,
					"live_status": 1,
					"playurl_info": map[string]any{
						"playurl": map[string]any{
							"stream": []map[string]any{{
								"protocol_name": "http_hls",
								"format": []map[string]any{{
									"format_name": "fmp4",
									"codec": []map[string]any{{
										"codec_name": "avc",
										"current_qn": curQn,
										"accept_qn":  []int{20000, 10000},
										"base_url":   "/live-bvc/9213.m3u8",
										"url_info":   []map[string]string{{"host": host, "extra": "?k=1"}},
									}},
								}},
							}},
						},
					},
				},
			})
		}), -1)

		sel, err := client.LiveRoomPlayInfo(context.Background(), 9213, []string{"avc"})
		if err != nil {
			t.Fatalf("LiveRoomPlayInfo failed: %v", err)
		}
		if sel.Quality != 10000 || len(sel.URLs) != 1 || !strings.HasPrefix(sel.URLs[0], "https://") {
			t.Fatalf("expected initial qn=10000 HTTPS selection preserved, got %+v", sel)
		}
	})
}

func TestRoomInitPaidAndEncryptedEarlyRejection(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name        string
		data        map[string]any
		wantErrKind string
		wantMsgSub  string
	}{
		{
			name: "is_sp_int_1_paid_drm_room",
			data: map[string]any{
				"room_id": 9301, "uid": 10001, "live_status": 1, "is_sp": 1, "special_type": 0,
			},
			wantErrKind: ErrKindBlocked,
			wantMsgSub:  "付费/加密",
		},
		{
			name: "is_sp_bool_true_paid_drm_room",
			data: map[string]any{
				"room_id": 9302, "uid": 10001, "live_status": 1, "is_sp": true, "special_type": 0,
			},
			wantErrKind: ErrKindBlocked,
			wantMsgSub:  "付费/加密",
		},
		{
			name: "special_type_1_paid_drm_room",
			data: map[string]any{
				"room_id": 9303, "uid": 10001, "live_status": 1, "is_sp": 0, "special_type": 1,
			},
			wantErrKind: ErrKindBlocked,
			wantMsgSub:  "付费/加密",
		},
		{
			name: "encrypted_room_consistent_blocked",
			data: map[string]any{
				"room_id": 9304, "uid": 10001, "live_status": 1, "encrypted": true, "is_sp": 0, "special_type": 0,
			},
			wantErrKind: ErrKindBlocked,
			wantMsgSub:  "已加密或封禁",
		},
		{
			name: "locked_room_consistent_blocked",
			data: map[string]any{
				"room_id": 9305, "uid": 10001, "live_status": 1, "is_locked": true, "is_sp": 0, "special_type": 0,
			},
			wantErrKind: ErrKindBlocked,
			wantMsgSub:  "已加密或封禁",
		},
		{
			name: "normal_room_succeeds",
			data: map[string]any{
				"room_id": 9306, "uid": 10001, "live_status": 1, "is_sp": 0, "special_type": 0,
			},
		},
		{
			name: "special_type_2_non_paid_event_succeeds",
			data: map[string]any{
				"room_id": 9307, "uid": 10001, "live_status": 1, "is_sp": 0, "special_type": 2,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var playInfoHits atomic.Int32
			client, _, _ := newTestLoggedClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/room/v1/Room/room_init":
					_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": tc.data})
				case "/xlive/web-room/v2/index/getRoomPlayInfo":
					playInfoHits.Add(1)
					http.NotFound(w, r)
				default:
					t.Fatalf("unexpected path: %s", r.URL.Path)
				}
			}), -1)

			info, err := client.RoomInit(context.Background(), 9301)
			if tc.wantErrKind != "" {
				if !IsKind(err, tc.wantErrKind) {
					t.Fatalf("RoomInit err = %v, want kind %q", err, tc.wantErrKind)
				}
				if tc.wantMsgSub != "" && !strings.Contains(err.Error(), tc.wantMsgSub) {
					t.Fatalf("RoomInit err = %q, want substring %q", err.Error(), tc.wantMsgSub)
				}
				if site.IsCircuitBreak(err) {
					t.Fatalf("paid/encrypted room error must not trip circuit breaker: %v", err)
				}
				if playInfoHits.Load() != 0 {
					t.Fatalf("expected 0 getRoomPlayInfo requests, got %d", playInfoHits.Load())
				}
				// ResolveLink on a live URL must propagate the same blocked error cleanly.
				if _, rErr := client.ResolveLink(context.Background(), "https://live.bilibili.com/9301"); !IsKind(rErr, tc.wantErrKind) {
					t.Fatalf("ResolveLink err = %v, want kind %q", rErr, tc.wantErrKind)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected RoomInit error: %v", err)
			}
			if info.RoomID <= 0 {
				t.Fatalf("expected valid RoomID, got %+v", info)
			}
		})
	}
}
