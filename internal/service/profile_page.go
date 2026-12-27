package service

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"trace.invalid/trace/internal/social"
	"golang.org/x/net/html"
)

const profilePageLimit = 4 << 20

// Use an isolated public-page client. Redirects must never turn an approved
// profile path into a request to an unrelated host or a login page.
var profileHTTP = &http.Client{
	Timeout:       15 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func fetchProfile(ctx context.Context, source string, client *http.Client) ([]string, string) {
	page := social.Source(source)
	if page == "" {
		return nil, "不支持的聚合地址"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, page, nil)
	if err != nil {
		return nil, "地址无效"
	}
	req.Header.Set("Accept", "text/html, application/xhtml+xml")
	resp, err := client.Do(req)
	if err != nil {
		return nil, "无法连接聚合页"
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case 401, 403, 412, 418, 429:
		return nil, "站点限制访问"
	case 404, 410:
		return nil, "聚合页已失效"
	case 200:
	default:
		return nil, "聚合页不可用"
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, profilePageLimit+1))
	if err != nil || len(body) > profilePageLimit {
		return nil, "聚合页读取失败"
	}
	return parseProfilePage(body)
}

// Check rendered text, not translation dictionaries embedded in page data.
func unavailableProfileText(text []byte) bool {
	lower := bytes.ToLower(bytes.TrimSpace(text))
	for _, marker := range []string{
		"page not found", "account not found", "user not found", "profile not found",
		"account unavailable", "this account has been suspended", "this page doesn’t exist",
		"this page doesn't exist", "アカウントが見つかりません", "ページが見つかりません",
		"找不到此頁面", "页面不存在", "account suspended", "this page is unavailable", "profile unavailable",
	} {
		if bytes.Contains(lower, []byte(marker)) {
			return true
		}
	}
	return false
}

func parseProfilePage(body []byte) ([]string, string) {
	lower := bytes.ToLower(body)
	for _, marker := range []string{"<title>just a moment", "/cdn-cgi/challenge-platform/", "<title>验证码", "<title>access denied"} {
		if bytes.Contains(lower, []byte(marker)) {
			return nil, "站点限制访问"
		}
	}
	// Incomplete responses, parked profiles and error shells cannot replace
	// a previous snapshot even when the server reports HTTP 200.
	if !bytes.Contains(lower, []byte("</html>")) {
		return nil, "页面不完整"
	}
	var results []string
	var flight strings.Builder
	add := func(raw string) {
		_, address := social.Profile(raw)
		if address != "" && len(results) < 40 && !slices.Contains(results, address) {
			results = append(results, address)
		}
	}
	tokens := html.NewTokenizer(bytes.NewReader(body))
	skip := ""
	for {
		kind := tokens.Next()
		if kind == html.ErrorToken {
			break
		}
		if kind == html.TextToken && skip == "" && unavailableProfileText(tokens.Text()) {
			return nil, "聚合页已失效"
		}
		if kind != html.StartTagToken && kind != html.EndTagToken && kind != html.SelfClosingTagToken {
			continue
		}
		token := tokens.Token()
		if skip != "" {
			if kind == html.EndTagToken && token.Data == skip {
				skip = ""
			}
			continue
		}
		if kind == html.EndTagToken {
			continue
		}
		switch token.Data {
		case "title":
			if tokens.Next() == html.TextToken {
				title := bytes.ToLower(bytes.TrimSpace(tokens.Text()))
				if unavailableProfileText(title) || bytes.Contains(title, []byte("not found")) || bytes.Contains(title, []byte("404")) || bytes.HasPrefix(title, []byte("log in")) || bytes.HasPrefix(title, []byte("sign in")) {
					return nil, "聚合页已失效"
				}
			}
		case "footer", "nav", "template", "noscript", "style":
			skip = token.Data
		case "a", "link":
			var href, rel string
			for _, a := range token.Attr {
				switch a.Key {
				case "href":
					href = a.Val
				case "rel":
					rel = a.Val
				}
			}
			if token.Data == "a" || slices.Contains(strings.Fields(rel), "me") {
				add(href)
			}
		case "script":
			var scriptType, id string
			for _, a := range token.Attr {
				switch a.Key {
				case "type":
					scriptType = a.Val
				case "id":
					id = a.Val
				}
			}
			if tokens.Next() != html.TextToken {
				continue
			}
			text := tokens.Text()
			// Next.js App Router embeds chunks of a data stream in JSON tuples.
			// Join the strings without interpreting any JavaScript.
			if payload, ok := strings.CutPrefix(strings.TrimSpace(string(text)), "self.__next_f.push("); ok {
				var tuple []json.RawMessage
				payload, closed := strings.CutSuffix(strings.TrimSuffix(payload, ";"), ")")
				if !closed || json.Unmarshal([]byte(payload), &tuple) != nil || len(tuple) == 0 {
					return nil, "页面数据不完整"
				}
				if string(tuple[0]) == "1" {
					var chunk string
					if len(tuple) != 2 || json.Unmarshal(tuple[1], &chunk) != nil {
						return nil, "页面数据不完整"
					}
					flight.WriteString(chunk)
				}
			}
			if id == "__NEXT_DATA__" || scriptType == "application/json" || scriptType == "application/ld+json" {
				var data any
				if json.Unmarshal(text, &data) != nil {
					return nil, "页面数据不完整"
				}
				if !collectProfiles(data, false, 0, add) {
					return nil, "聚合页不可用"
				}
			}
		}
	}
	for line := range strings.SplitSeq(flight.String(), "\n") {
		_, raw, ok := strings.Cut(line, ":")
		if !ok || len(raw) == 0 || raw[0] != '[' && raw[0] != '{' {
			continue
		}
		var data any
		if json.Unmarshal([]byte(raw), &data) != nil {
			return nil, "页面数据不完整"
		}
		if !collectProfiles(data, false, 0, add) {
			return nil, "聚合页不可用"
		}
	}
	if len(results) == 0 || tokens.Err() != io.EOF {
		return nil, "未识别到社交主页"
	}
	return results, ""
}

// Inspect link fields only, in stable order. Never execute page scripts or
// collect strings from tracking, analytics or suggested-account sections.
func collectProfiles(v any, links bool, depth int, add func(string)) bool {
	if depth > 32 {
		return true
	}
	switch value := v.(type) {
	case map[string]any:
		if value["notFound"] == true || value["isDeleted"] == true || value["isSuspended"] == true || value["statusCode"] == float64(404) {
			return false
		}
		if value["isActive"] == false || value["isVisible"] == false || value["isEnabled"] == false || value["isHidden"] == true {
			return true
		}
		keys := make([]string, 0, len(value))
		for key := range value {
			keys = append(keys, key)
		}
		slices.Sort(keys)
		for _, key := range keys {
			field := strings.ToLower(key)
			switch field {
			case "footer", "navigation", "analytics", "recommendations", "suggestions", "tracking", "ads":
				continue
			case "socialicons", "sociallinks", "href", "links", "sameas", "socials", "snsiconlinks", "snsiconlist", "snsicons", "snslinks", "buttonlinks", "socialiconlinks", "profilelinks", "linklist", "buttons", "blocks":
				if !collectProfiles(value[key], true, depth+1, add) {
					return false
				}
			default:
				child := value[key]
				if _, ok := child.(string); ok && !links {
					continue
				}
				if !collectProfiles(child, links, depth+1, add) {
					return false
				}
			}
		}
	case []any:
		for _, item := range value {
			if !collectProfiles(item, links, depth+1, add) {
				return false
			}
		}
	case string:
		if links {
			add(value)
		}
	}
	return true
}
