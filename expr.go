// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 kept contributors

package main

import (
	"fmt"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// A small expression language for transition conditions:
//
//	temperature > 30 && status == "on"
//	(a.b < 1 || !armed) && sensors.0.ok != false
//
// Operands are numbers, "strings" or 'strings', true, false, null and field
// paths into the input JSON (dot separated; numeric segments index arrays).
// Operators, loosest first: ||, &&, == != < > <= >=, unary !. Missing paths
// evaluate to null. Ordering comparisons between values that are not both
// numbers or both strings are false.

// Expr is a compiled condition.
type Expr interface {
	Eval(input any) any
}

type tokKind int

const (
	tEOF tokKind = iota
	tNum
	tStr
	tIdent
	tOp
	tLParen
	tRParen
)

type token struct {
	kind tokKind
	text string
	num  float64
	pos  int
}

func lex(src string) ([]token, error) {
	var toks []token
	i := 0
	for i < len(src) {
		c := src[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			i++
		case c == '(':
			toks = append(toks, token{kind: tLParen, text: "(", pos: i})
			i++
		case c == ')':
			toks = append(toks, token{kind: tRParen, text: ")", pos: i})
			i++
		case c == '"' || c == '\'':
			q := c
			j := i + 1
			var sb strings.Builder
			for ; j < len(src) && src[j] != q; j++ {
				if src[j] == '\\' && j+1 < len(src) {
					j++
				}
				sb.WriteByte(src[j])
			}
			if j >= len(src) {
				return nil, fmt.Errorf("unterminated string at %d", i)
			}
			toks = append(toks, token{kind: tStr, text: sb.String(), pos: i})
			i = j + 1
		case c >= '0' && c <= '9' || (c == '-' && i+1 < len(src) && src[i+1] >= '0' && src[i+1] <= '9' && prevIsOperandBoundary(toks)):
			j := i + 1
			for j < len(src) && (src[j] >= '0' && src[j] <= '9' || src[j] == '.' || src[j] == 'e' || src[j] == 'E' ||
				((src[j] == '+' || src[j] == '-') && (src[j-1] == 'e' || src[j-1] == 'E'))) {
				j++
			}
			n, err := strconv.ParseFloat(src[i:j], 64)
			if err != nil {
				return nil, fmt.Errorf("bad number %q at %d", src[i:j], i)
			}
			toks = append(toks, token{kind: tNum, num: n, text: src[i:j], pos: i})
			i = j
		case c == '_' || c == '$' || unicode.IsLetter(runeAt(src, i)):
			j := i
			for j < len(src) {
				r, size := utf8.DecodeRuneInString(src[j:])
				if !strings.ContainsRune("_$.-", r) && !unicode.IsLetter(r) && !unicode.IsDigit(r) && !unicode.IsMark(r) {
					break
				}
				j += size
			}
			toks = append(toks, token{kind: tIdent, text: src[i:j], pos: i})
			i = j
		default:
			two := ""
			if i+1 < len(src) {
				two = src[i : i+2]
			}
			switch two {
			case "==", "!=", "<=", ">=", "&&", "||":
				toks = append(toks, token{kind: tOp, text: two, pos: i})
				i += 2
				continue
			}
			if c == '<' || c == '>' || c == '!' {
				toks = append(toks, token{kind: tOp, text: string(c), pos: i})
				i++
				continue
			}
			return nil, fmt.Errorf("unexpected %q at %d", runeAt(src, i), i)
		}
	}
	return append(toks, token{kind: tEOF, pos: len(src)}), nil
}

func runeAt(s string, i int) rune {
	r, _ := utf8.DecodeRuneInString(s[i:])
	return r
}

// prevIsOperandBoundary reports whether a '-' here starts a negative number
// (i.e. the previous token is not an operand).
func prevIsOperandBoundary(toks []token) bool {
	if len(toks) == 0 {
		return true
	}
	k := toks[len(toks)-1].kind
	return k == tOp || k == tLParen
}

// maxDepth bounds nested parentheses and "!", which the parser and Eval recurse on.
const maxDepth = 200

type parser struct {
	toks  []token
	i     int
	depth int
}

// Compile parses a condition expression.
func Compile(src string) (Expr, error) {
	if strings.TrimSpace(src) == "" {
		return nil, fmt.Errorf("empty expression")
	}
	toks, err := lex(src)
	if err != nil {
		return nil, err
	}
	p := &parser{toks: toks}
	e, err := p.or()
	if err != nil {
		return nil, err
	}
	if t := p.peek(); t.kind != tEOF {
		return nil, fmt.Errorf("unexpected %q at %d", t.text, t.pos)
	}
	return e, nil
}

func (p *parser) peek() token { return p.toks[p.i] }
func (p *parser) next() token { t := p.toks[p.i]; p.i++; return t }

func (p *parser) or() (Expr, error) {
	l, err := p.and()
	if err != nil {
		return nil, err
	}
	for p.peek().kind == tOp && p.peek().text == "||" {
		p.next()
		r, err := p.and()
		if err != nil {
			return nil, err
		}
		l = logic{op: "||", l: l, r: r}
	}
	return l, nil
}

func (p *parser) and() (Expr, error) {
	l, err := p.cmp()
	if err != nil {
		return nil, err
	}
	for p.peek().kind == tOp && p.peek().text == "&&" {
		p.next()
		r, err := p.cmp()
		if err != nil {
			return nil, err
		}
		l = logic{op: "&&", l: l, r: r}
	}
	return l, nil
}

func (p *parser) cmp() (Expr, error) {
	l, err := p.unary()
	if err != nil {
		return nil, err
	}
	if t := p.peek(); t.kind == tOp {
		switch t.text {
		case "==", "!=", "<", ">", "<=", ">=":
			p.next()
			r, err := p.unary()
			if err != nil {
				return nil, err
			}
			if n := p.peek(); n.kind == tOp && n.text != "&&" && n.text != "||" {
				return nil, fmt.Errorf("chained comparison at %d; use && or parentheses", n.pos)
			}
			return compare{op: t.text, l: l, r: r}, nil
		}
	}
	return l, nil
}

func (p *parser) unary() (Expr, error) {
	if p.depth++; p.depth > maxDepth {
		return nil, fmt.Errorf("expression is nested more than %d levels deep", maxDepth)
	}
	defer func() { p.depth-- }()
	if t := p.peek(); t.kind == tOp && t.text == "!" {
		p.next()
		e, err := p.unary()
		if err != nil {
			return nil, err
		}
		return not{e}, nil
	}
	return p.primary()
}

func (p *parser) primary() (Expr, error) {
	t := p.next()
	switch t.kind {
	case tNum:
		return lit{t.num}, nil
	case tStr:
		return lit{t.text}, nil
	case tIdent:
		switch t.text {
		case "true":
			return lit{true}, nil
		case "false":
			return lit{false}, nil
		case "null":
			return lit{nil}, nil
		}
		for _, seg := range strings.Split(t.text, ".") {
			if seg == "" {
				return nil, fmt.Errorf("bad field path %q at %d", t.text, t.pos)
			}
		}
		return path(strings.Split(t.text, ".")), nil
	case tLParen:
		e, err := p.or()
		if err != nil {
			return nil, err
		}
		if c := p.next(); c.kind != tRParen {
			return nil, fmt.Errorf("expected ) at %d", c.pos)
		}
		return e, nil
	case tEOF:
		return nil, fmt.Errorf("unexpected end of expression")
	}
	return nil, fmt.Errorf("unexpected %q at %d", t.text, t.pos)
}

type lit struct{ v any }

func (l lit) Eval(any) any { return l.v }

type path []string

func (p path) Eval(input any) any { return Lookup(input, p) }

// Lookup walks a field path through decoded JSON.
func Lookup(v any, segs []string) any {
	for _, s := range segs {
		switch c := v.(type) {
		case map[string]any:
			v = c[s]
		case []any:
			i, err := strconv.Atoi(s)
			if err != nil || i < 0 || i >= len(c) {
				return nil
			}
			v = c[i]
		default:
			return nil
		}
	}
	return v
}

type not struct{ e Expr }

func (n not) Eval(in any) any { return !truthy(n.e.Eval(in)) }

type logic struct {
	op   string
	l, r Expr
}

func (g logic) Eval(in any) any {
	if g.op == "&&" {
		return truthy(g.l.Eval(in)) && truthy(g.r.Eval(in))
	}
	return truthy(g.l.Eval(in)) || truthy(g.r.Eval(in))
}

type compare struct {
	op   string
	l, r Expr
}

func (c compare) Eval(in any) any {
	a, b := c.l.Eval(in), c.r.Eval(in)
	switch c.op {
	case "==":
		return equal(a, b)
	case "!=":
		return !equal(a, b)
	}
	if x, ok := a.(float64); ok {
		if y, ok := b.(float64); ok {
			switch c.op {
			case "<":
				return x < y
			case ">":
				return x > y
			case "<=":
				return x <= y
			case ">=":
				return x >= y
			}
		}
	}
	if x, ok := a.(string); ok {
		if y, ok := b.(string); ok {
			switch c.op {
			case "<":
				return x < y
			case ">":
				return x > y
			case "<=":
				return x <= y
			case ">=":
				return x >= y
			}
		}
	}
	return false
}

func equal(a, b any) bool {
	switch x := a.(type) {
	case nil:
		return b == nil
	case float64:
		y, ok := b.(float64)
		return ok && x == y
	case string:
		y, ok := b.(string)
		return ok && x == y
	case bool:
		y, ok := b.(bool)
		return ok && x == y
	}
	return false // objects and arrays never compare equal
}

func truthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case float64:
		return x != 0
	case string:
		return x != ""
	}
	return true
}
