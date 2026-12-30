package overview

import (
	"cmp"
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/sessionhost"
	"github.com/contribyard/shipit/internal/skills"
	"github.com/contribyard/shipit/internal/tracking"
	"github.com/contribyard/shipit/internal/usage"
)

var phases = []tracking.Phase{tracking.PhaseBacklog, tracking.PhaseShaping, tracking.PhaseBuild, tracking.PhaseQA, tracking.PhaseShip, tracking.PhaseTAD}

// statusLabel is how the board shows one status: its glyph, glyph tone and
// name. The glyph and name always appear together, so NO_COLOR stays readable.
type statusLabel struct {
	status tracking.Status
	glyph  string
	tone   *tone
	name   string
}

// boardStatuses is the display order of the board list: who has to act
// first. It changes neither tracking.Status values nor the daemon.
var boardStatuses = []statusLabel{
	{tracking.StatusWaitingForUser, "◆", &toneWarning, "Waiting for user"},
	{tracking.StatusFailed, "✕", &toneFailure, "Failed"},
	{tracking.StatusBlocked, "■", &toneWarning, "Blocked"},
	{tracking.StatusRunning, "◐", nil, "Running"},
	{tracking.StatusQueued, "○", &toneDim, "Queued"},
	{tracking.StatusComplete, "✓", &toneSuccess, "Complete"},
}

var statusTones = map[string]*tone{
	"dim": &toneDim, "warning": &toneWarning, "failure": &toneFailure, "success": &toneSuccess,
}

func (l statusLabel) styled(style flow.StatusStyle) statusLabel {
	if style.Icon != "" {
		l.glyph = style.Icon
	}
	if style.Color != "" {
		l.tone = statusTones[style.Color]
	}
	return l
}

func (m *Model) cardStatus(card boardCard) statusLabel {
	phase := declaredPhase(m.saved.flow, card.phase)
	return labelForStatus(card.Status).styled(phase.StatusStyles[string(card.Status)])
}

// boardCard is one displayed card with the phase whose snapshot supplied it.
// A task can have a card in two phases, such as Ship and TAD, so the selection
// is the pair of task and phase.
type boardCard struct {
	tracking.OverviewCard
	phase tracking.Phase
}

// section is one status of the board list with its cards on this page.
type section struct {
	statusLabel
	cards []boardCard
}

type Reader interface {
	Overview(context.Context, tracking.OverviewRequest) (tracking.OverviewSnapshot, error)
	ListProjects(context.Context, tracking.PageRequest) (tracking.Page[tracking.Project], error)
}

// location is one board request. Tab 0 is the Overview of every phase and
// tab i is phases[i-1].
type location struct {
	owner  project.ID
	phase  int
	cursor string
}

type loaded struct {
	location
	board tracking.OverviewSnapshot
	// all holds the merged cards of every phase for the Overview tab.
	all         []boardCard
	projects    tracking.Page[tracking.Project]
	flowPhases  []tracking.Phase
	flow        tracking.FlowView
	activePhase int
	err         error
}

type refreshTick struct{}

// flashFor is how long a flash stays on the Task row.
const flashFor = 3 * time.Second

// flashExpired ends the flash with this sequence number.
type flashExpired struct{ seq int }

type Model struct {
	cardRange     []boardCard
	rangeAnchor   tracking.TaskID
	batch         *batchReview
	launchBatch   func(context.Context, []Dispatch) []string
	ctx           context.Context
	reader        Reader
	selection     location
	automatic     bool
	pages         []string
	inFlight      bool
	saved         loaded
	hasData       bool
	loadErr       error
	width, height int
	card          tracking.TaskID
	cardPhase     tracking.Phase
	project       project.ID
	interactions  interactions
	details       []detailState
	generation    uint64
	dispatch      Dispatch
	// phase harnesses chosen with h in this session.
	manualHarness func(project.ID, tracking.Phase) Harness
	harnesses     map[tracking.Phase]Harness
	// check explains why this terminal cannot dispatch to a harness for a
	// project, or returns nothing. The launch re-checks either way.
	check func(project.ID, Harness) (string, string)
	// launchNote says how a launch in a harness differs from usual, or
	// returns nothing.
	launchNote func(Harness) string
	// profile summarizes the configured launch settings of a project's
	// phase sessions in a harness, or returns nothing.
	profile func(project.ID, Harness, tracking.Phase) string
	// installed reports whether a harness has the current phase skill
	// installed; bundled supplies a skill's text to send it inline.
	installed    func(Harness, string) bool
	bundled      func(string) (string, string, error)
	projectSkill ProjectSkillReader
	resume       tea.Cmd
	help         bool
	helpScroll   int // rows the key overlay is scrolled; help.go owns it
	metricsOpen  bool
	// menu is the open card or phase automation menu; triggerPending fences
	// a confirmed trigger until its reply; result is the result line of the
	// last trigger or move, shown until the next key.
	menu           *triggerMenu
	triggerPending bool
	result         string
	// move is the open Move card picker; movePending fences a board move
	// until its reply; moved is the move the result line reports and undo
	// the move back that line offers, both until the next key or result.
	move        *movePicker
	movePending bool
	moved       *movedLine
	undo        *boardMove
	// pinning fences a pin write until its reply.
	pinning bool
	// palette is how the board draws colour.
	palette Palette
	// query filters the cards of the current tab. It is view state only.
	query     string
	searching bool
	// heading is the selected status header of a collapsed section. At most
	// one of card and heading is set.
	heading tracking.Status
	// collapsed statuses show only their header on every tab and page
	// until they are expanded again. It is display state of this session.
	collapsed map[tracking.Status]bool
	// pendingTabs keeps the displayed labels while a different tab of the
	// same project loads. The board snapshot is cleared on navigation.
	pendingTabs tabLabels
	flowPhases  []tracking.Phase
	// folds keeps collapsed and expanded Summary sections per task for the
	// session. It is view state only.
	folds map[foldKey]bool
	// sessions hosts background harness sessions; live is its latest list
	// and attach a session the person asked to return to. sessionNote says
	// why there are no background sessions.
	sessions    Sessions
	sessionNote string
	live        []sessionhost.Session
	attach      sessionhost.Session
	// finder lists a task's harness conversations; reopen is a confirmed
	// resume of one.
	finder ConversationFinder
	reopen Reopen
	// usageRead reads the open project's token usage and the account's
	// quota; usage is its latest report for usageOwner, read at usageAt.
	// quotaThreshold is the percentage the collapsed metrics warn at.
	usageRead      UsageReader
	quotaThreshold int
	usage          *usage.Report
	usageOwner     project.ID
	usageAt        time.Time
	usageErr       error
	usageInFlight  bool
	// clock is the time usage is read at; nil is the wall clock.
	clock func() time.Time
	// push is the daemon change wait of the open project.
	push push
	// flash answers a key that could not act, on the Task row, until
	// flashFor passes or the next key. flashSeq tells a late expiry from
	// the current flash; flashDelay replaces flashFor in tests.
	flash      string
	flashSeq   int
	flashDelay time.Duration
	// overview is the Overview page last loaded for the open project, so
	// a phase tab's search can say how many cards match there.
	overview *loaded
	// actor pre-fills the audit label of inbox actions: $USER when the
	// overview starts, then the last label entered in this session.
	actor string
}

func New(ctx context.Context, reader Reader, owner project.ID, automatic bool) *Model {
	client, _ := reader.(interactions)
	return &Model{ctx: ctx, reader: reader, interactions: client, selection: location{owner: owner}, automatic: automatic, width: 80, height: 24,
		bundled: skills.Instructions, actor: os.Getenv("USER")}
}

func (m *Model) Init() tea.Cmd {
	// A wait of an earlier program no longer delivers its reply.
	m.stopWatch()
	if m.resume != nil {
		cmd := m.resume
		m.resume = nil
		return tea.Batch(cmd, tick(), m.watch())
	}
	return tea.Batch(m.load(), tick(), m.listSessions(), m.watch())
}

func tick() tea.Cmd {
	return tea.Tick(5*time.Second, func(time.Time) tea.Msg { return refreshTick{} })
}

func (m *Model) load() tea.Cmd {
	if m.inFlight {
		return nil
	}
	m.inFlight = true
	request := m.selection
	phaseList := m.tabPhases()
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(m.ctx, 1900*time.Millisecond)
		defer cancel()
		result := loaded{location: request}
		if request.owner == "" {
			result.projects, result.err = m.reader.ListProjects(ctx, tracking.PageRequest{Cursor: request.cursor})
		} else {
			m.loadBoard(ctx, &result, phaseList)
		}
		return result
	}
}

type flowReader interface {
	Flow(context.Context, project.ID, string) (tracking.FlowView, error)
}

func (m *Model) tabPhases() []tracking.Phase {
	if m.flowPhases == nil {
		return phases
	}
	return m.flowPhases
}

func (m *Model) loadBoard(ctx context.Context, result *loaded, previous []tracking.Phase) {
	result.activePhase = result.phase
	if reader, ok := m.reader.(flowReader); ok {
		view, err := reader.Flow(ctx, result.owner, "")
		if err != nil {
			result.err = err
			return
		}
		result.flow = view
		for _, phase := range view.Definition.Phases {
			result.flowPhases = append(result.flowPhases, tracking.Phase(phase.Name))
		}
		if result.phase != 0 {
			result.activePhase = slices.Index(result.flowPhases, previous[result.phase-1]) + 1
		}
	}
	switch {
	case result.flowPhases == nil && result.activePhase == 0:
		result.board, result.all, result.err = m.readAll(ctx, result.location)
	case result.activePhase == 0:
		result.board, result.err = m.reader.Overview(ctx, tracking.OverviewRequest{
			ProjectID: result.owner, Phase: "overview", After: tracking.TaskID(result.cursor)})
		for _, card := range result.board.Cards {
			result.all = append(result.all, boardCard{card, card.Phase})
		}
	default:
		current := result.flowPhases
		if current == nil {
			current = phases
		}
		result.board, result.err = m.reader.Overview(ctx, tracking.OverviewRequest{
			ProjectID: result.owner, Phase: current[result.activePhase-1], After: tracking.TaskID(result.cursor)})
	}
}

// readAll reads the same page of every phase concurrently and merges the
// cards in phase order. Every phase scans the same task ID range, so the
// Backlog snapshot supplies the shared name, page cursor, counts and metrics.
// Any failed phase fails the whole read rather than showing a partial board.
func (m *Model) readAll(ctx context.Context, at location) (tracking.OverviewSnapshot, []boardCard, error) {
	boards := make([]tracking.OverviewSnapshot, len(phases))
	errs := make([]error, len(phases))
	var wg sync.WaitGroup
	for i, phase := range phases {
		wg.Go(func() {
			boards[i], errs[i] = m.reader.Overview(ctx, tracking.OverviewRequest{ProjectID: at.owner, Phase: phase, After: tracking.TaskID(at.cursor)})
		})
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return tracking.OverviewSnapshot{}, nil, err
	}
	all := []boardCard{}
	for i, board := range boards {
		for _, card := range board.Cards {
			all = append(all, boardCard{card, phases[i]})
		}
	}
	board := boards[0]
	board.Cards = nil
	return board, all, nil
}

// Update handles one message, then starts a reload queued by a change once
// nothing holds it back.
func (m *Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	cmd := m.update(msg)
	return m, tea.Batch(cmd, m.flush())
}

func (m *Model) update(msg tea.Msg) tea.Cmd {
	switch msg := msg.(type) {
	case changed:
		return m.acceptChange(msg)
	case rewait:
		return m.acceptRewait(msg)
	case batchDone:
		m.batch.running = false
		m.batch.lines, m.batch.offset, m.batch.requests = msg, 0, nil
		m.clearRange()
	case loaded:
		m.inFlight = false
		if msg.location != m.selection {
			return m.load()
		}
		m.pendingTabs = tabLabels{}
		if msg.err != nil {
			if m.automatic && errors.Is(msg.err, tracking.ErrNotFound) {
				m.automatic = false
				return m.open(location{})
			}
			m.loadErr = msg.err
			m.clearRange()
			return nil
		}
		m.automatic = false
		if msg.activePhase != m.selection.phase {
			m.clearRange()
		}
		m.flowPhases = msg.flowPhases
		m.selection.phase = msg.activePhase
		m.save(msg)
		m.checkRange()
		return m.loadUsage()
	case triggerDone:
		return m.acceptTrigger(msg)
	case moveDone:
		return m.acceptMove(msg)
	case cardPinned:
		return m.acceptPin(msg)
	case usageLoaded:
		return m.acceptUsage(msg)
	case detailLoaded:
		m.acceptDetail(msg)
	case actionResult:
		return m.acceptAction(msg)
	case conversationsListed:
		m.acceptConversations(msg)
	case sessionsListed:
		m.acceptSessions(msg)
	case sessionEnded:
		return m.acceptEnded(msg)
	case flashExpired:
		if msg.seq == m.flashSeq {
			m.flash = ""
		}
	case tea.WindowSizeMsg:
		m.width, m.height = clamp(msg.Width, 0, 190), clamp(msg.Height, 0, 70)
		m.fitMoved()
	case refreshTick:
		if len(m.details) == 0 {
			return tea.Batch(m.load(), tick(), m.listSessions())
		}
		return tea.Batch(tick(), m.listSessions())
	case tea.PasteMsg:
		if m.move != nil {
			m.move.addNote(msg.Content)
		} else if len(m.details) != 0 {
			m.detail().inputText(msg.Content)
		}
	case tea.KeyPressMsg:
		m.flash = ""
		return m.press(msg)
	}
	return nil
}

// showFlash answers a key that could not act: its text replaces the Task
// row until the flash expires or the next key.
func (m *Model) showFlash(text string) tea.Cmd {
	m.flashSeq++
	m.flash = text
	seq, delay := m.flashSeq, flashFor
	if m.flashDelay != 0 {
		delay = m.flashDelay
	}
	return tea.Tick(delay, func(time.Time) tea.Msg { return flashExpired{seq} })
}

// guarded is the flash of a key that needs a live board while the board
// is stale and a card is selected, or nil when the key can act.
func (m *Model) guarded(key string) tea.Cmd {
	label := key
	switch key {
	case "enter":
		label = "⏎"
	case "g", "s", "c", "h":
	default:
		return nil
	}
	if m.card == "" || m.loadErr == nil {
		return nil
	}
	return m.showFlash(label + " needs a live board · " + m.staleReason() + " · r retries")
}

func (m *Model) save(msg loaded) {
	first := !m.hasData
	m.saved, m.hasData, m.loadErr = msg, true, nil
	if msg.owner != "" && m.selection.phase == 0 {
		m.overview = &msg
	}
	if m.selection.owner == "" {
		items := msg.projects.Items
		if first && len(items) > 0 {
			m.project = items[0].ID
		} else if !slices.ContainsFunc(items, func(p tracking.Project) bool { return p.ID == m.project }) {
			m.project = ""
		}
		return
	}
	if first {
		m.choose(boardCard{})
		m.heading = ""
		if stops := m.stops(); len(stops) > 0 {
			m.focus(stops[0])
		}
		return
	}
	// A refresh keeps the selection by task and phase. On the Overview tab
	// it follows a card that moved to another phase, whichever of the move's
	// reply and the board arrives first. A card that moved into a collapsed
	// status hands the selection to that status header.
	cards := m.sequence()
	i := slices.IndexFunc(cards, m.selected)
	if i < 0 && m.selection.phase == 0 && m.card != "" {
		if i = slices.IndexFunc(cards, func(card boardCard) bool { return card.TaskID == m.card }); i >= 0 {
			m.cardPhase = cards[i].phase
		}
	}
	if i < 0 {
		m.choose(boardCard{})
	} else if status := sectionKey(cards[i]); m.collapsed[status] {
		m.choose(boardCard{})
		m.heading = status
	}
	if !slices.ContainsFunc(m.sections(), func(s section) bool { return s.status == m.heading }) {
		m.heading = ""
	}
}

// reload is a refresh that follows a change: r, or the daemon's change
// wait. On a phase tab it drops the Overview page kept for the search
// note, which the change may have outdated; the periodic tick keeps it,
// and the Overview tab loads it again.
func (m *Model) reload() tea.Cmd {
	if m.selection.phase != 0 {
		m.overview = nil
	}
	return m.load()
}

func (m *Model) open(next location) tea.Cmd {
	m.clearRange()
	if next.owner != m.selection.owner || next.phase == m.selection.phase {
		m.pendingTabs = tabLabels{}
	} else if m.hasData {
		m.pendingTabs = m.tabLabels()
	}
	if next.owner != m.selection.owner {
		m.flowPhases, m.overview = nil, nil
		m.usage, m.usageErr, m.usageOwner = nil, nil, ""
		m.query, m.searching = "", false
	}
	m.selection, m.hasData, m.loadErr = next, false, nil
	m.heading, m.project, m.saved = "", "", loaded{}
	m.choose(boardCard{})
	return tea.Batch(m.load(), m.watch())
}

func (m *Model) key(key string) tea.Cmd {
	if key == "esc" && len(m.cardRange) != 0 {
		m.clearRange()
		return nil
	}
	switch key {
	case "q", "ctrl+c":
		return tea.Quit
	case "r":
		return m.reload()
	case "esc":
		// Esc only dismisses: it clears a search and nothing else.
		m.query = ""
	case "p":
		m.automatic, m.pages = false, nil
		return m.open(location{})
	case "pgup":
		if end := len(m.pages) - 1; end >= 0 {
			m.selection.cursor = m.pages[end]
			m.pages = m.pages[:end]
			return m.open(m.selection)
		}
	case "pgdown":
		next := m.saved.projects.NextCursor
		if m.selection.owner != "" {
			next = string(m.saved.board.Next)
		}
		if next != "" {
			m.pages = append(m.pages, m.selection.cursor)
			m.selection.cursor = next
			return m.open(m.selection)
		}
	default:
		if m.selection.owner == "" {
			return m.pickerKey(key)
		}
		return m.boardKey(key)
	}
	return nil
}

func (m *Model) pickerKey(key string) tea.Cmd {
	items := m.saved.projects.Items
	index := slices.IndexFunc(items, func(p tracking.Project) bool { return p.ID == m.project })
	switch key {
	case "enter":
		if index >= 0 {
			m.pages = nil
			return m.open(location{owner: m.project})
		}
	case "up", "down":
		if len(items) > 0 {
			m.project = items[move(index, len(items), key)].ID
		}
	}
	return nil
}

func (m *Model) boardKey(key string) tea.Cmd {
	switch key {
	case "shift+up", "shift+down":
		m.shiftRange(key)
		return nil
	case "s":
		if len(m.cardRange) > 1 {
			m.openBatch()
			return nil
		}
	case "up", "down", "left", "right", "space", "enter", "F", "shift+f", "i", "c", "g", "R", "shift+r", "shift+R", "P", "shift+p", "shift+P":
		m.clearRange()
	}
	if cmd := m.guarded(key); cmd != nil {
		return cmd
	}

	switch key {
	case "enter":
		if m.heading != "" {
			m.toggle()
		} else if m.hasData && m.loadErr == nil && m.card != "" {
			return m.openDetail(detailLocation{owner: m.selection.owner, task: m.card})
		}
	case "space":
		m.toggle()
	case "i":
		return m.openDetail(detailLocation{owner: m.selection.owner, panel: inbox})
	case "m":
		m.metricsOpen = !m.metricsOpen
	case "F", "shift+f":
		m.searching = true
	case "A", "shift+a", "shift+A":
		return m.openPhaseMenu()
	case "R", "shift+r", "shift+R":
		return m.openCardMenu()
	case "P", "shift+p", "shift+P":
		return m.pinCard()
	case "g":
		m.openBoardMove()
	case "s", "c", "h":
		return m.boardDispatch(key)
	case "tab", "shift+tab":
		step, tabs := 1, len(m.tabPhases())+1
		if key == "shift+tab" {
			step = -1
		}
		m.pages = nil
		return m.open(location{owner: m.selection.owner, phase: (m.selection.phase + step + tabs) % tabs})
	case "left", "right":
		if sections := m.sections(); len(sections) > 0 {
			m.focus(m.first(sections[move(slices.IndexFunc(sections, m.holds), len(sections), key)]))
		}
	case "up", "down":
		if stops := m.stops(); len(stops) > 0 {
			m.focus(stops[move(slices.IndexFunc(stops, m.focused), len(stops), key)])
		}
	}
	return nil
}

// searchKey edits the search query while its input has focus. Text goes to
// the query, never to board shortcuts. Up and Down still move through the
// matching cards, and Tab and Shift-Tab carry the query to another tab.
func (m *Model) searchKey(msg tea.KeyPressMsg) tea.Cmd {
	switch key := msg.String(); key {
	case "esc":
		m.query, m.searching = "", false
	case "enter":
		m.searching = false
	case "backspace":
		_, n := utf8.DecodeLastRuneInString(m.query)
		m.query = m.query[:len(m.query)-n]
	case "ctrl+u":
		m.query = ""
	case "up", "down", "tab", "shift+tab":
		return m.boardKey(key)
	default:
		m.query = appendText(m.query, msg.Text)
	}
	// A narrower query keeps the selected card or collapsed header when it
	// still matches and otherwise selects the first matching row.
	if stops := m.stops(); !slices.ContainsFunc(stops, m.focused) {
		m.focus(stop{})
		if len(stops) > 0 {
			m.focus(stops[0])
		}
	}
	return nil
}

// appendText adds the printable runes of text, keeping s within 256 bytes.
func appendText(s, text string) string { return appendLimited(s, text, 256) }

// appendLimited adds the printable runes of text, keeping s within limit bytes.
func appendLimited(s, text string, limit int) string {
	for _, r := range text {
		if len(s)+utf8.RuneLen(r) > limit {
			break
		}
		if unicode.IsPrint(r) {
			s += string(r)
		}
	}
	return s
}

// toggle collapses the section holding the selection and selects its
// header, or expands a selected collapsed header and selects its first card.
func (m *Model) toggle() {
	sections := m.sections()
	i := slices.IndexFunc(sections, m.holds)
	if i < 0 {
		return
	}
	s := sections[i]
	if m.collapsed == nil {
		m.collapsed = map[tracking.Status]bool{}
	}
	m.collapsed[s.status] = !m.collapsed[s.status]
	m.focus(m.first(s))
}

func move(index, count int, key string) int {
	if index < 0 {
		return 0
	}
	if key == "up" || key == "left" {
		return max(0, index-1)
	}
	return min(count-1, index+1)
}

// cards is every card of the current tab on this page: the merged phases
// on the Overview tab, otherwise the phase snapshot.
func (m *Model) cards() []boardCard {
	if m.selection.phase == 0 {
		return m.saved.all
	}
	cards := make([]boardCard, len(m.saved.board.Cards))
	for i, card := range m.saved.board.Cards {
		cards[i] = boardCard{card, m.tabPhases()[m.selection.phase-1]}
	}
	return cards
}

// matches reports whether a card's text contains the query, ignoring case:
// its title, task ID and summary, and its phase on the Overview tab, where
// rows show it.
func (m *Model) matches(card boardCard) bool {
	return m.matchesOn(card, m.selection.phase)
}

// matchesOn is matches as the given tab, 0 for Overview, would judge it.
func (m *Model) matchesOn(card boardCard, phase int) bool {
	text := card.Title + "\n" + string(card.TaskID) + "\n" + card.Summary + "\n" + string(card.Status)
	if phase == 0 {
		text += "\n" + phaseName(card.phase)
	}
	return strings.Contains(strings.ToLower(text), strings.ToLower(m.query))
}

// byRecency orders cards by their last update, newest first, then by task
// ID. Cards without times, as an older daemon sends them, keep ID order.
func byRecency(a, b boardCard) int {
	if c := b.UpdatedAt.Compare(a.UpdatedAt); c != 0 {
		return c
	}
	return cmp.Compare(a.TaskID, b.TaskID)
}

// sections lists the Pinned section and then the statuses that have
// matching cards on this page, in display order, each with its cards by
// recency. A pinned card is listed only under Pinned.
func (m *Model) sections() []section {
	var sections []section
	all := m.cards()
	for _, label := range append([]statusLabel{pinnedLabel}, m.sectionLabels(all)...) {
		var cards []boardCard
		for _, card := range all {
			if sectionKey(card) == label.status && m.matches(card) {
				cards = append(cards, card)
			}
		}
		if len(cards) > 0 {
			slices.SortStableFunc(cards, byRecency)
			// On Overview the same status can have different styles. Keep
			// the default header then and show overrides on individual cards.
			if label.status != pinnedSection {
				first := m.cardStatus(cards[0])
				if !slices.ContainsFunc(cards[1:], func(card boardCard) bool { return m.cardStatus(card) != first }) {
					label = first
				}
			}
			sections = append(sections, section{label, cards})
		}
	}
	return sections
}

func (m *Model) sectionLabels(cards []boardCard) []statusLabel {
	labels := slices.Clone(boardStatuses)
	phaseStatuses := m.saved.board.PhaseStatuses
	if m.selection.phase != 0 {
		phase := m.tabPhases()[m.selection.phase-1]
		if explicit := phaseStatuses[string(phase)]; len(explicit) != 0 {
			labels = nil
			for _, name := range explicit {
				labels = append(labels, labelForStatus(tracking.Status(name)))
			}
		}
	} else {
		for _, phase := range m.saved.board.FlowPhases {
			for _, name := range phaseStatuses[phase] {
				labels = addStatusLabel(labels, tracking.Status(name))
			}
		}
	}
	for _, card := range cards {
		labels = addStatusLabel(labels, card.Status)
	}
	return labels
}

func addStatusLabel(labels []statusLabel, status tracking.Status) []statusLabel {
	if !slices.ContainsFunc(labels, func(l statusLabel) bool { return l.status == status }) {
		labels = append(labels, labelForStatus(status))
	}
	return labels
}

func labelForStatus(status tracking.Status) statusLabel {
	if i := slices.IndexFunc(boardStatuses, func(l statusLabel) bool { return l.status == status }); i >= 0 {
		return boardStatuses[i]
	}
	return statusLabel{status: status, glyph: "○", name: string(status)}
}

// sequence is every matching card of the page in display order, including
// the cards of collapsed statuses.
func (m *Model) sequence() []boardCard {
	var cards []boardCard
	for _, s := range m.sections() {
		cards = append(cards, s.cards...)
	}
	return cards
}

// stop is one selectable row of the board: a card, or the header of a
// collapsed status when card is empty.
type stop struct {
	card   tracking.TaskID
	phase  tracking.Phase
	status tracking.Status
}

// stops is every selectable row of the page in display order: the matching
// cards of expanded statuses and the headers of collapsed ones.
func (m *Model) stops() []stop {
	var stops []stop
	for _, s := range m.sections() {
		if m.collapsed[s.status] {
			stops = append(stops, stop{status: s.status})
			continue
		}
		for _, card := range s.cards {
			stops = append(stops, stop{card.TaskID, card.phase, s.status})
		}
	}
	return stops
}

// first is the row a section is entered on: its header when collapsed,
// otherwise its first card.
func (m *Model) first(s section) stop {
	if m.collapsed[s.status] {
		return stop{status: s.status}
	}
	return stop{s.cards[0].TaskID, s.cards[0].phase, s.status}
}

func (m *Model) focus(s stop) {
	m.card, m.cardPhase, m.heading = s.card, s.phase, ""
	if s.card == "" {
		m.heading = s.status
	}
}

func (m *Model) focused(s stop) bool {
	return s.card == m.card && s.phase == m.cardPhase && (s.card != "" || s.status == m.heading)
}

// holds reports whether a section holds the selected card or header.
func (m *Model) holds(s section) bool {
	return (m.heading != "" && s.status == m.heading) || slices.ContainsFunc(s.cards, m.selected)
}

func (m *Model) selected(card boardCard) bool {
	return card.TaskID == m.card && card.phase == m.cardPhase
}

func (m *Model) choose(card boardCard) {
	m.card, m.cardPhase = card.TaskID, card.phase
}

func clamp(n, minimum, maximum int) int {
	return max(minimum, min(n, maximum))
}
