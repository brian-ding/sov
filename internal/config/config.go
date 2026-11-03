package config

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/textproto"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// DefaultUserAgent is used for upstream requests unless a source overrides it.
// Some IPTV origins reject Go's default user agent.
const DefaultUserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/124.0.0.0 Safari/537.36"

var (
	idPattern    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)
	tokenPattern = regexp.MustCompile(`^[A-Za-z0-9._~-]{8,128}$`)
)

// Duration is a time.Duration that unmarshals from YAML strings like "5m"
// or from integers interpreted as seconds.
type Duration time.Duration

func (d *Duration) UnmarshalYAML(value *yaml.Node) error {
	if value.Tag == "!!int" {
		var seconds int64
		if err := value.Decode(&seconds); err != nil {
			return err
		}
		*d = Duration(time.Duration(seconds) * time.Second)
		return nil
	}

	var raw string
	if err := value.Decode(&raw); err != nil {
		return err
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		*d = 0
		return nil
	}
	parsed, err := time.ParseDuration(raw)
	if err != nil {
		return fmt.Errorf("invalid duration %q: %w", raw, err)
	}
	*d = Duration(parsed)
	return nil
}

func (d Duration) Value() time.Duration { return time.Duration(d) }

// Source is one upstream M3U playlist that sov exposes to clients.
type Source struct {
	ID      string            `yaml:"id"`
	Name    string            `yaml:"name"`
	URL     string            `yaml:"url"`
	Headers map[string]string `yaml:"headers"`
}

// Config is the service configuration.
type Config struct {
	Listen                string            `yaml:"listen"`
	PublicBaseURL         string            `yaml:"public_base_url"`
	Secret                string            `yaml:"secret"`
	AccessToken           string            `yaml:"access_token"`
	UserAgent             string            `yaml:"user_agent"`
	Headers               map[string]string `yaml:"headers"`
	PlaylistCacheTTL      Duration          `yaml:"playlist_cache_ttl"`
	ManifestCacheTTL      Duration          `yaml:"manifest_cache_ttl"`
	MaxManifestBytes      int64             `yaml:"max_manifest_bytes"`
	ProxyLogos            bool              `yaml:"proxy_logos"`
	AllowPrivateUpstreams bool              `yaml:"allow_private_upstreams"`
	LogLevel              string            `yaml:"log_level"`
	Sources               []Source          `yaml:"sources"`

	// SecretGenerated reports that no secret was configured and an ephemeral
	// one was generated. Signed URLs will stop working after a restart.
	SecretGenerated bool `yaml:"-"`
}

func Default() *Config {
	return &Config{
		Listen:           ":8080",
		UserAgent:        DefaultUserAgent,
		PlaylistCacheTTL: Duration(5 * time.Minute),
		ManifestCacheTTL: Duration(1 * time.Second),
		MaxManifestBytes: 16 << 20,
		ProxyLogos:       true,
		LogLevel:         "info",
	}
}

// Load reads a YAML config file, applies environment overrides and validates it.
func Load(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}

	cfg := Default()
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(cfg); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("parse config %s: %w", path, err)
	}

	applyEnv(cfg)
	if err := cfg.finalize(); err != nil {
		return nil, err
	}
	return cfg, nil
}

func applyEnv(cfg *Config) {
	overrides := []struct {
		name string
		dst  *string
	}{
		{"SOV_LISTEN", &cfg.Listen},
		{"SOV_PUBLIC_BASE_URL", &cfg.PublicBaseURL},
		{"SOV_SECRET", &cfg.Secret},
		{"SOV_ACCESS_TOKEN", &cfg.AccessToken},
		{"SOV_LOG_LEVEL", &cfg.LogLevel},
	}
	for _, o := range overrides {
		if v := os.Getenv(o.name); v != "" {
			*o.dst = v
		}
	}
	if v := os.Getenv("SOV_ALLOW_PRIVATE_UPSTREAMS"); v != "" {
		cfg.AllowPrivateUpstreams = v == "1" || strings.EqualFold(v, "true") || strings.EqualFold(v, "yes")
	}
}

func (c *Config) finalize() error {
	c.Listen = strings.TrimSpace(c.Listen)
	if c.Listen == "" {
		c.Listen = ":8080"
	}

	c.PublicBaseURL = strings.TrimRight(strings.TrimSpace(c.PublicBaseURL), "/")
	if c.PublicBaseURL != "" {
		u, err := url.Parse(c.PublicBaseURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" ||
			u.RawQuery != "" || u.Fragment != "" {
			return fmt.Errorf("public_base_url must be an absolute http(s) URL without query or fragment, got %q", c.PublicBaseURL)
		}
	}

	c.AccessToken = strings.TrimSpace(c.AccessToken)
	if c.AccessToken != "" && !tokenPattern.MatchString(c.AccessToken) {
		return errors.New("access_token must be 8-128 characters of letters, digits, or . _ ~ -")
	}
	if strings.HasPrefix(c.AccessToken, "CHANGE_ME") {
		return errors.New("access_token is still the example placeholder; set a random value")
	}

	c.Secret = strings.TrimSpace(c.Secret)
	if strings.HasPrefix(c.Secret, "CHANGE_ME") {
		return errors.New("secret is still the example placeholder; set a random value (openssl rand -hex 32)")
	}
	if c.Secret == "" {
		generated, err := randomSecret()
		if err != nil {
			return fmt.Errorf("generate secret: %w", err)
		}
		c.Secret = generated
		c.SecretGenerated = true
	} else if len(c.Secret) < 16 {
		return errors.New("secret must be at least 16 characters; use a long random value (e.g. openssl rand -hex 32)")
	}

	c.UserAgent = strings.TrimSpace(c.UserAgent)
	if c.UserAgent == "" {
		c.UserAgent = DefaultUserAgent
	}

	if c.MaxManifestBytes <= 0 {
		c.MaxManifestBytes = 16 << 20
	}
	if c.MaxManifestBytes > 128<<20 {
		return errors.New("max_manifest_bytes must be <= 128 MiB")
	}
	if c.PlaylistCacheTTL.Value() < 0 {
		return errors.New("playlist_cache_ttl cannot be negative")
	}
	if c.ManifestCacheTTL.Value() < 0 {
		return errors.New("manifest_cache_ttl cannot be negative")
	}

	c.LogLevel = strings.ToLower(strings.TrimSpace(c.LogLevel))
	switch c.LogLevel {
	case "", "info":
		c.LogLevel = "info"
	case "debug", "warn", "error":
	default:
		return fmt.Errorf("log_level must be one of debug, info, warn, error; got %q", c.LogLevel)
	}

	if err := validateHeaders(c.Headers, "headers"); err != nil {
		return err
	}
	c.Headers = canonicalHeaders(c.Headers)

	if len(c.Sources) == 0 {
		return errors.New("at least one source is required")
	}

	seen := make(map[string]struct{}, len(c.Sources))
	for i := range c.Sources {
		src := &c.Sources[i]
		src.ID = strings.TrimSpace(src.ID)
		src.Name = strings.TrimSpace(src.Name)
		src.URL = strings.TrimSpace(src.URL)

		if !idPattern.MatchString(src.ID) {
			return fmt.Errorf("source %d: id must be 1-64 characters of letters, digits, _ or -, got %q", i+1, src.ID)
		}
		if _, ok := seen[src.ID]; ok {
			return fmt.Errorf("duplicate source id %q", src.ID)
		}
		seen[src.ID] = struct{}{}

		u, err := url.Parse(src.URL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return fmt.Errorf("source %q: url must be an absolute http(s) URL, got %q", src.ID, src.URL)
		}
		if src.Name == "" {
			src.Name = src.ID
		}
		if err := validateHeaders(src.Headers, fmt.Sprintf("source %q headers", src.ID)); err != nil {
			return err
		}
		src.Headers = canonicalHeaders(src.Headers)
	}

	return nil
}

func randomSecret() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func canonicalHeaders(headers map[string]string) map[string]string {
	if len(headers) == 0 {
		return nil
	}
	out := make(map[string]string, len(headers))
	for k, v := range headers {
		out[textproto.CanonicalMIMEHeaderKey(strings.TrimSpace(k))] = v
	}
	return out
}

func validateHeaders(headers map[string]string, label string) error {
	for k, v := range headers {
		k = strings.TrimSpace(k)
		if !validHeaderName(k) {
			return fmt.Errorf("%s: invalid header name %q", label, k)
		}
		if strings.ContainsAny(v, "\r\n") {
			return fmt.Errorf("%s: header %q contains a newline", label, k)
		}
	}
	return nil
}

func validHeaderName(name string) bool {
	if name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '-', c == '_':
		default:
			return false
		}
	}
	return true
}
