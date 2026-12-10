package overview

import "strings"

// sgr is one SGR parameter. Only terminal attributes and the ANSI-16 palette
// are used, so the user's own terminal theme decides the actual colours.
type sgr string

const (
	sgrBold      sgr = "1"
	sgrFaint     sgr = "2"
	sgrItalic    sgr = "3"
	sgrUnderline sgr = "4"
	sgrReverse   sgr = "7"
	sgrStrike    sgr = "9"
	sgrRed       sgr = "31"
	sgrGreen     sgr = "32"
	sgrYellow    sgr = "33"
	sgrCyan      sgr = "36"
)

// paint wraps already-sanitized text in one SGR sequence and a full reset.
// Callers must pass text through safe or evidenceText first.
func paint(s string, codes ...sgr) string {
	if s == "" || len(codes) == 0 {
		return s
	}
	parts := make([]string, len(codes))
	for i, code := range codes {
		parts[i] = string(code)
	}
	return "\x1b[" + strings.Join(parts, ";") + "m" + s + "\x1b[m"
}
