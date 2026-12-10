package overview

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/sessionhost"
	"github.com/contribyard/shipit/internal/skills"
	"github.com/contribyard/shipit/internal/tracking"
)

var phases = []tracking.Phase{tracking.PhaseBacklog, tracking.PhaseShaping, tracking.PhaseBuild, tracking.PhaseQA, tracking.PhaseShip, tracking.PhaseTAD}

// statusLabel is how the board shows one status: its glyph, glyph style and
// name. The glyph and name always appear together, so NO_COLOR stays readable.
type statusLabel struct {
	status tracking.Status
	glyph  string
	style  []sgr
	name   string
}

// boardStatuses is the display order of the board list: who has to act
// first. It changes neither tracking.Status values nor the daemon.
var boardStatuses = []statusLabel{
	{tracking.StatusWaitingForUser, "◆", []sgr{sgrYellow}, "Waiting for user"},
	{tracking.StatusFailed, "✕", []sgr{sgrRed}, "Failed"},
	{tracking.StatusBlocked, "■", []sgr{sgrYellow}, "Blocked"},
	{tracking.StatusRunning, "◐", nil, "Running"},
	{tracking.StatusQueued, "○", []sgr{sgrFaint}, "Queued"},
	{tracking.StatusComplete, "✓", []sgr{sgrGreen}, "Complete"},
}

// boardCard is one displayed card with the phase whose snapshot supplied it.
// A delivered task can have both a Ship and a TAD card, so the selection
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
	all      []boardCard
	projects tracking.Page[tracking.Project]
	err      error
}

type refreshTick struct{}

type Model struct {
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
	handoff       NativeHandoff
	dispatch      Dispatch
	// roles reads the configured role harnesses; harnesses holds the
	// phase harnesses chosen with h in this session.
	roles     func(project.ID) map[string]Harness
	harnesses map[tracking.Phase]Harness
	// check explains why this terminal cannot dispatch to a harness for a
	// project, or returns nothing. The launch re-checks either way.
	check func(project.ID, Harness) (string, string)
	// launchNote says how a launch in a harness differs from usual, or
	// returns nothing.
	launchNote func(Harness) string
	// installed reports whether a harness has the current phase skill
	// installed; bundled supplies a skill's text to send it inline.
	installed   func(Harness, string) bool
	bundled     func(string) (string, string, error)
	resume      tea.Cmd
	help        bool
	metricsOpen bool
	// query filters the cards of the current tab. It is view state only.
	query     string
	searching bool
	// counts are the latest whole-project phase counts of the open project.
	// They stay visible while another phase of the same project loads.
	counts map[tracking.Phase]int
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
}

func New(ctx context.Context, reader Reader, owner project.ID, automatic bool) *Model {
	client, _ := reader.(interactions)
	return &Model{ctx: ctx, reader: reader, interactions: client, selection: location{owner: owner}, automatic: automatic, width: 80, height: 24,
		bundled: skills.Instructions}
}

func (m *Model) Init() tea.Cmd {
	if m.resume != nil {
		cmd := m.resume
		m.resume = nil
		return tea.Batch(cmd, tick())
	}
	return tea.Batch(m.load(), tick(), m.listSessions())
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
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(m.ctx, 1900*time.Millisecond)
		defer cancel()
		result := loaded{location: request}
		switch {
		case request.owner == "":
			result.projects, result.err = m.reader.ListProjects(ctx, tracking.PageRequest{Cursor: request.cursor})
		case request.phase == 0:
			result.board, result.all, result.err = m.readAll(ctx, request)
		default:
			result.board, result.err = m.reader.Overview(ctx, tracking.OverviewRequest{ProjectID: request.owner, Phase: phases[request.phase-1], After: tracking.TaskID(request.cursor)})
		}
		return result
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

func (m *Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case loaded:
		m.inFlight = false
		if msg.location != m.selection {
			return m, m.load()
		}
		if msg.err != nil {
			if m.automatic && errors.Is(msg.err, tracking.ErrNotFound) {
				m.automatic = false
				return m, m.open(location{})
			}
			m.loadErr = msg.err
			return m, nil
		}
		m.automatic = false
		m.save(msg)
	case detailLoaded:
		m.acceptDetail(msg)
	case actionResult:
		return m, m.acceptAction(msg)
	case conversationsListed:
		m.acceptConversations(msg)
	case sessionsListed:
		m.acceptSessions(msg)
	case sessionEnded:
		return m, m.acceptEnded(msg)
	case tea.WindowSizeMsg:
		m.width, m.height = clamp(msg.Width, 0, 190), clamp(msg.Height, 0, 70)
	case refreshTick:
		if len(m.details) == 0 {
			return m, tea.Batch(m.load(), tick(), m.listSessions())
		}
		return m, tea.Batch(tick(), m.listSessions())
	case tea.PasteMsg:
		if len(m.details) != 0 {
			m.detail().inputText(msg.Content)
		}
	case tea.KeyPressMsg:
		return m, m.press(msg)
	}
	return m, nil
}

func (m *Model) save(msg loaded) {
	first := !m.hasData
	m.saved, m.hasData, m.loadErr = msg, true, nil
	if m.selection.owner == "" {
		items := msg.projects.Items
		if first && len(items) > 0 {
			m.project = items[0].ID
		} else if !slices.ContainsFunc(items, func(p tracking.Project) bool { return p.ID == m.project }) {
			m.project = ""
		}
		return
	}
	m.counts = msg.board.PhaseCounts
	cards := m.sequence()
	if first && len(cards) > 0 {
		m.choose(cards[0])
	} else if !slices.ContainsFunc(cards, m.selected) {
		m.choose(boardCard{})
	}
}

func (m *Model) open(next location) tea.Cmd {
	if next.owner != m.selection.owner {
		m.counts = nil
		m.query, m.searching = "", false
	}
	m.selection, m.hasData, m.loadErr = next, false, nil
	m.project, m.saved = "", loaded{}
	m.choose(boardCard{})
	return m.load()
}

func (m *Model) key(key string) tea.Cmd {
	switch key {
	case "q", "ctrl+c":
		return tea.Quit
	case "r":
		return m.load()
	case "p", "esc":
		if key == "esc" && m.query != "" {
			m.query = ""
			return nil
		}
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
	case "enter":
		if m.hasData && m.loadErr == nil && m.card != "" {
			return m.openDetail(detailLocation{owner: m.selection.owner, task: m.card})
		}
	case "i":
		return m.openDetail(detailLocation{owner: m.selection.owner, panel: inbox})
	case "m":
		m.metricsOpen = !m.metricsOpen
	case "ctrl+f":
		m.searching = true
	case "s", "c", "h":
		return m.boardDispatch(key)
	case "tab", "shift+tab":
		step, tabs := 1, len(phases)+1
		if key == "shift+tab" {
			step = -1
		}
		m.pages = nil
		return m.open(location{owner: m.selection.owner, phase: (m.selection.phase + step + tabs) % tabs})
	case "left", "right":
		if sections := m.sections(); len(sections) > 0 {
			index := slices.IndexFunc(sections, func(s section) bool { return slices.ContainsFunc(s.cards, m.selected) })
			m.choose(sections[move(index, len(sections), key)].cards[0])
		}
	case "up", "down":
		if cards := m.sequence(); len(cards) > 0 {
			m.choose(cards[move(slices.IndexFunc(cards, m.selected), len(cards), key)])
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
	// A narrower query keeps the selection when it still matches and
	// otherwise selects the first match.
	if cards := m.sequence(); !slices.ContainsFunc(cards, m.selected) {
		m.choose(boardCard{})
		if len(cards) > 0 {
			m.choose(cards[0])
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
		cards[i] = boardCard{card, phases[m.selection.phase-1]}
	}
	return cards
}

// matches reports whether a card's text contains the query, ignoring case:
// its title, task ID and summary, and its phase on the Overview tab, where
// rows show it.
func (m *Model) matches(card boardCard) bool {
	text := card.Title + "\n" + string(card.TaskID) + "\n" + card.Summary
	if m.selection.phase == 0 {
		text += "\n" + phaseName(card.phase)
	}
	return strings.Contains(strings.ToLower(text), strings.ToLower(m.query))
}

// sections lists the statuses that have matching cards on this page, in
// display order, each with its cards in page order.
func (m *Model) sections() []section {
	var sections []section
	all := m.cards()
	for _, label := range boardStatuses {
		var cards []boardCard
		for _, card := range all {
			if card.Status == label.status && m.matches(card) {
				cards = append(cards, card)
			}
		}
		if len(cards) > 0 {
			sections = append(sections, section{label, cards})
		}
	}
	return sections
}

// sequence is every matching card of the page in display order.
func (m *Model) sequence() []boardCard {
	var cards []boardCard
	for _, s := range m.sections() {
		cards = append(cards, s.cards...)
	}
	return cards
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
