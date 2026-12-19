package tui

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/url"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"time"

	"charm.land/bubbles/v2/help"
	"charm.land/bubbles/v2/key"
	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"charm.land/glamour/v2"

	"github.com/roehrijn/dev-inbox/internal/api"
	"github.com/roehrijn/dev-inbox/internal/derive"
	"github.com/roehrijn/dev-inbox/internal/model"
)

const (
	debounceDelay = 300 * time.Millisecond
	retryDelay    = 2 * time.Second
	flashDuration = 3 * time.Second
)

var sectionTitles = map[model.Section]string{
	model.SectionReviewRequested:  "Review requested",
	model.SectionNeedsAction:      "Needs action",
	model.SectionReadyToMerge:     "Ready to merge",
	model.SectionDrafts:           "Your drafts",
	model.SectionWaitingForReview: "Waiting for review",
	model.SectionInvolved:         "Involved",
	sectionHiddenMine:             "Hidden until new activity",
	sectionHiddenOthers:           "Hidden until new activity",
}

// displaySections lists all sections in display order: model.Sections, then the hidden sections.
var displaySections = append(slices.Clone(model.Sections), hiddenSections[:]...)

type (
	connMsg struct{ connected bool }
	// eventMsg reports a published event; key is nil when the event could not be decoded.
	eventMsg      struct{ key *model.PRKey }
	relistMsg     struct{}
	tickMsg       struct{}
	clearFlashMsg struct{ seq int }
	flashMsg      struct {
		text string
		err  bool
	}
	// hiddenMsg reports the outcome of hiding or unhiding a PR.
	hiddenMsg struct {
		text   string
		failed bool
	}
	listMsg struct {
		seq  int
		resp api.ListResponse
		err  error
		at   time.Time
	}
	detailMsg struct {
		key  model.PRKey
		item *api.InboxItem
		err  error
	}
	// pluginsMsg carries the names of the services that answered the latest ping.
	pluginsMsg struct{ names []string }
)

type section struct {
	id    model.Section
	items []api.InboxItem
	// depth holds the stack depth of each item, see nestStacks.
	depth []int
	// hidden counts the PRs of the section left out of items, see hiddenFromList.
	hidden int
}

// entry is a cursor position: a PR row, or the header of a collapsed section (row -1).
// sec indexes app.sections.
type entry struct {
	sec, row int
}

// detailSig identifies what the detail viewport currently shows, to skip needless re-renders.
type detailSig struct {
	entry
	key   model.PRKey
	width int
	dark  bool
	rev   int
}

type rendererKey struct {
	width int
	dark  bool
}

type markdownKey struct {
	body string
	rendererKey
}

type app struct {
	ctx      context.Context
	be       backend
	natsURL  string
	now      func() time.Time
	open     func(url string) error
	debounce time.Duration
	retry    time.Duration

	width, height int
	dark          bool
	st            styles
	keys          keyMap
	help          help.Model

	connected     bool
	loaded        bool
	listErr       error
	refreshedAt   time.Time
	listSeq       int
	appliedSeq    int
	relistPending bool

	viewer model.Viewer
	// items is the latest list, kept to regroup it when the view changes.
	items     []api.InboxItem
	sections  []section
	collapsed map[model.Section]bool
	tab       int
	tabs      [len(tabDefs)]tabState
	// showAll selects the "all" view of the Others' PRs tab instead of "needs me".
	showAll bool
	plugins []string

	showDetail  bool
	viewport    viewport.Model
	details     map[model.PRKey]*api.InboxItem
	detailErrs  map[model.PRKey]error
	inflight    map[model.PRKey]bool
	detailStale bool
	detailSig   detailSig
	renderers   map[rendererKey]*glamour.TermRenderer
	markdown    map[markdownKey]string
	// rev changes whenever data shown in the detail pane may have changed.
	rev int

	flash    string
	flashErr bool
	flashSeq int

	// picker is the open link picker, nil while closed.
	picker *linkPicker
}

func newApp(ctx context.Context, be backend, natsURL string) *app {
	a := &app{
		ctx:        ctx,
		be:         be,
		natsURL:    natsURL,
		now:        time.Now,
		open:       openURL,
		debounce:   debounceDelay,
		retry:      retryDelay,
		keys:       newKeyMap(),
		help:       help.New(),
		collapsed:  map[model.Section]bool{sectionHiddenMine: true, sectionHiddenOthers: true},
		viewport:   viewport.New(),
		details:    map[model.PRKey]*api.InboxItem{},
		detailErrs: map[model.PRKey]error{},
		inflight:   map[model.PRKey]bool{},
		renderers:  map[rendererKey]*glamour.TermRenderer{},
		markdown:   map[markdownKey]string{},
	}
	// Narrower than the default four spaces so the full help fits 120 columns.
	a.help.FullSeparator = "   "
	a.viewport.FillHeight = true
	for _, id := range displaySections {
		a.sections = append(a.sections, section{id: id})
	}
	a.setDark(true)
	return a
}

func (a *app) Init() tea.Cmd {
	return tea.Batch(tea.RequestBackgroundColor, minuteTick())
}

func (a *app) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	var cmds []tea.Cmd
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		a.width, a.height = msg.Width, msg.Height
		a.help.SetWidth(msg.Width)
	case tea.BackgroundColorMsg:
		a.setDark(msg.IsDark())
	case tea.KeyPressMsg:
		cmds = append(cmds, a.handleKey(msg))
	case connMsg:
		a.connected = msg.connected
		if msg.connected {
			// Events may have been missed while disconnected.
			a.forgetDetails(nil)
			cmds = append(cmds, a.relist(), a.pingPlugins())
		} else {
			a.plugins = nil
		}
	case eventMsg:
		cmds = append(cmds, a.handleEvent(msg.key))
	case relistMsg:
		a.relistPending = false
		cmds = append(cmds, a.relist())
	case listMsg:
		cmds = append(cmds, a.handleList(msg))
	case detailMsg:
		delete(a.inflight, msg.key)
		if msg.err != nil {
			a.detailErrs[msg.key] = msg.err
		} else {
			a.details[msg.key] = msg.item
			delete(a.detailErrs, msg.key)
		}
		a.rev++
	case flashMsg:
		cmds = append(cmds, a.setFlash(msg.text, msg.err))
	case hiddenMsg:
		cmds = append(cmds, a.setFlash(msg.text, msg.failed))
		if msg.failed {
			// Undoes the optimistic move of the row.
			cmds = append(cmds, a.relist())
		}
	case clearFlashMsg:
		if msg.seq == a.flashSeq {
			a.flash = ""
		}
	case pluginsMsg:
		a.plugins = msg.names
	case tickMsg:
		a.rev++
		cmds = append(cmds, minuteTick(), a.pingPlugins())
	}
	a.move(0)
	a.ensureVisible()
	cmds = append(cmds, a.syncDetail())
	return a, tea.Batch(cmds...)
}

func (a *app) setDark(dark bool) {
	a.dark = dark
	a.st = newStyles(dark)
	a.help.Styles = a.st.help
}

func minuteTick() tea.Cmd {
	return tea.Tick(time.Minute, func(time.Time) tea.Msg { return tickMsg{} })
}

func (a *app) setFlash(text string, isErr bool) tea.Cmd {
	a.flash, a.flashErr = text, isErr
	a.flashSeq++
	seq := a.flashSeq
	return tea.Tick(flashDuration, func(time.Time) tea.Msg { return clearFlashMsg{seq: seq} })
}

func (a *app) handleKey(msg tea.KeyPressMsg) tea.Cmd {
	if a.picker != nil {
		return a.handlePickerKey(msg)
	}
	k := a.keys
	sel, hasSel := a.selected()
	switch {
	case key.Matches(msg, k.Quit):
		return tea.Quit
	case key.Matches(msg, k.Help):
		a.help.ShowAll = !a.help.ShowAll
	case key.Matches(msg, k.Back):
		if a.help.ShowAll {
			a.help.ShowAll = false
		} else {
			a.showDetail = false
		}
	case key.Matches(msg, k.Up):
		a.move(-1)
	case key.Matches(msg, k.Down):
		a.move(1)
	case key.Matches(msg, k.Top):
		a.cur().cursor = 0
	case key.Matches(msg, k.Bottom):
		a.cur().cursor = max(len(a.entries())-1, 0)
	case key.Matches(msg, k.NextTab):
		a.selectTab(a.tab + 1)
	case key.Matches(msg, k.PrevTab):
		a.selectTab(a.tab - 1)
	case key.Matches(msg, k.JumpTab):
		a.selectTab(int(msg.String()[0] - '1'))
	case key.Matches(msg, k.ToggleAll):
		if a.tab == tabOthers {
			a.showAll = !a.showAll
			a.regroup()
		}
	case key.Matches(msg, k.Toggle):
		if hasSel {
			a.setCollapsed(sel.sec, sel.row >= 0)
		}
	case key.Matches(msg, k.Collapse):
		if hasSel && sel.row >= 0 {
			a.setCollapsed(sel.sec, true)
		}
	case key.Matches(msg, k.Expand):
		if hasSel && sel.row < 0 {
			a.setCollapsed(sel.sec, false)
		}
	case key.Matches(msg, k.Open):
		if hasSel && sel.row < 0 {
			a.setCollapsed(sel.sec, false)
		} else if it := a.selectedItem(); it != nil {
			return a.openCmd(prURL(it.PR))
		}
	case key.Matches(msg, k.OpenLink):
		if it := a.selectedItem(); it != nil {
			return a.openLinks(*it)
		}
	case key.Matches(msg, k.Copy):
		if it := a.selectedItem(); it != nil {
			u := prURL(it.PR)
			return tea.Batch(tea.SetClipboard(u), a.setFlash("copied "+u, false))
		}
	case key.Matches(msg, k.Hide):
		if it := a.selectedItem(); it != nil {
			return a.toggleHidden(*it)
		}
	case key.Matches(msg, k.Detail):
		a.showDetail = !a.showDetail
	case key.Matches(msg, k.ScrollDown):
		a.viewport.ScrollDown(3)
	case key.Matches(msg, k.ScrollUp):
		a.viewport.ScrollUp(3)
	case key.Matches(msg, k.PageDown):
		a.viewport.HalfPageDown()
	case key.Matches(msg, k.PageUp):
		a.viewport.HalfPageUp()
	case key.Matches(msg, k.Refresh):
		if !a.connected {
			return a.setFlash("not connected to the daemon", true)
		}
		clear(a.detailErrs)
		a.detailStale = true
		return a.relist()
	}
	return nil
}

// toggleHidden hides it, the selected PR, until something new happens in it, or unhides it.
// The row moves at once and the cursor goes to the nearest PR left, as when a PR disappears;
// the list that follows the daemon's pr.annotated event replaces the guess.
func (a *app) toggleHidden(it api.InboxItem) tea.Cmd {
	if !a.connected {
		return a.setFlash("not connected to the daemon", true)
	}
	k := it.PR.Key
	ann := derive.HiddenAnnotation(it.PR, it.Classification)
	verb, done := "hide", "hid "+k.String()+" until something new"
	if it.Hidden {
		ann = model.Annotation{PR: k, Key: derive.HiddenKey, Value: json.RawMessage("null")}
		verb, done = "unhide", "unhid "+k.String()
	}

	an := a.anchorOf(a.tab)
	// The list may share its backing array with the backend's response.
	a.items = slices.Clone(a.items)
	for i := range a.items {
		if a.items[i].PR.Key == k {
			a.items[i].Hidden = !it.Hidden
		}
	}
	a.regroup()
	a.restore(a.tab, anchor{keys: an.keys[1:]})

	be, ctx := a.be, a.ctx
	return func() tea.Msg {
		if err := be.Annotate(ctx, ann); err != nil {
			return hiddenMsg{text: verb + " " + k.String() + ": " + err.Error(), failed: true}
		}
		return hiddenMsg{text: done}
	}
}

func (a *app) openCmd(u string) tea.Cmd {
	open := a.open
	return func() tea.Msg {
		if err := open(u); err != nil {
			return flashMsg{text: "open browser: " + err.Error(), err: true}
		}
		return flashMsg{text: "opened " + u}
	}
}

func prURL(pr model.PR) string {
	if pr.URL != "" {
		return pr.URL
	}
	return fmt.Sprintf("https://github.com/%s/%s/pull/%d", pr.Key.Owner, pr.Key.Repo, pr.Key.Number)
}

func webURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Host != ""
}

func openURL(raw string) error {
	if !webURL(raw) {
		return fmt.Errorf("refusing to open %q", raw)
	}
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", raw)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", raw)
	default:
		cmd = exec.Command("xdg-open", raw)
	}
	return cmd.Run()
}

// relist requests the inbox and, if marked stale, the PR shown in the detail pane.
func (a *app) relist() tea.Cmd {
	if !a.connected {
		return nil
	}
	a.listSeq++
	seq, be, ctx := a.listSeq, a.be, a.ctx
	cmds := []tea.Cmd{func() tea.Msg {
		resp, err := be.List(ctx)
		return listMsg{seq: seq, resp: resp, err: err, at: time.Now()}
	}}
	if a.detailStale {
		a.detailStale = false
		if k, ok := a.detailKey(); ok {
			cmds = append(cmds, a.fetchDetail(k))
		}
	}
	return tea.Batch(cmds...)
}

// pingPlugins asks the NATS services which of them are alive, off the UI goroutine.
func (a *app) pingPlugins() tea.Cmd {
	if !a.connected {
		return nil
	}
	be, ctx := a.be, a.ctx
	return func() tea.Msg { return pluginsMsg{names: be.Plugins(ctx)} }
}

func (a *app) scheduleRelist(d time.Duration) tea.Cmd {
	if a.relistPending {
		return nil
	}
	a.relistPending = true
	return tea.Tick(d, func(time.Time) tea.Msg { return relistMsg{} })
}

func (a *app) fetchDetail(k model.PRKey) tea.Cmd {
	a.inflight[k] = true
	be, ctx := a.be, a.ctx
	return func() tea.Msg {
		resp, err := be.Get(ctx, k)
		return detailMsg{key: k, item: resp.Item, err: err}
	}
}

// handleEvent coalesces bursts of events into one re-list after the debounce delay.
func (a *app) handleEvent(k *model.PRKey) tea.Cmd {
	a.forgetDetails(k)
	return a.scheduleRelist(a.debounce)
}

// forgetDetails drops cached details of k, or of all PRs when k is nil. The PR in the
// detail pane is kept on screen and marked stale so the next re-list refreshes it.
func (a *app) forgetDetails(k *model.PRKey) {
	cur, hasCur := a.detailKey()
	match := func(dk model.PRKey) bool {
		return (k == nil || sameKey(dk, *k)) && (!hasCur || dk != cur)
	}
	maps.DeleteFunc(a.details, func(dk model.PRKey, _ *api.InboxItem) bool { return match(dk) })
	maps.DeleteFunc(a.detailErrs, func(dk model.PRKey, _ error) bool { return match(dk) })
	if hasCur && (k == nil || sameKey(cur, *k)) {
		a.detailStale = true
	}
}

func sameKey(x, y model.PRKey) bool {
	return x.Number == y.Number && strings.EqualFold(x.Owner, y.Owner) && strings.EqualFold(x.Repo, y.Repo)
}

func (a *app) handleList(msg listMsg) tea.Cmd {
	if msg.seq < a.appliedSeq {
		return nil
	}
	a.appliedSeq = msg.seq
	if msg.err != nil {
		a.listErr = msg.err
		return a.scheduleRelist(a.retry)
	}
	a.listErr = nil
	a.loaded = true
	a.refreshedAt = msg.at
	a.applyList(msg.resp)
	return nil
}

func (a *app) applyList(resp api.ListResponse) {
	a.viewer = resp.Viewer
	a.items = resp.Items
	present := map[model.PRKey]bool{}
	for _, it := range resp.Items {
		present[it.PR.Key] = true
	}
	for k := range a.details {
		if !present[k] {
			delete(a.details, k)
			delete(a.detailErrs, k)
		}
	}
	a.regroup()
}

// regroup rebuilds the sections from the latest list and moves every tab's cursor back to
// the PR it was on.
func (a *app) regroup() {
	var anchors [len(tabDefs)]anchor
	for ti := range anchors {
		anchors[ti] = a.anchorOf(ti)
	}
	a.sections = groupItems(a.items, a.showAll)
	a.rev++
	for ti, an := range anchors {
		a.restore(ti, an)
	}
}

// hiddenFromList reports whether it is kept out of the list. Own PRs and PRs that need
// the viewer are always listed. Other PRs are hidden in the "needs me" view, and in the
// "all" view when their score is negative.
func hiddenFromList(it api.InboxItem, all bool) bool {
	if it.NeedsMe || sectionTab[it.Section] != tabOthers {
		return false
	}
	return !all || it.Score < 0
}

// groupItems sorts items into displaySections order; inside a section the highest score
// comes first, then the most recently updated, and stacked PRs follow the PR they are
// stacked on. Items without a known model section are dropped. Hidden items go to the
// hidden section of their tab whatever the view and score. The other PRs of a stack all go
// to the section of its bottom-most PR; they are listed when any of them is listed on its
// own, that is does not match hiddenFromList, and only counted in section.hidden otherwise.
func groupItems(items []api.InboxItem, all bool) []section {
	secs := make([]section, len(displaySections))
	idx := map[model.Section]int{}
	for i, id := range displaySections {
		secs[i].id = id
		idx[id] = i
	}
	heads := map[branch]int{}
	for n, it := range items {
		if slices.Contains(model.Sections, it.Section) && !it.Hidden && it.PR.HeadRef != "" {
			heads[branchOf(it.PR.Key, it.PR.HeadRef)] = n
		}
	}
	root := make([]int, len(items))
	listed := map[int]bool{}
	for n, it := range items {
		if !slices.Contains(model.Sections, it.Section) || it.Hidden {
			continue
		}
		root[n] = stackRoot(items, heads, n)
		listed[root[n]] = listed[root[n]] || !hiddenFromList(it, all)
	}
	for n, it := range items {
		switch {
		case !slices.Contains(model.Sections, it.Section):
		case it.Hidden:
			i := idx[hiddenSections[sectionTab[it.Section]]]
			secs[i].items = append(secs[i].items, it)
		case listed[root[n]]:
			i := idx[items[root[n]].Section]
			secs[i].items = append(secs[i].items, it)
		default:
			secs[idx[items[root[n]].Section]].hidden++
		}
	}
	for i := range secs {
		s := &secs[i]
		slices.SortStableFunc(s.items, func(x, y api.InboxItem) int {
			if c := cmp.Compare(y.Score, x.Score); c != 0 {
				return c
			}
			if c := y.PR.UpdatedAt.Compare(x.PR.UpdatedAt); c != 0 {
				return c
			}
			return cmp.Compare(x.PR.Key.String(), y.PR.Key.String())
		})
		s.items, s.depth = nestStacks(s.items)
	}
	return secs
}

type branch struct{ owner, repo, ref string }

func branchOf(k model.PRKey, ref string) branch {
	return branch{strings.ToLower(k.Owner), strings.ToLower(k.Repo), ref}
}

// stackRoot returns the bottom-most PR of the stack item n is in, following base branches
// through heads, or n itself when the stack is a cycle.
func stackRoot(items []api.InboxItem, heads map[branch]int, n int) int {
	r := n
	for range items {
		it := items[r]
		p, ok := heads[branchOf(it.PR.Key, it.PR.BaseRef)]
		if !ok || it.PR.BaseRef == "" || p == r {
			return r
		}
		r = p
	}
	return n
}

// nestStacks moves every PR whose base branch is the head branch of another of items, in
// the same repository, right behind that PR, keeping the order of items among siblings.
// It returns the reordered items and the depth of each: 0 for a PR not stacked on one of
// items, the parent's depth plus one otherwise.
func nestStacks(items []api.InboxItem) ([]api.InboxItem, []int) {
	heads := map[branch]int{}
	for i, it := range items {
		if it.PR.HeadRef != "" {
			heads[branchOf(it.PR.Key, it.PR.HeadRef)] = i
		}
	}
	children := make([][]int, len(items))
	stacked := make([]bool, len(items))
	for i, it := range items {
		if p, ok := heads[branchOf(it.PR.Key, it.PR.BaseRef)]; ok && it.PR.BaseRef != "" && p != i {
			children[p] = append(children[p], i)
			stacked[i] = true
		}
	}
	out := make([]api.InboxItem, 0, len(items))
	depth := make([]int, 0, len(items))
	done := make([]bool, len(items))
	var visit func(i, d int)
	visit = func(i, d int) {
		if done[i] {
			return
		}
		done[i] = true
		out = append(out, items[i])
		depth = append(depth, d)
		for _, c := range children[i] {
			visit(c, d+1)
		}
	}
	for i := range items {
		if !stacked[i] {
			visit(i, 0)
		}
	}
	// PRs stacked in a cycle have no root.
	for i := range items {
		visit(i, 0)
	}
	return out, depth
}

// total counts all PRs, hidden ones included.
func (a *app) total() int {
	n := 0
	for _, s := range a.sections {
		n += len(s.items) + s.hidden
	}
	return n
}

// entries lists the cursor positions of the active tab: rows of expanded sections and
// headers of collapsed ones. Empty sections are skipped.
func (a *app) entries() []entry { return a.entriesOf(a.tab) }

func (a *app) entriesOf(ti int) []entry {
	var es []entry
	for _, si := range a.tabSections(ti) {
		s := a.sections[si]
		switch {
		case len(s.items) == 0:
		case a.collapsed[s.id]:
			es = append(es, entry{sec: si, row: -1})
		default:
			for ri := range s.items {
				es = append(es, entry{sec: si, row: ri})
			}
		}
	}
	return es
}

func (a *app) selected() (entry, bool) { return a.selectedIn(a.tab) }

func (a *app) selectedIn(ti int) (entry, bool) {
	es := a.entriesOf(ti)
	if len(es) == 0 {
		return entry{}, false
	}
	return es[min(max(a.tabs[ti].cursor, 0), len(es)-1)], true
}

func (a *app) selectedItem() *api.InboxItem {
	e, ok := a.selected()
	if !ok || e.row < 0 {
		return nil
	}
	return &a.sections[e.sec].items[e.row]
}

// detailKey returns the PR shown in the detail pane.
func (a *app) detailKey() (model.PRKey, bool) {
	if !a.showDetail {
		return model.PRKey{}, false
	}
	if it := a.selectedItem(); it != nil {
		return it.PR.Key, true
	}
	return model.PRKey{}, false
}

func (a *app) move(delta int) {
	a.cur().cursor += delta
	a.clamp(a.tab)
}

// setCollapsed folds section si and puts the cursor on its header, or unfolds it and
// puts the cursor on its first row.
func (a *app) setCollapsed(si int, collapsed bool) {
	a.collapsed[a.sections[si].id] = collapsed
	for i, e := range a.entries() {
		if e.sec == si {
			a.cur().cursor = i
			return
		}
	}
}
