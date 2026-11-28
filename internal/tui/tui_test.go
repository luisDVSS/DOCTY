package tui

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/luisdvss/docty/internal/index"
	"github.com/luisdvss/docty/internal/ingest"
)

type fakeSearcher struct {
	matches  []index.Match
	doc      *ingest.Document
	searches int
	lookups  int
	err      error
}

func (f *fakeSearcher) Search(ctx context.Context, lang, query string, limit int) ([]index.Match, error) {
	f.searches++
	return f.matches, f.err
}

func (f *fakeSearcher) Lookup(ctx context.Context, lang, symbol string) (*ingest.Document, error) {
	f.lookups++
	return f.doc, f.err
}

func testMatches() []index.Match {
	return []index.Match{
		{Doc: index.Doc{Symbol: "Array.prototype.map", Kind: "method", URL: "https://mdn.test/map"}},
		{Doc: index.Doc{Symbol: "Array.prototype.map", Kind: "method", URL: "https://mdn.test/map"}},
		{Doc: index.Doc{Symbol: "Map", Kind: "object", URL: "https://mdn.test/Map"}},
	}
}

func testDocument() *ingest.Document {
	return &ingest.Document{
		Symbol:  "Array.prototype.map",
		Kind:    "method",
		URL:     "https://mdn.test/map",
		Summary: "Crea un **array** nuevo.",
		Sections: []ingest.Section{
			{Heading: "Description", Body: "Llama a `callbackFn`."},
		},
	}
}

func newTestModel(t *testing.T, ask AskFunc) (Model, *fakeSearcher) {
	t.Helper()
	fs := &fakeSearcher{matches: testMatches(), doc: testDocument()}
	m := New(Options{Lang: "js", Searcher: fs, Ask: ask, Color: false})
	m, _ = update(t, m, tea.WindowSizeMsg{Width: 80, Height: 24})
	return m, fs
}

func update(t *testing.T, m Model, msg tea.Msg) (Model, tea.Cmd) {
	t.Helper()
	next, cmd := m.Update(msg)
	got, ok := next.(Model)
	if !ok {
		t.Fatalf("Update devolvió %T", next)
	}
	return got, cmd
}

func run(t *testing.T, cmd tea.Cmd) tea.Msg {
	t.Helper()
	if cmd == nil {
		t.Fatal("comando nil")
	}
	return cmd()
}

func typeText(t *testing.T, m Model, text string) Model {
	t.Helper()
	m, _ = update(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(text)})
	return m
}

func TestSearchDebounceAndResults(t *testing.T) {
	m, fs := newTestModel(t, nil)

	m = typeText(t, m, "map")
	cmd := m.debounce()
	if cmd == nil {
		t.Fatal("sin comando de debounce")
	}
	msg := run(t, cmd)
	if _, ok := msg.(tickMsg); !ok {
		t.Fatalf("msg = %T", msg)
	}

	m, cmd = update(t, m, msg)
	msg = run(t, cmd)
	if _, ok := msg.(searchMsg); !ok {
		t.Fatalf("msg = %T", msg)
	}
	m, _ = update(t, m, msg)

	if fs.searches != 1 {
		t.Errorf("búsquedas = %d, want 1", fs.searches)
	}
	if len(m.results) != 2 {
		t.Fatalf("resultados = %d, want 2 (deduplicado)", len(m.results))
	}
	if m.results[0].Symbol != "Array.prototype.map" {
		t.Errorf("primer resultado = %q", m.results[0].Symbol)
	}
}

func TestStaleSearchIsIgnored(t *testing.T) {
	m, _ := newTestModel(t, nil)
	m = typeText(t, m, "ma")
	m.seq++
	m, _ = update(t, m, searchMsg{seq: m.seq - 1, matches: testMatches()})
	if len(m.results) != 0 {
		t.Errorf("un resultado obsoleto no debe aplicarse: %v", m.results)
	}
}

func TestEnterOpensDocument(t *testing.T) {
	m, fs := newTestModel(t, nil)
	m.results = dedupe(testMatches())

	m, _ = update(t, m, tea.KeyMsg{Type: tea.KeyEnter})
	if m.focus != focusResults {
		t.Errorf("focus = %v", m.focus)
	}

	m, cmd := update(t, m, tea.KeyMsg{Type: tea.KeyEnter})
	msg := run(t, cmd)
	if _, ok := msg.(docMsg); !ok {
		t.Fatalf("msg = %T", msg)
	}
	m, _ = update(t, m, msg)

	if fs.lookups != 1 {
		t.Errorf("lookups = %d", fs.lookups)
	}
	if m.focus != focusPreview {
		t.Errorf("focus = %v, want focusPreview", m.focus)
	}
	if !strings.Contains(m.preview, "Array.prototype.map") || !strings.Contains(m.preview, "callbackFn") {
		t.Errorf("preview =\n%s", m.preview)
	}
	if strings.Contains(m.preview, "**") {
		t.Errorf("el preview conserva Markdown: %s", m.preview)
	}
}

func TestCursorNavigation(t *testing.T) {
	m, _ := newTestModel(t, nil)
	m.results = dedupe(testMatches())
	m.focus = focusResults

	m, _ = update(t, m, tea.KeyMsg{Type: tea.KeyDown})
	if m.cursor != 1 {
		t.Errorf("cursor = %d, want 1", m.cursor)
	}
	m, _ = update(t, m, tea.KeyMsg{Type: tea.KeyDown})
	m, _ = update(t, m, tea.KeyMsg{Type: tea.KeyDown})
	if m.cursor != 1 {
		t.Errorf("el cursor se salió de la lista: %d", m.cursor)
	}
	m, _ = update(t, m, tea.KeyMsg{Type: tea.KeyUp})
	if m.cursor != 0 {
		t.Errorf("cursor = %d, want 0", m.cursor)
	}
}

func TestAskStreamsAnswer(t *testing.T) {
	ask := func(ctx context.Context, question string, w io.Writer) ([]Source, error) {
		io.WriteString(w, "Usa map() [1].")
		return []Source{{N: 1, Symbol: "Array.prototype.map", URL: "https://mdn.test/map"}}, nil
	}
	m, _ := newTestModel(t, ask)
	m.input.SetValue("cómo uso map")
	m.focus = focusResults

	m, cmd := update(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("a")})
	if !m.askRunning {
		t.Fatal("no empezó la consulta")
	}
	msg := run(t, cmd)
	chunk, ok := msg.(askChunkMsg)
	if !ok {
		t.Fatalf("msg = %T", msg)
	}
	m, cmd = update(t, m, chunk)
	if !strings.Contains(m.answer, "Usa map()") {
		t.Errorf("answer = %q", m.answer)
	}

	msg = run(t, cmd)
	done, ok := msg.(askDoneMsg)
	if !ok {
		t.Fatalf("msg = %T", msg)
	}
	m, _ = update(t, m, done)
	if m.askRunning {
		t.Error("la consulta no terminó")
	}
	if len(m.askSources) != 1 || m.askSources[0].N != 1 {
		t.Errorf("sources = %+v", m.askSources)
	}
	if !strings.Contains(m.renderAnswer(), "Fuentes") {
		t.Errorf("la respuesta no muestra fuentes:\n%s", m.renderAnswer())
	}
}

func TestAskErrorIsShown(t *testing.T) {
	ask := func(ctx context.Context, question string, w io.Writer) ([]Source, error) {
		return nil, errors.New("sin proveedor")
	}
	m, _ := newTestModel(t, ask)
	m.input.SetValue("q")
	m.focus = focusResults

	m, cmd := update(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("a")})
	msg := run(t, cmd)
	if _, ok := msg.(askChunkMsg); ok {
		t.Fatalf("no debería haber chunks: %T", msg)
	}
	m, _ = update(t, m, msg)
	if !strings.Contains(m.err, "sin proveedor") {
		t.Errorf("err = %q", m.err)
	}
}

func TestViewSmallTerminal(t *testing.T) {
	m, _ := newTestModel(t, nil)
	m, _ = update(t, m, tea.WindowSizeMsg{Width: 40, Height: 12})
	view := m.View()
	if strings.TrimSpace(view) == "" {
		t.Error("vista vacía")
	}
	if strings.Count(view, "\n") < 8 {
		t.Errorf("vista demasiado corta:\n%s", view)
	}
}

func TestViewWithoutResults(t *testing.T) {
	m, _ := newTestModel(t, nil)
	view := m.View()
	if !strings.Contains(view, "escribe un símbolo") {
		t.Errorf("vista =\n%s", view)
	}
}

func TestTabCyclesFocus(t *testing.T) {
	m, _ := newTestModel(t, nil)
	m.results = dedupe(testMatches())
	m.preview = "contenido"
	m.focus = focusInput
	m.layout()

	steps := []struct {
		key   tea.KeyType
		want  focus
		label string
	}{
		{tea.KeyTab, focusResults, "tab desde búsqueda"},
		{tea.KeyTab, focusPreview, "tab desde resultados"},
		{tea.KeyTab, focusInput, "tab desde la vista"},
	}
	for _, s := range steps {
		m, _ = update(t, m, tea.KeyMsg{Type: s.key})
		if m.focus != s.want {
			t.Fatalf("%s: focus = %v, want %v", s.label, m.focus, s.want)
		}
	}

	m, _ = update(t, m, tea.KeyMsg{Type: tea.KeyShiftTab})
	if m.focus != focusPreview {
		t.Errorf("shift+tab desde búsqueda: focus = %v, want focusPreview", m.focus)
	}
}

func TestEscMovesFocusBack(t *testing.T) {
	m, _ := newTestModel(t, nil)
	m.preview = "contenido"
	m.focus = focusPreview
	m.layout()

	m, _ = update(t, m, tea.KeyMsg{Type: tea.KeyEsc})
	if m.focus != focusResults {
		t.Errorf("esc desde la vista: focus = %v, want focusResults", m.focus)
	}
	m, _ = update(t, m, tea.KeyMsg{Type: tea.KeyEsc})
	if m.focus != focusInput {
		t.Errorf("esc desde resultados: focus = %v, want focusInput", m.focus)
	}
}

func TestReadingModeShrinksResults(t *testing.T) {
	m, _ := newTestModel(t, nil)
	m.preview = strings.Repeat("linea\n", 40)
	m.focus = focusResults
	m.layout()
	normal := m.resultsH

	m, _ = update(t, m, tea.KeyMsg{Type: tea.KeyTab})
	if m.focus != focusPreview {
		t.Fatalf("focus = %v", m.focus)
	}
	if m.resultsH >= normal {
		t.Errorf("modo lectura no encogió los resultados: %d >= %d", m.resultsH, normal)
	}
	if m.viewport.Height <= 0 {
		t.Errorf("alto del viewport = %d", m.viewport.Height)
	}
}

func TestPreviewScrollKeys(t *testing.T) {
	m, _ := newTestModel(t, nil)
	m.preview = strings.Repeat("linea\n", 200)
	m.focus = focusPreview
	m.layout()
	m.viewport.GotoTop()

	m, _ = update(t, m, tea.KeyMsg{Type: tea.KeyPgDown})
	if m.viewport.YOffset == 0 {
		t.Fatal("pgdown no movió la vista")
	}

	m, _ = update(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("G")})
	if !m.viewport.AtBottom() {
		t.Error("G no llevó al final")
	}

	m, _ = update(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("g")})
	if !m.viewport.AtTop() {
		t.Error("g no llevó al inicio")
	}
}

func TestMouseWheelScrollsPreview(t *testing.T) {
	m, _ := newTestModel(t, nil)
	m.preview = strings.Repeat("linea\n", 200)
	m.focus = focusResults
	m.layout()

	m, _ = update(t, m, tea.MouseMsg{Button: tea.MouseButtonWheelDown})
	if m.viewport.YOffset == 0 {
		t.Fatal("la rueda no movió la vista")
	}
	if m.focus != focusResults {
		t.Errorf("la rueda cambió el foco a %v", m.focus)
	}

	m, _ = update(t, m, tea.MouseMsg{Button: tea.MouseButtonWheelUp})
	if m.viewport.YOffset != 0 {
		t.Errorf("YOffset = %d, want 0", m.viewport.YOffset)
	}
}

func TestViewShowsActivePanel(t *testing.T) {
	m, _ := newTestModel(t, nil)
	m.results = dedupe(testMatches())
	m.previewTitle = "Array.prototype.map"
	m.preview = strings.Repeat("linea\n", 40)
	m.focus = focusResults
	m.layout()

	view := m.View()
	if !strings.Contains(view, "● resultados") {
		t.Errorf("la cabecera de resultados no marca el foco:\n%s", view)
	}
	if !strings.Contains(view, "enter abrir") {
		t.Errorf("footer de resultados =\n%s", view)
	}

	m, _ = update(t, m, tea.KeyMsg{Type: tea.KeyTab})
	view = m.View()
	if !strings.Contains(view, "● Array.prototype.map") {
		t.Errorf("la cabecera de la vista no marca el foco:\n%s", view)
	}
	if !strings.Contains(view, "pgup/pgdn") {
		t.Errorf("footer de la vista =\n%s", view)
	}
	if !strings.Contains(view, "%") {
		t.Errorf("falta el indicador de scroll:\n%s", view)
	}
}
