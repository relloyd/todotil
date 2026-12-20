package remotelog

import (
	"context"
	"fmt"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/relloyd/todotil/internal/serve"
	"github.com/relloyd/todotil/internal/store"
	"github.com/relloyd/todotil/remote"
	"github.com/relloyd/todotil/remote/server"
	"github.com/relloyd/todotil/todo"
)

type fixture struct {
	t     *testing.T
	dir   string
	srv   *httptest.Server
	token string
	api   string
	cx    string
}

func newFixture(t *testing.T) *fixture { t.Helper(); return newFixtureMax(t, 0) }

// newFixtureMax starts a server accepting formats up to maxFormat (0 means
// this binary's).
func newFixtureMax(t *testing.T, maxFormat int) *fixture {
	t.Helper()
	f := &fixture{t: t, dir: t.TempDir()}
	tokens, err := serve.OpenTokenFile(filepath.Join(f.dir, "tokens"))
	require.NoError(t, err)
	f.token, err = tokens.NewToken("test", false)
	require.NoError(t, err)
	st, err := serve.OpenFileStore(filepath.Join(f.dir, "data"))
	require.NoError(t, err)
	f.srv = httptest.NewServer(server.New(server.Config{Store: st, Auth: tokens, MaxFormat: maxFormat, PollEvery: 50 * time.Millisecond, Logf: t.Logf}))
	t.Cleanup(func() { f.srv.Close(); _ = st.Close() })
	f.api = f.srv.URL + "/v1/"
	cx, err := f.client(f.token).CreateContext(context.Background(), "Personal", "")
	require.NoError(t, err)
	f.cx = cx.ID
	return f
}

func (f *fixture) client(tok string) *remote.Client {
	return &remote.Client{API: f.api, Token: tok}
}

// open opens a service on the mirror named machine; services on the same
// machine share a mirror, like processes on one computer.
func (f *fixture) open(machine, actor string) (*todo.Service, *Log) {
	f.t.Helper()
	l, events, err := Open(context.Background(), Options{Client: f.client(f.token), Context: f.cx, Mirror: filepath.Join(f.dir, machine)})
	require.NoError(f.t, err)
	b := todo.NewBoard()
	for _, e := range events {
		b.Replay(e)
	}
	svc := todo.NewService(b, l, 10)
	svc.Actor = actor
	return svc, l
}

func titles(b *todo.Board) []string {
	var out []string
	for _, it := range b.All() {
		out = append(out, it.Title)
	}
	return out
}

func TestTwoMachinesSeeEachOther(t *testing.T) {
	f := newFixture(t)
	a, _ := f.open("laptop", "")
	b, bl := f.open("desktop", "")
	_, err := a.Add("from the laptop", todo.Now, "", todo.Now)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go bl.Run(ctx)
	require.Eventually(t, func() bool {
		_, err := b.Sync()
		require.NoError(t, err)
		return len(titles(b.Board())) == 1
	}, 3*time.Second, 20*time.Millisecond, "the desktop's background reader picks it up")
	assert.Equal(t, []string{"from the laptop"}, titles(b.Board()))
	assert.True(t, bl.Status().Online)

	// A third process on the laptop starts from the mirror: nothing to fetch.
	c, cl := f.open("laptop", "")
	assert.Equal(t, []string{"from the laptop"}, titles(c.Board()))
	assert.Equal(t, uint64(1), cl.Status().Head)
}

func TestConflictRecomputes(t *testing.T) {
	f := newFixture(t)
	a, al := f.open("laptop", "")
	res, err := a.Add("draft", todo.Next, "", todo.Now)
	require.NoError(t, err)
	id := res.Item.ID
	b, _ := f.open("desktop", "")

	_, err = a.Edit(id, "edited on the laptop", todo.Now)
	require.NoError(t, err)
	// The desktop hasn't seen that edit; its move must still land on top of
	// it, not undo it.
	_, err = b.Move(id, todo.Now)
	require.NoError(t, err)
	got := b.Board().Get(id)
	assert.Equal(t, "edited on the laptop", got.Title)
	assert.Equal(t, todo.Now, got.State)

	// The laptop hears of it from its background reader.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go al.Run(ctx)
	require.Eventually(t, func() bool {
		_, err := a.Sync()
		return err == nil && a.Board().Get(id).State == todo.Now
	}, 3*time.Second, 20*time.Millisecond)
}

func TestSameMachineNeedsNoNetwork(t *testing.T) {
	f := newFixture(t)
	a, _ := f.open("laptop", "")
	b, _ := f.open("laptop", "")
	_, err := a.Add("written by a", todo.Now, "", todo.Now)
	require.NoError(t, err)
	f.srv.Close()
	_, err = b.Sync()
	require.NoError(t, err)
	assert.Equal(t, []string{"written by a"}, titles(b.Board()), "read from the shared mirror")
}

func TestReplayedMirrorMatchesLiveBoard(t *testing.T) {
	f := newFixture(t)
	a, _ := f.open("laptop", "")
	b, _ := f.open("desktop", "")
	r, err := a.Add("parent\n- [ ] one\n- [ ] two", todo.Now, "", todo.Now)
	require.NoError(t, err)
	_, err = b.Sync() // nothing pending: b learns through its next write
	require.NoError(t, err)
	_, err = b.Add("desktop item", todo.Later, "", todo.Now)
	require.NoError(t, err)
	_, err = a.Complete(r.Item.ID, true)
	require.NoError(t, err)
	_, err = b.Add("another", todo.Next, "", todo.Now)
	require.NoError(t, err)
	_, err = a.Undo()
	require.NoError(t, err)

	// Fresh machines, one from the server and one from a's mirror, agree
	// with each other and with every write made so far.
	fresh, _ := f.open("fresh", "")
	again, _ := f.open("laptop", "")
	assert.Equal(t, len(fresh.Board().All()), 5)
	for _, it := range fresh.Board().All() {
		other := again.Board().Get(it.ID)
		require.NotNil(t, other, it.Title)
		assert.True(t, it.Equal(other), "%s differs", it.Title)
	}
	assert.False(t, fresh.Board().Get(r.Item.ID).Done(), "the undo reached the server")
}

func TestMirrorStaysCompleteAndOrdered(t *testing.T) {
	f := newFixture(t)
	var wg sync.WaitGroup
	for i := range 4 {
		wg.Go(func() {
			svc, _ := f.open([]string{"laptop", "desktop"}[i%2], "")
			for j := range 5 {
				_, err := svc.Add(fmt.Sprintf("item %d-%d", i, j), todo.Now, "", todo.Now)
				assert.NoError(t, err)
			}
		})
	}
	wg.Wait()
	for _, m := range []string{"laptop", "desktop"} {
		f.open(m, "") // brings each mirror up to date
		_, loaded, err := store.Open(filepath.Join(f.dir, m))
		require.NoError(t, err)
		var seqs []uint64
		for _, e := range loaded.Events {
			if len(seqs) == 0 || seqs[len(seqs)-1] != e.Tx {
				seqs = append(seqs, e.Tx)
			}
		}
		want := make([]uint64, 20)
		for i := range want {
			want[i] = uint64(i + 1)
		}
		assert.Equal(t, want, seqs, "%s holds every transaction once, in order", m)
	}
}

// TestConcurrentClaimNext is the remote twin of the CLI test of the same
// name: agents on two machines race through real Services, and no item is
// claimed twice.
func TestConcurrentClaimNext(t *testing.T) {
	f := newFixture(t)
	setup, _ := f.open("laptop", "")
	const items, agents = 8, 6
	for i := range items {
		_, err := setup.Add(fmt.Sprintf("task %02d", i), todo.Now, "", todo.Now)
		require.NoError(t, err)
	}
	var (
		mu  sync.Mutex
		got = map[string]string{}
		wg  sync.WaitGroup
	)
	for a := range agents {
		wg.Go(func() {
			name := fmt.Sprintf("agent-%d", a)
			for {
				svc, _ := f.open([]string{"laptop", "desktop"}[a%2], name)
				r, err := svc.Claim(todo.Target{Next: true}, todo.Now, false)
				if err != nil {
					assert.ErrorIs(t, err, todo.ErrNotFound)
					return
				}
				mu.Lock()
				prev, dup := got[r.Item.Title]
				got[r.Item.Title] = name
				mu.Unlock()
				assert.False(t, dup, "%s claimed by %s and %s", r.Item.Title, prev, name)
			}
		})
	}
	wg.Wait()
	assert.Len(t, got, items)
}

func TestOffline(t *testing.T) {
	f := newFixture(t)
	a, _ := f.open("laptop", "")
	_, err := a.Add("before", todo.Now, "", todo.Now)
	require.NoError(t, err)
	f.srv.Close()

	b, bl := f.open("laptop", "")
	assert.Equal(t, []string{"before"}, titles(b.Board()), "readable from the mirror")
	st := bl.Status()
	assert.False(t, st.Online)
	assert.ErrorIs(t, st.Err, ErrOffline)

	_, err = b.Add("after", todo.Now, "", todo.Now)
	var oe *OfflineError
	require.ErrorAs(t, err, &oe)
	assert.Equal(t, []string{"before"}, titles(b.Board()), "nothing changed")

	_, err = a.Add("after", todo.Now, "", todo.Now)
	assert.ErrorIs(t, err, ErrOffline, "a process that was online finds out on its next write")
}

func TestRefusedToken(t *testing.T) {
	f := newFixture(t)
	_, _, err := Open(context.Background(), Options{Client: f.client("tdl_nope"), Context: f.cx, Mirror: filepath.Join(f.dir, "m")})
	var se *SignInError
	require.ErrorAs(t, err, &se)
	assert.ErrorIs(t, err, ErrSignIn)
	assert.Contains(t, err.Error(), "todotil login")
}

func TestNewerFormatRefused(t *testing.T) {
	f := newFixtureMax(t, todo.FormatVersion+1)
	newer := f.client(f.token)
	newer.Format = todo.FormatVersion + 1
	_, err := newer.Append(context.Background(), f.cx, remote.Append{Key: "k", Base: map[string]uint64{"a": 0},
		Events: must(remote.NewEvents([]todo.Event{{Op: todo.OpPut, Item: &todo.Item{ID: "a", Title: "a", State: todo.Now}}}))})
	require.NoError(t, err)
	_, _, err = Open(context.Background(), Options{Client: f.client(f.token), Context: f.cx, Mirror: filepath.Join(f.dir, "m")})
	assert.ErrorContains(t, err, "upgrade todotil")
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

// TestMirrorOfAnotherContextIsReplaced is a context name removed and added
// again, pointing at another context: the directory still holds the old
// context's mirror, which must not end up on the new board.
func TestMirrorOfAnotherContextIsReplaced(t *testing.T) {
	f := newFixture(t)
	a, _ := f.open("laptop", "")
	_, err := a.Add("in personal", todo.Now, "", todo.Now)
	require.NoError(t, err)

	other, err := f.client(f.token).CreateContext(context.Background(), "Work", "")
	require.NoError(t, err)
	mirror := filepath.Join(f.dir, "laptop")
	l, events, err := Open(context.Background(), Options{Client: f.client(f.token), Context: other.ID, Mirror: mirror})
	require.NoError(t, err)
	assert.Empty(t, events, "the old mirror is gone")
	b := todo.NewBoard()
	svc := todo.NewService(b, l, 10)
	_, err = svc.Add("in work", todo.Now, "", todo.Now)
	require.NoError(t, err, "writes go to the new context without conflicts")
	require.NoError(t, l.Close())

	c, _ := f.open("laptop", "")
	assert.Equal(t, []string{"in personal"}, titles(c.Board()), "going back downloads the first context again")
}

// TestMirrorAheadOfServerStartsAgain is a server restored from an older
// backup: the mirror holds more than the server, so it starts again.
func TestMirrorAheadOfServerStartsAgain(t *testing.T) {
	f := newFixture(t)
	a, al := f.open("laptop", "")
	_, err := a.Add("on the server", todo.Now, "", todo.Now)
	require.NoError(t, err)
	require.NoError(t, al.Close())

	// The mirror gains a transaction the server doesn't have.
	m, _, err := store.Open(filepath.Join(f.dir, "laptop"))
	require.NoError(t, err)
	require.NoError(t, m.Update(func([]todo.Event) ([]todo.Event, error) {
		return []todo.Event{{Op: todo.OpPut, Tx: 7, Item: &todo.Item{ID: "ghost", Title: "only in the mirror", State: todo.Now}}}, nil
	}))
	require.NoError(t, m.Close())

	b, bl := f.open("laptop", "")
	assert.Equal(t, []string{"on the server"}, titles(b.Board()))
	assert.Equal(t, uint64(1), bl.Status().Head)
}

// TestLenientOpen checks that a lenient open (the TUI's) opens from the
// mirror when the server refuses the token or the context, with Status
// saying why, while a newer format still fails.
func TestLenientOpen(t *testing.T) {
	f := newFixture(t)
	a, al := f.open("laptop", "")
	_, err := a.Add("before", todo.Now, "", todo.Now)
	require.NoError(t, err)
	require.NoError(t, al.Close())
	mirror := filepath.Join(f.dir, "laptop")

	l, events, err := Open(context.Background(), Options{Client: f.client("tdl_nope"), Context: f.cx, Mirror: mirror, Lenient: true})
	require.NoError(t, err)
	assert.Len(t, events, 1, "readable from the mirror")
	st := l.Status()
	assert.False(t, st.Online)
	assert.ErrorIs(t, st.Err, ErrSignIn)
	b := todo.NewBoard()
	for _, e := range events {
		b.Replay(e)
	}
	_, err = todo.NewService(b, l, 10).Add("after", todo.Now, "", todo.Now)
	assert.ErrorIs(t, err, ErrSignIn)
	require.NoError(t, l.Close())

	_, err = f.client(f.token).Context(context.Background(), f.cx)
	require.NoError(t, err)
	require.NoError(t, f.client(f.token).ArchiveContext(context.Background(), f.cx))
	l, _, err = Open(context.Background(), Options{Client: f.client(f.token), Context: f.cx, Mirror: mirror, Lenient: true})
	require.NoError(t, err, "an archived context opens from the mirror")
	st = l.Status()
	assert.False(t, st.Online)
	assert.NotErrorIs(t, st.Err, ErrOffline, "it isn't offline")
	require.NoError(t, l.Close())
}

// TestRunAlongsideWrites runs the background reader while this process
// and another machine write, for the race detector.
func TestRunAlongsideWrites(t *testing.T) {
	f := newFixture(t)
	a, _ := f.open("laptop", "")
	b, bl := f.open("desktop", "")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go bl.Run(ctx)
	for i := range 10 {
		_, err := a.Add(fmt.Sprintf("laptop %d", i), todo.Now, "", todo.Now)
		require.NoError(t, err)
		_, err = b.Add(fmt.Sprintf("desktop %d", i), todo.Now, "", todo.Now)
		require.NoError(t, err)
		_ = bl.Status()
	}
	require.Eventually(t, func() bool {
		_, err := b.Sync()
		require.NoError(t, err)
		return len(titles(b.Board())) == 20
	}, 3*time.Second, 20*time.Millisecond)
	assert.Equal(t, uint64(20), bl.Status().Head)
}
