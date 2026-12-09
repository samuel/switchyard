# Switchyard

Switchyard is a multi-backend file manager in the style of Midnight Commander and Transmit,
with a two-panel TUI and a non-interactive CLI. It is in early development: the local
backend and transfer engine exist, but the command line has no file commands yet.

## Goals

- One backend interface for very different systems: local disk and SFTP first, then S3,
  put.io, SMB, WebDAV, and Flipper Zero devices.
- Optional backend features discovered at runtime instead of assumed.
- Backend-specific actions (for example put.io zip-then-download, S3 ACL changes) available
  in every frontend without backend-specific UI code.
- Recursive copy, move, delete, and sync everywhere, with a background transfer queue,
  resume, and server-side copy.
- Delete moves to the trash by default; permanent delete is always explicit.
- The TUI, CLI, and a later GUI share one core, so they behave the same.

macOS and Linux are supported. Windows builds but is not supported.

## Install

Requires Go 1.27 or later.

```sh
go install samuelks.com/switchyard/cmd/yard@latest
```

`yard` and `switchyard` are the same program; install `cmd/switchyard` for the long name.

## Usage

```sh
yard --help
yard --version
```

Global flags:

| Flag | Default | Meaning |
|---|---|---|
| `--log-level` | `warn` | Log level for messages on stderr: `debug`, `info`, `warn`, or `error` |

Exit codes: 0 success, 1 failure, 2 usage error.

## Files

| Purpose | macOS | Linux |
|---|---|---|
| Config | `~/Library/Application Support/switchyard` | `$XDG_CONFIG_HOME/switchyard` (`~/.config/switchyard`) |
| State | `~/Library/Application Support/switchyard/state` | `$XDG_STATE_HOME/switchyard` (`~/.local/state/switchyard`) |
| Logs | `~/Library/Logs/switchyard` | `$XDG_STATE_HOME/switchyard/logs` |
| Cache | `~/Library/Caches/switchyard` | `$XDG_CACHE_HOME/switchyard` (`~/.cache/switchyard`) |

## Development

```sh
make build   # binaries in bin/
make test    # go test -race
make lint    # golangci-lint
make fmt     # goimports
make fix     # go fix
make check   # report formatting and fix issues without changing files (CI runs this)
```

`goimports` runs through `go tool`, pinned in `go.mod`. `golangci-lint` v2 must be installed
separately.

## License

MIT; see [LICENSE](LICENSE).
