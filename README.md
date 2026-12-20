# todotil

A terminal todo and meeting-notes tracker built around a **Now / Next / Later**
workflow, with a browsable History, undo, mouse support and plain-text
storage.

## Quick start

Download an archive for your platform from the
[releases page](https://github.com/relloyd/todotil/releases), and put the
`todotil` binary on your `PATH`. The binaries are not signed; if macOS stops
one you downloaded with a browser, run `xattr -d com.apple.quarantine todotil`.

Or, with Go 1.27 or newer, install directly with Go; no extra tools or source
checkout are needed:

```sh
go install github.com/relloyd/todotil@latest
todotil
```

To install from a source checkout and run the project's checks first, you can
use `task install`. `task` is an optional command runner; this repo's
`Taskfile.yml` defines the commands it can run. Install `task` once with Go:

```sh
go install github.com/go-task/task/v3/cmd/task@latest
```

Then, from the repository directory, run:

```sh
task install
```

Go installs commands into `$GOBIN`, or `$GOPATH/bin` if `GOBIN` is unset. Add
that directory to your `PATH` if `todotil` or `task` isn't found. Todotil stores
data in `~/.config/todotil`; override this with `--home` or `TODOTIL_HOME`.

## Using it

- **Views:** `1` Now · `2` Next · `3` Later · `4` History, or `tab` to cycle.
  `,` opens settings and `?` lists every key. In either, `/` filters the list by name, description or key (`ctrl+x`). In Now, Next, Later and History, `/` searches item titles as you type; `enter` keeps the search, `esc` clears it, and each tab remembers its own.
- **Add:** `a` opens the dialog. The first line is the title, then a blank line and an optional body.
  Lines like `- [ ] call Sam` become child todos. `[x]` marks one done and `[-]` rejected. The entry goes to the view you
  are in. Use `alt+n` / `alt+x` / `alt+l` / `alt+j` to send it to Now / Next / Later / Journal
  instead. `enter` adds a new line, `tab` indents, and `ctrl+s` saves (also when editing).
  Unfinished new-item text is saved in the app home and restored when you next add an item;
  `ctrl+k` clears it, `ctrl+z` undoes a clear while the dialog remains open.
- **Work:** `x` done/reopen · `ctrl+x` reject · `m` then `n`/`x`/`l`/`j` to move · `e` edit · `enter` details
  · `>`/`<` indent/outdent · `K`/`J` (or `shift+↑/↓`, `alt+k/j`) move up/down
  · `ctrl+k`/`ctrl+j` send to top/bottom
  · `u` undo · `U` unassign an agent.
- **Navigate:** `j`/`k`, `g`/`G`, `p` parent, `c` first child, `ctrl+o` back.
- **History:** `f` cycles All / Completed / Rejected / Journal; `s` switches between
  created and completed/rejected date, `r` reverses the order.
- **Copy:** `y` copies the item as Markdown. `v` releases the mouse so you can
  select text.
- **Contexts:** `C` switches between separate boards, such as work and
  personal, or creates one with `n`. Each context has its own items, undo
  history, backups and new-item draft; settings and keys are shared. The
  header shows the context's name once you have more than one. The app
  reopens in the context you used last.

## AI agents

Agents can take work from your lists and report back while the TUI is open:

```sh
todotil claim next --as claude-1 --json      # returns a claim ID like c-3f9a…
todotil note  c-3f9a… "tests passing" --json
todotil done  c-3f9a… --json
```

Claimed items show `@claude-1 2h` in the lists, and `U` unassigns one.
`todotil help agents` prints instructions to paste into another repo's
`AGENTS.md`. The full interface and its exit codes are in
[docs/agent-cli.md](docs/agent-cli.md).

## Contexts from the command line

```sh
todotil context                      # list them; * marks the one in use
todotil context new work
todotil context rename default personal
todotil context default personal     # what the CLI and agents use without --context
todotil --context work               # open the app on a context
todotil list --context work          # every command takes --context, or set TODOTIL_CONTEXT
todotil export > personal.jsonl      # every item and link title, one event per line
todotil import personal.jsonl --context copy   # into an empty context
```

`todotil context rm NAME` only forgets a context: its files stay on disk.

## Running a sync server

Sharing contexts between machines is being built. Its protocol is in
[docs/design/remote-protocol.md](docs/design/remote-protocol.md). The
server half ships now. Signing a client in to it comes in a later release.

```sh
todotil serve token new laptop       # prints a token once; only its hash is kept
todotil serve token list
todotil serve token rm laptop        # takes effect at once, no restart
todotil serve                        # listens on 127.0.0.1:8484
todotil serve --listen :8484 --dir /srv/todotil --tokens /srv/todotil/tokens
```

Clients accept plain HTTP only for localhost. Elsewhere, put the server
behind a reverse proxy that terminates TLS. The proxy should pass `Host` and
`X-Forwarded-Proto` through, or else start the server with
`--api https://todo.example.com/v1/`. Long polls hold requests open for up
to 30 seconds, so the proxy must not buffer responses. Behind a proxy every
client shares one limit on failed sign-ins.

## Files

| Path | Contents |
|---|---|
| `config.toml` | settings, including the History sort |
| `keys.toml` | key bindings (also editable from settings) |
| `theme.toml` | colour overrides on top of the chosen theme |
| `data/events-*.jsonl` | the append-only database of the first context |
| `backups/` | daily copies, the last 10 days kept |
| `contexts.toml` | the list of contexts, once you add one |
| `contexts/<name>/` | each further context's `data/`, `backups/` and draft |
| `last-context` | the context the app reopens in |
| `server/data/`, `server/tokens` | `todotil serve`'s contexts and token hashes |

See [AGENTS.md](AGENTS.md) for architecture and development notes.
