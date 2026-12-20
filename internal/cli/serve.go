package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/relloyd/todotil/internal/serve"
)

// runServe runs the reference server, or manages its tokens.
func runServe(c *ctx, args []string) error {
	if len(args) > 0 && args[0] == "token" {
		return runServeToken(c, args[1:])
	}
	f := newFlags("serve", false)
	serverHome := filepath.Join(c.env.Paths.Home, "server")
	listen := f.String("listen", "127.0.0.1:8484", "address to listen on")
	dir := f.String("dir", filepath.Join(serverHome, "data"), "data directory")
	tokens := f.String("tokens", filepath.Join(serverHome, "tokens"), "token file")
	api := f.String("api", "", "public API URL for discovery, such as https://todo.example.com/v1/ (default: from each request)")
	pos, err := f.parse(args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return usagef("serve: unexpected argument %q", pos[0])
	}
	ctx := c.env.Ctx
	if ctx == nil {
		var stop context.CancelFunc
		ctx, stop = signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
	}
	return serve.Run(ctx, serve.Options{
		Listen: *listen, Dir: *dir, Tokens: *tokens, API: *api,
		Name: "todotil-serve", Log: c.env.Stderr,
	})
}

func runServeToken(c *ctx, args []string) error {
	f := newFlags("serve token", false)
	tokens := f.String("tokens", filepath.Join(c.env.Paths.Home, "server", "tokens"), "token file")
	readOnly := f.Bool("read-only", false, "the token can read but not write")
	pos, err := f.parse(args)
	if err != nil {
		return err
	}
	if len(pos) == 0 {
		pos = []string{"list"}
	}
	if err := os.MkdirAll(filepath.Dir(*tokens), 0o700); err != nil {
		return err
	}
	tf, err := serve.OpenTokenFile(*tokens)
	if err != nil {
		return err
	}
	switch {
	case pos[0] == "new" && len(pos) == 2:
		tok, err := tf.NewToken(pos[1], *readOnly)
		if err != nil {
			return err
		}
		// The token alone goes to stdout, so `… | todotil login --token-stdin`
		// and `tok=$(…)` work; the advice goes to stderr.
		return c.print(map[string]any{"name": pos[1], "token": tok}, func(w io.Writer) {
			fmt.Fprintf(c.env.Stderr, "Token %s, shown once (only its hash is kept in %s).\n", pos[1], *tokens)
			fmt.Fprintln(c.env.Stderr, "Sign in with it on another machine: todotil login <server> --token-stdin")
			fmt.Fprintln(w, tok)
		})
	case pos[0] == "list" && len(pos) == 1:
		list, err := tf.List()
		if err != nil {
			return err
		}
		return c.print(map[string]any{"tokens": list}, func(w io.Writer) {
			if len(list) == 0 {
				fmt.Fprintln(w, "No tokens. Create one with `todotil serve token new NAME`.")
			}
			for _, t := range list {
				fmt.Fprintf(w, "%s  %s\n", t.Name, strings.Join(t.Scopes, ","))
			}
		})
	case pos[0] == "rm" && len(pos) == 2:
		if err := tf.RemoveToken(pos[1]); err != nil {
			return err
		}
		return c.done(map[string]any{"removed": pos[1]}, "Removed token "+pos[1]+".")
	}
	return usagef("usage: todotil serve token [list | new NAME [--read-only] | rm NAME] [--tokens FILE]")
}
