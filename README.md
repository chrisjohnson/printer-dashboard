# Printer Dashboard

A self-hosted web dashboard for monitoring and controlling multiple 3D printers from a single interface.

## Supported Printers

- **Bambu Lab P1S** — LAN MQTT protocol (pre-Bambu Connect firmware)
- **Bambu Lab H2S** — LAN MQTT protocol (Bambu Connect firmware)
- **Snapmaker U1** — Paxx custom firmware (REST + WebSocket)

## Features

- Real-time printer status (progress, temperatures, layers)
- Filament at a glance: Bambu AMS trays, and one slot per Snapmaker U1 toolhead (T0-T3) showing
  that channel's colour and material with the active toolhead highlighted — display only, the
  dashboard never loads or unloads filament
- Pause / Resume / Cancel / Skip Object
- Built-in and external camera feeds
- Job completion and error notifications
- Per-notification HMS dismiss — hides a notice on this dashboard only
- Authentication for remote access
- Docker deployment

### Dismissing an HMS notice

Bambu printers report health conditions as HMS codes, and the dashboard lets you dismiss an
individual one. **Dismiss hides the notice on this dashboard; it does not clear anything on the
printer** — the Bambu protocol has no command that acknowledges or clears an HMS entry (see
[docs/printer-protocol-reference.md](docs/printer-protocol-reference.md) §6.2), so the printer keeps
reporting the code until the underlying condition is actually resolved. A dismissal is remembered
across dashboard restarts in `~/.printer-dashboard/hms_dismissed.json`, and it stops applying once
the printer sends an explicit `"hms": []`, so a later occurrence of the same code notifies again.

### Bambu transport selection

Bambu printers are reached over **local MQTT first** (the printer's own broker on
`:8883`, authenticated with the device access code), falling back to **Bambu
cloud MQTT** when local access is unavailable. Selection is per printer and is
decided by probing, not by a firmware or model table — the vendor names its
local-mode toggle differently across firmware generations, and an open local port
does not mean the broker will accept third-party clients, so the handshake itself
is the only reliable signal. A fleet mixing pre- and post-Bambu-Connect firmware,
with different toggles enabled per unit, therefore needs no configuration.

Why it matters: cloud depends on an account token that expires silently. When that
happened on this fleet, two printers that were perfectly reachable locally sat
blind for eight days. With a dead token the printers now stay live over LAN and
report a blue "sign-in expired, remote access unavailable" notice instead.

Pin the path per printer with `mqtt_transport: lan | cloud` (default `auto`).
See [docs/transport-selection-spec.md](docs/transport-selection-spec.md) for the
design and the alternatives considered.

## Getting Started

```bash
# Copy and edit the configuration
cp config.example.yaml config.yaml
vim config.yaml

# Build and run
go build -o printer-dashboard .
./printer-dashboard
```

Then open http://localhost:8080 in your browser.

## Running with Docker

The app listens on `:8080` by default and reads its configuration from a `config.yaml`
file (no required environment variables — everything is configured via YAML). Mount your
`config.yaml` into the container at `/app/config.yaml`.

If you're working in one of this repo's fleet worktrees (`.fleet/worktrees/<pet-name>/`),
multiple agents may be building/running containers at the same time, so the image name,
container name, and host port are all derived from the current worktree instead of being
fixed — that way concurrent runs don't collide or clobber each other. `WORKTREE` is
detected automatically by the commands below; in a normal, single-worker checkout it
stays empty and the image/container name falls back to plain `printer-dashboard` exactly
as before (the host port is now always assigned randomly and looked up via
`docker port`, regardless of worktree). The token cache and `config.yaml` are mounted
from a single shared `~/.printer-dashboard/`, not per-worktree — see the notes below.

```bash
# Copy and edit the configuration into the shared, machine-wide location (same file
# used by every checkout — see notes below)
mkdir -p ~/.printer-dashboard
cp config.example.yaml ~/.printer-dashboard/config.yaml
vim ~/.printer-dashboard/config.yaml

# Automatically set when running under a fleet worktree (.fleet/worktrees/<pet-name>/);
# stays empty for a normal single-worker checkout
case "$(pwd)" in
  */.fleet/worktrees/*) WORKTREE=$(basename "$(pwd)") ;;
  *) WORKTREE="" ;;
esac

# Build the image
NAME="printer-dashboard${WORKTREE:+-$WORKTREE}"
docker build -t "$NAME" .

# Remove any leftover container from a previous run, then start a new one
docker rm -f "$NAME" || true
docker run -d --name "$NAME" \
  --user 0:0 \
  -p 0:8080 \
  -v "${HOME}/.printer-dashboard:/home/app/.printer-dashboard:rw" \
  -v "${HOME}/.printer-dashboard/config.yaml:/app/config.yaml:rw" \
  "$NAME"

# The host port is assigned randomly (to avoid colliding with other containers) —
# look it up here:
docker port "$NAME" 8080
```

Then open http://localhost:<port> in your browser, using the port from `docker port`
above.

Notes:
- Both the Bambu Lab token cache and `config.yaml` are mounted from a single shared
  `~/.printer-dashboard/`, not a per-worktree path. The token cache is small,
  written only when logging in to Bambu Cloud, and belongs to the cloud *account*
  rather than to any one worktree, so sharing it lets concurrent workers reuse an
  already-authenticated session instead of each having to log in fresh. Likewise,
  `config.yaml` describes the printers on this machine (their IPs, credentials), so
  it doesn't make sense to duplicate it per checkout — edit it once at
  `~/.printer-dashboard/config.yaml` and every worktree's container uses it.
- `-v "${HOME}/.printer-dashboard/config.yaml:/app/config.yaml:ro"` mounts the config
  read-only, which is fine if you edit it by hand — but then the onboarding wizard
  cannot save, and printers have to be added by editing the file and restarting.
  See the next section for what makes the writable mount actually work.

### Why `--user 0:0` is required

The image builds with `USER app` (uid 1000), but `config.yaml` on the host is owned by
*you*, and a bind mount carries host ownership through the container's uid mapping
unchanged. The process inside is therefore a different user from the one that owns the
file it has mounted, and writes to it are refused — **even with `:rw` on the mount**,
which governs the mount, not the file's own permissions. This is a common enough trap
that the error message names both the file and the fix rather than just saying
`permission denied`.

It bites in exactly one place: the onboarding wizard's **Add Selected Printers** step,
which persists your new Bambu credentials and printer list via `Config.Save()`. Without
the flag that write fails, and the sign-in you just completed — 2FA and all — is gone on
the next restart.

`--user 0:0` fixes it by making the container's uid the one that owns those files:

- **Rootless Podman** (the usual case on this machine): container uid 0 *is* your host
  user, so this grants no extra privilege over running the binary directly — it simply
  matches the ownership of everything you already own.
- **Rootful Docker**: container uid 0 is real root, which can write the mount. If you
  would rather not run as root, `chown` the mounted paths to the image's user instead
  (`sudo chown -R 1000:1000 ~/.printer-dashboard`) and drop the flag.

One consequence worth knowing: files the container creates in the mounted token cache —
the Bambu token, and the cached `bambu_app_cert.pem` / `bambu_app_key.pem` /
`bambu_app_crl.pem` signing credentials — end up owned by whichever uid the container
runs as. Switching between the two approaches can leave files the other uid cannot
read. If Bambu command signing (needed for H2S movement without Developer Mode) stops
working after you change how the container is run, delete those three `.pem` files from
`~/.printer-dashboard/` and let the app re-fetch them.

### Disabling cameras (`DISABLE_CAMERAS=1`)

Bambu camera ports are **single-session**. The P1S accepts exactly one client on
`:6000`, and while a session is held it silently drops further connection
attempts — no SYN-ACK, no RST — so they surface as a timeout that looks identical
to "liveview is disabled". Every dashboard instance pre-connects its cameras at
startup, so the first instance to boot wins the camera and every other instance
on the machine shows a camera error for a printer that is working fine.

If you run more than one instance — production plus development or test
instances — run the extras with cameras off:

```bash
docker run -d --name printer-dashboard \
  --user 0:0 \
  -e DISABLE_CAMERAS=1 \
  -p 127.0.0.1:8080:8080 \
  -v ~/.printer-dashboard:/home/app/.printer-dashboard:rw \
  -v ~/.printer-dashboard/config.yaml:/app/config.yaml:rw \
  printer-dashboard
```

A disabled instance opens no camera connection, advertises no camera streams,
and renders cards without a camera block. Everything else — status,
temperatures, AMS, HMS, controls, notifications — is unaffected.

It is an environment variable rather than a `config.yaml` key because
`config.yaml` is shared machine-wide (it describes the printers, not a
checkout), so a config key could only disable cameras for everything at once.

The env var only sets the **starting** state. There is a Cameras on/off switch in
the dashboard header, next to the detailed/compact toggle, which starts and stops
streaming at runtime — turning it off closes the sockets and releases the printer's
camera for another instance. The runtime choice is never persisted, so an instance
that enabled cameras for a look comes back after a restart with them off again.
Programmatically: `GET /api/cameras` and `POST /api/cameras {"enabled": true}`.

Note also that the P1S's local MQTT broker caps at roughly **four concurrent
client sessions**, so keep the number of concurrent instances low even with
cameras disabled.

### Running a published image on another machine

Every push to `main` (and every `v*.*.*` tag) is built and published to GitHub
Container Registry by `.github/workflows/docker-publish.yml`, for both `linux/amd64`
and `linux/arm64`. To run a stable instance on another machine without building
locally, pull the published image instead:

```bash
docker pull ghcr.io/chrisjohnson/printer-dashboard:latest
```

GHCR packages are private by default, so on a fresh machine you'll first need to
authenticate:

- Easiest: make the package public in the repo's GitHub package settings
  (`ghcr.io/chrisjohnson/printer-dashboard` → Package settings → Change visibility), or
- `docker login ghcr.io` on that machine using a GitHub Personal Access Token with the
  `read:packages` scope.

Then run it the same way as a local build, but with a fixed host port (this is a
standalone stable instance, not a fleet worktree, so there's no concurrent-container
port collision to avoid):

```bash
mkdir -p ~/.printer-dashboard
cp config.example.yaml ~/.printer-dashboard/config.yaml
vim ~/.printer-dashboard/config.yaml

docker rm -f printer-dashboard || true
docker run -d --name printer-dashboard \
  --user 0:0 \
  -p 8080:8080 \
  -v "${HOME}/.printer-dashboard:/home/app/.printer-dashboard:rw" \
  -v "${HOME}/.printer-dashboard/config.yaml:/app/config.yaml:rw" \
  ghcr.io/chrisjohnson/printer-dashboard:latest
```

Then open http://localhost:8080 in your browser.

## Testing

All new features are developed test-first (TDD). Tests use only the Go standard library
(plus `gorilla/websocket` for WebSocket handler tests). Mocks are hand-written in `_test.go` files.

```bash
# Run all tests
go test ./... -v -count=1

# With race detector (always run before committing)
go test ./... -race -count=1

# Coverage report
go test ./coverprofile=coverage.out
go tool cover -html=coverage.out
```

## Protocol reference

Two documents describe printer behavior independent of this application:

- **`docs/printer-protocol-reference.md`** — the spec sheet. Access paths, authentication flows, MQTT
  transport, command payloads, telemetry semantics, command signing, HMS codes, camera protocols, and
  AMS/filament behavior for Bambu Lab and Snapmaker U1 machines.
- **`docs/printer-protocol-unverified.md`** — claims that are plausible but not established, each with
  the experiment that would settle it. Check here before treating a gap in the reference as permission to
  assume.
- **`docs/printer-protocol-guide.html`** — an interactive version of the same material. Open it directly
  in a browser; it has a printer selector at the top, live decoders for HMS codes, packed temperatures,
  AMS tray ids and home flags, and a symptom finder.

## License

MIT
