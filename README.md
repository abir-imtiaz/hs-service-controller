# dockerswitch

A lightweight, zero-dependency Go web application using only the Go standard library to start and stop Docker containers and Compose stacks via a minimal dark toggle UI.

## Features

- **Zero external dependencies**: built strictly with the Go standard library (`net/http`, `encoding/json`, `os/exec`, `embed`, `sync`, etc.).
- **Single binary**: embeds `ui/index.html` directly inside the compiled binary.
- **Safe command execution**: executes `start_cmd` and `stop_cmd` directly via `os/exec.CommandContext` (never via `sh -c`), with per-app mutex serialization to prevent toggle races.
- **Atomic local storage**: stores configuration in `apps.json` using `sync.RWMutex` and temp-file + `fsync` + atomic rename, and stores logos locally in `logos/`.
- **Live status detection**: checks `docker inspect -f '{{.State.Running}}' <container_name>` when `container_name` is configured.

## Build & Test

```bash
go test -v ./...
go build -trimpath -ldflags="-s -w" -o dockerswitch .
```

Run locally:

```bash
./dockerswitch --addr 0.0.0.0:9090 --data-dir ~/.local/share/dockerswitch
```

## Install as a `systemd` Service (Run on Boot)

1. Install the binary and create the persistent data directory owned by your Docker-enabled user (replace `abir` if using another user):

```bash
sudo install -m 0755 dockerswitch /usr/local/bin/dockerswitch
sudo mkdir -p /var/lib/dockerswitch
sudo chown -R abir:docker /var/lib/dockerswitch
```

2. Ensure the service user has Docker permissions:

```bash
sudo usermod -aG docker abir
```

3. Install and enable the unit file (verify `User=` in `dockerswitch.service` matches your user):

```bash
sudo cp dockerswitch.service /etc/systemd/system/dockerswitch.service
sudo systemctl daemon-reload
sudo systemctl enable --now dockerswitch
sudo systemctl status dockerswitch
```

4. View logs:

```bash
journalctl -u dockerswitch -f
```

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
