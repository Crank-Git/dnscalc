package main

import (
	"errors"
	"fmt"
	"math"
	"math/big"
	"strconv"
	"strings"
)

// Tokenizer rule (decision 2):
//
// The expression is the query name with the zone suffix stripped, so its
// labels are joined with ".". We must turn that back into a token stream.
//
//   - "." is a SEPARATOR that joins two *word* tokens (e.g. "2" "." "plus"
//     -> "2.plus"). It is NOT a separator between digits: "1" "." "5*2"
//     must become "1.5*2", i.e. a decimal point.
//
// Concretely, a "." is a decimal point only when the character before it
// AND the character after it are both digits. When either neighbor is a
// letter it is a separator that joins two tokens. Anything else is an error.
// So:
//
//	"1.5*2" -> ["1.5", "*", "2"]      (dot between digits -> decimal)
//	"2.plus.3" -> ["2", "plus", "3"]  (dot between digit and letter -> sep)
//	"(2).plus" -> ["(", "2", ")", "plus"]  (dot next to a letter -> sep)
//
// Word aliases are case-insensitive and resolved after lowercasing.
// Resolvers may randomize case with 0x20 (per RFC 4343), so we lowercase
// the whole expression before tokenizing.
//
// Tokens: number (*big.Float), operator (+ - * / ^), paren ( ) and word
// alias (plus minus times over pow tet lp rp). Unknown words are an error.

// Value type (M4): a single *big.Float at fixed 1024-bit precision. All
// arithmetic and powers use it; there is no float64 path in the core.
const prec = 1024

// outputDigits is how many significant digits a non-integer result prints
// with (trailing zeros trimmed). A 1024-bit mantissa holds ~308, so the last
// few, where rounding noise from ln/exp or from an inexact binary fraction
// lives, are dropped: 2^0.5*2^0.5 prints 2, not 2.000...0002.
const outputDigits = 300

// maxResultDigits is the output cap (M4): a decimal result longer than this
// is rejected instead of being emitted. The bound is set by the DNS message
// size itself: every DNS packet is length-prefixed to 16 bits, so the whole
// message (header + question + answer) must stay under 65535 bytes regardless
// of record type. We cap the result string at 60000 characters, leaving
// headroom for that overhead; anything larger (e.g. 2^80000000, ~24M digits)
// is reported as an error rather than producing an undeliverable packet.
const maxResultDigits = 60000

// maxMagnitudeBits bounds every value, intermediate or final: a value must
// satisfy 2^-maxMagnitudeBits <= |v| < 2^maxMagnitudeBits (zero aside), about
// 315,000 decimal digits either side of the point. Outside that it is
// errResultTooLarge / errResultTooSmall. It is well past the output cap so
// intermediates like 2^1000000/2^999990 still work, and small enough that
// every operation and every format stays cheap.
const maxMagnitudeBits = 1 << 20

// tinyFormatBits is where formatResult switches to formatTiny: big.Float's
// exact decimal conversion of a number below 2^-tinyFormatBits costs roughly
// the square of its binary exponent (2^-200000 takes over a second).
const tinyFormatBits = 1100

// maxTetSteps caps the power steps all the towers in one expression may take
// together (DECISIONS.md), bounding them at roughly a quarter second of CPU.
// Most towers settle within it (2^0.5: ~900 steps, 1.44: ~5400, 0.05: ~7300);
// bases close to e^(1/e) ~ 1.4447 or e^-e ~ 0.066, such as 1.444, 0.07 or
// 0.08, do not.
const maxTetSteps = 10000

var (
	errTokenLimit     = errors.New("too many tokens (max 64)")
	errParenDepth     = errors.New("parenthesis depth exceeds 32")
	errDivisionZero   = errors.New("division by zero")
	errBadNumber      = errors.New("bad number")
	errBadToken       = errors.New("unexpected token")
	errEmptyExpr      = errors.New("empty expression")
	errInfNaN         = errors.New("result is not a finite number")
	errUnknownWord    = errors.New("unknown word")
	errResultTooLarge = errors.New("result too large")
	errResultTooSmall = errors.New("result too small")
	errTetHeight      = errors.New("tetration height must be a non-negative integer")
	errTetSteps       = errors.New("tetration needs more than 10000 steps")
	errTetParity      = errors.New("tetration height too large to tell odd from even")
	errNotReal        = errors.New("result is not a real number")
)

// Limits from decision 4.
const (
	maxTokens     = 64
	maxParenDepth = 32
)

func newBig() *big.Float { return new(big.Float).SetPrec(prec) }

// evaluate parses and evaluates a math expression over *big.Float.
// It supports + - * / ^ ( ), unary minus, and the word aliases
// plus minus times over pow tet lp rp (case-insensitive).
func evaluate(expr string) (*big.Float, error) {
	if strings.TrimSpace(expr) == "" {
		return nil, errEmptyExpr
	}

	toks, err := tokenize(expr)
	if err != nil {
		return nil, err
	}
	toks, err = resolve(toks)
	if err != nil {
		return nil, err
	}
	if len(toks) > maxTokens {
		return nil, errTokenLimit
	}

	p := &parser{toks: toks}
	v, err := p.parseExpr()
	if err != nil {
		return nil, err
	}
	if p.pos != len(p.toks) {
		return nil, errBadToken
	}
	return v, nil
}

type tokenKind int

const (
	tokNum tokenKind = iota
	tokOp
	tokLParen
	tokRParen
)

type token struct {
	kind tokenKind
	val  *big.Float // for tokNum
	op   rune       // for tokOp
	word string     // for word aliases (resolved by parser)
}

func tokenize(expr string) ([]token, error) {
	s := strings.ToLower(expr)
	var toks []token
	i, n := 0, len(s)

	for i < n {
		c := s[i]
		switch {
		case c == ' ' || c == '\t':
			i++
		case c == '+' || c == '-' || c == '*' || c == '/' || c == '^':
			toks = append(toks, token{kind: tokOp, op: rune(c)})
			i++
		case c == '(':
			toks = append(toks, token{kind: tokLParen})
			i++
		case c == ')':
			toks = append(toks, token{kind: tokRParen})
			i++
		case isDigit(c):
			num, adv, err := readNumber(s, i)
			if err != nil {
				return nil, errBadNumber
			}
			toks = append(toks, token{kind: tokNum, val: num})
			i += adv
		case isWordChar(c):
			w, adv := readWord(s, i)
			toks = append(toks, token{kind: tokOp, word: w})
			i += adv
		case c == '.':
			switch {
			case isSepDot(s, i):
				// Separator between two word/number tokens: drop it.
				i++
			case isDecimalDot(s, i):
				// A digit on both sides but the number before it has
				// already been read, so this is a second decimal point,
				// as in "1.5.2".
				return nil, errBadNumber
			default:
				return nil, errBadToken
			}
		default:
			return nil, errBadToken
		}
	}
	return toks, nil
}

// isSepDot reports whether the '.' at index i joins two tokens (a separator)
// rather than forming a decimal point. It is a separator when at least one
// neighbor is a letter and neither is another dot.
func isSepDot(s string, i int) bool {
	if i == 0 || i+1 >= len(s) {
		return false
	}
	a, b := s[i-1], s[i+1]
	return (isWordChar(a) || isWordChar(b)) && a != '.' && b != '.'
}

// isDecimalDot reports whether the '.' at index i is a decimal point, i.e.
// both neighbors are digits.
func isDecimalDot(s string, i int) bool {
	if i == 0 || i+1 >= len(s) {
		return false
	}
	return isDigit(s[i-1]) && isDigit(s[i+1])
}

// isDigit reports whether c is an ASCII digit.
func isDigit(c byte) bool {
	return c >= '0' && c <= '9'
}

// isWordChar reports whether c can begin a word alias.
func isWordChar(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
}

// readNumber reads a numeric literal starting at the digit at i and returns
// it as a *big.Float. The literal is parsed directly from source (not via float64)
// so decimal values keep full 1024-bit precision.
func readNumber(s string, i int) (*big.Float, int, error) {
	n := len(s)
	j := i
	for j < n && isDigit(s[j]) {
		j++
	}
	// Fractional part: a '.' followed by at least one digit.
	if j+1 < n && s[j] == '.' && isDigit(s[j+1]) {
		j++
		j++
		for j < n && isDigit(s[j]) {
			j++
		}
	}
	f, ok := newBig().SetString(s[i:j])
	if !ok {
		return nil, 0, errBadNumber
	}
	return f, j - i, nil
}

// readWord reads a word alias starting at i and returns it and the bytes
// consumed.
func readWord(s string, i int) (string, int) {
	n := len(s)
	j := i
	for j < n && isWordChar(s[j]) {
		j++
	}
	return s[i:j], j - i
}

// formatResult renders a result per decision 5: integral values print
// without a decimal point ("14", "-4") via (*big.Float).Int(), or via
// formatRound when they are a round number but for rounding noise; everything
// else prints outputDigits significant digits, trailing zeros trimmed
// (big.Float 'g', outputDigits).
//
// It also enforces the M4 output cap: a decimal result longer than
// maxResultDigits characters returns errResultTooLarge instead of the number.
//
// An integer whose digit count is already known to be over the cap is
// rejected without converting it, and a number below 2^-tinyFormatBits is
// formatted by formatTiny.
func formatResult(f *big.Float) (string, error) {
	e2 := f.MantExp(nil)
	var s string
	switch {
	case f.IsInt():
		// |f| >= 2^(e2-1), so it has at least floor((e2-1)·log10 2)+1 digits.
		if digits := int(float64(e2-1)*math.Log10(2)) + 1; digits > maxResultDigits {
			return "", fmt.Errorf("%w (at least %d digits)", errResultTooLarge, digits)
		}
		if s = formatRound(f); s == "" {
			i, _ := f.Int(new(big.Int))
			s = i.String()
		}
	case e2 < -tinyFormatBits:
		s = formatTiny(f)
	default:
		s = f.Text('g', outputDigits)
	}
	if len(s) > maxResultDigits {
		return "", fmt.Errorf("%w (%d digits)", errResultTooLarge, len(s))
	}
	return s, nil
}

// formatRound returns the integer f as outputDigits digits followed by zeros
// if that is within rounding noise of f, and "" if it is not. An integer past
// 2^prec that needs the whole mantissa has been rounded, so 10^600 is stored
// slightly below its true value and in full would print as 999...; the last
// 10 bits are taken as noise. Exact values such as 2^5000 are never changed.
func formatRound(f *big.Float) string {
	e2 := f.MantExp(nil)
	if e2 <= prec || f.MinPrec() <= prec-64 {
		return ""
	}
	s := f.Text('e', outputDigits-1) // e.g. "1.000e+600"
	r, _ := newBig().SetString(s)
	if d := r.Sub(r, f); d.Sign() != 0 && d.MantExp(nil) > e2-prec+10 {
		return ""
	}
	i := strings.LastIndexByte(s, 'e')
	exp, _ := strconv.Atoi(s[i+1:])
	return strings.Replace(s[:i], ".", "", 1) + strings.Repeat("0", exp-(outputDigits-1))
}

// formatTiny formats a small non-zero f in scientific notation without
// big.Float's exact decimal conversion. It scales f by a power of ten into
// roughly [1, 20), formats that (cheap: its exponent is small) and puts the
// decimal exponent back, so the cost no longer depends on how small f is.
// The scaling runs at 64 guard bits so the digits match the exact
// conversion to within the last place or two of the 1024-bit mantissa.
func formatTiny(f *big.Float) string {
	const work = prec + 64
	e2 := f.MantExp(nil)
	// |f| >= 2^(e2-1), so 10^k <= |f| for k = floor((e2-1)·log10 2).
	k := int(math.Floor(float64(e2-1) * math.Log10(2)))
	ten := new(big.Float).SetPrec(work).SetInt64(10)
	scale := new(big.Float).SetPrec(work).SetInt64(1)
	for p := -k; p > 0; p >>= 1 {
		if p&1 == 1 {
			scale.Mul(scale, ten)
		}
		ten.Mul(ten, ten)
	}
	y := new(big.Float).SetPrec(work).Mul(f, scale)
	y.SetPrec(prec)
	s := y.Text('e', outputDigits-1) // e.g. "1.00199880540618737900e+00"
	i := strings.LastIndexByte(s, 'e')
	ye, _ := strconv.Atoi(s[i+1:])
	mant := strings.TrimRight(strings.TrimRight(s[:i], "0"), ".")
	return fmt.Sprintf("%se%+03d", mant, ye+k)
}
