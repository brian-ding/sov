// Package server implements the HTTP front end: playlist endpoints, signed
// HLS/segment proxying, and the small landing page.
package server

import (
	"bufio"
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/base64"
	"fmt"
	"html"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/brian-ding/sov/internal/cache"
	"github.com/brian-ding/sov/internal/config"
	"github.com/brian-ding/sov/internal/playlist"
	"github.com/brian-ding/sov/internal/sign"
)

const (
	maxEncodedURLLength = 16 << 10
	maxHintLength       = 80
	copyBufferSize      = 64 << 10
)

var hopByHopHeaders = map[string]struct{}{
	"Connection":          {},
	"Keep-Alive":          {},
	"Proxy-Authenticate":  {},
	"Proxy-Authorization": {},
	"Te":                  {},
	"Trailer":             {},
	"Transfer-Encoding":   {},
	"Upgrade":             {},
}

type manifestDoc struct {
	body     []byte
	finalURL *url.URL
}

// Server holds configuration and shared clients.
type Server struct {
	cfg     *config.Config
	log     *slog.Logger
	client  *http.Client
	sources map[string]config.Source
	cache   *cache.Cache
	signKey []byte
}

func New(cfg *config.Config, logger *slog.Logger) *Server {
	sources := make(map[string]config.Source, len(cfg.Sources))
	for _, src := range cfg.Sources {
		sources[src.ID] = src
	}

	// Keep upstream cookies in a jar. Some providers hand out a session cookie
	// on the playlist/manifest request and expect it on segment requests.
	jar, _ := cookiejar.New(nil)
	return &Server{
		cfg:     cfg,
		log:     logger,
		client:  &http.Client{Transport: newTransport(cfg.AllowPrivateUpstreams), Jar: jar},
		sources: sources,
		cache:   cache.New(2048),
		signKey: []byte(cfg.Secret),
	}
}

// Handler builds the router and middleware chain.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", s.handleIndex)
	mux.HandleFunc("GET /t/{token}", s.handleIndex)
	mux.HandleFunc("GET /t/{token}/{$}", s.handleIndex)
	mux.HandleFunc("GET /healthz", s.handleHealth)
	mux.HandleFunc("OPTIONS /", s.handleOptions)

	mux.HandleFunc("GET /playlist/{id}", s.handlePlaylist)
	mux.HandleFunc("GET /t/{token}/playlist/{id}", s.handlePlaylist)

	mux.HandleFunc("GET /s/{source}/{sig}/{encoded}", s.handleStream)
	mux.HandleFunc("GET /s/{source}/{sig}/{encoded}/{hint...}", s.handleStream)
	mux.HandleFunc("GET /t/{token}/s/{source}/{sig}/{encoded}", s.handleStream)
	mux.HandleFunc("GET /t/{token}/s/{source}/{sig}/{encoded}/{hint...}", s.handleStream)

	return s.recoverPanics(s.logRequests(mux))
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, `{"status":"ok"}`+"\n")
}

func (s *Server) handleOptions(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Methods", "GET, HEAD, OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "*")
	w.Header().Set("Access-Control-Max-Age", "86400")
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(r) {
		s.writeUnauthorized(w)
		return
	}

	var b strings.Builder
	b.WriteString("<!doctype html><html lang=\"en\"><head><meta charset=\"utf-8\">")
	b.WriteString("<meta name=\"viewport\" content=\"width=device-width,initial-scale=1\">")
	b.WriteString("<title>sov</title><style>")
	b.WriteString("body{font:16px/1.5 system-ui,sans-serif;max-width:820px;margin:3rem auto;padding:0 1.25rem;color:#1f2328}")
	b.WriteString("code{background:#f2f4f7;padding:.15rem .35rem;border-radius:4px;word-break:break-all}")
	b.WriteString("li{margin:.75rem 0}.muted{color:#656d76}a{color:#0969da}")
	b.WriteString("</style></head><body><h1>sov</h1>")
	b.WriteString("<p class=\"muted\">IPTV/HLS relay. Add one of these playlist URLs to your player.</p><ul>")

	for _, src := range s.cfg.Sources {
		link := s.playlistLink(r, src.ID)
		fmt.Fprintf(&b, "<li><strong>%s</strong><br><a href=\"%s\"><code>%s</code></a></li>",
			html.EscapeString(src.Name), html.EscapeString(link), html.EscapeString(link))
	}

	b.WriteString("</ul><p class=\"muted\">Health: <code>/healthz</code></p></body></html>")

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, b.String())
}

func (s *Server) handlePlaylist(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(r) {
		s.writeUnauthorized(w)
		return
	}

	id := strings.TrimSuffix(r.PathValue("id"), ".m3u8")
	id = strings.TrimSuffix(id, ".m3u")
	src, ok := s.sources[id]
	if !ok {
		http.Error(w, "unknown playlist", http.StatusNotFound)
		return
	}

	doc, err := s.getSourcePlaylist(r.Context(), src)
	if err != nil {
		s.log.Warn("fetch source playlist failed", "source", src.ID, "error", err)
		http.Error(w, "upstream playlist unavailable", http.StatusBadGateway)
		return
	}

	rewriteURL := func(ref string) string {
		abs, ok := playlist.Resolve(doc.finalURL, ref)
		if !ok {
			return ref
		}
		return s.proxyLink(r, src.ID, abs, playlist.Hint(abs, true))
	}

	var rewriteLogo func(string) string
	if s.cfg.ProxyLogos {
		rewriteLogo = func(ref string) string {
			abs, ok := playlist.Resolve(doc.finalURL, ref)
			if !ok {
				return ref
			}
			return s.proxyLink(r, src.ID, abs, playlist.Hint(abs, false))
		}
	}

	body := playlist.RewriteM3U(doc.body, rewriteURL, rewriteLogo)

	h := w.Header()
	h.Set("Content-Type", "application/vnd.apple.mpegurl; charset=utf-8")
	h.Set("Content-Disposition", fmt.Sprintf("inline; filename=%q", src.ID+".m3u"))
	h.Set("Cache-Control", "private, max-age=60")
	h.Set("Access-Control-Allow-Origin", "*")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

func (s *Server) handleStream(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(r) {
		s.writeUnauthorized(w)
		return
	}

	srcID := r.PathValue("source")
	src, ok := s.sources[srcID]
	if !ok {
		http.Error(w, "unknown source", http.StatusNotFound)
		return
	}

	rawURL, ok := s.verifyStreamURL(r)
	if !ok {
		http.Error(w, "invalid or missing signature", http.StatusForbidden)
		return
	}

	cacheKey := "m:" + src.ID + "\n" + rawURL
	if v, ok := s.cache.Get(cacheKey); ok {
		if doc, ok := v.(*manifestDoc); ok {
			s.writeManifest(w, r, src, doc)
			return
		}
	}

	resp, err := s.upstreamRequest(r.Context(), src, rawURL, r)
	if err != nil {
		s.log.Warn("upstream stream request failed", "source", src.ID, "host", hostOf(rawURL), "error", err)
		http.Error(w, "upstream request failed", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		s.copyRawResponse(w, resp, nil)
		return
	}

	reader := bufio.NewReaderSize(resp.Body, 32<<10)
	peeked, _ := reader.Peek(10)
	peeked = bytes.TrimSpace(bytes.TrimPrefix(peeked, []byte{0xEF, 0xBB, 0xBF}))
	isManifest := isManifestCandidate(resp, rawURL) ||
		bytes.HasPrefix(peeked, []byte("#EXTM3U"))

	if !isManifest {
		s.copyRawResponse(w, resp, reader)
		return
	}

	body, err := readLimited(reader, s.cfg.MaxManifestBytes)
	if err != nil {
		s.log.Warn("reading manifest failed", "source", src.ID, "host", hostOf(rawURL), "error", err)
		http.Error(w, "upstream manifest too large or unreadable", http.StatusBadGateway)
		return
	}

	if !playlist.LooksLikeHLS(body) {
		s.writeRawBody(w, resp, body)
		return
	}

	doc := &manifestDoc{
		body:     body,
		finalURL: resp.Request.URL,
	}
	s.cache.Set(cacheKey, doc, s.cfg.ManifestCacheTTL.Value())
	s.writeManifest(w, r, src, doc)
}

func (s *Server) writeManifest(w http.ResponseWriter, r *http.Request, src config.Source, doc *manifestDoc) {
	rewrite := func(ref string) string {
		abs, ok := playlist.Resolve(doc.finalURL, ref)
		if !ok {
			return ref
		}
		return s.proxyLink(r, src.ID, abs, playlist.Hint(abs, false))
	}
	body := playlist.RewriteHLS(doc.body, rewrite)

	h := w.Header()
	h.Set("Content-Type", "application/vnd.apple.mpegurl; charset=utf-8")
	h.Set("Cache-Control", "private, max-age=1")
	h.Set("Access-Control-Allow-Origin", "*")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

func (s *Server) getSourcePlaylist(ctx context.Context, src config.Source) (*manifestDoc, error) {
	key := "src:" + src.ID
	if v, ok := s.cache.Get(key); ok {
		if doc, ok := v.(*manifestDoc); ok {
			return doc, nil
		}
	}

	resp, err := s.upstreamRequest(ctx, src, src.URL, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("upstream returned %s", resp.Status)
	}

	body, err := readLimited(resp.Body, s.cfg.MaxManifestBytes)
	if err != nil {
		return nil, err
	}
	if !playlist.LooksLikeHLS(body) {
		return nil, fmt.Errorf("upstream did not return an M3U playlist")
	}

	doc := &manifestDoc{
		body:     body,
		finalURL: resp.Request.URL,
	}
	s.cache.Set(key, doc, s.cfg.PlaylistCacheTTL.Value())
	return doc, nil
}

func (s *Server) upstreamRequest(ctx context.Context, src config.Source, rawURL string, incoming *http.Request) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}

	req.Header.Set("Accept", "*/*")
	req.Header.Set("User-Agent", s.cfg.UserAgent)
	for k, v := range s.cfg.Headers {
		req.Header.Set(k, v)
	}
	for k, v := range src.Headers {
		req.Header.Set(k, v)
	}
	if req.Header.Get("User-Agent") == "" {
		req.Header.Set("User-Agent", config.DefaultUserAgent)
	}

	if incoming != nil {
		for _, name := range []string{"Range", "If-Range", "If-None-Match", "If-Modified-Since"} {
			if v := incoming.Header.Get(name); v != "" {
				req.Header.Set(name, v)
			}
		}
	}

	return s.client.Do(req)
}

func (s *Server) copyRawResponse(w http.ResponseWriter, resp *http.Response, body io.Reader) {
	copyResponseHeaders(w.Header(), resp.Header)
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Expose-Headers", "Content-Length, Content-Range, Accept-Ranges")
	w.WriteHeader(resp.StatusCode)
	_ = http.NewResponseController(w).Flush()

	if body == nil {
		body = resp.Body
	}
	_, _ = io.CopyBuffer(w, body, make([]byte, copyBufferSize))
}

func (s *Server) writeRawBody(w http.ResponseWriter, resp *http.Response, body []byte) {
	copyResponseHeaders(w.Header(), resp.Header)
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(body)
}

func (s *Server) verifyStreamURL(r *http.Request) (string, bool) {
	sourceID := r.PathValue("source")
	sig := r.PathValue("sig")
	encoded := r.PathValue("encoded")
	if len(sig) == 0 || len(sig) > 64 || len(encoded) == 0 || len(encoded) > maxEncodedURLLength {
		return "", false
	}

	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return "", false
	}
	payload := sourceID + "\n" + string(raw)
	if !sign.Verify(s.signKey, payload, sig) {
		return "", false
	}

	u, err := url.Parse(string(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", false
	}
	return string(raw), true
}

func (s *Server) authorized(r *http.Request) bool {
	if s.cfg.AccessToken == "" {
		return true
	}
	token := r.PathValue("token")
	if token == "" {
		token = r.URL.Query().Get("token")
	}
	return subtle.ConstantTimeCompare([]byte(token), []byte(s.cfg.AccessToken)) == 1
}

func (s *Server) writeUnauthorized(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	http.Error(w, "unauthorized: append the configured access token to the URL", http.StatusUnauthorized)
}

func (s *Server) proxyLink(r *http.Request, sourceID, rawURL, hint string) string {
	encoded := base64.RawURLEncoding.EncodeToString([]byte(rawURL))
	sig := sign.Signature(s.signKey, sourceID+"\n"+rawURL)
	hint = sanitizeHint(hint)

	var b strings.Builder
	b.WriteString(s.baseURL(r))
	b.WriteString(s.tokenPrefix())
	b.WriteString("/s/")
	b.WriteString(url.PathEscape(sourceID))
	b.WriteByte('/')
	b.WriteString(sig)
	b.WriteByte('/')
	b.WriteString(encoded)
	b.WriteByte('/')
	b.WriteString(url.PathEscape(hint))
	return b.String()
}

func (s *Server) playlistLink(r *http.Request, id string) string {
	return s.baseURL(r) + s.tokenPrefix() + "/playlist/" + url.PathEscape(id) + ".m3u"
}

func (s *Server) baseURL(r *http.Request) string {
	if s.cfg.PublicBaseURL != "" {
		return s.cfg.PublicBaseURL
	}

	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	if proto := firstHeaderValue(r.Header.Get("X-Forwarded-Proto")); proto != "" {
		scheme = proto
	}
	host := firstHeaderValue(r.Header.Get("X-Forwarded-Host"))
	if host == "" {
		host = r.Host
	}
	return scheme + "://" + host
}

func (s *Server) tokenPrefix() string {
	if s.cfg.AccessToken == "" {
		return ""
	}
	return "/t/" + url.PathEscape(s.cfg.AccessToken)
}

func (s *Server) logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &responseRecorder{ResponseWriter: w}
		next.ServeHTTP(rec, r)
		if r.URL.Path == "/healthz" {
			return
		}
		displayPath := redactPath(r.URL.Path)
		if len(displayPath) > 96 {
			displayPath = displayPath[:96] + "..."
		}
		s.log.Info("request",
			"method", r.Method,
			"path", displayPath,
			"status", rec.statusCode(),
			"bytes", rec.bytes,
			"duration", time.Since(start).Round(time.Millisecond),
			"remote", remoteIP(r),
		)
	})
}

func (s *Server) recoverPanics(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if recovered := recover(); recovered != nil {
				s.log.Error("panic serving request", "panic", recovered, "path", r.URL.Path)
				http.Error(w, "internal server error", http.StatusInternalServerError)
			}
		}()
		next.ServeHTTP(w, r)
	})
}

type responseRecorder struct {
	http.ResponseWriter
	status int
	bytes  int64
}

func (r *responseRecorder) WriteHeader(code int) {
	if r.status == 0 {
		r.status = code
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *responseRecorder) Write(p []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	n, err := r.ResponseWriter.Write(p)
	r.bytes += int64(n)
	return n, err
}

func (r *responseRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

func (r *responseRecorder) statusCode() int {
	if r.status == 0 {
		return http.StatusOK
	}
	return r.status
}

func isManifestCandidate(resp *http.Response, rawURL string) bool {
	contentType := strings.ToLower(resp.Header.Get("Content-Type"))
	if strings.Contains(contentType, "mpegurl") || strings.Contains(contentType, "vnd.apple.mpeg") {
		return true
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	ext := strings.ToLower(path.Ext(u.Path))
	return ext == ".m3u8" || ext == ".m3u"
}

func copyResponseHeaders(dst, src http.Header) {
	for key, values := range src {
		if _, skip := hopByHopHeaders[key]; skip {
			continue
		}
		switch key {
		case "Set-Cookie", "Strict-Transport-Security", "Alt-Svc", "Public-Key-Pins",
			"Access-Control-Allow-Origin", "Access-Control-Allow-Credentials",
			"Access-Control-Allow-Headers", "Access-Control-Allow-Methods",
			"Access-Control-Expose-Headers", "Access-Control-Max-Age":
			continue
		}
		for _, value := range values {
			dst.Add(key, value)
		}
	}
}

func readLimited(reader io.Reader, max int64) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(reader, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > max {
		return nil, fmt.Errorf("body exceeds %d bytes", max)
	}
	return body, nil
}

func sanitizeHint(hint string) string {
	var b strings.Builder
	for i := 0; i < len(hint) && b.Len() < maxHintLength; i++ {
		c := hint[i]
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

func redactPath(path string) string {
	if strings.HasPrefix(path, "/t/") {
		rest := path[3:]
		if i := strings.IndexByte(rest, '/'); i >= 0 {
			return "/t/<token>" + rest[i:]
		}
		return "/t/<token>"
	}
	return path
}

func firstHeaderValue(value string) string {
	if i := strings.IndexByte(value, ','); i >= 0 {
		value = value[:i]
	}
	return strings.TrimSpace(value)
}

func hostOf(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	return u.Host
}

func remoteIP(r *http.Request) string {
	if forwarded := firstHeaderValue(r.Header.Get("X-Forwarded-For")); forwarded != "" {
		return forwarded
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func newTransport(allowPrivate bool) *http.Transport {
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	tr := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           dialer.DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          200,
		MaxIdleConnsPerHost:   32,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 20 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}

	if !allowPrivate {
		tr.DialContext = guardedDialContext(dialer)
	}
	return tr
}

func guardedDialContext(dialer *net.Dialer) func(context.Context, string, string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}

		if ip := net.ParseIP(host); ip != nil {
			if blockedIP(ip) {
				return nil, fmt.Errorf("sov: refusing to connect to blocked address %s", ip)
			}
			return dialer.DialContext(ctx, network, addr)
		}

		lookupCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		ips, err := net.DefaultResolver.LookupIPAddr(lookupCtx, host)
		if err != nil {
			return nil, err
		}

		var lastErr error
		for _, candidate := range ips {
			if blockedIP(candidate.IP) {
				continue
			}
			conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(candidate.IP.String(), port))
			if err == nil {
				return conn, nil
			}
			lastErr = err
		}
		if lastErr != nil {
			return nil, lastErr
		}
		return nil, fmt.Errorf("sov: host %q resolves only to blocked addresses", host)
	}
}

func blockedIP(ip net.IP) bool {
	if ip == nil || ip.IsUnspecified() || ip.IsLoopback() || ip.IsPrivate() ||
		ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() {
		return true
	}
	if v4 := ip.To4(); v4 != nil {
		// 0.0.0.0/8, 100.64.0.0/10 (CGNAT), 224.0.0.0/4 and above.
		if v4[0] == 0 {
			return true
		}
		if v4[0] == 100 && v4[1] >= 64 && v4[1] <= 127 {
			return true
		}
		if v4[0] >= 224 {
			return true
		}
	}
	return false
}
