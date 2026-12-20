package creds

import (
	"errors"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zalando/go-keyring"

	"github.com/relloyd/todotil/internal/config"
)

func TestKeychain(t *testing.T) {
	keyring.MockInit()
	s := Open(config.Paths{Home: t.TempDir()}, nil)
	in, err := s.Save(Server{API: "https://todo.example.com/v1/", User: "me", Device: "laptop"}, "tdl_secret")
	require.NoError(t, err)
	assert.True(t, in)
	b, err := os.ReadFile(s.Path())
	require.NoError(t, err)
	assert.NotContains(t, string(b), "tdl_secret")

	for _, name := range []string{"todo.example.com", "https://todo.example.com/v1/", "https://todo.example.com/v1", "https://todo.example.com"} {
		srv, tok, err := s.Token(name)
		require.NoError(t, err, name)
		assert.Equal(t, "tdl_secret", tok)
		assert.Equal(t, "laptop", srv.Device)
	}

	gone, err := s.Remove("todo.example.com")
	require.NoError(t, err)
	assert.Equal(t, "me", gone.User)
	_, err = keyring.Get(keychainService, "https://todo.example.com/v1/")
	assert.ErrorIs(t, err, keyring.ErrNotFound, "removed from the keychain too")
	_, _, err = s.Token("todo.example.com")
	assert.ErrorIs(t, err, ErrNotSignedIn)
}

func TestFileFallback(t *testing.T) {
	keyring.MockInitWithError(errors.New("no keychain here"))
	s := Open(config.Paths{Home: t.TempDir()}, nil)
	in, err := s.Save(Server{API: "http://localhost:8484/v1/"}, "tdl_one")
	require.NoError(t, err)
	assert.False(t, in)
	fi, err := os.Stat(s.Path())
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), fi.Mode().Perm())

	_, err = s.Save(Server{API: "http://localhost:8484/v1/", Device: "again"}, "tdl_two")
	require.NoError(t, err)
	list, err := s.List()
	require.NoError(t, err)
	assert.Equal(t, []Server{{API: "http://localhost:8484/v1/", Device: "again"}}, list, "replaced, and no tokens listed")
	_, tok, err := s.Token("localhost:8484")
	require.NoError(t, err)
	assert.Equal(t, "tdl_two", tok)

	require.NoError(t, os.Chmod(s.Path(), 0o644))
	_, _, err = s.Token("localhost:8484")
	assert.ErrorContains(t, err, "chmod 600")
}

func TestKeychainOff(t *testing.T) {
	keyring.MockInit()
	s := Open(config.Paths{Home: t.TempDir()}, func(k string) string {
		if k == KeychainEnv {
			return "off"
		}
		return ""
	})
	in, err := s.Save(Server{API: "https://a.example/v1/"}, "tdl_x")
	require.NoError(t, err)
	assert.False(t, in)
	_, err = keyring.Get(keychainService, "https://a.example/v1/")
	assert.ErrorIs(t, err, keyring.ErrNotFound)
}
