package middleware

import (
	"bytes"
	"testing"
)

// wsClientFrame is a masked client frame with the first header byte and a payload.
func wsClientFrame(first byte, size int) []byte {
	head := []byte{first}
	switch {
	case size < 126:
		head = append(head, 0x80|byte(size))
	case size < 1<<16:
		head = append(head, 0x80|126, byte(size>>8), byte(size))
	default:
		head = append(head, 0x80|127, 0, 0, 0, 0, byte(size>>24), byte(size>>16), byte(size>>8), byte(size))
	}
	head = append(head, 1, 2, 3, 4)
	// 0x81 bytes look like frame headers to a guard that loses its place.
	return append(head, bytes.Repeat([]byte{0x81}, size)...)
}

func TestMessageSizeGuard(t *testing.T) {
	const (
		text, textStart, more, last, ping = 0x81, 0x01, 0x00, 0x80, 0x89
		limit                             = 70000
	)
	for name, tc := range map[string]struct {
		frames  [][]byte
		refused bool
	}{
		"many messages under the limit":           {[][]byte{wsClientFrame(text, 60000), wsClientFrame(text, 125), wsClientFrame(text, 60000), wsClientFrame(text, 0), wsClientFrame(text, limit)}, false},
		"one message over it":                     {[][]byte{wsClientFrame(text, 10), wsClientFrame(text, limit+1)}, true},
		"frames that add up to the limit":         {[][]byte{wsClientFrame(textStart, 40000), wsClientFrame(ping, 100), wsClientFrame(last, 30000), wsClientFrame(text, limit)}, false},
		"frames that add up to more":              {[][]byte{wsClientFrame(textStart, 40000), wsClientFrame(more, 30000), wsClientFrame(ping, 0), wsClientFrame(last, 1)}, true},
		"a length that would overflow the sum":    {[][]byte{wsClientFrame(textStart, 10), {last, 0x80 | 127, 255, 255, 255, 255, 255, 255, 255, 255, 1, 2, 3, 4}}, true},
		"an unmasked frame, which gorilla closes": {[][]byte{{text, 3, 'a', 'b', 'c'}, wsClientFrame(text, 5)}, false},
	} {
		for _, read := range []int{1, 7, 4096, 1 << 20} {
			guard := messageSizeGuard{limit: limit}
			var err error
			for stream := bytes.Join(tc.frames, nil); len(stream) > 0 && err == nil; {
				n := min(read, len(stream))
				err = guard.follow(stream[:n])
				stream = stream[n:]
			}
			if (err != nil) != tc.refused {
				t.Errorf("%s, read in pieces of %d: %v, want refused %v", name, read, err, tc.refused)
			}
		}
	}
}
