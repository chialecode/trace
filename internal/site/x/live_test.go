package x

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"trace.invalid/trace/internal/site"
)

func TestSelectBroadcastStreamUsesCookielessCDNTransport(t *testing.T) {
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/i/api/1.1/broadcasts/show.json" {
			_, _ = w.Write([]byte(`{"broadcasts":{"b-1":{"id":"b-1","state":"RUNNING","media_key":"28_b-1","twitter_user_id":"u-1","status":"直播测试","width":1280,"height":720}}}`))
			return
		}
		if r.URL.Path == "/i/api/1.1/live_video_stream/status/28_b-1" {
			_, _ = w.Write([]byte(`{"source":{"streamType":"HLS","noRedirectPlaybackUrl":"` + server.URL + `/cdn/live.m3u8"}}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()
	c := NewClient(ClientOptions{CredStore: newTestXStore(t, "auth_token=SYNTH; ct0=SYNTH"), Endpoints: Endpoints{HomeURL: server.URL}, MinInterval: -1, AllowLocalhost: true})
	plan, err := c.SelectBroadcastStream(context.Background(), "b-1", nil)
	if err != nil {
		t.Fatalf("SelectBroadcastStream: %v", err)
	}
	if plan.Transport != site.LiveTransportHLSTS || len(plan.URLs) != 1 {
		t.Fatalf("unexpected plan: %+v", plan)
	}
	req, err := http.NewRequest(http.MethodGet, plan.URLs[0], nil)
	if err != nil {
		t.Fatal(err)
	}
	plan.Media.ApplyHeaders(req)
	if req.Header.Get("Cookie") != "" || req.Header.Get("Authorization") != "" || req.Header.Get("Referer") != "" {
		t.Fatalf("XLiveTransport leaked credential or referer headers: %v", req.Header)
	}
}
