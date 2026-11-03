package server_test

import (
	"encoding/base64"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/brian-ding/sov/internal/config"
	"github.com/brian-ding/sov/internal/server"
)

const (
	accessToken = "testtoken123"
	testSecret  = "0123456789abcdef0123456789abcdef"
	segmentBody = "SEGMENTDATA"
	logoBody    = "\x89PNG\r\n\x1a\nlogo"
	keyBody     = "0123456789abcdef"
	initBody    = "INITSEGMENT"
)

var (
	logoPattern = regexp.MustCompile(`tvg-logo="([^"]+)"`)
	uriPattern  = regexp.MustCompile(`URI="([^"]+)"`)
)

func newTestConfig(upstreamURL string) *config.Config {
	cfg := config.Default()
	cfg.Secret = testSecret
	cfg.AccessToken = accessToken
	cfg.AllowPrivateUpstreams = true
	cfg.PlaylistCacheTTL = config.Duration(time.Minute)
	cfg.ManifestCacheTTL = config.Duration(time.Minute)
	cfg.Sources = []config.Source{{
		ID:   "us",
		Name: "United States",
		URL:  upstreamURL + "/playlist.m3u",
	}}
	return cfg
}

func newUpstream(t *testing.T, playlistHits, variantHits *atomic.Int64) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/playlist.m3u":
			playlistHits.Add(1)
			w.Header().Set("Content-Type", "audio/x-mpegurl")
			_, _ = io.WriteString(w, "#EXTM3U\n"+
				"#EXTINF:-1 tvg-logo=\"/logo.png\" group-title=\"Test\",Test Channel\n"+
				"/variant.m3u8\n")
		case "/variant.m3u8":
			variantHits.Add(1)
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, "#EXTM3U\n"+
				"#EXT-X-VERSION:3\n"+
				"#EXT-X-KEY:METHOD=AES-128,URI=\"/key.bin\"\n"+
				"#EXT-X-MAP:URI=\"init.mp4\"\n"+
				"#EXTINF:4.0,\n"+
				"seg1.ts\n")
		case "/seg1.ts":
			w.Header().Set("Content-Type", "video/mp2t")
			if r.Header.Get("Range") == "bytes=0-3" {
				w.Header().Set("Content-Range", "bytes 0-3/11")
				w.WriteHeader(http.StatusPartialContent)
				_, _ = io.WriteString(w, "SEGM")
				return
			}
			_, _ = io.WriteString(w, segmentBody)
		case "/logo.png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = io.WriteString(w, logoBody)
		case "/key.bin":
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = io.WriteString(w, keyBody)
		case "/init.mp4":
			w.Header().Set("Content-Type", "video/mp4")
			_, _ = io.WriteString(w, initBody)
		default:
			http.NotFound(w, r)
		}
	}))
}

func doGet(t *testing.T, rawURL string, headers map[string]string) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, rawURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, body
}

func lastURILine(body string) string {
	lines := strings.Split(body, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line != "" && !strings.HasPrefix(line, "#") {
			return line
		}
	}
	return ""
}

func TestEndToEnd(t *testing.T) {
	var playlistHits, variantHits atomic.Int64
	upstream := newUpstream(t, &playlistHits, &variantHits)
	defer upstream.Close()

	app := server.New(newTestConfig(upstream.URL), slog.New(slog.NewTextHandler(io.Discard, nil)))
	front := httptest.NewServer(app.Handler())
	defer front.Close()
	base := front.URL + "/t/" + accessToken

	// Landing page and health.
	if resp, _ := doGet(t, base+"/", nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("index status = %d", resp.StatusCode)
	}
	if resp, _ := doGet(t, front.URL+"/", nil); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("index without token status = %d", resp.StatusCode)
	}
	if resp, _ := doGet(t, front.URL+"/healthz", nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("health status = %d", resp.StatusCode)
	}

	// Playlist is fetched and rewritten.
	resp, body := doGet(t, base+"/playlist/us.m3u", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("playlist status = %d body=%s", resp.StatusCode, body)
	}
	text := string(body)
	if !strings.Contains(text, "/s/us/") {
		t.Fatalf("playlist was not rewritten:\n%s", text)
	}
	logoMatch := logoPattern.FindStringSubmatch(text)
	if len(logoMatch) != 2 || !strings.Contains(logoMatch[1], "/s/us/") {
		t.Fatalf("logo was not rewritten:\n%s", text)
	}
	channelURL := lastURILine(text)
	if !strings.Contains(channelURL, "/s/us/") {
		t.Fatalf("channel URL was not rewritten: %q", channelURL)
	}

	// Logo and playlist URL go through the proxy.
	if resp, got := doGet(t, logoMatch[1], nil); resp.StatusCode != http.StatusOK || string(got) != logoBody {
		t.Fatalf("logo proxy failed: status=%d body=%q", resp.StatusCode, got)
	}
	if resp, _ := doGet(t, base+"/playlist/us.m3u", nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("cached playlist status = %d", resp.StatusCode)
	}
	if playlistHits.Load() != 1 {
		t.Fatalf("playlist upstream hits = %d, want 1 (cache miss?)", playlistHits.Load())
	}

	// Variant manifest: all URI references are proxied.
	resp, body = doGet(t, channelURL, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("variant status = %d body=%s", resp.StatusCode, body)
	}
	variant := string(body)
	uris := uriPattern.FindAllStringSubmatch(variant, -1)
	if len(uris) != 2 {
		t.Fatalf("expected key and init URIs, got %d:\n%s", len(uris), variant)
	}
	for _, match := range uris {
		if !strings.Contains(match[1], "/s/us/") {
			t.Fatalf("manifest URI was not rewritten: %q", match[1])
		}
	}
	segmentURL := lastURILine(variant)
	if !strings.Contains(segmentURL, "/s/us/") {
		t.Fatalf("segment URL was not rewritten: %q", segmentURL)
	}

	// Manifest is served from cache on the second request.
	if resp, _ := doGet(t, channelURL, nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("cached variant status = %d", resp.StatusCode)
	}
	if variantHits.Load() != 1 {
		t.Fatalf("variant upstream hits = %d, want 1 (cache miss?)", variantHits.Load())
	}

	// Segment bytes and Range passthrough.
	if resp, got := doGet(t, segmentURL, nil); resp.StatusCode != http.StatusOK || string(got) != segmentBody {
		t.Fatalf("segment proxy failed: status=%d body=%q", resp.StatusCode, got)
	}
	resp, got := doGet(t, segmentURL, map[string]string{"Range": "bytes=0-3"})
	if resp.StatusCode != http.StatusPartialContent || string(got) != "SEGM" {
		t.Fatalf("range proxy failed: status=%d body=%q", resp.StatusCode, got)
	}
	if resp.Header.Get("Content-Range") != "bytes 0-3/11" {
		t.Fatalf("Content-Range = %q", resp.Header.Get("Content-Range"))
	}

	// Key and init segment are proxied too.
	if resp, got := doGet(t, uris[0][1], nil); resp.StatusCode != http.StatusOK || string(got) != keyBody {
		t.Fatalf("key proxy failed: status=%d body=%q", resp.StatusCode, got)
	}
	if resp, got := doGet(t, uris[1][1], nil); resp.StatusCode != http.StatusOK || string(got) != initBody {
		t.Fatalf("init proxy failed: status=%d body=%q", resp.StatusCode, got)
	}

	// Query token also works.
	if resp, _ := doGet(t, front.URL+"/playlist/us.m3u?token="+accessToken, nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("query-token playlist status = %d", resp.StatusCode)
	}

	// Missing token, bad signature, and unknown source are rejected.
	if resp, _ := doGet(t, front.URL+"/playlist/us.m3u", nil); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("playlist without token status = %d", resp.StatusCode)
	}
	if resp, _ := doGet(t, front.URL+strings.TrimPrefix(segmentURL, base), nil); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("stream without token status = %d", resp.StatusCode)
	}
	encoded := base64.RawURLEncoding.EncodeToString([]byte(upstream.URL + "/seg1.ts"))
	if resp, _ := doGet(t, base+"/s/us/AAAAAAAAAAAAAAAAAAAAAA/"+encoded, nil); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("bad signature status = %d", resp.StatusCode)
	}
	if resp, _ := doGet(t, base+"/s/nope/AAAAAAAAAAAAAAAAAAAAAA/"+encoded, nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown source status = %d", resp.StatusCode)
	}
	if resp, _ := doGet(t, base+"/playlist/nope.m3u", nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown playlist status = %d", resp.StatusCode)
	}
}

func TestNoAccessToken(t *testing.T) {
	var playlistHits, variantHits atomic.Int64
	upstream := newUpstream(t, &playlistHits, &variantHits)
	defer upstream.Close()

	cfg := newTestConfig(upstream.URL)
	cfg.AccessToken = ""
	app := server.New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	front := httptest.NewServer(app.Handler())
	defer front.Close()

	resp, body := doGet(t, front.URL+"/playlist/us.m3u", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d body=%s", resp.StatusCode, body)
	}
	if strings.Contains(string(body), "/t/") {
		t.Fatalf("playlist should not contain a token prefix:\n%s", body)
	}
	if !strings.Contains(string(body), "/s/us/") {
		t.Fatalf("playlist was not rewritten:\n%s", body)
	}
}

func TestPrivateUpstreamBlocked(t *testing.T) {
	var playlistHits, variantHits atomic.Int64
	upstream := newUpstream(t, &playlistHits, &variantHits)
	defer upstream.Close()

	cfg := newTestConfig(upstream.URL)
	cfg.AllowPrivateUpstreams = false
	cfg.AccessToken = ""
	app := server.New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	front := httptest.NewServer(app.Handler())
	defer front.Close()

	resp, _ := doGet(t, front.URL+"/playlist/us.m3u", nil)
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", resp.StatusCode)
	}
	if playlistHits.Load() != 0 {
		t.Fatalf("blocked upstream was contacted %d times", playlistHits.Load())
	}
}
