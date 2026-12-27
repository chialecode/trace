package x

import "testing"

func TestBioExplicitClear(t *testing.T) {
	_, profile, err := parseRawUserResult([]byte(`{"rest_id":"5100004001","profile_bio":{"description":""},"legacy":{"screen_name":"example","description":"old"}}`), false)
	if err != nil || profile == nil || !profile.BioPresent || profile.Description != "" {
		t.Fatalf("cleared profile: %+v %v", profile, err)
	}
}
