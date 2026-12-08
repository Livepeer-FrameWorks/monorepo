package publicnetwork

import "time"

// Summary is the GET /v1/network/summary body. Only public-topology clusters
// contribute and no tenant identity appears. A field the platform cannot
// source truthfully is omitted, never zero-filled.
type Summary struct {
	GeneratedAt time.Time     `json:"generated_at"`
	Window      Window        `json:"window"`
	Live        Live          `json:"live"`
	Totals      Totals        `json:"totals"`
	Regions     []Region      `json:"regions"`
	Clusters    []Cluster     `json:"clusters"`
	Series      []SeriesPoint `json:"series"`
	Countries   []Country     `json:"countries"`
}

type Window struct {
	Name  string    `json:"name"`
	Start time.Time `json:"start"`
	End   time.Time `json:"end"`
	// Interval is the series bucket width, "1h" or "1d".
	Interval string `json:"interval"`
}

// Live is the current state: Periscope's freshest node and stream reports
// (at most 60 seconds old) and Quartermaster node heartbeats.
type Live struct {
	Streams            int64   `json:"streams"`
	Viewers            int64   `json:"viewers"`
	IngressMbps        float64 `json:"ingress_mbps"`
	EgressMbps         float64 `json:"egress_mbps"`
	EgressCapacityMbps float64 `json:"egress_capacity_mbps"`
	// NodesHealthy counts nodes with a Quartermaster heartbeat in the last
	// five minutes.
	NodesHealthy int `json:"nodes_healthy"`
	NodesTotal   int `json:"nodes_total"`
	Clusters     int `json:"clusters"`
	// LivepeerOrchestratorsActive is absent when network observations are not
	// configured or the observer is unavailable.
	LivepeerOrchestratorsActive *int `json:"livepeer_orchestrators_active,omitempty"`
}

type Totals struct {
	ViewerHours float64 `json:"viewer_hours"`
	// UniqueViewers is approximate (merged uniqCombined states).
	UniqueViewers uint64 `json:"unique_viewers"`
	// EgressBytes counts playback and restream delivery.
	EgressBytes uint64  `json:"egress_bytes"`
	StreamHours float64 `json:"stream_hours"`
	// PeakViewers is absent for the 90d window, whose five-minute rollup is
	// not retained.
	PeakViewers             *uint64          `json:"peak_viewers,omitempty"`
	TranscodeSeconds        TranscodeSeconds `json:"transcode_seconds"`
	TranscodeSecondsByCodec CodecSeconds     `json:"transcode_seconds_by_codec"`
	// StorageBytes and Artifacts are resident bytes at generated_at across
	// node and object-storage tiers; absent without a fresh snapshot.
	StorageBytes *uint64    `json:"storage_bytes,omitempty"`
	Artifacts    *Artifacts `json:"artifacts,omitempty"`
}

type TranscodeSeconds struct {
	Livepeer float64 `json:"livepeer"`
	Local    float64 `json:"local"`
}

// CodecSeconds is media seconds transcoded per output video codec, Livepeer
// and local together.
type CodecSeconds struct {
	H264 float64 `json:"h264"`
	HEVC float64 `json:"hevc"`
	AV1  float64 `json:"av1"`
	VP9  float64 `json:"vp9"`
}

// Artifacts carries resident bytes per artifact kind. Artifact counts are not
// reported: artifact state carries no cluster, so it cannot be limited to
// public clusters.
type Artifacts struct {
	VOD  ArtifactTotals `json:"vod"`
	Clip ArtifactTotals `json:"clip"`
	DVR  ArtifactTotals `json:"dvr"`
}

type ArtifactTotals struct {
	Bytes uint64 `json:"bytes"`
}

type AreaLive struct {
	Streams     int64   `json:"streams"`
	Viewers     int64   `json:"viewers"`
	IngressMbps float64 `json:"ingress_mbps"`
	EgressMbps  float64 `json:"egress_mbps"`
}

type AreaTotals struct {
	ViewerHours float64 `json:"viewer_hours"`
	EgressBytes uint64  `json:"egress_bytes"`
	StreamHours float64 `json:"stream_hours"`
	// TranscodeSeconds is Livepeer and local together.
	TranscodeSeconds float64 `json:"transcode_seconds"`
}

// Region groups clusters by the region most of their nodes report. A cluster
// whose nodes report no region is listed only under Clusters.
type Region struct {
	Region     string     `json:"region"`
	ClusterIDs []string   `json:"cluster_ids"`
	Live       AreaLive   `json:"live"`
	Totals     AreaTotals `json:"totals"`
}

type Cluster struct {
	ClusterID string     `json:"cluster_id"`
	Region    string     `json:"region"`
	Live      AreaLive   `json:"live"`
	Totals    AreaTotals `json:"totals"`
}

type SeriesPoint struct {
	TS          time.Time `json:"ts"`
	ViewerHours float64   `json:"viewer_hours"`
	// PeakViewers is absent for the 90d window.
	PeakViewers              *uint64 `json:"peak_viewers,omitempty"`
	EgressBytes              uint64  `json:"egress_bytes"`
	StreamHours              float64 `json:"stream_hours"`
	TranscodeSecondsLivepeer float64 `json:"transcode_seconds_livepeer"`
	TranscodeSecondsLocal    float64 `json:"transcode_seconds_local"`
	// StorageBytes is the average resident bytes over the bucket.
	StorageBytes uint64 `json:"storage_bytes"`
}

// Country is playback by viewer country; "ZZ" sums the countries outside the
// top 30 and sessions without a resolved country.
type Country struct {
	CountryCode string  `json:"country_code"`
	ViewerHours float64 `json:"viewer_hours"`
	EgressBytes uint64  `json:"egress_bytes"`
}
