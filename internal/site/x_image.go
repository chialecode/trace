package site

import (
	"net/url"
	"path"
	"strings"
)

// XPhotoURLs only rewrites unsigned, public photo paths. Keep thumbnails and
// URLs with opaque parameters byte-for-byte intact.
func XPhotoURLs(raw string, allowLocalhost bool) (original, large string) {
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || u.Fragment != "" || u.RawPath != "" || !strings.HasPrefix(u.Path, "/media/") {
		return raw, raw
	}
	public := u.Scheme == "https" && strings.EqualFold(u.Host, "pbs.twimg.com")
	if !public && !(allowLocalhost && IsLoopbackHost(u.Hostname())) {
		return raw, raw
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return raw, raw
	}
	for key, values := range q {
		if (key != "format" && key != "name") || len(values) != 1 {
			return raw, raw
		}
	}
	id, _, _ := strings.Cut(strings.TrimPrefix(u.Path, "/media/"), ":")
	format := strings.ToLower(q.Get("format"))
	ext := path.Ext(id)
	switch strings.ToLower(ext) {
	case ".jpg", ".jpeg", ".webp", ".png":
		id = strings.TrimSuffix(id, ext)
		if format == "" {
			format = strings.ToLower(ext[1:])
		}
	}
	if id == "" || strings.ContainsAny(id, "/.") {
		return raw, raw
	}
	if format == "jpeg" {
		format = "jpg"
	}
	if format != "" {
		q.Set("format", format)
	}
	u.Path = "/media/" + id
	sized := func(size string) string {
		q.Set("name", size)
		u.RawQuery = q.Encode()
		return u.String()
	}
	return sized("orig"), sized("large")
}
