package config

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/gofrs/flock"
)

// Context is one named board. Each context has its own event log, backups
// and new-item draft, in its own directory; settings and keys are shared.
type Context struct {
	Name string `toml:"name"`
	// Dir is the context's directory, relative to the app home. "." is the
	// home itself, where data lived before contexts existed.
	Dir string `toml:"dir"`
	// Accent optionally colours the context's name in the TUI header, as a
	// hex colour ("#3fb950") or an ANSI number ("2").
	Accent string `toml:"accent,omitempty"`
	// Remote is the API URL of the server that holds the context, and
	// RemoteID the server's ID for it. Both are empty for a local context.
	// A remote context keeps only a mirror of the server in its dir.
	Remote   string `toml:"remote,omitempty"`
	RemoteID string `toml:"remote_id,omitempty"`
}

// IsRemote reports whether a server holds the context.
func (c Context) IsRemote() bool { return c.Remote != "" }

// Contexts is the content of contexts.toml.
type Contexts struct {
	// Default is the context the CLI and agents use without --context, and
	// the TUI opens the first time.
	Default string    `toml:"default"`
	List    []Context `toml:"context"`
}

// DefaultContextName names the context that holds the data written before
// contexts existed, until the user renames it.
const DefaultContextName = "default"

// ContextEnv is the environment variable read when --context is not given.
const ContextEnv = "TODOTIL_CONTEXT"

// DefaultContexts is what an install without contexts.toml has: one context,
// in the home directory.
func DefaultContexts() Contexts {
	return Contexts{
		Default: DefaultContextName,
		List:    []Context{{Name: DefaultContextName, Dir: "."}},
	}
}

var contextName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)

// ValidContextName checks a context name: up to 32 lowercase letters,
// digits, hyphens and underscores, starting with a letter or digit. Names
// appear in paths, flags and the header, so they stay plain.
func ValidContextName(name string) error {
	if !contextName.MatchString(name) {
		return fmt.Errorf("invalid context name %q: use up to 32 lowercase letters, digits, - and _", name)
	}
	return nil
}

// ErrUnknownContext is returned for a name that isn't in contexts.toml.
var ErrUnknownContext = errors.New("unknown context")

// Find returns the named context.
func (cs Contexts) Find(name string) (Context, error) {
	for _, c := range cs.List {
		if c.Name == name {
			return c, nil
		}
	}
	return Context{}, fmt.Errorf("%w %q (contexts: %s)", ErrUnknownContext, name, strings.Join(cs.Names(), ", "))
}

// Names lists the context names in file order.
func (cs Contexts) Names() []string {
	out := make([]string, len(cs.List))
	for i, c := range cs.List {
		out[i] = c.Name
	}
	return out
}

// Resolve picks the context to use: the requested name, or the default.
func (cs Contexts) Resolve(requested string) (Context, error) {
	if requested == "" {
		requested = cs.Default
	}
	return cs.Find(requested)
}

// For returns the paths of context c under the same home.
func (p Paths) For(c Context) Paths {
	return Paths{Home: p.Home, Root: filepath.Join(p.Home, filepath.FromSlash(c.Dir))}
}

// Add registers a new context in its own directory under contexts/.
func (cs *Contexts) Add(name string) (Context, error) {
	if err := ValidContextName(name); err != nil {
		return Context{}, err
	}
	if _, err := cs.Find(name); err == nil {
		return Context{}, fmt.Errorf("context %q already exists", name)
	}
	c := Context{Name: name, Dir: cs.freeDir("contexts/" + name)}
	cs.List = append(cs.List, c)
	return c, nil
}

// freeDir returns dir, or dir numbered, whichever no listed context uses.
// A renamed context keeps its directory, so its old name can come back as
// a new context, which needs a directory of its own.
func (cs *Contexts) freeDir(dir string) string {
	taken := map[string]bool{}
	for _, c := range cs.List {
		taken[filepath.Clean(filepath.FromSlash(c.Dir))] = true
	}
	for n, d := 2, dir; ; n++ {
		if !taken[filepath.Clean(filepath.FromSlash(d))] {
			return d
		}
		d = fmt.Sprintf("%s-%d", dir, n)
	}
}

// AddRemote registers a context held by a server: api is its API URL and
// id the server's ID for it. Its directory holds the local mirror, which
// remotelog checks belongs to this context: the directory may hold the
// mirror of a removed context of the same name.
func (cs *Contexts) AddRemote(name, api, id string) (Context, error) {
	c, err := cs.Add(name)
	if err != nil {
		return c, err
	}
	c.Remote, c.RemoteID = api, id
	cs.List[len(cs.List)-1] = c
	return c, nil
}

// Rename changes a context's name. Its directory stays where it is, so
// running processes and backups keep working.
func (cs *Contexts) Rename(from, to string) error {
	if err := ValidContextName(to); err != nil {
		return err
	}
	if _, err := cs.Find(to); err == nil {
		return fmt.Errorf("context %q already exists", to)
	}
	i := slices.IndexFunc(cs.List, func(c Context) bool { return c.Name == from })
	if i < 0 {
		_, err := cs.Find(from)
		return err
	}
	cs.List[i].Name = to
	if cs.Default == from {
		cs.Default = to
	}
	return nil
}

// SetDefault makes name the default context.
func (cs *Contexts) SetDefault(name string) error {
	if _, err := cs.Find(name); err != nil {
		return err
	}
	cs.Default = name
	return nil
}

// Remove unregisters a context and returns it. Its files are left where
// they are; adding a context of the same name picks them up again. The
// default context can't be removed.
func (cs *Contexts) Remove(name string) (Context, error) {
	c, err := cs.Find(name)
	if err != nil {
		return Context{}, err
	}
	if name == cs.Default {
		return Context{}, fmt.Errorf("context %q is the default: make another context the default first", name)
	}
	if filepath.Clean(filepath.FromSlash(c.Dir)) == "." {
		// Adding it again would give it a new directory, so its data
		// would seem to vanish.
		return Context{}, fmt.Errorf("context %q keeps its data in the app home and can't be removed; rename it instead", name)
	}
	cs.List = slices.DeleteFunc(cs.List, func(c Context) bool { return c.Name == name })
	return c, nil
}

// validate checks a whole registry, as read from disk or before saving.
func (cs Contexts) validate() error {
	if len(cs.List) == 0 {
		return errors.New("no contexts listed")
	}
	seen := map[string]bool{}
	dirs := map[string]bool{}
	for _, c := range cs.List {
		if err := ValidContextName(c.Name); err != nil {
			return err
		}
		if seen[c.Name] {
			return fmt.Errorf("context %q is listed twice", c.Name)
		}
		seen[c.Name] = true
		d := filepath.Clean(filepath.FromSlash(c.Dir))
		if c.Dir == "" || filepath.IsAbs(d) || d == ".." || strings.HasPrefix(d, ".."+string(filepath.Separator)) {
			return fmt.Errorf("context %q: dir must be a path inside the app home, got %q", c.Name, c.Dir)
		}
		if (c.Remote == "") != (c.RemoteID == "") {
			return fmt.Errorf("context %q: remote and remote_id go together", c.Name)
		}
		if c.Remote != "" && d == "." {
			return fmt.Errorf("context %q: a remote context needs a dir of its own for its mirror", c.Name)
		}
		if dirs[d] {
			return fmt.Errorf("context %q shares its dir %q with another context", c.Name, c.Dir)
		}
		dirs[d] = true
	}
	if !seen[cs.Default] {
		return fmt.Errorf("default context %q is not listed", cs.Default)
	}
	return nil
}

// LoadContexts reads contexts.toml. Without one there is a single context,
// "default", in the home directory; the file is only written once the user
// adds, renames or removes a context.
func LoadContexts(p Paths) (Contexts, error) {
	b, err := os.ReadFile(p.Contexts())
	if errors.Is(err, fs.ErrNotExist) {
		return DefaultContexts(), nil
	}
	if err != nil {
		return Contexts{}, err
	}
	var cs Contexts
	if _, err := toml.Decode(string(b), &cs); err != nil {
		return Contexts{}, fmt.Errorf("%s: %w", p.Contexts(), err)
	}
	if err := cs.validate(); err != nil {
		return Contexts{}, fmt.Errorf("%s: %w", p.Contexts(), err)
	}
	return cs, nil
}

const contextsHeader = `# todotil contexts: separate boards, each with its own data in "dir"
# (relative to this folder). Manage them with "todotil context", or with C in
# the app. Renaming a context here is fine; moving its dir is not.
`

// UpdateContexts changes contexts.toml under a lock, so the TUI and CLI
// commands running at the same time can't lose each other's changes.
func UpdateContexts(p Paths, fn func(*Contexts) error) (Contexts, error) {
	if err := os.MkdirAll(p.Home, 0o700); err != nil {
		return Contexts{}, err
	}
	lock := flock.New(filepath.Join(p.Home, ".contexts.lock"))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ok, err := lock.TryLockContext(ctx, 10*time.Millisecond)
	if err != nil && !errors.Is(err, context.DeadlineExceeded) {
		return Contexts{}, err
	}
	if !ok {
		return Contexts{}, errors.New("timed out waiting for the contexts lock")
	}
	defer func() { _ = lock.Unlock() }()

	cs, err := LoadContexts(p)
	if err != nil {
		return Contexts{}, err
	}
	if err := fn(&cs); err != nil {
		return Contexts{}, err
	}
	if err := cs.validate(); err != nil {
		return Contexts{}, err
	}
	var buf bytes.Buffer
	buf.WriteString(contextsHeader)
	if err := toml.NewEncoder(&buf).Encode(cs); err != nil {
		return Contexts{}, err
	}
	return cs, WriteFileAtomic(p.Contexts(), buf.Bytes())
}

// ReadLastContext returns the context the TUI showed last, or "".
func ReadLastContext(p Paths) string {
	b, err := os.ReadFile(p.LastContext())
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// WriteLastContext remembers the context the TUI is showing.
func WriteLastContext(p Paths, name string) error {
	return WriteFileAtomic(p.LastContext(), []byte(name+"\n"))
}
