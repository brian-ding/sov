package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadDefaults(t *testing.T) {
	t.Setenv("SOV_SECRET", "")
	t.Setenv("SOV_ACCESS_TOKEN", "")
	t.Setenv("SOV_LISTEN", "")
	t.Setenv("SOV_PUBLIC_BASE_URL", "")
	t.Setenv("SOV_LOG_LEVEL", "")

	path := writeConfig(t, `
secret: "0123456789abcdef"
sources:
  - id: us
    url: https://iptv-org.github.io/iptv/countries/us.m3u
`)
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Listen != ":8080" {
		t.Errorf("Listen = %q", cfg.Listen)
	}
	if cfg.PlaylistCacheTTL.Value() != 5*time.Minute {
		t.Errorf("PlaylistCacheTTL = %v", cfg.PlaylistCacheTTL.Value())
	}
	if cfg.ManifestCacheTTL.Value() != time.Second {
		t.Errorf("ManifestCacheTTL = %v", cfg.ManifestCacheTTL.Value())
	}
	if !cfg.ProxyLogos {
		t.Error("ProxyLogos should default to true")
	}
	if cfg.UserAgent == "" {
		t.Error("UserAgent should have a default")
	}
	if cfg.Sources[0].Name != "us" {
		t.Errorf("source name = %q", cfg.Sources[0].Name)
	}
	if cfg.SecretGenerated {
		t.Error("secret should not be generated when configured")
	}
}

func TestLoadCustomValuesAndEnv(t *testing.T) {
	t.Setenv("SOV_ACCESS_TOKEN", "super-secret-token")
	t.Setenv("SOV_LISTEN", "127.0.0.1:9999")

	path := writeConfig(t, `
listen: ":8080"
public_base_url: "https://tv.example.com/"
secret: "0123456789abcdef"
playlist_cache_ttl: 10m
manifest_cache_ttl: 2
max_manifest_bytes: 1024
proxy_logos: false
sources:
  - id: us
    name: United States
    url: https://example.com/us.m3u
    headers:
      referer: https://example.com/
`)
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Listen != "127.0.0.1:9999" {
		t.Errorf("Listen env override failed: %q", cfg.Listen)
	}
	if cfg.PublicBaseURL != "https://tv.example.com" {
		t.Errorf("PublicBaseURL = %q", cfg.PublicBaseURL)
	}
	if cfg.AccessToken != "super-secret-token" {
		t.Errorf("AccessToken = %q", cfg.AccessToken)
	}
	if cfg.PlaylistCacheTTL.Value() != 10*time.Minute {
		t.Errorf("PlaylistCacheTTL = %v", cfg.PlaylistCacheTTL.Value())
	}
	if cfg.ManifestCacheTTL.Value() != 2*time.Second {
		t.Errorf("ManifestCacheTTL = %v", cfg.ManifestCacheTTL.Value())
	}
	if cfg.MaxManifestBytes != 1024 {
		t.Errorf("MaxManifestBytes = %d", cfg.MaxManifestBytes)
	}
	if cfg.ProxyLogos {
		t.Error("ProxyLogos should be false")
	}
	if cfg.Sources[0].Headers["Referer"] != "https://example.com/" {
		t.Errorf("headers were not canonicalized: %#v", cfg.Sources[0].Headers)
	}
}

func TestGeneratedSecret(t *testing.T) {
	t.Setenv("SOV_SECRET", "")
	path := writeConfig(t, `
secret: ""
sources:
  - id: us
    url: https://example.com/us.m3u
`)
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.SecretGenerated {
		t.Error("SecretGenerated = false, want true")
	}
	if len(cfg.Secret) != 64 {
		t.Errorf("generated secret length = %d, want 64", len(cfg.Secret))
	}
}

func TestValidationErrors(t *testing.T) {
	t.Setenv("SOV_SECRET", "")
	tests := []struct {
		name string
		body string
		want string
	}{
		{
			name: "no sources",
			body: `secret: "0123456789abcdef"`,
			want: "at least one source",
		},
		{
			name: "duplicate id",
			body: `secret: "0123456789abcdef"
sources:
  - id: us
    url: https://example.com/a.m3u
  - id: us
    url: https://example.com/b.m3u`,
			want: "duplicate source id",
		},
		{
			name: "bad source scheme",
			body: `secret: "0123456789abcdef"
sources:
  - id: us
    url: ftp://example.com/a.m3u`,
			want: "absolute http(s) URL",
		},
		{
			name: "short secret",
			body: `secret: "short"
sources:
  - id: us
    url: https://example.com/a.m3u`,
			want: "secret must be at least 16",
		},
		{
			name: "bad token",
			body: `secret: "0123456789abcdef"
access_token: "has space"
sources:
  - id: us
    url: https://example.com/a.m3u`,
			want: "access_token",
		},
		{
			name: "placeholder secret",
			body: `secret: "CHANGE_ME_run_openssl_rand_hex_32"
sources:
  - id: us
    url: https://example.com/a.m3u`,
			want: "example placeholder",
		},
		{
			name: "placeholder token",
			body: `secret: "0123456789abcdef"
access_token: "CHANGE_ME_token_0123456789abcdef"
sources:
  - id: us
    url: https://example.com/a.m3u`,
			want: "example placeholder",
		},
		{
			name: "unknown field",
			body: `secret: "0123456789abcdef"
nope: true
sources:
  - id: us
    url: https://example.com/a.m3u`,
			want: "field nope not found",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Load(writeConfig(t, tc.body))
			if err == nil {
				t.Fatal("expected an error")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %q, want substring %q", err, tc.want)
			}
		})
	}
}
