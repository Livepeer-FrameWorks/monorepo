package cmd

import "testing"

func TestKafkaConsumerLagKeepsMissingOffsetsUnknown(t *testing.T) {
	rows := parseKafkaConsumerLag(`Warning: group has no active members.
GROUP TOPIC PARTITION CURRENT-OFFSET LOG-END-OFFSET LAG CONSUMER-ID HOST CLIENT-ID
periscope-ingest events 0 90 100 10 member /10.0.0.1 client
purser-ingest billing  3 - 120 - - - -
`)
	if len(rows) != 2 || rows[0].Group != "periscope-ingest" || rows[0].Lag == nil || *rows[0].Lag != 10 {
		t.Fatalf("expected Kafka partition lag: %+v", rows)
	}
	if rows[1].Partition != 3 || rows[1].Committed != nil || rows[1].Lag != nil || rows[1].End == nil || *rows[1].End != 120 {
		t.Fatalf("expected missing group offset to stay unknown: %+v", rows[1])
	}
}
