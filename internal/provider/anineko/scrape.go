package anineko

import (
	"encoding/base64"
	"html"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

var (
	startTagRE      = regexp.MustCompile(`(?is)<([a-z][a-z0-9]*)\b(?:[^>"']|"[^"]*"|'[^']*')*>`)
	attributeRE     = regexp.MustCompile(`(?s)([a-zA-Z_:][-a-zA-Z0-9_:.]*)\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s"'=<>` + "`" + `]+))`)
	searchRowRE     = regexp.MustCompile(`(?is)(<a\b(?:[^>"']|"[^"]*"|'[^']*')*>)(.*?)</a>`)
	searchTitleRE   = regexp.MustCompile(`(?is)(<div\b(?:[^>"']|"[^"]*"|'[^']*')*>)([^<]*)</div>`)
	watchPathRE     = regexp.MustCompile(`/watch/([^/?#"'\s]+)`)
	episodePathRE   = regexp.MustCompile(`/watch/([^/?#"'\s]+)/ep-(\d+)(?:[/?#]|$)`)
	episodeNumberRE = regexp.MustCompile(`(?i)\sdata-episode-number\s*=\s*["'](\d+)["']`)
)

type searchResult struct {
	Title    string
	Japanese []string
	URL      string
}

func (r searchResult) matches(query string) bool {
	want := normalizeTitle(query)
	if want == "" {
		return false
	}
	for _, title := range append([]string{r.Title}, r.Japanese...) {
		if normalizeTitle(title) == want {
			return true
		}
	}
	return false
}

// parseAttributes reads one start tag. Names are lowercased and values are
// HTML-unescaped; the first occurrence of a repeated attribute wins.
func parseAttributes(tag string) map[string]string {
	if end := strings.IndexAny(tag, " \t\r\n"); end >= 0 {
		tag = tag[end:]
	} else {
		return map[string]string{}
	}
	attributes := map[string]string{}
	for _, match := range attributeRE.FindAllStringSubmatch(strings.TrimSuffix(tag, ">"), -1) {
		name := strings.ToLower(match[1])
		if _, ok := attributes[name]; ok {
			continue
		}
		attributes[name] = html.UnescapeString(match[2] + match[3] + match[4])
	}
	return attributes
}

func hasClass(attributes map[string]string, class string) bool {
	for _, value := range strings.Fields(attributes["class"]) {
		if value == class {
			return true
		}
	}
	return false
}

// parseSearchResults reads the rendered suggestion rows. Each row links to the
// show's latest episode and carries its English and Japanese titles.
func parseSearchResults(page string) []searchResult {
	var results []searchResult
	for _, row := range searchRowRE.FindAllStringSubmatch(page, -1) {
		attributes := parseAttributes(row[1])
		if !hasClass(attributes, "ak-search-row") || slugFromWatchURL(attributes["href"]) == "" {
			continue
		}
		for _, title := range searchTitleRE.FindAllStringSubmatch(row[2], -1) {
			titleAttributes := parseAttributes(title[1])
			if !hasClass(titleAttributes, "ak-search-title") {
				continue
			}
			result := searchResult{
				Title: strings.TrimSpace(html.UnescapeString(title[2])),
				URL:   strings.TrimSpace(attributes["href"]),
			}
			for _, name := range []string{"data-jp", "data-jname"} {
				if value := strings.TrimSpace(titleAttributes[name]); value != "" {
					result.Japanese = append(result.Japanese, value)
				}
			}
			if result.Title != "" {
				results = append(results, result)
			}
			break
		}
	}
	return results
}

// parseEpisodeNumbers reads explicit episode routes for this show only. Watch
// pages also link to other shows' latest episodes. An availability flag of "0"
// on any link for the episode removes it for that translation.
func parseEpisodeNumbers(page, slug, translation string) []int {
	seen := map[int]bool{}
	unavailable := map[int]bool{}
	for _, tag := range startTagRE.FindAllStringSubmatch(page, -1) {
		if !strings.EqualFold(tag[1], "a") {
			continue
		}
		attributes := parseAttributes(tag[0])
		match := episodePathRE.FindStringSubmatch(attributes["href"])
		if match == nil || unescapeSlug(match[1]) != slug {
			continue
		}
		number, err := strconv.Atoi(match[2])
		if err != nil || number <= 0 {
			continue
		}
		seen[number] = true
		if strings.TrimSpace(attributes["data-"+translation]) == "0" {
			unavailable[number] = true
		}
	}
	numbers := make([]int, 0, len(seen))
	for number := range seen {
		if !unavailable[number] {
			numbers = append(numbers, number)
		}
	}
	return numbers
}

func pageEpisodeNumber(page string) (int, bool) {
	match := episodeNumberRE.FindStringSubmatch(page)
	if match == nil {
		return 0, false
	}
	number, err := strconv.Atoi(match[1])
	return number, err == nil && number > 0
}

// extractServerGroups retains the order in the page because it is also the
// site's server preference order. Only server items inside a sub or dub group
// are used; duplicate embeds are removed per language.
func extractServerGroups(page string) map[string][]string {
	groups := map[string][]string{"sub": {}, "dub": {}}
	seen := map[string]bool{}
	current := ""
	for _, tag := range startTagRE.FindAllString(page, -1) {
		lower := strings.ToLower(tag)
		if !strings.Contains(lower, "data-type") && !strings.Contains(lower, "data-link-id") {
			continue
		}
		attributes := parseAttributes(tag)
		if kind, ok := attributes["data-type"]; ok {
			kind = strings.ToLower(strings.TrimSpace(kind))
			current = ""
			if _, known := groups[kind]; known && hasClass(attributes, "type") {
				current = kind
			}
			continue
		}
		if current == "" {
			continue
		}
		embed := decodeServerLink(attributes["data-link-id"])
		if embed == "" || seen[current+" "+embed] {
			continue
		}
		seen[current+" "+embed] = true
		groups[current] = append(groups[current], embed)
	}
	return groups
}

// decodeServerLink accepts the site's base64-encoded embed URL, or a plain one.
func decodeServerLink(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	value := raw
	if !strings.HasPrefix(raw, "//") && !strings.HasPrefix(raw, "http://") && !strings.HasPrefix(raw, "https://") {
		value = ""
		for _, encoding := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
			if decoded, err := encoding.DecodeString(raw); err == nil {
				value = strings.TrimSpace(string(decoded))
				break
			}
		}
	}
	if strings.HasPrefix(value, "//") {
		value = "https:" + value
	}
	parsed, err := url.Parse(value)
	if err != nil || (parsed.Scheme != "https" && parsed.Scheme != "http") || parsed.Hostname() == "" || parsed.User != nil {
		return ""
	}
	return parsed.String()
}

func normalizeTranslation(value string) string {
	if strings.EqualFold(strings.TrimSpace(value), "dub") {
		return "dub"
	}
	return "sub"
}

// embedHosts lists the exact player hosts AniNeko's server lists link to.
var embedHosts = map[string]string{
	"megaplay.buzz": "megaplay",
	"en.embedz.net": "embedz",
}

func resolveEmbedHost(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme != "https" || parsed.User != nil || parsed.Port() != "" {
		return ""
	}
	return embedHosts[strings.ToLower(parsed.Hostname())]
}

func slugFromWatchURL(raw string) string {
	match := watchPathRE.FindStringSubmatch(raw)
	if len(match) < 2 {
		return ""
	}
	return strings.TrimSpace(unescapeSlug(match[1]))
}

// unescapeSlug keeps ids readable and avoids double-escaping slugs such as
// "magical%e2%98%85explorer" when watch URLs are rebuilt.
func unescapeSlug(raw string) string {
	value, err := url.PathUnescape(raw)
	if err != nil {
		return raw
	}
	return value
}
