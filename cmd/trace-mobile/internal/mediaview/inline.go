package mediaview

import (
	"cmp"
	"slices"

	"trace.invalid/trace/cmd/trace-mobile/internal/pagekit"
	"trace.invalid/trace/cmd/trace-mobile/internal/theme"
	"trace.invalid/trace/internal/companionapi"
	"github.com/egoist/mygo/ui"
)

// LinkedText keeps text, links and punctuation in one wrapping paragraph.
// An attachment with no corresponding words is appended to that paragraph.
func LinkedText(c *ui.Context, h pagekit.Host, site, text string, explicit []companionapi.TextLink, prefix string) ui.Element {
	return LinkedPreview(c, h, site, text, explicit, prefix, 0)
}

// LinkedPreview limits plain previews only. Every link must remain reachable.
func LinkedPreview(c *ui.Context, h pagekit.Host, site, text string, explicit []companionapi.TextLink, prefix string, lines int) ui.Element {
	links, spans := mobileLinks(site, text, explicit)
	if len(links) == 0 {
		el := ui.Text(c, text)
		if lines > 0 {
			el.MaxLines(lines)
		}
		return el
	}
	if prefix == "" {
		prefix = "打开链接 "
	}
	slices.SortStableFunc(spans, func(a, b mobileURLSpan) int { return cmp.Compare(a.start, b.start) })
	byURL := make(map[string]companionapi.TextLink, len(links))
	for _, link := range links {
		byURL[canonicalMobileURLKey(link.URL, false)] = link
		base := canonicalMobileURLKey(link.URL, true)
		if _, exists := byURL[base]; !exists {
			byURL[base] = link
		}
	}
	return ui.RichText(c).Children(func() {
		render := func(link companionapi.TextLink) {
			btn := ui.Text(c, link.Label).Role(ui.RoleLink).Label(prefix + link.Label).Focusable().TextColor(theme.ColorAccent).FontWeight(500)
			if btn.Clicked() {
				_ = h.OpenExternal(link.URL)
			}
		}
		offset := 0
		shown := make(map[string]bool, len(links))
		for _, span := range spans {
			if span.start < offset || span.url == "" {
				continue
			}
			link, ok := byURL[canonicalMobileURLKey(span.url, false)]
			if !ok {
				// Older cached explicit URLs may omit the inline fragment.
				base := canonicalMobileURLKey(span.url, true)
				link, ok = byURL[base]
				if !ok {
					continue
				}
			}
			if span.start > offset {
				ui.Text(c, text[offset:span.start])
			}
			if span.label != "" && span.label == text[span.start:span.end] {
				link.Label = span.label
			}
			shown[link.URL] = true
			link.URL = span.url
			render(link)
			offset = span.end
		}
		if offset < len(text) {
			ui.Text(c, text[offset:])
		}
		for _, link := range links {
			if !shown[link.URL] {
				if text != "" || len(shown) > 0 {
					ui.Text(c, "  ")
				}
				render(link)
				shown[link.URL] = true
			}
		}
	})
}
