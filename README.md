# Switchyard

Switchyard is a multi-backend file manager in the style of Midnight Commander and Transmit,
with a two-panel TUI and a non-interactive CLI. It is in early development: it works with
local disk and SFTP servers and runs jobs in a background daemon.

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
yard cp -r --detach photos backup:/2026 # leave the copy to the daemon
yard queue attach 3                     # follow it from another terminal
yard queue resume 3                     # finish an interrupted job
yard sites add backup file:///Volumes/Backup
yard sites add web sftp://deploy@example.com/var/www
yard sites test web                     # connect and list /var/www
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
| `queue [list\|attach\|pause\|resume\|cancel]` | List, follow, pause, resume, or cancel jobs |
| `daemon [run\|start\|stop\|status]` | Manage the background daemon |
| `actions <location>` | List a site's custom actions |
| `action <location>... <id> [--param k=v]...` | Run a custom action |
| `sites [list\|add\|rm\|test]` | Manage configured sites; `test` connects and lists the base path |
| `keys [--context name]` | Show the TUI's key bindings, and report conflicts on stderr |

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

Jobs are kept in a job database in the state directory. A job that was interrupted
resumes without repeating finished work, continuing partly copied files where they
stopped. A job that failed can be resumed with `yard queue resume <id>` to retry its failed
items, optionally with a different `--on-conflict` or `--trash-fallback`. `yard queue
cancel <id>` gives up on a stopped job and removes its partial files. `queue list` shows
unfinished jobs (`-a` includes finished ones, which are kept for a week).

### The TUI

`yard` with no command on a terminal opens two panels, each showing a directory on any
site. Jobs it starts run in the daemon when one is running or can be started (so they
continue after you quit), else in the process. Questions from jobs, such as what to do
when a file exists or an SSH host key to trust, come up as dialogs. It logs to `tui.log`
in the log directory.

The default keys follow Midnight Commander. On terminals that don't pass function keys,
Esc then a digit (Esc 5 for F5) or the Alt letter works instead:

| Key | Alternate | Does |
|---|---|---|
| F1 | Alt-H | Key bindings |
| F2 | Alt-A | Backend actions for the selection |
| F3 / F4 | Alt-V / Alt-E | View (text or hex) / edit in `$VISUAL` or `$EDITOR` |
| F5 / F6 | Alt-C / Alt-M | Copy / move to the other panel |
| Shift-F6 | Alt-R | Rename |
| F7 | Alt-N | Make directory |
| F8 | Alt-X, Delete | Move to the trash (the dialog says when a location has none) |
| Shift-F8 | Alt-D | Delete permanently |
| F9 | Ctrl-P, `:` | Command palette, including backend actions |
| F10 | Alt-Q | Quit |
| Insert, Space | | Select; `+` / `-` by pattern, `*` inverts |
| Tab | | Switch panels |
| Ctrl-R | | Refresh the panel |
| Ctrl-L | Alt-L | Go to a location |
| Ctrl-\\ | Alt-B | Bookmarks and recent locations |
| Alt-J | | Transfer queue: pause, resume, cancel, details |
| Alt-O | | Sites: add, edit, delete, test, set passwords |
| Alt-Y | | Sync to the other panel, after a preview |
| `/`, Alt-., Alt-S | | Filter, show hidden files, change the sort |
| Ctrl-O | | A shell in the panel's local directory |

The mouse selects (click), opens (double click), scrolls, and presses the bar's F-keys.
Each panel's bottom line shows the selection, the free space where the backend reports
it, and the listing's age once it is over a minute old.

Remote listings are cached (in the daemon when one runs, so every client shares them).
Entering a directory listed before shows the cached listing at once, with `…` after the
location while it is checked; changes then appear in place. Local directories and
backends that report changes are never served stale. Checking happens:

| When | SFTP | Aggressive backends |
|---|---|---|
| Every `poll_interval`, for directories on display | 30s | only with `poll_interval_aggressive` |
| On entering a directory | always | if listed over a minute ago |
| When the terminal or panel gains focus | if listed over 10s ago | if listed over a minute ago |
| Ctrl-R (refresh) | lists again, waiting for the result | same |

Changes made through Switchyard update the cache as they happen. A listing nobody shows
is dropped after 5 minutes (30 for aggressive backends), and all of a site's listings
when its connection is lost. Transfers, sync, and CLI commands always list the backend
directly.

`keymap.toml` next to `config.toml` changes bindings per context (`global`, `panel`,
`viewer`, `dialog`, `queue`, `palette`). A key is a name such as `f5`, `shift+f8`,
`ctrl+r`, or `alt+c`; space separates the keys of a chord, such as `"esc 5"`. A value
of `""` removes a binding, and `action:<id>` binds a backend action. `yard keys` lists the
result.

```toml
[panel]
"ctrl+k" = "panel.mkdir"
"f2" = "action:putio.zip_download"
"alt+a" = ""

[viewer]
"x" = "viewer.close"
```

### The daemon

Jobs run in a background daemon, which commands that run jobs (`cp`, `mv`, `put`, `get`,
`rm`, `sync`, `action`, `queue resume`, `queue attach`) start when it isn't running. Other
commands use it only if it is running. A command waits for its job and reports the
result; with `--detach` it prints the job ID and exits, leaving the job running, and
`yard queue attach <id>` follows it from any terminal. Ctrl-C while following a job in the
daemon cancels it. With `--interactive`, the attached command answers the job's questions;
a job that asks with nobody attached waits as `needs-input` until an interactive command
attaches. The daemon exits after `daemon.idle_timeout` with no connected commands and no
queued, running, or waiting job. `yard daemon stop` interrupts active jobs by default
(`--jobs=wait|cancel|refuse` changes that); the next daemon resumes interrupted jobs when
it starts.

`--daemon` (or `SWITCHYARD_DAEMON`, or `daemon.mode`) chooses:

- `auto` (the default): use the daemon, falling back to running in this process with a
  warning when it can't start or its protocol version doesn't match.
- `off`: run jobs in this process. Ctrl-C interrupts the job, which `queue resume`
  finishes later; without the daemon, jobs running in another process are not listed.
- `required`: use the daemon or fail.

A daemon from an older release is replaced when it has no active jobs; with active jobs,
`auto` runs in-process and `required` waits up to `--wait-timeout` for them to finish. A
daemon from a newer release is never replaced. Sites added to the config work in a running
daemon; other settings take effect when it restarts.

The socket is `~/Library/Application Support/switchyard/run/d.sock` on macOS and
`$XDG_RUNTIME_DIR/switchyard/d.sock` on Linux, or `/tmp/switchyard-<uid>/d.sock` when that
path is too long or unavailable (the directory must belong to the user and be closed to
others). It is mode 0600, accepts only processes of the same user, and is recreated if
something removes it. The daemon logs to `daemon.log` in the log directory. Windows has no
daemon; `auto` runs in-process there.

### SFTP

An `sftp` site connects over SSH (`sftp://[user@]host[:port][/path]`). Settings come from
`~/.ssh/config` and `/etc/ssh/ssh_config` for the site's host, as with `ssh`: `HostName`,
`Port`, `User`, `IdentityFile`, `IdentitiesOnly`, `IdentityAgent`, `ProxyJump`,
`ProxyCommand`, `UserKnownHostsFile`, `GlobalKnownHostsFile`, `HostKeyAlias`,
`StrictHostKeyChecking`, `HashKnownHosts`, `ConnectTimeout`, `ServerAliveInterval`, and
`ServerAliveCountMax`. The site's own host, port, and user win over the file. Two site
options add to it: `identity_file` (a key tried first) and `proxy_jump` (as `ssh -J`, or
`none`).

Authentication tries the SSH agent and key files, then keyboard-interactive, then a
password. A password, or the passphrase of an encrypted key, comes from the keychain
(`yard sites add --password` stores one), else it is asked. Host keys are checked against
`known_hosts`; an unknown key is asked about and then added, and a changed key is refused
unless accepted for the session. Questions need `--interactive` on a terminal; a job that
can't ask waits as `needs-input` until an interactive command attaches.

Server-side copy, hard-link-based exclusive renames, checksums, and fsync are used when
the server offers the OpenSSH extensions for them. SFTP has no trash, so deleting there
needs `--permanent` (or `--trash-fallback=permanent`). Relative locations (`web:dir`)
resolve against the site's path, or `/` when it has none.

Global flags:

| Flag | Default | Meaning |
|---|---|---|
| `--config` | `<config dir>/config.toml` | Config file |
| `--daemon` | `auto` | Run jobs in the daemon: `auto`, `off`, or `required` (see The daemon) |
| `--wait-timeout` | `daemon.wait_timeout` | How long to wait for the daemon to start or become replaceable |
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
[ui]
show_hidden = false
keymap = "mc"            # the preset keymap.toml changes

[daemon]
mode = "auto"            # auto | off | required
idle_timeout = "5m"      # exit after this long with nothing to do
wait_timeout = "30s"     # how long commands wait for the daemon to start
# socket = "/path/to/d.sock"

[delete]
default = "trash"        # trash | permanent
trash_fallback = "ask"   # ask | permanent | fail, where there is no trash

[transfer]
concurrency = 4
per_site_concurrency = 2
preserve_mtime = true
partial_suffix = ".switchyard-partial"

[cache]                  # remote directory listings
max_entries = 500000     # entries held across all listings
poll_interval = "30s"    # check directories on display; "0s" turns polling off
# poll_interval_aggressive = "5m"  # the same for backends with expensive listings

[sites.docs]
type = "file"
path = "/Users/me/Documents"

[sites.web]
type = "sftp"
host = "example.com"     # or a Host alias from ~/.ssh/config
user = "deploy"
path = "/var/www"
options = { identity_file = "~/.ssh/deploy_ed25519" }
```

`yard sites add` and `yard sites rm` edit the file in place and keep its comments. Site
secrets are read from the OS keychain (service `switchyard`, account `site:<name>`), or
from `SWITCHYARD_SECRET_<NAME>` in the environment, which takes precedence.

## Files

| Purpose | macOS | Linux |
|---|---|---|
| Config | `~/Library/Application Support/switchyard` | `$XDG_CONFIG_HOME/switchyard` (`~/.config/switchyard`) |
| State (job database `jobs.db`, TUI `bookmarks.json`) | `~/Library/Application Support/switchyard/state` | `$XDG_STATE_HOME/switchyard` (`~/.local/state/switchyard`) |
| Logs (`daemon.log`, `tui.log`) | `~/Library/Logs/switchyard` | `$XDG_STATE_HOME/switchyard/logs` |
| Cache (viewer and editor copies of remote files) | `~/Library/Caches/switchyard` | `$XDG_CACHE_HOME/switchyard` (`~/.cache/switchyard`) |
| Daemon socket and lock | `~/Library/Application Support/switchyard/run` | `$XDG_RUNTIME_DIR/switchyard` |

## Development

```sh
make build   # binaries in bin/
make test    # go test -race
make lint    # golangci-lint
make fmt     # goimports
make fix     # go fix
make check   # report formatting and fix issues without changing files (CI runs this)
make generate    # regenerate internal/rpc/pb from proto/ with buf
make proto-lint  # buf lint
```

`goimports` runs through `go tool`, pinned in `go.mod`. `golangci-lint` v2 must be installed
separately. buf runs through `go run` at a pinned version. CI also checks that the
generated code is current and runs `buf breaking` against the previous commit; change the
protocol compatibly (new fields and messages) and bump `pb.ProtocolMajor` only for a
breaking change.

SFTP tests run against an in-process server, and against OpenSSH's `sftp-server` when it
is installed. `SWITCHYARD_TEST_SSHD=1 go test ./internal/backend/sftp` also starts an
unprivileged `sshd` on a loopback port.

## License

MIT; see [LICENSE](LICENSE).
