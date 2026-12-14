package model

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// FoldSearch makes search consistent between SQL-backed results and a small
// list of user-authorized chats filtered in memory.
func FoldSearch(value string) string {
	hasUpper := false
	for i := range len(value) {
		b := value[i]
		if b >= utf8.RuneSelf {
			return strings.Map(func(r rune) rune {
				if unicode.Is(unicode.Mn, r) {
					return -1
				}
				return unicode.ToLower(r)
			}, norm.NFD.String(value))
		}
		if b >= 'A' && b <= 'Z' {
			hasUpper = true
		}
	}
	if !hasUpper {
		return value
	}
	buf := make([]byte, len(value))
	for i := range len(value) {
		b := value[i]
		if b >= 'A' && b <= 'Z' {
			b += 'a' - 'A'
		}
		buf[i] = b
	}
	return string(buf)
}
