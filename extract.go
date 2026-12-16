package bibtex

import (
	"bytes"
	"sort"
)

// fencedBlocks returns the content byte ranges of Markdown fenced code
// blocks. An unclosed fence runs to the end of the input, as in CommonMark.
func fencedBlocks(data []byte) [][2]int {
	if !bytes.Contains(data, []byte("```")) && !bytes.Contains(data, []byte("~~~")) {
		return nil
	}
	var blocks [][2]int
	var fence byte
	var fenceLen, contentStart int
	for lineStart := 0; lineStart < len(data); {
		lineEnd := len(data)
		if i := bytes.IndexByte(data[lineStart:], '\n'); i >= 0 {
			lineEnd = lineStart + i + 1
		}
		c, n, rest := fenceMarker(data[lineStart:lineEnd])
		switch {
		case fence == 0 && n >= 3 && (c != '`' || bytes.IndexByte(rest, '`') < 0):
			fence, fenceLen, contentStart = c, n, lineEnd
		case fence != 0 && c == fence && n >= fenceLen && len(bytes.TrimSpace(rest)) == 0:
			blocks = append(blocks, [2]int{contentStart, lineStart})
			fence = 0
		}
		lineStart = lineEnd
	}
	if fence != 0 {
		blocks = append(blocks, [2]int{contentStart, len(data)})
	}
	return blocks
}

// fenceMarker reports the fence character and run length opening line, with
// up to three spaces of indentation and blockquote markers, and the text
// after the run.
func fenceMarker(line []byte) (byte, int, []byte) {
	line = bytes.TrimPrefix(line, []byte("\xEF\xBB\xBF"))
	i := 0
	for {
		start := i
		for i < len(line) && i-start < 3 && line[i] == ' ' {
			i++
		}
		if i >= len(line) || line[i] != '>' {
			break
		}
		i++
		if i < len(line) && line[i] == ' ' {
			i++
		}
	}
	if i >= len(line) || (line[i] != '`' && line[i] != '~') {
		return 0, 0, nil
	}
	c := line[i]
	n := 0
	for i+n < len(line) && line[i+n] == c {
		n++
	}
	return c, n, line[i+n:]
}

// looksLikeEntry reports whether data at the @ begins "@type{key," or the
// keyless "@type{field =", with an alphabetic type and a key free of
// characters that cannot appear in one. This rejects decorators and
// annotations such as @dataclass(frozen=True).
func looksLikeEntry(data []byte, at int) bool {
	i := at + 1
	skip := func() {
		for i < len(data) && (data[i] == ' ' || data[i] == '\t') {
			i++
		}
	}
	skip()
	s := i
	for i < len(data) && (data[i]|0x20 >= 'a' && data[i]|0x20 <= 'z') {
		i++
	}
	if i == s {
		return false
	}
	skip()
	if i >= len(data) || (data[i] != '{' && data[i] != '(') {
		return false
	}
	braced := data[i] == '{'
	i++
	for i < len(data) && isSpace(data[i]) {
		i++
	}
	for i < len(data) && !isSpace(data[i]) && !bytes.ContainsRune([]byte(",{}()\"'#%=\\"), rune(data[i])) {
		i++
	}
	skip()
	if i >= len(data) {
		return false
	}
	// A keyless entry starts with a field; only accept that form with braces,
	// since annotations like @Retry(times = 3) use parentheses.
	if data[i] == '=' {
		return braced
	}
	if data[i] != ',' {
		return false
	}
	// After the key, require a field assignment or the closing delimiter so
	// that macro calls like @variable(model, x >= 0) are rejected.
	i++
	for i < len(data) && (isSpace(data[i]) || data[i] == '>') {
		i++
	}
	if i >= len(data) || data[i] == '}' || data[i] == ')' {
		return true
	}
	s = i
	for i < len(data) && isIdentChar(data[i]) {
		i++
	}
	skip()
	return i > s && i < len(data) && data[i] == '='
}

// entryLineStart is atLineStart that also accepts list markers, quote
// markers and an inline code backtick before the @, as READMEs use.
func entryLineStart(data []byte, at int) bool {
	start := 0
	if bytes.HasPrefix(data, []byte("\xEF\xBB\xBF")) {
		start = 3
	}
	for i := at - 1; i >= start; i-- {
		switch data[i] {
		case '\n':
			return true
		case ' ', '\t', '`', '>', '-', '*', '+':
		default:
			return false
		}
	}
	return true
}

// inBlockquote reports whether a > marker precedes the @ on its line.
func inBlockquote(data []byte, at int) bool {
	for i := at - 1; i >= 0 && data[i] != '\n'; i-- {
		if data[i] == '>' {
			return true
		}
	}
	return false
}

// stripQuoteMarkers removes > markers that begin continuation lines of a
// value. It reuses b.
func stripQuoteMarkers(b []byte) []byte {
	out := b[:0]
	lineStart := false
	for _, c := range b {
		switch {
		case c == '\n':
			lineStart = true
		case lineStart && c == '>':
			continue
		case lineStart && c != ' ' && c != '\t':
			lineStart = false
		}
		out = append(out, c)
	}
	return out
}

// lineIndent returns the number of spaces and tabs before the @ at at, or 0
// when anything else precedes it on its line.
func lineIndent(data []byte, at int) int {
	n := 0
	for i := at - 1; i >= 0 && data[i] != '\n'; i-- {
		if data[i] != ' ' && data[i] != '\t' {
			return 0
		}
		n++
	}
	return n
}

// dedentEnds bounds entries in indented code blocks, such as a
// reStructuredText code directive. An entry ends at the start of the first
// later non-blank line indented less, or the end of that line when it starts
// with a closing delimiter.
//
// It scans forward only as far as the entry asked about needs and keeps the
// bounds of the blocks it passes, so no line is scanned twice however the
// indents nest.
type dedentEnds struct {
	// next is the start of the first unscanned line.
	next int
	// blocks holds the scanned blocks by indent, in input order.
	blocks map[int][]dedentBlock
	// open holds the indents of unresolved blocks, shallowest first. The
	// open block for an indent is the last one in blocks.
	open []int
}

// dedentBlock is a run of entries at one indent with no shallower line
// between them, which therefore share an end. at is the @ of the first, and
// end is -1 until resolved.
type dedentBlock struct{ at, end int }

// end returns the bound for the entry whose @ is at at, indent bytes into its
// line. Calls must be in increasing order of at.
func (d *dedentEnds) end(data []byte, at, indent int) int {
	if at >= d.next {
		d.next = at - indent
		clear(d.blocks)
		d.open = d.open[:0]
		d.scanLine(data)
	}
	blocks := d.blocks[indent]
	i := sort.Search(len(blocks), func(i int) bool { return blocks[i].at > at }) - 1
	if i < 0 {
		return len(data)
	}
	for blocks[i].end < 0 && d.next < len(data) {
		d.scanLine(data)
	}
	if blocks[i].end < 0 {
		return len(data)
	}
	return blocks[i].end
}

func (d *dedentEnds) scanLine(data []byte) {
	start, end := d.next, len(data)
	if j := bytes.IndexByte(data[start:], '\n'); j >= 0 {
		end = start + j + 1
	}
	d.next = end
	n := 0
	for start+n < end && (data[start+n] == ' ' || data[start+n] == '\t') {
		n++
	}
	at := start + n
	if at >= end || isSpace(data[at]) {
		return
	}
	bound := start
	if data[at] == '}' || data[at] == ')' {
		bound = end
	}
	for len(d.open) > 0 && d.open[len(d.open)-1] > n {
		closed := d.blocks[d.open[len(d.open)-1]]
		closed[len(closed)-1].end = bound
		d.open = d.open[:len(d.open)-1]
	}
	if n == 0 || data[at] != '@' || len(d.open) > 0 && d.open[len(d.open)-1] == n {
		return
	}
	if looksLikeEntry(data, at) {
		if d.blocks == nil {
			d.blocks = map[int][]dedentBlock{}
		}
		d.blocks[n] = append(d.blocks[n], dedentBlock{at, -1})
		d.open = append(d.open, n)
	}
}
