# fusebox

Control your house lights with a filesystem.

fusebox mounts a FUSE filesystem on your Linux desktop where each room is a
folder and each light is a file. Reading a light file shows the controller's
live state (fetched via `GET /json/state`, cached for a few seconds so
browsing doesn't hammer the ESP); writing pushes the new state via
`POST /json/state` and updates the file. If the controller is unreachable,
files keep their last-known state.

## Layout

```
/<room>/           directory per room
/<room>/<light>    file per light (readable + writable)
/<room>/all        room control file — one write applies to every light in the room
```

A light file looks like this:

```
address=192.168.1.10
power=on
brightness=128
color=#FF0000
```

Writes accept (case-insensitive, whitespace/comma/semicolon separated):

- `on`, `off`, `toggle`
- `red`, `green`, `blue`, `white` (setting a color implies `on`)
- `power=on|off|true|false|1|0`
- `brightness=0-255` (aliases: `bri`, `bright`, `dim`)
- `color=<red|green|blue|white|#RRGGBB>` (aliases: `colour`, `col`, `rgb`)

`address=` is display-only and ignored on write. Invalid writes are rejected
with `EINVAL` and leave state unchanged (nothing is sent to WLED). If the
WLED controller is unreachable, the write fails with `EIO` and the file
keeps its previous state. Examples:

```sh
cat /tmp/mnt/living/couch
echo "on brightness=200" > /tmp/mnt/living/couch
echo "red" > /tmp/mnt/dining/ceiling
echo "off" > /tmp/mnt/living/all
echo "toggle" > /tmp/mnt/kitchen/ceiling
```

## Configuration

Lights are configured in a TOML file — one `[rooms.<room>.<light>]` table per
light, each with the address of its WLED controller:

```toml
[rooms.living.couch]
address = "192.168.1.10"

[rooms.living.lamp]
address = "192.168.1.11"

[rooms.kitchen.ceiling]
address = "kitchen.local"

[rooms.dining.ceiling]
address = "wled-diningroom.local"
```

The address may be a bare host (`wled-diningroom.local`, an IP, `host:port`)
or a full URL — fusebox POSTs to `http://<address>/json/state`.

See `lights.toml.example` for a full example. The light name `all` is reserved
for the per-room control file.

## Quickstart (real WLED controller)

```sh
go build -o /tmp/fusebox ./src
mkdir -p /tmp/mnt
cp lights.toml.example lights.toml  # has [rooms.dining.ceiling] = "wled-diningroom.local"
/tmp/fusebox --config lights.toml /tmp/mnt
```

In another terminal:

```sh
cat /tmp/mnt/dining/ceiling   # live controller state, no write needed
echo "red" > /tmp/mnt/dining/ceiling
echo "green" > /tmp/mnt/dining/ceiling
echo "off" > /tmp/mnt/dining/ceiling
fusermount -u /tmp/mnt
```

Tips:

- Run fusebox in the foreground first — its log lines (`WLED push failed…`)
  tell you immediately whether a problem is the HTTP hop or the mount.
- If `wled-diningroom.local` doesn't resolve (mDNS can be flaky), use the
  controller's IP from your router or the WLED app in `lights.toml` instead.
- On slow WiFi, bump the per-request timeout: `--wled-timeout 10s`.

## Build

Requires Go (see `go.mod`) and FUSE (`libfuse`, `/dev/fuse`).

```sh
go build -o /tmp/fusebox ./src
```

## Run

```sh
mkdir -p /tmp/mnt
cp lights.toml.example lights.toml  # or write your own
/tmp/fusebox --config lights.toml /tmp/mnt
```

### Command line usage

```
fusebox --config lights.toml MOUNTPOINT [--debug] [--dry-run] [--wled-timeout 5s] [--wled-refresh 5s]
```

| Flag             | Default       | Description                                        |
| ---------------- | ------------- | -------------------------------------------------- |
| `--config`       | `lights.toml` | Path to the TOML light config                      |
| `--debug`        | `false`       | Print FUSE debug output                            |
| `--dry-run`      | `false`       | Skip WLED HTTP calls, memory only                  |
| `--wled-timeout` | `5s`          | Timeout per WLED request                           |
| `--wled-refresh` | `5s`          | How often reads poll the controller (`0` = every read) |

`MOUNTPOINT` (positional, required) is an existing empty directory to mount on.

Unmount with:

```sh
fusermount -u /tmp/mnt
```

## Tests

```sh
go vet ./...
go test ./... -race -count=1 -v
```

The suite covers config parsing/validation, light state commands and render
format, the WLED client (payload shape, URL handling, error paths), FUSE
node read/write/getattr behavior, and real-mount integration tests (skipped
automatically when `/dev/fuse` is unavailable).

## Status / next steps

- [x] FUSE filesystem: rooms as directories, lights + `all` as files
- [x] TOML configuration
- [x] WLED JSON client (`POST http://<address>/json/state` with full state)
- [x] Colors: red/green/blue/white + hex
- [x] Reads show live controller state (TTL-cached, failure-safe)
- [ ] Effects/segments beyond the primary color
