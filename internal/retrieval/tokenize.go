package retrieval

import (
	"strings"
	"unicode"
)

func tokenize(text string) []string {
	if text == "" {
		return []string{}
	}

	var tokens []string
	var asciiBuf strings.Builder
	var cjkRun []rune

	flushASCII := func() {
		if asciiBuf.Len() > 0 {
			tokens = append(tokens, asciiBuf.String())
			asciiBuf.Reset()
		}
	}

	flushCJK := func() {
		if len(cjkRun) == 0 {
			return
		}
		for _, r := range cjkRun {
			tokens = append(tokens, string(r))
		}
		for i := 0; i+1 < len(cjkRun); i++ {
			tokens = append(tokens, string([]rune{cjkRun[i], cjkRun[i+1]}))
		}
		cjkRun = cjkRun[:0]
	}

	for _, r := range text {
		switch {
		case isASCIIAlphaNum(r):
			flushCJK()
			if r >= 'A' && r <= 'Z' {
				r += 'a' - 'A'
			}
			asciiBuf.WriteRune(r)
		case isCJK(r):
			flushASCII()
			cjkRun = append(cjkRun, r)
		default:
			flushASCII()
			flushCJK()
		}
	}

	flushASCII()
	flushCJK()

	if tokens == nil {
		return []string{}
	}
	return tokens
}

func isASCIIAlphaNum(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
}

func isCJK(r rune) bool {
	return unicode.Is(unicode.Han, r) ||
		unicode.Is(unicode.Hiragana, r) ||
		unicode.Is(unicode.Katakana, r) ||
		unicode.Is(unicode.Hangul, r)
}
