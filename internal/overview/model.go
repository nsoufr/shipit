package overview

import (
	"context"
	"errors"
	"slices"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/contribyard/shipit/internal/project"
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

// section is one status of the board list with its cards on this page.
type section struct {
	statusLabel
	cards []tracking.OverviewCard
}

type Reader interface {
	Overview(context.Context, tracking.OverviewRequest) (tracking.OverviewSnapshot, error)
	ListProjects(context.Context, tracking.PageRequest) (tracking.Page[tracking.Project], error)
}

type location struct {
	owner  project.ID
	phase  int
	cursor string
}

type loaded struct {
	location
	board    tracking.OverviewSnapshot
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
	project       project.ID
	interactions  interactions
	details       []detailState
	generation    uint64
	handoff       NativeHandoff
	resume        tea.Cmd
	help          bool
	metricsOpen   bool
	// counts are the latest whole-project phase counts of the open project.
	// They stay visible while another phase of the same project loads.
	counts map[tracking.Phase]int
}

func New(ctx context.Context, reader Reader, owner project.ID, automatic bool) *Model {
	client, _ := reader.(interactions)
	return &Model{ctx: ctx, reader: reader, interactions: client, selection: location{owner: owner}, automatic: automatic, width: 80, height: 24}
}

func (m *Model) Init() tea.Cmd {
	if m.resume != nil {
		cmd := m.resume
		m.resume = nil
		return tea.Batch(cmd, tick())
	}
	return tea.Batch(m.load(), tick())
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
		if request.owner == "" {
			result.projects, result.err = m.reader.ListProjects(ctx, tracking.PageRequest{Cursor: request.cursor})
		} else {
			result.board, result.err = m.reader.Overview(ctx, tracking.OverviewRequest{ProjectID: request.owner, Phase: phases[request.phase], After: tracking.TaskID(request.cursor)})
		}
		return result
	}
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
	case tea.WindowSizeMsg:
		m.width, m.height = clamp(msg.Width, 0, 190), clamp(msg.Height, 0, 70)
	case refreshTick:
		if len(m.details) == 0 {
			return m, tea.Batch(m.load(), tick())
		}
		return m, tick()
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
	if first {
		m.card = ""
		if cards := m.sequence(); len(cards) > 0 {
			m.card = cards[0].TaskID
		}
		return
	}
	if !slices.ContainsFunc(msg.board.Cards, m.selected) {
		m.card = ""
	}
}

func (m *Model) open(next location) tea.Cmd {
	if next.owner != m.selection.owner {
		m.counts = nil
	}
	m.selection, m.hasData, m.loadErr = next, false, nil
	m.card, m.project, m.saved = "", "", loaded{}
	return m.load()
}

func (m *Model) key(key string) tea.Cmd {
	switch key {
	case "q", "ctrl+c":
		return tea.Quit
	case "r":
		return m.load()
	case "p", "esc":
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
	case "tab", "shift+tab":
		step := 1
		if key == "shift+tab" {
			step = -1
		}
		m.pages = nil
		return m.open(location{owner: m.selection.owner, phase: (m.selection.phase + step + len(phases)) % len(phases)})
	case "left", "right":
		if sections := m.sections(); len(sections) > 0 {
			index := slices.IndexFunc(sections, func(s section) bool { return slices.ContainsFunc(s.cards, m.selected) })
			m.card = sections[move(index, len(sections), key)].cards[0].TaskID
		}
	case "up", "down":
		if cards := m.sequence(); len(cards) > 0 {
			m.card = cards[move(slices.IndexFunc(cards, m.selected), len(cards), key)].TaskID
		}
	}
	return nil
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

// sections lists the statuses that have cards on this page, in display
// order, each with its cards in page order.
func (m *Model) sections() []section {
	var sections []section
	for _, label := range boardStatuses {
		var cards []tracking.OverviewCard
		for _, card := range m.saved.board.Cards {
			if card.Status == label.status {
				cards = append(cards, card)
			}
		}
		if len(cards) > 0 {
			sections = append(sections, section{label, cards})
		}
	}
	return sections
}

// sequence is every card of the page in display order.
func (m *Model) sequence() []tracking.OverviewCard {
	var cards []tracking.OverviewCard
	for _, s := range m.sections() {
		cards = append(cards, s.cards...)
	}
	return cards
}

func (m *Model) selected(card tracking.OverviewCard) bool {
	return card.TaskID == m.card
}

func clamp(n, minimum, maximum int) int {
	return max(minimum, min(n, maximum))
}
