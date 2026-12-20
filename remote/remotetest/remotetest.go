// Package remotetest checks a server against todotil's remote protocol
// (docs/design/remote-protocol.md). Run it from a test against a running
// server:
//
//	func TestConformance(t *testing.T) {
//		remotetest.Run(t, remotetest.Target{URL: srv.URL, Token: tok})
//	}
//
// Every subtest makes its own contexts, so the server may hold other data.
package remotetest

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/relloyd/todotil/remote"
	"github.com/relloyd/todotil/todo"
)

// Target is the server under test.
type Target struct {
	// URL is what a user would type: a base URL such as http://127.0.0.1:8484.
	URL string
	// Token can read and write.
	Token string
	// ReadOnlyToken, if set, has only the read scope.
	ReadOnlyToken string
	// SignOutToken, if set, is revoked by the sign-out test.
	SignOutToken string
	// HTTP makes the requests (default http.DefaultClient).
	HTTP *http.Client
}

type suite struct {
	t    *testing.T
	tg   Target
	disc remote.Discovery
}

// Run checks every part of the protocol.
func Run(t *testing.T, tg Target) {
	t.Helper()
	ctx := context.Background()
	d, _, err := remote.Discover(ctx, tg.HTTP, tg.URL)
	require.NoError(t, err, "discovery")
	s := &suite{t: t, tg: tg, disc: d}
	t.Run("Discovery", s.discovery)
	t.Run("Auth", s.auth)
	t.Run("Contexts", s.contexts)
	t.Run("AppendAndRead", s.appendAndRead)
	t.Run("Conflict", s.conflict)
	t.Run("MissingBase", s.missingBase)
	t.Run("Resend", s.resend)
	t.Run("LongPoll", s.longPoll)
	t.Run("Snapshot", s.snapshot)
	t.Run("OpaqueItems", s.opaqueItems)
	t.Run("Formats", s.formats)
	t.Run("ImportExport", s.importExport)
	t.Run("ImportFormat", s.importFormat)
	t.Run("NoItemWonTwice", s.noItemWonTwice)
	t.Run("ReadOnly", s.readOnly)
	t.Run("SignOut", s.signOut)
}

func (s *suite) client(token string) *remote.Client {
	return &remote.Client{API: s.disc.API, Token: token, HTTP: s.tg.HTTP, UserAgent: "todotil-remotetest"}
}

func newKey() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// fresh creates a context for one subtest.
func (s *suite) fresh(t *testing.T, c *remote.Client) remote.Context {
	t.Helper()
	cx, err := c.CreateContext(context.Background(), "conformance "+newKey()[:8], "")
	require.NoError(t, err)
	return cx
}

var created = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

func item(id, title string) *todo.Item {
	return &todo.Item{ID: id, Title: title, State: todo.Now, Created: created}
}

// evs encodes events for the wire.
func evs(tes ...todo.Event) []remote.Event {
	out, err := remote.NewEvents(tes)
	if err != nil {
		panic(err) // todo.Event always encodes
	}
	return out
}

func put(id, title, by string) todo.Event {
	return todo.Event{Time: created, Op: todo.OpPut, By: by, Item: item(id, title)}
}

func code(t *testing.T, err error, want string) {
	t.Helper()
	var e *remote.Error
	require.True(t, errors.As(err, &e), "want a protocol error %q, got %v", want, err)
	assert.Equal(t, want, e.Code)
}

func (s *suite) discovery(t *testing.T) {
	d := s.disc
	assert.Contains(t, d.Protocol, remote.Protocol)
	assert.GreaterOrEqual(t, d.Formats.Max, d.Formats.Min)
	assert.GreaterOrEqual(t, d.Formats.Max, 3)
	assert.Positive(t, d.Limits.TxBytes)
	assert.Positive(t, d.Limits.TxEvents)
	assert.Positive(t, d.Limits.ImportBytes)
	assert.Positive(t, d.Limits.WaitSeconds)
	assert.NotNil(t, d.Features)
}

func (s *suite) auth(t *testing.T) {
	ctx := context.Background()
	_, err := s.client("").Contexts(ctx)
	code(t, err, remote.CodeUnauthenticated)
	_, err = s.client(remote.TokenPrefix + "not-a-token").Contexts(ctx)
	code(t, err, remote.CodeUnauthenticated)
	w, err := s.client(s.tg.Token).WhoAmI(ctx)
	require.NoError(t, err)
	assert.NotEmpty(t, w.User.ID)
	assert.Contains(t, w.Scopes, remote.ScopeWrite)
}

func (s *suite) contexts(t *testing.T) {
	ctx := context.Background()
	c := s.client(s.tg.Token)
	cx, err := c.CreateContext(ctx, "Work stuff", "Work Stuff!")
	require.NoError(t, err)
	assert.Regexp(t, `^[a-z0-9-]{1,64}$`, cx.ID)
	assert.Equal(t, "Work stuff", cx.Name)
	assert.Zero(t, cx.Head)
	assert.True(t, cx.CanWrite())

	other, err := c.CreateContext(ctx, "Work stuff", "Work Stuff!")
	require.NoError(t, err)
	assert.NotEqual(t, cx.ID, other.ID, "IDs stay unique")

	list, err := c.Contexts(ctx)
	require.NoError(t, err)
	assert.True(t, hasContext(list, cx.ID))

	renamed, err := c.RenameContext(ctx, cx.ID, "Job")
	require.NoError(t, err)
	assert.Equal(t, "Job", renamed.Name)
	assert.Equal(t, cx.ID, renamed.ID)

	require.NoError(t, c.ArchiveContext(ctx, other.ID))
	list, err = c.Contexts(ctx)
	require.NoError(t, err)
	assert.False(t, hasContext(list, other.ID))
	_, err = c.Context(ctx, other.ID)
	code(t, err, remote.CodeNotFound)
	_, err = c.Read(ctx, "no-such-context-"+newKey()[:6], 0, 0, 0)
	code(t, err, remote.CodeNotFound)
}

func hasContext(list []remote.Context, id string) bool {
	for _, c := range list {
		if c.ID == id {
			return true
		}
	}
	return false
}

func (s *suite) appendAndRead(t *testing.T) {
	ctx := context.Background()
	c := s.client(s.tg.Token)
	cx := s.fresh(t, c)
	for i, id := range []string{"aaaa0001", "aaaa0002", "aaaa0003"} {
		a, err := c.Append(ctx, cx.ID, remote.Append{Key: newKey(), After: uint64(i), Base: map[string]uint64{id: 0},
			Events: evs(put(id, "item "+id, ""))})
		require.NoError(t, err)
		assert.Equal(t, uint64(i+1), a.Seq)
		assert.False(t, a.At.IsZero())
	}
	p, err := c.Read(ctx, cx.ID, 0, 0, 0)
	require.NoError(t, err)
	assert.Equal(t, uint64(3), p.Head)
	require.Len(t, p.Txs, 3)
	for i, tx := range p.Txs {
		assert.Equal(t, uint64(i+1), tx.Seq, "no gaps, in order")
		for _, e := range tx.Events {
			te, err := e.Decode()
			require.NoError(t, err)
			assert.Equal(t, tx.Seq, te.Tx, "every event's tx is its seq")
		}
	}
	p, err = c.Read(ctx, cx.ID, 2, 0, 0)
	require.NoError(t, err)
	require.Len(t, p.Txs, 1)
	assert.Equal(t, uint64(3), p.Txs[0].Seq)

	p, err = c.Read(ctx, cx.ID, 0, 2, 0)
	require.NoError(t, err)
	assert.Len(t, p.Txs, 2)
	assert.True(t, p.More)

	got, err := c.Context(ctx, cx.ID)
	require.NoError(t, err)
	assert.Equal(t, uint64(3), got.Head)

	// A link needs no base; a del does.
	_, err = c.Append(ctx, cx.ID, remote.Append{Key: newKey(), After: 3, Base: map[string]uint64{"aaaa0001": 1},
		Events: evs(todo.Event{Op: todo.OpDel, ID: "aaaa0001"}, todo.Event{Op: todo.OpLink, URL: "https://example.com/", Title: "Example"})})
	require.NoError(t, err)

	_, err = c.Append(ctx, cx.ID, remote.Append{Key: newKey(), Events: evs(todo.Event{Op: "zap"})})
	code(t, err, remote.CodeBadRequest)
	_, err = c.Append(ctx, cx.ID, remote.Append{Key: "", Base: map[string]uint64{"x": 0}, Events: evs(put("x", "x", ""))})
	code(t, err, remote.CodeBadRequest)
}

func (s *suite) conflict(t *testing.T) {
	ctx := context.Background()
	c := s.client(s.tg.Token)
	cx := s.fresh(t, c)
	_, err := c.Append(ctx, cx.ID, remote.Append{Key: newKey(), Base: map[string]uint64{"bbbb0001": 0}, Events: evs(put("bbbb0001", "v1", ""))})
	require.NoError(t, err)
	_, err = c.Append(ctx, cx.ID, remote.Append{Key: newKey(), After: 1, Base: map[string]uint64{"bbbb0001": 1}, Events: evs(put("bbbb0001", "v2", "a"))})
	require.NoError(t, err)
	// An unrelated item moving on doesn't conflict.
	_, err = c.Append(ctx, cx.ID, remote.Append{Key: newKey(), After: 1, Base: map[string]uint64{"bbbb0002": 0}, Events: evs(put("bbbb0002", "other", ""))})
	require.NoError(t, err)

	// A stale base for the first item does.
	_, err = c.Append(ctx, cx.ID, remote.Append{Key: newKey(), After: 1, Base: map[string]uint64{"bbbb0001": 1}, Events: evs(put("bbbb0001", "v3", "b"))})
	var ce *remote.ConflictError
	require.True(t, errors.As(err, &ce), "want a conflict, got %v", err)
	assert.Equal(t, remote.CodeConflict, ce.Err.Code)
	assert.Equal(t, []string{"bbbb0001"}, ce.Conflicts)
	assert.Equal(t, uint64(3), ce.Page.Head)
	require.Len(t, ce.Page.Txs, 2, "the transactions after `after`")
	assert.Equal(t, uint64(2), ce.Page.Txs[0].Seq)

	// An item created by someone else meanwhile conflicts with a create.
	_, err = c.Append(ctx, cx.ID, remote.Append{Key: newKey(), After: 0, Base: map[string]uint64{"bbbb0002": 0}, Events: evs(put("bbbb0002", "mine", ""))})
	require.True(t, errors.As(err, &ce))

	p, err := c.Read(ctx, cx.ID, 0, 0, 0)
	require.NoError(t, err)
	assert.Equal(t, uint64(3), p.Head, "nothing was written")
}

func (s *suite) missingBase(t *testing.T) {
	ctx := context.Background()
	c := s.client(s.tg.Token)
	cx := s.fresh(t, c)
	_, err := c.Append(ctx, cx.ID, remote.Append{Key: newKey(), Base: map[string]uint64{}, Events: evs(put("cccc0001", "x", ""))})
	code(t, err, remote.CodeMissingBase)
	_, err = c.Append(ctx, cx.ID, remote.Append{Key: newKey(), Base: map[string]uint64{"cccc0001": 0},
		Events: evs(put("cccc0001", "x", ""), todo.Event{Op: todo.OpDel, ID: "cccc0002"})})
	code(t, err, remote.CodeMissingBase)
}

func (s *suite) resend(t *testing.T) {
	ctx := context.Background()
	c := s.client(s.tg.Token)
	cx := s.fresh(t, c)
	a := remote.Append{Key: newKey(), Base: map[string]uint64{"dddd0001": 0}, Events: evs(put("dddd0001", "once", ""))}
	first, err := c.Append(ctx, cx.ID, a)
	require.NoError(t, err)
	assert.False(t, first.Duplicate)

	// The resend's base is stale now, but it is the same write: it succeeds.
	again, err := c.Append(ctx, cx.ID, a)
	require.NoError(t, err)
	assert.True(t, again.Duplicate)
	assert.Equal(t, first.Seq, again.Seq)
	assert.True(t, first.At.Equal(again.At))

	p, err := c.Read(ctx, cx.ID, 0, 0, 0)
	require.NoError(t, err)
	assert.Len(t, p.Txs, 1, "applied once")

	other := a
	other.Events = evs(put("dddd0001", "different", ""))
	_, err = c.Append(ctx, cx.ID, other)
	code(t, err, remote.CodeKeyReused)
}

func (s *suite) longPoll(t *testing.T) {
	ctx := context.Background()
	c := s.client(s.tg.Token)
	cx := s.fresh(t, c)

	start := time.Now()
	p, err := c.Read(ctx, cx.ID, 0, 0, time.Second)
	require.NoError(t, err)
	assert.Empty(t, p.Txs)
	assert.GreaterOrEqual(t, time.Since(start), 900*time.Millisecond, "waits until wait is up")

	// A client ahead of the server (after a restore from backup) is told
	// at once, not when the wait is up.
	start = time.Now()
	p, err = c.Read(ctx, cx.ID, 5, 0, 10*time.Second)
	require.NoError(t, err)
	assert.Empty(t, p.Txs)
	assert.Equal(t, uint64(0), p.Head)
	assert.Less(t, time.Since(start), 3*time.Second, "answers at once when after is beyond the head")

	type result struct {
		p   remote.TxPage
		err error
		at  time.Time
	}
	done := make(chan result, 1)
	go func() {
		p, err := c.Read(ctx, cx.ID, 0, 0, 10*time.Second)
		done <- result{p, err, time.Now()}
	}()
	time.Sleep(300 * time.Millisecond)
	wrote := time.Now()
	_, err = c.Append(ctx, cx.ID, remote.Append{Key: newKey(), Base: map[string]uint64{"eeee0001": 0}, Events: evs(put("eeee0001", "wake", ""))})
	require.NoError(t, err)
	select {
	case r := <-done:
		require.NoError(t, r.err)
		require.Len(t, r.p.Txs, 1)
		assert.Less(t, r.at.Sub(wrote), time.Second, "wakes within a second of the write")
	case <-time.After(8 * time.Second):
		t.Fatal("the long poll didn't wake")
	}
}

func (s *suite) snapshot(t *testing.T) {
	ctx := context.Background()
	c := s.client(s.tg.Token)
	cx := s.fresh(t, c)
	writes := []remote.Append{
		{Base: map[string]uint64{"ffff0001": 0, "ffff0002": 0, "ffff0003": 0},
			Events: evs(put("ffff0001", "one", ""), put("ffff0002", "two", ""), put("ffff0003", "three", ""))},
		{After: 1, Base: map[string]uint64{"ffff0002": 1}, Events: evs(put("ffff0002", "two, edited", "claude-1"))},
		{After: 2, Base: map[string]uint64{"ffff0003": 1}, Events: evs(todo.Event{Op: todo.OpDel, ID: "ffff0003", By: "claude-1"})},
		{After: 3, Events: evs(todo.Event{Op: todo.OpLink, URL: "https://example.com/a", Title: "A"})},
	}
	for _, w := range writes {
		w.Key = newKey()
		_, err := c.Append(ctx, cx.ID, w)
		require.NoError(t, err)
	}
	js, err := c.SnapshotJSON(ctx, cx.ID)
	require.NoError(t, err)
	nd, err := c.Snapshot(ctx, cx.ID)
	require.NoError(t, err)
	assert.Equal(t, js, nd, "JSON and NDJSON agree")

	assert.Equal(t, uint64(4), js.Seq)
	byID := map[string]remote.SnapshotItem{}
	titles := map[string]string{}
	for _, it := range js.Items {
		var v todo.Item
		require.NoError(t, json.Unmarshal(it.Item, &v))
		byID[v.ID] = it
		titles[v.ID] = v.Title
	}
	assert.Len(t, byID, 2, "the deleted item is gone")
	assert.Equal(t, uint64(1), byID["ffff0001"].Version)
	assert.Equal(t, uint64(2), byID["ffff0002"].Version)
	assert.Equal(t, "two, edited", titles["ffff0002"])
	assert.Equal(t, "claude-1", byID["ffff0002"].By)
	assert.Equal(t, []remote.Link{{URL: "https://example.com/a", Title: "A"}}, js.Links)

	// It matches a board replayed from the log.
	p, err := c.Read(ctx, cx.ID, 0, 0, 0)
	require.NoError(t, err)
	b := todo.NewBoard()
	for _, tx := range p.Txs {
		for _, e := range tx.Events {
			te, err := e.Decode()
			require.NoError(t, err)
			b.Replay(te)
		}
	}
	assert.Equal(t, b.Len(), len(js.Items))
	assert.Equal(t, "claude-1", b.LastActor("ffff0002"))
}

// opaqueItems checks that the server keeps item fields it doesn't know, so
// a client format bump needs no server change for storage.
func (s *suite) opaqueItems(t *testing.T) {
	ctx := context.Background()
	c := s.client(s.tg.Token)
	cx := s.fresh(t, c)
	var e remote.Event
	require.NoError(t, json.Unmarshal([]byte(`{"t":"2026-01-02T03:04:05Z","op":"put","x_event":"kept",`+
		`"item":{"id":"oooo0001","title":"future","state":"now","x_future":{"nested":[1,2,3]}}}`), &e))
	_, err := c.Append(ctx, cx.ID, remote.Append{Key: newKey(), Base: map[string]uint64{"oooo0001": 0}, Events: []remote.Event{e}})
	require.NoError(t, err)

	p, err := c.Read(ctx, cx.ID, 0, 0, 0)
	require.NoError(t, err)
	require.Len(t, p.Txs, 1)
	require.Len(t, p.Txs[0].Events, 1)
	var ev struct {
		Tx     uint64 `json:"tx"`
		XEvent string `json:"x_event"`
		Item   struct {
			XFuture json.RawMessage `json:"x_future"`
		} `json:"item"`
	}
	b, err := json.Marshal(p.Txs[0].Events[0])
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(b, &ev))
	assert.Equal(t, uint64(1), ev.Tx)
	assert.Equal(t, "kept", ev.XEvent, "unknown event fields survive")
	assert.JSONEq(t, `{"nested":[1,2,3]}`, string(ev.Item.XFuture), "unknown item fields survive")

	for name, get := range map[string]func(context.Context, string) (remote.Snapshot, error){"JSON": c.SnapshotJSON, "NDJSON": c.Snapshot} {
		snap, err := get(ctx, cx.ID)
		require.NoError(t, err)
		require.Len(t, snap.Items, 1)
		var it struct {
			XFuture json.RawMessage `json:"x_future"`
		}
		require.NoError(t, json.Unmarshal(snap.Items[0].Item, &it))
		assert.JSONEq(t, `{"nested":[1,2,3]}`, string(it.XFuture), "%s snapshot keeps unknown item fields", name)
	}
}

func (s *suite) formats(t *testing.T) {
	ctx := context.Background()
	c := s.client(s.tg.Token)
	cx := s.fresh(t, c)
	max := s.disc.Formats.Max

	newer := s.client(s.tg.Token)
	newer.Format = max + 1
	_, err := newer.Append(ctx, cx.ID, remote.Append{Key: newKey(), Base: map[string]uint64{"gggg0001": 0}, Events: evs(put("gggg0001", "x", ""))})
	code(t, err, remote.CodeServerTooOld)

	c.Format = max
	_, err = c.Append(ctx, cx.ID, remote.Append{Key: newKey(), Base: map[string]uint64{"gggg0001": 0}, Events: evs(put("gggg0001", "x", ""))})
	require.NoError(t, err)
	got, err := c.Context(ctx, cx.ID)
	require.NoError(t, err)
	assert.Equal(t, max, got.Format, "writing raises the context's format")

	if max-1 >= 1 {
		older := s.client(s.tg.Token)
		older.Format = max - 1
		_, err = older.Read(ctx, cx.ID, 0, 0, 0)
		code(t, err, remote.CodeClientTooOld)
		var e *remote.Error
		require.True(t, errors.As(err, &e))
		assert.Equal(t, http.StatusUpgradeRequired, e.Status)
	}
}

func (s *suite) importExport(t *testing.T) {
	ctx := context.Background()
	c := s.client(s.tg.Token)
	cx := s.fresh(t, c)
	events := []todo.Event{
		{Op: todo.OpMeta, Version: s.disc.Formats.Max},
		put("hhhh0001", "imported one", ""), put("hhhh0002", "imported two", "claude-1"),
		{Op: todo.OpLink, URL: "https://example.com/b", Title: "B"},
	}
	key := newKey()
	im, err := c.Import(ctx, cx.ID, key, events)
	require.NoError(t, err)
	assert.Equal(t, uint64(1), im.Seq)
	assert.Equal(t, 2, im.Items)

	again, err := c.Import(ctx, cx.ID, key, events)
	require.NoError(t, err, "a resent import succeeds")
	assert.Equal(t, uint64(1), again.Seq)

	_, err = c.Import(ctx, cx.ID, newKey(), events)
	code(t, err, remote.CodeConflict)

	_, err = c.Append(ctx, cx.ID, remote.Append{Key: newKey(), After: 1, Base: map[string]uint64{"hhhh0001": 1}, Events: evs(put("hhhh0001", "edited", ""))})
	require.NoError(t, err)

	txs, err := c.Export(ctx, cx.ID)
	require.NoError(t, err)
	p, err := c.Read(ctx, cx.ID, 0, 0, 0)
	require.NoError(t, err)
	assert.Equal(t, p.Txs, txs, "export is the whole history")
}

// importFormat checks that an import's meta line counts towards the
// context's format, so a client can't store newer data under an older
// format. It needs a server that accepts more than one format.
func (s *suite) importFormat(t *testing.T) {
	min, max := s.disc.Formats.Min, s.disc.Formats.Max
	if max <= min {
		t.Skip("the server accepts one format")
	}
	ctx := context.Background()
	c := s.client(s.tg.Token)
	c.Format = min
	cx := s.fresh(t, c)
	_, err := c.Import(ctx, cx.ID, newKey(), []todo.Event{
		{Op: todo.OpMeta, Version: max}, put("jjjj0001", "newer", ""),
	})
	require.NoError(t, err)
	got, err := c.Context(ctx, cx.ID)
	require.NoError(t, err)
	assert.Equal(t, max, got.Format, "the context takes the import's format")
}

// noItemWonTwice is the remote twin of TestConcurrentClaimNext: racers
// each try the items in order, writing only on the version they saw; each
// item goes to exactly one of them.
func (s *suite) noItemWonTwice(t *testing.T) {
	ctx := context.Background()
	c := s.client(s.tg.Token)
	cx := s.fresh(t, c)
	ids := []string{"iiii0001", "iiii0002", "iiii0003", "iiii0004", "iiii0005"}
	base := map[string]uint64{}
	var all []todo.Event
	for _, id := range ids {
		base[id] = 0
		all = append(all, put(id, "task "+id, ""))
	}
	_, err := c.Append(ctx, cx.ID, remote.Append{Key: newKey(), Base: base, Events: evs(all...)})
	require.NoError(t, err)

	const racers = 20
	var (
		mu  sync.Mutex
		won = map[string]string{}
		wg  sync.WaitGroup
	)
	start := make(chan struct{})
	for r := range racers {
		wg.Go(func() {
			me := fmt.Sprintf("agent-%d", r)
			<-start
			for _, id := range ids {
				_, err := c.Append(ctx, cx.ID, remote.Append{Key: newKey(), After: 1, Base: map[string]uint64{id: 1},
					Events: evs(put(id, "claimed by "+me, me))})
				var ce *remote.ConflictError
				if errors.As(err, &ce) {
					continue
				}
				if !assert.NoError(t, err) {
					return
				}
				mu.Lock()
				assert.Empty(t, won[id], "%s won twice", id)
				won[id] = me
				mu.Unlock()
				return
			}
		})
	}
	close(start)
	wg.Wait()
	assert.Len(t, won, len(ids), "every item was won once")
	snap, err := c.SnapshotJSON(ctx, cx.ID)
	require.NoError(t, err)
	for _, it := range snap.Items {
		var v todo.Item
		require.NoError(t, json.Unmarshal(it.Item, &v))
		assert.Equal(t, "claimed by "+won[v.ID], v.Title)
	}
}

func (s *suite) readOnly(t *testing.T) {
	if s.tg.ReadOnlyToken == "" {
		t.Skip("no read-only token")
	}
	ctx := context.Background()
	cx := s.fresh(t, s.client(s.tg.Token))
	ro := s.client(s.tg.ReadOnlyToken)
	_, err := ro.Read(ctx, cx.ID, 0, 0, 0)
	require.NoError(t, err)
	_, err = ro.Append(ctx, cx.ID, remote.Append{Key: newKey(), Base: map[string]uint64{"jjjj0001": 0}, Events: evs(put("jjjj0001", "x", ""))})
	code(t, err, remote.CodeForbidden)
	_, err = ro.CreateContext(ctx, "nope", "")
	code(t, err, remote.CodeForbidden)
}

func (s *suite) signOut(t *testing.T) {
	if s.tg.SignOutToken == "" {
		t.Skip("no token to sign out")
	}
	ctx := context.Background()
	c := s.client(s.tg.SignOutToken)
	_, err := c.WhoAmI(ctx)
	require.NoError(t, err)
	require.NoError(t, c.SignOut(ctx))
	_, err = c.WhoAmI(ctx)
	code(t, err, remote.CodeUnauthenticated)
}
