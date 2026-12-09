package main

import (
	"strconv"
	"strings"
	"unicode"
)

// Text that a program in a sandbox chose, on the terminal of the person.
//
// Two things carry such text into a message of boxfork: the name of a file,
// which a listing of the sandbox gives, and the message of an error of the
// helper, which the daemon passes on as it got it (FSError in
// internal/sandbox/files.go). Raw on a terminal, the bytes of such text
// clear the screen, move the cursor, turn a line around, or end the line and
// write one more that reads as a line of boxfork.
//
// Three functions, in two layers:
//
//   - shown and fromSandbox are for a place that knows the text came from a
//     sandbox: a name of a file, an error of the helper. They quote the text
//     whole, so a line break of the sandbox cannot end the line of boxfork
//     either. boxfork run and boxfork cp use them everywhere.
//   - plainText is the layer below, on every message that the CLI writes
//     for an error: fatal in main.go. It keeps the message as it was
//     written and shows only what writes no character of its own, so a
//     command whose error nobody looked at cannot move the cursor of the
//     person.

// shown makes text that a program in the sandbox chose safe to print. The
// bytes of a terminal sequence in a name would otherwise clear the screen of
// the person or write a line that reads as a line of boxfork.
func shown(s string) string { return strconv.Quote(s) }

// fromSandbox makes an error of the daemon or of the helper safe to print:
// its text holds a path, and that path came from the sandbox.
func fromSandbox(err error) string { return shown(err.Error()) }

// plainText makes one message of boxfork safe to write to a terminal. Each
// code point that writes no character of its own becomes the escape that
// strconv.Quote gives it, and every other code point stays as it is: the
// words of boxfork read as they were written.
//
// A line break and a tab stay, because a message of boxfork holds them. A
// place that knows its text came from a sandbox must use shown, which quotes
// the text whole and so covers a line break as well.
func plainText(s string) string {
	if strings.IndexFunc(s, hidden) < 0 {
		return s
	}
	var b strings.Builder
	b.Grow(len(s) + 16)
	for _, r := range s {
		if !hidden(r) {
			b.WriteRune(r)
			continue
		}
		// The escape of strconv, without the quotation marks around it.
		q := strconv.QuoteRune(r)
		b.WriteString(q[1 : len(q)-1])
	}
	return b.String()
}

// hidden reports whether a code point writes no character of its own: a
// control character, a direction mark of Unicode, a byte of no character.
// unicode.IsPrint is the rule that strconv.Quote uses as well.
func hidden(r rune) bool { return !unicode.IsPrint(r) && r != '\n' && r != '\t' }
