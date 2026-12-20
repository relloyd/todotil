package remotelog

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/gofrs/flock"
)

// origin names the server and context a mirror holds.
type origin struct {
	API     string `json:"api"`
	Context string `json:"context"`
}

// claimMirror makes sure the mirror in dir holds the context id on api. A
// mirror without origin.json, or with another context's, is removed and
// started again: it is only a cache, and reusing it would mix two contexts
// on one board (a context name can be removed and added again, pointing
// elsewhere). fresh removes it regardless. A lock beside the mirror keeps
// two processes opening a new context from removing each other's work.
func claimMirror(dir, api, id string, fresh bool) error {
	if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
		return err
	}
	lock := flock.New(dir + ".lock")
	if err := lock.Lock(); err != nil {
		return err
	}
	defer func() { _ = lock.Unlock() }()

	want := origin{API: api, Context: id}
	path := filepath.Join(dir, "origin.json")
	b, err := os.ReadFile(path)
	switch {
	case err == nil:
		var got origin
		if !fresh && json.Unmarshal(b, &got) == nil && got == want {
			return nil
		}
	case !errors.Is(err, fs.ErrNotExist):
		return err
	}
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	b, err = json.Marshal(want)
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(b, '\n'), 0o600)
}
