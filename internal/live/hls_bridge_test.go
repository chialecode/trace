package live

import (
	"context"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"
	"time"
)

func TestHLSBridgePlaylistRequiresMatchingOverlap(t *testing.T) {
	r := hlsSegmentRecorder{initURI: "https://a.example/init", polled: hlsSegmentState{hasSeq: true, seq: 10}}
	r.seqIdentities.remember(10, "https://a.example/10")
	primary := m3u8Playlist{valid: true, hasMediaSequence: true, segments: []m3u8Segment{{seq: 12, uri: "https://a.example/12", mapURI: r.initURI}}}
	backup := m3u8Playlist{valid: true, hasMediaSequence: true, segments: []m3u8Segment{
		{seq: 10, uri: "https://b.example/10", mapURI: "https://b.example/init"},
		{seq: 11, uri: "https://b.example/11", mapURI: "https://b.example/init"},
		{seq: 12, uri: "https://b.example/12", mapURI: "https://b.example/init"},
	}}
	for _, p := range []m3u8Playlist{primary, {}} {
		got, ok := r.bridgePlaylist(p, backup)
		if !ok || len(got.segments) != 2 || got.segments[0].seq != 11 || got.segments[0].mapURI != r.initURI {
			t.Fatalf("bad bridge: %+v", got)
		}
	}
	backup.segments[1].discontinuity = true
	if _, ok := r.bridgePlaylist(primary, backup); ok {
		t.Fatal("crossed discontinuity")
	}
	backup.segments[1].discontinuity = false
	backup.segments[2].uri = "https://b.example/new"
	if _, ok := r.bridgePlaylist(primary, backup); ok {
		t.Fatal("mixed different streams")
	}
}

func TestHLSStalledPlaylistUsesBackupOnce(t *testing.T) {
	var probes atomic.Int32
	mgr, _, base := regressionRecorder(t, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		fmt.Fprint(w, `#EXTM3U
#EXT-X-TARGETDURATION:1
#EXT-X-MEDIA-SEQUENCE:10
#EXT-X-MAP:URI="/init.mp4"
#EXTINF:1.0,
/10.m4s
`)
		if req.URL.Path == "/backup" {
			probes.Add(1)
			fmt.Fprint(w, `#EXTINF:1.0,
/11.m4s
`)
		}
	}))
	r := hlsSegmentRecorder{m: mgr, siteID: "bilibili", playlistURL: base + "/primary", urls: []string{base + "/primary", base + "/backup"}, firstSegValidated: true, initURI: base + "/init.mp4", lastNew: mgr.now().Add(-5 * time.Second), polled: hlsSegmentState{hasSeq: true, seq: 10}}
	r.seqIdentities.remember(10, base+"/10.m4s")
	for _, want := range []int64{11, 10} {
		p, _, err := r.pollPlaylist(context.Background(), time.Second)
		if err != nil || len(p.segments) != 1 || p.segments[0].seq != want {
			t.Fatalf("want seq %d got %+v err=%v", want, p, err)
		}
	}
	if probes.Load() != 1 {
		t.Fatal("repeated backup probe")
	}
}
