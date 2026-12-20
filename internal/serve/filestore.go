// Package serve is todotil's reference server: the remote protocol over
// plain files and a token file, for one user.
package serve

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/gofrs/flock"

	"github.com/relloyd/todotil/internal/config"
	"github.com/relloyd/todotil/remote"
	"github.com/relloyd/todotil/remote/server"
)

// FileStore keeps each context in its own directory: context.json for its
// name and format, tx.jsonl with one stored transaction per line. It holds
// every transaction in memory, which suits one person's boards. One
// process owns the directory at a time.
type FileStore struct {
	dir  string
	lock *flock.Flock
	now  func() time.Time

	mu   sync.Mutex
	ctxs map[string]*fileContext
}

type contextMeta struct {
	ID       string     `json:"id"`
	Name     string     `json:"name"`
	Format   int        `json:"format"`
	Created  time.Time  `json:"created"`
	Archived *time.Time `json:"archived,omitempty"`
}

type fileContext struct {
	meta     contextMeta
	txs      []server.Stored
	versions map[string]uint64
	keys     map[string]int // key → index in txs
	// broken is set when a failed append couldn't be cut back off
	// tx.jsonl. Further appends would land after the fragment, so it
	// would no longer be the torn last line that load repairs.
	broken error
}

// Test hooks for failing writes.
var (
	syncFile     = (*os.File).Sync
	truncateFile = (*os.File).Truncate
)

// ErrDirInUse means another server holds the directory.
var ErrDirInUse = errors.New("another todotil server is using this directory")

// OpenFileStore loads every context in dir, creating it if needed.
func OpenFileStore(dir string) (*FileStore, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	lock := flock.New(filepath.Join(dir, ".lock"))
	ok, err := lock.TryLock()
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("%s: %w", dir, ErrDirInUse)
	}
	s := &FileStore{dir: dir, lock: lock, now: time.Now, ctxs: map[string]*fileContext{}}
	entries, err := os.ReadDir(dir)
	if err != nil {
		_ = lock.Unlock()
		return nil, err
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		c, err := s.load(e.Name())
		if errors.Is(err, os.ErrNotExist) {
			continue // not a context directory
		}
		if err != nil {
			_ = lock.Unlock()
			return nil, err
		}
		s.ctxs[c.meta.ID] = c
	}
	return s, nil
}

// Close releases the directory.
func (s *FileStore) Close() error { return s.lock.Unlock() }

func (s *FileStore) load(id string) (*fileContext, error) {
	b, err := os.ReadFile(filepath.Join(s.dir, id, "context.json"))
	if err != nil {
		return nil, err
	}
	c := &fileContext{versions: map[string]uint64{}, keys: map[string]int{}}
	if err := json.Unmarshal(b, &c.meta); err != nil {
		return nil, fmt.Errorf("%s/context.json: %w", id, err)
	}
	path := filepath.Join(s.dir, id, "tx.jsonl")
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	r := bufio.NewReader(f)
	var good int64
	for {
		line, err := r.ReadBytes('\n')
		if errors.Is(err, io.EOF) {
			if len(bytes.TrimSpace(line)) > 0 {
				// A write cut short by a crash: it was never acknowledged.
				if terr := f.Truncate(good); terr != nil {
					return nil, fmt.Errorf("%s: dropping a torn last line: %w", path, terr)
				}
			}
			break
		}
		if err != nil {
			return nil, err
		}
		var st server.Stored
		if err := json.Unmarshal(line, &st); err != nil {
			return nil, fmt.Errorf("%s: line %d: %w", path, len(c.txs)+1, err)
		}
		if st.Seq != uint64(len(c.txs))+1 {
			return nil, fmt.Errorf("%s: line %d has seq %d", path, len(c.txs)+1, st.Seq)
		}
		c.add(st)
		good += int64(len(line))
	}
	return c, nil
}

func (c *fileContext) add(st server.Stored) {
	c.txs = append(c.txs, st)
	c.keys[st.Key] = len(c.txs) - 1
	for _, id := range remote.TouchedIDs(st.Events) {
		c.versions[id] = st.Seq
	}
}

// public is the context as the protocol shows it. The file store has one
// user, who owns everything.
func (c *fileContext) public() remote.Context {
	return remote.Context{ID: c.meta.ID, Name: c.meta.Name, Format: c.meta.Format,
		Head: uint64(len(c.txs)), Role: remote.RoleOwner, Created: c.meta.Created}
}

// visible returns a live context or ErrNotFound. Callers hold s.mu.
func (s *FileStore) visible(id string) (*fileContext, error) {
	c, ok := s.ctxs[id]
	if !ok || c.meta.Archived != nil {
		return nil, server.ErrNotFound
	}
	return c, nil
}

// Contexts lists live contexts. The reference server has one user, who
// owns everything.
func (s *FileStore) Contexts(_ context.Context, _ server.Principal) ([]remote.Context, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []remote.Context
	for _, c := range s.ctxs {
		if c.meta.Archived == nil {
			out = append(out, c.public())
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Created.Before(out[j].Created) || (out[i].Created.Equal(out[j].Created) && out[i].ID < out[j].ID)
	})
	return out, nil
}

// Context returns a live context.
func (s *FileStore) Context(_ context.Context, _ server.Principal, id string) (remote.Context, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, err := s.visible(id)
	if err != nil {
		return remote.Context{}, err
	}
	return c.public(), nil
}

// CreateContext makes a context, numbering the ID if it's taken (archived
// contexts keep theirs).
func (s *FileStore) CreateContext(_ context.Context, _ server.Principal, id, name string) (remote.Context, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	base := id
	for n := 2; ; n++ {
		if _, taken := s.ctxs[id]; !taken {
			break
		}
		id = base + "-" + strconv.Itoa(n)
	}
	c := &fileContext{meta: contextMeta{ID: id, Name: name, Created: s.now().UTC()},
		versions: map[string]uint64{}, keys: map[string]int{}}
	if err := os.MkdirAll(filepath.Join(s.dir, id), 0o700); err != nil {
		return remote.Context{}, err
	}
	if err := s.saveMeta(c); err != nil {
		return remote.Context{}, err
	}
	s.ctxs[id] = c
	return c.public(), nil
}

// RenameContext changes the display name.
func (s *FileStore) RenameContext(_ context.Context, _ server.Principal, id, name string) (remote.Context, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, err := s.visible(id)
	if err != nil {
		return remote.Context{}, err
	}
	meta := c.meta
	c.meta.Name = name
	if err := s.saveMeta(c); err != nil {
		c.meta = meta
		return remote.Context{}, err
	}
	return c.public(), nil
}

// ArchiveContext hides a context; its files stay.
func (s *FileStore) ArchiveContext(_ context.Context, _ server.Principal, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, err := s.visible(id)
	if err != nil {
		return err
	}
	now := s.now().UTC()
	c.meta.Archived = &now
	if err := s.saveMeta(c); err != nil {
		c.meta.Archived = nil
		return err
	}
	return nil
}

func (s *FileStore) saveMeta(c *fileContext) error {
	b, err := json.MarshalIndent(c.meta, "", "  ")
	if err != nil {
		return err
	}
	return config.WriteFileAtomic(filepath.Join(s.dir, c.meta.ID, "context.json"), append(b, '\n'))
}

// Read returns transactions after seq after.
func (s *FileStore) Read(_ context.Context, id string, after uint64, limit int) ([]remote.Tx, uint64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, err := s.visible(id)
	if err != nil {
		return nil, 0, err
	}
	head := uint64(len(c.txs))
	if after >= head {
		return nil, head, nil
	}
	end := min(head, after+uint64(limit))
	out := make([]remote.Tx, 0, end-after)
	for _, st := range c.txs[after:end] {
		out = append(out, st.Tx)
	}
	return out, head, nil
}

type fileState struct{ c *fileContext }

func (f fileState) Head() uint64 { return uint64(len(f.c.txs)) }
func (f fileState) Format() int  { return f.c.meta.Format }
func (f fileState) Version(id string) (uint64, error) {
	return f.c.versions[id], nil
}

func (f fileState) ByKey(key string) (*server.Stored, error) {
	i, ok := f.c.keys[key]
	if !ok {
		return nil, nil
	}
	st := f.c.txs[i]
	return &st, nil
}

// Append decides and stores under the store's lock. A raised format is
// saved before the line, so a crash between the two can't leave newer data
// under an older format. The line is synced before the answer; a failed
// write is cut back off the file.
func (s *FileStore) Append(_ context.Context, id string, decide func(server.State) (*server.Stored, int, error)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, err := s.visible(id)
	if err != nil {
		return err
	}
	if c.broken != nil {
		return c.broken
	}
	st, format, err := decide(fileState{c})
	if err != nil || st == nil {
		return err
	}
	if st.Seq != uint64(len(c.txs))+1 {
		return fmt.Errorf("append: seq %d after head %d", st.Seq, len(c.txs))
	}
	line, err := json.Marshal(st)
	if err != nil {
		return err
	}
	path := filepath.Join(s.dir, id, "tx.jsonl")
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	end, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return err
	}
	// Raising the format early costs at most a spurious 426 if the write
	// then fails, which is safe; raising it late could let an older client
	// read and rewrite newer items after a crash.
	if format > c.meta.Format {
		old := c.meta.Format
		c.meta.Format = format
		if err := s.saveMeta(c); err != nil {
			c.meta.Format = old
			return err
		}
	}
	if _, err := f.Write(append(line, '\n')); err != nil {
		return s.cutBack(c, f, path, end, err)
	}
	if err := syncFile(f); err != nil {
		return s.cutBack(c, f, path, end, err)
	}
	c.add(*st)
	return nil
}

// cutBack removes a failed append from tx.jsonl. If that fails too, the
// context refuses further appends until a restart repairs the file.
func (s *FileStore) cutBack(c *fileContext, f *os.File, path string, end int64, werr error) error {
	if err := truncateFile(f, end); err != nil {
		c.broken = fmt.Errorf("%s: a failed append could not be cut back off (%w); restart the server to repair it", path, err)
		return errors.Join(werr, c.broken)
	}
	return werr
}

// ContextIDs lists every context directory, archived ones included, for
// tools and tests.
func (s *FileStore) ContextIDs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	ids := make([]string, 0, len(s.ctxs))
	for id := range s.ctxs {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}
