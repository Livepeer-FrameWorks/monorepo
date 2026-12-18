//go:build schema_verify

package periscopeingestdb

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	obs "github.com/Livepeer-FrameWorks/monorepo/pkg/networkobservation"
	"github.com/google/uuid"
)

func verifyNetworkReplayAndRollups(t *testing.T, conn driver.Conn) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	tenant := uuid.New()
	now := time.Now().UTC()
	observed := now.Truncate(time.Hour).Add(-time.Hour + time.Minute)
	ids := []uuid.UUID{uuid.New(), uuid.New(), uuid.New()}
	insert := func(id uuid.UUID, success bool, latency uint32) {
		t.Helper()
		metric := obs.Metric{EventID: id.String(), Timestamp: observed, Provider: "livepeer", Network: "42161", Environment: "staging", ProducerKind: "gateway", Region: "eu", Kind: "segment", ResourceID: "0xabc", IP: "192.0.2.1", Workload: "transcoding", ProfileKey: "720p", Success: success, Qualifying: true, LatencyMS: latency, SourceDurationMS: 2000, Attempts: 2, FallbackCount: 1}
		raw, err := json.Marshal(metric)
		if err != nil {
			t.Fatal(err)
		}
		writer, err := PrepareNetworkObservation(ctx, nativeContractConn{Conn: conn})
		if err != nil {
			t.Fatal(err)
		}
		defer writer.Close()
		if err := writer.Append(NetworkObservationRow{TenantID: tenant, EventID: id, Timestamp: observed, Metric: metric, PublicData: string(raw), PrivateData: "{}"}); err != nil {
			t.Fatal(err)
		}
		if err := writer.Send(); err != nil {
			t.Fatal(err)
		}
	}
	rebuild := func() {
		t.Helper()
		for _, interval := range []int{300, 3600} {
			if err := obs.RebuildRollups(ctx, conn, tenant.String(), "42161", "staging", now.Add(-time.Minute), time.Now().Add(time.Minute), interval); err != nil {
				t.Fatal(err)
			}
		}
	}
	assertCounts := func(want uint64) {
		t.Helper()
		var rawCount uint64
		if err := conn.QueryRow(ctx, "SELECT count() FROM periscope.network_observations FINAL WHERE tenant_id=?", tenant).Scan(&rawCount); err != nil {
			t.Fatal(err)
		}
		if rawCount != want {
			t.Fatalf("raw replay count=%d want %d", rawCount, want)
		}
		for _, interval := range []uint32{300, 3600} {
			var samples, successes, failures, retries, fallbacks uint64
			var p95 float64
			if err := conn.QueryRow(ctx, `SELECT sum(samples),sum(successes),sum(failures),sum(retries),sum(fallbacks),toFloat64(quantilesTDigestIfMerge(0.5,0.95,0.99)(latency_state)[2]) FROM periscope.network_observation_rollups FINAL WHERE tenant_id=? AND interval_seconds=?`, tenant, interval).Scan(&samples, &successes, &failures, &retries, &fallbacks, &p95); err != nil {
				t.Fatal(err)
			}
			if samples != want || successes != want-1 || failures != 1 || retries != want || fallbacks != want || p95 < 100 || p95 > 900 {
				t.Fatalf("interval %d samples/success/failure/retry/fallback/p95=%d/%d/%d/%d/%d/%f", interval, samples, successes, failures, retries, fallbacks, p95)
			}
		}
	}
	insert(ids[0], true, 100)
	insert(ids[0], true, 100)
	insert(ids[1], false, 900)
	rebuild()
	rebuild()
	assertCounts(2)
	// A newly delivered observation rebuilds the entire original bucket.
	insert(ids[2], true, 300)
	rebuild()
	assertCounts(3)
}

// verifyNetworkGatewayRollups proves the gateway-keyed snapshots keep each
// gateway's discovery and attempts per gateway, deduplicated, without prober
// rows or other kinds, so the performance series can read them once raw
// observations expire.
func verifyNetworkGatewayRollups(t *testing.T, conn driver.Conn) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	tenant := uuid.New()
	now := time.Now().UTC()
	observed := now.Truncate(time.Hour).Add(-time.Hour + time.Minute)
	insert := func(id uuid.UUID, producer, gateway, kind string, success, qualifying bool, latency uint32, pixels uint64) {
		t.Helper()
		metric := obs.Metric{EventID: id.String(), Timestamp: observed, Provider: "livepeer", Network: "42161", Environment: "staging", ProducerKind: producer, ObserverID: gateway, Region: "eu", Kind: kind, ResourceID: "0xgw", IP: "192.0.2.9", Workload: "transcoding", Success: success, Qualifying: qualifying, LatencyMS: latency}
		if pixels > 0 {
			metric.Work = &obs.WorkFact{Version: 1, RequestDispatched: true, ReturnedPixelsKnown: true, ReturnedPixels: pixels}
		}
		writer, err := PrepareNetworkObservation(ctx, nativeContractConn{Conn: conn})
		if err != nil {
			t.Fatal(err)
		}
		defer writer.Close()
		if err := writer.Append(NetworkObservationRow{TenantID: tenant, EventID: id, Timestamp: observed, Metric: metric, PublicData: "{}", PrivateData: "{}"}); err != nil {
			t.Fatal(err)
		}
		if err := writer.Send(); err != nil {
			t.Fatal(err)
		}
	}
	replayed := uuid.New()
	insert(replayed, "gateway", "gw-a", "discovery", true, true, 40, 0)
	insert(replayed, "gateway", "gw-a", "discovery", true, true, 40, 0)
	insert(uuid.New(), "gateway", "gw-a", "discovery", false, true, 0, 0)
	insert(uuid.New(), "gateway", "gw-b", "discovery", true, true, 80, 0)
	insert(uuid.New(), "gateway", "gw-a", "attempt", true, true, 300, 1000)
	insert(uuid.New(), "gateway", "gw-a", "segment", true, true, 300, 0)
	insert(uuid.New(), "prober", "prober-eu", "discovery", true, true, 10, 0)
	for range 2 {
		for _, interval := range []int{300, 3600} {
			if err := obs.RebuildRollups(ctx, conn, tenant.String(), "42161", "staging", now.Add(-time.Minute), time.Now().Add(time.Minute), interval); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, interval := range []uint32{300, 3600} {
		rows, err := conn.Query(ctx, `SELECT gateway_id, kind, samples, successes, failures, latency_sum, latency_count, max_latency, returned_pixels
			FROM periscope.network_gateway_rollups FINAL WHERE tenant_id=? AND interval_seconds=? ORDER BY gateway_id, kind`, tenant, interval)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for rows.Next() {
			var gateway, kind string
			var samples, successes, failures, latencySum, latencyCount, pixels uint64
			var maxLatency uint32
			if err := rows.Scan(&gateway, &kind, &samples, &successes, &failures, &latencySum, &latencyCount, &maxLatency, &pixels); err != nil {
				t.Fatal(err)
			}
			got = append(got, fmt.Sprintf("%s %s %d/%d/%d %d/%d max %d px %d", gateway, kind, samples, successes, failures, latencySum, latencyCount, maxLatency, pixels))
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		_ = rows.Close()
		want := []string{"gw-a attempt 1/1/0 300/1 max 300 px 1000", "gw-a discovery 2/1/1 40/1 max 40 px 0", "gw-b discovery 1/1/0 80/1 max 80 px 0"}
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Fatalf("interval %d gateway snapshots = %v, want %v", interval, got, want)
		}
	}
}

func verifyNetworkWorkAccounting(t *testing.T, conn driver.Conn) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	tenant := uuid.New()
	now := time.Now().UTC()
	at := now.Truncate(time.Hour).Add(-time.Hour + time.Minute)
	amount := func(n, d string) *obs.Amount {
		return &obs.Amount{Numerator: n, Denominator: d, Currency: "ETH", Unit: "wei"}
	}
	facts := []obs.Metric{
		{Kind: "attempt", Success: true, Qualifying: false, Disposition: "hedge_loser", Work: &obs.WorkFact{Version: 1, RequestDispatched: true, ReturnedPixelsKnown: true, ReturnedPixels: 100, ServiceCharge: amount("1", "3"), TicketCreditSent: amount("7", "2"), TicketsSent: 2}},
		{Kind: "attempt", Success: true, Qualifying: true, Work: &obs.WorkFact{Version: 1, RequestDispatched: true, ReturnedPixelsKnown: true, ReturnedPixels: 200, ServiceCharge: amount("2", "3"), TicketCreditSent: amount("0", "1")}},
		{Kind: "segment", Success: true, Qualifying: true, Work: &obs.WorkFact{Version: 1, AcceptedPixels: 200, AcceptedRenditions: 2}},
		{Kind: "attempt", Success: true},
		{Kind: "attempt", Work: &obs.WorkFact{Version: 1}},
		{Kind: "attempt", Work: &obs.WorkFact{Version: 1, RequestDispatched: true, TicketCreditSent: amount("5", "3"), TicketsSent: 1}},
	}
	for i := range facts {
		facts[i].EventID = uuid.NewString()
		facts[i].Timestamp = at
		facts[i].Provider = "livepeer"
		facts[i].Network = "42161"
		facts[i].Environment = "staging"
		facts[i].ProducerKind = "gateway"
		facts[i].ResourceID = "0xwork"
		facts[i].IP = "192.0.2.9"
		facts[i].Region = "eu"
		facts[i].Workload = "transcoding"
		facts[i].ProfileKey = "720p"
		facts[i].SourceDurationMS = 2000
	}
	insert := func(m obs.Metric) {
		t.Helper()
		raw, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		writer, err := PrepareNetworkObservation(ctx, nativeContractConn{Conn: conn})
		if err != nil {
			t.Fatal(err)
		}
		defer writer.Close()
		if err := writer.Append(NetworkObservationRow{TenantID: tenant, EventID: uuid.MustParse(m.EventID), Timestamp: at, Metric: m, PublicData: string(raw), PrivateData: "{}"}); err != nil {
			t.Fatal(err)
		}
		if err := writer.Send(); err != nil {
			t.Fatal(err)
		}
	}
	rebuild := func() {
		t.Helper()
		for _, interval := range []int{300, 3600} {
			if err := obs.RebuildRollups(ctx, conn, tenant.String(), "42161", "staging", now.Add(-time.Minute), time.Now().Add(time.Minute), interval); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, fact := range facts[:5] {
		insert(fact)
	}
	insert(facts[0])
	rebuild()
	rebuild()
	insert(facts[5])
	insert(facts[5])
	rebuild()
	rebuild()
	for _, interval := range []uint32{300, 3600} {
		var attempts, unknown, dispatched, source, returned, pixels, accepted, acceptedSource, acceptedPixels, renditionMS, charges, credits, tickets uint64
		err := conn.QueryRow(ctx, `SELECT sum(accounted_attempts),sum(unaccounted_samples),sum(dispatched_attempts),sum(dispatched_source_ms),sum(returned_attempts),sum(returned_pixels),sum(accepted_segments),sum(accepted_source_ms),sum(accepted_pixels),sum(accepted_rendition_ms),sum(service_charge_samples),sum(ticket_credit_samples),sum(tickets_sent) FROM periscope.network_work_rollups FINAL WHERE tenant_id=? AND interval_seconds=?`, tenant, interval).Scan(&attempts, &unknown, &dispatched, &source, &returned, &pixels, &accepted, &acceptedSource, &acceptedPixels, &renditionMS, &charges, &credits, &tickets)
		if err != nil {
			t.Fatal(err)
		}
		if attempts != 4 || unknown != 1 || dispatched != 3 || source != 6000 || returned != 2 || pixels != 300 || accepted != 1 || acceptedSource != 2000 || acceptedPixels != 200 || renditionMS != 4000 || charges != 2 || credits != 3 || tickets != 3 {
			t.Fatalf("interval %d: lost/doubled work: %d/%d/%d/%d/%d/%d/%d/%d/%d/%d/%d/%d/%d", interval, attempts, unknown, dispatched, source, returned, pixels, accepted, acceptedSource, acceptedPixels, renditionMS, charges, credits, tickets)
		}
		var numerator string
		if err := conn.QueryRow(ctx, `SELECT toString(sum(service_charge_numerator)) FROM periscope.network_work_rollups FINAL WHERE tenant_id=? AND interval_seconds=? AND service_charge_denominator='3'`, tenant, interval).Scan(&numerator); err != nil {
			t.Fatal(err)
		}
		if numerator != "3" {
			t.Fatalf("fractional service charges rounded or replayed: %s/3", numerator)
		}
	}
	probabilityBase := new(big.Int).Lsh(big.NewInt(1), 256)
	wide := new(big.Rat).SetFrac(new(big.Int).Mul(big.NewInt(1000000000000000000), new(big.Int).Sub(new(big.Int).Set(probabilityBase), big.NewInt(2))), new(big.Int).Sub(probabilityBase, big.NewInt(1)))
	wideFact := facts[5]
	wideFact.EventID = uuid.NewString()
	wideFact.Work = &obs.WorkFact{Version: 1, RequestDispatched: true, TicketCreditSent: obs.AmountFromRat(wide), TicketsSent: 1}
	insert(wideFact)
	insert(wideFact)
	rebuild()
	rebuild()
	for _, interval := range []uint32{300, 3600} {
		var numerator, denominator string
		var samples uint64
		if err := conn.QueryRow(ctx, `SELECT ticket_credit_numerator,ticket_credit_denominator,sum(ticket_credit_samples) FROM periscope.network_work_rollups FINAL WHERE tenant_id=? AND interval_seconds=? AND ticket_credit_numerator=? GROUP BY ticket_credit_numerator,ticket_credit_denominator`, tenant, interval, wide.Num().String()).Scan(&numerator, &denominator, &samples); err != nil {
			t.Fatal(err)
		}
		if numerator != wide.Num().String() || denominator != wide.Denom().String() || samples != 1 {
			t.Fatalf("real ticket fraction lost or replayed at %d: %s/%s x%d", interval, numerator, denominator, samples)
		}
	}
}

// verifyNetworkRollupPassReadsChangedDays bounds an incremental rollup pass:
// after rows arrive for today only, each rebuild statement reads today's rows
// and the rows the inserted_at index cannot skip, never the retained days.
// The snapshots still equal the raw rows afterwards.
func verifyNetworkRollupPassReadsChangedDays(t *testing.T, conn driver.Conn) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	tenant := uuid.NewString()
	now := time.Now().UTC().Truncate(time.Second)
	const perDay = 40000
	format := func(at time.Time) string { return at.UTC().Format("2006-01-02 15:04:05.000") }
	seed := func(from time.Time, count int, step time.Duration, inserted string) {
		t.Helper()
		query := `INSERT INTO periscope.network_observations
			(tenant_id,provider,network_id,environment,timestamp,event_id,producer_kind,kind,resource_id,resolved_ip,gateway_region,workload,profile_key,success,qualifying,latency_ms,source_duration_ms,inserted_at,accounting_version)
			SELECT toUUID(?),'livepeer','42161','staging',ts,generateUUIDv4(number),'gateway',['attempt','segment','discovery'][number%3+1],concat('0xpass',toString(number%5)),'192.0.2.7','eu','transcoding','720p',number%7!=0,1,toUInt32(number%900),2000,` + inserted + `,1
			FROM (SELECT number,toDateTime64(?,3,'UTC')+toIntervalMillisecond(number*` + fmt.Sprint(step.Milliseconds()) + `) AS ts FROM numbers(` + fmt.Sprint(count) + `))`
		if err := conn.Exec(ctx, query, tenant, format(from)); err != nil {
			t.Fatal(err)
		}
	}
	// inserted_at precedes the timestamp argument in the statement text.
	seedWith := func(from time.Time, count int, step time.Duration, insertedAt time.Time) {
		t.Helper()
		query := `INSERT INTO periscope.network_observations
			(tenant_id,provider,network_id,environment,timestamp,event_id,producer_kind,kind,resource_id,resolved_ip,gateway_region,workload,profile_key,success,qualifying,latency_ms,source_duration_ms,inserted_at,accounting_version)
			SELECT toUUID(?),'livepeer','42161','staging',ts,generateUUIDv4(number),'gateway',['attempt','segment','discovery'][number%3+1],concat('0xpass',toString(number%5)),'192.0.2.7','eu','transcoding','720p',number%7!=0,1,toUInt32(number%900),2000,toDateTime64(?,3,'UTC'),1
			FROM (SELECT number,toDateTime64(?,3,'UTC')+toIntervalMillisecond(number*` + fmt.Sprint(step.Milliseconds()) + `) AS ts FROM numbers(` + fmt.Sprint(count) + `))`
		if err := conn.Exec(ctx, query, tenant, format(insertedAt), format(from)); err != nil {
			t.Fatal(err)
		}
	}
	seed(now.Add(-5*24*time.Hour), 5*perDay, 24*time.Hour/perDay, "ts+toIntervalSecond(2)")
	pass := func(after, cutoff time.Time) {
		t.Helper()
		for _, interval := range obs.RollupIntervals {
			if err := obs.RebuildRollups(ctx, conn, tenant, "42161", "staging", after, cutoff, interval); err != nil {
				t.Fatal(err)
			}
		}
	}
	cutoff := now
	pass(time.Unix(0, 0), cutoff)
	seedWith(now.Add(-2*time.Minute), 20, time.Second, cutoff.Add(time.Second))
	// The log is filtered on the server clock, which may differ from this host's.
	var started string
	if err := conn.QueryRow(ctx, "SELECT toString(now64(6,'UTC'))").Scan(&started); err != nil {
		t.Fatal(err)
	}
	pass(cutoff, cutoff.Add(2*time.Second))
	if err := conn.Exec(ctx, "SYSTEM FLUSH LOGS"); err != nil {
		t.Fatal(err)
	}
	var today uint64
	if err := conn.QueryRow(ctx, "SELECT count() FROM periscope.network_observations WHERE tenant_id=? AND toDate(timestamp)=toDate(?)", tenant, now).Scan(&today); err != nil {
		t.Fatal(err)
	}
	rows, err := conn.Query(ctx, `SELECT query, read_rows FROM system.query_log
		WHERE type='QueryFinish' AND query_kind='Insert' AND event_time_microseconds>=toDateTime64(?,6,'UTC') AND position(query,?)>0 AND query LIKE '%_rollups (%'`, started, tenant)
	if err != nil {
		t.Fatal(err)
	}
	statements := 0
	for rows.Next() {
		var query string
		var read uint64
		if err := rows.Scan(&query, &read); err != nil {
			t.Fatal(err)
		}
		statements++
		t.Logf("incremental rebuild read_rows=%d (today %d, retained %d): %.60s", read, today, 5*perDay, strings.Join(strings.Fields(query), " "))
		// Today's rows are read by the rebuild of the changed buckets; the
		// discovery reads only granules inserted after the previous cutoff.
		if budget := 2*today + 20000; read > budget {
			t.Errorf("incremental rebuild read %d rows, over today's %d (budget %d); retained days were scanned:\n%.300s", read, today, budget, query)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	_ = rows.Close()
	if statements != 3*len(obs.RollupIntervals) {
		t.Fatalf("incremental pass logged %d rebuild statements, want %d", statements, 3*len(obs.RollupIntervals))
	}
	var raw uint64
	if err := conn.QueryRow(ctx, "SELECT count() FROM periscope.network_observations FINAL WHERE tenant_id=? AND timestamp>=now()-INTERVAL 29 DAY", tenant).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	for _, interval := range obs.RollupIntervals {
		var samples uint64
		if err := conn.QueryRow(ctx, "SELECT sum(samples) FROM periscope.network_observation_rollups FINAL WHERE tenant_id=? AND interval_seconds=?", tenant, uint32(interval)).Scan(&samples); err != nil {
			t.Fatal(err)
		}
		if samples != raw {
			t.Errorf("interval %d snapshots hold %d samples after the incremental pass, raw rows %d", interval, samples, raw)
		}
	}
}
