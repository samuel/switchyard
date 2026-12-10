# Switchyard

Switchyard is a multi-backend file manager in the style of Midnight Commander and Transmit,
with a two-panel TUI and a non-interactive CLI. It is in early development: the command
line works with local disk; SFTP, the background daemon, and the TUI are not built yet.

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
yard ls -l ~/Documents                  # list a directory
yard cp -r photos backup:/2026          # copy into a configured site
yard mv draft.txt final.txt             # rename
yard rm old.log                         # move to the trash
yard rm -r --permanent build            # delete for good
yard sync --mirror photos backup:/photos # make backup:/photos match photos
yard queue resume 3                     # finish an interrupted job
yard sites add backup file:///Volumes/Backup
```

Locations are local paths (relative to the working directory), configured sites as
`name:/path` (or `name:path`, relative to the site's base path), or URIs such as
`file:///Users/me`. In URIs, write `?` as `%3F` and `#` as `%23`.

| Command | Does |
|---|---|
| `ls [-l] [-a] [-R] [location...]` | List directories; hidden entries need `-a` |
| `stat <location>` | Show an entry's details without following links |
| `cat <location>...` | Write files to stdout |
| `mkdir [-p] <location>...` | Create directories |
| `cp [-r] <source>... <destination>` | Copy; into the destination if it is a directory |
| `mv <source>... <destination>` | Move or rename; across sites it copies, verifies, then deletes |
| `put` / `get` | `cp` with local sources / a local destination |
| `rm [-r] [--permanent] <location>...` | Move to the trash, or delete permanently |
| `sync [--mirror] [--dry-run] <source> <destination>` | Copy new and changed files; `--mirror` also deletes extras |
| `queue [list\|cancel\|resume]` | List, cancel, or resume jobs |
| `actions <location>` | List a site's custom actions |
| `action <location>... <id> [--param k=v]...` | Run a custom action |
| `sites [list\|add\|rm\|test]` | Manage configured sites |

`cp`, `mv`, `put`, and `get` take `--on-conflict` (`ask`, `overwrite`, `skip`,
`skip-same`, `newer`, `rename`, `continue`, or `fail`; the default is `fail`, or `ask` with
`--interactive`) and `--symlinks` (`preserve`, `follow`, or `skip`). `rm` takes
`--trash-fallback` (`ask`, `permanent`, or `fail`) for locations without a trash. Progress
shows on stderr when it is a terminal.

`sync` makes the destination directory match the source directory's contents. Files count
as unchanged when size and modification time match (`--compare=size-mtime`, the default),
when size and checksum match (`hash`), or by size alone (`size`). `--mirror` also deletes
destination entries the source lacks, to the trash unless `--permanent` (following
`[delete]` in the config, like `rm`). A mirror deletes nothing under a source directory it
couldn't list, refuses when the source is empty or missing (`--allow-empty-source`
overrides), and with `--max-delete N` fails before deleting anything if it would delete
more than N entries. `--dry-run` prints what would change.

Jobs are kept in a job database in the state directory. Ctrl-C, or the process dying,
leaves the job interrupted; `yard queue resume <id>` finishes it without repeating
finished work, continuing partly copied files where they stopped. A job that failed can be
resumed the same way to retry its failed items, optionally with a different
`--on-conflict` or `--trash-fallback`. `yard queue cancel <id>` gives up on a stopped job
and removes its partial files. `queue list` shows unfinished jobs (`-a` includes finished
ones, which are kept for a week); jobs running in another process are not listed.

Global flags:

| Flag | Default | Meaning |
|---|---|---|
| `--config` | `<config dir>/config.toml` | Config file |
| `--interactive` | off | Ask questions (conflicts, confirmations) when stdin is a terminal |
| `--json` | off | Write machine-readable JSON to stdout |
| `--log-level` | `warn` | Log level for messages on stderr: `debug`, `info`, `warn`, or `error` |

Without `--interactive` and a terminal, nothing is ever asked: `ask` on the command line
is a usage error, and `ask` in the config acts as `fail`.

Exit codes: 0 success, 1 failure, 2 usage error, 3 partial failure (some items failed).

## Configuration

`config.toml` in the config directory (see Files). Every key is optional; unknown keys are
errors.

```toml
[delete]
default = "trash"        # trash | permanent
trash_fallback = "ask"   # ask | permanent | fail, where there is no trash

[transfer]
concurrency = 4
per_site_concurrency = 2
preserve_mtime = true
partial_suffix = ".switchyard-partial"

[sites.docs]
type = "file"
path = "/Users/me/Documents"
```

`yard sites add` and `yard sites rm` edit the file in place and keep its comments. Site
secrets are read from the OS keychain (service `switchyard`, account `site:<name>`), or
from `SWITCHYARD_SECRET_<NAME>` in the environment, which takes precedence.

## Files

| Purpose | macOS | Linux |
|---|---|---|
| Config | `~/Library/Application Support/switchyard` | `$XDG_CONFIG_HOME/switchyard` (`~/.config/switchyard`) |
| State (job database `jobs.db`) | `~/Library/Application Support/switchyard/state` | `$XDG_STATE_HOME/switchyard` (`~/.local/state/switchyard`) |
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
