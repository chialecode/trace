package x

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

func TestUserProfileWebsiteURLExtractionAndSafety(t *testing.T) {
	t.Parallel()
	store := newTestXStore(t, "auth_token=SYNTH_WEB_01; ct0=SynthCT0Web0001")

	cases := []struct {
		name        string
		uid         string
		rawUserJSON string
		wantURL     string
		wantDisplay string
	}{
		{
			name: "profile_bio entities.url expanded https zero t.co leakage",
			uid:  "1000000000000000101",
			rawUserJSON: `{
				"__typename":"User",
				"rest_id":"1000000000000000101",
				"core":{"name":"Synth Core","screen_name":"synth_core_web"},
				"profile_bio":{
					"description":"Bio text",
					"entities":{
						"url":{
							"urls":[
								{
									"url":"https://t.co/SynthShort1",
									"expanded_url":"https://example.org/projects/trace?ref=bio",
									"display_url":"example.org/projects/trace"
								}
							]
						}
					}
				},
				"legacy":{"url":"https://t.co/SynthShort1","statuses_count":5}
			}`,
			wantURL:     "https://example.org/projects/trace?ref=bio",
			wantDisplay: "example.org/projects/trace",
		},
		{
			name: "legacy entities.url upgrades t.co via unwound_url",
			uid:  "1000000000000000102",
			rawUserJSON: `{
				"__typename":"User",
				"rest_id":"1000000000000000102",
				"legacy":{
					"id_str":"1000000000000000102",
					"name":"Synth Legacy",
					"screen_name":"synth_legacy_web",
					"url":"https://t.co/SynthShort2",
					"entities":{
						"url":{
							"urls":[
								{
									"url":"https://t.co/SynthShort2",
									"expanded_url":"https://t.co/SynthShort2",
									"unwound_url":"https://docs.example.net/guide",
									"display_url":"t.co/SynthShort2"
								}
							]
						}
					}
				}
			}`,
			wantURL:     "https://docs.example.net/guide",
			wantDisplay: "docs.example.net/guide",
		},
		{
			name: "unsafe javascript expanded_url rejected without leaking t.co fallback",
			uid:  "1000000000000000103",
			rawUserJSON: `{
				"__typename":"User",
				"rest_id":"1000000000000000103",
				"core":{"name":"Synth Unsafe","screen_name":"synth_unsafe_web"},
				"legacy":{
					"url":"https://t.co/EvilRedirect",
					"entities":{
						"url":{
							"urls":[
								{
									"url":"https://t.co/EvilRedirect",
									"expanded_url":"javascript:alert(1)",
									"display_url":"evil.example"
								}
							]
						}
					}
				}
			}`,
			wantURL:     "",
			wantDisplay: "",
		},
		{
			name: "forbidden media CDN and signed credential URLs rejected",
			uid:  "1000000000000000104",
			rawUserJSON: `{
				"__typename":"User",
				"rest_id":"1000000000000000104",
				"core":{"name":"Synth CDN","screen_name":"synth_cdn_web"},
				"legacy":{
					"url":"https://t.co/CDNRedirect",
					"entities":{
						"url":{
							"urls":[
								{
									"url":"https://t.co/CDNRedirect",
									"expanded_url":"https://video.twimg.com/ext_tw_video/1/vid.mp4"
								},
								{
									"url":"https://t.co/CredRedirect",
									"expanded_url":"https://user:pass@example.com/private"
								},
								{
									"url":"https://t.co/SignedRedirect",
									"expanded_url":"https://example.com/page?auth_token=syn_leak"
								}
							]
						}
					}
				}
			}`,
			wantURL:     "",
			wantDisplay: "",
		},
		{
			name: "valid http website without entities.url falls back to legacy.url",
			uid:  "1000000000000000105",
			rawUserJSON: `{
				"__typename":"User",
				"rest_id":"1000000000000000105",
				"core":{"name":"Synth Direct","screen_name":"synth_direct_web"},
				"legacy":{"url":"http://example.com/blog/"}
			}`,
			wantURL:     "http://example.com/blog/",
			wantDisplay: "example.com/blog",
		},
	}

	byUID := make(map[string]string, len(cases))
	for _, tc := range cases {
		byUID[tc.uid] = tc.rawUserJSON
	}

	_, client := newSynthFrontendHarnessWithOpts(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		q := r.URL.RawQuery
		for uid, raw := range byUID {
			if strings.Contains(q, uid) {
				_, _ = w.Write([]byte(`{"data":{"user":{"result":` + raw + `}}}`))
				return
			}
		}
		http.NotFound(w, r)
	}, store, nil)

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prof, err := client.GetUserByRestId(context.Background(), tc.uid)
			if err != nil {
				t.Fatalf("GetUserByRestId(%s) error = %v", tc.uid, err)
			}
			if prof.WebsiteURL != tc.wantURL {
				t.Fatalf("WebsiteURL = %q, want %q", prof.WebsiteURL, tc.wantURL)
			}
			if prof.WebsiteDisplayURL != tc.wantDisplay {
				t.Fatalf("WebsiteDisplayURL = %q, want %q", prof.WebsiteDisplayURL, tc.wantDisplay)
			}
			if tc.wantURL != "" && strings.Contains(strings.ToLower(prof.WebsiteURL), "t.co/") {
				t.Fatalf("WebsiteURL leaked t.co short URL: %q", prof.WebsiteURL)
			}
		})
	}
}
