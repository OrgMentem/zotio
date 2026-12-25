// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// latexAccents maps an accent command to its combining mark. A letter command
// (\c, \v, ...) counts only when no further letter follows it.
var latexAccents = map[string]string{
	`"`: "\u0308", `'`: "\u0301", "`": "\u0300", "^": "\u0302", "~": "\u0303",
	"=": "\u0304", ".": "\u0307", "c": "\u0327", "v": "\u030c", "H": "\u030b",
	"k": "\u0328", "r": "\u030a", "u": "\u0306", "d": "\u0323", "b": "\u0331",
}

var latexSymbols = map[string]string{
	"ss": "ß", "o": "ø", "O": "Ø", "l": "ł", "L": "Ł", "ae": "æ", "AE": "Æ",
	"oe": "œ", "OE": "Œ", "aa": "å", "AA": "Å", "i": "ı", "j": "ȷ",
	"textendash": "–", "textemdash": "—", "ldots": "…", "dots": "…",
	"textbackslash": `\`, "textasciitilde": "~", "textasciicircum": "^",
	"textunderscore": "_", "TeX": "TeX", "LaTeX": "LaTeX",
	"textquoteright": "’", "textquoteleft": "‘", "textquotedblright": "”",
	"textquotedblleft": "“", "textquotesingle": "'", "textless": "<",
	"textgreater": ">", "textbar": "|", "textregistered": "®",
	"texttrademark": "™", "textcopyright": "©", "textdegree": "°",
	"textperiodcentered": "·", "textbullet": "•", "guillemotleft": "«",
	"guillemotright": "»", "S": "§", "copyright": "©", "th": "þ", "TH": "Þ",
	"dh": "ð", "DH": "Ð", "dj": "đ", "DJ": "Đ",
}

// latexStyleCommands only change how text looks, so their content is kept and
// the command is dropped.
var latexStyleCommands = map[string]bool{
	"emph": true, "textit": true, "textbf": true, "textsc": true, "textrm": true,
	"textsf": true, "texttt": true, "textup": true, "textnormal": true,
	"mbox": true, "url": true, "em": true, "it": true, "bf": true, "sc": true,
}

// Limits on what one command may span: without them, unclosed or deeply nested
// commands make the decoder read the rest of the value again and again.
const (
	latexMaxNesting  = 32
	latexMaxArgument = 500 // bytes
)

// decodeLaTeX turns a BibTeX text value into plain NFC text: accents and
// escapes are decoded, grouping braces are dropped, math stays as written and
// so does any command it does not know.
func decodeLaTeX(value string) string {
	var out strings.Builder
	writeLaTeX(&out, value, 0)
	return norm.NFC.String(strings.Join(strings.Fields(out.String()), " "))
}

func writeLaTeX(out *strings.Builder, s string, depth int) {
	if depth > latexMaxNesting {
		out.WriteString(s)
		return
	}
	for i := 0; i < len(s); {
		switch c := s[i]; c {
		case '{', '}':
			// "{\unknown}" keeps its braces: they end the command's name.
			if end := unknownLaTeXGroupEnd(s, i); end > 0 {
				out.WriteString(s[i:end])
				i = end
				continue
			}
			i++
		case '~':
			out.WriteByte(' ')
			i++
		case '-':
			switch {
			case strings.HasPrefix(s[i:], "---"):
				out.WriteString("—")
				i += 3
			case strings.HasPrefix(s[i:], "--"):
				out.WriteString("–")
				i += 2
			default:
				out.WriteByte('-')
				i++
			}
		case '$':
			end := latexMathEnd(s, i)
			out.WriteString(s[i:end])
			i = end
		case '\\':
			i = writeLaTeXCommand(out, s, i, depth)
		default:
			out.WriteByte(c)
			i++
		}
	}
}

// unknownLaTeXGroupEnd returns the index after a group at s[start] that holds
// nothing but one command the decoder does not know, or 0.
func unknownLaTeXGroupEnd(s string, start int) int {
	if !strings.HasPrefix(s[start:], `{\`) {
		return 0
	}
	end := start + 2
	for end < len(s) && isASCIILetter(s[end]) {
		end++
	}
	name := s[start+2 : end]
	if name == "" || end == len(s) || s[end] != '}' || latexSymbols[name] != "" || latexAccents[name] != "" || latexStyleCommands[name] {
		return 0
	}
	return end + 1
}

// latexMathEnd returns the index after the math that starts at s[start], or
// after the lone dollar sign when nothing closes it.
func latexMathEnd(s string, start int) int {
	delim := "$"
	if strings.HasPrefix(s[start:], "$$") {
		delim = "$$"
	}
	for i := start + len(delim); i < len(s); i++ {
		if s[i] == '\\' {
			i++
			continue
		}
		if strings.HasPrefix(s[i:], delim) {
			return i + len(delim)
		}
	}
	return start + 1
}

// writeLaTeXCommand decodes the command at s[start] (a backslash) and returns
// the index after what it consumed.
func writeLaTeXCommand(out *strings.Builder, s string, start, depth int) int {
	i := start + 1
	if i == len(s) {
		out.WriteByte('\\')
		return i
	}
	for i < len(s) && isASCIILetter(s[i]) {
		i++
	}
	word := i > start+1
	if !word {
		_, size := utf8.DecodeRuneInString(s[i:])
		i += size
	}
	name := s[start+1 : i]

	if mark, ok := latexAccents[name]; ok && depth <= latexMaxNesting {
		return writeLaTeXAccent(out, s, i, name, mark, depth)
	}
	if !word {
		switch name {
		case "&", "%", "_", "#", "$", "{", "}":
			out.WriteString(name)
		case " ", ",":
			out.WriteByte(' ')
		case "-", "/":
		case "(":
			// Inline math stays as written.
			if end := strings.Index(s[i:min(len(s), i+latexMaxArgument)], `\)`); end >= 0 {
				out.WriteString(s[start : i+end+2])
				return i + end + 2
			}
			out.WriteString(s[start:i])
		default:
			out.WriteString(s[start:i])
		}
		return i
	}
	if symbol, ok := latexSymbols[name]; ok {
		out.WriteString(symbol)
		return skipLaTeXCommandEnd(s, i)
	}
	if latexStyleCommands[name] {
		return skipSpace(s, i)
	}
	// Unknown: keep the command and its arguments as written.
	for i < len(s) && (s[i] == '{' || s[i] == '[') {
		end := latexGroupEnd(s, i)
		if end < 0 {
			break
		}
		i = end
	}
	out.WriteString(s[start:i])
	return i
}

func writeLaTeXAccent(out *strings.Builder, s string, i int, name, mark string, depth int) int {
	i = skipSpace(s, i)
	var arg string
	switch {
	case i >= len(s) || s[i] == '}':
	case s[i] == '{':
		end := latexGroupEnd(s, i)
		if end < 0 {
			return i
		}
		var inner strings.Builder
		writeLaTeX(&inner, s[i+1:end-1], depth+1)
		arg, i = inner.String(), end
	case s[i] == '\\':
		var inner strings.Builder
		i = writeLaTeXCommand(&inner, s, i, depth+1)
		arg = inner.String()
	default:
		_, size := utf8.DecodeRuneInString(s[i:])
		arg, i = s[i:i+size], i+size
	}
	base, size := utf8.DecodeRuneInString(arg)
	if size == 0 {
		// \~{} and \^{} print the character itself.
		out.WriteString(name)
		return i
	}
	switch base {
	case 'ı':
		base = 'i'
	case 'ȷ':
		base = 'j'
	}
	if !unicode.IsLetter(base) {
		out.WriteString(arg)
		return i
	}
	out.WriteRune(base)
	out.WriteString(mark)
	out.WriteString(arg[size:])
	return i
}

// latexGroupEnd returns the index after the group that opens at s[open], or -1.
func latexGroupEnd(s string, open int) int {
	closer := byte('}')
	if s[open] == '[' {
		closer = ']'
	}
	s = s[:min(len(s), open+latexMaxArgument)]
	depth := 0
	for i := open; i < len(s); i++ {
		switch s[i] {
		case '\\':
			i++
		case s[open]:
			depth++
		case closer:
			depth--
			if depth == 0 {
				return i + 1
			}
		}
	}
	return -1
}

// skipLaTeXCommandEnd consumes what TeX consumes after a command word: an
// empty group or the spaces that follow.
func skipLaTeXCommandEnd(s string, i int) int {
	if strings.HasPrefix(s[i:], "{}") {
		return i + 2
	}
	return skipSpace(s, i)
}

func skipSpace(s string, i int) int {
	for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\r' || s[i] == '\n') {
		i++
	}
	return i
}

func isASCIILetter(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

// latexVerbatimEscapes are the only escapes decoded in doi, url and eprint:
// everything else, including %20, is part of the identifier.
var latexVerbatimEscapes = strings.NewReplacer(
	`{\_}`, "_", `{\%}`, "%", `{\&}`, "&", `{\#}`, "#", `\_`, "_", `\%`, "%", `\&`, "&", `\#`, "#", `\~{}`, "~",
)

func decodeLaTeXVerbatim(value string) string {
	value = strings.TrimSpace(value)
	for range 4 { // "{{…}}" is common, more is not
		if !strings.HasPrefix(value, "{") {
			break
		}
		if end, err := findMatchingBrace(value, 0); err != nil || end != len(value)-1 {
			break
		}
		value = strings.TrimSpace(value[1 : len(value)-1])
	}
	if inner, ok := strings.CutPrefix(value, `\url{`); ok {
		value = strings.TrimSuffix(inner, "}")
	}
	// A wrapped URL or DOI carries line breaks that are not part of it.
	return strings.Join(strings.Fields(latexVerbatimEscapes.Replace(value)), "")
}
