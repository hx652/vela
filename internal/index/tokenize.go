package index

import (
	"unicode"
)

// Tokenize splits text into normalized search tokens using a deterministic,
// dictionary-free strategy safe for arbitrary punctuation and mixed CJK/ASCII:
//   - Contiguous runs of non-CJK letters and digits are lowercased and emitted
//     as whole words; punctuation and whitespace act as clean word separators.
//   - Contiguous runs of CJK characters (Han, Hiragana, Katakana) emit
//     overlapping bigrams when length >= 2, or the single character when length == 1.
//
// Both Build (indexing) and SearchBM25 (querying) use Tokenize identically so
// no query syntax is exposed and 2-character CJK terms match accurately.
func Tokenize(text string) []string {
	if text == "" {
		return nil
	}

	var tokens []string
	var wordBuf []rune
	var cjkBuf []rune

	flushWord := func() {
		if len(wordBuf) == 0 {
			return
		}
		tokens = append(tokens, string(wordBuf))
		wordBuf = wordBuf[:0]
	}

	flushCJK := func() {
		switch len(cjkBuf) {
		case 0:
			return
		case 1:
			tokens = append(tokens, string(cjkBuf[0]))
		default:
			for i := 0; i < len(cjkBuf)-1; i++ {
				tokens = append(tokens, string(cjkBuf[i:i+2]))
			}
		}
		cjkBuf = cjkBuf[:0]
	}

	for _, r := range text {
		switch {
		case isCJK(r):
			flushWord()
			cjkBuf = append(cjkBuf, r)
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			flushCJK()
			wordBuf = append(wordBuf, unicode.ToLower(r))
		default:
			flushWord()
			flushCJK()
		}
	}

	flushWord()
	flushCJK()
	return tokens
}

func isCJK(r rune) bool {
	return unicode.Is(unicode.Han, r) ||
		unicode.Is(unicode.Hiragana, r) ||
		unicode.Is(unicode.Katakana, r)
}
