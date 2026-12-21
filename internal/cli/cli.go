// Package cli implements the todotil subcommands that agents and scripts
// use alongside the TUI.
package cli

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"slices"
	"strings"
	"time"

	"github.com/relloyd/todotil/internal/boards"
	"github.com/relloyd/todotil/internal/config"
	"github.com/relloyd/todotil/internal/remotelog"
	"github.com/relloyd/todotil/internal/termtext"
	"github.com/relloyd/todotil/todo"
)

// Exit codes. They are part of the documented interface for agents.
const (
	ExitOK           = 0
	ExitError        = 1
	ExitUsage        = 2
	ExitClaimed      = 3
	ExitNotFound     = 4
	ExitOpenChildren = 5
	ExitClaimEnded   = 6
	ExitNotClaimable = 7
	ExitSignIn       = 8
	ExitOffline      = 9
)

// AgentEnv is the environment variable read when --as is not given.
const AgentEnv = "TODOTIL_AGENT"

// Env is what a command needs from the outside world.
type Env struct {
	// Paths has the app home. The context's own paths are resolved from it.
	Paths config.Paths
	// Context names the context to use (the global --context flag). Empty
	// means a --context flag after the command, then $TODOTIL_CONTEXT, then
	// the default context.
	Context string
	Stdin   io.Reader
	Stdout  io.Writer
	Stderr  io.Writer
	Getenv  func(string) string
	// Now overrides the clock in tests.
	Now func() time.Time
	// Ctx stops long-running commands (serve); nil means on SIGINT or SIGTERM.
	Ctx context.Context
}

type command struct {
	name    string
	summary string
	run     func(c *ctx, args []string) error
}

var commands []command

func init() {
	commands = []command{
		{"list", "list [--list now|next|later] [--json]", runList},
		{"show", "show <item-id|claim-id> [--json]", runShow},
		{"claim", "claim <position|item-id|next> --as NAME [--list L] [--steal] [--json]", runClaim},
		{"done", "done <claim-id> [--cascade] [--note TEXT] [--json]", runDone},
		{"release", "release <claim-id> [--reason TEXT] [--json]", runRelease},
		{"note", "note <claim-id> TEXT [--json]", runNote},
		{"add", "add TEXT --as NAME [--parent ITEM-ID | --under CLAIM-ID] [--list L] [--json]", runAdd},
		{"context", "context [list | new NAME | rename OLD NEW | default NAME | rm NAME] [--json]\n" +
			"  todotil context list --remote SERVER   (the contexts a server holds)\n" +
			"  todotil context new NAME --remote SERVER [--id ID]   (create one there, or add an existing one)", runContext},
		{"export", "export > FILE.jsonl   (every item and cached link title, one event per line)", runExport},
		{"import", "import FILE.jsonl|-  (into an empty context) [--json]", runImport},
		{"login", "login SERVER [--token-stdin] [--name DEVICE]   (sign in to a sync server)", runLogin},
		{"logout", "logout [SERVER]   (revoke this machine's token and forget it)", runLogout},
		{"status", "status [--json]   (the context in use, and each server's sign-in)", runStatus},
		{"serve", "serve [--listen ADDR] [--dir DIR] [--tokens FILE] [--api URL]   (reference server; see docs/design/remote-protocol.md)\n" +
			"  todotil serve token [list | new NAME [--read-only] | rm NAME]", runServe},
		{"help", "help [agents]", runHelp},
	}
}

// IsCommand reports whether name is a subcommand.
func IsCommand(name string) bool {
	return slices.ContainsFunc(commands, func(c command) bool { return c.name == name })
}

// ctx carries per-invocation state.
type ctx struct {
	env    Env
	json   bool
	svc    *todo.Service
	shorts map[string]string
	// context is the context requested for this invocation ("" = default).
	context string
}

// usageError marks bad arguments (exit 2).
type usageError struct{ msg string }

func (e usageError) Error() string { return e.msg }

func usagef(format string, a ...any) error { return usageError{fmt.Sprintf(format, a...)} }

// Run executes args (without the program name) and returns the exit code.
func Run(env Env, args []string) int {
	// Everything on stderr is for people, and can quote item titles, agent
	// names or a server's error message.
	env.Stderr = termtext.NewWriter(env.Stderr)
	c := &ctx{env: env}
	flagArgs := args
	if i := slices.Index(args, "--"); i >= 0 {
		flagArgs = args[:i]
	}
	c.json = slices.Contains(flagArgs, "--json") || slices.Contains(flagArgs, "-json")
	args, name, err := extractContext(args)
	if err != nil {
		return c.report(err)
	}
	c.context = cmp.Or(name, env.Context)
	if c.context == "" && env.Getenv != nil {
		c.context = strings.TrimSpace(env.Getenv(config.ContextEnv))
	}
	if len(args) == 0 {
		return c.report(usagef("missing command"))
	}
	i := slices.IndexFunc(commands, func(cmd command) bool { return cmd.name == args[0] })
	if i < 0 {
		return c.report(usagef("unknown command %q", args[0]))
	}
	return c.report(commands[i].run(c, args[1:]))
}

// extractContext removes a --context flag from args, wherever it appears
// before "--", so every command accepts it after the command name too.
func extractContext(args []string) ([]string, string, error) {
	var out []string
	name := ""
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			out = append(out, args[i:]...)
			break
		}
		switch {
		case a == "--context" || a == "-context":
			if i+1 >= len(args) {
				return nil, "", usagef("--context needs a context name")
			}
			name = args[i+1]
			i++
		case strings.HasPrefix(a, "--context=") || strings.HasPrefix(a, "-context="):
			name = a[strings.Index(a, "=")+1:]
		default:
			out = append(out, a)
			continue
		}
		if name == "" {
			// Likely an unset variable: refuse rather than use another board.
			return nil, "", usagef("--context needs a context name")
		}
	}
	return out, name, nil
}

// contextPaths resolves the context for this invocation and returns its
// paths.
func (c *ctx) contextPaths() (config.Context, config.Paths, error) {
	cs, err := config.LoadContexts(c.env.Paths)
	if err != nil {
		return config.Context{}, config.Paths{}, err
	}
	cx, err := cs.Resolve(c.context)
	if err != nil {
		return config.Context{}, config.Paths{}, err
	}
	return cx, c.env.Paths.For(cx), nil
}

// open loads the context's data and returns a service acting as actor. A
// remote context whose server can't be reached opens from its mirror, with
// a warning; writes then fail with ExitOffline.
func (c *ctx) open(actor string) error {
	cx, _, err := c.contextPaths()
	if err != nil {
		return err
	}
	opened, err := boards.Open(c.bg(), c.env.Paths, cx, boards.Options{Getenv: c.env.Getenv})
	if err != nil {
		return err
	}
	if r := opened.Remote; r != nil {
		if st := r.Status(); !st.Online {
			fmt.Fprintf(c.env.Stderr, "todotil: warning: %v; showing the copy from the last sync\n", st.Err)
		}
	}
	b := todo.NewBoard()
	for _, e := range opened.Events {
		b.Replay(e)
	}
	c.svc = todo.NewService(b, opened.Log, 0)
	c.svc.Actor = actor
	if c.env.Now != nil {
		c.svc.Now = c.env.Now
	}
	return nil
}

// newItemsAtTop reports the user's "new items go to" setting, so agents add
// items where the user expects them. A missing config.toml means the
// default; unlike the TUI, the CLI never creates the file. An unreadable
// one also means the default, with a warning on stderr.
func (c *ctx) newItemsAtTop() bool {
	s, err := config.ReadSettings(c.env.Paths)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		fmt.Fprintf(c.env.Stderr, "todotil: warning: %v; using default settings\n", err)
	}
	return s.NewItemsAtTop
}

func (c *ctx) now() time.Time {
	if c.env.Now != nil {
		return c.env.Now()
	}
	return time.Now()
}

// flags is a flag set that allows flags after positional arguments and
// treats everything after "--" as positional.
type flags struct {
	*flag.FlagSet
	asName *string
	json   *bool
}

func newFlags(name string, withAs bool) *flags {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	f := &flags{FlagSet: fs, json: fs.Bool("json", false, "print JSON")}
	if withAs {
		f.asName = fs.String("as", "", "assignee name (default $"+AgentEnv+")")
	}
	return f
}

func (f *flags) parse(args []string) ([]string, error) {
	var rest []string
	if i := slices.Index(args, "--"); i >= 0 {
		args, rest = args[:i], args[i+1:]
	}
	var pos []string
	for {
		if err := f.Parse(args); err != nil {
			return nil, usagef("%s: %v", f.Name(), err)
		}
		args = f.Args()
		if len(args) == 0 {
			return append(pos, rest...), nil
		}
		pos = append(pos, args[0])
		args = args[1:]
	}
}

func (c *ctx) actor(f *flags) (string, error) {
	name := strings.TrimSpace(*f.asName)
	if name == "" && c.env.Getenv != nil {
		name = strings.TrimSpace(c.env.Getenv(AgentEnv))
	}
	if name == "" {
		return "", usagef("%s: an assignee is required: pass --as NAME or set $%s", f.Name(), AgentEnv)
	}
	return name, nil
}

func parseList(s string, allowJournal bool) (todo.State, error) {
	st, err := todo.ParseState(s)
	if err != nil || (st == todo.Journal && !allowJournal) {
		return "", usagef("--list must be now, next or later, got %q", s)
	}
	return st, nil
}

// print writes v as JSON, or text via the given function.
func (c *ctx) print(v any, text func(w io.Writer)) error {
	if c.json {
		enc := json.NewEncoder(termtext.JSONWriter{W: c.env.Stdout})
		enc.SetIndent("", "  ")
		return enc.Encode(v)
	}
	text(termtext.NewWriter(c.env.Stdout))
	return nil
}

// errorJSON is printed on stdout for failures in --json mode.
type errorJSON struct {
	Error struct {
		Code    string `json:"code"`
		Exit    int    `json:"exit"`
		Message string `json:"message"`
		Details any    `json:"details,omitempty"`
	} `json:"error"`
}

// classify maps an error to its exit code, a stable code name and details.
func classify(err error) (int, string, any) {
	var (
		ue    usageError
		ce    *todo.ClaimedError
		nc    *todo.NeedsConfirmError
		ended *todo.ClaimEndedError
	)
	switch {
	case errors.As(err, &ue), errors.Is(err, todo.ErrNoAssignee), errors.Is(err, todo.ErrEmpty):
		return ExitUsage, "usage", nil
	case errors.Is(err, config.ErrUnknownContext):
		return ExitUsage, "unknown_context", nil
	case errors.Is(err, todo.ErrAmbiguous):
		return ExitUsage, "ambiguous_id", nil
	case errors.As(err, &ce):
		return ExitClaimed, "claimed", map[string]any{
			"item": ref(ce.Item), "assignee": ce.Claim.Assignee, "claim_id": ce.Claim.ID, "claimed_at": ce.Claim.At,
		}
	case errors.Is(err, todo.ErrNotFound):
		return ExitNotFound, "not_found", nil
	case errors.As(err, &nc):
		kids := make([]refJSON, len(nc.Children))
		for i, k := range nc.Children {
			kids[i] = ref(k)
		}
		return ExitOpenChildren, "open_children", map[string]any{"children": kids}
	case errors.As(err, &ended):
		return ExitClaimEnded, "claim_ended", map[string]any{
			"item": ref(ended.Item), "claim_id": ended.Claim.ID, "end": ended.Claim.End,
			"ended_at": ended.Claim.Ended, "reason": ended.Claim.Reason,
		}
	case errors.Is(err, todo.ErrNotClaimable), errors.Is(err, todo.ErrJournalDone):
		return ExitNotClaimable, "not_claimable", nil
	case errors.Is(err, remotelog.ErrSignIn):
		return ExitSignIn, "sign_in", nil
	case errors.Is(err, remotelog.ErrOffline):
		return ExitOffline, "offline", nil
	}
	return ExitError, "error", nil
}

func (c *ctx) report(err error) int {
	if err == nil {
		return ExitOK
	}
	code, name, details := classify(err)
	msg := err.Error()
	if c.json {
		var out errorJSON
		out.Error.Code, out.Error.Exit, out.Error.Message, out.Error.Details = name, code, msg, details
		enc := json.NewEncoder(termtext.JSONWriter{W: c.env.Stdout})
		enc.SetIndent("", "  ")
		_ = enc.Encode(out)
	}
	fmt.Fprintln(c.env.Stderr, "todotil:", msg)
	var nc *todo.NeedsConfirmError
	if errors.As(err, &nc) {
		for _, k := range nc.Children {
			fmt.Fprintf(c.env.Stderr, "  %s  %s\n", c.shortID(k.ID), k.Title)
		}
		fmt.Fprintln(c.env.Stderr, "Complete them first, or pass --cascade to complete them too.")
	}
	if code == ExitUsage {
		fmt.Fprintln(c.env.Stderr, "Run `todotil help` for usage.")
	}
	return code
}

// bg is the context for network calls: Env.Ctx, or one that never ends
// (each call has its own timeout).
func (c *ctx) bg() context.Context {
	if c.env.Ctx != nil {
		return c.env.Ctx
	}
	return context.Background()
}
