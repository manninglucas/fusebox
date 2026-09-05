# fusebox

Control your house lights with a filesystem.

fusebox mounts a FUSE filesystem on your Linux desktop where each room is a
folder and each light is a file. Reading a light file shows its state;
writing to it changes the state. The end goal is to drive the lights through
a WLED (ESP8266, DC12V) controller; the current version implements the FUSE
side with in-memory state, ready for the WLED client to be wired in.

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
```

Writes accept (case-insensitive, whitespace/comma/semicolon separated):

- `on`, `off`, `toggle`
- `power=on|off|true|false|1|0`
- `brightness=0-255` (aliases: `bri`, `bright`, `dim`)

`address=` is display-only and ignored on write. Invalid writes are rejected
with `EINVAL` and leave state unchanged. Examples:

```sh
cat /tmp/mnt/living/couch
echo "on brightness=200" > /tmp/mnt/living/couch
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
```

See `lights.toml.example` for a full example. The light name `all` is reserved
for the per-room control file.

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
fusebox --config lights.toml MOUNTPOINT [--debug]
```

| Flag      | Default       | Description                  |
| --------- | ------------- | ---------------------------- |
| `--config`| `lights.toml` | Path to the TOML light config |
| `--debug` | `false`       | Print FUSE debug output      |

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
format, FUSE node read/write/getattr behavior, and real-mount integration
tests (skipped automatically when `/dev/fuse` is unavailable).

## Status / next steps

- [x] FUSE filesystem: rooms as directories, lights + `all` as files
- [x] TOML configuration
- [x] In-memory light state with tests
- [ ] WLED HTTP client (`http://<address>/json/state`) wired into state changes
