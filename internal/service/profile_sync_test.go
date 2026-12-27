package service

import (
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"trace.invalid/trace/internal/social"
	"trace.invalid/trace/internal/subscription"
	"trace.invalid/trace/internal/testutil"
)

func TestProfilePagePublicLinksOnly(t *testing.T) {
	for _, source := range []string{"https://lit.link/zh-tw/00000000-0000-4000-8000-000000000000", "https://lit.link/zh-tw/sample", "https://link3.cc/sample", "https://linktr.ee/sample_", "https://beacons.ai/sample"} {
		if social.Source(source) != source {
			t.Errorf("unrecognized %s", source)
		}
	}
	for _, source := range []string{"https://lit.link.example.org/user", "https://lit.link:8800/user", "http://linktr.ee/sample", "https://127.0.0.1/test", "https://example.org@lit.link/user", "https://lit.link/a/b/c", "https://linktr.ee/.."} {
		if social.Source(source) != "" {
			t.Errorf("unexpected fetch target %s", source)
		}
	}
	body := `<html><link rel="me" href="https://www.instagram.com/sample/?ref=campaign">
 <a href="https://instagram.com/sample">duplicate</a><a href="https://instagram.com/p/item">post</a>
 <a href="https://facebook.com/sharer.php">share</a><a href="https://youtube.com/watch?v=video">video</a>
 <a href="https://facebook.com/sample">FB</a><a href="https://instagram.com.example.org/other">wrong</a>
 <footer><a href="https://instagram.com/other">official</a></footer>
 <script id="__NEXT_DATA__" type="application/json">{"props":{"pageProps":{"socialIcons":[{"url":"https://youtube.com/@example"},{"url":"https://twitter.com/inactive","isActive":false}],"snsIconLinks":[{"url":"https://twitter.com/sample"}]}}}</script>
 <script type="application/ld+json">{"sameAs":["https://tiktok.com/@example"]}</script></html>`
	urls, reason := parseProfilePage([]byte(body))
	want := []string{"https://instagram.com/sample", "https://facebook.com/sample", "https://x.com/sample", "https://youtube.com/@example", "https://tiktok.com/@example"}
	if reason != "" || !slices.Equal(urls, want) {
		t.Fatalf("profiles = %v (%s)", urls, reason)
	}
	flight := `<html><script>self.__next_f.push([1,"a:[{\"links\":[{\"url\":\"https://facebook.com/profile.php?id=1234&ref=test\"}]}]"])</script></html>`
	if urls, reason := parseProfilePage([]byte(flight)); reason != "" || !slices.Equal(urls, []string{"https://facebook.com/profile.php?id=1234"}) {
		t.Fatalf("flight links = %v (%s)", urls, reason)
	}
	for _, bad := range []string{
		`<script>self.__next_f.push([1,"1:[{"])</script>` + body,
		`<script>self.__next_f.push([1,"1:[{]</script>` + body,
		"<html></html>", "<html><a href='https://instagram.com/someone'>", "<title>Page Not Found</title>" + body, "<title>Just a Moment</title>" + body, `<script type="application/json">{"notFound":true}</script>` + body, `<script type="application/json">{</script>` + body} {
		if profiles, reason := parseProfilePage([]byte(bad)); len(profiles) > 0 || reason == "" {
			t.Fatalf("invalid page accepted: %v", profiles)
		}
	}
}

func TestProfileSyncPersistsOnlyLastSuccessfulSource(t *testing.T) {
	dir := t.TempDir()
	p := openProfileStore(dir)
	sub := subscription.Subscription{ID: "sample", Links: []subscription.CustomLink{{URL: "https://lit.link/zh-tw/sample"}, {URL: "https://linktr.ee/sample"}, {URL: "https://x.com/manual"}}}
	testutil.NoError(t, p.configure(sub, false))
	jobs := p.due(time.Now())
	if len(jobs) != 2 {
		t.Fatal(jobs)
	}
	for i, job := range jobs {
		p.finish(job, []string{[]string{"https://instagram.com/old", "https://facebook.com/keep"}[i]}, "")
	}
	p = openProfileStore(dir)
	if len(p.due(time.Now())) != 0 {
		t.Fatal("sync should be throttled")
	}
	for _, job := range p.due(time.Now().Add(25 * time.Hour)) {
		if job.source == jobs[0].source {
			p.finish(job, []string{"https://youtube.com/@updated"}, "")
		} else {
			urls, failure := parseProfilePage([]byte(`<html><title>Account not found</title><a href="https://x.com/support">Help</a></html>`))
			p.finish(job, urls, failure)
		}
	}
	p = openProfileStore(dir)
	view := sub
	p.decorate(&view)
	if len(view.Profiles) != 3 || !strings.Contains(view.ProfileStatus, "保留") {
		t.Fatalf("lost profiles: %+v", view)
	}
	for _, want := range []string{"https://facebook.com/keep", "https://youtube.com/@updated", "https://x.com/manual"} {
		if !slices.ContainsFunc(view.Profiles, func(l subscription.CustomLink) bool { return l.URL == want }) {
			t.Fatalf("missing %s in %v", want, view.Profiles)
		}
	}
	stale := p.due(time.Now().Add(25 * time.Hour))
	testutil.NoError(t, p.configure(subscription.Subscription{ID: sub.ID}, false))
	testutil.NoError(t, p.configure(sub, false))
	for _, job := range stale {
		p.finish(job, []string{"https://instagram.com/stale"}, "")
	}
	p = openProfileStore(dir)
	p.decorate(&sub)
	if len(sub.Profiles) != 1 || sub.Profiles[0].Label != "X" {
		t.Fatalf("stale result after re-add: %v", sub.Profiles)
	}
}

func TestProfileWorkerAndRedirects(t *testing.T) {
	b := newBackfillTestBackend(t)
	_, err := b.cred.SaveManual("SESSDATA=fixture; DedeUserID=99111", "")
	testutil.NoError(t, err)
	sub, err := b.CreateSubscription("Sample", "", []subscription.AccountRef{{Site: "bilibili", UID: "1111", Name: "Example"}}, subscription.DefaultSubRules())
	testutil.NoError(t, err)
	client := *profileHTTP
	client.Transport = serviceRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Cookie") != "" || r.Header.Get("Authorization") != "" || r.URL.RawQuery != "" || r.URL.Host != "link3.cc" {
			t.Errorf("unexpected profile request")
		}
		resp := &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("<html><a href='https://instagram.com/sample'>photo</a></html>"))}
		if r.URL.Path == "/redirect" {
			resp.StatusCode = 302
			resp.Header.Set("Location", "https://example.org/other")
		}
		return resp, nil
	})
	if result, err := fetchProfile(t.Context(), "https://link3.cc/redirect", &client); len(result) > 0 || err == "" {
		t.Fatal("accepted redirect")
	}
	b.profiles.client = &client
	testutil.NoError(t, b.AddSubscriptionLink(sub.ID, "https://link3.cc/sample?ref=test"))
	if _, err := b.ReplaceSubscriptionLinks(sub.ID, nil, nil); err == nil {
		t.Fatal("stale editor removed mobile link")
	}
	b.goBg(b.runProfileSync)
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); {
		subs, err := b.ListSubscriptions()
		testutil.NoError(t, err)
		if len(subs) == 1 && len(subs[0].Profiles) == 1 && subs[0].Profiles[0].Label == "Instagram" {
			return
		}
		time.Sleep(time.Millisecond * 10)
	}
	t.Fatal("missing parsed profile")
}
