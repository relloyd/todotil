package ui

import (
	"cmp"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/relloyd/todotil/internal/config"
	"github.com/relloyd/todotil/internal/store"
	"github.com/relloyd/todotil/internal/todo"
)

// Open loads a context's board from its data directory and returns a
// service over it, its log and any warnings worth showing.
func Open(p config.Paths, s config.Settings) (*todo.Service, *store.Log, []string, error) {
	log, loaded, err := store.Open(p.Data())
	if err != nil {
		return nil, nil, nil, err
	}
	var warnings []string
	if loaded.Skipped > 0 {
		warnings = append(warnings, fmt.Sprintf("skipped %d unreadable line(s) in %s", loaded.Skipped, p.Data()))
	}
	board := todo.NewBoard()
	for _, e := range loaded.Events {
		board.Replay(e)
	}
	svc := todo.NewService(board, log, s.UndoDepth)
	svc.AddAtTop = s.NewItemsAtTop
	return svc, log, warnings, nil
}

// boardState is everything that belongs to one context while another is on
// screen, so switching back returns to the same place, undo history included.
type boardState struct {
	service       *todo.Service
	log           *store.Log
	paths         config.Paths
	tab           tab
	historyFilter todo.HistoryFilter
	filters       [numTabs]filterState
	cursor        [numTabs]int
	offset        [numTabs]int
	jumps         []jumpPos
}

func (m *Model) saveBoard() *boardState {
	return &boardState{
		service: m.Service, log: m.Log, paths: m.Paths, tab: m.tab, historyFilter: m.historyFilter,
		filters: m.filters, cursor: m.cursor, offset: m.offset, jumps: m.jumps,
	}
}

func (m *Model) restoreBoard(b *boardState) {
	m.Service, m.Log, m.Paths = b.service, b.log, b.paths
	m.tab, m.historyFilter = b.tab, b.historyFilter
	m.filters, m.cursor, m.offset, m.jumps = b.filters, b.cursor, b.offset, b.jumps
	// Settings may have changed while this board was in the background.
	m.Service.UndoDepth = m.Settings.UndoDepth
	m.Service.AddAtTop = m.Settings.NewItemsAtTop
}

// home returns the paths of the app home, where contexts.toml lives.
func (m *Model) home() config.Paths { return config.Paths{Home: m.Paths.Home} }

// loadContexts refreshes the list of contexts. A broken contexts.toml keeps
// the last good list and reports the problem. Contexts are matched to open
// boards by directory, which never changes, so a rename made elsewhere (the
// CLI) carries over to the board on screen and those in the background.
func (m *Model) loadContexts() error {
	cs, err := config.LoadContexts(m.home())
	if err != nil {
		return err
	}
	m.contexts, m.defaultContext = cs.List, cs.Default
	if c, ok := m.contextAt(m.Paths); ok && c.Name != m.Context {
		renamed := m.Context != ""
		m.Context = c.Name
		if renamed {
			// Best effort: a stale name there only falls back to the default.
			_ = config.WriteLastContext(m.home(), c.Name)
		}
	}
	boards := make(map[string]*boardState, len(m.boards))
	for name, b := range m.boards {
		if c, ok := m.contextAt(b.paths); ok {
			name = c.Name
		}
		boards[name] = b
	}
	m.boards = boards
	return nil
}

// contextAt returns the listed context whose files are at p.
func (m *Model) contextAt(p config.Paths) (config.Context, bool) {
	root := cmp.Or(p.Root, p.Home)
	for _, c := range m.contexts {
		if filepath.Clean(m.home().For(c).Root) == filepath.Clean(root) {
			return c, true
		}
	}
	return config.Context{}, false
}

func (m *Model) currentContext() (config.Context, bool) {
	i := slices.IndexFunc(m.contexts, func(c config.Context) bool { return c.Name == m.Context })
	if i < 0 {
		return config.Context{}, false
	}
	return m.contexts[i], true
}

// switchContext shows the named context, opening its board the first time.
func (m *Model) switchContext(name string) tea.Cmd {
	if name == m.Context {
		return nil
	}
	i := slices.IndexFunc(m.contexts, func(c config.Context) bool { return c.Name == name })
	if i < 0 {
		return m.warn("No context called " + name)
	}
	next, ok := m.boards[name]
	var warnings []string
	if !ok {
		paths := m.home().For(m.contexts[i])
		svc, log, w, err := Open(paths, m.Settings)
		if err != nil {
			return m.fail(err)
		}
		next, warnings = &boardState{service: svc, log: log, paths: paths}, w
	}
	m.filters[m.tab].stop()
	m.boards[m.Context] = m.saveBoard()
	m.restoreBoard(next)
	delete(m.boards, name)
	m.Context = name
	m.mode, m.pendingMove, m.lastSyncErr = modeList, false, ""
	// Catch up with whatever agents wrote while it was in the background.
	if _, err := m.Service.Sync(); err != nil {
		warnings = append(warnings, err.Error())
	}
	m.refresh()
	if err := config.WriteLastContext(m.home(), name); err != nil {
		warnings = append(warnings, err.Error())
	}
	if len(warnings) > 0 {
		return m.warn(strings.Join(warnings, " · "))
	}
	return m.info("Switched to " + name)
}

// openLogs returns the log of every context opened this session, keyed by
// context name, for backups.
func (m *Model) openLogs() map[string]*store.Log {
	out := map[string]*store.Log{}
	if m.Log != nil {
		out[m.Context] = m.Log
	}
	for name, b := range m.boards {
		if b.log != nil {
			out[name] = b.log
		}
	}
	return out
}

// pickerState is the context switcher dialog.
type pickerState struct {
	cursor int
	// naming is set while typing a new context's name.
	naming bool
	name   []rune
	err    string
}

func (m *Model) openPicker() tea.Cmd {
	if err := m.loadContexts(); err != nil {
		return m.fail(err)
	}
	p := &pickerState{}
	if i := slices.IndexFunc(m.contexts, func(c config.Context) bool { return c.Name == m.Context }); i >= 0 {
		p.cursor = i
	}
	m.picker = p
	return nil
}

func (m *Model) pickerKey(msg tea.KeyPressMsg) tea.Cmd {
	p := m.picker
	if p.naming {
		return m.pickerNameKey(msg)
	}
	switch s := msg.String(); {
	case s == "esc" || m.keyMatches(config.SwitchContext, msg) || m.keyMatches(config.Quit, msg):
		m.picker = nil
	case s == "tab" || m.keyMatches(config.Down, msg):
		p.cursor = (p.cursor + 1) % len(m.contexts)
	case s == "shift+tab" || m.keyMatches(config.Up, msg):
		p.cursor = (p.cursor + len(m.contexts) - 1) % len(m.contexts)
	case s == "n" || s == "a":
		p.naming, p.name, p.err = true, nil, ""
	case s == "enter":
		m.picker = nil
		return m.switchContext(m.contexts[p.cursor].Name)
	case len(s) == 1 && s[0] >= '1' && s[0] <= '9':
		if i := int(s[0] - '1'); i < len(m.contexts) {
			m.picker = nil
			return m.switchContext(m.contexts[i].Name)
		}
	}
	return nil
}

func (m *Model) pickerNameKey(msg tea.KeyPressMsg) tea.Cmd {
	p := m.picker
	switch msg.String() {
	case "esc":
		p.naming, p.err = false, ""
		return nil
	case "backspace":
		if len(p.name) > 0 {
			p.name = p.name[:len(p.name)-1]
		}
		p.err = ""
		return nil
	case "enter":
		name := string(p.name)
		if _, err := config.UpdateContexts(m.home(), func(cs *config.Contexts) error {
			_, err := cs.Add(name)
			return err
		}); err != nil {
			p.err = err.Error()
			return nil
		}
		if err := m.loadContexts(); err != nil {
			return m.fail(err)
		}
		m.picker = nil
		return m.switchContext(name)
	}
	if t := msg.Text; t != "" && len(p.name) < 32 {
		p.name = append(p.name, []rune(strings.ToLower(t))...)
		p.err = ""
	}
	return nil
}

func (m *Model) pickerView() string {
	p := m.picker
	width := 36 // the hint line
	for _, c := range m.contexts {
		width = max(width, len(c.Name)+26) // number, marker and notes
	}
	if p.naming {
		width = max(width, 48) // room for a refusal on one line
	}
	inner := min(width, max(20, m.width-8))
	bg := lipgloss.NewStyle().Background(m.st.dialogBg)
	line := func(s string) string { return bg.Width(inner).Render(s) }
	var rows []string
	if p.naming {
		rows = append(rows, line(m.st.dialogTitle.Render("New context")), line(""),
			line(m.st.muted.Background(m.st.dialogBg).Render("Name: ")+
				m.st.text.Background(m.st.dialogBg).Render(string(p.name))+m.st.accent.Background(m.st.dialogBg).Render("▏")))
		if p.err != "" {
			rows = append(rows, line(""), m.st.errorS.Background(m.st.dialogBg).Width(inner).Render(p.err))
		}
		rows = append(rows, line(""), line(m.st.muted.Background(m.st.dialogBg).Render("enter create · esc back")))
		return m.st.dialog.Render(strings.Join(rows, "\n"))
	}
	rows = append(rows, line(m.st.dialogTitle.Render("Contexts")), line(""))
	def := m.defaultContext
	for i, c := range m.contexts {
		mark := "  "
		st := m.st.text
		if i == p.cursor {
			mark, st = "▸ ", m.st.accent
		}
		var notes []string
		if c.Name == m.Context {
			notes = append(notes, "showing")
		}
		if c.Name == def {
			notes = append(notes, "default")
		}
		left := m.st.muted.Background(m.st.dialogBg).Render(fmt.Sprintf("%d ", i+1)) +
			st.Background(m.st.dialogBg).Render(mark+c.Name)
		right := m.st.muted.Background(m.st.dialogBg).Render(strings.Join(notes, " · "))
		gap := inner - lipgloss.Width(left) - lipgloss.Width(right)
		rows = append(rows, line(left+bg.Render(strings.Repeat(" ", max(1, gap)))+right))
	}
	rows = append(rows, line(""), line(m.st.muted.Background(m.st.dialogBg).Render("enter switch · n new · esc close")))
	return m.st.dialog.Render(strings.Join(rows, "\n"))
}

// contextBadge is the current context's name for the header, shown once
// there is more than one context.
func (m *Model) contextBadge() string {
	if len(m.contexts) < 2 {
		return ""
	}
	c, ok := m.currentContext()
	if !ok {
		return ""
	}
	colour := m.st.pal.AccentAlt
	if c.Accent != "" {
		colour = c.Accent
	}
	return m.st.badgeBase.Background(lipgloss.Color(colour)).Render(c.Name)
}
