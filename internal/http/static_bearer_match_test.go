package http

import "testing"

func TestStaticBearerMatches(t *testing.T) {
	const token = "s3cret-static-token"
	cases := []struct {
		name   string
		header string
		want   bool
	}{
		{"exact", "Bearer " + token, true},
		{"empty", "", false},
		{"scheme only", "Bearer ", false},
		{"no scheme", token, false},
		{"lowercase scheme", "bearer " + token, false},
		{"wrong token", "Bearer s3cret-static-tokem", false},
		{"prefix of token", "Bearer s3cret", false},
		{"token with suffix", "Bearer " + token + "x", false},
		{"trailing space", "Bearer " + token + " ", false},
		{"two spaces", "Bearer  " + token, false},
	}
	for _, tc := range cases {
		if got := staticBearerMatches(tc.header, token); got != tc.want {
			t.Errorf("%s: got %t, want %t", tc.name, got, tc.want)
		}
	}
}
