package main

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/relloyd/todotil/internal/config"
)

func TestTUIContextOrder(t *testing.T) {
	home := config.Paths{Home: t.TempDir()}
	_, err := config.UpdateContexts(home, func(cs *config.Contexts) error {
		for _, n := range []string{"work", "other"} {
			if _, err := cs.Add(n); err != nil {
				return err
			}
		}
		return nil
	})
	require.NoError(t, err)

	pick := func(requested, env string) string {
		t.Helper()
		c, err := tuiContext(home, requested, env)
		require.NoError(t, err)
		return c.Name
	}
	assert.Equal(t, "default", pick("", ""))
	assert.Equal(t, "other", pick("", "other"), "the environment beats the default")
	require.NoError(t, config.WriteLastContext(home, "work"))
	assert.Equal(t, "work", pick("", "other"), "the last context beats the environment")
	assert.Equal(t, "other", pick("other", ""), "--context beats everything")
	require.NoError(t, config.WriteLastContext(home, "gone"))
	assert.Equal(t, "other", pick("", "other"), "a stale last context is skipped")

	_, err = tuiContext(home, "nope", "")
	assert.ErrorIs(t, err, config.ErrUnknownContext)
}

func TestTUIContextBrokenFile(t *testing.T) {
	home := config.Paths{Home: t.TempDir()}
	_, err := config.UpdateContexts(home, func(cs *config.Contexts) error { _, err := cs.Add("work"); return err })
	require.NoError(t, err)
	require.NoError(t, config.WriteLastContext(home, "work"))
	require.NoError(t, os.WriteFile(home.Contexts(), []byte("default = ="), 0o600))

	// The app still opens, on the home's own board; ui.New shows the error.
	c, err := tuiContext(home, "", "work")
	require.NoError(t, err)
	assert.Equal(t, config.DefaultContextName, c.Name)
	assert.Equal(t, home.Data(), home.For(c).Data())

	// Asked for by name, it fails with the real cause.
	_, err = tuiContext(home, "work", "")
	require.Error(t, err)
	assert.NotErrorIs(t, err, config.ErrUnknownContext)
	assert.Contains(t, err.Error(), "contexts.toml")
	assert.Contains(t, err.Error(), `can't open context "work"`)
}
