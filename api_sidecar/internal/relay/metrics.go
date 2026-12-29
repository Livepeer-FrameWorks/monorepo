package relay

import (
	"strings"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// Relay artifact-serving metrics. Labels are bounded only — per-tenant /
// per-asset attribution lives in ClickHouse storage_events (see the
// ACTION_CACHED read-through events emitted by the defrost aggregator),
// never on a Prometheus label.

// transferDurationBuckets spans 5ms → ~40s, covering both warm-disk serves
// and cold S3 range fetches under load.
var transferDurationBuckets = prometheus.ExponentialBuckets(0.005, 2, 14)

var (
	// relayRequests counts artifact serve requests by container format and
	// the source the bytes came from. source: "local" (warm disk),
	// "s3" (cold read-through), "peer" (cross-cluster relay grant).
	// status: "served", "not_playable", "error", "client_gone" (the reader
	// left before the relay finished answering).
	relayRequests = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "helmsman",
			Name:      "relay_requests_total",
			Help:      "Artifact relay serve requests by format and source",
		},
		[]string{"format", "source", "status"},
	)

	// relayStaleCopies counts local copies of a previous version of an
	// artifact the relay found and did not serve. copy: "whole_file" or
	// "block_cache".
	relayStaleCopies = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "helmsman",
			Name:      "relay_stale_copies_total",
			Help:      "Local copies of a previous artifact version the relay refused to serve",
		},
		[]string{"copy"},
	)

	// relayServeSeconds is end-to-end serve latency for a relay request.
	relayServeSeconds = promauto.NewHistogramVec(
		prometheus.HistogramOpts{
			Namespace: "helmsman",
			Name:      "relay_serve_seconds",
			Help:      "Artifact relay serve duration by format and source",
			Buckets:   transferDurationBuckets,
		},
		[]string{"format", "source"},
	)

	// defrostBlocks counts cold block fetches (read-through) by upstream
	// source and outcome. source: "s3" or "peer". status: "success"/"error".
	defrostBlocks = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "helmsman",
			Name:      "defrost_blocks_total",
			Help:      "Cold block read-through fetches by source and outcome",
		},
		[]string{"source", "status"},
	)

	// defrostBytes counts bytes pulled on cold block fetches by source.
	defrostBytes = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "helmsman",
			Name:      "defrost_bytes_total",
			Help:      "Bytes fetched on cold block read-through by source",
		},
		[]string{"source"},
	)

	// defrostTTFB is time from issuing a cold block fetch to its response
	// headers. An upstream can send headers and then hold the body back;
	// defrostFirstBodyByte covers that gap.
	defrostTTFB = promauto.NewHistogramVec(
		prometheus.HistogramOpts{
			Namespace: "helmsman",
			Name:      "defrost_ttfb_seconds",
			Help:      "Time to upstream response headers on cold block read-through by source",
			Buckets:   transferDurationBuckets,
		},
		[]string{"source"},
	)

	// defrostFirstBodyByte is time from issuing a cold block fetch to the
	// first body byte read from the upstream: the earliest moment the relay
	// can hand Mist any of that block.
	defrostFirstBodyByte = promauto.NewHistogramVec(
		prometheus.HistogramOpts{
			Namespace: "helmsman",
			Name:      "defrost_first_body_byte_seconds",
			Help:      "Time to the first upstream body byte on cold block read-through by source",
			Buckets:   transferDurationBuckets,
		},
		[]string{"source"},
	)

	// defrostBlockResumes counts cold block fetches requested again from the
	// last copied byte after the upstream body failed mid-block.
	defrostBlockResumes = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "helmsman",
			Name:      "defrost_block_resumes_total",
			Help:      "Cold block read-through fetches resumed after a mid-block upstream failure by source",
		},
		[]string{"source"},
	)

	// coldfetchCoalesced counts cold block reads by whether they started the
	// block's fill. result: "leader" (started the fill) or "follower" (read a
	// fill already running, including a retry of a read that gave up).
	coldfetchCoalesced = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "helmsman",
			Name:      "coldfetch_coalesced_total",
			Help:      "Same-block cold-fetch coalescing outcomes",
		},
		[]string{"result"},
	)

	// dtshGeneration counts .dtsh sidecar activity at the relay. source:
	// "lazy_404" (relay returned 404 so Mist generates one), "putback"
	// (Mist wrote a freshly generated sidecar back) or "fetch" (the upstream
	// sidecar fetch; status "unavailable" when the relay answered 503).
	// status: "ok"/"error"/"unavailable".
	dtshGeneration = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "helmsman",
			Name:      "dtsh_generation_total",
			Help:      "DTSH sidecar generation activity at the relay by source",
		},
		[]string{"source", "status"},
	)
)

// relayFormatLabel reduces a filename to a bounded container-format label.
func relayFormatLabel(file string) string {
	file = strings.TrimSuffix(file, ".dtsh")
	dot := strings.LastIndexByte(file, '.')
	if dot < 0 || dot == len(file)-1 {
		return "none"
	}
	ext := strings.ToLower(file[dot+1:])
	switch ext {
	case "mp4", "mov", "mkv", "webm", "ts", "m2ts", "m3u8", "m3u":
		return ext
	default:
		return "other"
	}
}

// upstreamSourceLabel classifies a fetch by whether it carries a peer-relay
// grant ("peer") or is an S3 presigned URL ("s3").
func upstreamSourceLabel(grantID string) string {
	if grantID != "" {
		return "peer"
	}
	return "s3"
}
