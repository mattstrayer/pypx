package enrichment

import (
	"regexp"
	"strings"
)

// NormalizeName returns the PEP 503 normalized form of a project or extra
// name (PEP 685 uses the same rule for extras): lowercase, with every run of
// '-', '_' and '.' collapsed to a single '-'.
func NormalizeName(s string) string {
	return nameSepRe.ReplaceAllString(strings.ToLower(strings.TrimSpace(s)), "-")
}

var nameSepRe = regexp.MustCompile(`[-_.]+`)

// A PEP 508 marker is parsed only far enough to pull out `extra == "name"`
// clauses and to print the remainder in one canonical spacing. The grammar is:
//
//	or   := and ("or" and)*
//	and  := atom ("and" atom)*
//	atom := "(" or ")" | operand op operand
type markerKind int

const (
	markerAtom markerKind = iota
	markerAnd
	markerOr
)

type markerNode struct {
	kind markerKind
	kids []*markerNode
	text string // canonical `lhs op rhs` for an atom
	// extra is the normalized extra name when the atom is `extra == "x"`
	// (or `"x" == extra`); empty otherwise.
	extra string
}

// maxMarkerAlternatives caps the and/or expansion in markerAlternatives so a
// hostile marker cannot make it grow exponentially.
const maxMarkerAlternatives = 32

// markerTokenRe scans one token: a parenthesis, a quoted string, a comparison
// operator, or a bare word.
var markerTokenRe = regexp.MustCompile(`^\s*(?:(\()|(\))|"([^"]*)"|'([^']*)'|(===|==|!=|<=|>=|~=|<|>)|([A-Za-z_][A-Za-z0-9_.]*))`)

type markerToken struct {
	kind  byte // '(' ')' 's' string, 'o' operator, 'w' word
	value string
}

func tokenizeMarker(s string) ([]markerToken, bool) {
	var toks []markerToken
	for strings.TrimSpace(s) != "" {
		m := markerTokenRe.FindStringSubmatch(s)
		if m == nil {
			return nil, false
		}
		switch {
		case m[1] != "":
			toks = append(toks, markerToken{kind: '('})
		case m[2] != "":
			toks = append(toks, markerToken{kind: ')'})
		case strings.HasPrefix(strings.TrimSpace(m[0]), `"`):
			toks = append(toks, markerToken{kind: 's', value: m[3]})
		case strings.HasPrefix(strings.TrimSpace(m[0]), `'`):
			toks = append(toks, markerToken{kind: 's', value: m[4]})
		case m[5] != "":
			toks = append(toks, markerToken{kind: 'o', value: m[5]})
		default:
			toks = append(toks, markerToken{kind: 'w', value: m[6]})
		}
		s = s[len(m[0]):]
	}
	return toks, true
}

type markerParser struct {
	toks []markerToken
	pos  int
}

func (p *markerParser) peek() (markerToken, bool) {
	if p.pos >= len(p.toks) {
		return markerToken{}, false
	}
	return p.toks[p.pos], true
}

func (p *markerParser) isWord(w string) bool {
	t, ok := p.peek()
	return ok && t.kind == 'w' && t.value == w
}

func (p *markerParser) parseOr() (*markerNode, bool) {
	first, ok := p.parseAnd()
	if !ok {
		return nil, false
	}
	kids := []*markerNode{first}
	for p.isWord("or") {
		p.pos++
		next, ok := p.parseAnd()
		if !ok {
			return nil, false
		}
		kids = append(kids, next)
	}
	if len(kids) == 1 {
		return first, true
	}
	return &markerNode{kind: markerOr, kids: kids}, true
}

func (p *markerParser) parseAnd() (*markerNode, bool) {
	first, ok := p.parseAtom()
	if !ok {
		return nil, false
	}
	kids := []*markerNode{first}
	for p.isWord("and") {
		p.pos++
		next, ok := p.parseAtom()
		if !ok {
			return nil, false
		}
		kids = append(kids, next)
	}
	if len(kids) == 1 {
		return first, true
	}
	return &markerNode{kind: markerAnd, kids: kids}, true
}

func (p *markerParser) parseAtom() (*markerNode, bool) {
	t, ok := p.peek()
	if !ok {
		return nil, false
	}
	if t.kind == '(' {
		p.pos++
		inner, ok := p.parseOr()
		if !ok {
			return nil, false
		}
		if c, ok := p.peek(); !ok || c.kind != ')' {
			return nil, false
		}
		p.pos++
		return inner, true
	}
	lhs, ok := p.parseOperand()
	if !ok {
		return nil, false
	}
	op, ok := p.parseOperator()
	if !ok {
		return nil, false
	}
	rhs, ok := p.parseOperand()
	if !ok {
		return nil, false
	}
	n := &markerNode{kind: markerAtom, text: lhs.render() + " " + op + " " + rhs.render()}
	if op == "==" {
		switch {
		case lhs.kind == 'w' && lhs.value == "extra" && rhs.kind == 's':
			n.extra = NormalizeName(rhs.value)
		case rhs.kind == 'w' && rhs.value == "extra" && lhs.kind == 's':
			n.extra = NormalizeName(lhs.value)
		}
	}
	return n, true
}

func (t markerToken) render() string {
	if t.kind != 's' {
		return t.value
	}
	if strings.Contains(t.value, `"`) {
		return "'" + t.value + "'"
	}
	return `"` + t.value + `"`
}

func (p *markerParser) parseOperand() (markerToken, bool) {
	t, ok := p.peek()
	if !ok || (t.kind != 's' && t.kind != 'w') {
		return markerToken{}, false
	}
	if t.kind == 'w' && (t.value == "and" || t.value == "or" || t.value == "in" || t.value == "not") {
		return markerToken{}, false
	}
	p.pos++
	return t, true
}

func (p *markerParser) parseOperator() (string, bool) {
	t, ok := p.peek()
	if !ok {
		return "", false
	}
	switch {
	case t.kind == 'o':
		p.pos++
		return t.value, true
	case t.kind == 'w' && t.value == "in":
		p.pos++
		return "in", true
	case t.kind == 'w' && t.value == "not":
		p.pos++
		if !p.isWord("in") {
			return "", false
		}
		p.pos++
		return "not in", true
	}
	return "", false
}

func parseMarker(s string) (*markerNode, bool) {
	toks, ok := tokenizeMarker(s)
	if !ok || len(toks) == 0 {
		return nil, false
	}
	p := &markerParser{toks: toks}
	n, ok := p.parseOr()
	if !ok || p.pos != len(toks) {
		return nil, false
	}
	return n, true
}

// render prints the node with single spaces, lowercase and/or, and
// parentheses only where an `or` sits inside an `and`.
func (n *markerNode) render() string {
	switch n.kind {
	case markerAtom:
		return n.text
	case markerAnd:
		parts := make([]string, len(n.kids))
		for i, k := range n.kids {
			parts[i] = k.render()
			if k.kind == markerOr {
				parts[i] = "(" + parts[i] + ")"
			}
		}
		return strings.Join(parts, " and ")
	default:
		parts := make([]string, len(n.kids))
		for i, k := range n.kids {
			parts[i] = k.render()
		}
		return strings.Join(parts, " or ")
	}
}

// markerAlternatives expands the marker into alternatives, each a conjunction
// of atoms. It reports false when the expansion exceeds maxMarkerAlternatives.
func markerAlternatives(n *markerNode) ([][]*markerNode, bool) {
	switch n.kind {
	case markerAtom:
		return [][]*markerNode{{n}}, true
	case markerOr:
		var out [][]*markerNode
		for _, k := range n.kids {
			alts, ok := markerAlternatives(k)
			if !ok {
				return nil, false
			}
			out = append(out, alts...)
			if len(out) > maxMarkerAlternatives {
				return nil, false
			}
		}
		return out, true
	default:
		out := [][]*markerNode{{}}
		for _, k := range n.kids {
			alts, ok := markerAlternatives(k)
			if !ok {
				return nil, false
			}
			next := make([][]*markerNode, 0, len(out)*len(alts))
			for _, head := range out {
				for _, tail := range alts {
					combined := append(append([]*markerNode{}, head...), tail...)
					next = append(next, combined)
				}
			}
			if len(next) > maxMarkerAlternatives {
				return nil, false
			}
			out = next
		}
		return out, true
	}
}

// markerPlacement says where a dependency belongs: under extra (when set) or
// in the required list, and the environment marker left once the extra clause
// is removed.
type markerPlacement struct {
	extra  string
	marker string
}

// placeMarker decides where a requirement with this marker belongs. Every
// alternative that names an extra becomes one placement under that extra. When
// the marker has no extra clause, or an `or` mixes extra and non-extra
// alternatives (so the requirement is also needed without the extra), it is a
// single required placement that keeps the whole marker. An unparseable marker
// is kept verbatim for the same reason.
func placeMarker(marker string) []markerPlacement {
	marker = strings.TrimSpace(marker)
	if marker == "" {
		return []markerPlacement{{}}
	}
	node, ok := parseMarker(marker)
	if !ok {
		return []markerPlacement{{marker: marker}}
	}
	whole := []markerPlacement{{marker: node.render()}}
	alts, ok := markerAlternatives(node)
	if !ok {
		return whole
	}
	seen := map[markerPlacement]bool{}
	var out []markerPlacement
	for _, alt := range alts {
		extra := ""
		var rest []string
		for _, atom := range alt {
			switch {
			case atom.extra == "":
				rest = append(rest, atom.text)
			case extra == "" || extra == atom.extra:
				extra = atom.extra
			default:
				// `extra == "a" and extra == "b"` can never hold.
				return whole
			}
		}
		if extra == "" {
			return whole
		}
		p := markerPlacement{extra: extra, marker: strings.Join(rest, " and ")}
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	return out
}
