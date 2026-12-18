package douyin

import (
	"encoding/json"
	"slices"
	"testing"

	"trace.invalid/trace/internal/site"
)

func TestStripOnlyAudioParamKeepsSignedQueryVerbatim(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ in, want string }{
		{"https://pull-flv-f1.douyincdn.com/stage/s.flv?expire=1999&sign=Ab%2Fc&only_audio=1", "https://pull-flv-f1.douyincdn.com/stage/s.flv?expire=1999&sign=Ab%2Fc"},
		{"https://pull-flv-f1.douyincdn.com/stage/s.flv?only_audio=1&expire=1999&sign=x", "https://pull-flv-f1.douyincdn.com/stage/s.flv?expire=1999&sign=x"},
		{"https://pull-flv-f1.douyincdn.com/stage/s.flv?only_audio=1", "https://pull-flv-f1.douyincdn.com/stage/s.flv"},
		{"https://pull-flv-f1.douyincdn.com/stage/s.flv?a=1&only_audio=0", ""},
		{"https://pull-flv-f1.douyincdn.com/stage/s.flv", ""},
	} {
		if got := stripOnlyAudioParam(tc.in); got != tc.want {
			t.Errorf("stripOnlyAudioParam(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestSelectFLVOffersRealOriginFromAudioOnlyURLs(t *testing.T) {
	t.Parallel()
	mediaSpec := site.DouyinLiveTransport("Mozilla/5.0 Test", false)
	raw := `{
		"live_core_sdk_data": {
			"pull_data": {
				"options": {"qualities": [
					{"name": "原画", "sdk_key": "origin", "level": 5, "v_bit_rate": 2000, "resolution": "720x1280"}
				]},
				"stream_data": "{\"data\":{\"origin\":{\"main\":{\"flv\":\"https://pull-flv-f11.douyincdn.com/stage/s_or4.flv?expire=1999&sign=o\",\"sdk_params\":\"{\\\"VCodec\\\":\\\"h264\\\",\\\"resolution\\\":\\\"720x1280\\\"}\"}},\"ao\":{\"main\":{\"flv\":\"https://pull-flv-f11.douyincdn.com/stage/s.flv?expire=1999&sign=a&only_audio=1\"},\"backup\":{\"flv\":\"http://pull-flv-l1.douyincdn.com/stage/s.flv?only_audio=1&expire=1999&sign=b\"}}}}"
			}
		},
		"flv_pull_url": {"AO": "https://pull-flv-f11.douyincdn.com/stage/s.flv?expire=1999&sign=a&only_audio=1"}
	}`
	var stream rawLiveStreamURL
	if err := json.Unmarshal([]byte(raw), &stream); err != nil {
		t.Fatal(err)
	}
	plan, err := selectFLVFromStreamURL(&stream, []string{"avc", "hevc"}, mediaSpec, false)
	if err != nil {
		t.Fatalf("selectFLVFromStreamURL: %v", err)
	}
	if plan.QualityName != "原画" || plan.Codec != "avc" || plan.NominalWidth != 720 || plan.NominalHeight != 1280 {
		t.Fatalf("fallback plan changed: %+v", plan)
	}
	for _, u := range plan.URLs {
		if isAudioOnlyStreamURL(u) {
			t.Fatalf("regular plan must never contain only_audio=1: %v", plan.URLs)
		}
	}
	if plan.RealOrigin == nil {
		t.Fatal("expected a real_origin candidate derived from ao URLs")
	}
	want := []string{
		"https://pull-flv-f11.douyincdn.com/stage/s.flv?expire=1999&sign=a",
		"https://pull-flv-l1.douyincdn.com/stage/s.flv?expire=1999&sign=b",
	}
	if !slices.Equal(plan.RealOrigin.URLs, want) || plan.RealOrigin.QualityName != "真原画" || plan.RealOrigin.Quality != douyinRealOriginQualityID {
		t.Fatalf("real_origin = %+v, want URLs %v", plan.RealOrigin, want)
	}

	// Without any ao URL there is no candidate, and the plan stays as before.
	noAO := `{"flv_pull_url": {"ORIGIN": "https://pull-flv-f11.douyincdn.com/stage/s_or4.flv?sign=o"}}`
	var stream2 rawLiveStreamURL
	if err := json.Unmarshal([]byte(noAO), &stream2); err != nil {
		t.Fatal(err)
	}
	plan2, err := selectFLVFromStreamURL(&stream2, nil, mediaSpec, false)
	if err != nil || plan2.RealOrigin != nil {
		t.Fatalf("no-ao plan: %+v err=%v", plan2, err)
	}

	// An ao-only room is an audio-only room (DEC-113): it records the ao URL
	// as served (only_audio=1 kept) in audio-only mode, never as real_origin.
	aoOnly := `{"flv_pull_url": {"AO": "https://pull-flv-f11.douyincdn.com/stage/s.flv?only_audio=1"}}`
	var stream3 rawLiveStreamURL
	if err := json.Unmarshal([]byte(aoOnly), &stream3); err != nil {
		t.Fatal(err)
	}
	plan3, err := selectFLVFromStreamURL(&stream3, nil, mediaSpec, false)
	if err != nil || !plan3.AudioOnly || plan3.RealOrigin != nil || plan3.Status != site.LiveStateAudioOnly ||
		!slices.Equal(plan3.URLs, []string{"https://pull-flv-f11.douyincdn.com/stage/s.flv?only_audio=1"}) {
		t.Fatalf("ao-only room plan = %+v err=%v; want audio-only plan with the ao URL", plan3, err)
	}
}
