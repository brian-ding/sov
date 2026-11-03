// Package playlist rewrites M3U channel lists and HLS manifests so that every
// fetchable URL points back through the proxy.
package playlist

import (
	"bytes"
	"net/url"
	"path"
	"regexp"
	"strings"
)

var (
	logoAttr = regexp.MustCompile(`(?i)tvg-logo="[^"]*"`)
	uriAttr  = regexp.MustCompile(`(^|[,:])URI="[^"]*"`)
)

// LooksLikeHLS reports whether body starts with the HLS/M3U magic header.
func LooksLikeHLS(body []byte) bool {
	trimmed := bytes.TrimSpace(bytes.TrimPrefix(body, []byte{0xEF, 0xBB, 0xBF}))
	return bytes.HasPrefix(trimmed, []byte("#EXTM3U"))
}

// RewriteM3U rewrites an IPTV playlist. Non-comment lines are passed to
// rewriteURL; tvg-logo values are passed to rewriteLogo when it is non-nil.
// Callbacks receive the original (possibly relative) reference and must return
// the replacement, or the original value if it should not be proxied.
func RewriteM3U(body []byte, rewriteURL, rewriteLogo func(string) string) []byte {
	lines := splitLines(body)
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}

		if strings.HasPrefix(trimmed, "#") {
			if rewriteLogo != nil && strings.HasPrefix(strings.ToUpper(trimmed), "#EXTINF:") {
				lines[i] = replaceQuoted(line, logoAttr, rewriteLogo)
			}
			continue
		}

		lines[i] = rewriteURL(trimmed)
	}
	return []byte(strings.Join(lines, "\n"))
}

// RewriteHLS rewrites every URI in an HLS manifest: plain URI lines and the
// URI="..." attribute used by EXT-X-KEY, EXT-X-MAP, EXT-X-MEDIA, LL-HLS parts,
// rendition reports and similar tags.
func RewriteHLS(body []byte, rewrite func(string) string) []byte {
	lines := splitLines(body)
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}

		if strings.HasPrefix(trimmed, "#") {
			if strings.Contains(trimmed, `URI="`) {
				lines[i] = replaceQuoted(line, uriAttr, rewrite)
			}
			continue
		}

		lines[i] = rewrite(trimmed)
	}
	return []byte(strings.Join(lines, "\n"))
}

// Resolve resolves ref against base and returns an absolute http(s) URL. It
// returns false for unsupported schemes (udp://, rtmp://, skd://, ...).
func Resolve(base *url.URL, ref string) (string, bool) {
	ref = strings.TrimSpace(ref)
	if ref == "" || base == nil {
		return "", false
	}
	parsed, err := url.Parse(ref)
	if err != nil {
		return "", false
	}
	abs := base.ResolveReference(parsed)
	if abs.Scheme != "http" && abs.Scheme != "https" || abs.Host == "" {
		return "", false
	}
	return abs.String(), true
}

// Hint returns a safe filename-like suffix for a proxied URL. It is cosmetic,
// but some players like to see a .m3u8/.ts extension. If addManifestExt is
// true and the name has no extension, .m3u8 is appended.
func Hint(raw string, addManifestExt bool) string {
	parsed, err := url.Parse(raw)
	if err != nil {
		return "stream"
	}
	name := path.Base(parsed.Path)
	if name == "." || name == "/" || name == "" {
		name = "stream"
	}
	if addManifestExt && !strings.Contains(name, ".") {
		name += ".m3u8"
	}

	var b strings.Builder
	for i := 0; i < len(name) && b.Len() < 64; i++ {
		c := name[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '.', c == '_', c == '-':
			b.WriteByte(c)
		default:
			b.WriteByte('_')
		}
	}
	out := strings.Trim(b.String(), ".")
	if out == "" {
		return "stream"
	}
	return out
}

func splitLines(body []byte) []string {
	normalized := strings.ReplaceAll(string(body), "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")
	normalized = strings.TrimPrefix(normalized, "\ufeff")
	return strings.Split(normalized, "\n")
}

func replaceQuoted(line string, re *regexp.Regexp, fn func(string) string) string {
	return re.ReplaceAllStringFunc(line, func(match string) string {
		first := strings.IndexByte(match, '"')
		last := strings.LastIndexByte(match, '"')
		if first < 0 || last <= first {
			return match
		}
		value := match[first+1 : last]
		replacement := fn(value)
		if replacement == value {
			return match
		}
		return match[:first+1] + replacement + match[last:]
	})
}
