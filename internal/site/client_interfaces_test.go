package site

import (
	"testing"
)

type stubAuthProvider struct{}

func (*stubAuthProvider) HasAuth() bool            { return true }
func (*stubAuthProvider) RequireAuth(string) error { return nil }

func TestIsNilClient(t *testing.T) {
	t.Parallel()
	if !IsNilClient(nil) {
		t.Fatal("IsNilClient(nil) = false, want true")
	}
	var typedNil *stubAuthProvider
	var iface AuthStateProvider = typedNil
	if !IsNilClient(typedNil) {
		t.Fatal("IsNilClient(typedNil) = false, want true")
	}
	if !IsNilClient(iface) {
		t.Fatal("IsNilClient(interface holding typedNil) = false, want true")
	}
	nonNil := &stubAuthProvider{}
	var nonNilIface AuthStateProvider = nonNil
	if IsNilClient(nonNil) || IsNilClient(nonNilIface) {
		t.Fatal("IsNilClient(non-nil) = true, want false")
	}
	if IsNilClient(VideoDetail{}) {
		t.Fatal("IsNilClient(struct value) = true, want false")
	}
}

func TestBilibiliSharedHelpers(t *testing.T) {
	t.Parallel()
	if got := NormalizeBilibiliImageURL("http://i0.hdslb.com/bfs/archive/abc.jpg@100w_100h.webp"); got != "https://i0.hdslb.com/bfs/archive/abc.jpg" {
		t.Fatalf("NormalizeBilibiliImageURL = %q", got)
	}
	if got := NormalizeBilibiliImageURL("http://127.0.0.1:8080/bfs/archive/abc.jpg@200w.webp"); got != "http://127.0.0.1:8080/bfs/archive/abc.jpg" {
		t.Fatalf("NormalizeBilibiliImageURL loopback = %q", got)
	}
	if !HasBilibiliImageProcessingSuffix("https://i0.hdslb.com/bfs/archive/abc.jpg@100w.webp") {
		t.Fatal("HasBilibiliImageProcessingSuffix should detect @ suffix")
	}
	if HasBilibiliImageProcessingSuffix("https://i0.hdslb.com/bfs/archive/abc.jpg") {
		t.Fatal("HasBilibiliImageProcessingSuffix should be false for clean URL")
	}
	if got := BilibiliLiveQualityFallbackName(10000); got != "原画" {
		t.Fatalf("BilibiliLiveQualityFallbackName(10000) = %q, want 原画", got)
	}
	err := NewUpowerLockedError("https://api.bilibili.com/x/player/wbi/playurl?bvid=BV1&secret=1")
	if err.Site != Bilibili || err.Kind != ErrKindForbidden || err.Message != UpowerLockedMessage {
		t.Fatalf("NewUpowerLockedError = %+v", err)
	}
	if err.Endpoint != "https://api.bilibili.com/x/player/wbi/playurl" {
		t.Fatalf("NewUpowerLockedError did not sanitize endpoint: %q", err.Endpoint)
	}
	d := VideoDetail{
		Author:            AuthorInfo{Mid: 100, Name: "Uploader"},
		Staff:             []VideoStaffMember{{Mid: 100, Name: "Uploader"}, {Mid: 200, Name: "Member"}},
		IsUpowerExclusive: true,
	}
	if !d.IsUpowerLocked() || d.IsUpowerUnlocked() {
		t.Fatalf("unexpected upower lock state: %+v", d)
	}
	if !d.HasStaffMember(200) || d.HasStaffMember(300) {
		t.Fatalf("unexpected HasStaffMember results")
	}
	if m, ok := d.StaffMember(200); !ok || m.Name != "Member" {
		t.Fatalf("StaffMember(200) = (%+v, %v)", m, ok)
	}
}
