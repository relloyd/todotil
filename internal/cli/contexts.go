package cli

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/relloyd/todotil/internal/boards"
	"github.com/relloyd/todotil/internal/config"
	"github.com/relloyd/todotil/internal/creds"
	"github.com/relloyd/todotil/internal/remotelog"
	"github.com/relloyd/todotil/internal/store"
	"github.com/relloyd/todotil/internal/termtext"
	"github.com/relloyd/todotil/remote"
	"github.com/relloyd/todotil/todo"
)

type contextJSON struct {
	Name    string `json:"name"`
	Dir     string `json:"dir"`
	Path    string `json:"path"`
	Default bool   `json:"default"`
	// Server and RemoteID are set for a context a server holds.
	Server   string `json:"server,omitempty"`
	RemoteID string `json:"remote_id,omitempty"`
}

func runContext(c *ctx, args []string) error {
	f := newFlags("context", false)
	server := f.String("remote", "", "a server you signed in to with `todotil login`")
	id := f.String("id", "", "with new --remote: add the server's existing context with this ID")
	pos, err := f.parse(args)
	if err != nil {
		return err
	}
	if len(pos) == 0 {
		pos = []string{"list"}
	}
	want := func(n int, usage string) error {
		if len(pos) != n+1 {
			return usagef("usage: todotil context %s", usage)
		}
		return nil
	}
	home := c.env.Paths
	switch pos[0] {
	case "list", "ls":
		if err := want(0, "list [--remote SERVER]"); err != nil {
			return err
		}
		if *server != "" {
			return c.listRemoteContexts(*server)
		}
		return c.listContexts()
	case "new", "add":
		if err := want(1, "new NAME [--remote SERVER [--id ID]]"); err != nil {
			return err
		}
		if *server != "" {
			return c.addRemoteContext(pos[1], *server, *id)
		}
		if *id != "" {
			return usagef("context new: --id needs --remote")
		}
		var added config.Context
		if _, err := config.UpdateContexts(home, func(cs *config.Contexts) error {
			var err error
			added, err = cs.Add(pos[1])
			return err
		}); err != nil {
			return err
		}
		return c.done(map[string]any{"created": added.Name, "dir": added.Dir},
			fmt.Sprintf("Created context %s in %s. Switch to it with C in the app, or pass --context %s.",
				added.Name, home.For(added).Root, added.Name))
	case "rename", "mv":
		if err := want(2, "rename OLD NEW"); err != nil {
			return err
		}
		if _, err := config.UpdateContexts(home, func(cs *config.Contexts) error { return cs.Rename(pos[1], pos[2]) }); err != nil {
			return err
		}
		return c.done(map[string]any{"renamed": pos[1], "to": pos[2]},
			fmt.Sprintf("Renamed context %s to %s. Its data stays where it was.", pos[1], pos[2]))
	case "default":
		if err := want(1, "default NAME"); err != nil {
			return err
		}
		if _, err := config.UpdateContexts(home, func(cs *config.Contexts) error { return cs.SetDefault(pos[1]) }); err != nil {
			return err
		}
		return c.done(map[string]any{"default": pos[1]},
			fmt.Sprintf("%s is now the default context for the CLI and agents.", pos[1]))
	case "rm", "remove":
		if err := want(1, "rm NAME"); err != nil {
			return err
		}
		var removed config.Context
		if _, err := config.UpdateContexts(home, func(cs *config.Contexts) error {
			var err error
			removed, err = cs.Remove(pos[1])
			return err
		}); err != nil {
			return err
		}
		root := home.For(removed).Root
		back := fmt.Sprintf("`todotil context new %s` brings them back.", removed.Name)
		if removed.Dir != "contexts/"+removed.Name {
			// Renamed: a new context of that name would get another directory.
			back = fmt.Sprintf("to bring them back, add a [[context]] with name = %q and dir = %q to %s.",
				removed.Name, removed.Dir, home.Contexts())
		}
		return c.done(map[string]any{"removed": removed.Name, "path": root},
			fmt.Sprintf("Removed context %s. Its files are still in %s; %s", removed.Name, root, back))
	}
	return usagef("context: unknown subcommand %q (list, new, rename, default, rm)", pos[0])
}

func (c *ctx) listContexts() error {
	cs, err := config.LoadContexts(c.env.Paths)
	if err != nil {
		return err
	}
	cur, err := cs.Resolve(c.context)
	if err != nil {
		return err
	}
	var out struct {
		Default  string        `json:"default"`
		Current  string        `json:"current"`
		Contexts []contextJSON `json:"contexts"`
	}
	out.Default, out.Current = cs.Default, cur.Name
	for _, cx := range cs.List {
		j := contextJSON{Name: cx.Name, Dir: cx.Dir, Path: c.env.Paths.For(cx).Root, Default: cx.Name == cs.Default}
		if cx.IsRemote() {
			j.Server, j.RemoteID = creds.Server{API: cx.Remote}.Host(), cx.RemoteID
		}
		out.Contexts = append(out.Contexts, j)
	}
	return c.print(out, func(w io.Writer) {
		width := 0
		for _, cx := range out.Contexts {
			width = max(width, len(cx.Name))
		}
		for _, cx := range out.Contexts {
			mark, note := " ", ""
			if cx.Name == out.Current {
				mark = "*"
			}
			if cx.Default {
				note = "  (default)"
			}
			where := cx.Path
			if cx.Server != "" {
				where = cx.Server + " (" + cx.RemoteID + ")"
			}
			fmt.Fprintf(w, "%s %-*s  %s%s\n", mark, width, cx.Name, where, note)
		}
	})
}

// done prints a JSON result or a sentence.
func (c *ctx) done(v any, text string) error {
	return c.print(v, func(w io.Writer) { fmt.Fprintln(w, text) })
}

// runExport writes the context's board as events, one per line: a meta line
// with the format version, a put for every item and a link for every cached
// title. `todotil import` reads it back.
func runExport(c *ctx, args []string) error {
	f := newFlags("export", false)
	pos, err := f.parse(args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return usagef("export: unexpected argument %q (redirect stdout to a file)", pos[0])
	}
	if err := c.open(""); err != nil {
		return err
	}
	b := c.svc.Board()
	now := c.now()
	enc := json.NewEncoder(termtext.JSONWriter{W: c.env.Stdout})
	if err := enc.Encode(todo.Event{Time: now, Op: todo.OpMeta, Version: store.FormatVersion}); err != nil {
		return err
	}
	for _, it := range b.All() {
		if err := enc.Encode(todo.Event{Time: now, Op: todo.OpPut, By: b.LastActor(it.ID), Item: it}); err != nil {
			return err
		}
	}
	links := b.Links()
	for _, u := range slices.Sorted(maps.Keys(links)) {
		if err := enc.Encode(todo.Event{Time: now, Op: todo.OpLink, URL: u, Title: links[u]}); err != nil {
			return err
		}
	}
	return nil
}

// runImport loads events into an empty context as one transaction.
func runImport(c *ctx, args []string) error {
	f := newFlags("import", false)
	pos, err := f.parse(args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return usagef("import: expected one file (or - for stdin)")
	}
	r := c.env.Stdin
	if pos[0] != "-" {
		fh, err := os.Open(pos[0])
		if err != nil {
			return err
		}
		defer fh.Close()
		r = fh
	}
	events, err := readEvents(r, pos[0])
	if err != nil {
		return err
	}
	cx, paths, err := c.contextPaths()
	if err != nil {
		return err
	}
	if cx.IsRemote() {
		return c.importRemote(cx, events)
	}
	log, loaded, err := store.Open(paths.Data())
	if err != nil {
		return err
	}
	defer log.Close()
	b := todo.NewBoard()
	for _, e := range loaded.Events {
		b.Replay(e)
	}
	err = log.Update(func(foreign []todo.Event) ([]todo.Event, error) {
		for _, e := range foreign {
			b.Replay(e)
		}
		if b.Len() > 0 {
			return nil, fmt.Errorf("context %s already has %d items: import only into an empty context (see `todotil context new`)", cx.Name, b.Len())
		}
		tx := b.LastTx() + 1
		for i := range events {
			events[i].Tx = tx
		}
		return events, nil
	})
	if err != nil {
		return err
	}
	got := todo.NewBoard()
	for _, e := range events {
		got.Replay(e)
	}
	n, links := got.Len(), len(got.Links())
	return c.done(map[string]any{"context": cx.Name, "items": n, "links": links},
		fmt.Sprintf("Imported %d items and %d link titles into %s.", n, links, cx.Name))
}

// importRemote loads events into an empty remote context, as the server's
// one import transaction.
func (c *ctx) importRemote(cx config.Context, events []todo.Event) error {
	cl, err := boards.Client(c.env.Paths, cx.Remote, c.env.Getenv)
	if err != nil {
		return err
	}
	server := creds.Server{API: cx.Remote}.Host()
	ctx, cancel := context.WithTimeout(c.bg(), 2*time.Minute)
	defer cancel()
	res, err := cl.Import(ctx, cx.RemoteID, newKey(), events)
	if remote.IsCode(err, remote.CodeConflict) {
		return fmt.Errorf("context %s already has items on %s: import only into an empty context (see `todotil context new`)", cx.Name, server)
	}
	if err != nil {
		return remotelog.Classify(server, err)
	}
	links := 0
	for _, e := range events {
		if e.Op == todo.OpLink {
			links++
		}
	}
	return c.done(map[string]any{"context": cx.Name, "items": res.Items, "links": links, "seq": res.Seq},
		fmt.Sprintf("Imported %d items and %d link titles into %s on %s.", res.Items, links, cx.Name, server))
}

// newKey is an idempotency key.
func newKey() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// readEvents parses an export (or a data file) and checks every line.
func readEvents(r io.Reader, name string) ([]todo.Event, error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64<<10), 16<<20)
	var events []todo.Event
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		where := fmt.Sprintf("%s:%d", filepath.Base(name), n)
		var e todo.Event
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			return nil, fmt.Errorf("%s: %w", where, err)
		}
		switch e.Op {
		case todo.OpMeta:
			if e.Version > store.FormatVersion {
				return nil, fmt.Errorf("%s: written by a newer todotil (format %d, this one reads up to %d): upgrade first", where, e.Version, store.FormatVersion)
			}
			continue
		case todo.OpPut:
			if e.Item == nil || e.Item.ID == "" {
				return nil, fmt.Errorf("%s: put without an item ID", where)
			}
		case todo.OpDel:
			if e.ID == "" {
				return nil, fmt.Errorf("%s: del without an ID", where)
			}
		case todo.OpLink:
			if e.URL == "" {
				return nil, fmt.Errorf("%s: link without a URL", where)
			}
		default:
			return nil, fmt.Errorf("%s: unknown op %q", where, e.Op)
		}
		events = append(events, e)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if len(events) == 0 {
		return nil, errors.New("nothing to import")
	}
	return events, nil
}
