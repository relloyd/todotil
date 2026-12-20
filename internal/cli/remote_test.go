package cli

import (
	"context"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zalando/go-keyring"

	"github.com/relloyd/todotil/internal/creds"
	"github.com/relloyd/todotil/internal/serve"
	"github.com/relloyd/todotil/remote/server"
)

type remoteFixture struct {
	*fixture
	srv    *httptest.Server
	tokens *serve.TokenFile
}

// newRemoteFixture starts a reference server and signs a fresh home in to
// it, keeping the token in credentials.toml.
func newRemoteFixture(t *testing.T) *remoteFixture {
	t.Helper()
	dir := t.TempDir()
	tokens, err := serve.OpenTokenFile(filepath.Join(dir, "tokens"))
	require.NoError(t, err)
	st, err := serve.OpenFileStore(filepath.Join(dir, "data"))
	require.NoError(t, err)
	srv := httptest.NewServer(server.New(server.Config{Store: st, Auth: tokens, PollEvery: 50 * time.Millisecond, Logf: t.Logf}))
	t.Cleanup(func() { srv.Close(); _ = st.Close() })
	f := &remoteFixture{fixture: newFixture(t), srv: srv, tokens: tokens}
	f.env[creds.KeychainEnv] = "off"
	f.login("laptop")
	return f
}

func (f *remoteFixture) login(name string) {
	f.t.Helper()
	tok, err := f.tokens.NewToken(name, false)
	require.NoError(f.t, err)
	f.stdin = tok + "\n"
	defer func() { f.stdin = "" }()
	f.ok("login", f.srv.URL, "--token-stdin")
}

func TestLoginAndRemoteContexts(t *testing.T) {
	f := newRemoteFixture(t)
	host := f.srv.Listener.Addr().String()

	out := f.ok("status")
	servers := out["servers"].([]any)
	require.Len(t, servers, 1)
	assert.Equal(t, true, servers[0].(map[string]any)["online"])
	assert.Equal(t, "laptop", servers[0].(map[string]any)["device"])

	created := f.ok("context", "new", "personal", "--remote", host)
	id := created["remote_id"].(string)
	assert.Equal(t, "personal", id)
	f.ok("add", "first", "--as", "me", "--context", "personal")

	// A second machine signs in and adds the same context.
	other := &remoteFixture{fixture: newFixture(t), srv: f.srv, tokens: f.tokens}
	other.env[creds.KeychainEnv] = "off"
	other.login("desktop")
	listed := other.ok("context", "list", "--remote", f.srv.URL)
	require.Len(t, listed["contexts"], 1)
	other.ok("context", "new", "home", "--remote", host, "--id", id)
	got := other.ok("list", "--context", "home")
	assert.Equal(t, "first", got["items"].([]any)[0].(map[string]any)["title"])

	local := other.ok("context", "list")
	var home map[string]any
	for _, c := range local["contexts"].([]any) {
		if c.(map[string]any)["name"] == "home" {
			home = c.(map[string]any)
		}
	}
	require.NotNil(t, home)
	assert.Equal(t, host, home["server"])
	assert.Equal(t, id, home["remote_id"])

	st := f.ok("status", "--context", "personal")
	assert.Equal(t, host, st["backend"])
	assert.EqualValues(t, 1, st["head"])

	f.fails(ExitUsage, "context", "new", "x", "--id", "nope")
	f.fails(ExitError, "context", "new", "personal2", "--remote", host, "--id", "nope")
}

func TestRemoteImport(t *testing.T) {
	f := newRemoteFixture(t)
	f.addItems("one", "two")
	export := f.run("export")
	require.Equal(t, ExitOK, export.code)
	f.ok("context", "new", "personal", "--remote", f.srv.URL)
	f.stdin = export.stdout
	out := f.ok("import", "-", "--context", "personal")
	assert.EqualValues(t, 2, out["items"])
	f.fails(ExitError, "import", "-", "--context", "personal")
	f.stdin = ""
	got := f.ok("list", "--context", "personal")
	assert.Len(t, got["items"], 2)
}

// TestRemoteConcurrentClaimNext is TestConcurrentClaimNext against a
// server: agents on two machines (two homes, each with its own mirror) race
// through the CLI, and no item is claimed twice.
func TestRemoteConcurrentClaimNext(t *testing.T) {
	f := newRemoteFixture(t)
	f.ok("context", "new", "work", "--remote", f.srv.URL)
	f.ok("context", "default", "work")
	other := &remoteFixture{fixture: newFixture(t), srv: f.srv, tokens: f.tokens}
	other.env[creds.KeychainEnv] = "off"
	other.login("desktop")
	other.ok("context", "new", "work", "--remote", f.srv.URL, "--id", "work")
	other.ok("context", "default", "work")

	const items, agents = 8, 6
	for i := range items {
		f.ok("add", fmt.Sprintf("task %02d", i), "--as", "setup")
	}
	var (
		mu  sync.Mutex
		got = map[string]string{}
		wg  sync.WaitGroup
	)
	for a := range agents {
		machine := []*remoteFixture{f, other}[a%2]
		wg.Go(func() {
			name := fmt.Sprintf("agent-%d", a)
			for {
				r := machine.run("claim", "next", "--as", name, "--json")
				if r.code == ExitNotFound {
					return
				}
				if !assert.Equal(t, ExitOK, r.code, r.stderr) {
					return
				}
				title := r.json(t)["item"].(map[string]any)["title"].(string)
				mu.Lock()
				prev, dup := got[title]
				got[title] = name
				mu.Unlock()
				assert.False(t, dup, "%s claimed by %s and %s", title, prev, name)
			}
		})
	}
	wg.Wait()
	assert.Len(t, got, items)
}

func TestRemoteExitCodes(t *testing.T) {
	f := newRemoteFixture(t)
	f.ok("context", "new", "work", "--remote", f.srv.URL)
	f.ok("add", "kept", "--as", "me", "--context", "work")

	// Signed out: exit 8.
	f.ok("logout")
	e := f.fails(ExitSignIn, "list", "--context", "work")
	assert.Equal(t, "sign_in", e["code"])
	assert.Contains(t, e["message"], "todotil login")

	f.login("again")
	f.srv.Close()
	// Offline: reads come from the mirror, with a warning; writes exit 9.
	r := f.run("list", "--context", "work", "--json")
	require.Equal(t, ExitOK, r.code, r.stderr)
	assert.Contains(t, r.stderr, "showing the copy from the last sync")
	e = f.fails(ExitOffline, "add", "lost", "--as", "me", "--context", "work")
	assert.Equal(t, "offline", e["code"])
}

func TestLoginRefusesBadToken(t *testing.T) {
	f := newRemoteFixture(t)
	f.stdin = "tdl_wrong\n"
	e := f.fails(ExitSignIn, "login", f.srv.URL, "--token-stdin")
	assert.Equal(t, "sign_in", e["code"])
	f.stdin = ""
	f.fails(ExitError, "login", f.srv.URL) // the reference server has no browser sign-in
}

// TestLogoutWithoutTheToken is a sign-in whose keychain entry is gone:
// logout can't revoke the token, so it must not say it did.
func TestLogoutWithoutTheToken(t *testing.T) {
	keyring.MockInit()
	f := newRemoteFixture(t)
	delete(f.env, creds.KeychainEnv)
	f.ok("logout")
	f.login("keychain")
	srv, err := creds.Open(f.paths, nil).Find(f.srv.URL)
	require.NoError(t, err)
	tok, err := keyring.Get("todotil", srv.API)
	require.NoError(t, err)
	require.NoError(t, keyring.Delete("todotil", srv.API))

	out := f.ok("logout")
	assert.Equal(t, false, out["revoked"])
	r := f.run("logout")
	assert.NotEqual(t, ExitOK, r.code, "the sign-in is forgotten")
	_, err = f.tokens.Authenticate(context.Background(), tok)
	assert.NoError(t, err, "the token is still live on the server")

	f.login("again")
	out = f.ok("logout")
	assert.Equal(t, true, out["revoked"])
}

// TestBadCredentialsFileIsNotSignIn checks that a credentials.toml that
// can't be used isn't reported as exit 8: `todotil login` wouldn't fix it.
func TestBadCredentialsFileIsNotSignIn(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file modes aren't checked on Windows")
	}
	f := newRemoteFixture(t)
	f.ok("context", "new", "work", "--remote", f.srv.URL)
	require.NoError(t, os.Chmod(creds.Open(f.paths, nil).Path(), 0o644))
	e := f.fails(ExitError, "list", "--context", "work")
	assert.Contains(t, e["message"], "chmod 600")
}
