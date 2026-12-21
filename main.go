// Command todotil is a terminal todo and meeting-notes tracker built around a
// Now / Next / Later workflow.
package main

import (
	"cmp"
	"errors"
	"flag"
	"fmt"
	"os"
	"runtime/debug"
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/atotto/clipboard"

	"github.com/relloyd/todotil/internal/cli"
	"github.com/relloyd/todotil/internal/config"
	"github.com/relloyd/todotil/internal/links"
	"github.com/relloyd/todotil/internal/store"
	"github.com/relloyd/todotil/internal/ui"
)

// version is set at release time with -ldflags "-X main.version=...", and
// by `task build` and `task install` from git describe.
var version = "dev"

// appVersion is version, or for a plain go build or go install what the
// build recorded: the module's version (go install …@v0.5.2), or a
// pseudo-version naming the commit for a build in a checkout.
func appVersion() string {
	if version != "dev" {
		return version
	}
	if bi, ok := debug.ReadBuildInfo(); ok && bi.Main.Version != "" && bi.Main.Version != "(devel)" {
		return bi.Main.Version
	}
	return version
}

func main() {
	os.Exit(run())
}

func run() int {
	defHome, err := config.DefaultHome()
	if err != nil {
		fmt.Fprintln(os.Stderr, "todotil:", err)
		return 1
	}
	home := flag.String("home", defHome, "app home directory (config, data and backups)")
	contextName := flag.String("context", "", "context to use; without it, commands use $"+config.ContextEnv+
		" then the default context, and the app reopens the context it showed last")
	showVersion := flag.Bool("version", false, "print the version and exit")
	flag.Usage = func() {
		cli.Run(cli.Env{Stdout: os.Stderr}, []string{"help"})
	}
	flag.Parse()
	if *showVersion {
		fmt.Println("todotil", appVersion())
		return 0
	}
	contextSet := false
	flag.Visit(func(f *flag.Flag) { contextSet = contextSet || f.Name == "context" })
	if contextSet && *contextName == "" {
		// Likely an unset variable: refuse rather than open another board.
		fmt.Fprintln(os.Stderr, "todotil: --context needs a context name")
		return cli.ExitUsage
	}
	paths := config.Paths{Home: *home}

	if err := prepare(paths); err != nil {
		fmt.Fprintln(os.Stderr, "todotil:", err)
		return 1
	}
	if args := flag.Args(); len(args) > 0 {
		if !cli.IsCommand(args[0]) && args[0] != "-h" && args[0] != "--help" {
			fmt.Fprintf(os.Stderr, "todotil: unknown command %q\n", args[0])
			flag.Usage()
			return cli.ExitUsage
		}
		return cli.Run(cli.Env{
			Paths:   paths,
			Context: *contextName,
			Stdin:   os.Stdin,
			Stdout:  os.Stdout,
			Stderr:  os.Stderr,
			Getenv:  os.Getenv,
		}, args)
	}
	if err := runTUI(paths, *contextName, strings.TrimSpace(os.Getenv(config.ContextEnv))); err != nil {
		fmt.Fprintln(os.Stderr, "todotil:", err)
		return 1
	}
	return 0
}

// prepare creates the home directory and refuses to run next to an older
// binary that still holds a session-long lock.
func prepare(paths config.Paths) error {
	if err := os.MkdirAll(paths.Home, 0o700); err != nil {
		return err
	}
	if err := store.CheckLegacyLock(paths.Lock()); err != nil {
		if errors.Is(err, store.ErrLocked) {
			return fmt.Errorf("%w (lock: %s)", err, paths.Lock())
		}
		return err
	}
	return nil
}

// tuiContext picks the context the TUI opens: the requested one
// (--context), or the one it showed last, or $TODOTIL_CONTEXT (env), or
// the default.
//
// Like the other config files, a contexts.toml that fails to parse doesn't
// stop the app: it opens the home's own board, ui.New shows the parse
// error, and UpdateContexts refuses to save over the file. last-context and
// $TODOTIL_CONTEXT are ignored then, since they may name contexts only the
// file knows. An explicit --context fails, naming the parse error rather
// than calling the context unknown.
func tuiContext(home config.Paths, requested, env string) (config.Context, error) {
	contexts, loadErr := config.LoadContexts(home)
	if loadErr != nil {
		if requested != "" {
			return config.Context{}, fmt.Errorf("can't open context %q: %w", requested, loadErr)
		}
		return config.DefaultContexts().Resolve("")
	}
	if requested == "" {
		if last := config.ReadLastContext(home); last != "" {
			if _, err := contexts.Find(last); err == nil {
				requested = last
			}
		}
	}
	return contexts.Resolve(cmp.Or(requested, env))
}

// runTUI opens the context tuiContext picks.
func runTUI(home config.Paths, requested, env string) error {
	current, err := tuiContext(home, requested, env)
	if err != nil {
		return err
	}
	paths := home.For(current)

	// Config problems are reported in the status bar rather than stopping
	// the app; defaults are used instead.
	var warnings []string
	settings, settingsErr := config.LoadSettings(paths)
	if settingsErr != nil {
		warnings = append(warnings, settingsErr.Error())
	}
	keys, keysErr := config.LoadKeys(paths)
	if keysErr != nil {
		warnings = append(warnings, keysErr.Error())
	}
	palette, err := config.LoadTheme(paths, settings.Theme)
	if err != nil {
		warnings = append(warnings, err.Error())
	}

	opened, err := ui.Open(home, current, settings)
	if err != nil {
		return err
	}
	defer opened.Log.Close()
	warnings = append(warnings, opened.Warnings...)

	model := ui.New(ui.Deps{
		Service:   opened.Service,
		Log:       opened.Log,
		Remote:    opened.Remote,
		Paths:     paths,
		Context:   current.Name,
		Settings:  settings,
		Keys:      keys,
		Palette:   palette,
		Fetcher:   links.NewFetcher(),
		Clipboard: clipboard.WriteAll,
		Warnings:  warnings,

		SettingsInvalid: settingsErr != nil,
		KeysInvalid:     keysErr != nil,
		Version:         appVersion(),
	})
	_, err = tea.NewProgram(model).Run()
	return err
}
