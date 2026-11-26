package bm25

import (
	"strings"
	"unicode"
)

// Tokenize splits text into search terms suitable for mixed Chinese/English BM25 indexing
// and querying. Both index construction and query evaluation must use Tokenize so term
// normalization matches identically on both sides.
//
// Tokenization rules:
//   - Contiguous runs of CJK Han runes: a run of length 1 emits the single rune; a run of
//     length >= 2 emits overlapping 2-rune bigrams (e.g. "数据库" -> ["数据", "据库"]).
//   - Contiguous runs of ASCII letters and digits: emitted as lowercase alphanumeric tokens,
//     split on any non-alphanumeric separator such as '-', '_', whitespace, or punctuation
//     (e.g. "sqlite-vec" -> ["sqlite", "vec"]).
//   - All other runes act as token boundaries and are discarded.
//
// Returns nil when text yields no tokens.
func Tokenize(text string) []string {
	if text == "" {
		return nil
	}

	var tokens []string
	var hanRun []rune
	var asciiBuf strings.Builder

	flushHan := func() {
		switch len(hanRun) {
		case 0:
			return
		case 1:
			tokens = append(tokens, string(hanRun[0]))
		default:
			for i := 0; i+1 < len(hanRun); i++ {
				tokens = append(tokens, string(hanRun[i:i+2]))
			}
		}
		hanRun = hanRun[:0]
	}

	flushASCII := func() {
		if asciiBuf.Len() == 0 {
			return
		}
		tokens = append(tokens, asciiBuf.String())
		asciiBuf.Reset()
	}

	for _, r := range text {
		switch {
		case unicode.Is(unicode.Han, r):
			flushASCII()
			hanRun = append(hanRun, r)
		case isASCIIAlnum(r):
			flushHan()
			if r >= 'A' && r <= 'Z' {
				r += 'a' - 'A'
			}
			asciiBuf.WriteRune(r)
		default:
			flushHan()
			flushASCII()
		}
	}
	flushHan()
	flushASCII()

	return tokens
}

func isASCIIAlnum(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
}
