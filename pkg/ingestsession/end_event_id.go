// Package ingestsession holds the ingest session identities that Foghorn
// writes and Periscope reads.
package ingestsession

import (
	"fmt"

	"github.com/google/uuid"
)

const endEventName = "frameworks:ingest-session-end:"

// EndEventID is the request and event id Foghorn gives the STREAM_END of
// ingest session sessionID. When a publisher reconnected to the same Mist
// stream, the end carries the id of the last session.
func EndEventID(sessionID string) string {
	return uuid.NewSHA1(uuid.NameSpaceURL, []byte(endEventName+sessionID)).String()
}

// EndEventIDSQL is a ClickHouse expression computing EndEventID as a UUID of
// the String expression sessionID, a session id in canonical lowercase form.
func EndEventIDSQL(sessionID string) string {
	digest := fmt.Sprintf("SHA1(concat(unhex('%x'), '%s', %s))", uuid.NameSpaceURL[:], endEventName, sessionID)
	octet := func(n int, mask, set int) string {
		return fmt.Sprintf("char(bitOr(bitAnd(reinterpretAsUInt8(substring(%s, %d, 1)), %d), %d))", digest, n, mask, set)
	}
	raw := fmt.Sprintf("hex(concat(substring(%[1]s, 1, 6), %[2]s, substring(%[1]s, 8, 1), %[3]s, substring(%[1]s, 10, 7)))",
		digest, octet(7, 0x0f, 0x50), octet(9, 0x3f, 0x80))
	return fmt.Sprintf("toUUIDOrZero(lower(replaceRegexpOne(%s, '^(.{8})(.{4})(.{4})(.{4})(.{12})$', '\\\\1-\\\\2-\\\\3-\\\\4-\\\\5')))", raw)
}
