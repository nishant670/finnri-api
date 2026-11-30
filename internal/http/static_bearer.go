package http

import (
	"crypto/sha256"
	"crypto/subtle"
)

// staticBearerMatches reports whether header is exactly "Bearer <token>".
//
// Both sides are hashed first so the comparison takes the same time however
// much of the header is right, and whatever its length.
func staticBearerMatches(header, token string) bool {
	got := sha256.Sum256([]byte(header))
	want := sha256.Sum256([]byte("Bearer " + token))
	return subtle.ConstantTimeCompare(got[:], want[:]) == 1
}
