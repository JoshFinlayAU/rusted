# rusted

A network device configuration backup tool - a modern, single-binary
replacement for **RANCID** and **Oxidized**.

rusted connects to your network devices over SSH, captures their running
configuration using per-platform drivers, masks volatile data so backups are
diff-stable, and versions every change in a git repository. Credentials and
device inventory live in a local SQLite database, and an HTTP API drives the
bundled **LibreNMS** integration.

## Features

- **SSH and telnet transports**, with a documented, pluggable transport
  interface (NETCONF/REST can be added without touching the core) — see
  [docs/transport-modules.md](docs/transport-modules.md).
- **Per-platform drivers** that know how to disable paging and dump config —
  see [docs/drivers.md](docs/drivers.md).
- **Change-stable backups**: volatile lines are stripped *and* inline
  timestamps/dates/uptimes are masked, so an unchanged device never produces a
  spurious commit.
- **Self-describing redactions**: what a driver removes or masks (passwords,
  private keys, save counters) is left behind as a device-ignored comment
  naming it and pointing at `rusted backup run --raw NAME` for the complete
  configuration, so a stored backup can still be loaded back onto the device.
- **Git-versioned storage** under `./backups`, one file per device.
- **SQLite-backed** credential and device store, with optional
  **encryption-at-rest** for secrets.
- **HTTP API** + **LibreNMS module** for add/remove device, history, and
  on-demand backups.
- **No Python, no runtime dependencies** beyond `git` — ships as one Go binary.

## Supported platforms

Officially supported (per the project spec):

- **Cisco Nexus (NX-OS)** — `cisco_nxos`
- **MikroTik RouterOS v7+** — `mikrotik_routeros`
- **Juniper Junos** — `juniper_junos`

Also bundled: `cisco_ios`, `cisco_asa`, `arista_eos`, `fortinet`, `vyos`,
`generic`. Run `rusted driver list` to see them all.

## Install

### Debian / Ubuntu package (recommended)

Each [release](https://github.com/JoshFinlayAU/rusted/releases) ships `.deb`
packages for amd64 and arm64:

```sh
VER=0.2.1   # latest release
curl -fsSLO https://github.com/JoshFinlayAU/rusted/releases/download/v$VER/rusted_${VER}_amd64.deb
sudo dpkg -i rusted_${VER}_amd64.deb
```

The package installs `/usr/bin/rusted`, generates `/etc/rusted/config.toml`
(random API token and encryption secret, never overwritten), initialises
`/var/lib/rusted`, and enables two systemd units:

| Unit | Does |
|---|---|
| `rusted.service` | the HTTP API (`rusted serve`) used by LibreNMS / My Mate |
| `rusted-backup.timer` | runs `rusted backup run --all` nightly at 02:00 |

Check both after installing:

```sh
rusted --version
curl -s localhost:8080/healthz              # {"status":"ok","version":"…"}
systemctl list-timers rusted-backup.timer   # next backup run
```

Upgrade by installing a newer `.deb` the same way. To move the backup time, run
`sudo systemctl edit rusted-backup.timer` (see [Scheduled backups](#scheduled-backups)).

> **Switching from `install.sh --global` to the package?** Remove the old
> `/usr/local/bin/rusted` and the units it wrote to `/etc/systemd/system`
> (`rusted.service`, `rusted-backup.service`, `rusted-backup.timer`), then run
> `sudo systemctl daemon-reload && sudo systemctl enable --now rusted-backup.timer`.
> They take precedence over the packaged files, so you would keep running the old
> binary. The package warns if it finds them.

### From source

The installer builds rusted, installs the binary, generates a config file with a
random API token and encryption secret, and initialises the database and backup
repo. Requires Go 1.26+ and `git`.

```sh
./install.sh             # install for the current user (default)
./install.sh --global    # install system-wide (uses sudo)
./install.sh --global --service   # also install + enable the API service
                                  # and the nightly backup timer
```

| | User install | Global install |
|---|---|---|
| binary | `~/.local/bin/rusted` | `/usr/local/bin/rusted` |
| config | `~/.config/rusted/config.toml` | `/etc/rusted/config.toml` |
| data (db + backups) | `~/.local/share/rusted` | `/var/lib/rusted` |

(Paths honour `XDG_*` overrides.) Re-running the installer never overwrites an
existing config, so encrypted credentials stay readable across upgrades.

Without `--service`, nothing runs backups on a schedule: `rusted serve` only
answers API requests. Set up cron or a timer as in
[Scheduled backups](#scheduled-backups).

To build manually instead: `go build -o rusted ./cmd/rusted`.

## Configuration

Settings resolve in this order (later wins):

```
built-in defaults  <  config file  <  environment variables  <  CLI flags
```

The config file is searched at `$RUSTED_CONFIG`, then
`~/.config/rusted/config.toml`, then `/etc/rusted/config.toml` (override with
`--config`). Generate one with:

```sh
rusted config init            # user-level
rusted config init --global   # system-wide
rusted config show            # print resolved config (secrets masked)
```

It is a small TOML-style file (mode `0600` — it holds secrets):

```toml
db        = "/var/lib/rusted/rusted.db"
backups   = "/var/lib/rusted/backups"
api_addr  = ":8080"
api_token = "…"   # bearer token for the HTTP API / LibreNMS
secret    = "…"   # AES-256-GCM key for credential encryption-at-rest
# api_exec = true  # enable POST /api/devices/{name}/execute (off by default)
```

Each key has an environment-variable equivalent: `RUSTED_DB`, `RUSTED_BACKUPS`,
`RUSTED_API_ADDR`, `RUSTED_API_TOKEN`, `RUSTED_SECRET`, `RUSTED_API_EXEC`.

## Quick start

```sh
# (install.sh already ran 'init' and created the config)

# Add a reusable credential
rusted cred add lab -u admin -p 's3cret' -e 'enablepw'
#   -k ./id_ed25519   # optionally use a private key instead of/with a password

# Add devices (driver = platform; group = sub-directory in the backup repo)
rusted device add nexus1  -H 10.0.0.1 -d cisco_nxos        -c lab -g datacenter
rusted device add edge-mt -H 10.0.0.2 -d mikrotik_routeros -c lab
rusted device add core-mx -H 10.0.0.3 -d juniper_junos     -c lab

# Back up one device, or everything enabled
rusted backup run nexus1
rusted backup run --all

# Inspect results
rusted backup history nexus1
git -C "$(rusted config show | awk '/backups:/{print $2}')" log --oneline
```

## Command reference

| Command | Purpose |
|---|---|
| `rusted init` | Create the DB and backup repo |
| `rusted config init/show` | Create or display the config file |
| `rusted cred add/list/remove` | Manage login credentials |
| `rusted device add/list/remove/enable/disable` | Manage device inventory |
| `rusted device update NAME [--host/--port/--driver/--transport/--credential/--group/--cmd-timeout/--idle-timeout]` | Change a device's settings |
| `rusted device rename OLD NEW` | Rename a device, keeping its history |
| `rusted driver list` | List platform drivers |
| `rusted backup run [NAME] [--all] [-v] [--cmd-timeout/--idle-timeout]` | Run backups (`-v` prints per-device progress to stderr) |
| `rusted backup history NAME` | Show a device's backup history |
| `rusted serve` | Run the HTTP API for LibreNMS |

Global flags: `--config`, `--db`, `--backups` (each overrides the config file
and the corresponding `RUSTED_*` environment variable).

### Device names, groups and the backup repository

A device's config is stored at `[GROUP/]NAME.cfg` in the backup repository, so
names and groups are checked whenever a device is added, updated or renamed
(CLI and API alike). A name is a single path component: not empty, no `/` or
`\`, not `.` or `..`, not starting with `-`, no control characters. A group may
nest with `/` (`site/core`) but must be relative, with no empty, `.`, `..` or
`.git` components and no `\`. Devices stored by older versions are not
rewritten; they are only checked when next changed.

The repository follows the inventory:

- `device update --group` moves the stored config (a `git mv` commit), so its
  history comes along. Flags you leave out keep their value; `--group ""`,
  `--transport ""` and `--driver ""` reset to the root / default.
- `device rename OLD NEW` keeps the device's run history and moves its config,
  and the version list, config view and diffs follow the file across the rename.
  The host is never changed by a rename.
- `device remove` (and `DELETE /api/devices/{name}`) now also deletes the
  device's config file from the repository in a commit and prunes directories
  left empty. Earlier versions remain in git history. Previously the file was
  left behind.

The database and the repository change together: if the git step fails the
device is left as it was, with the reason in the error.

### Timeouts and slow devices

Two per-device timeouts govern the interactive transports (`ssh`, `telnet`):

- `--cmd-timeout` (seconds, default 60) is the hard limit on one command.
  A Cisco switch that prints `Building configuration...` and then goes
  **quiet** while it assembles the configuration needs a larger one: the
  capture waits for it rather than stopping at what it already has, and a run
  that outlives it fails with the device's own words (`device said: "Building
  configuration..."`) and a hint.
- `--idle-timeout` (milliseconds, default 700) is the quiet period that ends a
  command whose prompt rusted did not recognise. It is a fallback for unknown
  prompts; it never ends a command in the middle of building one.

Both live on the device, so they can be tuned once and forgotten:

```sh
rusted device add core-sw1 -H 10.0.0.1 -d cisco_ios -c lab --cmd-timeout 180
rusted device update core-sw1 --cmd-timeout 180 --idle-timeout 2000
```

or for a single run, without changing anything (`0` in the device means "use
the default"):

```sh
rusted backup run core-sw1 --cmd-timeout 3m --idle-timeout 2s
```

A failed run always records *why*: the error, plus the device's last meaningful
console line (`% Invalid input detected at '^' marker.`, `Building
configuration...`), which `rusted backup history NAME` shows in the DETAIL
column.

## Credential encryption

If a `secret` is configured (config file `secret`, or `RUSTED_SECRET`),
password / private-key / enable fields are encrypted with AES-256-GCM before
being written to SQLite (values are prefixed `enc:`). If it is unset, secrets
are stored in plaintext and rusted warns you. Plaintext and encrypted rows can
coexist, so you can enable encryption later — but rows written while encrypted
require the same secret to read, so **keep it stable** (the installer generates
one once and never rotates it for you).

## HTTP API / LibreNMS

The API token comes from the config file (`api_token`) or `RUSTED_API_TOKEN`:

```sh
rusted serve            # uses api_addr + api_token from config
rusted serve --addr :8080 --token "$(openssl rand -hex 32)"
```

All `/api/*` routes require `Authorization: Bearer $RUSTED_API_TOKEN`
(`/healthz` is open and reports the running version, as does `rusted --version`). Endpoints:

| Method & path | Description |
|---|---|
| `GET /api/devices` | List devices, with the outcome of each one's last backup |
| `POST /api/devices` | Add or update a device (JSON) |
| `GET /api/devices/{name}` | Device detail |
| `DELETE /api/devices/{name}` | Remove a device and its stored config |
| `GET /api/devices/{name}/history` | Backup history |
| `GET /api/devices/{name}/config` | Latest stored config (text); `?commit=` for an older one |
| `GET /api/devices/{name}/versions` | Stored versions, newest first (`?limit=`, 1–1000, default 100) |
| `GET /api/devices/{name}/diff` | Unified diff (`?from=`, optional `&to=`) |
| `POST /api/devices/{name}/backup` | Trigger a backup now |
| `POST /api/devices/{name}/execute` | Run one command on the device (off by default, see below) |
| `GET /api/credentials` | List credentials (no secrets returned) |
| `POST /api/credentials` | Add a credential (name, username, password, enable) |
| `DELETE /api/credentials/{name}` | Remove a credential |
| `GET /api/drivers` | List drivers |
| `GET /api/transports` | List transport names (JSON array of strings) |

The credential `GET` only reports whether a password/key/enable is set — it never
returns secret material.

A device (list entry or detail) looks like this; `last_backup` is `null` and
`last_status` / `last_message` are `""` until the first backup run:

```json
{"name": "core-rtr", "host": "10.0.0.1", "port": 22, "driver": "juniper_junos",
 "transport": "", "credential": "lab", "group": "dc1", "enabled": true,
 "last_backup": "2026-11-01T02:00:03+10:00", "last_status": "success",
 "last_message": "configuration updated"}
```

`POST /api/devices` takes the same fields (`enabled` optional, default `true`)
and answers `400` for an unsafe name or group. Posting an existing name updates
it; a changed `group` moves the stored config with it. Each `/versions` entry is
`{"commit", "date" (YYYY-MM-DD), "captured_at" (RFC 3339), "author", "subject"}`.

### Running ad-hoc commands

`POST /api/devices/{name}/execute` runs one non-interactive command on a device
over an SSH exec channel and returns its output. It hands the API token a shell on
every device, so it is **off by default**: enable it with `api_exec = true` in the
config, `RUSTED_API_EXEC=true`, or `rusted serve --allow-exec`.

```sh
curl -H "Authorization: Bearer $RUSTED_API_TOKEN" \
     -d '{"command": "/system resource print", "timeout": 20}' \
     http://localhost:8080/api/devices/core-rtr/execute
```

```json
{"device": "core-rtr", "status": "success", "output": "uptime: 3w2d…", "duration_ms": 412}
```

- `timeout` is 1–60 seconds (default 30) and covers connecting as well as running.
- Output is stdout and stderr together, capped at 32 KiB. Past the cap the command
  is stopped and `output` ends in `[output truncated]`.
- A non-zero exit, timeout or truncation gives `"status": "failed"` with the reason
  in `error`, alongside whatever output arrived first.
- Nothing is recorded in backup history or committed to the backup repo.

The LibreNMS plugin that consumes this API lives in
[`librenms-module/`](librenms-module/README.md).

## How change detection works

For each backup, rusted runs the driver's config commands, applies the driver's
line `Strip` rules, masks dynamic substrings (`internal/normalize`), then writes
the result to `backups/<group>/<device>.cfg`. It commits **only if the file
content actually changed** — so timestamps, uptimes, and "last changed" banners
never create noise in your git history. A run is recorded as `success`
(committed), `unchanged` (no diff), or `failed`.

## Scheduled backups

The `.deb` and `install.sh --global --service` already install and enable the
timer below (nightly at 02:00); this section is for other installs, or to change
the schedule. To change the time on an existing timer:

```sh
sudo systemctl edit rusted-backup.timer
# [Timer]
# OnCalendar=
# OnCalendar=*-*-* 03:30:00
```

The empty `OnCalendar=` clears the default before setting a new one.

`rusted backup run --all` backs up every enabled device, then exits — ideal for
a scheduler. It exits non-zero if any device failed, so cron/systemd surface
failures. Always pass `--config` (a scheduler's environment is minimal) and an
absolute path to the binary.

### Option A — cron

Edit the crontab of the user that owns the data directory (`crontab -e`, or
`sudo crontab -e` for a global install owned by root):

```cron
# Back up all devices every day at 02:00, one run at a time, with a log.
0 2 * * * /usr/bin/flock -n /tmp/rusted-backup.lock \
  /usr/local/bin/rusted --config /etc/rusted/config.toml backup run --all \
  >> /var/log/rusted-backup.log 2>&1
```

- `flock -n` prevents a slow run from overlapping the next one.
- Add `MAILTO=you@example.com` at the top of the crontab to be emailed on
  failure (cron mails any output; the non-zero exit also flags it).
- For a **user install**, use your paths instead, e.g.
  `~/.local/bin/rusted --config ~/.config/rusted/config.toml backup run --all`.

### Option B — systemd timer

More robust than cron (logging via journald, no overlap, easy status). Create
two unit files:

`/etc/systemd/system/rusted-backup.service`:

```ini
[Unit]
Description=rusted — back up all network device configs
After=network-online.target
Wants=network-online.target

[Service]
Type=oneshot
ExecStart=/usr/local/bin/rusted --config /etc/rusted/config.toml backup run --all
# User=rusted        # if you run rusted under a dedicated account
```

`/etc/systemd/system/rusted-backup.timer`:

```ini
[Unit]
Description=Run rusted backups on a schedule

[Timer]
OnCalendar=*-*-* 02:00:00
Persistent=true          # catch up if the machine was off at 02:00
RandomizedDelaySec=300   # optional: jitter to avoid hammering devices at once

[Install]
WantedBy=timers.target
```

Then enable it:

```sh
sudo systemctl daemon-reload
sudo systemctl enable --now rusted-backup.timer
systemctl list-timers rusted-backup.timer   # confirm next run
journalctl -u rusted-backup.service         # view backup output
```

Run it once by hand to verify: `sudo systemctl start rusted-backup.service`.

> Tip: this is independent of `rusted serve`. You can run the API service
> (`--service` in the installer) *and* a backup timer side by side.

## Roadmap

- `known_hosts` host-key pinning (SSH currently accepts any host key).
- Concurrent `--all` backups with a worker pool.
- Webhook/Slack notifications on backup failure.
- NETCONF transport.

## Project layout

```
install.sh          user/global installer
cmd/rusted/         CLI (cobra)
internal/config/    config file + env + flag resolution
internal/store/     SQLite: credentials, devices, run history
internal/secret/    AES-GCM encryption-at-rest
internal/transport/ transport interface + SSH and telnet implementations
internal/driver/    per-platform drivers
internal/normalize/ dynamic-string (timestamp/date/uptime) masking
internal/gitstore/  git-backed backup storage
internal/backup/    backup engine
internal/api/       HTTP API for LibreNMS
librenms-module/    LibreNMS plugin
docs/               transport & driver authoring guides
```
