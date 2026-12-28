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
| `nginx-tv.us.sobrian.net.http.conf` | Optional HTTP-only bootstrap vhost if `certbot --nginx` cannot find a matching server block (or for webroot). |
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

Podman 3.4.x does not support Quadlet (`.container` units). On Ubuntu 20.04
use the plain systemd unit `sov.service.example` at
`/etc/systemd/system/sov.service` (covered in sections 4 and 5) instead of
`sov.container.example`. For a long-term option, upgrading the VM to Ubuntu
24.04 allows the current Podman 4.9.x and Quadlet setup.

Rootful Podman is used (the unit lives in `/etc/containers/systemd/` for
Quadlet or `/etc/systemd/system/` for Podman 3.4, and reads root-only config).
Log in to ACR as root and pull the image.

With Azure CLI (short-lived token):

```sh
az acr login -n <your-acr-name> --expose-token --output tsv --query accessToken \
  | sudo podman login <your-acr-name>.azurecr.io \
      -u 00000000-0000-0000-0000-000000000000 --password-stdin

sudo podman pull <your-acr-name>.azurecr.io/sov:latest
```

Or interactively (service principal or registry credentials):

```sh
sudo podman login <your-acr-name>.azurecr.io
# Service principal:
# sudo podman login <your-acr-name>.azurecr.io -u <appId> -p <password>

sudo podman pull <your-acr-name>.azurecr.io/sov:latest
```

`sudo podman login` stores credentials in `/root/.config/containers/auth.json`.
The `az acr login --expose-token` token is short-lived; re-run the login command
if a later pull returns `401 unauthorized`.

## 4. VM: install runtime config and secrets

Copy the templates from the dev machine:

```sh
scp deploy/prod/config.yaml.example   <user>@<vm-host>:/tmp/sov-config.yaml
scp deploy/prod/sov.env.example       <user>@<vm-host>:/tmp/sov.env
scp deploy/prod/sov.container.example <user>@<vm-host>:/tmp/sov.container
scp deploy/prod/sov.service.example   <user>@<vm-host>:/tmp/sov.service
scp deploy/prod/nginx-tv.us.sobrian.net.http.conf <user>@<vm-host>:/tmp/nginx-tv.http.conf
scp deploy/prod/nginx-tv.us.sobrian.net.conf      <user>@<vm-host>:/tmp/nginx-tv.conf
```

On the VM, install config and generate real secrets:

```sh
sudo install -d -m 755 /etc/sov
sudo install -m 644 /tmp/sov-config.yaml /etc/sov/config.yaml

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
```

Install the unit matching your Podman version.

Podman 4.4+ with Quadlet (Ubuntu 22.04/24.04, etc.):

```sh
sudo install -d -m 755 /etc/containers/systemd
sudo sed 's|^Image=.*|Image=<your-acr-name>.azurecr.io/sov:latest|' \
  /tmp/sov.container | sudo tee /etc/containers/systemd/sov.container >/dev/null
```

Podman 3.4.x without Quadlet (Ubuntu 20.04):

```sh
sudo sed 's|CHANGE_ME.azurecr.io/sov:latest|<your-acr-name>.azurecr.io/sov:latest|' \
  /tmp/sov.service | sudo tee /etc/systemd/system/sov.service >/dev/null
```

The `CHANGE_ME` values in `config.yaml` are overridden by `SOV_SECRET` and
`SOV_ACCESS_TOKEN` from `sov.env`. If the env file is missing, startup fails
instead of exposing an unauthenticated service. Save `TOKEN` somewhere safe;
the TV playlist URL is `https://tv.us.sobrian.net/t/<TOKEN>/playlist/<source-id>.m3u`
(for the example config, `<source-id>` is `us`).

## 5. VM: start sov

Podman 4.4+ with Quadlet:

```sh
sudo systemctl daemon-reload
sudo systemctl start sov.service
sudo systemctl status sov.service --no-pager
sudo journalctl -u sov.service -f
```

`sov.container` has `[Install] WantedBy=multi-user.target`, so the generator
starts it on boot without `systemctl enable`.

Podman 3.4.x with the plain systemd unit:

```sh
sudo systemctl daemon-reload
sudo systemctl enable --now sov.service
sudo systemctl status sov.service --no-pager
sudo journalctl -u sov.service -f
```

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

### 6a. Issue the certificate

`certbot certonly --nginx` works with an existing nginx installation and does
not permanently modify your vhosts (it only adds temporary challenge config):

```sh
sudo certbot certonly --nginx -d tv.us.sobrian.net
```

If certbot reports that it cannot find a matching nginx server block (or if you
prefer the webroot authenticator), install the optional HTTP-only bootstrap
vhost first:

```sh
sudo install -m 644 /tmp/nginx-tv.http.conf /etc/nginx/sites-available/tv.us.sobrian.net
sudo ln -sf /etc/nginx/sites-available/tv.us.sobrian.net /etc/nginx/sites-enabled/tv.us.sobrian.net
sudo nginx -t && sudo systemctl reload nginx
```

Then rerun `certbot certonly --nginx -d tv.us.sobrian.net`, or use webroot:

```sh
sudo mkdir -p /var/www/html
sudo certbot certonly --webroot -w /var/www/html -d tv.us.sobrian.net
```

If the certbot nginx plugin is not installed:

```sh
sudo apt install -y python3-certbot-nginx
```

Certificates should now exist at
`/etc/letsencrypt/live/tv.us.sobrian.net/fullchain.pem` and `privkey.pem`.

`certonly --nginx` records both `authenticator = nginx` and `installer = nginx`
in `/etc/letsencrypt/renewal/tv.us.sobrian.net.conf`, so certbot's nginx
installer reloads nginx automatically on future renewals. Verify:

```sh
sudo grep -E 'authenticator|installer' /etc/letsencrypt/renewal/tv.us.sobrian.net.conf
```

No separate deploy hook is required when `installer = nginx` is set. (If you
use another authenticator without an nginx installer, add a deploy hook such as
`/etc/letsencrypt/renewal-hooks/deploy/reload-nginx.sh` containing
`systemctl reload nginx`.)

### 6b. Install final TLS + reverse-proxy vhost

```sh
sudo install -m 644 /tmp/nginx-tv.conf /etc/nginx/sites-available/tv.us.sobrian.net
sudo ln -sf /etc/nginx/sites-available/tv.us.sobrian.net /etc/nginx/sites-enabled/tv.us.sobrian.net
sudo nginx -t && sudo systemctl reload nginx
```

The initial vhost needs one manual reload; future certificate renewals reload
nginx automatically via the certbot nginx installer. Test renewal:

```sh
sudo certbot certificates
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

Substitute the source `id` from `/etc/sov/config.yaml` for `us` if you changed
the sources (for example `usfull`).

Open `https://tv.us.sobrian.net/t/<TOKEN>/` in a browser for the playlist
links, or add `https://tv.us.sobrian.net/t/<TOKEN>/playlist/<source-id>.m3u`
directly to the TV player.

## 8. Updating the deployment later

```sh
# dev machine (pick an immutable tag)
TAG=$(git rev-parse --short HEAD) ./deploy/prod/build-push.sh

# VM
sudo podman pull <your-acr-name>.azurecr.io/sov:<tag>
```

For the plain systemd unit (Podman 3.4 on Ubuntu 20.04), update the image tag in
`/etc/systemd/system/sov.service` if you use a new immutable tag, then:

```sh
sudo systemctl daemon-reload
sudo systemctl restart sov.service
```

For Quadlet, update `Image=` in `/etc/containers/systemd/sov.container`, then
`sudo systemctl daemon-reload && sudo systemctl restart sov.service`.

Quadlet and the plain unit both remove/recreate the `sov` container on restart.
If needed, force it manually:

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
| `podman pull` gets `401` | Re-run ACR login (`az acr login ... --expose-token \| sudo podman login ...` or `sudo podman login <acr>.azurecr.io`). |
| Streams stall | Ensure nginx has `proxy_buffering off`; check VM/upstream bandwidth; consider BBR per main README. |
