package handlers

import "testing"

func TestRedactName(t *testing.T) {
	cases := []struct {
		name  string
		input string
		want  string
	}{
		{name: "empty stays empty", input: "", want: ""},
		{name: "whitespace only stays empty", input: "   ", want: ""},
		{name: "ascii name", input: "Marco", want: "M***"},
		{name: "trimmed before masking", input: "  Marco  ", want: "M***"},
		{name: "multibyte first rune preserved", input: "Élan", want: "É***"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := redactName(tc.input); got != tc.want {
				t.Fatalf("redactName(%q) = %q, want %q", tc.input, got, tc.want)
			}
		})
	}
}
