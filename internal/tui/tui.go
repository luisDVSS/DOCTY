// Package tui implements the interactive documentation browser. It is built on
// Bubble Tea and reuses the same index queries and Markdown renderer as the
// non-interactive commands.
package tui

import (
	"context"
	"fmt"
	"io"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/textinput"
	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/luisdvss/docty/internal/index"
	"github.com/luisdvss/docty/internal/ingest"
	"github.com/luisdvss/docty/internal/mdrender"
)

// Searcher is the read side of the index used by the TUI.
type Searcher interface {
	Search(ctx context.Context, lang, query string, limit int) ([]index.Match, error)
	Lookup(ctx context.Context, lang, symbol string) (*ingest.Document, error)
}

// Source is a citation shown after an LLM answer.
type Source struct {
	N       int
	Symbol  string
	Heading string
	URL     string
}

// AskFunc synthesizes an answer, writing deltas to w as they arrive.
type AskFunc func(ctx context.Context, question string, w io.Writer) ([]Source, error)

// Options configures the browser.
type Options struct {
	Lang     string
	Searcher Searcher
	Ask      AskFunc
	Color    bool
}

type focus int

const (
	focusInput focus = iota
	focusResults
	focusPreview
)

type (
	tickMsg struct {
		seq int
	}
	searchMsg struct {
		seq     int
		matches []index.Match
		err     error
	}
	docMsg struct {
		doc *ingest.Document
		err error
	}
	askChunkMsg struct {
		text string
	}
	askDoneMsg struct {
		sources []Source
		err     error
	}
)

// Model is the Bubble Tea model.
type Model struct {
	lang     string
	searcher Searcher
	ask      AskFunc
	color    bool
	ctx      context.Context

	input    textinput.Model
	viewport viewport.Model

	results []index.Doc
	cursor  int
	top     int

	preview       string
	previewTitle  string
	viewingAnswer bool

	answer      string
	askQuestion string
	askSources  []Source
	askCh       chan tea.Msg
	askCancel   context.CancelFunc
	askRunning  bool
	follow      bool

	width, height int
	resultsH      int
	focus         focus
	openFocus     bool

	seq    int
	status string
	err    string
}

type styles struct {
	title    lipgloss.Style
	selected lipgloss.Style
	active   lipgloss.Style
	dim      lipgloss.Style
	err      lipgloss.Style
}

// New returns a model ready to run.
func New(opt Options) Model {
	in := textinput.New()
	in.Prompt = "buscar › "
	in.Placeholder = "símbolo o pregunta"
	in.Focus()
	in.CharLimit = 200

	m := Model{
		lang:     opt.Lang,
		searcher: opt.Searcher,
		ask:      opt.Ask,
		color:    opt.Color,
		ctx:      context.Background(),
		input:    in,
		focus:    focusInput,
		viewport: viewport.New(80, 10),
	}
	m.width, m.height = 80, 24
	m.layout()
	return m
}

func (m Model) Init() tea.Cmd { return textinput.Blink }

// Update implements tea.Model.
func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		m.layout()
		return m, nil

	case tea.KeyMsg:
		return m.handleKey(msg)

	case tea.MouseMsg:
		return m.handleMouse(msg)

	case tickMsg:
		if msg.seq != m.seq {
			return m, nil
		}
		return m, m.searchCmd(m.input.Value())

	case searchMsg:
		if msg.seq != m.seq {
			return m, nil
		}
		if msg.err != nil {
			m.err = msg.err.Error()
			return m, nil
		}
		m.err = ""
		m.results = dedupe(msg.matches)
		m.cursor, m.top = 0, 0
		return m, nil

	case docMsg:
		if msg.err != nil {
			m.openFocus = false
			m.err = msg.err.Error()
			return m, nil
		}
		if msg.doc == nil {
			m.openFocus = false
			m.err = "no se encontró el documento"
			return m, nil
		}
		wantFocus := m.openFocus
		m.openFocus = false
		m.viewingAnswer = false
		m.previewTitle = msg.doc.Symbol
		m.preview = renderDocument(msg.doc, m.previewWidth(), m.color)
		m.refreshViewport()
		m.viewport.GotoTop()
		m.follow = false
		m.err = ""
		if wantFocus {
			return m, m.setFocus(focusPreview)
		}
		return m, nil

	case askChunkMsg:
		m.answer += msg.text
		m.refreshViewport()
		if m.follow {
			m.viewport.GotoBottom()
		}
		return m, waitForAsk(m.askCh)

	case askDoneMsg:
		m.askRunning = false
		m.askCh = nil
		if msg.err != nil {
			m.err = msg.err.Error()
		} else {
			m.err = ""
			m.askSources = msg.sources
		}
		m.refreshViewport()
		if m.follow {
			m.viewport.GotoBottom()
		}
		return m, nil
	}

	var cmd tea.Cmd
	m.input, cmd = m.input.Update(msg)
	return m, cmd
}

func (m Model) handleKey(k tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch k.String() {
	case "ctrl+c":
		if m.askCancel != nil {
			m.askCancel()
		}
		return m, tea.Quit
	case "esc":
		return m.handleEsc()
	case "tab":
		return m, m.cycleFocus(1)
	case "shift+tab":
		return m, m.cycleFocus(-1)
	}

	switch m.focus {
	case focusInput:
		switch k.String() {
		case "enter":
			m.seq++
			cmd := m.setFocus(focusResults)
			return m, tea.Batch(cmd, m.searchCmd(m.input.Value()))
		case "down":
			return m, m.setFocus(focusResults)
		}
		before := m.input.Value()
		var cmd tea.Cmd
		m.input, cmd = m.input.Update(k)
		if m.input.Value() != before {
			return m, tea.Batch(cmd, m.debounce())
		}
		return m, cmd

	case focusResults:
		switch k.String() {
		case "up", "k":
			if m.cursor > 0 {
				m.cursor--
				m.clampTop()
			}
			return m, nil
		case "down", "j":
			if m.cursor < len(m.results)-1 {
				m.cursor++
				m.clampTop()
			}
			return m, nil
		case "home", "g":
			m.cursor, m.top = 0, 0
			return m, nil
		case "end", "G":
			m.cursor = max(0, len(m.results)-1)
			m.clampTop()
			return m, nil
		case "enter":
			if len(m.results) == 0 {
				return m, nil
			}
			m.openFocus = true
			return m, m.openCmd(m.results[m.cursor].Symbol)
		case "/":
			return m, m.setFocus(focusInput)
		case "a":
			return m.startAsk()
		case "o":
			return m.openCurrent()
		case "y":
			return m.copyCurrent()
		case "q":
			return m, tea.Quit
		}

	case focusPreview:
		switch k.String() {
		case "/":
			return m, m.setFocus(focusInput)
		case "a":
			return m.startAsk()
		case "o":
			return m.openCurrent()
		case "y":
			return m.copyCurrent()
		case "q":
			return m, tea.Quit
		case "g", "home":
			m.follow = false
			m.viewport.GotoTop()
			return m, nil
		case "G", "end":
			m.follow = true
			m.viewport.GotoBottom()
			return m, nil
		}
		m.follow = false
		var cmd tea.Cmd
		m.viewport, cmd = m.viewport.Update(k)
		if m.viewport.AtBottom() {
			m.follow = true
		}
		return m, cmd
	}
	return m, nil
}

// handleEsc moves one level back: preview to results, results to the input.
func (m Model) handleEsc() (tea.Model, tea.Cmd) {
	switch m.focus {
	case focusPreview:
		return m, m.setFocus(focusResults)
	case focusResults:
		return m, m.setFocus(focusInput)
	}
	return m, nil
}

// setFocus switches the active panel and keeps the input cursor in sync.
func (m *Model) setFocus(f focus) tea.Cmd {
	if f == focusPreview && m.preview == "" && !m.viewingAnswer {
		f = focusResults
	}
	m.focus = f
	m.layout()
	if f == focusInput {
		return m.input.Focus()
	}
	m.input.Blur()
	return nil
}

// cycleFocus walks input, results and preview in order. The preview is skipped
// until there is something to read.
func (m *Model) cycleFocus(dir int) tea.Cmd {
	order := []focus{focusInput, focusResults}
	if m.preview != "" || m.viewingAnswer {
		order = append(order, focusPreview)
	}
	pos := 0
	for i, f := range order {
		if f == m.focus {
			pos = i
			break
		}
	}
	next := (pos + dir + len(order)) % len(order)
	return m.setFocus(order[next])
}

// handleMouse scrolls the preview with the wheel without stealing focus.
func (m Model) handleMouse(msg tea.MouseMsg) (tea.Model, tea.Cmd) {
	if m.viewport.TotalLineCount() <= m.viewport.VisibleLineCount() {
		return m, nil
	}
	switch msg.Button {
	case tea.MouseButtonWheelUp:
		m.follow = false
		m.viewport.LineUp(3)
	case tea.MouseButtonWheelDown:
		m.viewport.LineDown(3)
		m.follow = m.viewport.AtBottom()
	}
	return m, nil
}

func (m Model) openCurrent() (tea.Model, tea.Cmd) {
	if len(m.results) == 0 {
		return m, nil
	}
	if err := openURL(m.results[m.cursor].URL); err != nil {
		m.err = err.Error()
	}
	return m, nil
}

func (m Model) copyCurrent() (tea.Model, tea.Cmd) {
	if len(m.results) == 0 {
		return m, nil
	}
	if err := copyText(m.results[m.cursor].Symbol); err != nil {
		m.err = err.Error()
	} else {
		m.status = "copiado"
	}
	return m, nil
}

func (m *Model) debounce() tea.Cmd {
	m.seq++
	seq := m.seq
	if strings.TrimSpace(m.input.Value()) == "" {
		return nil
	}
	return tea.Tick(120*time.Millisecond, func(time.Time) tea.Msg {
		return tickMsg{seq: seq}
	})
}

func (m Model) searchCmd(query string) tea.Cmd {
	query = strings.TrimSpace(query)
	seq := m.seq
	if query == "" || m.searcher == nil {
		return nil
	}
	return func() tea.Msg {
		matches, err := m.searcher.Search(m.ctx, m.lang, query, 30)
		return searchMsg{seq: seq, matches: matches, err: err}
	}
}

func (m Model) openCmd(symbol string) tea.Cmd {
	return func() tea.Msg {
		doc, err := m.searcher.Lookup(m.ctx, m.lang, symbol)
		return docMsg{doc: doc, err: err}
	}
}

func (m Model) startAsk() (tea.Model, tea.Cmd) {
	if m.ask == nil {
		m.err = "no hay proveedor LLM configurado"
		return m, nil
	}
	question := strings.TrimSpace(m.input.Value())
	if question == "" && len(m.results) > 0 {
		question = m.results[m.cursor].Symbol
	}
	if question == "" {
		m.err = "escribe una pregunta para el modelo"
		return m, nil
	}
	if m.askCancel != nil {
		m.askCancel()
	}
	ctx, cancel := context.WithCancel(m.ctx)
	ch := make(chan tea.Msg, 64)
	m.askCancel = cancel
	m.askCh = ch
	m.askRunning = true
	m.follow = true
	m.viewingAnswer = true
	m.askQuestion = question
	m.answer = ""
	m.askSources = nil
	m.err = ""
	m.previewTitle = "Respuesta"
	m.refreshViewport()
	m.viewport.GotoTop()
	m.setFocus(focusPreview)

	ask := m.ask
	go func() {
		defer close(ch)
		w := writerFunc(func(p []byte) (int, error) {
			ch <- askChunkMsg{text: string(p)}
			return len(p), nil
		})
		sources, err := ask(ctx, question, w)
		ch <- askDoneMsg{sources: sources, err: err}
	}()
	return m, waitForAsk(ch)
}

func waitForAsk(ch <-chan tea.Msg) tea.Cmd {
	if ch == nil {
		return nil
	}
	return func() tea.Msg {
		msg, ok := <-ch
		if !ok {
			return askDoneMsg{}
		}
		return msg
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

func dedupe(matches []index.Match) []index.Doc {
	seen := map[string]bool{}
	out := make([]index.Doc, 0, len(matches))
	for _, m := range matches {
		if seen[m.Doc.Symbol] {
			continue
		}
		seen[m.Doc.Symbol] = true
		out = append(out, m.Doc)
	}
	return out
}

func (m *Model) clampTop() {
	if m.cursor < m.top {
		m.top = m.cursor
	}
	if m.cursor >= m.top+m.resultsH {
		m.top = m.cursor - m.resultsH + 1
	}
}

func (m *Model) layout() {
	h := max(12, m.height)
	m.resultsH = h / 4
	if m.resultsH < 3 {
		m.resultsH = 3
	}
	if m.resultsH > 8 {
		m.resultsH = 8
	}
	// Reading mode: give the document almost the whole screen.
	if m.focus == focusPreview && (m.preview != "" || m.viewingAnswer) {
		m.resultsH = 3
	}
	previewH := h - m.resultsH - 5
	if previewH < 3 {
		previewH = 3
	}
	m.viewport.Width = max(20, m.width-2)
	m.viewport.Height = previewH
	m.input.Width = max(10, m.width-12)
	m.refreshViewport()
	m.clampTop()
}

// refreshViewport keeps the viewport showing the right pane after a layout
// change or a focus switch.
func (m *Model) refreshViewport() {
	if m.viewingAnswer {
		m.viewport.SetContent(m.renderAnswer())
		return
	}
	m.viewport.SetContent(m.preview)
}

func (m Model) previewWidth() int { return max(20, m.width-4) }

// View implements tea.Model.
func (m Model) View() string {
	st := newStyles(m.color)
	var b strings.Builder

	title := fmt.Sprintf("docty · %s", m.lang)
	if m.previewTitle != "" {
		title += " · " + m.previewTitle
	}
	b.WriteString(st.title.Render(title))
	b.WriteString("\n")

	marker := "  "
	if m.focus == focusInput {
		marker = st.active.Render("▌ ")
	}
	inputView := m.input.View()
	if m.focus != focusInput {
		inputView = st.dim.Render(inputView)
	}
	b.WriteString(marker + inputView)
	b.WriteString("\n")

	b.WriteString(m.rule(fmt.Sprintf("resultados (%d)", len(m.results)), "", st, m.focus == focusResults))
	b.WriteString("\n")

	if len(m.results) == 0 {
		msg := "sin resultados"
		if strings.TrimSpace(m.input.Value()) == "" {
			msg = "escribe un símbolo o una pregunta"
		}
		b.WriteString(st.dim.Render("  " + msg))
		b.WriteString("\n")
		for i := 1; i < m.resultsH; i++ {
			b.WriteString("\n")
		}
	} else {
		for i := 0; i < m.resultsH; i++ {
			idx := m.top + i
			if idx >= len(m.results) {
				b.WriteString("\n")
				continue
			}
			doc := m.results[idx]
			rowMarker := "  "
			line := fmt.Sprintf("%s %s  %s", doc.Symbol, st.dim.Render("·"), kindLabel(doc.Kind))
			if idx == m.cursor {
				rowMarker = "▸ "
				if m.focus == focusResults {
					line = st.selected.Render(line)
				}
			}
			b.WriteString(rowMarker + line)
			b.WriteString("\n")
		}
	}

	previewTitle := "vista previa"
	if m.previewTitle != "" {
		previewTitle = m.previewTitle
	}
	right := m.scrollInfo()
	if m.askRunning && !m.follow {
		right = "↓ nuevos"
	}
	b.WriteString(m.rule(previewTitle, right, st, m.focus == focusPreview))
	b.WriteString("\n")
	b.WriteString(m.viewport.View())
	b.WriteString("\n")
	b.WriteString(m.footer(st))
	return b.String()
}

// rule draws a section header with a focus dot and an optional right label.
func (m Model) rule(text, right string, st styles, active bool) string {
	marker := "  "
	style := st.dim
	if active {
		marker = "● "
		style = st.active
	}
	left := "── " + marker + text + " "
	rightPart := ""
	if right != "" {
		rightPart = " " + right
	}
	pad := m.width - lipgloss.Width(left) - lipgloss.Width(rightPart)
	if pad < 0 {
		pad = 0
	}
	return style.Render(left+strings.Repeat("─", pad)) + st.dim.Render(rightPart)
}

// scrollInfo summarizes how much of the preview is visible.
func (m Model) scrollInfo() string {
	total := m.viewport.TotalLineCount()
	visible := m.viewport.VisibleLineCount()
	if visible <= 0 || total <= visible {
		return ""
	}
	end := min(total, m.viewport.YOffset+visible)
	return fmt.Sprintf("%d%% %d/%d", int(m.viewport.ScrollPercent()*100), end, total)
}

func (m Model) footer(st styles) string {
	var text string
	switch {
	case m.err != "":
		return st.err.Render(truncate("error: "+m.err, max(20, m.width-2)))
	case m.askRunning && !m.follow:
		text = "consultando… ↓ nuevos tokens · G seguir · esc navegar"
	case m.askRunning:
		text = "consultando el modelo… (esc para seguir navegando)"
	case m.status != "":
		text = m.status + " · q salir"
	default:
		switch m.focus {
		case focusInput:
			text = "escribe para buscar · tab resultados · enter buscar · q salir"
		case focusResults:
			text = "↑↓ elegir · enter abrir · tab vista · a preguntar · / buscar · q salir"
		default:
			text = "↑↓ pgup/pgdn scroll · g/G inicio/fin · esc resultados · tab buscar · q salir"
		}
	}
	return st.dim.Render(truncate(text, max(20, m.width-2)))
}

func (m Model) renderAnswer() string {
	body := mdrender.Render(m.answer, mdrender.Options{Color: m.color, Width: m.previewWidth()})
	if body == "" && m.askRunning {
		body = "…"
	}
	var b strings.Builder
	b.WriteString(body)
	if len(m.askSources) > 0 {
		b.WriteString("\n\nFuentes\n")
		for _, s := range m.askSources {
			fmt.Fprintf(&b, "  [%d] %s · %s\n", s.N, s.Symbol, s.URL)
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

func newStyles(color bool) styles {
	if !color {
		return styles{}
	}
	return styles{
		title:    lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("6")),
		selected: lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("6")),
		active:   lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("2")),
		dim:      lipgloss.NewStyle().Foreground(lipgloss.Color("8")),
		err:      lipgloss.NewStyle().Foreground(lipgloss.Color("1")),
	}
}

func renderDocument(doc *ingest.Document, width int, color bool) string {
	opt := mdrender.Options{Color: color, Width: width, BaseURL: doc.URL}
	var b strings.Builder
	fmt.Fprintf(&b, "%s · %s\n\n", doc.Symbol, kindLabel(doc.Kind))
	if doc.Summary != "" {
		b.WriteString(mdrender.Render(doc.Summary, opt))
		b.WriteString("\n\n")
	}
	for i, s := range doc.Sections {
		if i == 0 && s.Heading == "Summary" {
			continue
		}
		fmt.Fprintf(&b, "── %s ──\n", s.Heading)
		b.WriteString(mdrender.Render(s.Body, opt))
		b.WriteString("\n\n")
	}
	fmt.Fprintf(&b, "Fuente: %s\n", doc.URL)
	return strings.TrimRight(b.String(), "\n")
}

func kindLabel(kind string) string {
	switch kind {
	case "method":
		return "método"
	case "static-method":
		return "método estático"
	case "property":
		return "propiedad"
	case "static-property":
		return "propiedad estática"
	case "class":
		return "clase"
	case "function":
		return "función"
	case "object":
		return "objeto"
	case "constructor":
		return "constructor"
	case "operator":
		return "operador"
	case "statement":
		return "sentencia"
	case "guide":
		return "guía"
	default:
		return kind
	}
}

func truncate(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "…"
}

func openURL(url string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", url)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	default:
		cmd = exec.Command("xdg-open", url)
	}
	return cmd.Start()
}

func copyText(text string) error {
	candidates := [][]string{
		{"wl-copy"},
		{"xclip", "-selection", "clipboard"},
		{"xsel", "--clipboard", "--input"},
		{"pbcopy"},
	}
	for _, args := range candidates {
		path, err := exec.LookPath(args[0])
		if err != nil {
			continue
		}
		cmd := exec.Command(path, args[1:]...)
		cmd.Stdin = strings.NewReader(text)
		if err := cmd.Run(); err == nil {
			return nil
		}
	}
	return fmt.Errorf("no encontré wl-copy, xclip, xsel ni pbcopy")
}
