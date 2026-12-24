package parse

import (
	"oneyaml.dev/go/internal/scan"
)

// directives reads the %YAML and %TAG directives before an explicit document
// start. Reserved directives are skipped.
func (p *Parser) directives() error {
	p.tags = p.tags[:0]
	p.version = [2]int{}
	for {
		t, err := p.peek()
		if err != nil {
			return err
		}
		if t.Kind != scan.Directive {
			return nil
		}
		if err := p.directive(t.Start, t.End); err != nil {
			return err
		}
		p.sc.Skip()
	}
}

func isWS(c byte) bool { return c == ' ' || c == '\t' }

// field returns the next white-space separated field of src[i:e].
func (p *Parser) field(i, e int) (s, end int) {
	for i < e && isWS(p.src[i]) {
		i++
	}
	s = i
	for i < e && !isWS(p.src[i]) {
		i++
	}
	return s, i
}

func (p *Parser) directive(s, e int) error {
	b := p.src
	ns, ne := p.field(s+1, e)
	switch string(b[ns:ne]) { // the conversion does not allocate in a switch
	case "YAML":
		if p.version[0] != 0 {
			return p.errAt(s, "found a duplicate %YAML directive")
		}
		vs, ve := p.field(ne, e)
		xs, xe := p.field(ve, e)
		if vs == ve || xe > xs {
			return p.errAt(s, "malformed %YAML directive")
		}
		maj, min, ok := parseVersion(b[vs:ve])
		if !ok {
			return p.errAt(vs, "malformed version number in %YAML directive")
		}
		if maj != 1 {
			return p.errAt(vs, "unsupported YAML version")
		}
		p.version = [2]int{maj, min}
	case "TAG":
		hs, he := p.field(ne, e)
		ps, pe := p.field(he, e)
		xs, xe := p.field(pe, e)
		if hs == he || ps == pe || xe > xs {
			return p.errAt(s, "malformed %TAG directive")
		}
		if b[hs] != '!' || he-hs > 1 && b[he-1] != '!' {
			return p.errAt(hs, "a tag handle must start and end with '!'")
		}
		for i := hs + 1; i < he-1 && he-hs > 1; i++ {
			c := b[i]
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-') {
				return p.errAt(i, "invalid character in a tag handle")
			}
		}
		if p.handleIndex(b[hs:he]) >= 0 {
			return p.errAt(hs, "found a duplicate %TAG directive")
		}
		p.addDirective(tagDirective{hs, he, ps, pe})
	}
	return nil
}

func parseVersion(b []byte) (maj, min int, ok bool) {
	i := 0
	for i < len(b) && b[i] >= '0' && b[i] <= '9' && i < 6 {
		maj = maj*10 + int(b[i]-'0')
		i++
	}
	if i == 0 || i >= len(b) || b[i] != '.' {
		return 0, 0, false
	}
	i++
	j := i
	for i < len(b) && b[i] >= '0' && b[i] <= '9' && i-j < 6 {
		min = min*10 + int(b[i]-'0')
		i++
	}
	return maj, min, i > j && i == len(b)
}

// splitTag splits the tag text at [s,e) into its handle and suffix. A verbatim
// tag "!<...>" has no handle.
func (p *Parser) splitTag(s, e int) (hEnd int, verbatim bool) {
	b := p.src
	if e-s >= 2 && b[s+1] == '<' {
		return s, true
	}
	for i := s + 1; i < e; i++ {
		if b[i] == '!' {
			return i + 1, false
		}
	}
	return s + 1, false
}

const defaultTagPrefix = "tag:yaml.org,2002:"

// lookupPrefix finds the prefix registered for the handle src[s:e] in the
// current document. It returns the prefix as a span of the source; found is
// false when only a default applies (see defaultPrefix).
func (p *Parser) lookupPrefix(s, e int) (ps, pe int, found bool) {
	// One tag is looked up several times over: to check it, to count it and to
	// build it. s is where the tag starts, which names it.
	if p.hitAt == s+1 {
		return p.hitPS, p.hitPE, p.hitPE > 0
	}
	if i := p.handleIndex(p.src[s:e]); i >= 0 {
		ps, pe = p.tags[i].ps, p.tags[i].pe
	}
	p.hitAt, p.hitPS, p.hitPE = s+1, ps, pe
	return ps, pe, pe > 0
}

// fewDirectives is how many %TAG handles are compared one by one; more than
// that are looked up in a map, so that reading a document does not take time that
// grows with tags times directives.
const fewDirectives = 8

// handleIndex returns the index in p.tags of the directive for handle, or -1.
func (p *Parser) handleIndex(handle []byte) int {
	if len(p.tags) > fewDirectives {
		p.compared++
		if i, ok := p.byHandle[string(handle)]; ok {
			return i
		}
		return -1
	}
	for i, d := range p.tags {
		p.compared++
		if string(p.src[d.hs:d.he]) == string(handle) {
			return i
		}
	}
	return -1
}

func (p *Parser) addDirective(d tagDirective) {
	p.tags = append(p.tags, d)
	switch n := len(p.tags); {
	case n == fewDirectives+1:
		p.byHandle = make(map[string]int, 2*n)
		for i, d := range p.tags {
			p.byHandle[string(p.src[d.hs:d.he])] = i
		}
	case n > fewDirectives+1:
		p.byHandle[string(p.src[d.hs:d.he])] = n - 1
	}
}

// defaultPrefix returns the prefix of the primary "!" and secondary "!!"
// handles when no %TAG directive redefines them.
func (p *Parser) defaultPrefix(s, e int) (string, bool) {
	switch e - s {
	case 1:
		return "!", true
	case 2:
		if p.src[s+1] == '!' {
			return defaultTagPrefix, true
		}
	}
	return "", false
}

// checkTag verifies that the tag at [s,e) can be resolved.
func (p *Parser) checkTag(s, e int) error {
	hEnd, verbatim := p.splitTag(s, e)
	if verbatim {
		return nil
	}
	if hEnd == e && hEnd-s > 1 {
		return p.errAt(s, "a tag shorthand needs a suffix")
	}
	if hEnd-s == 1 || len(p.tags) == 0 && hEnd-s == 2 && p.src[s+1] == '!' {
		return nil
	}
	if _, _, ok := p.lookupPrefix(s, hEnd); !ok {
		if _, ok := p.defaultPrefix(s, hEnd); !ok {
			return p.errAt(s, "found an undefined tag handle")
		}
	}
	return nil
}

// TagLen returns the length of the written-out form of the tag at src[s:e] when
// it uses a handle that a %TAG directive of the current document declares: the
// prefix plus the suffix as written. It returns 0 for every other tag, and builds no text.
// Like AppendTag it must be called while the tag's document is current. It takes
// the span and not the event so that asking through an interface does not move
// the caller's event to the heap. The last argument is for inputs that replay
// recorded events; a parser has no use for it.
func (p *Parser) TagLen(s, e, _ int) int {
	if len(p.tags) == 0 || e <= s {
		return 0
	}
	return p.declaredLen(s, e)
}

func (p *Parser) declaredLen(s, e int) int {
	hEnd, verbatim := p.splitTag(s, e)
	if verbatim || hEnd == e && e-s == 1 {
		return 0
	}
	if ps, pe, ok := p.lookupPrefix(s, hEnd); ok {
		return pe - ps + e - hEnd
	}
	return 0
}

// Written returns the sum of TagLen over the tags read since Reset, held at the
// largest int when it would pass it.
func (p *Parser) Written() int { return p.written }

// AppendTag appends the resolved tag of ev to dst: the %TAG prefix (or the
// default for "!" and "!!") followed by the percent-decoded suffix. A verbatim
// tag "!<x>" gives "x" and the non-specific tag "!" gives "!". It must be called
// while the document that contains ev is current, before the next DocumentStart
// is read, because %TAG directives are per document.
func (p *Parser) AppendTag(dst []byte, ev *Event) ([]byte, error) {
	if !ev.HasTag() {
		return dst, nil
	}
	s, e := ev.TagStart, ev.TagEnd
	hEnd, verbatim := p.splitTag(s, e)
	if verbatim {
		return appendPercent(dst, p.src[s+2:e-1]), nil
	}
	if hEnd == e && e-s == 1 {
		return append(dst, '!'), nil
	}
	if err := p.checkTag(s, e); err != nil {
		return dst, err
	}
	if ps, pe, ok := p.lookupPrefix(s, hEnd); ok {
		dst = append(dst, p.src[ps:pe]...)
	} else {
		prefix, _ := p.defaultPrefix(s, hEnd)
		dst = append(dst, prefix...)
	}
	return appendPercent(dst, p.src[hEnd:e]), nil
}

func unhex(c byte) int {
	switch {
	case c >= '0' && c <= '9':
		return int(c - '0')
	case c >= 'a' && c <= 'f':
		return int(c-'a') + 10
	case c >= 'A' && c <= 'F':
		return int(c-'A') + 10
	}
	return -1
}

func appendPercent(dst, b []byte) []byte {
	for i := 0; i < len(b); i++ {
		if b[i] == '%' && i+2 < len(b) && unhex(b[i+1]) >= 0 && unhex(b[i+2]) >= 0 {
			if v := byte(unhex(b[i+1])<<4 | unhex(b[i+2])); v < 0x80 {
				dst = append(dst, v)
				i += 2
				continue
			}
			// An escaped non-ASCII byte stays as written: tag characters are kept
			// exactly as presented [YAML 1.2 section 5.6].
		}
		dst = append(dst, b[i])
	}
	return dst
}
