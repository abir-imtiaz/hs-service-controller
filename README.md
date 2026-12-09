# appswitch

A lightweight, zero-dependency Go web application using only the Go standard library to start and stop Docker containers, Compose stacks, `systemd` units, or custom CLI services via a minimal dark toggle UI.

## Features

- **Zero external dependencies**: built strictly with the Go standard library (`net/http`, `encoding/json`, `os/exec`, `embed`, `sync`, etc.).
- **Single binary**: embeds `ui/index.html` directly inside the compiled binary.
- **Safe command execution**: executes `start_cmd`, `stop_cmd`, and `status_cmd` directly via `os/exec.CommandContext` (never via `sh -c`), with per-app mutex serialization to prevent toggle races.
- **Atomic local storage**: stores configuration in `apps.json` using `sync.RWMutex` and temp-file + `fsync` + atomic rename, and stores logos locally in `logos/`.
- **Live status detection**: checks `status_cmd` (if set, e.g. `systemctl is-active --quiet <unit>`, exit `0` = running) or falls back to `docker inspect -f '{{.State.Running}}' <container_name>` when `container_name` is configured.

## Build & Test

```bash
go test -v ./...
go build -trimpath -ldflags="-s -w" -o appswitch .
```

Run locally:

```bash
./appswitch --addr 0.0.0.0:9090 --data-dir ~/.local/share/appswitch
```

## Install as a `systemd` Service (Run on Boot)

1. Install the binary and create the persistent data directory owned by your service user (replace `abir` if using another user):

```bash
sudo install -m 0755 appswitch /usr/local/bin/appswitch
sudo mkdir -p /var/lib/appswitch
sudo chown -R abir:docker /var/lib/appswitch
```

2. Ensure the service user has Docker permissions (if managing Docker containers):

```bash
sudo usermod -aG docker abir
```

3. Install and enable the unit file (verify `User=` in `appswitch.service` matches your user):

```bash
sudo cp appswitch.service /etc/systemd/system/appswitch.service
sudo systemctl daemon-reload
sudo systemctl enable --now appswitch
sudo systemctl status appswitch
```

4. View logs:

```bash
journalctl -u appswitch -f
```

## Managing Non-Docker / `systemd` Services

You can manage `systemd` units (or any CLI service) using `status_cmd`, `start_cmd`, and `stop_cmd`:

- **User-level `systemd` unit** (`systemctl --user`):
  - Status Command: `systemctl --user is-active --quiet myservice`
  - Start Command: `systemctl --user start myservice`
  - Stop Command: `systemctl --user stop myservice`
- **System-level `systemd` unit** (using `sudo` with narrow `sudoers` rules):
  - Status Command: `systemctl is-active --quiet myservice` (usually works without `sudo`)
  - Start Command: `sudo systemctl start myservice`
  - Stop Command: `sudo systemctl stop myservice`
  - Add a scoped rule with `sudo visudo -f /etc/sudoers.d/appswitch`:
    ```text
    abir ALL=(root) NOPASSWD: /usr/bin/systemctl start myservice, /usr/bin/systemctl stop myservice
    ```
    *(Make sure `NoNewPrivileges=true` remains commented out in `appswitch.service` if using `sudo`.)*

## Firewall (`ufw`) for LAN and Tailscale

Allow port `9090/tcp` only from your local subnet and Tailscale interface (`tailscale0`):

```bash
# Local LAN subnet (adjust if your LAN CIDR differs)
sudo ufw allow from 192.168.0.0/24 to any port 9090 proto tcp

# Tailscale interface
sudo ufw allow in on tailscale0 to any port 9090 proto tcp

sudo ufw status verbose
```

Once running, access the UI at:
- LAN: `http://192.168.0.117:9090`
- Tailscale: `http://<tailscale-ip-or-magicdns>:9090`
