package ui

import (
	"context"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/relloyd/todotil/internal/config"
	"github.com/relloyd/todotil/internal/creds"
	"github.com/relloyd/todotil/internal/serve"
	"github.com/relloyd/todotil/remote"
	"github.com/relloyd/todotil/remote/server"
)

// TestOpenRemoteSignedOut checks that the TUI opens a remote context whose
// sign-in is missing, read-only from its mirror with a badge, rather than
// refusing to start.
func TestOpenRemoteSignedOut(t *testing.T) {
	dir := t.TempDir()
	tokens, err := serve.OpenTokenFile(filepath.Join(dir, "tokens"))
	require.NoError(t, err)
	tok, err := tokens.NewToken("laptop", false)
	require.NoError(t, err)
	st, err := serve.OpenFileStore(filepath.Join(dir, "data"))
	require.NoError(t, err)
	srv := httptest.NewServer(server.New(server.Config{Store: st, Auth: tokens, PollEvery: 50 * time.Millisecond, Logf: t.Logf}))
	t.Cleanup(func() { srv.Close(); _ = st.Close() })
	api := srv.URL + "/v1/"
	cx, err := (&remote.Client{API: api, Token: tok}).CreateContext(context.Background(), "Work", "")
	require.NoError(t, err)

	home := config.Paths{Home: filepath.Join(dir, "home")}
	t.Setenv(creds.KeychainEnv, "off")
	var work config.Context
	_, err = config.UpdateContexts(home, func(cs *config.Contexts) error {
		work, err = cs.AddRemote("work", api, cx.ID)
		return err
	})
	require.NoError(t, err)

	o, err := Open(home, work, config.DefaultSettings())
	require.NoError(t, err, "no sign-in doesn't stop the app")
	require.NotNil(t, o.Remote)
	assert.False(t, o.Remote.Status().Online)
	require.NotEmpty(t, o.Warnings)
	assert.Contains(t, o.Warnings[0], "todotil login")

	m := New(Deps{Service: o.Service, Log: o.Log, Remote: o.Remote, Paths: home.For(work), Context: "work",
		Settings: config.DefaultSettings(), Keys: config.DefaultKeyMap(), Palette: config.Themes[config.DefaultThemeName]})
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	assert.Contains(t, ansi.Strip(m.View().Content), "signed out: read-only")
}
