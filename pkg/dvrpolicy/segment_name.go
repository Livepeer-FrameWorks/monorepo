package dvrpolicy

import "strings"

// maxSegmentNameBytes keeps a segment name, plus the suffix a partial download
// adds to it, within one file name.
const maxSegmentNameBytes = 200

// ValidSegmentName reports whether name is a plain file name a recording may
// give a segment: letters, digits, '.', '_' and '-', not starting with a dot.
// The recording node chooses the name, and other nodes use it as a file name,
// an object key and a playlist line, so a separator, a line break or a parent
// reference would let one node pick paths on another.
func ValidSegmentName(name string) bool {
	if name == "" || len(name) > maxSegmentNameBytes || name[0] == '.' {
		return false
	}
	return strings.IndexFunc(name, func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '.' && r != '_' && r != '-'
	}) < 0
}
