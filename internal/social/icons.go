package social

// Icons builds the same small local marks once in each UI. No remote icons,
// platform fonts or profile-specific resources are required.
func Icons[T any](parse func([]byte) T) map[string]T {
	marks := map[string]string{
		"Instagram": `<rect x="1" y="1" width="22" height="22" rx="6" fill="#d62b75"/><g fill="none" stroke="white" stroke-width="1.7"><rect x="5" y="5" width="14" height="14" rx="4"/><circle cx="12" cy="12" r="3.4"/></g><circle cx="16.4" cy="7.7" r="1" fill="white"/>`,
		"YouTube":   `<rect x="0" y="4" width="24" height="16" rx="5" fill="#ed1624"/><path fill="white" d="M10 8 L17 12 L10 16 Z"/>`,
		"Facebook":  `<circle cx="12" cy="12" r="11.5" fill="#1877f2"/><path fill="white" d="M10 23.4V14H7V11H10V9Q10 4 15 4H17V7H15Q13.5 7 13.5 9V11H17L16.5 14H13.5V23.4Z"/>`,
		"X":         `<path d="M3 3H8L21 21H16Z M3 21L10 13 M14 10L20 3" fill="none" stroke="#17191d" stroke-width="2"/>`,
		"Threads":   `<path d="M21 9C20 0 3 -2 3 12C3 26 21 24 20 15C19 9 7 9 8 15C9 20 16 17 15 10C15 6 10 5 8 9" fill="none" stroke="#17191d" stroke-width="2"/>`,
		"TikTok":    `<path d="M10 11C1 10 3 23 10 20Q14 19 14 15V2Q15 8 21 8" fill="none" stroke="#17191d" stroke-width="3.6"/>`,
		"Telegram":  `<circle cx="12" cy="12" r="11.5" fill="#259edb"/><path d="M3 11L20 5L17 19L11 15L17 8L9 14Z" fill="white"/>`,
		"Twitch":    `<path fill="#8554e8" d="M3 2H22V15L16 20H12L8 23V20H2V6Z"/><path fill="white" d="M6 5H19V13L15 17H12L10 19V17H6Z"/><path d="M11 8V13M15 8V13" stroke="#8554e8" stroke-width="2"/>`,
		"哔哩哔哩":      `<path d="M7 2L11 6M17 2L13 6M8 11V15M16 11V15" stroke="#e45888" stroke-width="2.5"/><rect x="2" y="6" width="20" height="15" rx="4" fill="none" stroke="#e45888" stroke-width="2.5"/>`,
		"Bluesky":   `<path fill="#1686ef" d="M12 11C0 -5 0 5 2 11Q3 14 8 13C-1 15 8 25 12 16C16 25 25 15 16 13Q21 14 22 11C24 5 24 -5 12 11Z"/>`,
	}
	out := make(map[string]T, len(marks))
	for name, body := range marks {
		out[name] = parse([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" width="24" height="24">` + body + "</svg>"))
	}
	return out
}
