package state

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	goredis "github.com/redis/go-redis/v9"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/capacity"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/erasure"
)

const (
	erasedRedisTenant = "11111111-1111-4111-8111-111111111111"
	otherRedisTenant  = "22222222-2222-4222-8222-222222222222"
)

func erasureStore(t *testing.T) *RedisStateStore {
	t.Helper()
	server := miniredis.RunT(t)
	client := goredis.NewClient(&goredis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	return NewRedisStateStore(client, "cell-a")
}

func erasedNames(names ...string) map[string]struct{} {
	set := map[string]struct{}{erasedRedisTenant: {}}
	for _, name := range names {
		set[name] = struct{}{}
	}
	return set
}

// Every key the registry says is deleted or expires with an account is found,
// so a key added to the registry later cannot be missed without a failure here.
func TestEraseTenantKeysFindsEveryRegisteredKey(t *testing.T) {
	stores, err := erasure.LoadStores()
	if err != nil {
		t.Fatal(err)
	}
	store := erasureStore(t)
	ctx := t.Context()
	fill := func(pattern, tenant, stream, artifact string) string {
		return strings.NewReplacer("{cell}", "{cell-a}", "{tenant}", tenant, "{stream}", stream, "{name}", stream, "{artifact}", artifact,
			"{node}", "edge-"+stream, "{cluster}", "cluster-b", "{digest}", "digest-"+stream, "{length}", "36", "{attempt}", "try-"+stream,
			"{kind}", "viewers").Replace(pattern)
	}
	// Written by their own functions below, or replaced by the node's next report.
	apart := []string{"{cell}:bw_resv", "{cell}:artifacts:", "{cell}:node_counts:", "{cell}:nodes:", "{cell}:registry_changelog", "{cell}:state_changelog", "{cell}:stream_peer_"}
	expected := map[string]bool{}
patterns:
	for pattern, entry := range stores.Redis {
		if !strings.HasPrefix(pattern, "{cell}:") || entry.Rule == erasure.RuleNotPersonal {
			continue
		}
		for _, prefix := range apart {
			if strings.HasPrefix(pattern, prefix) {
				continue patterns
			}
		}
		erased, kept := fill(pattern, erasedRedisTenant, "show-one", "hash-one"), fill(pattern, otherRedisTenant, "show-two", "hash-two")
		store.client.Set(ctx, erased, fmt.Sprintf(`{"tenant_id":%q}`, erasedRedisTenant), 0)
		store.client.Set(ctx, kept, fmt.Sprintf(`{"tenant_id":%q}`, otherRedisTenant), 0)
		expected[erased], expected[kept] = false, true
	}
	if len(expected) < 20 {
		t.Fatalf("only %d keys checked", len(expected))
	}
	for _, kind := range []string{"memberships", "membership_revisions", "membership_generations", "membership_states"} {
		key := "{cell-a}:stream_peer_" + kind + ":v2"
		store.client.HSet(ctx, key, "show-one", "1", "show-two", "1")
	}
	remaining, err := store.EraseTenantKeys(ctx, []string{"cell-a"}, erasedRedisTenant, erasedNames("show-one", "hash-one"), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(remaining) != 0 {
		t.Errorf("remaining = %v", remaining)
	}
	for key, kept := range expected {
		if exists := store.client.Exists(ctx, key).Val() == 1; exists != kept {
			t.Errorf("%s exists = %v, want %v", key, exists, kept)
		}
	}
	for _, kind := range []string{"memberships", "membership_revisions", "membership_generations", "membership_states"} {
		if fields := store.client.HKeys(ctx, "{cell-a}:stream_peer_"+kind+":v2").Val(); len(fields) != 1 || fields[0] != "show-two" {
			t.Errorf("stream_peer_%s = %v, want only the other stream", kind, fields)
		}
	}
}

// A value that covers several accounts is left to its writer and reported.
func TestEraseTenantKeysReportsWhatNodesReport(t *testing.T) {
	store := erasureStore(t)
	ctx := t.Context()
	store.client.Set(ctx, "{cell-a}:artifacts:edge-1", `{"artifacts":[{"clip_hash":"hash-one"},{"clip_hash":"hash-two"}]}`, 0)
	store.client.Set(ctx, "{cell-a}:node_counts:edge-1", `{"streams":{"live+show-one":2}}`, 0)
	store.client.Set(ctx, "{cell-a}:nodes:edge-1", fmt.Sprintf(`{"node_id":"edge-1","tenant_id":%q,"last_stream":"show-one"}`, otherRedisTenant), 0)
	store.client.Set(ctx, "{cell-a}:nodes:own", fmt.Sprintf(`{"node_id":"own","tenant_id":%q}`, erasedRedisTenant), 0)
	remaining, err := store.EraseTenantKeys(ctx, []string{"cell-a"}, erasedRedisTenant, erasedNames("show-one", "hash-one"), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if remaining["artifacts"] != 1 || remaining["node_counts"] != 1 || remaining["nodes"] != 1 || len(remaining) != 3 {
		t.Errorf("remaining = %v", remaining)
	}
	if n := store.client.Exists(ctx, "{cell-a}:artifacts:edge-1", "{cell-a}:node_counts:edge-1", "{cell-a}:nodes:edge-1").Val(); n != 3 {
		t.Errorf("%d of 3 shared values stayed", n)
	}
	if store.client.Exists(ctx, "{cell-a}:nodes:own").Val() != 0 {
		t.Error("the account's own node stayed")
	}
}

func TestEraseTenantKeysTrimsChangelogsAfterTheyWereRead(t *testing.T) {
	store := erasureStore(t)
	ctx := t.Context()
	now := time.Now()
	for i, stream := range []string{"show-one", "show-two"} {
		for _, age := range []time.Duration{time.Hour, time.Second} {
			change, err := json.Marshal(StateChange{Entity: StateEntityStream, StreamName: stream})
			if err != nil {
				t.Fatal(err)
			}
			for _, key := range []string{"{cell-a}:state_changelog", "{cell-a}:registry_changelog"} {
				id := fmt.Sprintf("%d-%d", now.Add(-age).UnixMilli(), i+1)
				if err := store.client.XAdd(ctx, &goredis.XAddArgs{Stream: key, ID: id, Values: map[string]any{"data": string(change)}}).Err(); err != nil && i == 0 && age == time.Hour {
					t.Fatal(err)
				}
			}
		}
	}
	remaining, err := store.EraseTenantKeys(ctx, []string{"cell-a"}, erasedRedisTenant, erasedNames("show-one"), now)
	if err != nil {
		t.Fatal(err)
	}
	if remaining["state_changelog"] != 1 || remaining["registry_changelog"] != 1 {
		t.Errorf("remaining = %v, want the fresh entry of each changelog", remaining)
	}
	remaining, err = store.EraseTenantKeys(ctx, []string{"cell-a"}, erasedRedisTenant, erasedNames("show-one"), now.Add(10*time.Minute))
	if err != nil || len(remaining) != 0 {
		t.Errorf("remaining = %v, %v", remaining, err)
	}
	if n := store.client.XLen(ctx, "{cell-a}:state_changelog").Val(); n != 1 {
		t.Errorf("%d entries stayed, want the other stream's", n)
	}
}

func TestEraseTenantKeysReleasesBandwidth(t *testing.T) {
	store := erasureStore(t)
	ctx := t.Context()
	now := time.Now()
	for id, stream := range map[string]string{"one": "show-one", "two": "show-two"} {
		if _, err := store.mutateBandwidth(ctx, "reserve", id, "edge-1", "replica", bandwidthReservation{Stream: stream, Direction: BandwidthEgress, Bytes: 100, State: "PENDING", ExpiresMS: now.Add(time.Minute).UnixMilli()},
			capacity.Link{Budget: 1 << 30}, 0, now); err != nil {
			t.Fatal(err)
		}
	}
	remaining, err := store.EraseTenantKeys(ctx, []string{"cell-a"}, erasedRedisTenant, erasedNames("show-one"), now)
	if err != nil {
		t.Fatal(err)
	}
	fields := store.client.HGetAll(ctx, "{cell-a}:bw_resv_amt:edge-1").Val()
	if fields["r:one"] != "" || fields["r:two"] == "" || fields["__egress"] != "100" {
		t.Errorf("reservations = %v, remaining %v", fields, remaining)
	}
}
