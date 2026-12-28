# sov

A small self-hosted IPTV/HLS relay. It takes an upstream M3U playlist, rewrites every channel and segment URL to point at your server, and streams the bytes through. Put it on a VM with good connectivity to both the origin and your TV, and your player only ever talks to your domain.

```
TV in China  ──HTTPS──▶  sov on Azure East US  ──HTTP(S)──▶  origin (Canada/US/...)
```

Typical use: subscribe in your TV app to

```
https://tv.example.com/t/<token>/playlist/us.m3u
```

instead of the original `https://iptv-org.github.io/iptv/countries/us.m3u`.

## What it does

- Fetches source M3U playlists and rewrites channel URLs, relative URLs, and `tvg-logo` images.
- Proxies HLS master/media playlists and rewrites every URI inside them: variants, segments, `EXT-X-KEY`, `EXT-X-MAP`, `EXT-X-MEDIA`, LL-HLS parts, preload hints, and rendition reports.
- Streams segments without buffering the whole file; passes through `Range` requests.
- Keeps a small manifest cache so several players do not hammer the origin.
- Keeps upstream cookies (some providers issue a session cookie).
- Supports per-source `User-Agent`, `Referer`, and other headers.
- Signs every proxied URL with HMAC-SHA256, so the service cannot be used as an open proxy even if someone finds it.
- Optional URL access token and automatic HTTPS via Caddy.
- Blocks loopback/private/link-local upstream addresses by default (SSRF protection).
- No transcoding: it only relays. Your VM mainly needs bandwidth.

## Architecture

```mermaid
flowchart LR
    subgraph HOME["Home network (China)"]
        TV["TV / IPTV player"]
    end

    subgraph VM["Azure East US VM"]
        CADDY["Caddy<br/>HTTPS :443"]
        SOV["sov<br/>playlist + HLS proxy :8080"]
        CACHE[("In-memory TTL cache<br/>source playlists + manifests")]
        CADDY -->|"reverse proxy"| SOV
        SOV <--> CACHE
    end

    subgraph UPSTREAM["Upstream internet"]
        SRC["iptv-org<br/>source .m3u"]
        ORIGIN["Channel origin / CDN<br/>manifests, keys, init, segments"]
        ASSETS["Logo hosts"]
    end

    TV -->|"1. request playlist / segments"| CADDY
    CADDY --> SOV
    SOV -->|"2. fetch source playlist"| SRC
    SOV -->|"3. fetch manifest / key / segment"| ORIGIN
    SOV -.->|"proxy logos"| ASSETS
    SOV -->|"4. rewritten playlist / manifest<br/>or raw bytes"| CADDY
    CADDY -->|"5. HTTPS response"| TV
```

The important part is that the TV **only ever talks to Caddy**. It never talks to
iptv-org, the Canadian origin, logo hosts, or key servers directly.

### Playback sequence

```mermaid
sequenceDiagram
    autonumber
    participant TV as TV / player
    participant C as Caddy (HTTPS)
    participant S as sov
    participant P as iptv-org
    participant O as Channel origin

    TV->>C: GET /t/TOKEN/playlist/us.m3u
    C->>S: reverse proxy
    S->>P: GET us.m3u (cached for 5m)
    P-->>S: channel list
    S-->>TV: rewritten M3U, every URL points to sov

    TV->>C: GET /t/TOKEN/s/us/SIG/BASE64/index.m3u8
    C->>S: reverse proxy
    S->>O: GET upstream manifest
    O-->>S: HLS manifest
    S-->>TV: manifest with key, init, variant,<br/>and segment URIs rewritten

    TV->>C: GET /t/TOKEN/s/us/SIG/BASE64/segment.ts
    C->>S: reverse proxy
    S->>O: GET segment (Range passed through)
    O-->>S: segment bytes
    S-->>TV: segment bytes
```

### What happens when you select a channel

The source `.m3u` is only a catalogue. Fetching it does **not** start any video
streams. It returns thousands of `#EXTINF` entries, each with a channel name and
a URL. sov rewrites those URLs and returns the list to the player.

When the user selects a channel, the player starts a normal HLS session against
the rewritten URL:

```mermaid
sequenceDiagram
    autonumber
    participant TV as TV / player
    participant C as Caddy
    participant S as sov
    participant O as Channel origin

    Note over TV: User selects "USA NBA"
    TV->>C: GET /t/TOKEN/s/us/SIG/B64/index.m3u8
    C->>S: reverse proxy
    S->>O: GET upstream master manifest
    O-->>S: variant list
    S-->>TV: rewritten variant URLs

    TV->>C: GET /t/TOKEN/s/us/SIG/B64/720p.m3u8
    C->>S: reverse proxy
    S->>O: GET media playlist
    O-->>S: segment list
    S-->>TV: rewritten segment URLs

    opt encrypted or fMP4
        TV->>C: GET key.bin / init.mp4
        C->>S: reverse proxy
        S->>O: GET key / init
        O-->>S: bytes
        S-->>TV: bytes
    end

    loop Each segment (~2-6s)
        TV->>C: GET segment.ts
        C->>S: reverse proxy
        S->>O: GET segment.ts (Range passed through)
        O-->>S: video bytes
        S-->>TV: video bytes
    end

    loop Every target duration
        TV->>C: GET media playlist again
        C->>S: reverse proxy (1s cache)
        S->>O: GET updated media playlist
        S-->>TV: next segment list
    end
```

Only the selected channel is fetched. The other channels in the `.m3u` stay as
metadata until the user switches to them. Changing channels cancels the old HLS
requests and starts the same flow for the new channel.

### URL transformation

```text
Source playlist
  https://iptv-org.github.io/iptv/countries/us.m3u
      │
      │  sov rewrites each channel
      ▼
Channel URL shown to the TV
  https://tv.example.com/t/TOKEN/s/us/SIG/BASE64/index.m3u8
      │
      │  sov fetches the real upstream URL and rewrites it too
      ▼
Manifest shown to the TV
  #EXT-X-KEY:URI="https://tv.example.com/t/TOKEN/s/us/SIG/BASE64/key.bin"
  #EXTINF:6,
  https://tv.example.com/t/TOKEN/s/us/SIG/BASE64/segment.ts
```

- `TOKEN` gates access to the service.
- `SIG` is an HMAC over the source ID and the real upstream URL, so sov cannot
  be tricked into proxying arbitrary addresses.
- `BASE64` carries the real upstream URL, including its query string.
- `source` (`us`) selects the configured upstream headers.

## Quick start (local)

Requires Go 1.24+.

```sh
cp config.example.yaml config.yaml

export SOV_SECRET="$(openssl rand -hex 32)"
export SOV_ACCESS_TOKEN="$(openssl rand -hex 16)"

go run ./cmd/sov -config config.yaml
```

Then:

```sh
curl http://127.0.0.1:8080/healthz

# token comes from SOV_ACCESS_TOKEN
curl -s http://127.0.0.1:8080/t/<token>/playlist/us.m3u | head

# open the landing page in a browser for ready-to-copy links
open http://127.0.0.1:8080/t/<token>/
```

The example config contains `CHANGE_ME` placeholders. They are rejected unless `SOV_SECRET` / `SOV_ACCESS_TOKEN` (which override the file) are set. Generate real values.

## Deploy on the Azure VM

For a production deployment that uses Podman, an existing nginx + certbot setup,
and a private Azure Container Registry instead of Docker Compose/Caddy, see
[`deploy/prod/README.md`](deploy/prod/README.md).

The included `docker-compose.yml` runs sov plus Caddy. Caddy obtains and renews a Let's Encrypt certificate for your domain automatically.

### 1. DNS and firewall

- Create an `A` record such as `tv.example.com` pointing to the VM's public IP.
- In the Azure NSG (and any OS firewall such as `ufw`), allow inbound TCP `80` and `443`, and UDP `443` (HTTP/3). Keep SSH limited to your own IPs.
- Do not put the domain behind a buffering CDN for live streams. If you use Cloudflare, start with DNS-only (grey cloud) and test; proxied mode can add latency/buffering and complicates ACME.

### 2. Install Docker

On Ubuntu:

```sh
sudo apt update
sudo apt install -y ca-certificates curl git
curl -fsSL https://get.docker.com | sudo sh
sudo usermod -aG docker "$USER"
newgrp docker
```

### 3. Configure and start

```sh
git clone <your-repo-url> sov
cd sov

cp config.example.yaml config.yaml
cp .env.example .env

SECRET="$(openssl rand -hex 32)"
TOKEN="$(openssl rand -hex 16)"
sed -i "s|^SOV_SECRET=.*|SOV_SECRET=$SECRET|" .env
sed -i "s|^SOV_ACCESS_TOKEN=.*|SOV_ACCESS_TOKEN=$TOKEN|" .env
sed -i "s|^DOMAIN=.*|DOMAIN=tv.example.com|" .env

docker compose up -d --build
docker compose logs -f caddy
```

Caddy needs a few seconds to get the certificate. Then verify:

```sh
curl https://tv.example.com/healthz
```

Open `https://tv.example.com/t/<token>/` in a browser. It lists the playlist URLs for every configured source.

If the certificate fails, check that DNS already points at the VM, ports 80/443 are reachable from the internet, and Caddy's logs (`docker compose logs caddy`).

### 4. Add the playlist to your TV

Use the URL shown on the landing page, for example:

```
https://tv.example.com/t/<token>/playlist/us.m3u
```

Add it as an M3U playlist in TiviMate, IPTV Smarters, Channels, VLC, or your TV's built-in player. Add multiple sources as separate playlists if you want US, UK, and Canada lists side by side. The playlist is a normal M3U; the player will fetch channel manifests and segments through the same domain.

## Configuration

`config.yaml` is parsed strictly: unknown keys are an error, which catches typos. Environment variables override the listed fields.

| Key | Default | Meaning |
| --- | --- | --- |
| `listen` | `:8080` | HTTP listen address. Caddy proxies to `sov:8080` in Compose. |
| `public_base_url` | empty | Fixed public URL for generated links. Empty means derive from `X-Forwarded-Host`/`X-Forwarded-Proto` or `Host`. |
| `secret` | required | HMAC key for signed stream URLs. `SOV_SECRET` overrides. Keep it stable. |
| `access_token` | empty | If set, all endpoints require `/t/<token>/`. `SOV_ACCESS_TOKEN` overrides. |
| `user_agent` | browser UA | Default upstream User-Agent. |
| `headers` | empty | Extra headers on every upstream request. |
| `playlist_cache_ttl` | `5m` | How long to cache a source `.m3u`. `0s` disables. |
| `manifest_cache_ttl` | `1s` | How long to cache upstream HLS manifests. Segments are never cached. |
| `proxy_logos` | `true` | Proxy `tvg-logo` images too. |
| `allow_private_upstreams` | `false` | Allow upstreams on loopback/private/link-local IPs. Only enable for LAN sources. |
| `max_manifest_bytes` | `16777216` | Maximum playlist/manifest body size. |
| `log_level` | `info` | `debug`, `info`, `warn`, or `error`. |
| `sources[]` | required | `id`, `name`, `url`, optional per-source `headers`. |

Per-source headers are the usual fix when a channel works in one player but not through the relay:

```yaml
sources:
  - id: us
    name: United States
    url: https://iptv-org.github.io/iptv/countries/us.m3u
    headers:
      Referer: https://example.com/
      User-Agent: "VLC/3.0.20 LibVLC/3.0.20"
```

Environment-only overrides: `SOV_LISTEN`, `SOV_PUBLIC_BASE_URL`, `SOV_SECRET`, `SOV_ACCESS_TOKEN`, `SOV_LOG_LEVEL`, `SOV_ALLOW_PRIVATE_UPSTREAMS=true`.

## How URLs work

For each channel in the source playlist, sov generates:

```
/t/<token>/s/<source>/<hmac>/<base64url(upstream-url)>/<filename-hint>
```

- `source` selects the header profile.
- `hmac` covers `source + "\n" + upstream-url`.
- `base64url` carries the URL without query-string escaping problems.
- `filename-hint` is cosmetic (for players that like a `.m3u8`/`.ts` suffix) and is not trusted.

The signature means only URLs that sov itself produced are proxied. Access without the token gets `401`; a modified URL gets `403`.

## Performance notes for China

The relay removes the direct China → Canada/US-origin path, but it does not create bandwidth. Azure East US → mainland China can still be slow or congested at peak times.

1. **Enable BBR on the VM.** It often improves long-fat-path throughput significantly:

   ```sh
   sudo tee /etc/sysctl.d/99-bbr.conf >/dev/null <<'EOF'
   net.core.default_qdisc=fq
   net.ipv4.tcp_congestion_control=bbr
   EOF
   sudo sysctl --system
   sysctl net.ipv4.tcp_congestion_control   # should print bbr
   ```

2. **Test the relay path, not just the origin.** From your home network, measure a segment through the proxy versus the origin directly. Some channels may be slower through the VM; use per-source playlists or remove those channels.

3. **Consider region.** If the channel is not US-geo-locked, a VM in Hong Kong, Japan, Korea, or Singapore is usually much faster to mainland China than East US. Keep East US when the origin requires a US IP. You can also run two sov instances and choose per playlist.

4. **Mind VM network limits.** Azure caps network throughput by VM size. A 1 vCPU/1 GB VM is enough CPU for several direct streams, but check its network bandwidth cap and your Azure egress bill. No transcoding is done, so 4K still costs its original bitrate in both directions.

5. **Increase the player buffer** (TiviMate, for example) to ride out short spikes.

6. **Avoid buffering proxies/CDNs** in front of live HLS. The Caddy config uses `flush_interval -1` so bytes are forwarded immediately.

7. **Prefer IPv4 for the domain if mainland IPv6 routes are poor.** Test both; an `A` record alone is often simplest.

## Security notes

- Treat the access token and the full playlist URL as a password. Anyone with it can use your relay and consume your bandwidth.
- Keep `secret` stable and private. Changing it invalidates existing stream URLs; the TV will pick up new ones the next time it refreshes the playlist.
- Do not expose the service without `access_token` on the public internet.
- `allow_private_upstreams` is off by default. Turning it on lets a malicious playlist reach your LAN/cloud metadata endpoints.
- TLS is terminated by Caddy. Do not expose sov's port 8080 publicly; Compose only publishes Caddy's ports.
- Only relay content you are allowed to access. A proxy can bypass geo-restrictions and may violate the origin's terms of service. This project does not grant any rights to the streams.

## Troubleshooting

| Symptom | Likely cause / fix |
| --- | --- |
| `401 unauthorized` | Missing/wrong token. Use the `/t/<token>/...` URL or `?token=...`. |
| `403 invalid or missing signature` | URL was edited, or `secret` changed. Re-fetch the playlist. |
| `404 unknown playlist` | Source `id` does not match; check `config.yaml`. |
| Playlist works, channels fail with `502` | Origin is down, geo-blocked, or needs headers. Check `docker compose logs sov` for the upstream error; add `headers` to that source. |
| Log says `resolves only to blocked addresses` | Origin resolves to loopback/private (or a DNS blackhole). That is intentional; only enable `allow_private_upstreams` for trusted LAN sources. |
| Caddy certificate error | DNS not pointing at the VM yet, or ports 80/443 blocked. Use `docker compose logs caddy`. |
| Streams stall after a few seconds | Upstream/VM bandwidth, Azure egress throttling, or a buffering proxy. Test with `curl -o /dev/null` and tune BBR/region/player buffer. |
| One channel needs cookies | sov keeps upstream cookies in a jar automatically; make sure the playlist/manifest and segments go to the same origin host. |
| Config fails to start | `unknown field`/`CHANGE_ME` messages are intentional. Update the config or env values. |

Useful commands:

```sh
docker compose ps
docker compose logs -f sov
docker compose logs -f caddy
curl -sS -o /dev/null -w '%{http_code} %{time_total}s\n' https://tv.example.com/healthz
```

## Non-Docker install (optional)

Build once and use the supplied systemd unit:

```sh
make build
sudo useradd --system --no-create-home --shell /usr/sbin/nologin sov
sudo install -m 0755 bin/sov /usr/local/bin/sov
sudo install -d -m 0750 /etc/sov
sudo cp config.example.yaml /etc/sov/config.yaml
sudo cp .env.example /etc/sov/sov.env   # then edit secret/token
sudo install -m 0644 deploy/sov.service /etc/systemd/system/sov.service
sudo systemctl daemon-reload
sudo systemctl enable --now sov
```

Install Caddy separately and use `deploy/Caddyfile` (it proxies to `127.0.0.1:8080`). Set `DOMAIN` in Caddy's environment (for example `/etc/caddy/environment`) or replace `{$DOMAIN}` with your hostname. Make sure the `sov` user can read `/etc/sov/config.yaml` and `sov.env`.

## Development

```sh
make test
make vet
make build
```

Layout:

```
cmd/sov/            entrypoint and graceful shutdown
internal/config/    strict YAML config, env overrides, validation
internal/server/    HTTP routes, upstream client, SSRF guard, caching
internal/playlist/  M3U and HLS rewriting logic
internal/sign/      HMAC-signed proxy URLs
internal/cache/     bounded TTL cache
```

Tests use a fake upstream and cover playlist rewriting, HLS attributes, signatures, token enforcement, caching, logo/key/init/segment proxying, and `Range` passthrough.

## Limitations

- No transcoding, remuxing, DRM handling, or EPG/XMLTV proxying.
- No disk cache for VOD segments; live segments are streamed straight through.
- No per-user accounts or quotas; one token protects the whole service.
- Per-channel `#EXTVLCOPT` headers (`http-user-agent`, `http-referrer`, ...) are not applied. Use source-level `headers` instead.
- Manifest cookies are shared per origin across sources.
- HLS is the target. Direct MP4/TS URLs generally pass through, but nothing is rewritten inside them.
