// Package boards opens a context's event log, local or remote, so the CLI
// and the TUI choose between them the same way.
package boards

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/relloyd/todotil/internal/config"
	"github.com/relloyd/todotil/internal/creds"
	"github.com/relloyd/todotil/internal/remotelog"
	"github.com/relloyd/todotil/internal/store"
	"github.com/relloyd/todotil/remote"
	"github.com/relloyd/todotil/todo"
)

// Opened is a context's log and what it held.
type Opened struct {
	// Log is what a todo.Service writes through.
	Log todo.Log
	// Events rebuild the board.
	Events []todo.Event
	// Store is the local file log: the data itself for a local context,
	// the mirror for a remote one. Backups and exports read it.
	Store *store.Log
	// Remote is set for a remote context.
	Remote *remotelog.Log
	// Skipped counts unreadable lines in a local log.
	Skipped int
	// Warning is set when a lenient open couldn't read the sign-in.
	Warning string
}

// Options adjust Open.
type Options struct {
	// Getenv reads the environment (for creds.KeychainEnv); may be nil.
	Getenv func(string) string
	// Timeout overrides remotelog.Timeout.
	Timeout time.Duration
	// Lenient opens a remote context read-only from its mirror when its
	// sign-in is missing or refused, or the server refuses the context
	// (see remotelog.Options.Lenient), rather than failing.
	Lenient bool
}

// Open opens context cx under home.
func Open(ctx context.Context, home config.Paths, cx config.Context, o Options) (Opened, error) {
	p := home.For(cx)
	if !cx.IsRemote() {
		log, loaded, err := store.Open(p.Data())
		if err != nil {
			return Opened{}, err
		}
		return Opened{Log: log, Events: loaded.Events, Store: log, Skipped: loaded.Skipped}, nil
	}
	var warning string
	c, err := Client(home, cx.Remote, o.Getenv)
	if err != nil {
		if !o.Lenient {
			return Opened{}, err
		}
		// Without a token the server answers 401, so the log opens
		// signed out, read-only.
		c = &remote.Client{API: cx.Remote, UserAgent: "todotil"}
		if !errors.Is(err, creds.ErrNotSignedIn) {
			warning = err.Error()
		}
	}
	l, events, err := remotelog.Open(ctx, remotelog.Options{Client: c, Context: cx.RemoteID, Mirror: p.Mirror(),
		Timeout: o.Timeout, Lenient: o.Lenient})
	if err != nil {
		return Opened{}, fmt.Errorf("context %s: %w", cx.Name, err)
	}
	return Opened{Log: l, Events: events, Store: l.Mirror(), Remote: l, Warning: warning}, nil
}

// Client returns a client for a server, signed in with its saved token.
// A missing sign-in is a *remotelog.SignInError; other problems reading
// the sign-ins (a malformed or too open credentials.toml) are returned as
// they are, since `todotil login` wouldn't fix them.
func Client(home config.Paths, api string, getenv func(string) string) (*remote.Client, error) {
	_, tok, err := creds.Open(home, getenv).Token(api)
	if errors.Is(err, creds.ErrNotSignedIn) {
		return nil, &remotelog.SignInError{Server: hostOf(api), Err: err}
	}
	if err != nil {
		return nil, err
	}
	return &remote.Client{API: api, Token: tok, UserAgent: "todotil"}, nil
}

func hostOf(api string) string {
	return creds.Server{API: api}.Host()
}
