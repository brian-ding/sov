# Production deployment: Azure VM + Podman + existing nginx

Target topology:

```
TV/player
  -> https://tv.us.sobrian.net (TLS terminated by existing nginx + certbot)
  -> http://127.0.0.1:8080 (sov container on the same VM)
  -> upstream IPTV/HLS origins
```

Files in this directory:

| File | Purpose |
| --- | --- |
| `config.yaml.example` | Prod config mounted at `/etc/sov/config.yaml` on the VM. |
| `sov.env.example` | Secrets/runtime env mounted as `/etc/sov/sov.env`. |
| `sov.container.example` | Podman Quadlet unit (`/etc/containers/systemd/sov.container`), Podman 4.4+. |
| `sov.service.example` | Plain systemd unit fallback for older Podman without Quadlet (Ubuntu 20.04 / Podman 3.4.x). |
| `nginx-tv.us.sobrian.net.http.conf` | Temporary HTTP-only vhost for the first certbot run. |
| `nginx-tv.us.sobrian.net.conf` | Final TLS + reverse-proxy vhost. |
| `build-push.sh` | Build `linux/amd64` image from this repo and push to ACR. |

## 1. Azure portal: DNS, NSG, ACR

### DNS

Create an `A` record for `tv.us.sobrian.net` pointing to the VM's public IP:

- If the `us.sobrian.net` zone is in **Azure DNS**: Portal -> DNS zones -> `us.sobrian.net` -> **+ Record set** -> Name `tv`, Type `A`, TTL `300`, IP address = VM public IP (VM -> Overview -> Public IP address).
- If the zone is at another registrar, add the same `A` record there.

Verify from the dev machine:

```sh
dig +short tv.us.sobrian.net @1.1.1.1
```

### Network Security Group

Portal -> VM -> **Networking** -> **Network settings** -> inbound port rules:

- Allow TCP `80` and TCP `443` from `Any`/Internet (if already open for `vpn.us.sobrian.net`, no change needed).
- Keep SSH `22` restricted to your own IP.
- Do **not** open `8080`/`3000` publicly. sov binds to `127.0.0.1:8080` on the VM only.

If the VM has `ufw` enabled:

```sh
sudo ufw allow 80/tcp
sudo ufw allow 443/tcp
sudo ufw status
```

### Azure Container Registry (ACR)

If the registry already exists, skip creation. Otherwise in Portal: **Container registries** -> **Create**:

- Resource group: same as VM (recommended)
- SKU: `Basic`
- Keep public network access enabled unless you explicitly allow the VM.

The dev machine needs push permission (`AcrPush`), the VM needs pull permission (`AcrPull`). For the VM, a dedicated service principal is cleaner than the registry admin password:

```sh
ACR_NAME=<your-acr-name>
ACR_ID=$(az acr show -n "$ACR_NAME" --query id -o tsv)
az ad sp create-for-rbac \
  --name sov-acr-pull \
  --scopes "$ACR_ID" \
  --role AcrPull \
  --query '{username:appId,password:password}' -o json
```

Use the returned `username`/`password` for `podman login` on the VM. For a quick personal setup you can instead enable **ACR -> Settings -> Access keys -> Admin user** and use the registry username/password, but that is broader than AcrPull.

**ACR login server** is `<your-acr-name>.azurecr.io`.

## 2. Dev machine: build and push the image

From the repo root:

```sh
export ACR_LOGIN_SERVER=<your-acr-name>.azurecr.io
./deploy/prod/build-push.sh
```

The script logs in, builds for `linux/amd64` (override with `PLATFORM=linux/arm64` if the VM is ARM), tags `<acr>/sov:latest`, and pushes.

For immutable releases, use an explicit tag and put that tag in the Quadlet `Image=` line:

```sh
TAG=$(git rev-parse --short HEAD) ./deploy/prod/build-push.sh
```

Optional local smoke test with Podman (no ACR needed):

```sh
podman build -t sov:local-test .
```

## 3. VM: install Podman and pull the image

```sh
sudo apt update
sudo apt install -y podman
podman --version
uname -m          # x86_64 => linux/amd64 image; aarch64 => build/push linux/arm64
```

### Ubuntu 20.04 (focal) note

Ubuntu 20.04 does not package Podman in its official repositories. Install it
from the upstream OBS/Kubic repository (Podman 3.4.x):

```sh
sudo mkdir -p /etc/apt/keyrings
curl -fsSL https://download.opensuse.org/repositories/devel:/kubic:/libcontainers:/stable/xUbuntu_20.04/Release.key \
  | sudo gpg --dearmor -o /etc/apt/keyrings/kubic-libcontainers.gpg
echo 'deb [signed-by=/etc/apt/keyrings/kubic-libcontainers.gpg] https://download.opensuse.org/repositories/devel:/kubic:/libcontainers:/stable/xUbuntu_20.04/ /' \
  | sudo tee /etc/apt/sources.list.d/kubic-libcontainers.list
sudo apt update
sudo apt install -y podman
podman --version
```

Podman 3.4.x does not support Quadlet (`.container` units). Use the plain
systemd unit `sov.service.example` at `/etc/systemd/system/sov.service` instead
of `sov.container.example`:

```sh
sudo install -m 644 /tmp/sov.service /etc/systemd/system/sov.service
sudo systemctl daemon-reload
sudo systemctl enable --now sov.service
```

For a long-term option, upgrading the VM to Ubuntu 24.04 allows the current
Podman 4.9.x and Quadlet setup.

Rootful Podman is used because the Quadlet unit lives in `/etc/containers/systemd/`.
Log in to ACR as root and pull the image:

```sh
sudo podman login <your-acr-name>.azurecr.io
# Service principal:
# sudo podman login <your-acr-name>.azurecr.io -u <appId> -p <password>

sudo podman pull <your-acr-name>.azurecr.io/sov:latest
```

`sudo podman login` stores credentials in `/root/.config/containers/auth.json`. Re-run it if a later pull returns `401 unauthorized`.

## 4. VM: install runtime config and secrets

Copy the templates from the dev machine:

```sh
scp deploy/prod/config.yaml.example   <user>@<vm-host>:/tmp/sov-config.yaml
scp deploy/prod/sov.env.example       <user>@<vm-host>:/tmp/sov.env
scp deploy/prod/sov.container.example <user>@<vm-host>:/tmp/sov.container
scp deploy/prod/nginx-tv.us.sobrian.net.http.conf <user>@<vm-host>:/tmp/nginx-tv.http.conf
scp deploy/prod/nginx-tv.us.sobrian.net.conf      <user>@<vm-host>:/tmp/nginx-tv.conf
```

On the VM, install them and generate real secrets:

```sh
sudo install -d -m 755 /etc/sov
sudo install -m 644 /tmp/sov-config.yaml /etc/sov/config.yaml
sudo install -d -m 755 /etc/containers/systemd

SECRET="$(openssl rand -hex 32)"
TOKEN="$(openssl rand -hex 16)"
sudo tee /etc/sov/sov.env >/dev/null <<EOF
SOV_SECRET=${SECRET}
SOV_ACCESS_TOKEN=${TOKEN}
SOV_LISTEN=:8080
SOV_PUBLIC_BASE_URL=https://tv.us.sobrian.net
SOV_LOG_LEVEL=info
EOF
sudo chmod 600 /etc/sov/sov.env

sudo sed 's|^Image=.*|Image=<your-acr-name>.azurecr.io/sov:latest|' \
  /tmp/sov.container | sudo tee /etc/containers/systemd/sov.container >/dev/null
```

The `CHANGE_ME` values in `config.yaml` are overridden by `SOV_SECRET` and
`SOV_ACCESS_TOKEN` from `sov.env`. If the env file is missing, startup fails
instead of exposing an unauthenticated service. Save `TOKEN` somewhere safe;
the TV playlist URL is `https://tv.us.sobrian.net/t/<TOKEN>/playlist/us.m3u`.

## 5. VM: start sov with Podman Quadlet

```sh
sudo systemctl daemon-reload
sudo systemctl start sov.service
sudo systemctl status sov.service --no-pager
sudo journalctl -u sov.service -f
```

`sov.container` has `[Install] WantedBy=multi-user.target`, so the generator
starts it on boot without `systemctl enable`.

Verify the container directly on loopback:

```sh
curl -sS http://127.0.0.1:8080/healthz
curl -sS -o /dev/null -w '%{http_code}\n' http://127.0.0.1:8080/        # expect 401
TOKEN="$(sudo sed -n 's/^SOV_ACCESS_TOKEN=//p' /etc/sov/sov.env)"
curl -sS "http://127.0.0.1:8080/t/${TOKEN}/playlist/us.m3u" | head
```

## 6. VM: nginx + certbot for tv.us.sobrian.net

First inspect the existing nginx layout so the new vhost does not clash:

```sh
sudo nginx -T | grep -E 'server_name|listen'
ls /etc/nginx/sites-enabled/
```

### 6a. Install bootstrap HTTP vhost and issue the certificate

```sh
sudo install -m 644 /tmp/nginx-tv.http.conf /etc/nginx/sites-available/tv.us.sobrian.net
sudo ln -sf /etc/nginx/sites-available/tv.us.sobrian.net /etc/nginx/sites-enabled/tv.us.sobrian.net
sudo nginx -t && sudo systemctl reload nginx

sudo install -d -m 755 /etc/letsencrypt/renewal-hooks/deploy
sudo tee /etc/letsencrypt/renewal-hooks/deploy/reload-nginx.sh >/dev/null <<'EOF'
#!/bin/sh
systemctl reload nginx
EOF
sudo chmod +x /etc/letsencrypt/renewal-hooks/deploy/reload-nginx.sh

sudo certbot certonly --nginx -d tv.us.sobrian.net
```

If the certbot nginx plugin is not installed:

```sh
sudo apt install -y python3-certbot-nginx
```

or use webroot instead (the bootstrap vhost already serves
`/.well-known/acme-challenge/` from `/var/www/html`):

```sh
sudo mkdir -p /var/www/html
sudo certbot certonly --webroot -w /var/www/html -d tv.us.sobrian.net
```

Certificates should now exist at
`/etc/letsencrypt/live/tv.us.sobrian.net/fullchain.pem` and `privkey.pem`.

### 6b. Install final TLS + reverse-proxy vhost

```sh
sudo install -m 644 /tmp/nginx-tv.conf /etc/nginx/sites-available/tv.us.sobrian.net
sudo nginx -t && sudo systemctl reload nginx
```

Test renewal (including the nginx reload hook):

```sh
sudo certbot renew --dry-run
systemctl list-timers | grep certbot
```

## 7. Verify from the public internet

From the dev machine or a phone on cellular data:

```sh
curl -sS https://tv.us.sobrian.net/healthz
curl -sS -o /dev/null -w '%{http_code}\n' https://tv.us.sobrian.net/       # expect 401
TOKEN='<your token>'
curl -sS "https://tv.us.sobrian.net/t/${TOKEN}/playlist/us.m3u" | head
```

Open `https://tv.us.sobrian.net/t/<TOKEN>/` in a browser for the playlist
links, or add `https://tv.us.sobrian.net/t/<TOKEN>/playlist/us.m3u` directly
to the TV player.

## 8. Updating the deployment later

```sh
# dev machine
TAG=latest ./deploy/prod/build-push.sh

# VM
sudo podman pull <your-acr-name>.azurecr.io/sov:latest
sudo systemctl restart sov.service
```

If the old container was not replaced (Quadlet should recreate it on restart):

```sh
sudo systemctl stop sov.service
sudo podman rm -f sov
sudo systemctl start sov.service
```

Changing `SOV_SECRET` invalidates existing stream URLs; players pick up new
ones on the next playlist refresh. Keep the secret stable otherwise. Changing
`SOV_ACCESS_TOKEN` changes every playlist URL, so update the TV.

## Troubleshooting

| Symptom | Check |
| --- | --- |
| certbot HTTP-01 fails | `dig +short tv.us.sobrian.net`, NSG/ufw ports 80/443, `sudo nginx -t`, `sudo systemctl status nginx` |
| nginx `502 Bad Gateway` | `sudo podman ps`, `sudo systemctl status sov.service`, `sudo journalctl -u sov.service -n 100`, `curl http://127.0.0.1:8080/healthz` |
| `401 unauthorized` | Missing/wrong token; use `/t/<TOKEN>/...` or `?token=...`. Check `SOV_ACCESS_TOKEN` in `/etc/sov/sov.env`. |
| `403 invalid or missing signature` | URL was edited or `SOV_SECRET` changed; re-fetch the playlist. |
| Container exits at startup with `unknown field`/`CHANGE_ME` | Config typo or env file missing/not overridden; check `journalctl -u sov.service`. |
| `permission denied` reading `/etc/sov/config.yaml` | File must be readable by container UID 10001: `sudo chmod 644 /etc/sov/config.yaml`. |
| `podman pull` gets `401` | Re-run `sudo podman login <acr>.azurecr.io`. |
| Streams stall | Ensure nginx has `proxy_buffering off`; check VM/upstream bandwidth; consider BBR per main README. |
