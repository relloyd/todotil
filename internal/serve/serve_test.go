package serve

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/relloyd/todotil/remote"
	"github.com/relloyd/todotil/remote/remotetest"
	"github.com/relloyd/todotil/remote/server"
	"github.com/relloyd/todotil/todo"
)

type fixture struct {
	opts   []func(*server.Config)
	dir    string
	tokens *TokenFile
	store  *FileStore
	srv    *httptest.Server
}

func newFixture(t *testing.T, opts ...func(*server.Config)) *fixture {
	t.Helper()
	f := &fixture{dir: t.TempDir(), opts: opts}
	var err error
	f.tokens, err = OpenTokenFile(filepath.Join(f.dir, "tokens"))
	require.NoError(t, err)
	f.start(t)
	return f
}

func (f *fixture) start(t *testing.T) {
	t.Helper()
	var err error
	f.store, err = OpenFileStore(filepath.Join(f.dir, "data"))
	require.NoError(t, err)
	cfg := server.Config{
		Store: f.store, Auth: f.tokens, Name: "test", PollEvery: 50 * time.Millisecond,
		Logf: t.Logf,
	}
	for _, o := range f.opts {
		o(&cfg)
	}
	f.srv = httptest.NewServer(server.New(cfg))
	t.Cleanup(f.stop)
}

func (f *fixture) stop() {
	if f.srv != nil {
		f.srv.Close()
		_ = f.store.Close()
		f.srv = nil
	}
}

func (f *fixture) token(t *testing.T, name string, readOnly bool) string {
	t.Helper()
	tok, err := f.tokens.NewToken(name, readOnly)
	require.NoError(t, err)
	return tok
}

func (f *fixture) client(t *testing.T, tok string) *remote.Client {
	t.Helper()
	d, _, err := remote.Discover(context.Background(), nil, f.srv.URL)
	require.NoError(t, err)
	return &remote.Client{API: d.API, Token: tok}
}

func put(t *testing.T, id string) []remote.Event {
	t.Helper()
	evs, err := remote.NewEvents([]todo.Event{{Op: todo.OpPut, Item: &todo.Item{ID: id, Title: id, State: todo.Now}}})
	require.NoError(t, err)
	return evs
}

func TestConformance(t *testing.T) {
	f := newFixture(t)
	remotetest.Run(t, remotetest.Target{
		URL:           f.srv.URL,
		Token:         f.token(t, "laptop", false),
		ReadOnlyToken: f.token(t, "phone", true),
		SignOutToken:  f.token(t, "throwaway", false),
	})
}

func TestStoreSurvivesRestartAndTornWrite(t *testing.T) {
	f := newFixture(t)
	tok := f.token(t, "laptop", false)
	ctx := context.Background()
	c := f.client(t, tok)
	cx, err := c.CreateContext(ctx, "Personal", "")
	require.NoError(t, err)
	for i, id := range []string{"a1", "a2"} {
		_, err := c.Append(ctx, cx.ID, remote.Append{Key: "k" + id, After: uint64(i), Base: map[string]uint64{id: 0},
			Events: put(t, id)})
		require.NoError(t, err)
	}
	f.stop()

	// A crash mid-write leaves a partial line, which was never acknowledged.
	path := filepath.Join(f.dir, "data", cx.ID, "tx.jsonl")
	fh, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	require.NoError(t, err)
	_, err = fh.WriteString(`{"seq":3,"key":"half`)
	require.NoError(t, err)
	require.NoError(t, fh.Close())

	f.start(t)
	c = f.client(t, tok)
	p, err := c.Read(ctx, cx.ID, 0, 0, 0)
	require.NoError(t, err)
	assert.Equal(t, uint64(2), p.Head)
	got, err := c.Context(ctx, cx.ID)
	require.NoError(t, err)
	assert.Equal(t, "Personal", got.Name)
	assert.Equal(t, todo.FormatVersion, got.Format)

	// Keys survive too: a resend after the restart is still a duplicate.
	a, err := c.Append(ctx, cx.ID, remote.Append{Key: "ka2", After: 1, Base: map[string]uint64{"a2": 0},
		Events: put(t, "a2")})
	require.NoError(t, err)
	assert.True(t, a.Duplicate)

	_, err = c.Append(ctx, cx.ID, remote.Append{Key: "k3", After: 2, Base: map[string]uint64{"a3": 0},
		Events: put(t, "a3")})
	require.NoError(t, err)
}

func TestOneServerPerDirectory(t *testing.T) {
	f := newFixture(t)
	_, err := OpenFileStore(filepath.Join(f.dir, "data"))
	assert.ErrorIs(t, err, ErrDirInUse)
}

func TestTokenFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "tokens")
	tf, err := OpenTokenFile(path)
	require.NoError(t, err)
	ctx := context.Background()

	tok, err := tf.NewToken("laptop", false)
	require.NoError(t, err)
	assert.Regexp(t, `^tdl_[A-Za-z0-9_-]{43}$`, tok)
	_, err = tf.NewToken("laptop", false)
	assert.ErrorContains(t, err, "exists")
	_, err = tf.NewToken("bad name", false)
	assert.Error(t, err)

	b, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.NotContains(t, string(b), tok, "only the hash is stored")
	fi, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), fi.Mode().Perm())

	p, err := tf.Authenticate(ctx, tok)
	require.NoError(t, err)
	assert.Equal(t, "laptop", p.Device.Name)
	assert.True(t, p.Can(remote.ScopeWrite))
	_, err = tf.Authenticate(ctx, tok+"x")
	assert.ErrorIs(t, err, server.ErrUnauthenticated)

	// Another process (the `token` command) adding a token is picked up.
	other, err := OpenTokenFile(path)
	require.NoError(t, err)
	ro, err := other.NewToken("phone", true)
	require.NoError(t, err)
	p, err = tf.Authenticate(ctx, ro)
	require.NoError(t, err)
	assert.False(t, p.Can(remote.ScopeWrite))

	require.NoError(t, tf.RemoveToken("phone"))
	_, err = other.Authenticate(ctx, ro)
	assert.ErrorIs(t, err, server.ErrUnauthenticated)
	assert.Error(t, tf.RemoveToken("phone"))

	list, err := tf.List()
	require.NoError(t, err)
	assert.Equal(t, []TokenInfo{{Name: "laptop", Scopes: []string{"read", "write"}}}, list)

	if runtime.GOOS != "windows" {
		require.NoError(t, os.Chmod(path, 0o644))
		_, err = OpenTokenFile(path)
		assert.ErrorContains(t, err, "chmod 600")
	}
}

// TestTokenFileSameSizeRewrite is `serve token rm` then `serve token new`
// with the same name, within one tick of a coarse mtime: the file keeps
// its size and mtime, but the running server must drop the revoked token.
func TestTokenFileSameSizeRewrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tokens")
	tf, err := OpenTokenFile(path)
	require.NoError(t, err)
	ctx := context.Background()
	old, err := tf.NewToken("laptop", false)
	require.NoError(t, err)

	tick := time.Now().Truncate(time.Second)
	require.NoError(t, os.Chtimes(path, tick, tick))
	tf.now = func() time.Time { return tick.Add(time.Second) }
	_, err = tf.Authenticate(ctx, old)
	require.NoError(t, err)
	before, err := os.Stat(path)
	require.NoError(t, err)

	cmd, err := OpenTokenFile(path)
	require.NoError(t, err)
	require.NoError(t, cmd.RemoveToken("laptop"))
	fresh, err := cmd.NewToken("laptop", false)
	require.NoError(t, err)
	require.NoError(t, os.Chtimes(path, tick, tick))
	after, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, before.Size(), after.Size())

	_, err = tf.Authenticate(ctx, old)
	assert.ErrorIs(t, err, server.ErrUnauthenticated, "the revoked token is refused")
	_, err = tf.Authenticate(ctx, fresh)
	assert.NoError(t, err)
}

// TestAppendRaisesFormatBeforeTheLine checks that a format-raising write
// saves the format first, so a crash after the line can't leave newer data
// under an older format, and that a failed write leaves no line behind.
func TestAppendRaisesFormatBeforeTheLine(t *testing.T) {
	f := newFixture(t, func(c *server.Config) { c.MaxFormat = todo.FormatVersion + 1 })
	tok := f.token(t, "laptop", false)
	ctx := context.Background()
	c := f.client(t, tok)
	cx, err := c.CreateContext(ctx, "Personal", "")
	require.NoError(t, err)

	syncFile = func(*os.File) error { return errors.New("disk on fire") }
	t.Cleanup(func() { syncFile = (*os.File).Sync })
	c.Format = todo.FormatVersion + 1
	_, err = c.Append(ctx, cx.ID, remote.Append{Key: "k1", Base: map[string]uint64{"a1": 0}, Events: put(t, "a1")})
	require.Error(t, err)

	b, err := os.ReadFile(filepath.Join(f.dir, "data", cx.ID, "context.json"))
	require.NoError(t, err)
	var meta contextMeta
	require.NoError(t, json.Unmarshal(b, &meta))
	assert.Equal(t, todo.FormatVersion+1, meta.Format, "the format is saved before the line is written")
	tx, err := os.ReadFile(filepath.Join(f.dir, "data", cx.ID, "tx.jsonl"))
	require.NoError(t, err)
	assert.Empty(t, tx, "the failed line is cut back off")
}

// TestAppendRefusedAfterAFailedCut checks that when a failed write can't be
// cut back off, the context refuses further appends rather than writing
// after the fragment, which a restart couldn't repair.
func TestAppendRefusedAfterAFailedCut(t *testing.T) {
	f := newFixture(t)
	tok := f.token(t, "laptop", false)
	ctx := context.Background()
	c := f.client(t, tok)
	cx, err := c.CreateContext(ctx, "Personal", "")
	require.NoError(t, err)

	syncFile = func(*os.File) error { return errors.New("disk on fire") }
	truncateFile = func(*os.File, int64) error { return errors.New("still on fire") }
	t.Cleanup(func() { syncFile, truncateFile = (*os.File).Sync, (*os.File).Truncate })
	_, err = c.Append(ctx, cx.ID, remote.Append{Key: "k1", Base: map[string]uint64{"a1": 0}, Events: put(t, "a1")})
	require.Error(t, err)

	syncFile, truncateFile = (*os.File).Sync, (*os.File).Truncate
	_, err = c.Append(ctx, cx.ID, remote.Append{Key: "k2", Base: map[string]uint64{"a2": 0}, Events: put(t, "a2")})
	require.Error(t, err, "the context refuses appends until a restart")
	p, err := c.Read(ctx, cx.ID, 0, 0, 0)
	require.NoError(t, err, "reads still work")
	assert.Equal(t, uint64(0), p.Head)
}

// TestImport covers the import's format, error line numbers and names
// counted in characters.
func TestImport(t *testing.T) {
	newer := todo.FormatVersion + 1
	f := newFixture(t, func(c *server.Config) { c.MaxFormat = newer })
	tok := f.token(t, "laptop", false)
	ctx := context.Background()
	c := f.client(t, tok)

	t.Run("the meta line's format counts", func(t *testing.T) {
		cx, err := c.CreateContext(ctx, "Import", "")
		require.NoError(t, err)
		_, err = c.Import(ctx, cx.ID, "k1", []todo.Event{
			{Op: todo.OpMeta, Version: newer},
			{Op: todo.OpPut, Item: &todo.Item{ID: "b1", Title: "b1", State: todo.Now}},
		})
		require.NoError(t, err)
		got, err := c.Context(ctx, cx.ID)
		require.NoError(t, err)
		assert.Equal(t, newer, got.Format, "a client sending format %d imported format %d data", todo.FormatVersion, newer)
	})

	t.Run("errors name the line", func(t *testing.T) {
		cx, err := c.CreateContext(ctx, "Bad import", "")
		require.NoError(t, err)
		body := strings.NewReader("{\"op\":\"meta\",\"v\":3}\n\n{not json\n")
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.API+"contexts/"+cx.ID+"/import", body)
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set(remote.HeaderIdempotency, "k2")
		req.Header.Set(remote.HeaderFormat, "3")
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
		assert.Contains(t, string(b), "line 3:")
	})

	t.Run("names are counted in characters", func(t *testing.T) {
		_, err := c.CreateContext(ctx, strings.Repeat("仕", 100), "kanji")
		require.NoError(t, err)
		_, err = c.CreateContext(ctx, strings.Repeat("仕", 101), "kanji2")
		assert.Error(t, err)
	})
}

func TestRunServesAndStops(t *testing.T) {
	dir := t.TempDir()
	tf, err := OpenTokenFile(filepath.Join(dir, "tokens"))
	require.NoError(t, err)
	tok, err := tf.NewToken("t", false)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	ready := make(chan string, 1)
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Options{Listen: "127.0.0.1:0", Dir: filepath.Join(dir, "data"), Tokens: filepath.Join(dir, "tokens"),
			Log: os.Stderr, Ready: func(a string) { ready <- a }})
	}()
	addr := <-ready
	d, _, err := remote.Discover(ctx, nil, "http://"+addr)
	require.NoError(t, err)
	assert.Equal(t, "http://"+addr+"/v1/", d.API)

	// A long poll in flight doesn't hold up shutdown.
	c := &remote.Client{API: d.API, Token: tok}
	cx, err := c.CreateContext(context.Background(), "Polled", "")
	require.NoError(t, err)
	polled := make(chan error, 1)
	go func() {
		_, err := c.Read(context.Background(), cx.ID, 0, 0, 30*time.Second)
		polled <- err
	}()
	time.Sleep(100 * time.Millisecond)
	start := time.Now()
	cancel()
	require.NoError(t, <-done)
	assert.Less(t, time.Since(start), 3*time.Second)
	assert.NoError(t, <-polled, "the poll got an answer, not a cut connection")
}
