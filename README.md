# appswitch

A lightweight, zero-dependency Go web application using only the Go standard library to start and stop Docker containers, Compose stacks, `systemd` units, or custom CLI services via a minimal dark toggle UI.

## Features

- **Zero external dependencies**: built strictly with the Go standard library (`net/http`, `encoding/json`, `os/exec`, `embed`, `sync`, etc.).
- **Single binary**: embeds `ui/index.html` directly inside the compiled binary.
- **Safe command execution**: executes `start_cmd`, `stop_cmd`, and `status_cmd` directly via `os/exec.CommandContext` (never via `sh -c`), with per-app mutex serialization to prevent toggle races.
- **Atomic local storage**: stores configuration in `apps.json` using `sync.RWMutex` and temp-file + `fsync` + atomic rename, and stores logos locally in `logos/`.
- **Live status detection**: checks `status_cmd` (if set, exit `0` = running) or falls back to `docker inspect -f '{{.State.Running}}' <container_name>` when `container_name` is configured.

## Configuration

1. Copy `.env.example` to `.env` (already gitignored) and set your server user, host IP, and runtime settings:

   ```bash
   cp .env.example .env
   ```

   `.env` is read automatically by the `Makefile` (`install`, `deploy`, `deploy-service`, `build-linux`, `run`).

2. Runtime flags / environment variables accepted by the `appswitch` binary itself:

| Flag | Env Var | Default | Description |
| --- | --- | --- | --- |
| `--addr` | `ADDR` | `0.0.0.0:9090` | HTTP listen address |
| `--data-dir` | `DATA_DIR` | `~/.local/share/appswitch` (`/var/lib/appswitch` when running as root) | Directory storing `apps.json` and `logos/` |
| `--enable-power` | `ENABLE_POWER` | `true` | Enable header **Power** menu (`Shut Down Now` / `Reboot`) with confirmation |

## Build & Test

Using the included `Makefile`:

```bash
make test          # runs go vet and go test -race -v ./...
make build         # builds ./appswitch for the current OS/arch
make build-linux   # builds static Linux binary (GOARCH=amd64 by default; override with GOARCH=arm64)
make run           # runs locally on 0.0.0.0:9090
```

Or directly with Go:

```bash
go test -v ./...
go build -trimpath -ldflags="-s -w" -o appswitch .
```

To build a static binary on your local machine for an Ubuntu server (e.g., Ubuntu Server 26.04) with zero `glibc` dependency:

```bash
# Use GOARCH=amd64 for x86_64 or GOARCH=arm64 for ARM servers (check `uname -m` on server)
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o appswitch .
```

Run locally for testing:

```bash
./appswitch --addr 0.0.0.0:9090 --data-dir ~/.local/share/appswitch
```

## Install as a `systemd` Service (Run on Boot)

If you cloned the repo on the server, copy `.env.example` to `.env` (or rely on `$USER` defaults) and run:

```bash
cp .env.example .env   # set SERVICE_USER, DATA_DIR, ADDR
sudo usermod -aG docker $USER
make install
```

`make install` automatically substitutes `SERVICE_USER`, `SERVICE_GROUP`, `ADDR`, and `DATA_DIR` from `.env` into `/etc/systemd/system/appswitch.service`.

Or step-by-step manually:

1. Copy the repository (or just the compiled `appswitch` binary and `appswitch.service`) to the server, then install the binary and create the persistent data directory (replace `youruser` with your server user):

   ```bash
   sudo install -m 0755 appswitch /usr/local/bin/appswitch
   sudo mkdir -p /var/lib/appswitch
   sudo chown -R youruser:docker /var/lib/appswitch
   ```

2. Ensure the service user belongs to the `docker` group (if managing Docker containers):

   ```bash
   sudo usermod -aG docker youruser
   ```

3. Set `User=` in `appswitch.service` to match your server user, then install and enable the unit on boot:

   ```bash
   sudo cp appswitch.service /etc/systemd/system/appswitch.service
   sudo systemctl daemon-reload
   sudo systemctl enable --now appswitch
   sudo systemctl status appswitch
   ```

4. View live logs:

   ```bash
   journalctl -u appswitch -f
   ```

## Quick Updates

Because persistent data lives in `/var/lib/appswitch`, updating the app only requires replacing the binary (using `install` to avoid `Text file busy` on a running executable) and restarting the service:

- **Using `make` (reads `HOST` and settings from `.env`):**
  - On the server (pulls latest git commit, rebuilds, installs, restarts):
    ```bash
    make update
    ```
  - From your dev machine (cross-compiles locally, `scp`s binary, installs & restarts on `HOST` from `.env`):
    ```bash
    make deploy
    ```
  - If `appswitch.service` or `.env` service settings changed:
    ```bash
    make deploy-service
    ```

- **Directly on the server (manual commands):**

  ```bash
  git pull && \
  go build -trimpath -ldflags="-s -w" -o appswitch . && \
  sudo install -m 0755 appswitch /usr/local/bin/appswitch && \
  sudo systemctl restart appswitch
  ```

- **From your dev machine (manual commands):**

  ```bash
  CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o /tmp/appswitch . && \
  scp /tmp/appswitch youruser@<server-ip>:/tmp/appswitch && \
  ssh -t youruser@<server-ip> 'sudo install -m 0755 /tmp/appswitch /usr/local/bin/appswitch && rm -f /tmp/appswitch && sudo systemctl restart appswitch'
  ```

- If `appswitch.service` itself changed, also reload systemd:

  ```bash
  sudo cp appswitch.service /etc/systemd/system/appswitch.service && \
  sudo systemctl daemon-reload && \
  sudo systemctl restart appswitch
  ```

## Configuring Apps in the UI

Commands are executed directly without a shell (`sh -c`), so `cd` cannot be used inside commands. Pass full paths (such as `docker compose -f /full/path/...`) instead.

### Docker Compose Example (e.g., Jellyfin)

Instead of `cd /path/to/jellyfin && docker compose up -d`, use `-f` with the full path to your compose file:

- **Name:** `Jellyfin`
- **Container Name:** `jellyfin` *(must match `docker ps` `NAMES` column)*
- **Status Command:** *(leave empty)*
- **Start Command:**
  ```text
  docker compose -f /path/to/jellyfin/docker-compose.yml up -d
  ```
- **Stop Command:**
  ```text
  docker compose -f /path/to/jellyfin/docker-compose.yml down
  ```
  *(Use `stop` instead of `down` if you prefer to keep the stopped container around.)*

### Non-Docker / `systemd` Examples

`appswitch` determines live state from `status_cmd` using exit codes: exit `0` = running (unless output is literally `false`, `inactive`, `dead`, or `stopped`), non-zero = stopped.

- **User-level `systemd` unit** (`systemctl --user`):
  - **Status Command:** `systemctl --user is-active --quiet myservice`
  - **Start Command:** `systemctl --user start myservice`
  - **Stop Command:** `systemctl --user stop myservice`

- **System-level `systemd` unit** (using `sudo` with narrow `sudoers` rules):
  - **Status Command:** `systemctl is-active --quiet myservice`
  - **Start Command:** `sudo systemctl start myservice`
  - **Stop Command:** `sudo systemctl stop myservice`
  - Add a scoped rule via `sudo visudo -f /etc/sudoers.d/appswitch`:
    ```text
    youruser ALL=(root) NOPASSWD: /usr/bin/systemctl start myservice, /usr/bin/systemctl stop myservice
    ```
    *(Keep `NoNewPrivileges=true` commented out in `appswitch.service` when commands use `sudo`.)*

### Server Power Menu (Shut Down / Reboot)

The header **Power** menu lets you shut down or reboot the server with a confirmation modal. When `appswitch` runs as a non-root user (such as `abir`), grant passwordless `sudo` access for `poweroff` and `reboot` via `sudo visudo -f /etc/sudoers.d/appswitch`:

```text
youruser ALL=(root) NOPASSWD: /usr/bin/systemctl poweroff, /usr/bin/systemctl reboot
```

*(To hide/disable the Power menu completely, set `ENABLE_POWER=false` or pass `--enable-power=false`.)*

## Firewall (`ufw`) for LAN and Tailscale

Tailscale routes traffic over the `tailscale0` interface, **not** around `ufw`. Unlike bridged Docker containers (`-p 8096:8096`), which insert `iptables` rules that bypass `ufw`, `appswitch` runs directly on the Ubuntu host on port `9090` and is strictly filtered by `ufw`.

Allow port `9090/tcp` from your LAN subnet and Tailscale interface:

```bash
# Local LAN subnet (adjust if your LAN CIDR differs)
sudo ufw allow from 192.168.0.0/24 to any port 9090 proto tcp

# Tailscale interface
sudo ufw allow in on tailscale0 to any port 9090 proto tcp

sudo ufw status verbose
```

*(Alternatively, if you trust all devices on your Tailnet and want Tailscale to reach every host port without per-port rules, you can use `sudo ufw allow in on tailscale0`.)*

Once running, access the UI at:
- LAN: `http://<server-lan-ip>:9090`
- Tailscale: `http://<tailscale-ip-or-magicdns>:9090`

## Install as a PWA (Phone / Desktop)

`appswitch` embeds `/manifest.webmanifest`, `/sw.js`, and `192x192` / `512x512` PNG app icons (`icon-192.png`, `icon-512.png`).

- **iOS (Safari):** Open `appswitch` in Safari, tap **Share -> Add to Home Screen**. It launches standalone with the app icon even over LAN HTTP.
- **Android / Desktop Chrome (full standalone PWA install):** Browsers require a secure (`https://`) origin for Service Workers and the native **Install** prompt:
  - **Over Tailscale (easiest, zero manual certs):** Enable Tailscale HTTPS on the server:
    ```bash
    sudo tailscale serve --bg http://127.0.0.1:9090
    ```
    Then open `https://<your-server>.<tailnet>.ts.net` on your phone/laptop and tap **Install** (or browser menu -> **Install app**).
  - **Over plain LAN HTTP (`http://<server-lan-ip>:9090`):** Chrome's menu still lets you tap **Add to home screen** as a shortcut (or for full Service Worker/standalone mode on Android/Desktop Chrome over HTTP, add `http://<server-lan-ip>:9090` to `chrome://flags/#unsafely-treat-insecure-origin-as-secure`).

## HTTP API

- `GET /` — Embedded single-page toggle UI
- `GET /manifest.webmanifest`, `GET /sw.js`, `GET /icon-192.png`, `GET /icon-512.png` — Embedded PWA manifest, service worker, and app icons
- `GET /logos/{filename}` — Serves locally stored logos from `logos/`
- `GET /api/system` — Returns runtime capabilities (such as `power_enabled`)
- `POST /api/system/power` — Schedules a host `shutdown` or `reboot` (`{"action": "shutdown"}` or `{"action": "reboot"}`)
- `GET /api/apps` — Lists configured apps with live `running` status and last output/error
- `POST /api/apps` — Adds an app (`multipart/form-data` with optional `logo` file, or `application/json`)
- `DELETE /api/apps/{id}` — Deletes an app and cleans up its logo if no longer referenced
- `POST /api/apps/{id}/toggle` — Starts or stops the app depending on its current live status
