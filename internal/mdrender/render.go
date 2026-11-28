// Package mdrender turns the Markdown stored in the index into readable
// terminal output. It deliberately implements a small, predictable subset of
// Markdown: headings, emphasis, inline code, fenced code, lists, links,
// blockquotes and horizontal rules. Unknown constructs are passed through.
package mdrender

import (
	"bytes"
	"fmt"
	"html"
	"io"
	"net/url"
	"regexp"
	"strings"
	"unicode/utf8"
)

const (
	ansiReset     = "\x1b[0m"
	ansiBold      = "\x1b[1m"
	ansiBoldOff   = "\x1b[22m"
	ansiItalic    = "\x1b[3m"
	ansiItalicOff = "\x1b[23m"
	ansiCyan      = "\x1b[36m"
	ansiYellow    = "\x1b[33m"
	ansiBlue      = "\x1b[34m"
	ansiGray      = "\x1b[90m"
	ansiFgOff     = "\x1b[39m"
)

// Options controls terminal rendering.
type Options struct {
	// Color enables ANSI styles. When false the Markdown markers are still
	// removed and the structure is preserved, but no escape sequences are
	// emitted.
	Color bool
	// Width is the maximum visible line width. Zero disables wrapping.
	Width int
	// BaseURL resolves relative links found in the Markdown. It is normally
	// the URL of the page being rendered.
	BaseURL string
}

// Render formats a complete Markdown document for a terminal.
func Render(md string, opt Options) string {
	var b strings.Builder
	w := NewWriter(&b, opt)
	_, _ = io.WriteString(w, md)
	_ = w.Close()
	return strings.TrimRight(b.String(), "\n")
}

// Writer is a streaming Markdown renderer. It buffers partial lines, so it can
// be used as the destination of an LLM stream without waiting for the whole
// answer. Tables need one line of lookahead and are emitted as a block.
type Writer struct {
	w   io.Writer
	opt Options

	buf     []byte
	inFence bool
	fence   byte
	fenceN  int

	table []string

	started   bool
	lastBlank bool
}

// NewWriter returns a streaming renderer that writes to w.
func NewWriter(w io.Writer, opt Options) *Writer {
	if opt.Width < 0 {
		opt.Width = 0
	}
	return &Writer{w: w, opt: opt}
}

// Write implements io.Writer.
func (w *Writer) Write(p []byte) (int, error) {
	w.buf = append(w.buf, p...)
	for {
		i := bytes.IndexByte(w.buf, '\n')
		if i < 0 {
			break
		}
		line := string(w.buf[:i])
		w.buf = w.buf[i+1:]
		if err := w.writeLine(line); err != nil {
			return 0, err
		}
	}
	return len(p), nil
}

// Close flushes the pending line, any buffered table and an open code fence.
func (w *Writer) Close() error {
	if len(w.buf) > 0 {
		line := string(w.buf)
		w.buf = nil
		if err := w.writeLine(line); err != nil {
			return err
		}
	}
	if len(w.table) > 0 {
		if err := w.flushTable(); err != nil {
			return err
		}
	}
	if w.inFence {
		w.inFence = false
		_, err := fmt.Fprint(w.w, "  └─\n")
		return err
	}
	return nil
}

func (w *Writer) writeLine(line string) error {
	line = strings.TrimSuffix(line, "\r")

	if w.inFence {
		if isClosingFence(line, w.fence, w.fenceN) {
			w.inFence = false
			w.lastBlank = true
			_, err := fmt.Fprint(w.w, "  └─\n\n")
			return err
		}
		return w.raw("  │ " + w.code(line) + "\n")
	}

	if ch, n, info, ok := openingFence(line); ok {
		w.fence, w.fenceN, w.inFence = ch, n, true
		if w.started && !w.lastBlank {
			if _, err := io.WriteString(w.w, "\n"); err != nil {
				return err
			}
		}
		label := ""
		if info != "" {
			if fields := strings.Fields(info); len(fields) > 0 {
				label = " " + strings.TrimSuffix(fields[0], "-nolint")
			}
		}
		w.started, w.lastBlank = true, false
		_, err := fmt.Fprintf(w.w, "  ┌─%s\n", w.dim(label))
		return err
	}

	// A table needs the next line (the delimiter row) to be recognized, so
	// rows are buffered until a non-row line arrives.
	if len(w.table) > 0 {
		if looksLikeTableRow(line) {
			w.table = append(w.table, line)
			return nil
		}
		if err := w.flushTable(); err != nil {
			return err
		}
	}
	if looksLikeTableRow(line) {
		w.table = []string{line}
		return nil
	}

	return w.writeBlock(line)
}

func (w *Writer) writeBlock(line string) error {
	if strings.TrimSpace(line) == "" {
		if !w.started || w.lastBlank {
			return nil
		}
		w.lastBlank = true
		_, err := io.WriteString(w.w, "\n")
		return err
	}

	if _, text, ok := heading(line); ok {
		if w.started && !w.lastBlank {
			if _, err := io.WriteString(w.w, "\n"); err != nil {
				return err
			}
		}
		style := w.on(ansiBold) + w.on(ansiCyan)
		body := w.inline(text, style)
		if w.opt.Color {
			body = style + body + ansiReset
		}
		w.started, w.lastBlank = true, true
		if err := w.emit("", "", body); err != nil {
			return err
		}
		_, err := io.WriteString(w.w, "\n")
		return err
	}

	if isHorizontalRule(line) {
		n := 40
		if w.opt.Width > 0 && w.opt.Width < n {
			n = w.opt.Width
		}
		if n < 3 {
			n = 3
		}
		w.started, w.lastBlank = true, false
		return w.raw(w.dim(strings.Repeat("─", n)) + "\n")
	}

	if text, ok := blockquote(line); ok {
		w.started, w.lastBlank = true, false
		style := w.on(ansiGray) + w.on(ansiItalic)
		prefix := "│ "
		if w.opt.Color {
			prefix = w.dim("│ ")
		}
		body := w.inline(text, style)
		if w.opt.Color {
			body = style + body + ansiReset
		}
		return w.emit(prefix, prefix, body)
	}

	if indent, marker, text, ok := listItem(line); ok {
		w.started, w.lastBlank = true, false
		// MDN uses "- : description" for definition-style lists.
		if strings.HasPrefix(text, ":") {
			text = strings.TrimPrefix(strings.TrimPrefix(text, ":"), " ")
			prefix := indent + "  "
			return w.emit(prefix, prefix, w.inline(text, ""))
		}
		bullet := marker
		if marker == "-" || marker == "*" || marker == "+" {
			bullet = "•"
		}
		if strings.HasPrefix(text, "[ ] ") {
			bullet, text = "☐", text[4:]
		} else if strings.HasPrefix(strings.ToLower(text), "[x] ") {
			bullet, text = "☑", text[4:]
		}
		prefix := indent + w.bullet(bullet) + " "
		cont := indent + strings.Repeat(" ", visibleWidth(w.bullet(bullet))+1)
		return w.emit(prefix, cont, w.inline(text, ""))
	}

	w.started, w.lastBlank = true, false
	return w.emit("", "", w.inline(line, ""))
}

// emit writes text wrapped to the available width. prefix is used on the first
// line and cont on continuation lines; both must have the same visible width.
func (w *Writer) emit(prefix, cont, text string) error {
	avail := 0
	if w.opt.Width > 0 {
		avail = w.opt.Width - visibleWidth(prefix)
		if avail < 10 {
			avail = 10
		}
	}
	lines := wrapANSI(text, avail, w.opt.Color)
	for i, line := range lines {
		p := prefix
		if i > 0 {
			p = cont
		}
		if _, err := io.WriteString(w.w, p+line+"\n"); err != nil {
			return err
		}
	}
	return nil
}

func (w *Writer) raw(s string) error {
	_, err := io.WriteString(w.w, s)
	return err
}

func (w *Writer) on(code string) string {
	if !w.opt.Color {
		return ""
	}
	return code
}

func (w *Writer) dim(s string) string {
	s = sanitizeANSI(s)
	if !w.opt.Color {
		return s
	}
	return ansiGray + s + ansiFgOff
}

func (w *Writer) bullet(s string) string {
	if !w.opt.Color {
		return s
	}
	return ansiCyan + s + ansiFgOff
}

func (w *Writer) code(s string) string {
	s = sanitizeANSI(s)
	if !w.opt.Color {
		return s
	}
	return ansiYellow + s + ansiFgOff
}

// wrap styles text and restores the enclosing style afterwards, so nested
// inline elements do not cancel a heading's or quote's formatting.
func (w *Writer) wrap(text, on, off, outer string) string {
	text = sanitizeANSI(text)
	if !w.opt.Color {
		return text
	}
	return on + text + off + outer
}

func (w *Writer) inline(s, style string) string {
	var b strings.Builder
	for i := 0; i < len(s); {
		switch {
		case s[i] == '\\' && i+1 < len(s):
			b.WriteByte(s[i+1])
			i += 2
		case s[i] == '`':
			n := runLength(s, i, '`')
			if end := findCodeClose(s, i+n, n); end >= 0 {
				b.WriteString(w.wrap(s[i+n:end], ansiYellow, ansiFgOff, style))
				i = end + n
				continue
			}
			b.WriteByte(s[i])
			i++
		case strings.HasPrefix(s[i:], "!["):
			if text, target, end, ok := parseLink(s, i+1); ok {
				b.WriteString(w.inline(text, style))
				b.WriteString(" ")
				b.WriteString(w.wrap("("+resolveURL(w.opt.BaseURL, target)+")", ansiGray, ansiFgOff, style))
				i = end
				continue
			}
			b.WriteByte(s[i])
			i++
		case s[i] == '[':
			if text, target, end, ok := parseLink(s, i); ok {
				b.WriteString(w.inline(text, style))
				b.WriteString(" ")
				b.WriteString(w.wrap("("+resolveURL(w.opt.BaseURL, target)+")", ansiGray, ansiFgOff, style))
				i = end
				continue
			}
			b.WriteByte(s[i])
			i++
		case strings.HasPrefix(s[i:], "**"):
			if end := findDelimiter(s, i+2, "**"); end > i+2 {
				nested := style + w.on(ansiBold)
				b.WriteString(w.on(ansiBold))
				b.WriteString(w.inline(s[i+2:end], nested))
				b.WriteString(w.on(ansiBoldOff))
				b.WriteString(style)
				i = end + 2
				continue
			}
			b.WriteByte(s[i])
			i++
		case strings.HasPrefix(s[i:], "~~"):
			if end := findDelimiter(s, i+2, "~~"); end > i+2 {
				b.WriteString(w.wrap(s[i+2:end], ansiGray, ansiFgOff, style))
				i = end + 2
				continue
			}
			b.WriteByte(s[i])
			i++
		case s[i] == '*' || s[i] == '_':
			if canOpenEmphasis(s, i) {
				if end := findEmphasisClose(s, i+1, s[i]); end > i+1 {
					nested := style + w.on(ansiItalic)
					b.WriteString(w.on(ansiItalic))
					b.WriteString(w.inline(s[i+1:end], nested))
					b.WriteString(w.on(ansiItalicOff))
					b.WriteString(style)
					i = end + 1
					continue
				}
			}
			b.WriteByte(s[i])
			i++
		case s[i] == '<':
			if end := strings.IndexByte(s[i:], '>'); end > 1 {
				inner := s[i+1 : i+end]
				if strings.HasPrefix(inner, "http://") || strings.HasPrefix(inner, "https://") || strings.HasPrefix(inner, "mailto:") {
					b.WriteString(w.wrap(inner, ansiBlue, ansiFgOff, style))
					i += end + 1
					continue
				}
			}
			b.WriteByte(s[i])
			i++
		case s[i] == '&':
			if end := strings.IndexByte(s[i:], ';'); end > 0 && end <= 10 {
				entity := s[i : i+end+1]
				if decoded := html.UnescapeString(entity); decoded != entity {
					b.WriteString(decoded)
					i += end + 1
					continue
				}
			}
			b.WriteByte(s[i])
			i++
		default:
			if s[i] == 0x1b {
				b.WriteString("^[")
			} else {
				b.WriteByte(s[i])
			}
			i++
		}
	}
	return b.String()
}

func runLength(s string, i int, ch byte) int {
	n := 0
	for i+n < len(s) && s[i+n] == ch {
		n++
	}
	return n
}

func findDelimiter(s string, start int, delim string) int {
	for i := start; i+len(delim) <= len(s); {
		if s[i] == '\\' {
			i += 2
			continue
		}
		if s[i] == '`' {
			n := runLength(s, i, '`')
			if end := findCodeClose(s, i+n, n); end >= 0 {
				i = end + n
				continue
			}
			i += n
			continue
		}
		if strings.HasPrefix(s[i:], delim) {
			return i
		}
		i++
	}
	return -1
}

// findCodeClose returns the start of the next run of exactly n backticks.
func findCodeClose(s string, start, n int) int {
	for i := start; i < len(s); {
		if s[i] == '\\' {
			i += 2
			continue
		}
		if s[i] == '`' {
			m := runLength(s, i, '`')
			if m == n {
				return i
			}
			i += m
			continue
		}
		i++
	}
	return -1
}

func canOpenEmphasis(s string, i int) bool {
	ch := s[i]
	if i+1 >= len(s) || isSpace(s[i+1]) {
		return false
	}
	if i+1 < len(s) && s[i+1] == ch {
		return false
	}
	if ch == '_' && i > 0 && isWord(s[i-1]) {
		return false
	}
	return true
}

func findEmphasisClose(s string, start int, ch byte) int {
	for i := start; i < len(s); {
		if s[i] == '\\' {
			i += 2
			continue
		}
		if s[i] == '`' {
			n := runLength(s, i, '`')
			if end := findCodeClose(s, i+n, n); end >= 0 {
				i = end + n
				continue
			}
			i += n
			continue
		}
		if s[i] == ch {
			if i+1 < len(s) && s[i+1] == ch {
				i += 2
				continue
			}
			if i > start && !isSpace(s[i-1]) && (i+1 == len(s) || !isWord(s[i+1])) {
				return i
			}
		}
		i++
	}
	return -1
}

func isSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r'
}

func isWord(b byte) bool {
	return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || b == '_'
}

func parseLink(s string, start int) (text, url string, end int, ok bool) {
	if start >= len(s) || s[start] != '[' {
		return "", "", 0, false
	}
	depth := 0
	i := start
	for ; i < len(s); i++ {
		if s[i] == '\\' {
			i++
			continue
		}
		switch s[i] {
		case '[':
			depth++
		case ']':
			depth--
			if depth == 0 {
				goto textDone
			}
		}
	}
	return "", "", 0, false

textDone:
	text = s[start+1 : i]
	if i+1 >= len(s) || s[i+1] != '(' {
		return "", "", 0, false
	}
	j := i + 2
	depth = 1
	for ; j < len(s); j++ {
		if s[j] == '\\' {
			j++
			continue
		}
		switch s[j] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				goto urlDone
			}
		}
	}
	return "", "", 0, false

urlDone:
	url = strings.TrimSpace(s[i+2 : j])
	if k := strings.IndexAny(url, " \t"); k >= 0 {
		url = url[:k]
	}
	return text, url, j + 1, true
}

func sanitizeANSI(s string) string {
	return strings.ReplaceAll(s, "\x1b", "^[")
}

func resolveURL(base, ref string) string {
	if ref == "" || base == "" {
		return ref
	}
	u, err := url.Parse(ref)
	if err != nil || u.IsAbs() {
		return ref
	}
	b, err := url.Parse(base)
	if err != nil {
		return ref
	}
	return b.ResolveReference(u).String()
}

var listRE = regexp.MustCompile(`^(\s*)([-*+]|\d+[.)])\s+(.*)$`)

func listItem(line string) (indent, marker, text string, ok bool) {
	m := listRE.FindStringSubmatch(line)
	if m == nil {
		return "", "", "", false
	}
	return m[1], m[2], m[3], true
}

func heading(line string) (level int, text string, ok bool) {
	i := 0
	for i < len(line) && line[i] == '#' {
		i++
	}
	if i == 0 || i > 6 {
		return 0, "", false
	}
	if i < len(line) && line[i] != ' ' && line[i] != '\t' {
		return 0, "", false
	}
	text = strings.TrimSpace(line[i:])
	if strings.HasSuffix(text, "#") {
		trimmed := strings.TrimRight(text, "#")
		if trimmed == "" || strings.HasSuffix(trimmed, " ") || strings.HasSuffix(trimmed, "\t") {
			text = strings.TrimSpace(trimmed)
		}
	}
	return i, text, true
}

func isHorizontalRule(line string) bool {
	t := strings.TrimSpace(line)
	if len(t) < 3 {
		return false
	}
	ch := t[0]
	if ch != '-' && ch != '*' && ch != '_' {
		return false
	}
	for i := 0; i < len(t); i++ {
		if t[i] == ' ' || t[i] == '\t' {
			continue
		}
		if t[i] != ch {
			return false
		}
	}
	return true
}

func blockquote(line string) (string, bool) {
	t := strings.TrimLeft(line, " \t")
	if !strings.HasPrefix(t, ">") {
		return "", false
	}
	t = strings.TrimPrefix(t, ">")
	t = strings.TrimPrefix(t, " ")
	return t, true
}

func openingFence(line string) (ch byte, n int, info string, ok bool) {
	t := strings.TrimLeft(line, " ")
	if len(line)-len(t) > 3 || len(t) < 3 {
		return 0, 0, "", false
	}
	ch = t[0]
	if ch != '`' && ch != '~' {
		return 0, 0, "", false
	}
	n = runLength(t, 0, ch)
	if n < 3 {
		return 0, 0, "", false
	}
	return ch, n, strings.TrimSpace(t[n:]), true
}

func isClosingFence(line string, ch byte, n int) bool {
	t := strings.TrimSpace(line)
	if len(t) < n || t[0] != ch {
		return false
	}
	m := runLength(t, 0, ch)
	if m < n {
		return false
	}
	return strings.TrimSpace(t[m:]) == ""
}

// --- tables ---------------------------------------------------------------

type align int

const (
	alignLeft align = iota
	alignRight
	alignCenter
)

var delimRE = regexp.MustCompile(`^:?-+:?$`)

func looksLikeTableRow(line string) bool {
	return strings.Contains(line, "|") && strings.TrimSpace(line) != ""
}

func isDelimiterRow(line string) bool {
	cells := splitRow(line)
	if len(cells) == 0 {
		return false
	}
	for _, c := range cells {
		if !delimRE.MatchString(strings.TrimSpace(c)) {
			return false
		}
	}
	return true
}

// splitRow splits a table row into cells, honoring escaped pipes and dropping
// the optional outer pipes.
func splitRow(line string) []string {
	s := strings.TrimSpace(line)
	if strings.HasPrefix(s, "|") {
		s = s[1:]
	}
	if strings.HasSuffix(s, "|") && !strings.HasSuffix(s, `\|`) {
		s = s[:len(s)-1]
	}
	var cells []string
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) && s[i+1] == '|' {
			b.WriteByte('|')
			i++
			continue
		}
		if s[i] == '|' {
			cells = append(cells, strings.TrimSpace(b.String()))
			b.Reset()
			continue
		}
		b.WriteByte(s[i])
	}
	cells = append(cells, strings.TrimSpace(b.String()))
	return cells
}

func parseAlign(cell string) align {
	c := strings.TrimSpace(cell)
	left := strings.HasPrefix(c, ":")
	right := strings.HasSuffix(c, ":")
	switch {
	case left && right:
		return alignCenter
	case right:
		return alignRight
	default:
		return alignLeft
	}
}

func (w *Writer) flushTable() error {
	rows := w.table
	w.table = nil
	if len(rows) >= 2 && isDelimiterRow(rows[1]) {
		return w.renderTable(rows)
	}
	for _, row := range rows {
		if err := w.writeBlock(row); err != nil {
			return err
		}
	}
	return nil
}

func (w *Writer) renderTable(rows []string) error {
	head := splitRow(rows[0])
	delim := splitRow(rows[1])
	var body [][]string
	for _, row := range rows[2:] {
		body = append(body, splitRow(row))
	}

	cols := len(head)
	for _, row := range body {
		if len(row) > cols {
			cols = len(row)
		}
	}
	if len(delim) > cols {
		cols = len(delim)
	}
	if cols == 0 {
		return nil
	}

	aligns := make([]align, cols)
	for i := 0; i < cols && i < len(delim); i++ {
		aligns[i] = parseAlign(delim[i])
	}

	padRow := func(row []string) []string {
		out := make([]string, cols)
		copy(out, row)
		return out
	}
	head = padRow(head)
	for i := range body {
		body[i] = padRow(body[i])
	}

	headerStyle := w.on(ansiBold)
	headCells := make([]string, cols)
	widths := make([]int, cols)
	for i, cell := range head {
		headCells[i] = headerStyle + w.inline(cell, headerStyle) + w.on(ansiBoldOff)
		widths[i] = max(3, visibleWidth(headCells[i]))
	}

	bodyCells := make([][]string, len(body))
	for r, row := range body {
		bodyCells[r] = make([]string, cols)
		for i, cell := range row {
			bodyCells[r][i] = w.inline(cell, "")
			if n := visibleWidth(bodyCells[r][i]); n > widths[i] {
				widths[i] = n
			}
		}
	}
	if w.opt.Width > 0 {
		shrinkWidths(widths, w.opt.Width)
	}

	bar := "│"
	if w.opt.Color {
		bar = w.dim("│")
	}

	writeRow := func(cells []string) error {
		wrapped := make([][]string, cols)
		height := 1
		for i := range cells {
			wrapped[i] = wrapANSI(cells[i], widths[i], w.opt.Color)
			if len(wrapped[i]) > height {
				height = len(wrapped[i])
			}
		}
		for line := 0; line < height; line++ {
			var b strings.Builder
			for i := 0; i < cols; i++ {
				if i > 0 {
					b.WriteString(" " + bar + " ")
				}
				cell := ""
				if line < len(wrapped[i]) {
					cell = wrapped[i][line]
				}
				b.WriteString(w.padCell(cell, widths[i], aligns[i]))
			}
			line := strings.TrimRight(b.String(), " ")
			if _, err := io.WriteString(w.w, line+"\n"); err != nil {
				return err
			}
		}
		return nil
	}

	if w.started && !w.lastBlank {
		if _, err := io.WriteString(w.w, "\n"); err != nil {
			return err
		}
	}
	w.started, w.lastBlank = true, false

	if err := writeRow(headCells); err != nil {
		return err
	}

	var rule strings.Builder
	for i := 0; i < cols; i++ {
		if i > 0 {
			rule.WriteString("─┼─")
		}
		rule.WriteString(strings.Repeat("─", widths[i]))
	}
	if err := w.raw(w.dim(rule.String()) + "\n"); err != nil {
		return err
	}

	for _, cells := range bodyCells {
		if err := writeRow(cells); err != nil {
			return err
		}
	}
	return nil
}

func (w *Writer) padCell(s string, width int, a align) string {
	gap := width - visibleWidth(s)
	if gap <= 0 {
		return s
	}
	switch a {
	case alignRight:
		return strings.Repeat(" ", gap) + s
	case alignCenter:
		left := gap / 2
		return strings.Repeat(" ", left) + s + strings.Repeat(" ", gap-left)
	default:
		return s + strings.Repeat(" ", gap)
	}
}

// shrinkWidths narrows the widest columns until the table fits in avail.
func shrinkWidths(widths []int, avail int) {
	total := 3 * (len(widths) - 1)
	for _, n := range widths {
		total += n
	}
	for total > avail {
		idx := -1
		for i, n := range widths {
			if n > 3 && (idx < 0 || n > widths[idx]) {
				idx = i
			}
		}
		if idx < 0 {
			return
		}
		widths[idx]--
		total--
	}
}

// --- width and wrapping ---------------------------------------------------

// visibleWidth returns the number of terminal columns s occupies, ignoring
// ANSI escape sequences and counting wide characters as two columns.
func visibleWidth(s string) int {
	width := 0
	for i := 0; i < len(s); {
		if s[i] == 0x1b && i+1 < len(s) && s[i+1] == '[' {
			j := i + 2
			for j < len(s) && (s[j] >= '0' && s[j] <= '9' || s[j] == ';' || s[j] == '?') {
				j++
			}
			if j < len(s) && s[j] == 'm' {
				i = j + 1
				continue
			}
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		width += runeWidth(r)
		i += size
	}
	return width
}

func runeWidth(r rune) int {
	switch {
	case r == 0 || r < 32:
		return 0
	case r >= 0x300 && r <= 0x36f: // combining marks
		return 0
	case r == 0x200b || r == 0x200c || r == 0x200d || r == 0xfeff:
		return 0
	case r >= 0x1100 && (r <= 0x115f ||
		r == 0x2329 || r == 0x232a ||
		(r >= 0x2e80 && r <= 0xa4cf && r != 0x303f) ||
		(r >= 0xac00 && r <= 0xd7a3) ||
		(r >= 0xf900 && r <= 0xfaff) ||
		(r >= 0xfe10 && r <= 0xfe19) ||
		(r >= 0xfe30 && r <= 0xfe6f) ||
		(r >= 0xff00 && r <= 0xff60) ||
		(r >= 0xffe0 && r <= 0xffe6) ||
		(r >= 0x1f300 && r <= 0x1f64f) ||
		(r >= 0x1f900 && r <= 0x1f9ff) ||
		(r >= 0x20000 && r <= 0x3fffd)):
		return 2
	}
	return 1
}

// sgrState tracks the styles that must be reapplied after a wrapped line.
type sgrState struct {
	bold   bool
	italic bool
	fg     string
}

func (s *sgrState) scan(text string) {
	for i := 0; i < len(text); {
		if text[i] == 0x1b && i+1 < len(text) && text[i+1] == '[' {
			j := i + 2
			for j < len(text) && (text[j] >= '0' && text[j] <= '9' || text[j] == ';') {
				j++
			}
			if j < len(text) && text[j] == 'm' {
				s.apply(text[i+2 : j])
				i = j + 1
				continue
			}
		}
		i++
	}
}

func (s *sgrState) apply(code string) {
	for _, part := range strings.Split(code, ";") {
		switch part {
		case "", "0":
			s.bold, s.italic, s.fg = false, false, ""
		case "1":
			s.bold = true
		case "22":
			s.bold = false
		case "3":
			s.italic = true
		case "23":
			s.italic = false
		case "31", "32", "33", "34", "35", "36", "90":
			s.fg = "\x1b[" + part + "m"
		case "39":
			s.fg = ""
		}
	}
}

func (s sgrState) codes() string {
	var b strings.Builder
	if s.bold {
		b.WriteString(ansiBold)
	}
	if s.italic {
		b.WriteString(ansiItalic)
	}
	b.WriteString(s.fg)
	return b.String()
}

// wrapANSI greedily wraps styled text at spaces. Words longer than the width
// are kept intact so identifiers and URLs stay copy-pasteable. Styles open at a
// line break are closed and reopened on the next line.
func wrapANSI(s string, width int, color bool) []string {
	if width <= 0 || visibleWidth(s) <= width {
		return []string{s}
	}
	var (
		lines []string
		cur   strings.Builder
		curW  int
		st    sgrState
	)
	newLine := func() {
		line := cur.String()
		if color && st.codes() != "" {
			line += ansiReset
		}
		lines = append(lines, line)
		cur.Reset()
		curW = 0
		if color {
			cur.WriteString(st.codes())
		}
	}

	words := strings.Split(s, " ")
	for i, word := range words {
		ww := visibleWidth(word)
		if i > 0 && curW > 0 && curW+1+ww > width {
			newLine()
		}
		if curW > 0 {
			cur.WriteByte(' ')
			curW++
		}
		cur.WriteString(word)
		curW += ww
		st.scan(word)
	}
	if curW > 0 || strings.TrimSpace(cur.String()) != "" {
		lines = append(lines, cur.String())
	}
	return lines
}
