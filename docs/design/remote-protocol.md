# Remote protocol, version 1

Status: **agreed** on 2026-12-20, not implemented.

This protocol lets todotil keep a context's event log on a server, so the TUI
and agents on several machines (and a web client, if the server has one)
share one board. It is the HTTP form of the `todo.Log` interface. Any server
that implements it, in any language, works with todotil. The conformance
kit (`remote/remotetest`) is the test of that.

[s3-sync.md](s3-sync.md) describes the same idea on a bare S3 bucket. This
protocol adds what a bucket can't provide: per-item preconditions, sign-in
for devices, and a server that can host a web client.

## Goals

1. **Keep `todo.Log`'s guarantees.** Every client replays the same sequence of
   transactions for a context, and a commit is refused if an item it touches
   has changed since the client last saw it. That refusal is what stops two
   agents claiming the same item.
2. **Make retries safe.** A client may resend any write after a timeout
   without applying it twice.
3. **Leave room for offline writes.** A transaction prepared offline can be
   sent later and is accepted unless the items it touches have changed.
   No protocol change is needed when clients start doing this (see
   "Offline writes").
4. **Keep servers simple.** A server needs to understand only the event
   *envelope* (`op`, the item's ID, a link's URL). It stores item contents as
   opaque JSON, so a format bump on the client needs no server change for
   storage.
5. **Use plain HTTPS and JSON**, with standard OAuth device sign-in
   ([RFC 8628](https://www.rfc-editor.org/rfc/rfc8628)), and no client
   library beyond an HTTP client.

## Terms

| Term | Meaning |
|---|---|
| **Context** | One independent board, such as "work" or "personal". Each context has its own transaction log. |
| **Transaction (tx)** | The events of one `Service` commit, applied together or not at all. |
| **seq** | A transaction's position in its context's log: 1, 2, 3 and so on, assigned by the server, with no gaps. |
| **head** | The seq of a context's newest transaction, or 0 if it has none. |
| **Item version** | The seq of the transaction that last put or deleted an item. 0 means the item has never existed. |
| **key** | A client-chosen ID for a write (a UUID). It makes resending safe. |
| **Format** | todotil's data format version (`store.FormatVersion`, 3 today). It governs the item JSON inside events. |

## Transport

- HTTPS. Plain HTTP only for `localhost`, `127.0.0.1` and `::1`.
- Request and response bodies are UTF-8 JSON (`Content-Type: application/json`),
  except where stated.
- Every request after sign-in sends `Authorization: Bearer <token>`.
- Every request sends these headers:

  | Header | Example | Purpose |
  |---|---|---|
  | `Todotil-Protocol` | `1` | Protocol version. |
  | `Todotil-Format` | `3` | The highest data format the client understands. |
  | `User-Agent` | `todotil/0.12.0 (darwin; arm64)` | Diagnostics only. |

- All paths below are relative to the `api` base URL from discovery.

### Errors

An error is a non-2xx status with this body:

```json
{"error": {"code": "conflict", "message": "item 3f9a… changed since version 41"}}
```

Clients act on `code`, never on `message`.

| Status | `code` | Client behaviour |
|---|---|---|
| 400 | `bad_request`, `missing_base`, `too_large` | Bug or misuse. Report it; don't retry. |
| 401 | `unauthenticated` | Token missing, expired or revoked. Ask the user to sign in again (CLI exit 8). |
| 403 | `forbidden` | Signed in, but no access to this context, or a read-only token. |
| 404 | `not_found` | No such context. |
| 409 | `conflict` | A touched item changed. Replay the returned transactions and recompute (`errRetry`). |
| 410 | `compacted` | History before `after` was removed. Load the snapshot, then continue. |
| 413 | `too_large` | Body over the limit in discovery. |
| 422 | `key_reused` | The same `key` was sent with a different body. A client bug. |
| 426 | `client_too_old` | The context holds data in a newer format than the client knows. Refuse to read or write, and tell the user to upgrade. |
| 409 | `server_too_old` | The client sent a format newer than the server accepts. Upgrade the server first. |
| 429 | `rate_limited` | Wait for `Retry-After`. |
| 503 | `unavailable` | Wait for `Retry-After` (default 5s), keeping the token. |

A network failure, a timeout or a 5xx without a body is treated as "offline"
(CLI exit 9). The client then retries with the same `key`.

## Discovery

`GET /.well-known/todotil` on the host the user typed, without
authentication:

```json
{
  "protocol": [1],
  "api": "https://todo-api.example.com/v1/",
  "sign_in": {
    "device_authorization": "https://todo-api.example.com/v1/device",
    "token": "https://todo-api.example.com/v1/device/token"
  },
  "formats": {"min": 3, "max": 3},
  "limits": {"tx_bytes": 1048576, "tx_events": 1000, "import_bytes": 33554432, "wait_seconds": 30},
  "features": ["sse"],
  "server": "todotil-serve/0.12.0"
}
```

- `api` may be on another host than the one typed. That lets a web client
  live on one hostname while the API, which takes bearer tokens, lives on
  another.
- `formats.max` is the newest data format the server will accept.
- `features` lists optional parts of this protocol the server implements.

## Sign-in

### Device flow (RFC 8628)

1. `POST /device` with `{"client_name": "todotil on mac-mini"}`.

   ```json
   {
     "device_code": "…",
     "user_code": "WDJB-MJHT",
     "verification_uri": "https://todo.example.com/link",
     "verification_uri_complete": "https://todo.example.com/link?code=WDJB-MJHT",
     "expires_in": 600,
     "interval": 5
   }
   ```

   The client shows `user_code`, `verification_uri` and a QR code of
   `verification_uri_complete`.
2. The user opens the link while signed in to the server's web pages, checks
   the device name, chooses read or read-write, and approves.
3. The client polls `POST /device/token` with
   `{"device_code": "…"}` every `interval` seconds. Until approval the answer
   is `400 {"error": "authorization_pending"}`, or `slow_down` (add 5s to the
   interval), `access_denied` or `expired_token`, as in RFC 8628 §3.5. On approval:

   ```json
   {
     "access_token": "tdl_…",
     "token_type": "Bearer",
     "expires_at": "2027-12-20T10:00:00Z",
     "device": {"id": "d_7Q2…", "name": "todotil on mac-mini"},
     "scopes": ["read", "write"]
   }
   ```

   Servers should default to a one-year lifetime, and may let the user pick
   another or none.

- Tokens are opaque to clients. They start `tdl_` so secret scanners can spot
  them. Servers store only a hash.
- Servers may also let a signed-in user mint a token on a web page, for
  CI or headless agents. Such tokens work exactly like device tokens.

### Other calls

| Call | Result |
|---|---|
| `GET /whoami` | `{"user": {"id", "name", "email"}, "device": {"id", "name"}, "scopes", "expires_at"}` |
| `POST /sign-out` | Revokes the token that made the request. 204. |

## Contexts

A context object:

```json
{"id": "work", "name": "Work", "format": 3, "head": 1287, "role": "owner", "created": "2026-12-20T10:00:00Z"}
```

- `id` is chosen by the server: 1–64 characters from `[a-z0-9-]`, stable for
  the context's life. `name` is for display and can change.
- `format` is the highest data format ever written to the context.
- `role` is `owner`, `editor` or `viewer`. A viewer, or a token without the
  `write` scope, gets 403 on writes.
- **Roles are the only access control.** A token acts as its user and reaches
  every context that user has a role on. Tokens can't be narrowed to some
  contexts, and there is no separate scope for agent claims: an agent on a
  machine uses the same CLI, and so the same token, as the person there.

| Call | Result |
|---|---|
| `GET /contexts` | `{"contexts": [ … ]}`, the contexts this token can reach. |
| `POST /contexts` `{"name": "Work", "id": "work"}` | 201 with the context. `id` is a suggestion the server may change. |
| `PATCH /contexts/{id}` `{"name": "Work stuff"}` | 200 with the context. |
| `DELETE /contexts/{id}` | Archives it (owner only). 204. Servers decide whether and when to purge. |

## Transactions

### Shape

A stored transaction:

```json
{
  "seq": 1288,
  "key": "5f0c2b4e-8f3a-4f7e-9a51-0d6b2c1e7a90",
  "at": "2026-12-20T10:04:31.512Z",
  "device": "d_7Q2…",
  "events": [
    {"t": "2026-12-20T10:04:31.2Z", "tx": 1288, "op": "put", "by": "claude-1", "item": {"id": "3f9a…", "title": "…", "state": "now"}},
    {"t": "2026-12-20T10:04:31.2Z", "tx": 1288, "op": "link", "url": "https://…", "title": "…"}
  ]
}
```

- `events` uses todotil's existing event JSON (`put`, `del`, `link`), in the
  client's order. `meta` events are not sent: the format travels in the
  header and in the context object.
- The server sets every event's `tx` to the transaction's `seq`, so a board
  replayed from the server numbers transactions as the server does.
- `at` is the server's clock. `t` stays the client's clock. Clients use `t`
  for display, as today. Skewed clocks can't affect the order, which only
  `seq` decides.
- `device` is the server's record of which device wrote the transaction.
  The client can't forge it, unlike `by`.

What a server must read from each event:

| `op` | Fields the server reads | Effect on item versions |
|---|---|---|
| `put` | `item.id` | `version[item.id] = seq` |
| `del` | `id` | `version[id] = seq` (the item is gone, but its version is kept) |
| `link` | `url` | none |

IDs are 1–64 characters from `[A-Za-z0-9_-]`. Everything else inside `item`
is opaque to the server.

### Reading

`GET /contexts/{id}/tx?after=N&limit=500&wait=25`

```json
{"head": 1290, "txs": [{"seq": 1288, …}, {"seq": 1289, …}], "more": true}
```

- Returns transactions with `seq > N` in order, at most `limit`
  (server maximum at least 500). `more` says whether there are further
  transactions after the last one returned.
- `wait` (seconds, up to `limits.wait_seconds`) makes this a **long poll**.
  With nothing after `N`, the server holds the request until a transaction
  arrives or the time is up. It then answers `{"head": N, "txs": [], "more": false}`.
- If `N` is beyond the head, the server answers at once with its `head`.
  A client then knows it holds history the server doesn't (a server
  restored from a backup), drops its copy and reads again from the start.
- 410 `compacted` with `{"snapshot_seq": S}` if the server no longer holds
  history after `N`. Servers should keep full history; this exists so they
  can decide not to.

### Snapshot

`GET /contexts/{id}/snapshot`

```json
{
  "seq": 1290,
  "format": 3,
  "items": [{"version": 1201, "item": {"id": "3f9a…", …}}],
  "links": [{"url": "https://…", "title": "…"}]
}
```

The newest `put` of every item whose newest event isn't a `del`, plus the
newest title for every link, as of `seq`. A server can build it from the
envelope fields alone. New clients load a snapshot first and then read
transactions `after` its `seq`, instead of replaying the whole history.

Replaying a snapshot loses who last changed each item (`Board.LastActor`).
Each entry therefore also carries `"by"` from the event that produced it.

**NDJSON form.** With `Accept: application/x-ndjson`, the snapshot comes as
one JSON object per line, so a large context can be streamed and loaded
without holding the whole document:

```text
{"seq": 1290, "format": 3}
{"version": 1201, "by": "claude-1", "item": {"id": "3f9a…", …}}
{"version": 1288, "item": {"id": "a1b2…", …}}
{"link": {"url": "https://…", "title": "…"}}
```

The header line comes first. Item and link lines follow in any order.
Every server must offer both forms. Clients prefer NDJSON.

### Writing

`POST /contexts/{id}/tx`

```json
{
  "key": "5f0c2b4e-8f3a-4f7e-9a51-0d6b2c1e7a90",
  "after": 1287,
  "base": {"3f9a0c1d2e3b4a59": 1201, "a1b2c3d4e5f60718": 0},
  "events": [ … ]
}
```

- **`base`** names every item the events put or delete, with the version the
  client computed against (0 for an item it is creating). The server refuses
  a write whose `base` omits a touched item (400 `missing_base`). Link events
  need no entry.
- **The precondition:** the write succeeds only if every item in `base` is
  still at that version. One transaction is checked and appended
  atomically.
- **`after`** is the head the client has seen. It doesn't affect whether the
  write succeeds. It tells the server which transactions to send back with a
  conflict.

Answers:

| Case | Answer |
|---|---|
| Preconditions hold | `201 {"seq": 1291, "at": "…"}` |
| `key` already used in this context, same body | `200 {"seq": <original>, "at": "<original>", "duplicate": true}`. This is checked **before** the preconditions, so a resend after a lost response always succeeds. |
| `key` already used, different body | 422 `key_reused` |
| An item in `base` has moved on | `409 {"error": {"code": "conflict", …}, "conflicts": ["3f9a…"], "head": 1293, "txs": [ … ], "more": false}`, where `txs` holds the transactions after `after` (same limit and `more` rules as reads). |
| Client format > `formats.max` | 409 `server_too_old` |
| Client format < context's `format` | 426 `client_too_old` |

Writing events in format F raises the context's `format` to F, atomically
with the append. From then on, clients that know only older formats get 426.
That keeps today's rule that older binaries refuse newer data.

Servers keep `key`s for at least 30 days (the longest a client should hold
an unsent write before asking the user).

**Why per-item preconditions and not "head must equal N".** They match what
`todo.Service` checks today. Under the file lock, `Log.Update` replays other
writers' events, and the commit fails only if an item it touches is no
longer the same pointer. A head check would refuse a write whenever anyone
wrote anything, which is harmless online (one extra round trip) but would
make offline writes impossible.

### Import and export

- `POST /contexts/{id}/import`, with `Content-Type: application/x-ndjson`
  and one event per line. Only an **empty** context (head 0) accepts it,
  otherwise 409 `conflict`. The whole body becomes transaction 1. The limit
  is `limits.import_bytes`. Pass the write's key in `Idempotency-Key`.
  `meta` lines aren't stored, but their `v` counts: the context's `format`
  becomes the higher of the newest `v` and the client's `Todotil-Format`.
  An error names the body's line, counting from 1.
  Migration uses this: one `put` per item, plus link titles.
- `GET /contexts/{id}/export` returns `application/x-ndjson`, one
  transaction per line, the whole history in order. It's for backups and for
  moving to another server.

### Live updates (optional, `features: ["sse"]`)

`GET /contexts/{id}/stream` returns `text/event-stream`. Each transaction
arrives as an event with `id: <seq>` and the transaction as its `data`.
Reconnecting with `Last-Event-ID` resumes after that seq. A server may close
the stream at any time, and clients fall back to long polls. Long polling is
the baseline every server must offer. SSE suits browsers and saves a
reconnection every 25 seconds.

## How todotil uses it

`remote.Log` implements `todo.Log`. It keeps a local mirror of confirmed
transactions (today's JSONL encoding plus a cursor), shared under `flock` by
every todotil process on the machine. It also keeps `version[id]`, updated
from each transaction it hands to the board.

```text
background:  loop { GET tx?after=mirror.head&wait=25 → append to mirror, add to buffer }

Poll():      return and clear buffer                      // never blocks on the network

Update(fn):  foreign := take buffer
             loop {
               events, err := fn(foreign)                 // replays foreign; errRetry if a touched item changed
               if err or no events: return err
               base := version[id] for every item events touch (0 if unknown)
               POST tx {key, after: head, base, events}    // same key on every resend
               201 → append to mirror, update versions, return
               409 → foreign = response.txs; continue      // fn decides: same events, or errRetry
               offline → return ErrOffline                 // TUI: read-only; CLI: exit 9
             }
```

On a 409, `fn` replays the returned transactions. If its own items are
untouched it produces the same events, which can then succeed. If not, it
returns `errRetry` and `Service.run` recomputes, exactly as with the file
log today.

## Offline writes (later; the protocol is ready)

Version 1 of the client goes read-only when the server can't be reached.
Later, it can queue writes without any change to the server:

1. **Outbox.** Each change made offline is saved locally with its `key`, its
   events and its `base`, and is applied to an overlay on the board so the
   user sees it.
2. **Chains.** A later queued change may touch an item that an earlier queued
   change produced. Its `base` refers to that earlier change (by key) until
   the earlier change is confirmed. The client then substitutes the real seq
   and sends the next one. Changes are sent strictly in order.
3. **Conflicts.** A 409 drops that change from the overlay, along with any
   later queued change that depends on it. The client shows something like
   "Your edit to *Book dentist* (offline, 10:02) conflicted with a change from
   *laptop* at 10:15", with **Reapply** (recompute on the current board, as
   `errRetry` does) and **Discard**.
4. **What stays online-only:** agent claims (`claim`, `claim next`), whose
   guarantee is only meaningful on the current state. The CLI refuses them
   offline (exit 9).
5. **Resends are safe.** A change whose response was lost succeeds again as
   a duplicate.

Nothing in this section needs a server change. That's why per-item
preconditions and keys are in version 1.

## Reference server

`todotil serve [--listen ADDR] [--dir DIR] [--tokens FILE]` implements this
protocol for one user:

- one directory per context, holding `context.json` and `tx.jsonl` (one
  transaction per line, fsynced before the answer), plus an in-memory index
  of item versions and keys, rebuilt at start. A torn last line, from a
  crash mid-write, was never acknowledged and is cut off at start. One
  server per data directory, enforced by a lock;
- tokens listed in a file as SHA-256 hashes, with a name each
  (`todotil serve token new laptop` prints a token once, alone on stdout).
  The server re-reads the file when it changes, so adding or removing a
  token needs no restart;
- no device flow (it has no web pages): devices sign in with
  `todotil login URL --token-stdin`;
- no snapshot cache: snapshots are computed on request.

It is the conformance kit's target in CI and a self-hosting option. A server
with web pages adds the device flow.

The HTTP handler is the Go package `remote/server`, over a small `Store`
interface (contexts, a paged read, and an append that decides under the
store's lock) and an `Auth` interface. Another Go server can reuse it with
its own storage and sign-in, and so run the same validation, preconditions
and format rules.

## Conformance (`remote/remotetest`)

`remotetest.Run(t, remotetest.Target{URL, Token, ReadOnlyToken, SignOutToken})`
checks a server against this document:

- Discovery and the headers it requires.
- Append and read order: no gaps, and `seq` matches each event's `tx`.
- Conflicts: a stale `base` gets 409, with exactly the missed transactions.
- A missing `base` entry gets 400.
- Resend safety: the same key and body give 200 `duplicate` with the
  original seq, even when the base is now stale. The same key with a
  different body gives 422.
- Long poll: wakes within one second of a write from another client, and
  returns empty at `wait`.
- Snapshots, in both JSON and NDJSON, equal the replayed log, `LastActor` included.
- Opaque items: unknown fields in an event or its item come back unchanged
  in reads and snapshots.
- Format rules: 426 below the context's format, `server_too_old` above
  `formats.max`, and the context's format rising with the first newer write.
- Import only into an empty context. Export round-trips.
- **Concurrency:** twenty clients race for five items, each writing only on
  the version it saw, and every item is won exactly once. The client's own
  tests repeat this through real `todo.Service`s running `claim next` (the
  remote twin of `TestConcurrentClaimNext`).
- Auth: no token, a revoked token, and a read-only token writing.

## Security

- Tokens only over TLS. Servers compare token hashes in constant time and
  rate-limit failed attempts and device-code polling. `remote/server` allows
  each client 20 failed attempts, then one every 3 seconds, and answers 429
  before checking the token.
- Clients strip C0 and C1 control characters (other than newline and tab) and
  escape sequences from every string before drawing it in a terminal. Remote
  data can come from other devices and web clients.
- Servers validate the envelope (ops, ID syntax, sizes) and treat everything
  else as data. A server that renders items as HTML must escape them, or use
  a Markdown renderer with raw HTML turned off.
- Tokens live in the OS keychain where there is one, otherwise in a 0600
  file. Never in `config.toml`.

## Future enhancements

- **Per-item history.** `GET /contexts/{id}/tx?ids=a,b` would return only
  the transactions that touch the given items, for a web client's item page.
  When a server offers it, discovery will list it in `features`.
- **Offline writes** in the client, as described above.
