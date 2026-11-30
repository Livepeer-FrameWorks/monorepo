package email

import "testing"

func TestRedactAddress(t *testing.T) {
	cases := []struct {
		name  string
		email string
		want  string
	}{
		{name: "empty stays empty", email: "", want: ""},
		{name: "whitespace only stays empty", email: "   ", want: ""},
		{name: "standard email masks local, keeps domain", email: "user@example.com", want: "u***@example.com"},
		{name: "leading/trailing space trimmed", email: "  user@example.com  ", want: "u***@example.com"},
		{name: "empty local part", email: "@example.com", want: "***@example.com"},
		{name: "no at sign is fully redacted", email: "notanemail", want: "[redacted]"},
		{name: "multiple at signs is fully redacted", email: "a@b@c.com", want: "[redacted]"},
		{name: "multibyte local first rune preserved", email: "über@example.com", want: "ü***@example.com"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := RedactAddress(tc.email); got != tc.want {
				t.Fatalf("RedactAddress(%q) = %q, want %q", tc.email, got, tc.want)
			}
		})
	}
}
