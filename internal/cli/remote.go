package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/relloyd/todotil/internal/config"
	"github.com/relloyd/todotil/internal/creds"
	"github.com/relloyd/todotil/internal/remotelog"
	"github.com/relloyd/todotil/remote"
)

// signInTimeout bounds discovery and the other one-off calls these commands
// make.
const signInTimeout = 15 * time.Second

func (c *ctx) creds() *creds.Store { return creds.Open(c.env.Paths, c.env.Getenv) }

// serverClient returns a client for a server the user signed in to, named
// by host or URL.
func (c *ctx) serverClient(name string) (*remote.Client, creds.Server, error) {
	srv, tok, err := c.creds().Token(name)
	if err != nil {
		if errors.Is(err, creds.ErrNotSignedIn) {
			return nil, srv, &remotelog.SignInError{Server: name, Err: err}
		}
		return nil, srv, err
	}
	return &remote.Client{API: srv.API, Token: tok, UserAgent: "todotil"}, srv, nil
}

// runLogin signs in to a server: with the device flow, or with a token read
// from stdin.
func runLogin(c *ctx, args []string) error {
	f := newFlags("login", false)
	tokenStdin := f.Bool("token-stdin", false, "read a token from stdin instead of signing in in a browser")
	name := f.String("name", "", "what to call this device on the server (default: the host name)")
	pos, err := f.parse(args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return usagef("usage: todotil login SERVER [--token-stdin] [--name DEVICE]")
	}
	ctx, cancel := context.WithTimeout(c.bg(), signInTimeout)
	defer cancel()
	d, base, err := remote.Discover(ctx, nil, pos[0])
	if err != nil {
		return remotelog.Classify(pos[0], err)
	}
	server := base.Host

	var tok string
	if *tokenStdin {
		line, err := bufio.NewReader(c.env.Stdin).ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		tok = strings.TrimSpace(line)
		if tok == "" {
			return usagef("login: --token-stdin read no token")
		}
	} else {
		if d.SignIn == nil {
			return fmt.Errorf("%s has no browser sign-in: create a token on the server and pass it with `todotil login %s --token-stdin`", server, pos[0])
		}
		device := *name
		if device == "" {
			device, _ = os.Hostname()
		}
		if tok, err = c.deviceFlow(d.SignIn, device); err != nil {
			return remotelog.Classify(server, err)
		}
	}

	cl := &remote.Client{API: d.API, Token: tok, UserAgent: "todotil"}
	ctx2, cancel2 := context.WithTimeout(c.bg(), signInTimeout)
	defer cancel2()
	who, err := cl.WhoAmI(ctx2)
	if err != nil {
		return remotelog.Classify(server, err)
	}
	user := who.User.Name
	if user == "" {
		user = who.User.ID
	}
	inKeychain, err := c.creds().Save(creds.Server{API: d.API, User: user, Device: who.Device.Name}, tok)
	if err != nil {
		return err
	}
	where := "the keychain"
	if !inKeychain {
		where = c.creds().Path()
	}
	return c.done(map[string]any{"server": server, "api": d.API, "user": user, "device": who.Device.Name, "keychain": inKeychain},
		fmt.Sprintf("Signed in to %s as %s (device %s); the token is in %s.\n"+
			"See its contexts with `todotil context list --remote %s`, then add one with\n"+
			"`todotil context new NAME --remote %s [--id ID]`.", server, user, who.Device.Name, where, server, server))
}

// deviceFlow runs an RFC 8628 sign-in: it shows where to approve this
// device and waits.
func (c *ctx) deviceFlow(si *remote.SignIn, device string) (string, error) {
	ctx, cancel := context.WithTimeout(c.bg(), signInTimeout)
	dc, err := remote.StartDevice(ctx, nil, si.DeviceAuthorization, device)
	cancel()
	if err != nil {
		return "", err
	}
	open := dc.VerificationURIComplete
	if open == "" {
		open = dc.VerificationURI
	}
	fmt.Fprintf(c.env.Stderr, "To sign in, open %s\nand check that it shows the code %s. Waiting…\n", open, dc.UserCode)
	interval := time.Duration(max(dc.Interval, 1)) * time.Second
	deadline := time.Now().Add(time.Duration(max(dc.ExpiresIn, 60)) * time.Second)
	for time.Now().Before(deadline) {
		select {
		case <-c.bg().Done():
			return "", c.bg().Err()
		case <-time.After(interval):
		}
		ctx, cancel := context.WithTimeout(c.bg(), signInTimeout)
		t, err := remote.PollDevice(ctx, nil, si.Token, dc.DeviceCode)
		cancel()
		var oe *remote.OAuthError
		switch {
		case err == nil:
			return t.AccessToken, nil
		case errors.As(err, &oe) && oe.Code == remote.OAuthPending:
		case errors.As(err, &oe) && oe.Code == remote.OAuthSlowDown:
			interval += 5 * time.Second
		case errors.As(err, &oe) && oe.Code == remote.OAuthDenied:
			return "", errors.New("the sign-in was denied")
		default:
			return "", err
		}
	}
	return "", errors.New("the sign-in code expired: run `todotil login` again")
}

// runLogout revokes the token on the server, then forgets it.
func runLogout(c *ctx, args []string) error {
	f := newFlags("logout", false)
	pos, err := f.parse(args)
	if err != nil {
		return err
	}
	list, err := c.creds().List()
	if err != nil {
		return err
	}
	var name string
	switch {
	case len(pos) == 1:
		name = pos[0]
	case len(pos) == 0 && len(list) == 1:
		name = list[0].API
	case len(pos) == 0 && len(list) == 0:
		return errors.New("not signed in to any server")
	default:
		return usagef("usage: todotil logout SERVER (signed in to %d servers)", len(list))
	}
	// Only a sign-out the server accepted, or a 401 (the token is already
	// dead), counts as revoked. Anything else leaves the token live there.
	revoked, outcome := false, ""
	if cl, _, err := c.serverClient(name); err != nil {
		outcome = fmt.Sprintf("not revoked on the server, because it couldn't be read here (%v): revoke it there", err)
	} else {
		ctx, cancel := context.WithTimeout(c.bg(), signInTimeout)
		err := cl.SignOut(ctx)
		cancel()
		var re *remote.Error
		if err == nil || (errors.As(err, &re) && re.Status == http.StatusUnauthorized) {
			revoked, outcome = true, "revoked on the server"
		} else {
			outcome = fmt.Sprintf("not revoked on the server (%v): revoke it there", err)
		}
	}
	gone, err := c.creds().Remove(name)
	if err != nil {
		return err
	}
	return c.done(map[string]any{"server": gone.Host(), "revoked": revoked},
		fmt.Sprintf("Signed out of %s; the token was %s.", gone.Host(), outcome))
}

// runStatus describes the context in use and every sign-in.
func runStatus(c *ctx, args []string) error {
	f := newFlags("status", false)
	pos, err := f.parse(args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return usagef("status: unexpected argument %q", pos[0])
	}
	cx, paths, err := c.contextPaths()
	if err != nil {
		return err
	}
	type serverJSON struct {
		Server  string `json:"server"`
		API     string `json:"api"`
		User    string `json:"user,omitempty"`
		Device  string `json:"device,omitempty"`
		Online  bool   `json:"online"`
		Latency string `json:"latency,omitempty"`
		Error   string `json:"error,omitempty"`
	}
	var out struct {
		Context string       `json:"context"`
		Backend string       `json:"backend"`
		Path    string       `json:"path"`
		Remote  string       `json:"remote_id,omitempty"`
		Head    *uint64      `json:"head,omitempty"`
		Format  int          `json:"format,omitempty"`
		Servers []serverJSON `json:"servers"`
	}
	out.Context, out.Backend, out.Path = cx.Name, "local", paths.Data()
	if cx.IsRemote() {
		out.Backend, out.Path, out.Remote = creds.Server{API: cx.Remote}.Host(), paths.Mirror(), cx.RemoteID
	}
	list, err := c.creds().List()
	if err != nil {
		return err
	}
	out.Servers = []serverJSON{}
	for _, s := range list {
		sj := serverJSON{Server: s.Host(), API: s.API, User: s.User, Device: s.Device}
		cl, _, err := c.serverClient(s.API)
		if err == nil {
			ctx, cancel := context.WithTimeout(c.bg(), remotelog.Timeout)
			start := time.Now()
			_, err = cl.WhoAmI(ctx)
			cancel()
			sj.Latency = time.Since(start).Round(time.Millisecond).String()
			if err == nil && cx.IsRemote() && s.API == cx.Remote {
				ctx, cancel := context.WithTimeout(c.bg(), remotelog.Timeout)
				var rc remote.Context
				if rc, err = cl.Context(ctx, cx.RemoteID); err == nil {
					out.Head, out.Format = &rc.Head, rc.Format
				}
				cancel()
			}
		}
		sj.Online = err == nil
		if err != nil {
			sj.Error, sj.Latency = remotelog.Classify(s.Host(), err).Error(), ""
		}
		out.Servers = append(out.Servers, sj)
	}
	return c.print(out, func(w io.Writer) {
		fmt.Fprintf(w, "Context %s: %s, %s\n", out.Context, backendText(cx), out.Path)
		if out.Head != nil {
			fmt.Fprintf(w, "  %d transaction(s) on the server, format %d\n", *out.Head, out.Format)
		}
		if len(out.Servers) == 0 {
			fmt.Fprintln(w, "Not signed in to any server.")
		}
		for _, s := range out.Servers {
			state := "online, " + s.Latency
			if !s.Online {
				state = s.Error
			}
			fmt.Fprintf(w, "Server %s: %s on device %s; %s\n", s.Server, s.User, s.Device, state)
		}
	})
}

func backendText(cx config.Context) string {
	if !cx.IsRemote() {
		return "local"
	}
	return fmt.Sprintf("on %s as %s", creds.Server{API: cx.Remote}.Host(), cx.RemoteID)
}

// addRemoteContext registers a context held by a server: an existing one
// (id set) or a new one created there.
func (c *ctx) addRemoteContext(name, server, id string) error {
	if err := config.ValidContextName(name); err != nil {
		return err
	}
	cl, srv, err := c.serverClient(server)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(c.bg(), signInTimeout)
	defer cancel()
	var rc remote.Context
	if id != "" {
		rc, err = cl.Context(ctx, id)
	} else {
		if cs, lerr := config.LoadContexts(c.env.Paths); lerr == nil {
			if _, ferr := cs.Find(name); ferr == nil {
				return fmt.Errorf("context %q already exists", name)
			}
		}
		rc, err = cl.CreateContext(ctx, name, "")
	}
	if err != nil {
		return remotelog.Classify(srv.Host(), err)
	}
	var added config.Context
	if _, err := config.UpdateContexts(c.env.Paths, func(cs *config.Contexts) error {
		var err error
		added, err = cs.AddRemote(name, srv.API, rc.ID)
		return err
	}); err != nil {
		return err
	}
	verb := "Created"
	if id != "" {
		verb = "Added"
	}
	return c.done(map[string]any{"created": added.Name, "server": srv.Host(), "remote_id": rc.ID, "dir": added.Dir},
		fmt.Sprintf("%s context %s, kept on %s as %s. Switch to it with C in the app, or pass --context %s.",
			verb, added.Name, srv.Host(), rc.ID, added.Name))
}

// listRemoteContexts lists the contexts a server holds for this sign-in,
// and which of them this machine has added.
func (c *ctx) listRemoteContexts(server string) error {
	cl, srv, err := c.serverClient(server)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(c.bg(), signInTimeout)
	defer cancel()
	list, err := cl.Contexts(ctx)
	if err != nil {
		return remotelog.Classify(srv.Host(), err)
	}
	local := map[string]string{}
	if cs, err := config.LoadContexts(c.env.Paths); err == nil {
		for _, cx := range cs.List {
			if cx.Remote == srv.API {
				local[cx.RemoteID] = cx.Name
			}
		}
	}
	type entry struct {
		remote.Context
		Local string `json:"local,omitempty"`
	}
	out := struct {
		Server   string  `json:"server"`
		Contexts []entry `json:"contexts"`
	}{Server: srv.Host(), Contexts: []entry{}}
	for _, rc := range list {
		out.Contexts = append(out.Contexts, entry{rc, local[rc.ID]})
	}
	return c.print(out, func(w io.Writer) {
		if len(list) == 0 {
			fmt.Fprintf(w, "%s holds no contexts yet: `todotil context new NAME --remote %s` creates one.\n", srv.Host(), srv.Host())
		}
		for _, e := range out.Contexts {
			note := "  (add it: todotil context new NAME --remote " + srv.Host() + " --id " + e.ID + ")"
			if e.Local != "" {
				note = "  (added here as " + e.Local + ")"
			}
			fmt.Fprintf(w, "%-20s %-24s %6d tx  %s%s\n", e.ID, e.Name, e.Head, e.Role, note)
		}
	})
}
