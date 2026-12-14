package model

import (
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

// FoldSearch makes search consistent between SQL-backed results and a small
// list of user-authorized chats filtered in memory.
func FoldSearch(value string) string {
	return strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Mn, r) {
			return -1
		}
		return unicode.ToLower(r)
	}, norm.NFD.String(value))
}
