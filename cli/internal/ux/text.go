package ux

import (
	"strconv"
	"strings"
	"unicode"
)

// Text returns customer-written text for one line of terminal output. Control
// and formatting characters are shown as escapes: they could move the cursor,
// recolor or rewrite earlier output, or start a new line.
func Text(value string) string {
	var out strings.Builder
	for _, r := range value {
		if unicode.IsPrint(r) {
			out.WriteRune(r)
			continue
		}
		escaped := strconv.QuoteRune(r)
		out.WriteString(escaped[1 : len(escaped)-1])
	}
	return out.String()
}
