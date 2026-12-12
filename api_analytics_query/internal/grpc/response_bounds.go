package grpc

import "google.golang.org/protobuf/proto"

// streamEventsMaxPageSize is the most stream or recording events one page
// returns. A larger requested page is clamped to it; the response's
// pagination says whether more events follow.
const streamEventsMaxPageSize = 100

// streamEventsMaxResponseBytes bounds the encoded events of one page below
// gRPC's default 4 MiB receive limit, leaving room for the pagination fields.
// Event payloads vary from bytes to hundreds of kilobytes, so the row count
// alone cannot keep a page under the limit.
const streamEventsMaxResponseBytes = 3 << 20

// withinResponseBytes returns how many leading items fit in budget encoded
// bytes. It returns at least one for a non-empty slice, so a single oversized
// item still makes progress instead of stalling pagination.
func withinResponseBytes[T proto.Message](items []T, budget int) int {
	total := 0
	for i, item := range items {
		total += proto.Size(item)
		if total > budget && i > 0 {
			return i
		}
	}
	return len(items)
}
