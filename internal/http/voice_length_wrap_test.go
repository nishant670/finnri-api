package http

import (
	"encoding/binary"
	"math"
	"testing"
	"time"
)

// A box may state its size in 64 bits. One large enough to wrap the sum with its
// position passed the bounds check, and the walk then went backwards: it never
// finished, or read outside the file.
func TestMP4BoxSizesThatWrapAroundAreRefused(t *testing.T) {
	wrapping := func(kind string, size uint64) []byte {
		// A 16-byte box first, so the wrapping one starts at offset 16.
		file := binary.BigEndian.AppendUint32(nil, 16)
		file = append(file, "free"...)
		file = append(file, make([]byte, 8)...)
		file = binary.BigEndian.AppendUint32(file, 1)
		file = append(file, kind...)
		return binary.BigEndian.AppendUint64(file, size)
	}
	for _, tc := range []struct {
		name  string
		audio []byte
	}{
		{"walks back to the start", wrapping("free", math.MaxUint64-15)},
		{"reads before the box", wrapping("moov", math.MaxUint64-15)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			done := make(chan any, 1)
			go func() {
				defer func() { done <- recover() }()
				classifyVoiceParseAction(tc.audio)
			}()
			select {
			case panicked := <-done:
				if panicked != nil {
					t.Fatalf("panic: %v", panicked)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("the walk never finished")
			}
		})
	}
}
