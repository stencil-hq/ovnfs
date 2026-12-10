package rules

import "testing"

// A predicate whose first character is '#' cannot survive a round trip:
// Rule.String renders the rule back as "<class> <text>", and a line whose
// predicate starts with '#' reads as a comment when it is parsed again. So
// ParseLine must reject such a predicate instead of accepting a rule its own
// renderer cannot reproduce.
//
// The predicate can only start with '#' through a separator that stripComment
// and the class split do not consume: stripComment drops a '#' that starts the
// line or follows a space or tab, and the class split takes the first space or
// tab, so a line break or other Unicode space leaves the '#' inside the
// predicate.
func TestParseLineRejectsCommentPredicate(t *testing.T) {
	lines := []string{
		"source \n#",
		"cache \f#",
		"local \v#",
		"hidden \r#",
		"source \t\n#",
		"source \n#x",
		"source \n\n#",
	}
	for _, line := range lines {
		r, err := ParseLine(line, "test")
		if err == nil {
			t.Errorf("ParseLine(%q) = %v %q, want an error", line, r.Class, r.Text)
			continue
		}
		if r != (Rule{}) {
			t.Errorf("ParseLine(%q) returned %+v with error %v, want the zero Rule", line, r, err)
		}
	}
}

// Every accepted rule must round-trip: parsing Rule.String must give back the
// same class and predicate.
func TestRuleStringRoundTrip(t *testing.T) {
	lines := []string{
		"source *",
		"source a#b",
		"source a # b",
		"source a\t#b",
		"cache dir & (node_modules | __pycache__)",
		"local size > 1MB",
		"hidden .DS_Store | ._*",
		"source !tracked & (venvdir | dir)",
	}
	accepted := 0
	for _, line := range lines {
		r, err := ParseLine(line, "test")
		if err != nil {
			t.Fatalf("ParseLine(%q): %v", line, err)
		}
		accepted++
		again, err := ParseLine(r.String(), "test")
		if err != nil {
			t.Fatalf("ParseLine(%q).String() = %q, which does not parse: %v", line, r.String(), err)
		}
		if again.Class != r.Class || again.Text != r.Text {
			t.Errorf("ParseLine(%q) = %v %q, but String() %q reparses to %v %q",
				line, r.Class, r.Text, r.String(), again.Class, again.Text)
		}
	}
	if accepted == 0 {
		t.Fatal("no line was accepted")
	}
}
