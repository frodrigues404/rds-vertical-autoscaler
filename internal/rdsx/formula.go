package rdsx

import (
	"fmt"
	"strconv"
	"strings"
	"unicode"
)

// evalFormula evaluates an RDS parameter value such as "5000",
// "{DBInstanceClassMemory/12582880}" or
// "LEAST({DBInstanceClassMemory/9531392},5000)". It supports numbers, the
// variables in vars, + - * /, braces or parentheses and the functions LEAST,
// GREATEST and SUM.
func evalFormula(s string, vars map[string]float64) (float64, error) {
	p := &parser{src: s, vars: vars}
	v, err := p.expr()
	if p.skip(); err == nil && p.pos < len(p.src) {
		err = fmt.Errorf("unexpected %q", p.src[p.pos:])
	}
	if err != nil {
		return 0, fmt.Errorf("formula %q: %w", s, err)
	}
	return v, nil
}

type parser struct {
	src  string
	pos  int
	vars map[string]float64
}

func (p *parser) skip() {
	for p.pos < len(p.src) && p.src[p.pos] == ' ' {
		p.pos++
	}
}

func (p *parser) peek() byte {
	p.skip()
	if p.pos < len(p.src) {
		return p.src[p.pos]
	}
	return 0
}

func (p *parser) expr() (float64, error) {
	v, err := p.term()
	for err == nil {
		op := p.peek()
		if op != '+' && op != '-' {
			break
		}
		p.pos++
		var r float64
		if r, err = p.term(); op == '+' {
			v += r
		} else {
			v -= r
		}
	}
	return v, err
}

func (p *parser) term() (float64, error) {
	v, err := p.factor()
	for err == nil {
		op := p.peek()
		if op != '*' && op != '/' {
			break
		}
		p.pos++
		var r float64
		if r, err = p.factor(); err != nil {
			break
		}
		if op == '*' {
			v *= r
		} else if r == 0 {
			err = fmt.Errorf("division by zero")
		} else {
			v /= r
		}
	}
	return v, err
}

func (p *parser) factor() (float64, error) {
	switch c := p.peek(); {
	case c == '{' || c == '(':
		p.pos++
		v, err := p.expr()
		if err != nil {
			return 0, err
		}
		if want := map[byte]byte{'{': '}', '(': ')'}[c]; p.peek() != want {
			return 0, fmt.Errorf("missing %q", want)
		}
		p.pos++
		return v, nil
	case c >= '0' && c <= '9' || c == '.':
		start := p.pos
		for p.pos < len(p.src) && (p.src[p.pos] >= '0' && p.src[p.pos] <= '9' || p.src[p.pos] == '.') {
			p.pos++
		}
		return strconv.ParseFloat(p.src[start:p.pos], 64)
	case unicode.IsLetter(rune(c)):
		start := p.pos
		for p.pos < len(p.src) && (unicode.IsLetter(rune(p.src[p.pos])) || unicode.IsDigit(rune(p.src[p.pos]))) {
			p.pos++
		}
		name := p.src[start:p.pos]
		if p.peek() == '(' {
			return p.call(strings.ToUpper(name))
		}
		v, ok := p.vars[name]
		if !ok {
			return 0, fmt.Errorf("unknown variable %s", name)
		}
		return v, nil
	default:
		return 0, fmt.Errorf("unexpected character at %d", p.pos)
	}
}

func (p *parser) call(fn string) (float64, error) {
	if fn != "LEAST" && fn != "GREATEST" && fn != "SUM" {
		return 0, fmt.Errorf("unsupported function %s", fn)
	}
	p.pos++ // (
	var args []float64
	for {
		v, err := p.expr()
		if err != nil {
			return 0, err
		}
		args = append(args, v)
		if c := p.peek(); c == ',' {
			p.pos++
			continue
		} else if c != ')' {
			return 0, fmt.Errorf("missing ')' in %s", fn)
		}
		p.pos++
		break
	}
	v := args[0]
	for _, a := range args[1:] {
		switch fn {
		case "LEAST":
			v = min(v, a)
		case "GREATEST":
			v = max(v, a)
		case "SUM":
			v += a
		}
	}
	return v, nil
}
