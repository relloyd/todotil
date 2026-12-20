// Package creds keeps the sign-ins for remote servers.
//
// credentials.toml in the app home lists each server (its API URL and who
// the token acts as). The token itself goes in the OS keychain (macOS
// Keychain, the Secret Service on Linux, Windows Credential Manager). Where
// there is no keychain, such as on a headless server, the token is kept in
// credentials.toml instead, which is only ever written with mode 0600.
// Tokens never go in config.toml, which people keep in dotfile repos.
package creds

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"
	"github.com/gofrs/flock"
	"github.com/zalando/go-keyring"

	"github.com/relloyd/todotil/internal/config"
)

// keychainService names todotil's entries in the keychain.
const keychainService = "todotil"

// KeychainEnv, set to "off", keeps tokens out of the keychain.
const KeychainEnv = "TODOTIL_KEYCHAIN"

// ErrNotSignedIn means there is no sign-in for a server.
var ErrNotSignedIn = errors.New("not signed in")

// Server is one sign-in.
type Server struct {
	// API is the server's API URL, as discovery gave it.
	API    string `toml:"api"`
	User   string `toml:"user,omitempty"`
	Device string `toml:"device,omitempty"`
	// Token is set only when there is no keychain.
	Token string `toml:"token,omitempty"`
}

// Host is the server's host, which is how people name it.
func (s Server) Host() string {
	if u, err := url.Parse(s.API); err == nil && u.Host != "" {
		return u.Host
	}
	return s.API
}

type file struct {
	Servers []Server `toml:"server"`
}

// Store is the sign-ins under one app home.
type Store struct {
	path string
	// UseKeychain is false to keep tokens in the file (KeychainEnv=off).
	UseKeychain bool
}

// Open returns the store for an app home. getenv may be nil.
func Open(home config.Paths, getenv func(string) string) *Store {
	use := getenv == nil || !strings.EqualFold(getenv(KeychainEnv), "off")
	return &Store{path: filepath.Join(home.Home, "credentials.toml"), UseKeychain: use}
}

// Path is credentials.toml's location.
func (s *Store) Path() string { return s.path }

func (s *Store) load() (file, error) {
	var f file
	b, err := os.ReadFile(s.path)
	if errors.Is(err, fs.ErrNotExist) {
		return f, nil
	}
	if err != nil {
		return f, err
	}
	// Windows reports 0666 for any writable file, so the mode says nothing
	// there; the file sits in the user's profile, which other users can't
	// read by default.
	if st, err := os.Stat(s.path); err == nil && runtime.GOOS != "windows" && st.Mode().Perm()&0o077 != 0 {
		return f, fmt.Errorf("%s can be read by other users: chmod 600 it", s.path)
	}
	if err := toml.Unmarshal(b, &f); err != nil {
		return f, fmt.Errorf("%s: %w", s.path, err)
	}
	return f, nil
}

func (s *Store) update(fn func(*file) error) error {
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	lock := flock.New(s.path + ".lock")
	if err := lock.Lock(); err != nil {
		return err
	}
	defer func() { _ = lock.Unlock() }()
	f, err := s.load()
	if err != nil {
		return err
	}
	if err := fn(&f); err != nil {
		return err
	}
	var buf bytes.Buffer
	buf.WriteString("# Sign-ins for todotil servers. Managed by `todotil login` and `todotil logout`.\n")
	if err := toml.NewEncoder(&buf).Encode(f); err != nil {
		return err
	}
	return config.WriteFileAtomic(s.path, buf.Bytes())
}

// List returns every sign-in, without tokens.
func (s *Store) List() ([]Server, error) {
	f, err := s.load()
	for i := range f.Servers {
		f.Servers[i].Token = ""
	}
	return f.Servers, err
}

// Find returns the sign-in for a server named by its API URL or its host.
func (s *Store) Find(name string) (Server, error) {
	f, err := s.load()
	if err != nil {
		return Server{}, err
	}
	i := find(f.Servers, name)
	if i < 0 {
		return Server{}, fmt.Errorf("%w to %s", ErrNotSignedIn, name)
	}
	return f.Servers[i], nil
}

// find matches a server by its API URL, by any URL on its host, or by its
// host alone.
func find(list []Server, name string) int {
	name = strings.TrimSuffix(name, "/")
	host := name
	if u, err := url.Parse(name); err == nil && u.Host != "" {
		host = u.Host
	}
	return slices.IndexFunc(list, func(s Server) bool {
		return strings.TrimSuffix(s.API, "/") == name || s.Host() == host
	})
}

// Token returns the token for a server named by its API URL or host.
func (s *Store) Token(name string) (Server, string, error) {
	srv, err := s.Find(name)
	if err != nil {
		return srv, "", err
	}
	if srv.Token != "" {
		return srv, srv.Token, nil
	}
	tok, err := keyring.Get(keychainService, srv.API)
	if err != nil {
		return srv, "", fmt.Errorf("%w to %s: the keychain has no token for it (%w)", ErrNotSignedIn, srv.Host(), err)
	}
	return srv, tok, nil
}

// Save records a sign-in, replacing any for the same server. It reports
// where the token went.
func (s *Store) Save(srv Server, token string) (inKeychain bool, err error) {
	srv.Token = ""
	if s.UseKeychain {
		inKeychain = keyring.Set(keychainService, srv.API, token) == nil
	}
	if !inKeychain {
		srv.Token = token
	}
	return inKeychain, s.update(func(f *file) error {
		if i := find(f.Servers, srv.API); i >= 0 {
			f.Servers[i] = srv
		} else {
			f.Servers = append(f.Servers, srv)
		}
		return nil
	})
}

// Remove forgets a sign-in, from the file and the keychain.
func (s *Store) Remove(name string) (Server, error) {
	var gone Server
	err := s.update(func(f *file) error {
		i := find(f.Servers, name)
		if i < 0 {
			return fmt.Errorf("%w to %s", ErrNotSignedIn, name)
		}
		gone = f.Servers[i]
		f.Servers = slices.Delete(f.Servers, i, i+1)
		return nil
	})
	if err == nil && gone.Token == "" {
		_ = keyring.Delete(keychainService, gone.API)
	}
	gone.Token = ""
	return gone, err
}
