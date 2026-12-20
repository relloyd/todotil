package serve

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"

	"github.com/relloyd/todotil/remote/server"
)

// Options configures Run.
type Options struct {
	Listen string // address to listen on, such as 127.0.0.1:8484
	Dir    string // data directory
	Tokens string // token file
	API    string // public API URL for discovery; empty derives it per request
	Name   string // server name in discovery
	Log    io.Writer
	// Ready, if set, receives the listening address once the server is up.
	Ready func(addr string)
}

// Run serves until ctx is cancelled, then drains for up to 10 seconds.
func Run(ctx context.Context, o Options) error {
	store, err := OpenFileStore(o.Dir)
	if err != nil {
		return err
	}
	defer store.Close()
	tokens, err := OpenTokenFile(o.Tokens)
	if err != nil {
		return err
	}
	if list, err := tokens.List(); err == nil && len(list) == 0 {
		fmt.Fprintf(o.Log, "todotil serve: no tokens in %s yet: create one with `todotil serve token new NAME`\n", o.Tokens)
	}
	h := server.New(server.Config{
		Store: store, Auth: tokens, API: o.API, Name: o.Name,
		Logf: func(format string, args ...any) { fmt.Fprintf(o.Log, format+"\n", args...) },
	})
	ln, err := net.Listen("tcp", o.Listen)
	if err != nil {
		return err
	}
	srv := &http.Server{
		Handler:           h,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
		// No WriteTimeout: long polls hold requests for up to 30s.
	}
	srv.RegisterOnShutdown(h.Stop) // answer long polls now, not in 30s
	fmt.Fprintf(o.Log, "todotil serve: listening on http://%s (data in %s)\n", ln.Addr(), o.Dir)
	if o.Ready != nil {
		o.Ready(ln.Addr().String())
	}
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err = srv.Shutdown(sctx)
	if serr := <-errc; !errors.Is(serr, http.ErrServerClosed) && err == nil {
		err = serr
	}
	return err
}
