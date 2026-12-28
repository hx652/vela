package retrieval

import (
	"unicode"
	"unicode/utf8"
)

// isCJKRune reports whether r belongs to a script without whitespace word
// boundaries that should be tokenized into unigrams and overlapping bigrams.
func isCJKRune(r rune) bool {
	// Fast path for the common CJK Unified Ideographs block.
	if r >= 0x4E00 && r <= 0x9FFF {
		return true
	}
	if r < 0x1100 {
		return false
	}
	return unicode.Is(unicode.Han, r) ||
		unicode.Is(unicode.Hiragana, r) ||
		unicode.Is(unicode.Katakana, r) ||
		unicode.Is(unicode.Hangul, r)
}

func isASCIIAlphaNum(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

func toLowerASCII(b byte) byte {
	if b >= 'A' && b <= 'Z' {
		return b | 0x20
	}
	return b
}

// tokenize emits dictionary-free tokens for both indexing and querying using
// the exact same rules: overlapping CJK bigrams + single CJK chars +
// lowercased ASCII/alphanumeric tokens, with zero query syntax interpretation.
//
// The []byte slice passed to emit is only valid for the duration of the call;
// callers must copy it if retaining it.
func tokenize(text string, scratch []byte, emit func(tok []byte)) []byte {
	var (
		hasPrevCJK bool
		prevCJK    rune
		tokBuf     = scratch[:0]
		cjkBuf     [utf8.UTFMax * 2]byte
	)

	flushWord := func() {
		if len(tokBuf) > 0 {
			emit(tokBuf)
			tokBuf = tokBuf[:0]
		}
	}

	i := 0
	n := len(text)
	for i < n {
		b := text[i]
		if b < utf8.RuneSelf {
			hasPrevCJK = false
			if isASCIIAlphaNum(b) {
				tokBuf = append(tokBuf, toLowerASCII(b))
			} else {
				flushWord()
			}
			i++
			continue
		}

		r, size := utf8.DecodeRuneInString(text[i:])
		if isCJKRune(r) {
			flushWord()
			n1 := utf8.EncodeRune(cjkBuf[:], r)
			emit(cjkBuf[:n1])
			if hasPrevCJK {
				np := utf8.EncodeRune(cjkBuf[:], prevCJK)
				n2 := utf8.EncodeRune(cjkBuf[np:], r)
				emit(cjkBuf[:np+n2])
			}
			prevCJK = r
			hasPrevCJK = true
		} else if unicode.IsLetter(r) || unicode.IsDigit(r) {
			hasPrevCJK = false
			tokBuf = utf8.AppendRune(tokBuf, unicode.ToLower(r))
		} else {
			hasPrevCJK = false
			flushWord()
		}
		i += size
	}
	flushWord()
	return tokBuf
}
