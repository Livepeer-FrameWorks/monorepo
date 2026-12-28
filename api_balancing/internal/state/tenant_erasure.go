package state

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/capacity"
	goredis "github.com/redis/go-redis/v9"
)

// tenantErasureChangelogAge is how old a changelog entry is before an erasure
// removes it. Every replica has read it by then.
const tenantErasureChangelogAge = 5 * time.Minute

// EraseTenantKeys deletes what the cell's keys hold of an account and returns
// how many places still name it, by kind of key. names are the tenant ID and
// the names, IDs and hashes of its streams and artifacts: a key belongs to the
// account when its name or its value contains one of them as a whole word.
//
// A value that covers more than one account, such as what a node reports about
// itself, is not edited: its writer replaces it with the next report, and it
// counts as remaining until then. cells are the cell IDs that start the cell's
// keys.
func (r *RedisStateStore) EraseTenantKeys(ctx context.Context, cells []string, tenantID string, names map[string]struct{}, now time.Time) (map[string]int64, error) {
	remaining := map[string]int64{}
	for _, cell := range slices.Compact(slices.Sorted(slices.Values(cells))) {
		prefix := "{" + cell + "}:"
		// SCAN may return a key twice, so keys are collected first.
		keys := map[string]struct{}{}
		iter := r.client.Scan(ctx, 0, prefix+"*", 500).Iterator()
		for iter.Next(ctx) {
			keys[iter.Val()] = struct{}{}
		}
		if err := iter.Err(); err != nil {
			return nil, fmt.Errorf("list the cell's keys: %w", err)
		}
		for key := range keys {
			kind, _, _ := strings.Cut(strings.TrimPrefix(key, prefix), ":")
			left, err := r.eraseTenantKey(ctx, key, kind, prefix, tenantID, names, now)
			if err != nil {
				return nil, fmt.Errorf("erase the account from a %s key: %w", kind, err)
			}
			if left > 0 {
				remaining[kind] += left
			}
		}
	}
	return remaining, nil
}

func (r *RedisStateStore) eraseTenantKey(ctx context.Context, key, kind, prefix, tenantID string, names map[string]struct{}, now time.Time) (int64, error) {
	if mentions(strings.TrimPrefix(key, prefix), names) {
		return 0, r.client.Del(ctx, key).Err()
	}
	keyType, err := r.client.Type(ctx, key).Result()
	if err != nil {
		return 0, err
	}
	switch keyType {
	case "string":
		value, err := r.client.Get(ctx, key).Result()
		if errors.Is(err, goredis.Nil) {
			return 0, nil
		}
		if err != nil || !mentions(value, names) {
			return 0, err
		}
		switch kind {
		case "streams", "stream_instances", "registry", "placement_attempt", "placement_source_receipt",
			"remote_live_streams", "remote_replications", "remote_artifacts":
			return 0, r.client.Del(ctx, key).Err()
		case "nodes":
			// The state of a node that belongs to the account.
			var node NodeState
			if err := json.Unmarshal([]byte(value), &node); err != nil {
				return 0, err
			}
			if node.TenantID == tenantID {
				return 0, r.client.Del(ctx, key).Err()
			}
		}
		return 1, nil
	case "hash":
		return 0, r.eraseTenantFields(ctx, key, kind, prefix, names, now)
	case "stream":
		return r.eraseTenantEntries(ctx, key, names, now)
	default:
		// Sorted sets hold reservation IDs; the hash beside them names the stream.
		return 0, nil
	}
}

func (r *RedisStateStore) eraseTenantFields(ctx context.Context, key, kind, prefix string, names map[string]struct{}, now time.Time) error {
	var cursor uint64
	for {
		page, next, err := r.client.HScan(ctx, key, cursor, "", 500).Result()
		if err != nil {
			return err
		}
		for i := 0; i+1 < len(page); i += 2 {
			field, value := page[i], page[i+1]
			if !mentions(field, names) && !mentions(value, names) {
				continue
			}
			// The node's reserved total goes down with the reservation.
			if kind == "bw_resv_amt" {
				_, reservation, _ := strings.Cut(field, ":")
				_, err = r.mutateBandwidth(ctx, "release", reservation, strings.TrimPrefix(key, prefix+kind+":"), "",
					bandwidthReservation{}, capacity.Link{}, 0, now)
			} else {
				err = r.client.HDel(ctx, key, field).Err()
			}
			if err != nil {
				return err
			}
		}
		if cursor = next; cursor == 0 {
			return nil
		}
	}
}

func (r *RedisStateStore) eraseTenantEntries(ctx context.Context, key string, names map[string]struct{}, now time.Time) (int64, error) {
	read := now.Add(-tenantErasureChangelogAge).UnixMilli()
	var left int64
	from := "-"
	for {
		entries, err := r.client.XRangeN(ctx, key, from, "+", 1000).Result()
		if err != nil {
			return 0, err
		}
		var old []string
		for _, entry := range entries {
			from = "(" + entry.ID
			found := false
			for _, value := range entry.Values {
				found = found || mentions(fmt.Sprint(value), names)
			}
			if !found {
				continue
			}
			var at int64
			if _, err := fmt.Sscanf(entry.ID, "%d-", &at); err != nil {
				return 0, fmt.Errorf("changelog entry %q: %w", entry.ID, err)
			}
			if at > read {
				left++
				continue
			}
			old = append(old, entry.ID)
		}
		if len(old) > 0 {
			if err := r.client.XDel(ctx, key, old...).Err(); err != nil {
				return 0, err
			}
		}
		if len(entries) < 1000 {
			return left, nil
		}
	}
}

// mentions reports whether text contains one of the names as a whole word. A
// word is a run of letters, digits, hyphens and underscores.
func mentions(text string, names map[string]struct{}) bool {
	for word := range strings.FieldsFuncSeq(text, func(c rune) bool {
		return (c < '0' || c > '9') && (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && c != '-' && c != '_'
	}) {
		if _, found := names[word]; found {
			return true
		}
	}
	return false
}
