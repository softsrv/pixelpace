package repocheck

import "testing"

// The CI shell splits words only on spaces and tabs, so a step whose `run:`
// holds any other space-like rune between or around `make` and its target is
// one the shell cannot run as `make <target>`; the guard must refuse it.
func TestCheckStepsRefusesWhitespaceTheShellDoesNotSplitOn(t *testing.T) {
	for _, tc := range []struct{ name, sep string }{
		{"no-break space", "\u00a0"},
		{"next line", "\u0085"},
		{"en space", "\u2002"},
		{"em space", "\u2003"},
		{"thin space", "\u2009"},
		{"zero width space", "\u200b"},
		{"narrow no-break space", "\u202f"},
		{"ideographic space", "\u3000"},
		{"byte order mark", "\ufeff"},
		{"vertical tab", "\v"},
		{"form feed", "\f"},
	} {
		t.Run(tc.name+" between", func(t *testing.T) {
			wantViolation(t, stepsViolations(t, "      - run: make"+tc.sep+"build\n"), "does not split words on")
		})
		t.Run(tc.name+" trailing", func(t *testing.T) {
			wantViolation(t, stepsViolations(t, "      - run: make build"+tc.sep+"\n"), "does not split words on")
		})
		t.Run(tc.name+" in go command", func(t *testing.T) {
			wantViolation(t, stepsViolations(t, "      - run: go"+tc.sep+"test ./...\n"), "does not split words on")
		})
	}
	// Spaces and tabs are what the shell splits on, so they stay accepted.
	wantClean(t, stepsViolations(t, "      - run: make  build\n      - run: make\tbuild\n      - run: go  test\t./...\n"))
}
