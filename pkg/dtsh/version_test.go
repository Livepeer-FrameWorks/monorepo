package dtsh

import (
	"encoding/binary"
	"testing"
)

// packedIndex builds an index as Mist writes it: one track and, unless nil, inputLocalVars as a JSON string.
func packedIndex(vars *string) []byte {
	key := func(b []byte, name string) []byte {
		return append(binary.BigEndian.AppendUint16(b, uint16(len(name))), name...)
	}
	end := []byte{0, 0, 0xee}
	payload := key([]byte{0xe0}, "version")
	payload = append(payload, 0x01, 0, 0, 0, 0, 0, 0, 0, 4) // the DTSH format version, not the index version
	if vars != nil {
		payload = append(key(payload, "inputLocalVars"), 0x02)
		payload = append(binary.BigEndian.AppendUint32(payload, uint32(len(*vars))), *vars...)
	}
	payload = append(key(payload, "tracks"), 0xe0)
	payload = append(key(payload, "video"), 0xe0)
	payload = append(append(append(payload, end...), end...), end...)
	return append(binary.BigEndian.AppendUint32([]byte("DTSC"), uint32(len(payload))), payload...)
}

func TestVersion(t *testing.T) {
	for _, tc := range []struct {
		name, field string
		vars        *string
		want        int64
		fails       bool
	}{
		{name: "current mkv", field: "version", vars: new(`{"complete":1,"decode_clocks":{"1":{"depth":2}},"version":9}`), want: 9},
		{name: "older mkv", field: "version", vars: new(`{"version":2}`), want: 2},
		{name: "mp4 before versions", field: "mp4_input_version", vars: new(`{"moov":40}`)},
		{name: "another format's field", field: "mp4_input_version", vars: new(`{"version":9}`)},
		{name: "no variables", field: "version"},
		{name: "empty variables", field: "version", vars: new("")},
		{name: "broken variables", field: "version", vars: new("{"), fails: true},
		{name: "version is not a number", field: "version", vars: new(`{"version":"nine"}`), fails: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Version(packedIndex(tc.vars), tc.field)
			if got != tc.want || (err != nil) != tc.fails {
				t.Fatalf("version = %d, %v; want %d (fails: %t)", got, err, tc.want, tc.fails)
			}
		})
	}
	whole := packedIndex(new(`{"version":9}`))
	if _, err := Version(whole[:len(whole)-4], "version"); err == nil {
		t.Fatal("a truncated index has a version")
	}
}
