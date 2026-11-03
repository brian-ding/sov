package playlist

import (
	"net/url"
	"strings"
	"testing"
)

func mustBase(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func TestRewriteM3U(t *testing.T) {
	base := mustBase(t, "https://iptv.example/lists/us.m3u")
	rewriteURL := func(ref string) string {
		abs, ok := Resolve(base, ref)
		if !ok {
			return ref
		}
		return "PROXY(" + abs + ")"
	}
	rewriteLogo := func(ref string) string {
		abs, ok := Resolve(base, ref)
		if !ok {
			return ref
		}
		return "LOGO(" + abs + ")"
	}

	input := "#EXTM3U\r\n" +
		"#EXTINF:-1 tvg-id=\"x\" tvg-logo=\"logo.png\" group-title=\"News\",Channel One\r\n" +
		"/streams/one.m3u8\r\n" +
		"#EXTINF:-1 group-title=\"Local\",Channel Two\r\n" +
		"http://origin.example/two/index.m3u8?token=a%2Fb\r\n" +
		"#EXTINF:-1,Radio\r\n" +
		"udp://239.0.0.1:1234\r\n"

	got := string(RewriteM3U([]byte(input), rewriteURL, rewriteLogo))

	for _, want := range []string{
		"#EXTM3U\n",
		"tvg-id=\"x\" tvg-logo=\"LOGO(https://iptv.example/lists/logo.png)\" group-title=\"News\",Channel One",
		"PROXY(https://iptv.example/streams/one.m3u8)",
		"PROXY(http://origin.example/two/index.m3u8?token=a%2Fb)",
		"udp://239.0.0.1:1234",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("output missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "\r") {
		t.Error("expected CRLF to be normalized")
	}
}

func TestRewriteM3UWithBOM(t *testing.T) {
	input := "\xEF\xBB\xBF#EXTM3U\n#EXTINF:-1,One\nhttps://origin.example/one.m3u8\n"
	got := string(RewriteM3U([]byte(input), func(ref string) string { return "P(" + ref + ")" }, nil))
	if strings.Contains(got, "\xEF\xBB\xBF") {
		t.Fatalf("BOM was not stripped: %q", got)
	}
	if !strings.HasPrefix(got, "#EXTM3U\n") {
		t.Fatalf("unexpected output: %q", got)
	}
	if !strings.Contains(got, "P(https://origin.example/one.m3u8)") {
		t.Fatalf("URL was not rewritten: %q", got)
	}
}

func TestRewriteM3UCommentUntouched(t *testing.T) {
	input := "#EXTM3U url-tvg=\"https://epg.example/guide.xml\"\n#EXTINF:-1,One\nhttps://origin.example/one.m3u8\n"
	got := string(RewriteM3U([]byte(input), func(ref string) string { return "P(" + ref + ")" }, nil))
	want := "#EXTM3U url-tvg=\"https://epg.example/guide.xml\"\n#EXTINF:-1,One\nP(https://origin.example/one.m3u8)\n"
	if got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestRewriteHLS(t *testing.T) {
	base := mustBase(t, "https://cdn.example/live/channel/index.m3u8")
	rewrite := func(ref string) string {
		abs, ok := Resolve(base, ref)
		if !ok {
			return ref
		}
		return "P(" + abs + ")"
	}

	input := "#EXTM3U\n" +
		"#EXT-X-VERSION:3\n" +
		"#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"a\",NAME=\"English\",URI=\"audio/en.m3u8\"\n" +
		"#EXT-X-KEY:METHOD=AES-128,URI=\"../keys/k1.bin\",IV=0x1\n" +
		"#EXT-X-MAP:URI=\"init.mp4\"\n" +
		"#EXT-X-I-FRAME-STREAM-INF:BANDWIDTH=1000,URI=\"iframe.m3u8\"\n" +
		"#EXT-X-DATERANGE:ID=\"x\",X-ASSET-URI=\"https://other.example/asset.mp4\"\n" +
		"#EXT-X-PART:DURATION=1.0,URI=\"part1.mp4\"\n" +
		"#EXT-X-PRELOAD-HINT:TYPE=PART,URI=\"part2.mp4\"\n" +
		"#EXTINF:4.0,\n" +
		"seg1.ts\n" +
		"#EXT-X-ENDLIST\n"

	got := string(RewriteHLS([]byte(input), rewrite))

	for _, want := range []string{
		`URI="P(https://cdn.example/live/channel/audio/en.m3u8)"`,
		`URI="P(https://cdn.example/live/keys/k1.bin)"`,
		`URI="P(https://cdn.example/live/channel/init.mp4)"`,
		`URI="P(https://cdn.example/live/channel/iframe.m3u8)"`,
		`X-ASSET-URI="https://other.example/asset.mp4"`,
		`URI="P(https://cdn.example/live/channel/part1.mp4)"`,
		`URI="P(https://cdn.example/live/channel/part2.mp4)"`,
		"P(https://cdn.example/live/channel/seg1.ts)",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("output missing %q:\n%s", want, got)
		}
	}
}

func TestLooksLikeHLS(t *testing.T) {
	for _, tc := range []struct {
		body string
		want bool
	}{
		{"#EXTM3U\n#EXTINF:1,\nseg.ts\n", true},
		{"\xEF\xBB\xBF  \r\n#EXTM3U\n", true},
		{"<html>nope</html>", false},
		{"", false},
	} {
		if got := LooksLikeHLS([]byte(tc.body)); got != tc.want {
			t.Errorf("LooksLikeHLS(%q) = %v, want %v", tc.body, got, tc.want)
		}
	}
}

func TestResolve(t *testing.T) {
	base := mustBase(t, "https://cdn.example/a/b/index.m3u8")

	tests := []struct {
		ref  string
		want string
		ok   bool
	}{
		{"seg.ts", "https://cdn.example/a/b/seg.ts", true},
		{"../x.ts", "https://cdn.example/a/x.ts", true},
		{"/root.ts", "https://cdn.example/root.ts", true},
		{"//other.example/x.ts", "https://other.example/x.ts", true},
		{"https://origin.example/x.ts?q=1", "https://origin.example/x.ts?q=1", true},
		{"udp://239.0.0.1:1234", "", false},
		{"rtmp://example/live", "", false},
		{"data:text/plain,x", "", false},
	}
	for _, tc := range tests {
		got, ok := Resolve(base, tc.ref)
		if ok != tc.ok || got != tc.want {
			t.Errorf("Resolve(%q) = (%q, %v), want (%q, %v)", tc.ref, got, ok, tc.want, tc.ok)
		}
	}
}

func TestHint(t *testing.T) {
	tests := []struct {
		raw            string
		addManifestExt bool
		want           string
	}{
		{"https://x.example/a/playlist", true, "playlist.m3u8"},
		{"https://x.example/a/index.m3u8?x=1", true, "index.m3u8"},
		{"https://x.example/a/seg 1.ts", false, "seg_1.ts"},
		{"https://x.example/", false, "stream"},
		{"https://x.example/a/weird?name=../../etc/passwd", false, "weird"},
	}
	for _, tc := range tests {
		if got := Hint(tc.raw, tc.addManifestExt); got != tc.want {
			t.Errorf("Hint(%q, %v) = %q, want %q", tc.raw, tc.addManifestExt, got, tc.want)
		}
	}
}
