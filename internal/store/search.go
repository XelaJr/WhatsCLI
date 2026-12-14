package store

import (
	"unicode"
	"unicode/utf8"
)

// latinFold mirrors SQLite FTS4 unicode61 "remove_diacritics=2" for all 256
// ASCII and Latin-1 code points. 0 means delimiter; non-zero is the folded rune.
var latinFold = [256]rune{
	'0': '0', '1': '1', '2': '2', '3': '3', '4': '4',
	'5': '5', '6': '6', '7': '7', '8': '8', '9': '9',
	'A': 'a', 'B': 'b', 'C': 'c', 'D': 'd', 'E': 'e', 'F': 'f', 'G': 'g',
	'H': 'h', 'I': 'i', 'J': 'j', 'K': 'k', 'L': 'l', 'M': 'm', 'N': 'n',
	'O': 'o', 'P': 'p', 'Q': 'q', 'R': 'r', 'S': 's', 'T': 't', 'U': 'u',
	'V': 'v', 'W': 'w', 'X': 'x', 'Y': 'y', 'Z': 'z',
	'a': 'a', 'b': 'b', 'c': 'c', 'd': 'd', 'e': 'e', 'f': 'f', 'g': 'g',
	'h': 'h', 'i': 'i', 'j': 'j', 'k': 'k', 'l': 'l', 'm': 'm', 'n': 'n',
	'o': 'o', 'p': 'p', 'q': 'q', 'r': 'r', 's': 's', 't': 't', 'u': 'u',
	'v': 'v', 'w': 'w', 'x': 'x', 'y': 'y', 'z': 'z',
	0xAA: 0xAA, 0xB2: 0xB2, 0xB3: 0xB3, 0xB5: 0x03BC,
	0xB9: 0xB9, 0xBA: 0xBA, 0xBC: 0xBC, 0xBD: 0xBD, 0xBE: 0xBE,
	0xC0: 'a', 0xC1: 'a', 0xC2: 'a', 0xC3: 'a', 0xC4: 'a', 0xC5: 'a',
	0xC6: 0xE6, 0xC7: 'c',
	0xC8: 'e', 0xC9: 'e', 0xCA: 'e', 0xCB: 'e',
	0xCC: 'i', 0xCD: 'i', 0xCE: 'i', 0xCF: 'i',
	0xD0: 0xF0, 0xD1: 'n',
	0xD2: 'o', 0xD3: 'o', 0xD4: 'o', 0xD5: 'o', 0xD6: 'o',
	0xD8: 0xF8,
	0xD9: 'u', 0xDA: 'u', 0xDB: 'u', 0xDC: 'u',
	0xDD: 'y', 0xDE: 0xFE, 0xDF: 0xDF,
	0xE0: 'a', 0xE1: 'a', 0xE2: 'a', 0xE3: 'a', 0xE4: 'a', 0xE5: 'a',
	0xE6: 0xE6, 0xE7: 'c',
	0xE8: 'e', 0xE9: 'e', 0xEA: 'e', 0xEB: 'e',
	0xEC: 'i', 0xED: 'i', 0xEE: 'i', 0xEF: 'i',
	0xF0: 0xF0, 0xF1: 'n',
	0xF2: 'o', 0xF3: 'o', 0xF4: 'o', 0xF5: 'o', 0xF6: 'o',
	0xF8: 0xF8,
	0xF9: 'u', 0xFA: 'u', 0xFB: 'u', 0xFC: 'u',
	0xFD: 'y', 0xFE: 0xFE, 0xFF: 'y',
}

func allASCIIAlnum(words []string) bool {
	if len(words) == 0 || len(words) > MaxQueryWords {
		return false
	}
	for _, w := range words {
		if w == "" {
			return false
		}
		for i := range len(w) {
			b := w[i]
			if !((b >= 'a' && b <= 'z') || (b >= '0' && b <= '9')) {
				return false
			}
		}
	}
	return true
}

func isSafeDelimiter(r rune) bool {
	// Common emoji modifiers (VS16, ZWJ) and symbols/punctuation outside L/N/Mn/Co
	// are never token characters or combining diacritics in SQLite unicode61.
	if r == 0xFE0F || r == 0x200D {
		return true
	}
	return !unicode.IsLetter(r) && !unicode.IsNumber(r) && !unicode.Is(unicode.Mn, r) && !unicode.Is(unicode.Co, r)
}

// matchesASCIIWords checks whether body matches every ASCII prefix word under
// SQLite FTS4 unicode61 "remove_diacritics=2" semantics. It returns ok=false
// whenever body contains non-Latin-1 word/diacritic characters so callers can
// fall back to SQLite FTS4 for 100% exact tokenizer parity.
func matchesASCIIWords(body string, words []string) (matched, ok bool) {
	if body == "" {
		return false, true
	}
	n := len(body)
	if len(words) == 1 {
		return matchesSingleASCIIWord(body, words[0])
	}
	wantMask := uint16(1<<len(words)) - 1
	var foundMask uint16
	i := 0
	for i < n {
		// Skip delimiters.
		var f rune
		for i < n {
			b := body[i]
			if b < utf8.RuneSelf {
				f = latinFold[b]
				if f != 0 {
					break
				}
				i++
				continue
			}
			r, sz := utf8.DecodeRuneInString(body[i:])
			if r < 0x100 {
				f = latinFold[r]
				if f != 0 {
					break
				}
				i += sz
				continue
			}
			if !isSafeDelimiter(r) {
				return false, false
			}
			i += sz
		}
		if i >= n {
			break
		}
		// Match token start against all not-yet-found words.
		// Track per-word prefix match position using a tiny stack array.
		var active [MaxQueryWords]int
		activeCount := 0
		for wi, w := range words {
			if foundMask&(1<<wi) != 0 {
				continue
			}
			if rune(w[0]) == f {
				if len(w) == 1 {
					foundMask |= 1 << wi
					if foundMask == wantMask {
						return true, true
					}
				} else {
					active[wi] = 1
					activeCount++
				}
			}
		}
		// Advance past the first rune of the token.
		if body[i] < utf8.RuneSelf {
			i++
		} else {
			_, sz := utf8.DecodeRuneInString(body[i:])
			i += sz
		}
		// Consume the rest of the token.
		for i < n {
			var cf rune
			var sz int
			b := body[i]
			if b < utf8.RuneSelf {
				cf = latinFold[b]
				sz = 1
			} else {
				r, size := utf8.DecodeRuneInString(body[i:])
				sz = size
				if r < 0x100 {
					cf = latinFold[r]
				} else if isSafeDelimiter(r) {
					cf = 0
				} else {
					return false, false
				}
			}
			if cf == 0 {
				i += sz
				break
			}
			i += sz
			if activeCount > 0 {
				for wi, w := range words {
					pos := active[wi]
					if pos == 0 {
						continue
					}
					if rune(w[pos]) == cf {
						pos++
						if pos == len(w) {
							foundMask |= 1 << wi
							active[wi] = 0
							activeCount--
							if foundMask == wantMask {
								return true, true
							}
						} else {
							active[wi] = pos
						}
					} else {
						active[wi] = 0
						activeCount--
					}
				}
			}
		}
	}
	return foundMask == wantMask, true
}

func matchesSingleASCIIWord(body, word string) (matched, ok bool) {
	n := len(body)
	wlen := len(word)
	w0 := rune(word[0])
	i := 0
	for i < n {
		// Skip delimiters.
		var f rune
		for i < n {
			b := body[i]
			if b < utf8.RuneSelf {
				f = latinFold[b]
				if f != 0 {
					break
				}
				i++
				continue
			}
			r, sz := utf8.DecodeRuneInString(body[i:])
			if r < 0x100 {
				f = latinFold[r]
				if f != 0 {
					break
				}
				i += sz
				continue
			}
			if !isSafeDelimiter(r) {
				return false, false
			}
			i += sz
		}
		if i >= n {
			break
		}
		pos := 0
		if f == w0 {
			if wlen == 1 {
				// Still ensure token doesn't hit an uncertain rune? Actually a
				// matched 1-char prefix at a real token start is ALWAYS a prefix
				// match in unicode61 even if trailing runes follow, because
				// diacritics only drop/keep letters after position 0!
				return true, true
			}
			pos = 1
		}
		if body[i] < utf8.RuneSelf {
			i++
		} else {
			_, sz := utf8.DecodeRuneInString(body[i:])
			i += sz
		}
		for i < n {
			var cf rune
			var sz int
			b := body[i]
			if b < utf8.RuneSelf {
				cf = latinFold[b]
				sz = 1
			} else {
				r, size := utf8.DecodeRuneInString(body[i:])
				sz = size
				if r < 0x100 {
					cf = latinFold[r]
				} else if isSafeDelimiter(r) {
					cf = 0
				} else {
					return false, false
				}
			}
			if cf == 0 {
				i += sz
				break
			}
			i += sz
			if pos > 0 {
				if rune(word[pos]) == cf {
					pos++
					if pos == wlen {
						return true, true
					}
				} else {
					pos = 0
				}
			}
		}
	}
	return false, true
}
