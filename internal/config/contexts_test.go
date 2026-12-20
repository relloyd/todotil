package config

import (
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestContextsDefaultWithoutFile(t *testing.T) {
	p := Paths{Home: t.TempDir()}
	cs, err := LoadContexts(p)
	require.NoError(t, err)
	assert.Equal(t, DefaultContexts(), cs)
	assert.NoFileExists(t, p.Contexts(), "reading must not create the file")

	c, err := cs.Resolve("")
	require.NoError(t, err)
	// The first context keeps the data where it has always been.
	assert.Equal(t, filepath.Join(p.Home, "data"), p.For(c).Data())
	assert.Equal(t, filepath.Join(p.Home, "backups"), p.For(c).Backups())
	assert.Equal(t, p.Settings(), p.For(c).Settings(), "settings are shared")
}

func TestContextsAddRenameDefaultRemove(t *testing.T) {
	p := Paths{Home: t.TempDir()}
	_, err := UpdateContexts(p, func(cs *Contexts) error {
		if _, err := cs.Add("work"); err != nil {
			return err
		}
		return cs.Rename(DefaultContextName, "personal")
	})
	require.NoError(t, err)

	cs, err := LoadContexts(p)
	require.NoError(t, err)
	assert.Equal(t, []string{"personal", "work"}, cs.Names())
	assert.Equal(t, "personal", cs.Default, "renaming the default keeps it the default")
	work, err := cs.Find("work")
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(p.Home, "contexts", "work", "data"), p.For(work).Data())

	_, err = UpdateContexts(p, func(cs *Contexts) error { return cs.SetDefault("work") })
	require.NoError(t, err)
	_, err = UpdateContexts(p, func(cs *Contexts) error { _, err := cs.Remove("work"); return err })
	assert.ErrorContains(t, err, "is the default")
	_, err = UpdateContexts(p, func(cs *Contexts) error { _, err := cs.Remove("personal"); return err })
	assert.ErrorContains(t, err, "can't be removed")

	_, err = UpdateContexts(p, func(cs *Contexts) error {
		if _, err := cs.Add("other"); err != nil {
			return err
		}
		_, err := cs.Remove("other")
		return err
	})
	require.NoError(t, err)
	cs, err = LoadContexts(p)
	require.NoError(t, err)
	assert.Equal(t, []string{"personal", "work"}, cs.Names())
}

// TestContextsAddAfterRename checks that a context's old name can come
// back as a new context: the renamed one keeps its directory, so the new
// one gets another.
func TestContextsAddAfterRename(t *testing.T) {
	p := Paths{Home: t.TempDir()}
	_, err := UpdateContexts(p, func(cs *Contexts) error {
		if _, err := cs.Add("work"); err != nil {
			return err
		}
		if err := cs.Rename("work", "old-work"); err != nil {
			return err
		}
		_, err := cs.AddRemote("work", "https://todo.example.com/v1/", "work")
		return err
	})
	require.NoError(t, err)
	cs, err := LoadContexts(p)
	require.NoError(t, err)
	old, err := cs.Find("old-work")
	require.NoError(t, err)
	work, err := cs.Find("work")
	require.NoError(t, err)
	assert.Equal(t, "contexts/work", old.Dir)
	assert.Equal(t, "contexts/work-2", work.Dir)
}

func TestContextsRefusals(t *testing.T) {
	cs := DefaultContexts()
	for _, name := range []string{"", "Work", "-x", "a b", "../x", "x/y", "abcdefghijklmnopqrstuvwxyz0123456"} {
		_, err := cs.Add(name)
		assert.Error(t, err, name)
	}
	_, err := cs.Add(DefaultContextName)
	assert.ErrorContains(t, err, "already exists")
	_, err = cs.Find("nope")
	assert.ErrorIs(t, err, ErrUnknownContext)
	assert.ErrorContains(t, err, "contexts: default")
}

func TestContextsFileValidation(t *testing.T) {
	tests := map[string]string{
		"dir outside home": "default = \"a\"\n[[context]]\nname = \"a\"\ndir = \"../a\"\n",
		"absolute dir":     "default = \"a\"\n[[context]]\nname = \"a\"\ndir = \"/tmp/a\"\n",
		"shared dir":       "default = \"a\"\n[[context]]\nname = \"a\"\ndir = \"x\"\n[[context]]\nname = \"b\"\ndir = \"x/\"\n",
		"unknown default":  "default = \"b\"\n[[context]]\nname = \"a\"\ndir = \".\"\n",
		"no contexts":      "default = \"a\"\n",
		"bad syntax":       "default = =",
	}
	for name, body := range tests {
		t.Run(name, func(t *testing.T) {
			p := Paths{Home: t.TempDir()}
			require.NoError(t, os.WriteFile(p.Contexts(), []byte(body), 0o600))
			_, err := LoadContexts(p)
			assert.Error(t, err)
		})
	}
}

// Several processes adding contexts at once must not lose any.
func TestUpdateContextsConcurrent(t *testing.T) {
	p := Paths{Home: t.TempDir()}
	names := []string{"a", "b", "c", "d", "e", "f", "g", "h"}
	var wg sync.WaitGroup
	for _, n := range names {
		wg.Go(func() {
			_, err := UpdateContexts(p, func(cs *Contexts) error { _, err := cs.Add(n); return err })
			assert.NoError(t, err)
		})
	}
	wg.Wait()
	cs, err := LoadContexts(p)
	require.NoError(t, err)
	assert.ElementsMatch(t, append([]string{DefaultContextName}, names...), cs.Names())
}

func TestLastContext(t *testing.T) {
	p := Paths{Home: t.TempDir()}
	assert.Empty(t, ReadLastContext(p))
	require.NoError(t, WriteLastContext(p, "work"))
	assert.Equal(t, "work", ReadLastContext(p))
}
