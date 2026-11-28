package tui

import (
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
)

func TestTabFocusesPreviewAndScrolls(t *testing.T) {
	m, _ := newTestModel(t, nil)
	m.results = dedupe(testMatches())
	m.focus = focusResults
	m.preview = strings.Repeat("linea\n", 100)
	m.viewport.SetContent(m.preview)
	m.layout()

	m, _ = update(t, m, tea.KeyMsg{Type: tea.KeyTab})
	if m.focus != focusPreview {
		t.Fatalf("focus = %v, want focusPreview", m.focus)
	}

	before := m.viewport.YOffset
	m, _ = update(t, m, tea.KeyMsg{Type: tea.KeyDown})
	if m.viewport.YOffset != before+1 {
		t.Errorf("YOffset = %d, want %d", m.viewport.YOffset, before+1)
	}
}
