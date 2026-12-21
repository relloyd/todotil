package todo

import (
	"errors"
	"fmt"
	"slices"
	"time"
)

// Log persists events and is shared with other processes.
type Log interface {
	// Update locks the log, passes fn the events other processes appended
	// since the last read, and durably appends the events fn returns.
	Update(fn func(foreign []Event) ([]Event, error)) error
	// Poll returns events other processes appended since the last read.
	Poll() ([]Event, error)
}

// Errors returned by Service operations.
var (
	ErrEmpty            = errors.New("entry is empty")
	ErrNotFound         = errors.New("item not found")
	ErrNothingToUndo    = errors.New("nothing to undo")
	ErrJournalDone      = errors.New("journal items can't be completed; promote it first")
	ErrJournalReject    = errors.New("journal items can't be rejected; promote it first")
	ErrCannotRejectDone = errors.New("a completed item can't be rejected; reopen it first")
	ErrRejected         = errors.New("item has been rejected")
	ErrNotInView        = errors.New("item is not in an active view")
	ErrCannotIndent     = errors.New("nothing above to indent under")
	ErrCannotOutdent    = errors.New("already at the top level")
	// ErrConflict means other processes kept changing the same items and
	// the operation gave up retrying.
	ErrConflict = errors.New("the items changed in another process at the same time; try again")
)

// errRetry signals that a commit lost a race and should be recomputed.
var errRetry = errors.New("retry")

const maxRetries = 8

// NeedsConfirmError is returned by Complete when the item has open
// descendants and completion was not forced.
type NeedsConfirmError struct {
	Open     int
	Children []*Item
}

func (e *NeedsConfirmError) Error() string {
	return fmt.Sprintf("item has %d open children", e.Open)
}

// UndoConflictError is returned when something else changed an item since
// the action being undone. The undo entry is dropped.
type UndoConflictError struct {
	Label string
	By    string
}

func (e *UndoConflictError) Error() string {
	who := "something else"
	if e.By != "" {
		who = e.By
	}
	return fmt.Sprintf("can't undo %s: %s changed it since", e.Label, who)
}

// Mutation is one item's change within a transaction. A nil Before is a
// create and a nil After is a delete.
type Mutation struct {
	Before, After *Item
}

// Record is an undoable transaction.
type Record struct {
	Label string
	Muts  []Mutation
}

// SyncSummary describes what a checkbox sync changed.
type SyncSummary struct {
	Created, Rewritten, Removed, Detached, Completed, Rejected, Reopened int
}

// BulkThreshold is how many removals or rewrites in a single sync count as
// a bulk change worth flagging.
const BulkThreshold = 2

// Bulk reports whether the sync removed or rewrote several children at once.
func (s SyncSummary) Bulk() bool { return s.Removed+s.Rewritten >= BulkThreshold }

// Zero reports whether nothing changed.
func (s SyncSummary) Zero() bool { return s == SyncSummary{} }

// Result reports side effects of an operation for the UI.
type Result struct {
	Item      *Item
	Sync      SyncSummary
	Followers int // children that followed a move, or were completed with a parent
}

// Service applies operations to the board, persists them and keeps undo.
type Service struct {
	board     *Board
	log       Log
	undo      []Record
	UndoDepth int
	Now       func() time.Time
	NewID     func(time.Time) string
	NewClaim  func(time.Time) string
	// Actor names who is making changes: an agent name, or "" for the user.
	Actor string
	// AddAtTop makes Add place new items above their siblings instead of
	// below them.
	AddAtTop bool
}

// NewService wraps a board replayed from log.
func NewService(b *Board, log Log, undoDepth int) *Service {
	return &Service{board: b, log: log, UndoDepth: undoDepth, Now: time.Now, NewID: NewID, NewClaim: NewClaimID}
}

// Board returns the current state. Callers must not modify it.
func (s *Service) Board() *Board { return s.board }

// CanUndo reports whether there is anything to undo.
func (s *Service) CanUndo() bool { return len(s.undo) > 0 }

// Sync applies changes other processes have written. It reports whether
// anything changed.
func (s *Service) Sync() (bool, error) {
	if s.log == nil {
		return false, nil
	}
	evs, err := s.log.Poll()
	for _, e := range evs {
		s.board.Replay(e)
	}
	return len(evs) > 0, err
}

// tx stages changes on a copy of the board.
type tx struct {
	s       *Service
	w       *Board
	label   string
	touched []string
	now     time.Time
}

func (s *Service) begin(label string) *tx {
	return &tx{s: s, w: s.board.clone(), label: label, now: s.Now()}
}

// get returns a mutable copy of an item, or nil.
func (t *tx) get(id string) *Item { return t.w.Get(id).Clone() }

func (t *tx) touch(id string) {
	if !slices.Contains(t.touched, id) {
		t.touched = append(t.touched, id)
	}
}

func (t *tx) put(it *Item) {
	t.touch(it.ID)
	t.w.put(it)
}

func (t *tx) del(id string) {
	t.touch(id)
	t.w.del(id)
}

func (t *tx) nextOrder() float64 { return t.w.MaxOrder() + 1 }

// firstOrder returns an order that sorts before every existing item.
func (t *tx) firstOrder() float64 { return t.w.MinOrder() - 1 }

// run applies fn as one transaction against the latest state. If another
// process changes a touched item between computing and writing, fn is run
// again on the new state.
func (s *Service) run(label string, record bool, fn func(t *tx) error) error {
	for attempt := 0; ; attempt++ {
		if _, err := s.Sync(); err != nil {
			return err
		}
		t := s.begin(label)
		if err := fn(t); err != nil {
			return err
		}
		err := s.commit(t, record)
		if !errors.Is(err, errRetry) {
			return err
		}
		if attempt == maxRetries {
			return ErrConflict
		}
	}
}

// commit persists the staged changes. Holding the log lock it first
// replays foreign events; if any touched item changed underneath, it
// returns errRetry and writes nothing.
func (s *Service) commit(t *tx, record bool) error {
	var muts []Mutation
	for _, id := range t.touched {
		before, after := s.board.items[id], t.w.items[id]
		if before.Equal(after) {
			continue
		}
		muts = append(muts, Mutation{Before: before, After: after})
	}
	if len(muts) == 0 {
		return nil
	}
	var txID uint64
	apply := func(foreign []Event) ([]Event, error) {
		for _, e := range foreign {
			s.board.Replay(e)
		}
		for _, m := range muts {
			id := m.After
			if id == nil {
				id = m.Before
			}
			if s.board.items[id.ID] != m.Before {
				return nil, errRetry
			}
		}
		txID = s.board.lastTx + 1
		events := make([]Event, 0, len(muts))
		for _, m := range muts {
			e := Event{Time: t.now, Tx: txID, By: s.Actor}
			if m.After == nil {
				e.Op, e.ID = OpDel, m.Before.ID
			} else {
				e.Op, e.Item = OpPut, m.After
			}
			events = append(events, e)
		}
		return events, nil
	}
	var err error
	if s.log != nil {
		err = s.log.Update(apply)
	} else {
		_, err = apply(nil)
	}
	if err != nil {
		if errors.Is(err, errRetry) {
			return err
		}
		return fmt.Errorf("saving: %w", err)
	}
	for _, m := range muts {
		if m.After == nil {
			s.board.del(m.Before.ID)
			s.board.actor[m.Before.ID] = s.Actor
		} else {
			s.board.put(m.After)
			s.board.actor[m.After.ID] = s.Actor
		}
	}
	s.board.lastTx = txID
	if record && s.UndoDepth > 0 {
		s.undo = append(s.undo, Record{Label: t.label, Muts: muts})
		if over := len(s.undo) - s.UndoDepth; over > 0 {
			s.undo = slices.Delete(s.undo, 0, over)
		}
	}
	return nil
}

// Undo reverts the most recent recorded transaction, provided every item it
// touched is still exactly as that transaction left it.
func (s *Service) Undo() (string, error) {
	if len(s.undo) == 0 {
		return "", ErrNothingToUndo
	}
	rec := s.undo[len(s.undo)-1]
	err := s.run("undo "+rec.Label, false, func(t *tx) error {
		for _, m := range rec.Muts {
			id := m.Before
			if id == nil {
				id = m.After
			}
			if s.board.items[id.ID] != m.After {
				return &UndoConflictError{Label: rec.Label, By: s.board.LastActor(id.ID)}
			}
		}
		for i := len(rec.Muts) - 1; i >= 0; i-- {
			m := rec.Muts[i]
			if m.Before == nil {
				t.del(m.After.ID)
			} else {
				// Restore the snapshot itself, not a clone: the record
				// below this one holds this pointer as its After, and its
				// conflict check relies on that identity.
				t.put(m.Before)
			}
		}
		return nil
	})
	var uc *UndoConflictError
	if err == nil || errors.As(err, &uc) {
		s.undo = s.undo[:len(s.undo)-1]
	}
	if err != nil {
		return "", err
	}
	return rec.Label, nil
}

// SetLinkTitle caches a fetched link title. It is not undoable.
func (s *Service) SetLinkTitle(url, title string) error {
	e := Event{Time: s.Now(), Op: OpLink, URL: url, Title: title, By: s.Actor}
	if s.log != nil {
		err := s.log.Update(func(foreign []Event) ([]Event, error) {
			for _, f := range foreign {
				s.board.Replay(f)
			}
			return []Event{e}, nil
		})
		if err != nil {
			return err
		}
	}
	s.board.links[url] = title
	return nil
}

// Add creates an entry from text, below its siblings or, with AddAtTop,
// above them. childState is used for checkbox children when state is
// Journal.
func (s *Service) Add(text string, state State, parent string, childState State) (Result, error) {
	title, body := SplitText(text)
	if title == "" {
		return Result{}, ErrEmpty
	}
	var id string
	var sum SyncSummary
	err := s.run("add", true, func(t *tx) error {
		it := &Item{
			ID:        s.NewID(t.now),
			Title:     title,
			Body:      body,
			State:     state,
			Parent:    parent,
			Order:     t.nextOrder(),
			Created:   t.now,
			CreatedBy: s.Actor,
		}
		if t.w.Get(parent) == nil {
			it.Parent = ""
		}
		if s.AddAtTop {
			it.Order = t.firstOrder()
		}
		t.put(it)
		id = it.ID
		sum = t.syncBody(it.ID, childState)
		if s.AddAtTop {
			t.raiseSourceKids(it.ID)
		}
		return nil
	})
	if err != nil {
		return Result{}, err
	}
	return Result{Item: s.board.Get(id), Sync: sum}, nil
}

// Edit replaces an item's title and body and syncs its checkbox children.
func (s *Service) Edit(id, text string, childState State) (Result, error) {
	title, body := SplitText(text)
	if title == "" {
		return Result{}, ErrEmpty
	}
	var sum SyncSummary
	err := s.run("edit", true, func(t *tx) error {
		it := t.get(id)
		if it == nil {
			return ErrNotFound
		}
		titleChanged, bodyChanged := it.Title != title, it.Body != body
		it.Title, it.Body = title, body
		t.put(it)
		if titleChanged && it.Source != "" {
			t.updateSourceLine(it)
		}
		sum = SyncSummary{}
		if bodyChanged {
			sum = t.syncBody(id, childState)
		}
		return nil
	})
	if err != nil {
		return Result{}, err
	}
	return Result{Item: s.board.Get(id), Sync: sum}, nil
}

// Move changes an item's state. Moving between Now, Next and Later brings
// open children in the same state along; demoting to Journal does not,
// clears terminal outcomes and ends any active claim. Moving a done or
// rejected item to an active state reopens it.
func (s *Service) Move(id string, target State) (Result, error) {
	res := Result{}
	changed := false
	err := s.run("move to "+target.Label(), true, func(t *tx) error {
		var err error
		res.Followers, changed, err = t.move(id, target)
		return err
	})
	if err != nil || !changed {
		return Result{}, err
	}
	res.Item = s.board.Get(id)
	return res, nil
}

// move stages a state change and returns how many children followed and
// whether anything changed.
func (t *tx) move(id string, target State) (int, bool, error) {
	it := t.get(id)
	if it == nil {
		return 0, false, ErrNotFound
	}
	if target == Journal {
		if it.State == Journal {
			return 0, false, nil
		}
		it.State = Journal
		it.endClaim(EndDemoted, t.now, "")
		t.setDone(it, false)
		return 0, true, nil
	}
	wasOpen, old := it.Open(), it.State
	if wasOpen && old == target {
		return 0, false, nil
	}
	it.State = target
	it.Order = t.nextOrder()
	t.setDone(it, false)
	followers := 0
	if wasOpen {
		var follow func(pid string)
		follow = func(pid string) {
			for _, c := range t.w.Children(pid) {
				if c.State == old && c.Open() {
					cc := c.Clone()
					cc.State = target
					t.put(cc)
					followers++
					follow(c.ID)
				}
			}
		}
		follow(id)
	}
	return followers, true, nil
}

// Delete removes an item. Its children move up to its parent.
func (s *Service) Delete(id string) error {
	return s.run("delete", true, func(t *tx) error {
		it := t.get(id)
		if it == nil {
			return ErrNotFound
		}
		for _, c := range t.w.Children(id) {
			cc := c.Clone()
			cc.Parent = it.Parent
			t.put(cc)
		}
		for _, x := range t.w.sourceKids(id) {
			xc := x.Clone()
			xc.Source, xc.Line = "", 0
			t.put(xc)
		}
		if it.Source != "" {
			t.removeSourceLine(it)
		}
		t.del(id)
		return nil
	})
}

// Direction for Reorder.
type Direction int

const (
	Up Direction = iota
	Down
	Top
	Bottom
)

// Reorder moves an open item among its siblings in its view.
func (s *Service) Reorder(id string, dir Direction) error {
	return s.run("reorder", true, func(t *tx) error {
		it := t.get(id)
		if it == nil {
			return ErrNotFound
		}
		if !it.Open() {
			return ErrNotInView
		}
		sibs := t.w.viewSiblings(it)
		i := slices.IndexFunc(sibs, func(x *Item) bool { return x.ID == id })
		switch {
		case dir == Up && i > 0:
			o := sibs[i-1].Clone()
			it.Order, o.Order = o.Order, it.Order
			t.put(o)
		case dir == Down && i < len(sibs)-1:
			o := sibs[i+1].Clone()
			it.Order, o.Order = o.Order, it.Order
			t.put(o)
		case dir == Top && i > 0:
			it.Order = sibs[0].Order - 1
		case dir == Bottom && i < len(sibs)-1:
			it.Order = sibs[len(sibs)-1].Order + 1
		default:
			return nil
		}
		t.put(it)
		return nil
	})
}

// Indent makes an open item the last child of the sibling above it.
func (s *Service) Indent(id string) error {
	return s.run("indent", true, func(t *tx) error {
		it := t.get(id)
		if it == nil {
			return ErrNotFound
		}
		if !it.Open() {
			return ErrNotInView
		}
		sibs := t.w.viewSiblings(it)
		i := slices.IndexFunc(sibs, func(x *Item) bool { return x.ID == id })
		if i <= 0 {
			return ErrCannotIndent
		}
		it.Parent = sibs[i-1].ID
		it.Order = t.nextOrder()
		t.put(it)
		return nil
	})
}

// Outdent moves an open item up one level in its view, placing it just
// after its old parent. An item whose parent isn't in the same view (a row
// shown at the top with its parent's title as context) is taken out of its
// parent where it stands: giving it the parent's parent instead could put it
// under an item above it in this view, and so indent it.
func (s *Service) Outdent(id string) error {
	return s.run("outdent", true, func(t *tx) error {
		it := t.get(id)
		if it == nil {
			return ErrNotFound
		}
		if !it.Open() {
			return ErrNotInView
		}
		if it.Parent == "" {
			return ErrCannotOutdent
		}
		p := t.w.Get(it.Parent)
		if p == nil || p.State != it.State || !p.Open() {
			it.Parent = ""
			t.put(it)
			return nil
		}
		it.Parent = p.Parent
		it.Order = p.Order + 1
		// The siblings it joins are p's in this view, which for a p shown at
		// the top level aren't all children of p's parent.
		sibs := t.w.viewSiblings(p)
		if i := slices.IndexFunc(sibs, func(x *Item) bool { return x.ID == p.ID }); i >= 0 && i+1 < len(sibs) {
			it.Order = (p.Order + sibs[i+1].Order) / 2
		}
		t.put(it)
		return nil
	})
}

// viewSiblings returns the items displayed at the same level as it in its
// active view, in order.
func (b *Board) viewSiblings(it *Item) []*Item {
	in := func(x *Item) bool { return x.State == it.State && x.Open() }
	var sibs []*Item
	if p := b.Get(it.Parent); p != nil && in(p) {
		for _, c := range b.Children(p.ID) {
			if in(c) {
				sibs = append(sibs, c)
			}
		}
		return sibs
	}
	for _, x := range b.items {
		if !in(x) {
			continue
		}
		if p := b.Get(x.Parent); p == nil || !in(p) {
			sibs = append(sibs, x)
		}
	}
	sortByOrder(sibs)
	return sibs
}

// sourceKids returns the items whose checkbox lines live in id's body.
func (b *Board) sourceKids(id string) []*Item {
	var out []*Item
	for _, x := range b.items {
		if x.Source == id {
			out = append(out, x)
		}
	}
	sortByOrder(out)
	return out
}

// updateSourceLine rewrites the checkbox line backing child so it matches
// the child's title and outcome.
func (t *tx) updateSourceLine(child *Item) {
	src := t.get(child.Source)
	if src == nil {
		return
	}
	for _, l := range ParseCheckboxes(src.Body) {
		if l.Ordinal != child.Line {
			continue
		}
		if mark := checkMark(child); l.Text != child.Title || l.mark() != mark {
			src.Body = setCheckboxLine(src.Body, l.LineNo, child.Title, mark)
			t.put(src)
		}
		return
	}
}

// removeSourceLine deletes child's checkbox line from its source body and
// shifts the ordinals of the lines after it.
func (t *tx) removeSourceLine(child *Item) {
	src := t.get(child.Source)
	if src == nil {
		return
	}
	for _, l := range ParseCheckboxes(src.Body) {
		if l.Ordinal != child.Line {
			continue
		}
		src.Body = removeLine(src.Body, l.LineNo)
		t.put(src)
		for _, k := range t.w.sourceKids(src.ID) {
			if k.ID != child.ID && k.Line > child.Line {
				kc := k.Clone()
				kc.Line--
				t.put(kc)
			}
		}
		return
	}
}

// syncBody reconciles the checkbox lines in id's body with its checkbox
// children. The body is the source of truth for wording and, since the body
// was just edited, for any state the user changed on a line.
func (t *tx) syncBody(id string, childState State) SyncSummary {
	var sum SyncSummary
	note := t.w.Get(id)
	if note == nil {
		return sum
	}
	lines := ParseCheckboxes(note.Body)
	kids := t.w.sourceKids(id)
	// New children join the note's state; for a journal note they join
	// their open siblings, falling back to the state the caller chose.
	if note.State.Active() {
		childState = note.State
	} else if i := slices.IndexFunc(kids, (*Item).Open); i >= 0 {
		childState = kids[i].State
	}
	if !childState.Active() {
		childState = Now
	}
	match := MatchCheckboxes(lines, kids)

	orderOf := make([]float64, len(lines))
	has := make([]bool, len(lines))
	for i, j := range match {
		if j >= 0 {
			orderOf[i], has[i] = kids[j].Order, true
		}
	}
	for i, l := range lines {
		if j := match[i]; j >= 0 {
			c := kids[j].Clone()
			if c.Title != l.Text {
				c.Title = l.Text
				sum.Rewritten++
			}
			c.Line = l.Ordinal
			if mark := l.mark(); mark != checkMark(c) && c.State.Active() {
				switch mark {
				case markDone:
					c.markDone(t.now, t.s.Actor)
					sum.Completed++
				case markRejected:
					c.markRejected(t.now, t.s.Actor)
					sum.Rejected++
				default:
					c.clearOutcome()
					sum.Reopened++
				}
			}
			t.put(c)
			continue
		}
		c := &Item{
			ID:        t.s.NewID(t.now),
			Title:     l.Text,
			State:     childState,
			Parent:    id,
			Source:    id,
			Line:      l.Ordinal,
			Created:   t.now,
			CreatedBy: t.s.Actor,
			Order:     t.orderBetween(orderOf, has, i),
		}
		switch l.mark() {
		case markDone:
			c.markDone(t.now, t.s.Actor)
		case markRejected:
			c.markRejected(t.now, t.s.Actor)
		}
		orderOf[i], has[i] = c.Order, true
		t.put(c)
		sum.Created++
	}
	used := map[int]bool{}
	for _, j := range match {
		used[j] = true
	}
	for j, k := range kids {
		if used[j] {
			continue
		}
		if k.Done() || k.Rejected() {
			kc := k.Clone()
			kc.Source, kc.Line = "", 0
			t.put(kc)
			sum.Detached++
			continue
		}
		for _, gc := range t.w.Children(k.ID) {
			gcc := gc.Clone()
			gcc.Parent = k.Parent
			t.put(gcc)
		}
		t.del(k.ID)
		sum.Removed++
	}
	return sum
}

// raiseSourceKids moves id's checkbox children above every other item,
// keeping their line order. A journal note's children show at the top level
// of an active list, so without this they would land at its bottom.
func (t *tx) raiseSourceKids(id string) {
	kids := t.w.sourceKids(id)
	base := t.firstOrder() - float64(len(kids))
	for i, k := range kids {
		kc := k.Clone()
		kc.Order = base + float64(i)
		t.put(kc)
	}
}

// orderBetween picks an order for a new checkbox child at line i so that it
// sits between the children of its neighbouring lines.
func (t *tx) orderBetween(orderOf []float64, has []bool, i int) float64 {
	prev, next := -1, -1
	for k := i - 1; k >= 0; k-- {
		if has[k] {
			prev = k
			break
		}
	}
	for k := i + 1; k < len(has); k++ {
		if has[k] {
			next = k
			break
		}
	}
	switch {
	case prev >= 0 && next >= 0 && orderOf[prev] < orderOf[next]:
		return (orderOf[prev] + orderOf[next]) / 2
	case prev < 0 && next >= 0:
		return orderOf[next] - 1
	}
	return t.nextOrder()
}
