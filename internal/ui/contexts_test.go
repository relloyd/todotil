package ui

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/relloyd/todotil/internal/config"
	"github.com/relloyd/todotil/todo"
)

// newContextHarness is a harness on disk, so contexts can be created and
// opened like in the real app.
func newContextHarness(t *testing.T) *harness {
	t.Helper()
	h, _ := newSharedHarness(t)
	return h
}

func TestSwitchContextKeepsBoardsApart(t *testing.T) {
	h := newContextHarness(t)
	h.add("home chore")
	assert.NotContains(t, h.screen(), " default ", "no badge while there is only one context")

	// Create "work" from the picker; it switches there.
	h.keys("C", "n")
	h.typeText("Work")
	h.keys("enter")
	require.Nil(t, h.m.picker)
	assert.Equal(t, "work", h.m.Context)
	assert.Empty(t, h.viewTitles(tabNow), "a new context starts empty")
	assert.Contains(t, h.screen(), " work ", "the header names the context")
	h.add("work task")

	// Back by number.
	h.keys("C", "1")
	assert.Equal(t, config.DefaultContextName, h.m.Context)
	assert.Equal(t, []string{"home chore"}, h.viewTitles(tabNow))

	// Undo history belongs to its board and survives a round trip.
	h.add("second chore")
	h.keys("C", "2")
	assert.Equal(t, []string{"work task"}, h.viewTitles(tabNow))
	h.keys("C", "1")
	h.keys("u")
	assert.Equal(t, []string{"home chore"}, h.viewTitles(tabNow))

	assert.Equal(t, config.DefaultContextName, config.ReadLastContext(h.m.home()), "the TUI reopens where it was")
	cs, err := config.LoadContexts(h.m.home())
	require.NoError(t, err)
	assert.Equal(t, []string{"default", "work"}, cs.Names())
	assert.Equal(t, "default", cs.Default, "creating a context doesn't change the default")
}

func TestSwitchContextCatchesUpWithAgents(t *testing.T) {
	h := newContextHarness(t)
	_, err := config.UpdateContexts(h.m.home(), func(cs *config.Contexts) error { _, err := cs.Add("work"); return err })
	require.NoError(t, err)
	h.keys("C", "2")
	require.Equal(t, "work", h.m.Context)
	h.keys("C", "1")

	// An agent adds to "work" while "default" is on screen.
	cs, err := config.LoadContexts(h.m.home())
	require.NoError(t, err)
	work, err := cs.Find("work")
	require.NoError(t, err)
	o, err := Open(h.m.home(), work, config.DefaultSettings())
	require.NoError(t, err)
	agent := o.Service
	agent.Actor = "claude-1"
	_, err = agent.Add("agent work", todo.Now, "", todo.Now)
	require.NoError(t, err)

	h.keys("C", "2")
	assert.Equal(t, []string{"agent work"}, h.viewTitles(tabNow), "no tick needed after switching")
}

// A rename made by the CLI follows the board on screen and in the background.
func TestContextRenamedElsewhere(t *testing.T) {
	h := newContextHarness(t)
	_, err := config.UpdateContexts(h.m.home(), func(cs *config.Contexts) error { _, err := cs.Add("work"); return err })
	require.NoError(t, err)
	h.keys("C", "2")
	h.add("work task")
	h.keys("C", "1")
	_, err = config.UpdateContexts(h.m.home(), func(cs *config.Contexts) error {
		if err := cs.Rename("work", "job"); err != nil {
			return err
		}
		return cs.Rename(config.DefaultContextName, "home")
	})
	require.NoError(t, err)

	h.keys("C")
	assert.Equal(t, "home", h.m.Context)
	assert.Contains(t, h.screen(), "showing")
	h.keys("2")
	assert.Equal(t, "job", h.m.Context)
	h.keys("u")
	assert.Empty(t, h.viewTitles(tabNow), "the background board kept its undo history")
	assert.NotContains(t, h.m.boards, "default")
	assert.Contains(t, h.m.boards, "home")
}

func TestPickerRefusalsAndKeys(t *testing.T) {
	h := newContextHarness(t)
	h.keys("C")
	require.NotNil(t, h.m.picker)
	assert.Contains(t, h.screen(), "Contexts")
	assert.Contains(t, h.screen(), "showing · default")

	h.keys("n")
	h.typeText("a b")
	h.keys("enter")
	require.NotNil(t, h.m.picker, "an invalid name keeps the dialog open")
	assert.Contains(t, h.screen(), "invalid context name")
	h.keys("esc")
	assert.False(t, h.m.picker.naming)
	h.keys("n")
	h.typeText("default")
	h.keys("enter")
	assert.Contains(t, h.screen(), "already exists")
	h.keys("esc", "esc")
	assert.Nil(t, h.m.picker)

	// Keys go to the picker, not the list, while it is open.
	h.keys("C", "a")
	assert.Nil(t, h.m.editor)
	assert.True(t, h.m.picker.naming, "a starts a new context in the picker")
}

func TestBackupsCoverEveryContext(t *testing.T) {
	h := newContextHarness(t)
	h.add("home chore")
	h.keys("C", "n")
	h.typeText("work")
	h.keys("enter")
	h.add("work task")
	_, err := config.UpdateContexts(h.m.home(), func(cs *config.Contexts) error { _, err := cs.Add("unused"); return err })
	require.NoError(t, err)
	require.NoError(t, h.m.loadContexts())

	msg := runBackups(h.m.backupTargets(), 10, now0, 0)
	require.NoError(t, msg.err)
	for _, dir := range []string{
		filepath.Join(h.m.Paths.Home, "backups"),
		filepath.Join(h.m.Paths.Home, "contexts", "work", "backups"),
	} {
		entries, err := os.ReadDir(dir)
		require.NoError(t, err, dir)
		assert.Len(t, entries, 1, dir)
	}
	assert.NoDirExists(t, filepath.Join(h.m.Paths.Home, "contexts", "unused"), "nothing to back up, nothing created")

	// The startup check skips contexts backed up in the last day.
	msg = runBackups(h.m.backupTargets(), 10, now0, 24*time.Hour)
	require.NoError(t, msg.err)
	assert.Empty(t, msg.path)
}

func TestCleanDropsControlCharacters(t *testing.T) {
	assert.Equal(t, "a[31mb  c", clean("a\x1b[31mb\tc\x07"))
	assert.Equal(t, "x31my", clean("x\u009b31my"), "8-bit CSI")
	assert.Equal(t, "café ✓", clean("café ✓"))
}

// TestControlCharactersStayOffScreen covers the paths that print board text
// without going through textSegs: link titles (from web pages, or another
// machine's event) and the status line, and pins the editor's own filtering.
func TestControlCharactersStayOffScreen(t *testing.T) {
	const evil = "\x1b]0;owned\x07"
	h := newHarness(t)
	require.NoError(t, h.svc.SetLinkTitle("https://example.test/a", "Pwn"+evil+" Page"))
	_, err := h.svc.Add("read https://example.test/a\n\nbody"+evil+"\ttab", todo.Now, "", todo.Now)
	require.NoError(t, err)
	h.m.refresh()

	raw := h.m.View().Content
	assert.NotContains(t, raw, evil[:3], "link title")
	assert.NotContains(t, raw, "owned\x07", "BEL ends the app's own hyperlinks, but not this text")
	assert.Contains(t, h.screen(), "read Pwn]0;owned Page")

	h.keys("e")
	require.NotNil(t, h.m.editor)
	assert.Equal(t, "read https://example.test/a\n\nbody]0;owned    tab", h.m.editor.ta.Value(),
		"the textarea drops control characters itself (and expands tabs)")
	h.keys("esc")

	h.m.fail(errors.New("refused by " + evil + "server"))
	assert.Equal(t, "Refused by ]0;ownedserver", h.m.status)

	// The detail view: who created it, and a body line's indent.
	h.svc.Actor = "bot" + evil
	_, err = h.svc.Add("by an agent\n\n\r\f- [ ] box", todo.Now, "", todo.Now)
	require.NoError(t, err)
	h.svc.Actor = ""
	h.m.refresh()
	for h.selectedTitle() != "by an agent" {
		h.keys("down")
	}
	h.keys("enter")
	raw = h.m.View().Content
	assert.Contains(t, h.screen(), "by bot]0;owned")
	assert.NotContains(t, raw, evil[:3], "created by")
	assert.NotContains(t, raw, "\r", "a body line's indent")
	assert.NotContains(t, raw, "\f")

	// Startup warnings can quote a server's answer.
	deps := h.m.Deps
	deps.Warnings = []string{"sign-in refused: " + evil}
	m := New(deps)
	assert.Equal(t, "sign-in refused: ]0;owned", m.status)
}
