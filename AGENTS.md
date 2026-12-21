# AGENTS.md

Guidance for anyone (human or AI agent) working on **todotil**, a Bubble Tea
terminal app for todos and meeting notes with a Now / Next / Later workflow.
It also has a CLI that lets AI agents claim, annotate and complete items while
the TUI is open. For how agents *use* that CLI (in other repos), see
[docs/agent-cli.md](docs/agent-cli.md) and `todotil help agents`. This file
is about developing todotil itself.

## Quick start

```sh
task            # fmt, vet, lint, test (race), build → ./bin/todotil
task run        # run against ./tmp/home, never your real data
task ci         # what CI runs: gofmt check, vet, go.mod tidiness, govulncheck, tests (race)
task lint       # golangci-lint (CI runs it separately from task ci)
task install    # full check, then `go install` into $GOBIN / $GOPATH/bin
```

Run `task --list` for everything. Before calling any change done, `task ci`
and `task lint` must pass. Don't skip lint or the race detector.

## Toolchain

- Go **1.27** (`go.mod` says `go 1.27`). Older local toolchains auto-download
  it via `GOTOOLCHAIN=auto`.
- The golangci-lint installed by Homebrew was built with Go 1.26, and it refuses to
  lint a 1.27 module ("Go language version used to build golangci-lint is lower
  than the targeted Go version"). The Taskfile therefore runs a **pinned**
  golangci-lint via `go run …@v2.14.0`. Bump the pin in `Taskfile.yml`; don't
  switch back to the system binary.
- Don't set misspell's `locale: UK` in `.golangci.yml`, because it flags library
  identifiers (`lipgloss.Color`, `image/color`, `lipgloss.Center`). Prose in
  comments and UI uses British spelling ("colour") and the linter accepts it.

## Libraries (use these, not the v1 equivalents)

| Purpose | Module |
|---|---|
| TUI runtime | `charm.land/bubbletea/v2` |
| Styling, layout, overlays | `charm.land/lipgloss/v2` |
| Text input | `charm.land/bubbles/v2/textarea` |
| ANSI-aware width/truncate/wrap | `github.com/charmbracelet/x/ansi` |
| Config files | `github.com/BurntSushi/toml` |
| Data lock (per write) | `github.com/gofrs/flock` |
| Clipboard | `github.com/atotto/clipboard`, falling back to `tea.SetClipboard` (OSC 52) |
| HTML title parsing | `golang.org/x/net/html` |
| Tests | `github.com/stretchr/testify` (`assert` / `require`) |

Bubble Tea v2 notes that caught us out or are easy to forget:

- `View()` returns a `tea.View`. Alt screen, mouse mode and window title are
  **fields on the view** (`v.AltScreen`, `v.MouseMode`), not program options.
- Keys are `tea.KeyPressMsg`. `msg.String()` returns the typed text when there
  is any (`"K"`, `">"`, `"?"`), otherwise the keystroke (`"ctrl+o"`,
  `"shift+up"`, `"alt+j"`). Match against both `String()` and `Keystroke()`
  (see `Model.keyMatches`).
- Basic kitty keyboard disambiguation is always on, so `shift+enter` works in
  modern terminals. `ctrl+j` is the portable newline fallback.
- Paste arrives as `tea.PasteMsg`, not as key presses.
- Overlays use `lipgloss.NewCompositor(NewLayer(base), NewLayer(dlg).X().Y().Z(1)).Render()`.
  The compositor trims trailing spaces, which is harmless.
- `textarea`: set `DynamicHeight`, `MaxHeight` (the viewport rows) **and**
  `MaxContentHeight`. Without `MaxContentHeight`, `MaxHeight` also caps how many
  lines can be typed. Its default keymap binds `alt+l` (lowercase word), which
  clashes with our "classify as Later", so we disable it.
- `tea.Tick` commands sleep. Never execute them in tests (see `runCmd` in
  `ui_test.go`, which is only used on non-blocking commands).

## Layout

```
main.go                   global flags, legacy-lock check, dispatch to a CLI command or the TUI
todo                      domain (public, for servers): Item, Board (state + view queries), Service (operations, undo),
                          claims.go (agent claims/notes), checkbox sync
remote                    remote protocol (public): wire types, Event (item JSON kept opaque), HTTP client
remote/server             the protocol's HTTP handler over Store and Auth interfaces (public, for other servers)
remote/remotetest         conformance kit: remotetest.Run(t, Target) checks any server against the spec
internal/serve            `todotil serve`: FileStore (a JSONL file per context), TokenFile (hashed tokens), Run
internal/remotelog        todo.Log over a server: a shared local mirror (a store.Log), optimistic writes, background long poll
internal/creds            server sign-ins: credentials.toml plus the OS keychain (zalando/go-keyring)
internal/boards           opens a context's log, local or remote, for both the CLI and the TUI
internal/store            JSONL event log shared between processes (split files, per-write lock), backups/prune
internal/cli              agent/script subcommands, JSON output, exit codes, `help agents` guide
internal/config           config.toml, keys.toml (Actions + KeyMap), theme.toml (palettes),
                          contexts.toml (the context registry, written under a lock)
internal/links            URL/Markdown-link detection, page-title fetcher
internal/fuzzy            filter matching (fuzzy, by word, or exact for key bindings)
internal/termtext         board text made safe for a terminal: control characters dropped, or escaped in JSON
internal/ui               Bubble Tea model: model.go (dispatch), render.go, editor.go,
                          detail.go, settings.go (settings + help), filter.go (the / prompt), actions.go,
                          mouse.go, background.go, contexts.go (switcher, per-context state)
```

Keep the dependency direction: `ui, cli → todo, store, config, links`.
`store → todo` for the `Event` type only. `todo` imports nothing from this
repo. `remote → todo`, `remote/server → remote`, `internal/serve →
remote/server`, and `cli → serve`. `remotelog → store, remote`;
`boards → remotelog, creds, store`; `cli, ui → boards, termtext`. Nothing under
`remote` imports `internal/`.

`todo`, `remote`, `remote/server` and `remote/remotetest` are public, so
that another server for the remote protocol
([docs/design/remote-protocol.md](docs/design/remote-protocol.md)) can reuse
the handler, run the same rules as the TUI and prove itself with the kit.
They make **no compatibility promise** before 1.0: change them freely, but
keep `todo` free of storage, UI and CLI concerns. Everything else stays
under `internal/`.

## Architecture and invariants

**One record per item, event-sourced.** `data/events-NNNNNN.jsonl` is an
append-only log of `put` (full item snapshot), `del`, and `link` (cached page
title) events. Every file starts with a `meta` line holding the format
version. The board is rebuilt by replaying all files in name order, last
write wins. Rules:

- Never mutate an `*Item` in place. `tx.get()` returns a clone. Change it, then
  `tx.put()` it. Snapshots in the undo stack and the board share pointers,
  so in-place edits would corrupt undo.
- Every change goes through a `Service` method built on `s.run(label, record, fn)`:
  1. **Sync.** Replay events other processes wrote.
  2. **Compute.** `fn` stages changes on a cloned board (`t.w`).
  3. **Commit.** Diff the touched items. Then `Log.Update` takes the file lock,
     replays any events that arrived meanwhile, and checks that every touched
     item is still the **same pointer** it was. A put replaces the pointer, so
     identity means "unchanged".
  4. **Race.** If another process got in first, the commit returns `errRetry`
     and `run` recomputes `fn` on the new state (up to `maxRetries`).
     Selection logic like `claim next` therefore never hands two agents the
     same item. Put decisions inside `fn`, not before `run`.
  5. **Apply.** Only after a durable append are the mutations applied to the
     live board. If the append fails, state is unchanged.
- `fn` may run several times. Keep it free of side effects outside `t`, and reset
  any captured results at its start.
- Every event carries `By` (the actor: agent name, or `""` for the TUI user).
  `Board.LastActor` powers "claude-1 changed it since" messages.
- Undo is in memory (depth from settings, default 10) and only for the TUI user.
  It replays `Before` snapshots as a new, unrecorded transaction, **only if** every
  item still is the `After` pointer that action produced. Otherwise it returns
  `UndoConflictError` and the entry is dropped. Agent operations are never
  recorded (`record=false`). Navigation (jumps) and link titles aren't undoable.
- Bump `todo.FormatVersion` (which `store.FormatVersion` follows) whenever
  items gain fields an older binary would drop when it rewrites a snapshot.
  It is 3 now: rejection fields were added after v2 added claims, notes and
  `created_by`/`completed_by`.
  - Older binaries refuse newer files, and that behaviour is deliberate.
  - The first append after an upgrade starts a new file with the new header,
    because appending newer events under an older header would let old binaries
    misread them.
- **Many processes share the log.** There is no session lock.
  - `Log.Update` and `Log.Poll` hold `data/.lock` only while reading new bytes and
    appending. Each `Log` remembers how far it has read (file number and offset).
  - `Poll` checks sizes without the lock first, which makes it cheap enough for
    the TUI's 500ms tick.
  - Each process's `store.Log` holds its own flock descriptor. That makes
    goroutines with separate `Log`s a faithful stand-in for separate processes
    in tests.
- **Older binaries.** v1 binaries held `todotil.lock` for their whole session.
  `store.CheckLegacyLock` refuses to run while one does. Keep that check until
  v1 is long gone.
- The reader skips unparsable lines (a torn write after a crash). Before
  appending, a missing final newline is written first.
- New files start once the current one would pass `MaxSize` (10MB).
- The live data files are never rewritten. The one truncation: when an append
  fails, `Log.append` cuts the file back to where the append started, while still
  holding the lock, so no process replays half a transaction. If that cut fails
  too, the writer leaves its offset where it was and replays the surviving lines
  like everyone else. Only `backups/` is pruned.

**Contexts.** A context is a separate board: its own event log, backups and
new-item draft. `config.Paths` has `Home` (settings, keys, theme,
`contexts.toml`, shared) and `Root` (the context's files). The first context
lives in the home itself (`dir = "."`), so installs from before contexts
keep their data where it was and nothing is moved. Rules:

- `contexts.toml` is written only through `config.UpdateContexts`, which
  takes `.contexts.lock`, re-reads the file and validates the result. The
  TUI and CLI may both change it at once. Without the file there is one
  context, `default`, and reading never creates it.
- Renaming changes only the name, never the directory. `rm` only
  unregisters, and refuses the default context and the one in the home.
- The CLI resolves `--context` (before or after the command), then
  `$TODOTIL_CONTEXT`, then `default`. The TUI uses `--context`, then
  `last-context`, then `$TODOTIL_CONTEXT`, then `default`; the CLI never reads
  `last-context`, so agents don't follow what the TUI shows.
- The TUI keeps each opened context's `Service` (undo stack included),
  cursors, filters and jumps in `Model.boards` while another is on screen,
  and `Sync`s on switching back. Link-title fetches carry the service that
  asked, so a late answer lands in the right board. Daily backups cover every
  context with a data directory, opened or not.

**Remote protocol server** (`remote/server`, served by `todotil serve`).
- The spec is the contract. Change `docs/design/remote-protocol.md` and the
  kit (`remote/remotetest`) along with any behaviour change, and keep
  `internal/serve`'s `TestConformance` passing.
- Servers read only an event's envelope (`op`, the item's ID, `url`,
  `title`, `by`). `remote.Event` keeps the rest as raw JSON. Never decode
  items into `todo.Item` on the server side, because item fields from a
  newer client would be dropped. `OpaqueItems` in the kit checks this.
- `Store.Append` calls `decide` under the store's write lock, with the
  context's current versions and keys. Every check that must be atomic with
  the write (idempotency key, format, `base` versions) lives in `decide`, so
  a store only has to serialise appends per context.
- The idempotency key is checked before `base`, so a resend whose answer was
  lost gets `200 duplicate` even when its base is now stale.
- `FileStore` fsyncs each transaction before answering and cuts a torn last
  line at start (it was never acknowledged). A raised format is saved to
  `context.json` *before* the line, so a crash can't leave newer data under
  an older format. If a failed append can't be cut back off, the context
  refuses appends until a restart repairs the file. It holds an exclusive
  lock on its directory: one server per data directory.
- `TokenFile` keeps SHA-256 hashes only, refuses a file group or others can
  read (except on Windows, where Go reports 0666 for any writable file),
  and re-reads it when it changes, so `serve token` commands take effect
  without a restart. "Changed" includes being a different file (`rm` then
  `new` can keep its size and mtime) and an mtime within the last 2s, since
  a second write in one coarse mtime tick wouldn't move it.
- A long poll whose `after` is beyond the head answers at once, so a client
  holding history the server lost (a restore from backup) finds out
  straight away.

**Remote contexts** (`internal/remotelog`). A context with `remote` and
`remote_id` in `contexts.toml` is held by a server; its dir holds only
`mirror/`.
- The mirror is a `store.Log` holding **confirmed** transactions only, in
  seq order, each event's `tx` being the server's seq. Every process on the
  machine shares it under its flock. `addLocked` appends only the contiguous
  run after the head it sees, so the mirror never has gaps or duplicates.
- `mirror/origin.json` names the server and context the mirror holds. A
  mirror without it, or with another context's (a name removed and added
  again), is removed and started again, and so is one whose head is ahead
  of the server's (a server restored from backup). It's only a cache.
  `config.Contexts.Add` gives a new context a directory no listed context
  uses, since a renamed context keeps its old one.
- `Update` sends `after` = head and `base` = each touched item's version as
  this process saw it. On 409 it feeds the missed transactions to `fn`
  again; the Service's pointer check then returns `errRetry` and the
  operation recomputes, exactly as with the local file lock. So no change
  to `todo` was needed, and `claim next` keeps its guarantee across
  machines.
- A process's own writes are remembered by seq (`own`) and never handed back
  to its Service as foreign, which would replace pointers and break undo.
- `Poll` never waits on the network: it drains what `Run` fetched and
  `TryLock`s for the mirror. `Run` (TUI only) long-polls in the background.
  CLI calls catch up once at open, with a 5s timeout.
- Offline (transport errors, 502/503/504) opens read-only from the mirror:
  `Status` says so, writes return `*OfflineError` (exit 9), and the TUI shows
  a badge. A 401 is `*SignInError` (exit 8); only a missing sign-in is,
  not a credentials.toml that can't be read. Right after a failure, writes
  fail fast rather than each waiting out the timeout.
- The TUI opens with `Lenient`, so a refused or missing sign-in, or a
  context the server refuses (404 when archived), also opens read-only from
  the mirror rather than stopping the app. Only a newer format still fails.
  The badge says "offline" or "signed out" (writes refused) or "sync error"
  (writes still tried).
- Writes are optimistic about conflicts but **synchronous**: in the TUI,
  `Update` runs inside Bubble Tea's update loop and holds it for the round
  trip (up to the 5s timeout, twice with the resend, plus a read to catch
  the mirror up). Moving remote writes into a `tea.Cmd` is a known gap.
- `Run` gives each long poll a deadline (the 25s wait plus the timeout), so
  a connection that died without a reset can't stall it. After a refused
  sign-in or a mirror ahead of the server it waits a minute before asking
  again: neither fixes itself (the token is read at open), and each refused
  try counts against the server's limit on failed sign-ins, which clients
  behind one proxy share.
- While the mirror is ahead of the server, `Update` refuses to write: the
  board holds transactions the server lost, and writing on top of them
  could bring them back. Reopening the context starts the mirror again.
- `Status.Head` is passed to `setStatus` by a caller holding `mu`, because
  `setStatus` holds only `pmu`.
- A write whose answer was lost is resent once with the same key; the
  server answers with the original seq.

**Terminal output.** Titles, bodies, notes, agent names, link titles and
server messages can come from agents, web pages and other machines, so none
reaches the terminal with control characters in it (ESC starts an escape
sequence; some terminals act on C1 controls such as U+009B too).
- The TUI prints board text through `clean` (`termtext.Line`) or
  `textSegs`, which calls it. The status line cleans whatever it's given.
  The textarea filters what it holds by itself.
- The CLI wraps stderr, and the writer `print` hands to text output, in
  `termtext.Writer`. JSON goes through `termtext.JSONWriter`, which escapes
  DEL and C1 as `\u00XX` (`encoding/json` escapes only C0), so exports and
  `--json` stay exact.
- Only what's printed changes, never the stored data.

**IDs.**
- New item IDs are 16 random hex characters.
- Items from v1 have timestamp-prefixed IDs, and items created in the same
  millisecond (checkbox children) share their first 11 characters.
  - So never abbreviate IDs to a fixed length. Use `Board.ShortIDs()`, which
    gives the shortest unique prefix of at least 8 characters.
  - `Board.Resolve` accepts any unique prefix of 6+ characters.
- Claim IDs are `c-` plus 12 hex characters. `Board.FindClaim` searches the
  claim history, so ended claims resolve too, which is how exit 6 is
  distinguished from exit 4.

**Claims** (`todo/claims.go`).
- `Item.Claims` is a history. Only the last entry can be active (`Ended == nil`).
- Every path that ends work must end the claim with the right `ClaimEnd`:
  - completion (`setDone`), including a ticked checkbox line: `done`
  - `Unassign`: `unassigned`
  - demotion to journal: `demoted`
  - `--steal`: `stolen`
  - `Release`: `released`
  - rejection: `rejected`
- `Finish` treats a claim that ended as `done` as success (`AlreadyDone`).
  Any other ending, including rejection, is `ClaimEndedError`.
- Notes are records on the item, never in the body. The body drives checkbox sync.

**States.** `State` is `now | next | later | journal`. Completion and rejection
are separate outcomes, so an item keeps its state. `Item.Open()` means "in an
active view" (active state and neither done nor rejected). Journal items can't
be completed or rejected. Demoting to journal clears terminal outcomes. Moving
a done or rejected item to an active state reopens it.

**Hierarchy.** `Parent` is the tree. `Order` (float64) orders siblings: new
items get `MaxOrder()+1`, outdent uses a midpoint, and reorder swaps orders
among *view* siblings (`Board.viewSiblings`). A child whose parent isn't in
the same view shows at the top level with `Row.Context` (the parent title).
History applies the same rule per day group. Its transient filter cycles
All, Completed, Rejected and Journal; outcome sorting uses the completion or
rejection timestamp.

**Checkbox sync.** `Source` (the note whose body holds the line) is kept
separate from `Parent`, so re-parenting doesn't break the link. `Line` is
the checkbox ordinal at the last sync. Matching order: exact text, then near
match (normalised text or Levenshtein ≤ max(2, 20%)), then position. The body
owns the wording. The child owns its outcome, which the line mirrors as
`[ ]` open, `[x]` done or `[-]` rejected. A body edit that changes a line's
mark wins because it is the newest action, so ticking a rejected child's line
completes it. Removing a completed or rejected checkbox child detaches it so
its history survives. Every path that changes a sourced child's title or
outcome must call `updateSourceLine`. Deleting one calls `removeSourceLine`,
which also shifts later ordinals. If a sync removes or rewrites ≥
`BulkThreshold` children, the UI shows a warning with an undo hint.

**Outcomes.** Completion and rejection are separate fields that must never
both be set. Write them only through `Item.markDone`, `markRejected` and
`clearOutcome`, and read them through `Done()`, `Rejected()` or `Outcome()`.
[docs/design/item-outcome.md](docs/design/item-outcome.md) describes the
planned single-field model.

**Config files** are TOML, written atomically (temp file, fsync, rename).
Missing keys fall back to defaults and are normalised. If a file fails to parse,
the app runs on defaults, shows a warning, and **refuses to save over the
user's file** (`SettingsInvalid` / `KeysInvalid`).

**Key bindings** live in `config.Actions` (name, group, description,
defaults). Adding an action there is enough for `keys.toml`, the settings
pane and the help screen to pick it up. Groups are contexts: *Move* keys are
read only after `m`, and *Add/edit dialog* keys only inside the editor, so
they may overlap with list keys (`x` = done in lists, Next after `m`). Single
letter bindings must never fire while the editor has focus (the editor is
checked first in `handleKey`). Don't bind `ctrl+i`, because terminals send it
as Tab.

**Backups**: `backups/<2006-01-02T150405>/` copies of the data files, taken
while holding the data lock. Only the TUI makes backups; CLI commands don't. One is made at launch if none exists from the last
24h. After that a one-minute ticker checks for the configured hour (default
11:00). Polling survives laptop sleep better than a single long timer.
Anything older than `backup_keep_days` (10) is pruned.

## UI conventions

- The screen has a header (tabs) on row 0, a blank row 1, content from row 2
  (`contentTop`), then a status line and a hints line. `contentHeight()` = height − 4.
- `refresh()` recomputes all four tabs' rows after any change and keeps
  each cursor on the same item ID. Call it after every successful mutation (the
  `run(err)` helper does).
- Mouse hit-testing uses the same layout helpers as rendering
  (`headerTabs`/`tabAt`, `contextSpan`, `buildLines`). If you change row layout,
  change them together and run `TestMouse`.
- Truncate plain text **before** styling (`seg` / `truncateSegs` /
  `renderRow`). Truncating styled strings can cut an OSC 8 hyperlink in half.
- Filtering (`/`, the `filter` action) works in settings, help and the four
  list tabs. In the lists it is a per-tab search over titles (`Model.filters`,
  applied in `refreshTab` via `filterRows`): matches show flat, with the parent's
  title as context, and the cursor stays on its item. `Model.totals` holds the
  unfiltered counts for the tab headers and "n of m". `filterState` is the prompt, which takes
  over the status line. `matchRow` (built on `fuzzy.MatchFields`) matches a row's
  fields. Key bindings must match whole, ignoring case, so `ctrl+x` finds a binding
  but `ctrl` doesn't. Short labels match fuzzily and sentences by word, because a
  loose subsequence matches almost any sentence. Filtered panes keep a list of shown rows (`settingsState.shown`).
  The cursor, scrolling and mouse hit-testing index into that list, not `items`.
  `esc` clears an applied filter before it closes anything.
  Rebinding a filtered row re-highlights it but keeps it shown, so the cursor
  doesn't jump to another setting.
- Status messages: `info` (4s), `warn`/`fail` (10s). Use `fail` for errors. It
  shows refusals such as `ErrJournalDone` as warnings and real failures in red.
- Don't produce a status message *and* then overwrite it. Command
  constructors like `m.info()` change state as soon as they're called, so
  `someHelper(m.save(), m.info(...))` will always show the info. Use explicit
  `if cmd := …; cmd != nil { return cmd }`.
- Text selection: `v` releases the mouse (select mode). Rows have no left
  border, so selected text copies cleanly. `y` copies an item and its
  non-checkbox children as Markdown.

## Testing

- Table-driven tests with `assert`. Use `require` when later lines would panic.
- Domain: `todo` uses a fake `memLog`, a fixed clock and sequential IDs
  (`newTestService`). `TestReplayMatchesLiveState` checks that the log replays to
  exactly the live board, so keep it passing whenever you add an operation.
- UI: `internal/ui/ui_test.go` has a `harness` that sends real
  `tea.KeyPressMsg` / mouse / paste messages (`keyMsg("ctrl+x")`,
  `h.typeText`, `h.add`) and asserts on `ansi.Strip(View().Content)` and
  model state. Prefer driving behaviour through keys over calling methods
  directly.
- IDs made in the same transaction share a timestamp, and their random suffix
  makes their order unpredictable. Don't pick items by `All()[0]` in tests.
  Look them up by title.
- To eyeball a screen, write a throwaway test that prints
  `ansi.Strip(h.m.View().Content)`, or drive the real binary in tmux:
  `tmux new -d -s tt -x 110 -y 30 './bin/todotil --home ./tmp/home'`, then
  `tmux send-keys` / `tmux capture-pane -p`. Use `send-keys -l -- "- [ ] …"`
  for text that starts with a dash.
- Never point manual runs at `~/.config/todotil`. Use `--home` or
  `TODOTIL_HOME`.
- Multi-process behaviour:
  - `todo` tests use `memLog`. Its `pending` field holds events "from another
    process", and `race` injects a write between compute and commit.
  - `ui` tests use `newSharedHarness`, which puts an agent `Service` on the same
    on-disk log. Send `syncTickMsg{}` to make the TUI poll.
  - `cli` tests run `Run()` in goroutines. Each call opens its own `Log`, so
    they contend for the flock like separate processes
    (`TestConcurrentClaimNext`).
- Remote protocol: `internal/serve` runs the whole conformance kit against
  `server.New` over a `FileStore` in `httptest`, plus restart, torn-write and
  token-file tests. Use `todo`-free JSON in kit tests where a server must not
  interpret something (see `opaqueItems`).
- Remote client: `internal/remotelog` tests run real `todo.Service`s on
  separate mirrors (machines) and shared ones (processes) against the
  reference server in `httptest`, including a cross-machine
  `TestConcurrentClaimNext`. `internal/cli/remote_test.go` drives login,
  remote contexts, import and exit codes 8 and 9 through `Run`, with
  `TODOTIL_KEYCHAIN=off`. Tests that touch the keychain use
  `keyring.MockInit()`.
- End-to-end: start the TUI in tmux on a scratch home, run `bin/todotil --home
  … claim/done …` in the shell, then `capture-pane`. That's how the live-reload,
  unassign and already-done paths were verified.

## Style

- Match the surrounding code: small files per concern, doc comments on
  exported identifiers, and comments that explain *why*.
- Errors: wrap with context (`fmt.Errorf("%s: %w", path, err)`). Sentinel
  errors for refusals live in `todo/service.go`.
- Keep the domain free of UI concerns. `Result` / `SyncSummary` carry facts,
  and the UI turns them into words.

## Releasing

Every push to `main` runs `.github/workflows/release.yml`. A pull request's
title becomes its merge commit's subject, and `.github/scripts/next-version.sh`
reads those subjects on main's first-parent line since the last tag: `feat`
bumps the minor version, `fix` and `perf` bump the patch, and `type!:` or a
`BREAKING CHANGE:` line is major (minor while the version is 0.x). Anything
else releases nothing. So a pull request title must be a conventional-commit
subject, and its type is a release decision. To release without one, run the
workflow by hand from the Actions tab and pick the bump.

`todotil --version` and the help screen show `main.version` (in its top
line when it fits, and always in its About section).
GoReleaser sets it to the tag, and `task build` and `task install` set it to
`git describe` (`build` keeps its up-to-date check per version, so a new
tag rebuilds). A plain `go build` or `go install` leaves it as `dev`, and
`appVersion` then shows the module version Go recorded in the build info
instead: a tag for `go install …@vX`, or a pseudo-version naming the commit.

GoReleaser (`.goreleaser.yaml`) uploads the archives to the GitHub release
itself. Do not add an `actions/upload-artifact` step: release assets are free,
and Actions artifact storage counts against the account's quota.

Every archive carries `LICENSE` and `THIRD_PARTY_NOTICES.txt`, because the
MIT and BSD licences of what is compiled in, Go's standard library included,
ask for their notices to travel with the binary. GoReleaser's before hook runs
`.github/scripts/third-party-notices.sh`, which reads the import graph at
release time, so the file is never committed and never stale. The hook names
the operating systems to read it for; keep them in step with `goos`.

## Ideas not yet built

- Crash-safe transactions. A crash in the middle of a multi-event append still
  leaves its complete lines for readers to replay. Fixing that would need a
  transaction marker in the log, and so a format bump.
- Redo, and an undo stack that persists across restarts (the event log already
  has `tx` ids to support it).
- Claim leases/heartbeats, if abandoned claims become a nuisance. Today they
  never expire, and the TUI shows their age.
- A `todotil watch` or `--wait` for agents that want to block until work appears.
- Filtering `list` by assignee or creator.
- Nested checkbox lines becoming nested children. Today every checkbox child
  hangs directly off its note.
- Optional hidden anchors in note bodies (`<!-- id -->`), if position and
  fuzzy matching turn out to be too weak in practice.
- Searching note bodies as well as titles (needs a way to show a body-only
  match; see `filterRows`).
