package state

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net"
	neturl "net/url"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"frameworks/api_balancing/internal/geo"

	"github.com/google/uuid"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/capacity"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	commonpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/common"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	pkgredis "github.com/Livepeer-FrameWorks/monorepo/pkg/redis"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/streamident"
	"google.golang.org/protobuf/proto"
)

// cloneStoredArtifacts returns a fully independent deep copy of an artifact slice: a fresh backing array
// AND cloned *StoredArtifact pointees, so a snapshot handed to a caller can never be mutated by a
// concurrent AddNodeArtifact / RemoveNodeArtifact (which replace elements in the live node's backing
// array) after the state lock is released.
func cloneStoredArtifacts(in []*ipcpb.StoredArtifact) []*ipcpb.StoredArtifact {
	if in == nil {
		return nil
	}
	out := make([]*ipcpb.StoredArtifact, len(in))
	for i, a := range in {
		if a == nil {
			continue
		}
		if cloned, ok := proto.Clone(a).(*ipcpb.StoredArtifact); ok {
			out[i] = cloned
		}
	}
	return out
}

// cloneNodeStateLocked returns an independent copy of a NodeState: the struct plus ALL its mutable
// reference fields — geo pointers, the Outputs map (deep, incl. nested JSON containers), Roles/Tags/
// ConfigStreams slices, the ProcessingClasses map (including each ClassCapacity.Ready slice), and Artifacts
// (deep). Callers must hold sm.mu. The returned value shares no mutable STORAGE with the live node —
// concurrent point deltas / re-registration can't race a caller reading the snapshot after the lock is
// released.
func cloneNodeStateLocked(n *NodeState) *NodeState {
	if n == nil {
		return nil
	}
	c := *n
	c.Latitude = cloneFloatPtr(n.Latitude)
	c.Longitude = cloneFloatPtr(n.Longitude)
	c.Outputs = cloneJSONMap(n.Outputs)
	if n.Roles != nil {
		c.Roles = append([]string(nil), n.Roles...)
	}
	if n.Tags != nil {
		c.Tags = append([]string(nil), n.Tags...)
	}
	if n.ConfigStreams != nil {
		c.ConfigStreams = append([]string(nil), n.ConfigStreams...)
	}
	c.ProcessingClasses = cloneProcessingClasses(n.ProcessingClasses)
	c.MediaIndexRules = maps.Clone(n.MediaIndexRules)
	c.Capacity = proto.CloneOf(n.Capacity)
	c.CapacityRevisionApplied = cloneUint64Ptr(n.CapacityRevisionApplied)
	c.ProcessingMemoryBudgetBytes = cloneUint64Ptr(n.ProcessingMemoryBudgetBytes)
	c.Artifacts = cloneStoredArtifacts(n.Artifacts)
	return &c
}

// cloneProcessingClasses deep-copies the per-class capacity map, including each ClassCapacity.Ready slice,
// so a snapshot never shares the map or its slices with live state.
func cloneProcessingClasses(in map[string]ClassCapacity) map[string]ClassCapacity {
	if in == nil {
		return nil
	}
	out := make(map[string]ClassCapacity, len(in))
	for k, v := range in {
		if v.Ready != nil {
			v.Ready = append([]string(nil), v.Ready...)
		}
		out[k] = v
	}
	return out
}

// cloneJSONMap deep-copies a JSON-sourced map[string]any so a snapshot shares no nested container (map/
// slice) with live state. Node Outputs are only ever replaced wholesale today, but the immutable-snapshot
// contract must not depend on that.
func cloneJSONMap(in map[string]any) map[string]any {
	if in == nil {
		return nil
	}
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = cloneJSONValue(v)
	}
	return out
}

// cloneJSONValue recursively copies the JSON value kinds produced by encoding/json (objects, arrays, and
// scalars); scalars and any non-JSON leaf are returned as-is (immutable or not meaningfully mutable).
func cloneJSONValue(v any) any {
	switch t := v.(type) {
	case map[string]any:
		return cloneJSONMap(t)
	case []any:
		out := make([]any, len(t))
		for i, e := range t {
			out[i] = cloneJSONValue(e)
		}
		return out
	default:
		return v
	}
}

func cloneFloatPtr(p *float64) *float64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

// Metrics hooks (optional)
var (
	writeCounter             func(labels map[string]string)
	rehydrateDurationObserve func(seconds float64, labels map[string]string)
)

// Optional logger for state-level warnings (rehydrate failures, etc.)
var stateLogger logging.Logger

// DtshSyncHandler is called when a .dtsh file needs to be synced to S3 (set by control package)
var dtshSyncHandler func(nodeID, assetHash, assetType, filePath string, indexVersion *int64, mediaKey string)

// SetDtshSyncHandler registers the callback for triggering incremental .dtsh syncs
func SetDtshSyncHandler(handler func(nodeID, assetHash, assetType, filePath string, indexVersion *int64, mediaKey string)) {
	dtshSyncHandler = handler
}

// SetMetricsHooks allows the caller to inject metrics callbacks
func SetMetricsHooks(onWrite func(labels map[string]string), onRehydrateDuration func(seconds float64, labels map[string]string)) {
	writeCounter = onWrite
	rehydrateDurationObserve = onRehydrateDuration
}

// SetLogger registers an optional logger for state-level warnings.
func SetLogger(logger logging.Logger) {
	stateLogger = logger
}

// StreamTrack represents track information from MistServer
type StreamTrack struct {
	BFrames    bool    `json:"bframes,omitempty"`
	TrackID    string  `json:"track_id"`
	Codec      string  `json:"codec"`
	Type       string  `json:"type"` // "video", "audio"
	Bitrate    int     `json:"bitrate,omitempty"`
	FPS        float64 `json:"fps,omitempty"`
	Width      int     `json:"width,omitempty"`
	Height     int     `json:"height,omitempty"`
	Channels   int     `json:"channels,omitempty"`
	SampleRate int     `json:"sample_rate,omitempty"`
}

// StreamState represents the current state of a stream
type StreamState struct {
	StreamName   string `json:"stream_name"`
	InternalName string `json:"internal_name"`
	PlaybackID   string `json:"playback_id,omitempty"`
	StreamID     string `json:"stream_id,omitempty"`
	NodeID       string `json:"node_id"`
	TenantID     string `json:"tenant_id"`
	Status       string `json:"status"`       // "live", "offline", etc.
	BufferState  string `json:"buffer_state"` // "FULL", "EMPTY", "DRY", "RECOVER"
	Playable     bool   `json:"playable"`
	// Tracks is the list of the copy that describes the stream, derived from
	// the instances like the aggregates below (deriveTracksLocked).
	Tracks     []StreamTrack  `json:"tracks"`
	Issues     string         `json:"issues,omitempty"`
	HasIssues  bool           `json:"has_issues"`
	StartedAt  *time.Time     `json:"started_at,omitempty"` // Current live interval start
	LastUpdate time.Time      `json:"last_update"`
	RawDetails map[string]any `json:"raw_details,omitempty"` // Raw MistServer data
	// Token-free canonical Livepeer contract for pull/managed streams that do
	// not own a durable ingest_sessions row. The generation is tied to the
	// current StreamState.StartedAt and changes on restart.
	LivepeerProcessesJSON string `json:"livepeer_processes_json,omitempty"`
	LivepeerSpecDigest    string `json:"livepeer_spec_digest,omitempty"`
	LivepeerGeneration    string `json:"livepeer_generation,omitempty"`
	// Viewers/TotalConnections/Inputs/BytesUp/BytesDown are cross-instance
	// aggregates derived at read time by summing per-node instances (the
	// single-writer state). The stored values are whatever the last
	// publishing instance computed; kept for old-peer wire compat, never
	// served directly: trusting them would let two conn-owner instances
	// overwrite each other's contributions (last snapshot wins).
	Viewers          int    `json:"viewers"`
	LastTrackList    string `json:"last_track_list,omitempty"`
	TotalConnections int    `json:"total_connections,omitempty"`
	Inputs           int    `json:"inputs,omitempty"`
	BytesUp          int64  `json:"bytes_up,omitempty"`
	BytesDown        int64  `json:"bytes_down,omitempty"`
}

// BindStreamLivepeerAuth atomically binds a token-free Livepeer policy to one
// live stream generation. A second request in the same generation may reuse
// the exact policy, but can never replace it with a different policy. The
// resulting stream snapshot is written through and published with the rest of
// the HA stream entry before the caller releases a capability for it.
func (sm *StreamStateManager) BindStreamLivepeerAuth(internalName, processesJSON, specDigest, generation string) (*StreamState, error) {
	if internalName == "" || processesJSON == "" || specDigest == "" || generation == "" {
		return nil, errors.New("incomplete Livepeer stream authorization binding")
	}
	sm.mu.Lock()
	stream := sm.streams[internalName]
	if stream == nil {
		sm.mu.Unlock()
		return nil, errors.New("stream authorization binding has no active stream")
	}
	if stream.LivepeerGeneration == generation &&
		(stream.LivepeerProcessesJSON != processesJSON || stream.LivepeerSpecDigest != specDigest) {
		sm.mu.Unlock()
		return nil, errors.New("livepeer policy already bound to a different spec in this stream generation")
	}
	stream.LivepeerProcessesJSON = processesJSON
	stream.LivepeerSpecDigest = specDigest
	stream.LivepeerGeneration = generation
	payload, err := json.Marshal(stream)
	snapshot := *stream
	sm.mu.Unlock()
	if err != nil {
		return nil, fmt.Errorf("marshal Livepeer stream authorization binding: %w", err)
	}
	if err := sm.persistStreamWriteThroughContext(context.Background(), internalName, payload); err != nil {
		return nil, fmt.Errorf("persist Livepeer stream authorization binding: %w", err)
	}
	return &snapshot, nil
}

// StreamInstanceState represents per-node state for a specific stream
type StreamInstanceState struct {
	RuntimeName   string `json:"runtime_name,omitempty"`
	NodeID        string `json:"node_id"`
	TenantID      string `json:"tenant_id"`
	Status        string `json:"status"`
	BufferState   string `json:"buffer_state"`
	Playable      bool   `json:"playable"`
	LastTrackList string `json:"last_track_list,omitempty"`
	// Tracks is this node's own last list and lasts as long as its copy.
	Tracks             []StreamTrack                       `json:"tracks,omitempty"`
	Viewers            int                                 `json:"-"`
	BytesUp            int64                               `json:"bytes_up,omitempty"`
	BytesDown          int64                               `json:"bytes_down,omitempty"`
	TotalConnections   int                                 `json:"total_connections,omitempty"`
	Inputs             int                                 `json:"inputs,omitempty"`
	Replicated         bool                                `json:"replicated,omitempty"` // True if this is a replicated (pull) stream
	LastUpdate         time.Time                           `json:"last_update"`
	RawDetails         map[string]any                      `json:"raw_details,omitempty"`
	ProcessObservation *ipcpb.MistStreamProcessObservation `json:"-"`
	BufferObservation  *StreamBufferObservation            `json:"-"`
	// BufferPlayableSampledUnixMillis is when Helmsman last sampled Mist for
	// playability. Edges (STREAM_BUFFER) and levels are ordered by these times
	// so neither can regress the other.
	BufferPlayableSampledUnixMillis int64 `json:"buffer_playable_sampled_unix_millis,omitempty"`
	// SnapshotPresentAt is when a node lifecycle snapshot last listed this
	// stream on this node. Only snapshots set it, so absence in a later
	// snapshot is judged against presence from the same ordered report.
	SnapshotPresentAt time.Time `json:"snapshot_present_at,omitzero"`
}

// VirtualViewerState represents the lifecycle state of a virtual viewer
type VirtualViewerState string

const (
	VirtualViewerPending      VirtualViewerState = "PENDING"      // Redirected, awaiting USER_NEW
	VirtualViewerActive       VirtualViewerState = "ACTIVE"       // USER_NEW received, session live
	VirtualViewerAbandoned    VirtualViewerState = "ABANDONED"    // Redirect timed out, never connected
	VirtualViewerDisconnected VirtualViewerState = "DISCONNECTED" // USER_END received
)

// VirtualViewer tracks a viewer session from redirect through connection to disconnection.
// This enables accurate bandwidth prediction and session correlation.
type VirtualViewer struct {
	ID             string             `json:"id"`              // UUID for this virtual viewer
	NodeID         string             `json:"node_id"`         // Target node for redirect
	StreamName     string             `json:"stream_name"`     // Internal stream name
	ClientIP       string             `json:"client_ip"`       // Client IP for matching USER_NEW
	MistSessionID  string             `json:"mist_session_id"` // Mist session ID for disconnect correlation
	MistSessionIDs []string           `json:"mist_session_ids,omitempty"`
	State          VirtualViewerState `json:"state"`         // Current lifecycle state
	RedirectTime   time.Time          `json:"redirect_time"` // When redirect was issued
	ConnectTime    time.Time          `json:"connect_time"`  // When USER_NEW matched (zero if not yet)
	LastClientSeen time.Time          `json:"-"`
	DisconnectTime time.Time          `json:"disconnect_time"` // When USER_END received (zero if not yet)
	EstBandwidth   uint64             `json:"est_bandwidth"`   // Estimated bytes/sec for this viewer
}

func (v *VirtualViewer) addMistSessionID(sessionID string) {
	if sessionID == "" {
		return
	}
	if v.MistSessionID == "" {
		v.MistSessionID = sessionID
	}
	for _, existing := range v.MistSessionIDs {
		if existing == sessionID {
			return
		}
	}
	v.MistSessionIDs = append(v.MistSessionIDs, sessionID)
}

func (v *VirtualViewer) hasMistSessionID(sessionID string) bool {
	if sessionID == "" {
		return false
	}
	if v.MistSessionID == sessionID {
		return true
	}
	for _, existing := range v.MistSessionIDs {
		if existing == sessionID {
			return true
		}
	}
	return false
}

func (v *VirtualViewer) removeMistSessionID(sessionID string) bool {
	if sessionID == "" {
		return false
	}
	remaining := v.MistSessionIDs[:0]
	for _, existing := range v.MistSessionIDs {
		if existing != sessionID {
			remaining = append(remaining, existing)
		}
	}
	v.MistSessionIDs = remaining
	if v.MistSessionID == sessionID {
		v.MistSessionID = ""
		if len(v.MistSessionIDs) > 0 {
			v.MistSessionID = v.MistSessionIDs[0]
		}
	}
	return v.MistSessionID == "" && len(v.MistSessionIDs) == 0
}

// ClassCapacity is a node's capacity for one processing class (mirrors
// ipc.ProcessingClassCapacity). Total 0 is a node that reports no slot count;
// processingHost.limit bounds it. Ready holds class-specific readiness such as
// loaded model ids for ai_inference.
type ClassCapacity struct {
	Total int      `json:"total"`
	Used  int      `json:"used"`
	Ready []string `json:"ready,omitempty"`
}

// processingHost is what Foghorn knows of a node's CPUs and memory, 0 when
// unknown.
type processingHost struct {
	cpus        int
	memoryBytes uint64
}

func newProcessingHost(cpus int, ramMax float64) processingHost {
	return processingHost{cpus: cpus, memoryBytes: uint64(max(0, ramMax))}
}

func (n *NodeState) processingHost() processingHost {
	return newProcessingHost(n.CPUCores, n.RAMMax)
}

// limit is the number of jobs of the class the node runs at once: its reported
// slot total, else the count its Helmsman derives when none is configured
// (mist.DefaultProcessingSlots) from the CPU count it registered and the
// memory it reports, else mist.UnreportedProcessingSlots. A node that reports
// no total is never treated as unbounded: every job a node is sent starts a
// Mist stream whether or not the node can carry it.
func (h processingHost) limit(c ClassCapacity) int {
	if c.Total > 0 {
		return c.Total
	}
	if h.cpus > 0 {
		return mist.DefaultProcessingSlots(h.cpus, h.memoryBytes)
	}
	return mist.UnreportedProcessingSlots
}

// CanRunClass reports whether the node currently has free capacity for the
// given processing class. A node that has not advertised the class cannot run
// it.
func (n *NodeState) CanRunClass(class string) bool {
	c, ok := n.ProcessingClasses[class]
	if !ok {
		return false
	}
	return c.Used < n.processingHost().limit(c)
}

// FreeClassSlots is the number of jobs of the class the node can still start; 0 when it does
// not advertise the class.
func (n *NodeState) FreeClassSlots(class string) int {
	c, ok := n.ProcessingClasses[class]
	if !ok {
		return 0
	}
	return max(n.processingHost().limit(c)-c.Used, 0)
}

// ReserveProcessingSlot counts a job sent to the node against its class
// capacity until the node's next report, which carries the job in its own
// count. Jobs sent between two reports therefore cannot exceed the node's free
// slots. It reports false when the class is advertised and full; a node or
// class this replica has no report of is not refused, since the dispatcher
// that routed the job had one.
func (sm *StreamStateManager) ReserveProcessingSlot(nodeID, class string) bool {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	n := sm.nodes[nodeID]
	if n == nil {
		return true
	}
	c, ok := n.ProcessingClasses[class]
	if !ok {
		return true
	}
	if c.Used >= n.processingHost().limit(c) {
		return false
	}
	c.Used++
	classes := maps.Clone(n.ProcessingClasses)
	classes[class] = c
	n.ProcessingClasses = classes
	return true
}

// ReleaseProcessingSlot returns a slot ReserveProcessingSlot took for a job
// that was not delivered.
func (sm *StreamStateManager) ReleaseProcessingSlot(nodeID, class string) {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	n := sm.nodes[nodeID]
	if n == nil {
		return
	}
	c, ok := n.ProcessingClasses[class]
	if !ok || c.Used == 0 {
		return
	}
	c.Used--
	classes := maps.Clone(n.ProcessingClasses)
	classes[class] = c
	n.ProcessingClasses = classes
}

// ClassLoad returns the node's in-flight job count for the class and whether
// the class is advertised at all (used for lowest-load ordering).
func (n *NodeState) ClassLoad(class string) (used int, ok bool) {
	c, ok := n.ProcessingClasses[class]
	return c.Used, ok
}

// ProcessingClassesFromLimits converts a node's reported NodeLimits into the
// per-class capacity map. Returns nil when no classes are advertised. Exported
// so both lifecycle ingestion sites (state + triggers) share one converter.
func ProcessingClassesFromLimits(limits *ipcpb.NodeLimits) map[string]ClassCapacity {
	if limits == nil {
		return nil
	}
	reported := limits.GetProcessingClasses()
	if len(reported) == 0 {
		return nil
	}
	out := make(map[string]ClassCapacity, len(reported))
	for _, c := range reported {
		if c == nil || c.GetClass() == "" {
			continue
		}
		out[c.GetClass()] = ClassCapacity{
			Total: int(c.GetSlotsTotal()),
			Used:  int(c.GetSlotsUsed()),
			Ready: append([]string(nil), c.GetReady()...),
		}
	}
	return out
}

// NodeState captures per-node state
type NodeState struct {
	NodeID               string              `json:"node_id"`
	BaseURL              string              `json:"base_url"`
	IsHealthy            bool                `json:"is_healthy"`
	IsStale              bool                `json:"is_stale"` // Node hasn't reported recently
	OperationalMode      NodeOperationalMode `json:"operational_mode,omitempty"`
	OperationalModeSetBy string              `json:"operational_mode_set_by,omitempty"`
	// OperationalModeVersion is the node_maintenance.mode_version of the mode;
	// a mode replaces it only with a higher one.
	OperationalModeVersion int64  `json:"operational_mode_version,omitempty"`
	TenantID               string `json:"tenant_id,omitempty"`  // Tenant owning this dedicated node
	ClusterID              string `json:"cluster_id,omitempty"` // Virtual cluster this node belongs to
	DeployMode             string `json:"deploy_mode,omitempty"`
	OS                     string `json:"os,omitempty"`
	Arch                   string `json:"arch,omitempty"`
	ONNXProfile            string `json:"onnx_profile,omitempty"`
	// Edge config marker the node reports: the CLI release that rendered its
	// config, the digest of that rendered set, and the digest of that CLI's
	// render logic.
	ProvisionedConfigCLIVersion   string `json:"provisioned_config_cli_version,omitempty"`
	ProvisionedConfigDigest       string `json:"provisioned_config_digest,omitempty"`
	ProvisionedConfigRenderDigest string `json:"provisioned_config_render_digest,omitempty"`
	// HostFacts are the host facts the node last reported; replaced whole,
	// never mutated.
	HostFacts *ipcpb.EdgeHostFacts `json:"host_facts,omitempty"`
	// MistPackageProofReported is Register.mist_package_proof of the node's
	// newest registration, made at MistPackageProofReportedAt.
	MistPackageProofReported   bool      `json:"mist_package_proof_reported,omitempty"`
	MistPackageProofReportedAt time.Time `json:"mist_package_proof_reported_at"`
	// MistPackageProof is the newest check of the installed MistServer the
	// node reported, received at MistPackageProofAt; replaced whole, never
	// mutated.
	MistPackageProof   *ipcpb.MistPackageProof `json:"mist_package_proof,omitempty"`
	MistPackageProofAt time.Time               `json:"mist_package_proof_at"`
	// LocalWarmupCheckReported is Register.local_warmup_check of the node's
	// newest registration, made at LocalWarmupCheckReportedAt.
	LocalWarmupCheckReported   bool      `json:"local_warmup_check_reported,omitempty"`
	LocalWarmupCheckReportedAt time.Time `json:"local_warmup_check_reported_at"`
	// LocalWarmupCheck is the newest check of its own endpoint the node's
	// Helmsman reported, received at LocalWarmupCheckAt; replaced whole, never
	// mutated.
	LocalWarmupCheck   *ipcpb.LocalWarmupCheck `json:"local_warmup_check,omitempty"`
	LocalWarmupCheckAt time.Time               `json:"local_warmup_check_at"`
	// MediaIndexRules is the index version the node's MistServer writes, by media format.
	MediaIndexRules map[string]int64 `json:"media_index_rules,omitempty"`
	Latitude        *float64         `json:"latitude,omitempty"`
	Longitude       *float64         `json:"longitude,omitempty"`
	Location        string           `json:"location,omitempty"`
	Outputs         map[string]any   `json:"outputs,omitempty"`
	OutputsRaw      string           `json:"outputs_raw,omitempty"`
	// PlaybackFormats is the catalog of formats the node serves, set with
	// Outputs: its sidecar's typed catalog, else Outputs converted by the
	// legacy adapter. An empty catalog serves nothing; nil was written by a
	// replica without the field and means "convert Outputs". Replaced whole,
	// never mutated.
	PlaybackFormats mist.PlaybackFormatCatalog `json:"playback_formats"`
	// PlaybackFormatsJSON is the sidecar's typed catalog as protojson, ""
	// when the sidecar sent none; it is what node_outputs persists.
	PlaybackFormatsJSON         string                       `json:"playback_formats_json,omitempty"`
	CPU                         float64                      `json:"cpu,omitempty"`
	CPUCores                    int                          `json:"cpu_cores,omitempty"` // registered by Helmsman; 0 when it sent none
	RAMMax                      float64                      `json:"ram_max,omitempty"`
	RAMCurrent                  float64                      `json:"ram_current,omitempty"`
	ProcessingMemoryBudgetBytes *uint64                      `json:"processing_memory_budget_bytes,omitempty"`
	UpSpeed                     float64                      `json:"up_speed,omitempty"`
	YieldingUpSpeed             float64                      `json:"yielding_up_speed,omitempty"` // part of UpSpeed that gives way to viewers
	DownSpeed                   float64                      `json:"down_speed,omitempty"`
	BWLimit                     float64                      `json:"bw_limit,omitempty"`
	Capacity                    *ipcpb.NodeBandwidthCapacity `json:"capacity,omitempty"`
	CapacityRevisionApplied     *uint64                      `json:"capacity_revision_applied,omitempty"`
	ObservedValid               bool                         `json:"observed_valid"`
	ObservedSource              ipcpb.ObservedSource         `json:"observed_source,omitempty"`
	SampleWindowStartMS         int64                        `json:"sample_window_start_ms,omitempty"`
	SampleWindowEndMS           int64                        `json:"sample_window_end_ms,omitempty"`
	CapacityResendAt            time.Time                    `json:"-"`
	CapIngest                   bool                         `json:"cap_ingest,omitempty"`
	CapEdge                     bool                         `json:"cap_edge,omitempty"`
	CapStorage                  bool                         `json:"cap_storage,omitempty"`
	CapProcessing               bool                         `json:"cap_processing,omitempty"`
	Roles                       []string                     `json:"roles,omitempty"`
	StorageCapacityBytes        uint64                       `json:"storage_capacity_bytes,omitempty"`
	StorageUsedBytes            uint64                       `json:"storage_used_bytes,omitempty"`
	// ProcessingClasses is the scheduler's source of truth for load-aware
	// routing: per-class capacity keyed by class name ("video_transcode", ...).
	// Routing matches a job's processing_class against this; there is no flat
	// transcode counter.
	ProcessingClasses map[string]ClassCapacity `json:"processing_classes,omitempty"`
	DiskTotalBytes    uint64                   `json:"disk_total_bytes,omitempty"`
	DiskUsedBytes     uint64                   `json:"disk_used_bytes,omitempty"`
	LastUpdate        time.Time                `json:"last_update"`
	LastHeartbeat     time.Time                `json:"last_heartbeat"`
	DisconnectedAt    time.Time                `json:"disconnected_at,omitempty"`
	// MetricsObservedAt is advanced only by a complete metrics report, never
	// by identity/configuration writes or replay of a node snapshot.
	MetricsObservedAt time.Time `json:"metrics_observed_at"`
	OutputsObservedAt time.Time `json:"outputs_observed_at"`

	// GPU information
	GPUVendor string `json:"gpu_vendor,omitempty"`
	GPUCount  int    `json:"gpu_count,omitempty"`
	GPUMemMB  int    `json:"gpu_mem_mb,omitempty"`
	GPUCC     string `json:"gpu_cc,omitempty"`

	// Storage paths
	StorageLocal  string `json:"storage_local,omitempty"`
	StorageBucket string `json:"storage_bucket,omitempty"`
	StoragePrefix string `json:"storage_prefix,omitempty"`

	// Performance-critical fields for load balancer
	BinHost       [16]byte `json:"-"`                        // Binary IP for fast comparison (don't serialize)
	Port          int      `json:"port,omitempty"`           // Main service port
	DTSCPort      int      `json:"dtsc_port,omitempty"`      // DTSC protocol port
	Tags          []string `json:"tags,omitempty"`           // Tags for scoring adjustments
	ConfigStreams []string `json:"config_streams,omitempty"` // Streams this node can serve
	// Reservation sums come from the dedicated cell ledger. Whole-node snapshots cannot update them.
	AddBandwidth                 uint64 `json:"add_bandwidth,omitempty"`
	IngressReservedBytesPerSec   uint64 `json:"ingress_reserved_bytes_per_sec,omitempty"`
	BandwidthReservationRevision uint64 `json:"-"`

	// Artifacts stored on this node
	Artifacts []*ipcpb.StoredArtifact `json:"artifacts,omitempty"`
	// ArtifactInventoryReady gates ARTIFACT routing (not live ingest/stream routing): it is FALSE
	// until the node's ACTIVE control connection delivers its first complete VERSIONED inventory
	// snapshot, and is reset to false on every (re)connect (RecordNodeArtifactFence installs a new
	// fence floor). Startup rehydration seeds Artifacts from Postgres but leaves this false, so a
	// mixed-version/legacy sidecar that never sends a versioned report is excluded from artifact
	// serving until it upgrades — without affecting its live-stream routing.
	ArtifactInventoryReady bool `json:"artifact_inventory_ready,omitempty"`

	// Cached scoring helpers (computed on update)
	CPUScore      uint64    `json:"-"` // Pre-computed CPU score component
	RAMScore      uint64    `json:"-"` // Pre-computed RAM score component
	BWAvailable   uint64    `json:"-"` // Budget less observed and reserved egress, before admission headroom
	LastScoreTime time.Time `json:"-"` // When scores were last computed

	// Virtual viewer correlation is replica-local; bandwidth reservations are cell-shared.
	PendingRedirects    int       `json:"pending_redirects"`
	EstBandwidthPerUser uint64    `json:"-"` // Cached per-viewer bandwidth estimate (bytes/sec)
	LastPollTime        time.Time `json:"-"` // When real metrics arrived from Helmsman

	// Activation probe: Foghorn verified this node's HTTPS endpoint is serving with valid TLS.
	ProbeVerified bool `json:"probe_verified"`

	// Announced-restart reconnect window. In-memory only, never serialized:
	// only the conn-owner instance that received the announce may act on it,
	// so it must not ride write-through snapshots to HA peers.
	PendingReconnectUntil time.Time `json:"-"`
	PendingReconnectSetAt time.Time `json:"-"`
}

type NodeOperationalMode string

const (
	NodeModeNormal      NodeOperationalMode = "normal"
	NodeModeDraining    NodeOperationalMode = "draining"
	NodeModeMaintenance NodeOperationalMode = "maintenance"
)

// StreamStateManager manages in-memory cluster state
type StreamStateManager struct {
	bandwidthReservations *nodeBandwidthReservations
	streams               map[string]*StreamState                    // internal_name -> union summary
	streamInstances       map[string]map[string]*StreamInstanceState // internal_name -> node_id -> instance
	nodes                 map[string]*NodeState                      // node_id -> node state
	// Process-local eviction tombstones suppress periodic node_outputs
	// rehydration until an authenticated heartbeat/register observes the node
	// again. Durable output metadata is not liveness evidence.
	evictedNodes map[string]nodeEvictionTombstone
	mu           sync.RWMutex
	// playbackAuthorityHandler receives peers' authority announcements.
	playbackAuthorityHandler  func(PlaybackAuthorityChange)
	nodeClusterObserver       func(string)
	processingCapacityHandler func(string)

	nodeStreamCounts      map[string]nodeStreamCountsState
	nodeCountsPublishMu   sync.Mutex
	nodeStreamReportLocks sync.Map

	// Whole-node artifact report ordering (see SetNodeArtifacts). A report is ordered by (fence,
	// seq): the connection fence is issued monotonically by Foghorn when the node's control
	// connection registers, so it is an ownership rank (a reconnect ranks strictly higher), and seq
	// orders within a connection. lastAcceptedArtifactOrder is the per-node high-water accepted,
	// checked + advanced SYNCHRONOUSLY under mu BEFORE any state mutation so a stale report never
	// touches in-memory artifacts, Redis, published changes, or the DB. It OUTLIVES the NodeState so
	// an in-flight stale report can't resurrect evicted placement. Keyed by node_id; guarded by mu.
	lastAcceptedArtifactOrder map[string]incOrder

	// artifactPublishMu serializes the Redis write + changelog publish for accepted reports of THIS
	// instance so they land on the Redis stream in report order. lastPublishedArtifactOrder is the
	// per-node high-water of what has actually been published; a report overtaken before its publish
	// runs is skipped. Cross-owner ordering (a different Foghorn replica) IS enforced: the report
	// envelope carries (fence, seq) into the Redis value + changelog, the fenced-CAS writer
	// (SetNodeArtifactsFenced) and envelope-gated peer apply (cache.go) reject a stale owner's write.
	artifactPublishMu          sync.Mutex
	lastPublishedArtifactOrder map[string]incOrder
	// lastPublishedArtifactContent records, under artifactPublishMu, the inventory of the Ready envelope this
	// instance last published per node, so an unchanged report only advances the Redis fence. Every other
	// envelope write (takeover marker, incomplete-scan cordon) clears it.
	lastPublishedArtifactContent map[string]publishedArtifactContent

	// inventoryWriter persists accepted inventory snapshots to the durable placement table.
	inventoryWriter *inventoryWriter

	// Virtual Viewer Tracking (Option B: per-session)
	virtualViewers map[string]*VirtualViewer // viewerID -> viewer (for full session tracking)
	viewersByNode  map[string][]string       // nodeID -> []viewerIDs (for fast per-node lookups)

	// Load balancer weights (exactly like C++ version)
	WeightCPU   uint64
	WeightRAM   uint64
	WeightBW    uint64
	WeightGeo   uint64
	WeightBonus uint64

	// Staleness detection
	stalenessChecker chan bool
	staleThreshold   time.Duration

	stalenessConfigMu       sync.RWMutex
	stalenessCheckInterval  time.Duration
	stalenessConfigRefreshC chan struct{}

	// Policies and repos (new)
	writePolicies map[EntityType]WritePolicy
	syncPolicies  map[EntityType]SyncPolicy
	cachePolicies map[string]CachePolicy
	repos         struct {
		Clips     ClipRepository
		DVR       DVRRepository
		Artifacts ArtifactRepository
	}
	nodeRepo NodeRepository // Hook into persistence/caching layer

	// Reconciler (new)
	reconcileStop   chan struct{}
	reconcileTicker *time.Ticker

	nodeLifecycleBatchMu            sync.Mutex
	nodeLifecycleBatch              []*ipcpb.NodeLifecycleUpdate
	nodeLifecycleBatchTimer         *time.Timer
	nodeLifecycleBatchSize          int
	nodeLifecycleBatchFlushInterval time.Duration

	rehydrateMu      sync.Mutex
	lastRehydrateAt  time.Time
	lastRehydrateErr string

	// Serializes each node's persistence against its eviction. An eviction decision is
	// made under mu, but its Redis/Postgres deletes run after that lock is
	// released. A genuine reconnect clears the tombstone before publishing;
	// this mutex makes the resulting order deterministic: either the delete
	// lands first and the reconnect rewrites, or the delete observes the
	// cleared tombstone and is skipped.
	nodePersistenceLocks [64]sync.Mutex

	redisStore  *RedisStateStore
	instanceID  string
	redisCancel context.CancelFunc
	redisWg     sync.WaitGroup

	// Per-entity changelog watermarks: a peer change appended to the log
	// before our own later write can never roll it back, and replayed
	// entries apply idempotently. See pkgredis.Watermarks.
	watermarks *pkgredis.Watermarks

	// DNS-relevant delta tracker: records last-published per-node snapshot
	// and a dirty set drained by the coalescer that pushes ReportAliveNodes.
	dnsDelta dnsDeltaTracker

	// streamObservers are told the internal name of every stream whose state
	// or per-node instance changed, locally or from a peer replica's changelog.
	streamObservers streamChangeObservers

	// superseded names the node copies that are a previous version of their
	// artifact; artifact routing never picks one.
	superseded supersededCopies
}

// NewStreamStateManager creates a new stream state manager
func NewStreamStateManager() *StreamStateManager {
	sm := &StreamStateManager{
		bandwidthReservations:        newNodeBandwidthReservations(),
		streams:                      make(map[string]*StreamState),
		streamInstances:              make(map[string]map[string]*StreamInstanceState),
		nodes:                        make(map[string]*NodeState),
		evictedNodes:                 make(map[string]nodeEvictionTombstone),
		lastAcceptedArtifactOrder:    make(map[string]incOrder),
		lastPublishedArtifactOrder:   make(map[string]incOrder),
		lastPublishedArtifactContent: make(map[string]publishedArtifactContent),
		watermarks:                   pkgredis.NewWatermarks(),
		stalenessChecker:             make(chan bool),
		staleThreshold:               90 * time.Second,

		// Virtual Viewer Tracking
		virtualViewers: make(map[string]*VirtualViewer),
		viewersByNode:  make(map[string][]string),

		// Load balancer weights (same as C++ defaults)
		WeightCPU:   500,  // Same as C++
		WeightRAM:   500,  // Same as C++
		WeightBW:    1000, // Same as C++
		WeightGeo:   1000, // Same as C++
		WeightBonus: 50,   // Same as C++ (not 200!)

		// New fields
		writePolicies: make(map[EntityType]WritePolicy),
		syncPolicies:  make(map[EntityType]SyncPolicy),
		cachePolicies: make(map[string]CachePolicy),
		reconcileStop: make(chan struct{}),

		nodeLifecycleBatchSize:          200,
		nodeLifecycleBatchFlushInterval: 2 * time.Second,

		stalenessCheckInterval:  30 * time.Second,
		stalenessConfigRefreshC: make(chan struct{}, 1),

		dnsDelta: newDNSDeltaTracker(),
	}
	sm.inventoryWriter = newInventoryWriter(func() ArtifactRepository {
		sm.mu.RLock()
		defer sm.mu.RUnlock()
		return sm.repos.Artifacts
	}, sm.afterInventoryWrite)

	// Start staleness detection background goroutine
	go sm.runStalenessChecker()
	go sm.runBandwidthReservationSweep()

	return sm
}

func newNodeState(nodeID string) *NodeState {
	return &NodeState{
		NodeID:          nodeID,
		OperationalMode: NodeModeNormal,
		ProbeVerified:   true, // default true; freshly enrolled nodes are set false until Foghorn probes
	}
}

func normalizeNodeOperationalMode(mode NodeOperationalMode) (NodeOperationalMode, error) {
	switch mode {
	case "":
		return NodeModeNormal, nil
	case NodeModeNormal, NodeModeDraining, NodeModeMaintenance:
		return mode, nil
	default:
		return "", fmt.Errorf("invalid operational mode %q", mode)
	}
}

// UpdateStreamFromBuffer updates stream state from STREAM_BUFFER event
// applyIdentity merges an identity-bearing field with ignore-empty semantics:
// a non-empty incoming value updates the field (streams legitimately move
// nodes, so this is not set-once), an empty incoming value never erases a
// known one. One write whose enrichment came back cold must not strip
// identity that every other write carried — nor replicate that stripping
// cluster-wide.
func applyIdentity(dst *string, incoming string) {
	if incoming != "" {
		*dst = incoming
	}
}

// playbackTrackInventory keeps the tracks a report names a codec for.
func playbackTrackInventory(tracks []*ipcpb.StreamTrack) []StreamTrack {
	var out []StreamTrack
	for _, track := range tracks {
		if track.GetCodec() == "" {
			continue
		}
		out = append(out, StreamTrack{
			TrackID: track.GetTrackName(), Codec: track.GetCodec(), Type: track.GetTrackType(),
			BFrames: track.GetHasBframes(), Bitrate: int(track.GetBitrateKbps()), FPS: track.GetFps(),
			Width: int(track.GetWidth()), Height: int(track.GetHeight()),
			Channels: int(track.GetChannels()), SampleRate: int(track.GetSampleRate()),
		})
	}
	return out
}

func (sm *StreamStateManager) UpdateStreamFromBuffer(streamName, internalName, nodeID, tenantID, bufferState string, streamDetailsJSON string, tracks ...*ipcpb.StreamTrack) error {
	sm.mu.Lock()
	if !runtimeObservationMatches(sm.streamInstances[internalName][nodeID], streamName) {
		sm.mu.Unlock()
		return nil
	}

	// Get or create stream state
	state := sm.streams[internalName]
	now := time.Now()
	if state == nil {
		state = &StreamState{
			StreamName:   streamName,
			InternalName: internalName,
		}
		sm.streams[internalName] = state
	}
	// Identity backfills on every buffer event, not only at creation: an
	// entry born during a cold-enrichment window would otherwise stay
	// identity-less forever (first-write-wins) and break attribution on
	// every consumer.
	applyIdentity(&state.NodeID, nodeID)
	applyIdentity(&state.TenantID, tenantID)
	if state.StartedAt == nil || state.Status != "live" {
		state.StartedAt = &now
	}

	// ensure instance container
	if sm.streamInstances[internalName] == nil {
		sm.streamInstances[internalName] = make(map[string]*StreamInstanceState)
	}
	inst := sm.streamInstances[internalName][nodeID]
	if inst == nil {
		inst = &StreamInstanceState{NodeID: nodeID}
		sm.streamInstances[internalName][nodeID] = inst
	}
	applyIdentity(&inst.TenantID, tenantID)
	if binding, ok := streamident.ParseRuntimeBinding(streamName); ok {
		inst.RuntimeName = streamName
		inst.Replicated = binding.Role == streamident.RuntimeRelay
		if binding.Role == streamident.RuntimePublisher {
			inst.Inputs = 1
		}
	}

	// Update basic fields
	state.BufferState = bufferState
	state.Playable = NativeBufferStatePlayable(bufferState)
	state.Status = "live" // Set to live when buffer is available
	state.LastUpdate = now

	inst.BufferState = bufferState
	inst.Playable = NativeBufferStatePlayable(bufferState)
	inst.Status = "live"
	inst.LastUpdate = now
	state.Playable = sm.anyPlayableInstanceLocked(internalName)

	// Parse stream details if provided
	if streamDetailsJSON != "" {
		var details map[string]any
		if err := json.Unmarshal([]byte(streamDetailsJSON), &details); err != nil {
			sm.mu.Unlock()
			return err
		}

		state.RawDetails = details
		inst.RawDetails = details
		inst.Tracks = extractTracksFromDetails(details)

		// Extract issues
		if issues, ok := detailString(details, "issues", "stream"); ok {
			state.Issues = issues
			state.HasIssues = true
		} else {
			state.HasIssues = false
		}
	}
	// A buffer level can omit track details; only a list replaces a list.
	if inventory := playbackTrackInventory(tracks); len(inventory) > 0 {
		inst.Tracks = inventory
	}
	sm.deriveTracksLocked(internalName, state)
	streamPayload, streamMarshalErr := json.Marshal(state)
	instPayload, instMarshalErr := json.Marshal(inst)
	sm.mu.Unlock()
	if marshalErr := errors.Join(streamMarshalErr, instMarshalErr); marshalErr != nil {
		return marshalErr
	}

	sm.persistStreamWriteThrough(internalName, streamPayload)
	sm.persistStreamInstanceWriteThrough(internalName, nodeID, instPayload)

	return nil
}

// deriveUnionStatsLocked recomputes the cross-instance aggregate fields on a
// stream (copy) by summing its per-node instances. Instances are single-writer
// (each node's conn-owner Foghorn) and replicate correctly; the stored union
// fields are multi-writer last-snapshot-wins and must never be served
// directly. (must hold lock)
func (sm *StreamStateManager) deriveUnionStatsLocked(internalName string, s *StreamState) {
	var viewers, totalConnections, inputs int
	var bytesUp, bytesDown int64
	for nodeID, inst := range sm.streamInstances[internalName] {
		if inst == nil {
			continue
		}
		viewers += sm.audienceViewersLocked(nodeID, internalName)
		totalConnections += inst.TotalConnections
		inputs += inst.Inputs
		bytesUp += inst.BytesUp
		bytesDown += inst.BytesDown
	}
	s.Viewers = viewers
	s.TotalConnections = totalConnections
	s.Inputs = inputs
	s.BytesUp = bytesUp
	s.BytesDown = bytesDown
	sm.deriveTracksLocked(internalName, s)
}

// deriveTracksLocked sets the stream's tracks to the list of the copy that
// describes it: the original in this cell, else a relay that still has its
// upstream. A copy whose upstream ended loses its media tracks one by one and
// keeps its metadata tracks, so a relay without an input, and any list without
// audio or video, describes only that copy's end. An original that has not
// listed its tracks to this version leaves the stored list in place; without
// an original the stored list describes nothing here. (must hold lock)
func (sm *StreamStateManager) deriveTracksLocked(internalName string, s *StreamState) {
	var chosen *StreamInstanceState
	original := false
	for _, inst := range sm.streamInstances[internalName] {
		if inst == nil || inst.Status == "offline" {
			continue
		}
		original = original || (!inst.Replicated && inst.Inputs > 0)
		if (inst.Replicated && inst.Inputs == 0) || !slices.ContainsFunc(inst.Tracks, StreamTrack.isMedia) {
			continue
		}
		if chosen == nil || describesStreamBetter(inst, chosen) {
			chosen = inst
		}
	}
	switch {
	case chosen != nil && (!chosen.Replicated || !original):
		s.Tracks = slices.Clone(chosen.Tracks)
	case original && slices.ContainsFunc(s.Tracks, StreamTrack.isMedia):
	default:
		s.Tracks = nil
	}
}

func describesStreamBetter(a, b *StreamInstanceState) bool {
	if a.Replicated != b.Replicated {
		return !a.Replicated
	}
	if (a.Inputs > 0) != (b.Inputs > 0) {
		return a.Inputs > 0
	}
	if !a.LastUpdate.Equal(b.LastUpdate) {
		return a.LastUpdate.After(b.LastUpdate)
	}
	return a.NodeID < b.NodeID
}

func (track StreamTrack) isMedia() bool { return track.Type == "video" || track.Type == "audio" }

// NativeBufferStatePlayable reports whether a Mist STREAM_BUFFER state means
// the stream can be played.
func NativeBufferStatePlayable(bufferState string) bool {
	switch bufferState {
	case "FULL", "DRY", "RECOVER":
		return true
	default:
		return false
	}
}

func (sm *StreamStateManager) anyPlayableInstanceLocked(internalName string) bool {
	for _, inst := range sm.streamInstances[internalName] {
		if inst != nil && inst.Status != "offline" && inst.Playable {
			return true
		}
	}
	return false
}

// GetStreamState returns the current state for a stream
func (sm *StreamStateManager) GetStreamState(internalName string) *StreamState {
	sm.mu.RLock()
	defer sm.mu.RUnlock()

	if state, exists := sm.streams[internalName]; exists {
		// Return a copy to avoid concurrent modification
		stateCopy := *state
		stateCopy.Tracks = make([]StreamTrack, len(state.Tracks))
		copy(stateCopy.Tracks, state.Tracks)
		sm.deriveUnionStatsLocked(internalName, &stateCopy)
		return &stateCopy
	}
	return nil
}

// GetAllStreamStates returns all current stream states
func (sm *StreamStateManager) GetAllStreamStates() []*StreamState {
	sm.mu.RLock()
	defer sm.mu.RUnlock()

	states := make([]*StreamState, 0, len(sm.streams))
	for internalName, state := range sm.streams {
		// Return copies
		stateCopy := *state
		stateCopy.Tracks = make([]StreamTrack, len(state.Tracks))
		copy(stateCopy.Tracks, state.Tracks)
		sm.deriveUnionStatsLocked(internalName, &stateCopy)
		states = append(states, &stateCopy)
	}
	return states
}

// GetStreamsByTenant returns fresh live streams with an active input for a tenant.
func (sm *StreamStateManager) GetStreamsByTenant(tenantID string) []*StreamState {
	sm.mu.RLock()
	defer sm.mu.RUnlock()

	cutoff := time.Now().Add(-sm.getStaleThreshold())
	var states []*StreamState
	for internalName, state := range sm.streams {
		if state.TenantID != tenantID || state.Status != "live" || !state.LastUpdate.After(cutoff) {
			continue
		}
		stateCopy := *state
		stateCopy.Tracks = make([]StreamTrack, len(state.Tracks))
		copy(stateCopy.Tracks, state.Tracks)
		sm.deriveUnionStatsLocked(internalName, &stateCopy)
		if stateCopy.Inputs == 0 {
			continue
		}
		states = append(states, &stateCopy)
	}
	return states
}

// RemoveStream removes a stream from state tracking
func (sm *StreamStateManager) RemoveStream(internalName string) {
	sm.mu.Lock()
	instanceNodeIDs := make([]string, 0, len(sm.streamInstances[internalName]))
	for nodeID := range sm.streamInstances[internalName] {
		instanceNodeIDs = append(instanceNodeIDs, nodeID)
	}
	delete(sm.streams, internalName)
	delete(sm.streamInstances, internalName)
	sm.mu.Unlock()

	sm.persistStreamDeleteWriteThrough(internalName)
	for _, nodeID := range instanceNodeIDs {
		sm.persistStreamInstanceDeleteWriteThrough(internalName, nodeID)
	}
}

// CleanupStaleStreams removes streams that haven't been updated recently
func (sm *StreamStateManager) CleanupStaleStreams(maxAge time.Duration) {
	sm.mu.Lock()

	cutoff := time.Now().Add(-maxAge)
	type staleEntry struct {
		name    string
		nodeIDs []string
	}
	var stale []staleEntry
	for internalName, state := range sm.streams {
		if state.LastUpdate.Before(cutoff) {
			nodeIDs := make([]string, 0, len(sm.streamInstances[internalName]))
			for nodeID := range sm.streamInstances[internalName] {
				nodeIDs = append(nodeIDs, nodeID)
			}
			stale = append(stale, staleEntry{name: internalName, nodeIDs: nodeIDs})
			delete(sm.streams, internalName)
			delete(sm.streamInstances, internalName)
		}
	}
	sm.mu.Unlock()

	for _, entry := range stale {
		sm.persistStreamDeleteWriteThrough(entry.name)
		for _, nodeID := range entry.nodeIDs {
			sm.persistStreamInstanceDeleteWriteThrough(entry.name, nodeID)
		}
	}
}

// extractTracksFromDetails parses MistServer stream details to extract track info
func extractTracksFromDetails(details map[string]any) []StreamTrack {
	var tracks []StreamTrack

	// Process each track to extract codec, quality, and metrics
	for trackID, trackData := range details {
		if trackID == "issues" {
			continue // Skip issues field
		}

		track, ok := trackData.(map[string]any)
		if !ok {
			// A non-"issues" top-level key whose value is not a track object is
			// malformed MistServer data; surface it rather than dropping silently.
			warnMalformedDetail("track", trackID, "object", trackData)
			continue
		}

		streamTrack := StreamTrack{
			TrackID: trackID,
		}

		// Extract codec
		if codec, ok := detailString(track, "codec", trackID); ok {
			if strings.EqualFold(codec, "EAC-3") {
				codec = "EAC3"
			}
			streamTrack.Codec = codec

			// Determine track type from codec
			switch codec {
			case "H264", "HEVC", "VP8", "VP9", "AV1", "MPEG2", "MPEG4":
				streamTrack.Type = "video"
			case "AAC", "MP3", "Opus", "opus", "AC3", "EAC3", "MP2", "FLAC", "PCM":
				streamTrack.Type = "audio"
			default:
				// Try to infer from other fields
				if _, hasWidth := track["width"]; hasWidth {
					streamTrack.Type = "video"
				} else if _, hasChannels := track["channels"]; hasChannels {
					streamTrack.Type = "audio"
				}
			}
		}

		// Extract bitrate
		if kbits, ok := detailFloat64(track, "kbits", trackID); ok {
			streamTrack.Bitrate = int(kbits)
		}

		// Extract FPS
		if fpks, ok := detailFloat64(track, "fpks", trackID); ok {
			streamTrack.FPS = fpks / 1000.0 // Convert from fpks to fps
		}

		// Extract video dimensions
		if height, ok := detailFloat64(track, "height", trackID); ok {
			streamTrack.Height = int(height)
		}
		if width, ok := detailFloat64(track, "width", trackID); ok {
			streamTrack.Width = int(width)
		}

		// Extract audio properties
		if channels, ok := detailFloat64(track, "channels", trackID); ok {
			streamTrack.Channels = int(channels)
		}
		if rate, ok := detailFloat64(track, "rate", trackID); ok {
			streamTrack.SampleRate = int(rate)
		}

		tracks = append(tracks, streamTrack)
	}

	return tracks
}

// detailString / detailFloat64 read a typed field out of a raw MistServer
// details map. An absent key returns ok=false silently (the field is optional);
// a key that is present but of the wrong type returns ok=false AND emits a
// warning via warnMalformedDetail, so malformed payloads are visible instead of
// being silently dropped. `where` identifies the track (or "stream") for logs.
func detailString(m map[string]any, key, where string) (string, bool) {
	raw, present := m[key]
	if !present {
		return "", false
	}
	if s, ok := raw.(string); ok {
		return s, true
	}
	warnMalformedDetail(where, key, "string", raw)
	return "", false
}

func detailFloat64(m map[string]any, key, where string) (float64, bool) {
	raw, present := m[key]
	if !present {
		return 0, false
	}
	if f, ok := raw.(float64); ok {
		return f, true
	}
	warnMalformedDetail(where, key, "float64", raw)
	return 0, false
}

func warnMalformedDetail(where, key, wantType string, got any) {
	if stateLogger == nil {
		return
	}
	stateLogger.WithFields(logging.Fields{
		"where":     where,
		"field":     key,
		"want_type": wantType,
		"got_type":  fmt.Sprintf("%T", got),
	}).Warn("Dropping malformed MistServer detail field")
}

// Default manager and extra mutation helpers.
//
// Startup happens to construct this on the main goroutine before any server
// goroutine runs, so today every caller is ordered behind that. The lock does
// not depend on that ordering holding: a future caller reached from a goroutine
// spawned earlier would otherwise race the lazy construction, and the sibling
// DefaultTenantCapacity is guarded the same way.
var (
	defaultManager   *StreamStateManager
	defaultManagerMu sync.Mutex
)

func DefaultManager() *StreamStateManager {
	defaultManagerMu.Lock()
	defer defaultManagerMu.Unlock()
	if defaultManager == nil {
		defaultManager = NewStreamStateManager()
	}
	return defaultManager
}

// ResetDefaultManagerForTests replaces the default manager with a fresh instance.
// It is intended for unit tests to ensure isolation between cases.
func ResetDefaultManagerForTests() *StreamStateManager {
	defaultManagerMu.Lock()
	defer defaultManagerMu.Unlock()
	if defaultManager != nil {
		defaultManager.Shutdown()
	}
	defaultManager = NewStreamStateManager()
	return defaultManager
}

// SetStreamStartedAtForTests moves a known stream's start time. It is intended
// for unit tests that need a stream which has been live for a while.
func (sm *StreamStateManager) SetStreamStartedAtForTests(internalName string, at time.Time) {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	if stream := sm.streams[internalName]; stream != nil {
		stream.StartedAt = &at
	}
}

// stateChangeKey identifies the entity a StateChange addresses, for changelog
// watermark tracking.
func stateChangeKey(change StateChange) string {
	return string(change.Entity) + "|" + change.StreamName + "|" + change.NodeID + "|" + change.ArtifactID
}

// redisDeleteRetryBackoff paces retryRedisDeleteAsync. Package var so tests
// can shrink it.
var redisDeleteRetryBackoff = []time.Duration{time.Second, 5 * time.Second, 30 * time.Second}

// retryRedisDeleteAsync retries a failed write-through key delete off the
// hot path. The changelog delete entry is still appended — live replicas
// converge regardless — so the only exposure is a later restart's rehydrate
// resurrecting the stale key; these retries close that window.
func retryRedisDeleteAsync(entity, key string, del func() error) {
	go func() {
		for _, wait := range redisDeleteRetryBackoff {
			time.Sleep(wait)
			if del() == nil {
				return
			}
		}
		if stateLogger != nil {
			stateLogger.WithFields(map[string]any{"entity": entity, "key": key}).Error("Write-through delete kept failing; stale key may resurrect on a future restart's rehydrate")
		}
	}()
}

// publishStateChange appends the change to the changelog and records its
// entry ID as the entity's watermark. Callers hold no expectation of
// delivery; the write-through key remains the rehydration source of truth.
func (sm *StreamStateManager) publishStateChange(change StateChange) {
	_ = sm.publishStateChangeContext(context.Background(), change) //nolint:errcheck // non-effect path logs internally
}

func (sm *StreamStateManager) publishStateChangeContext(ctx context.Context, change StateChange) error {
	id, err := sm.redisStore.PublishStateChangeContext(ctx, change)
	if err != nil {
		if stateLogger != nil {
			stateLogger.WithError(err).WithFields(map[string]any{"entity": change.Entity, "stream": change.StreamName, "node_id": change.NodeID}).Warn("Failed to append state change to changelog")
		}
		return err
	}
	sm.watermarks.Record(stateChangeKey(change), id)
	return nil
}

func (sm *StreamStateManager) persistNodeWriteThrough(nodeID string, payload json.RawMessage) {
	if sm.redisStore == nil || len(payload) == 0 {
		return
	}
	persistenceLock := sm.nodePersistenceLock(nodeID)
	persistenceLock.Lock()
	defer persistenceLock.Unlock()
	sm.mu.RLock()
	_, evicted := sm.evictedNodes[nodeID]
	sm.mu.RUnlock()
	if evicted {
		return
	}
	if err := sm.redisStore.setJSONRaw(context.Background(), sm.redisStore.keyNode(nodeID), payload); err != nil {
		if stateLogger != nil {
			stateLogger.WithError(err).WithField("node_id", nodeID).Warn("Failed to write node state to redis")
		}
		return
	}
	sm.publishStateChange(StateChange{InstanceID: sm.instanceID, Entity: StateEntityNode, Operation: StateOpUpsert, NodeID: nodeID, Payload: payload})
}

func (sm *StreamStateManager) nodePersistenceLock(nodeID string) *sync.Mutex {
	var hash uint32
	for i := 0; i < len(nodeID); i++ {
		hash = hash*16777619 ^ uint32(nodeID[i])
	}
	return &sm.nodePersistenceLocks[hash%uint32(len(sm.nodePersistenceLocks))]
}

// persistNodeModeWriteThrough publishes a node's operational mode as its own
// keyed entity so the mode's changelog ordering is independent of node
// heartbeat snapshots (see StateEntityNodeMode).
// persistNodeModeWriteThrough writes a mode record to Redis unless Redis holds
// a record of the same or a higher version, and announces it when written.
func (sm *StreamStateManager) persistNodeModeWriteThrough(nodeID string, payload json.RawMessage, version int64) {
	if sm.redisStore == nil {
		return
	}
	written, err := sm.redisStore.setNodeModeIfNewer(context.Background(), nodeID, payload, version)
	if err != nil {
		if stateLogger != nil {
			stateLogger.WithError(err).WithField("node_id", nodeID).Warn("Failed to write node mode to redis")
		}
		return
	}
	if !written {
		return
	}
	sm.publishStateChange(StateChange{InstanceID: sm.instanceID, Entity: StateEntityNodeMode, Operation: StateOpUpsert, NodeID: nodeID, Payload: payload})
}

func (sm *StreamStateManager) persistStreamWriteThrough(internalName string, payload json.RawMessage) {
	_ = sm.persistStreamWriteThroughContext(context.Background(), internalName, payload) //nolint:errcheck // non-effect path logs internally
}

func (sm *StreamStateManager) persistStreamWriteThroughContext(ctx context.Context, internalName string, payload json.RawMessage) error {
	defer sm.notifyStreamChanged(internalName)
	if sm.redisStore == nil {
		return nil
	}
	if err := sm.redisStore.setJSONRaw(ctx, sm.redisStore.keyStream(internalName), payload); err != nil {
		if stateLogger != nil {
			stateLogger.WithError(err).WithField("stream", internalName).Warn("Failed to write stream state to redis")
		}
		return err
	}
	return sm.publishStateChangeContext(ctx, StateChange{InstanceID: sm.instanceID, Entity: StateEntityStream, Operation: StateOpUpsert, StreamName: internalName, Payload: payload})
}

func (sm *StreamStateManager) persistStreamDeleteWriteThrough(internalName string) {
	defer sm.notifyStreamChanged(internalName)
	if sm.redisStore == nil {
		return
	}
	if err := sm.redisStore.DeleteStream(internalName); err != nil {
		if stateLogger != nil {
			stateLogger.WithError(err).WithField("stream", internalName).Warn("Failed to delete stream state from redis; retrying in background")
		}
		store := sm.redisStore
		retryRedisDeleteAsync("stream", internalName, func() error { return store.DeleteStream(internalName) })
	}
	sm.publishStateChange(StateChange{InstanceID: sm.instanceID, Entity: StateEntityStream, Operation: StateOpDelete, StreamName: internalName})
}

func (sm *StreamStateManager) persistStreamInstanceDeleteWriteThrough(internalName, nodeID string) {
	defer sm.notifyStreamChanged(internalName)
	if sm.redisStore == nil {
		return
	}
	if err := sm.redisStore.DeleteStreamInstance(internalName, nodeID); err != nil {
		if stateLogger != nil {
			stateLogger.WithError(err).WithField("stream", internalName).WithField("node_id", nodeID).Warn("Failed to delete stream instance from redis; retrying in background")
		}
		store := sm.redisStore
		retryRedisDeleteAsync("stream_instance", internalName+"/"+nodeID, func() error { return store.DeleteStreamInstance(internalName, nodeID) })
	}
	sm.publishStateChange(StateChange{InstanceID: sm.instanceID, Entity: StateEntityStreamInstance, Operation: StateOpDelete, StreamName: internalName, NodeID: nodeID})
}

func (sm *StreamStateManager) persistStreamInstanceWriteThrough(internalName, nodeID string, payload json.RawMessage) {
	_ = sm.persistStreamInstanceWriteThroughContext(context.Background(), internalName, nodeID, payload) //nolint:errcheck // non-effect path logs internally
}

func (sm *StreamStateManager) persistStreamInstanceWriteThroughContext(ctx context.Context, internalName, nodeID string, payload json.RawMessage) error {
	defer sm.notifyStreamChanged(internalName)
	if sm.redisStore == nil {
		return nil
	}
	if err := sm.redisStore.setJSONRaw(ctx, sm.redisStore.keyStreamInstance(internalName, nodeID), payload); err != nil {
		if stateLogger != nil {
			stateLogger.WithError(err).WithFields(map[string]any{"stream": internalName, "node_id": nodeID}).Warn("Failed to write stream instance to redis")
		}
		return err
	}
	return sm.publishStateChangeContext(ctx, StateChange{InstanceID: sm.instanceID, Entity: StateEntityStreamInstance, Operation: StateOpUpsert, StreamName: internalName, NodeID: nodeID, Payload: payload})
}

func (sm *StreamStateManager) EnsureViewerStreamIdentity(internalName, nodeID, tenantID string) {
	sm.mu.Lock()
	if sm.streamInstances[internalName] == nil {
		sm.streamInstances[internalName] = make(map[string]*StreamInstanceState)
	}
	inst := sm.streamInstances[internalName][nodeID]
	if inst == nil {
		inst = &StreamInstanceState{NodeID: nodeID}
		sm.streamInstances[internalName][nodeID] = inst
	}
	applyIdentity(&inst.TenantID, tenantID)
	inst.LastUpdate = time.Now()

	union := sm.streams[internalName]
	if union == nil {
		union = &StreamState{InternalName: internalName, StreamName: internalName}
		sm.streams[internalName] = union
	}
	applyIdentity(&union.TenantID, tenantID)
	union.LastUpdate = time.Now()
	// The published union snapshot carries this instance's derived view of
	// the aggregates; receivers re-derive from instances and never adopt it.
	sm.deriveUnionStatsLocked(internalName, union)

	streamPayload, streamMarshalErr := json.Marshal(union)
	instPayload, instMarshalErr := json.Marshal(inst)
	sm.mu.Unlock()
	if !streamPayloadsMarshaled(internalName, nodeID, streamMarshalErr, instMarshalErr) {
		return
	}

	sm.persistStreamWriteThrough(internalName, streamPayload)
	sm.persistStreamInstanceWriteThrough(internalName, nodeID, instPayload)
}

// streamPayloadsMarshaled reports whether a stream's union and instance
// snapshots both serialized. A failed one is logged and nothing is persisted,
// so Redis and the peers never receive a null snapshot.
func streamPayloadsMarshaled(internalName, nodeID string, streamErr, instErr error) bool {
	err := errors.Join(streamErr, instErr)
	if err == nil {
		return true
	}
	if stateLogger != nil {
		stateLogger.WithError(err).WithFields(map[string]any{"stream": internalName, "node_id": nodeID}).Error("Failed to serialize stream state; not persisting it")
	}
	return false
}

func saturatingAddBandwidth(current, delta uint64) uint64 {
	if ^uint64(0)-current < delta {
		return ^uint64(0)
	}
	return current + delta
}

func (sm *StreamStateManager) UpdateTrackList(internalName, nodeID, tenantID, trackListJSON string, tracks ...*ipcpb.StreamTrack) {
	sm.mu.Lock()
	union := sm.streams[internalName]
	if union == nil {
		union = &StreamState{InternalName: internalName, StreamName: internalName}
		sm.streams[internalName] = union
	}
	applyIdentity(&union.TenantID, tenantID)
	union.LastTrackList = trackListJSON
	union.LastUpdate = time.Now()
	if sm.streamInstances[internalName] == nil {
		sm.streamInstances[internalName] = make(map[string]*StreamInstanceState)
	}
	inst := sm.streamInstances[internalName][nodeID]
	if inst == nil {
		inst = &StreamInstanceState{NodeID: nodeID}
		sm.streamInstances[internalName][nodeID] = inst
	}
	applyIdentity(&inst.TenantID, tenantID)
	inst.LastTrackList = trackListJSON
	// Mist sends the complete list on every change, so an empty one is a list.
	inst.Tracks = playbackTrackInventory(tracks)
	inst.LastUpdate = time.Now()
	sm.deriveTracksLocked(internalName, union)

	streamPayload, streamMarshalErr := json.Marshal(union)
	instPayload, instMarshalErr := json.Marshal(inst)
	sm.mu.Unlock()
	if !streamPayloadsMarshaled(internalName, nodeID, streamMarshalErr, instMarshalErr) {
		return
	}

	sm.persistStreamWriteThrough(internalName, streamPayload)
	sm.persistStreamInstanceWriteThrough(internalName, nodeID, instPayload)
}

// SetStreamPlaybackID sets the playback_id on an existing stream for federation advertisement.
func (sm *StreamStateManager) SetStreamPlaybackID(internalName, playbackID string) {
	if playbackID == "" {
		return
	}
	sm.mu.Lock()
	defer sm.mu.Unlock()
	if ss := sm.streams[internalName]; ss != nil {
		ss.PlaybackID = playbackID
	}
}

// SetStreamStreamID sets the stream_id (UUID) on an existing stream for thumbnail S3 keying.
func (sm *StreamStateManager) SetStreamStreamID(internalName, streamID string) {
	if streamID == "" {
		return
	}
	sm.mu.Lock()
	defer sm.mu.Unlock()
	if ss := sm.streams[internalName]; ss != nil {
		ss.StreamID = streamID
	}
}

func (sm *StreamStateManager) SetOffline(internalName, nodeID string) {
	_ = sm.SetOfflineContext(context.Background(), internalName, nodeID) //nolint:errcheck // non-effect path logs internally
}

// SetOfflineContext applies the in-memory transition and persists both Redis snapshots and their
// changelog entries with caller-owned cancellation. The durable offline worker uses this form so
// no write-through operation can outlive its advisory-lock transaction.
func (sm *StreamStateManager) SetOfflineForRuntime(internalName, nodeID, runtime string) {
	if err := sm.setOfflineRuntimeContext(context.Background(), internalName, nodeID, runtime); err != nil && stateLogger != nil {
		stateLogger.WithError(err).WithField("internal_name", internalName).WithField("node_id", nodeID).Warn("Failed to persist isolated runtime offline state")
	}
}
func (sm *StreamStateManager) SetOfflineContext(ctx context.Context, internalName, nodeID string) error {
	return sm.setOfflineRuntimeContext(ctx, internalName, nodeID)
}
func (sm *StreamStateManager) setOfflineRuntimeContext(ctx context.Context, internalName, nodeID string, runtime ...string) error {
	staleCutoff := time.Now().Add(-sm.getStaleThreshold())
	sm.mu.Lock()
	if len(runtime) > 0 && !runtimeObservationMatches(sm.streamInstances[internalName][nodeID], runtime[0]) {
		sm.mu.Unlock()
		return nil
	}
	union := sm.streams[internalName]
	if union == nil {
		union = &StreamState{InternalName: internalName, StreamName: internalName}
		sm.streams[internalName] = union
	}
	if sm.streamInstances[internalName] == nil {
		sm.streamInstances[internalName] = make(map[string]*StreamInstanceState)
	}
	inst := sm.streamInstances[internalName][nodeID]
	if inst == nil {
		inst = &StreamInstanceState{NodeID: nodeID}
		sm.streamInstances[internalName][nodeID] = inst
	}
	now := time.Now()
	inst.Status = "offline"
	inst.BufferState = "EMPTY"
	inst.Playable = false
	inst.Tracks = nil
	inst.ProcessObservation = nil
	inst.BufferObservation = nil
	// Zero presence counters: the balancer and union derivation read
	// Inputs/connections straight off instances without checking Status,
	// so a dead node with stale Inputs>0 would stay source-eligible.
	// Bytes counters are cumulative session totals and stay.
	inst.Inputs = 0
	inst.TotalConnections = 0
	inst.Viewers = 0
	sm.clearAudienceStreamLocked(nodeID, internalName)
	inst.LastUpdate = now

	// The union goes offline only when no other node still actively
	// carries the stream — one edge dropping a replicated/migrating
	// stream must not flap the stream-wide status.
	otherActive := false
	for otherNodeID, other := range sm.streamInstances[internalName] {
		if otherNodeID == nodeID || other == nil {
			continue
		}
		if other.Status != "offline" && other.Inputs > 0 && other.LastUpdate.After(staleCutoff) {
			otherActive = true
			break
		}
	}
	if !otherActive {
		union.Status = "offline"
		union.BufferState = "EMPTY"
	}
	union.Playable = sm.anyPlayableInstanceLocked(internalName)
	union.LastUpdate = now
	sm.deriveUnionStatsLocked(internalName, union)
	streamPayload, streamMarshalErr := json.Marshal(union)
	instPayload, instMarshalErr := json.Marshal(inst)
	sm.mu.Unlock()
	if marshalErr := errors.Join(streamMarshalErr, instMarshalErr); marshalErr != nil {
		return marshalErr
	}

	streamErr := sm.persistStreamWriteThroughContext(ctx, internalName, streamPayload)
	instanceErr := sm.persistStreamInstanceWriteThroughContext(ctx, internalName, nodeID, instPayload)
	return errors.Join(streamErr, instanceErr)
}

// SetStreamInstanceInputs forces the per-node Inputs counter for an
// internal stream. The balancer's source-selection check at
// balancer.go's rateNodeWithReason rejects any node with Inputs==0, so
// admission/drain need to mark presence/absence immediately rather
// than wait for the next STREAM_BUFFER event or poll tick. Callers:
//
//   - admit-side: set inputs=1 on the new owner when ProjectSource
//     projects the DB winner, so the balancer can pick that node before its first
//     STREAM_BUFFER event arrives at Foghorn.
//   - drain-side: set inputs=0 on the old owner when a takeover drain
//     is dispatched, so the balancer stops sending viewers to the
//     node whose buffer is being nuked.
//
// Narrow setter (does not clobber TotalConnections / BytesUp / BytesDown
// the way UpdateNodeStats does, which is fed from Mist telemetry).
func (sm *StreamStateManager) SetStreamInstanceInputs(internalName, nodeID string, inputs int) {
	if strings.TrimSpace(internalName) == "" || strings.TrimSpace(nodeID) == "" {
		return
	}
	sm.mu.Lock()
	if sm.streamInstances[internalName] == nil {
		sm.streamInstances[internalName] = make(map[string]*StreamInstanceState)
	}
	inst := sm.streamInstances[internalName][nodeID]
	if inst == nil {
		inst = &StreamInstanceState{NodeID: nodeID}
		sm.streamInstances[internalName][nodeID] = inst
	}
	inst.Inputs = inputs
	inst.LastUpdate = time.Now()
	instPayload, marshalErr := json.Marshal(inst)
	sm.mu.Unlock()
	if marshalErr != nil {
		return
	}

	sm.persistStreamInstanceWriteThrough(internalName, nodeID, instPayload)
}

// UpdateNodeStats records one node's Mist-reported stats for a stream. The
// total/inputs/up/down values are per-node observations and are written to the
// per-node instance only; the union aggregates are re-derived by summing
// instances (writing them here directly was last-write-wins across conn-owner
// instances).
func (sm *StreamStateManager) UpdateNodeStats(internalName, nodeID string, total, inputs int, up, down int64, replicated bool) {
	sm.updateNodeStats(internalName, nodeID, total, inputs, up, down, replicated, false)
}

// ObserveNodeSnapshotStream applies a stream listed in a node lifecycle
// snapshot and records that snapshot's presence for ReconcileNodeStreamPresence.
func (sm *StreamStateManager) ObserveNodeSnapshotStream(internalName, nodeID string, total, inputs int, up, down int64, replicated bool) {
	sm.updateNodeStats(internalName, nodeID, total, inputs, up, down, replicated, true)
}

func (sm *StreamStateManager) updateNodeStats(internalName, nodeID string, total, inputs int, up, down int64, replicated, snapshot bool, runtime ...string) {
	sm.mu.Lock()
	if len(runtime) > 0 && !runtimeObservationMatches(sm.streamInstances[internalName][nodeID], runtime[0]) {
		sm.mu.Unlock()
		return
	}
	if len(runtime) > 0 {
		if binding, bound := streamident.ParseRuntimeBinding(runtime[0]); bound && binding.InternalName == internalName {
			// A previous inbound pull can leave a logical-stream replication hint
			// behind. The current fenced runtime fixes this physical buffer's role.
			replicated = binding.Role == streamident.RuntimeRelay
		}
	}
	now := time.Now()
	if sm.streamInstances[internalName] == nil {
		sm.streamInstances[internalName] = make(map[string]*StreamInstanceState)
	}
	inst := sm.streamInstances[internalName][nodeID]
	if inst == nil {
		inst = &StreamInstanceState{NodeID: nodeID}
		sm.streamInstances[internalName][nodeID] = inst
	}
	if inputs > 0 {
		inst.Status = "live"
	}
	inst.TotalConnections = total
	inst.Inputs = inputs
	inst.BytesUp = up
	inst.BytesDown = down
	inst.Replicated = replicated
	inst.LastUpdate = now
	if snapshot {
		inst.SnapshotPresentAt = now
	}

	union := sm.streams[internalName]
	if union == nil {
		union = &StreamState{InternalName: internalName, StreamName: internalName}
		sm.streams[internalName] = union
	}
	if inputs > 0 {
		if union.StartedAt == nil || union.Status != "live" {
			union.StartedAt = &now
		}
		union.Status = "live"
	}
	union.LastUpdate = now
	sm.deriveUnionStatsLocked(internalName, union)
	streamPayload, streamMarshalErr := json.Marshal(union)
	instPayload, instMarshalErr := json.Marshal(inst)
	sm.mu.Unlock()
	if marshalErr := errors.Join(streamMarshalErr, instMarshalErr); marshalErr != nil {
		if stateLogger != nil {
			stateLogger.WithError(marshalErr).WithField("stream", internalName).Warn("Failed to encode stream stats for redis")
		}
		return
	}

	sm.persistStreamWriteThrough(internalName, streamPayload)
	sm.persistStreamInstanceWriteThrough(internalName, nodeID, instPayload)
}

// AbsentNodeStream is a stream instance a node lifecycle snapshot no longer
// lists. SnapshotPresentAt is the last snapshot that did list it; zero when
// no snapshot ever did (the instance came from viewer or trigger bookkeeping).
type AbsentNodeStream struct {
	InternalName      string
	SnapshotPresentAt time.Time
}

// ReconcileNodeStreamPresence clears per-node stream instances that are
// absent from Helmsman's current Mist stream snapshot. It returns every absent
// instance it cleared, and every absent instance an earlier snapshot listed
// even when it was already offline, so the caller can release what the node
// stopped carrying on each snapshot that does not list it.
func (sm *StreamStateManager) ReconcileNodeStreamPresence(nodeID string, observed map[string]struct{}) []AbsentNodeStream {
	nodeID = strings.TrimSpace(nodeID)
	if nodeID == "" {
		return nil
	}

	type streamWrite struct {
		internalName string
		payload      []byte
	}
	type instanceWrite struct {
		internalName string
		payload      []byte
	}

	now := time.Now()
	var cleared []AbsentNodeStream
	var streamWrites []streamWrite
	var instanceWrites []instanceWrite

	sm.mu.Lock()
	for internalName, instances := range sm.streamInstances {
		if _, ok := observed[internalName]; ok {
			continue
		}
		inst := instances[nodeID]
		if inst == nil {
			continue
		}
		inst.Viewers = 0
		sm.clearAudienceStreamLocked(nodeID, internalName)
		if inst.Inputs == 0 && inst.TotalConnections == 0 && inst.Status == "offline" && !inst.Replicated {
			// Trigger bookkeeping (node-local STREAM_END, a lifecycle report
			// Mist does not flag as replicated) can settle the instance before
			// the snapshot that drops it; the node's own listing is still what
			// tells the caller that a copy it carried went away.
			if !inst.SnapshotPresentAt.IsZero() {
				cleared = append(cleared, AbsentNodeStream{InternalName: internalName, SnapshotPresentAt: inst.SnapshotPresentAt})
			}
			continue
		}

		inst.Inputs = 0
		inst.TotalConnections = 0
		inst.Status = "offline"
		inst.BufferState = "EMPTY"
		inst.Playable = false
		inst.Tracks = nil
		inst.ProcessObservation = nil
		inst.BufferObservation = nil
		inst.Replicated = false
		inst.LastUpdate = now
		if payload, err := json.Marshal(inst); err == nil {
			instanceWrites = append(instanceWrites, instanceWrite{internalName: internalName, payload: payload})
		}

		union := sm.streams[internalName]
		if union != nil {
			sm.deriveUnionStatsLocked(internalName, union)
			if union.Inputs == 0 {
				union.Status = "offline"
				union.BufferState = "EMPTY"
			}
			union.Playable = sm.anyPlayableInstanceLocked(internalName)
			union.LastUpdate = now
			if payload, err := json.Marshal(union); err == nil {
				streamWrites = append(streamWrites, streamWrite{internalName: internalName, payload: payload})
			}
		}

		cleared = append(cleared, AbsentNodeStream{InternalName: internalName, SnapshotPresentAt: inst.SnapshotPresentAt})
	}
	sm.mu.Unlock()

	for _, w := range streamWrites {
		sm.persistStreamWriteThrough(w.internalName, w.payload)
	}
	for _, w := range instanceWrites {
		sm.persistStreamInstanceWriteThrough(w.internalName, nodeID, w.payload)
	}
	return cleared
}

// UpdateStreamInstanceInfo merges arbitrary info into the per-node instance RawDetails. Work that no
// node carries, such as a clip cut from a stored chapter, has no instance to describe.
func (sm *StreamStateManager) UpdateStreamInstanceInfo(internalName, nodeID string, info map[string]any) {
	if strings.TrimSpace(internalName) == "" || strings.TrimSpace(nodeID) == "" {
		return
	}
	sm.mu.Lock()
	if sm.streamInstances[internalName] == nil {
		sm.streamInstances[internalName] = make(map[string]*StreamInstanceState)
	}
	inst := sm.streamInstances[internalName][nodeID]
	if inst == nil {
		inst = &StreamInstanceState{NodeID: nodeID}
		sm.streamInstances[internalName][nodeID] = inst
	}
	candidate := *inst
	candidate.RawDetails = maps.Clone(inst.RawDetails)
	if candidate.RawDetails == nil {
		candidate.RawDetails = make(map[string]any)
	}
	maps.Copy(candidate.RawDetails, info)
	candidate.LastUpdate = time.Now()
	instPayload, err := json.Marshal(&candidate)
	if err != nil {
		sm.mu.Unlock()
		if stateLogger != nil {
			stateLogger.WithError(err).WithFields(map[string]any{"stream": internalName, "node_id": nodeID}).Warn("Rejected unserializable stream instance info")
		}
		return
	}
	*inst = candidate
	sm.mu.Unlock()

	sm.persistStreamInstanceWriteThrough(internalName, nodeID, instPayload)
}

// NodeIDByClientIP looks up the registered node whose advertised
// BaseURL host matches the given client IP. Returns "" when no match
// is found.
//
// Used by /source (HTTP) to identify the calling Mist node from its
// request IP so the origin-pull handshake's NotifyOriginPull /
// MarkReplicating can target the actual puller. /source is called BY
// the puller (unlike gRPC viewer routing where Foghorn picks the
// puller via the load balancer).
//
// Matching is tolerant: tries exact host==IP first (covers deployments
// that publish raw IPs in BaseURL), then the addresses the host resolved
// to (nodeHostAddrs). An unspecified client address names no node.
func (sm *StreamStateManager) NodeIDByClientIP(clientIP string) string {
	clientIP = strings.TrimSpace(clientIP)
	if clientIP == "" {
		return ""
	}
	parsed := net.ParseIP(clientIP)
	if parsed == nil || parsed.IsUnspecified() {
		return ""
	}
	sm.mu.RLock()
	nodes := make(map[string]string, len(sm.nodes))
	for id, n := range sm.nodes {
		if n != nil && n.BaseURL != "" {
			nodes[id] = n.BaseURL
		}
	}
	sm.mu.RUnlock()

	// Pass 1: literal host match. Handles BaseURL forms like
	// https://10.0.0.4:18007 or https://[fe80::1]:18007.
	for id, baseURL := range nodes {
		host := hostFromBaseURL(baseURL)
		if host == "" {
			continue
		}
		if ip := net.ParseIP(host); ip != nil && ip.Equal(parsed) {
			return id
		}
	}
	// Pass 2: FQDN BaseURLs, from addresses already resolved. This runs on
	// the Livepeer auth and viewer request paths, so a match must not wait on
	// DNS: an uncached or slow lookup used to exhaust the request's budget
	// and misreport a known node as unknown.
	var unresolved []string
	for id, baseURL := range nodes {
		host := hostFromBaseURL(baseURL)
		if host == "" || net.ParseIP(host) != nil {
			continue
		}
		addrs, fresh := nodeHostAddrs.cached(host)
		if addrMatches(addrs, parsed) {
			return id
		}
		if !fresh {
			unresolved = append(unresolved, id)
		}
	}
	// Pass 3: resolve the hosts with no fresh answer, each bounded on its own.
	for _, id := range unresolved {
		if addrMatches(nodeHostAddrs.resolve(hostFromBaseURL(nodes[id])), parsed) {
			return id
		}
	}
	return ""
}

func hostFromBaseURL(baseURL string) string {
	u, err := neturl.Parse(baseURL)
	if err != nil || u.Host == "" {
		return ""
	}
	host := u.Hostname()
	return host
}

// AliveNodeIDs returns IDs of nodes with a recent heartbeat within the given threshold.
// Used by edge health sync to report alive nodes to Quartermaster.
func (sm *StreamStateManager) AliveNodeIDs(staleThreshold time.Duration) []string {
	return sm.recentNodeIDs(staleThreshold, true)
}

// ConnectedNodeIDs retains nodes whose control heartbeat is fresh even while Mist is unhealthy.
func (sm *StreamStateManager) ConnectedNodeIDs(staleThreshold time.Duration) []string {
	return sm.recentNodeIDs(staleThreshold, false)
}

func (sm *StreamStateManager) recentNodeIDs(staleThreshold time.Duration, requireHealthy bool) []string {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	cutoff := time.Now().Add(-staleThreshold)
	var ids []string
	for id, n := range sm.nodes {
		if n.LastHeartbeat.After(cutoff) && (!requireHealthy || n.IsHealthy) {
			ids = append(ids, id)
		}
	}
	return ids
}

// TouchNode updates only health + last update time without overwriting identity fields.
func (sm *StreamStateManager) TouchNode(nodeID string, isHealthy bool) {
	sm.mu.Lock()
	delete(sm.evictedNodes, nodeID)

	n := sm.nodes[nodeID]
	if n == nil {
		n = newNodeState(nodeID)
		sm.nodes[nodeID] = n
	}
	recovered := isHealthy && (!n.IsHealthy || n.LastHeartbeat.IsZero())
	n.IsHealthy = isHealthy
	n.IsStale = false
	// Deliberately does NOT disarm the announced-restart window: the dying
	// helmsman's heartbeat ticker and lifecycle poller keep sending during
	// its post-announce drain, so a healthy touch can arrive between the
	// announce and the disconnect. Only a re-register (control Register
	// path) or finalization disarms the window.
	now := time.Now()
	n.LastUpdate = now
	n.LastHeartbeat = now
	n.DisconnectedAt = time.Time{}
	nodePayload, err := json.Marshal(n)
	sm.mu.Unlock()

	if err == nil {
		sm.persistNodeWriteThrough(nodeID, nodePayload)
	}
	sm.MarkNodeDNSChanged(nodeID)
	if recovered {
		sm.processingCapacityChanged(nodeID)
	}
}

// SetProbeVerified marks whether Foghorn has verified the node's HTTPS endpoint.
func (sm *StreamStateManager) SetProbeVerified(nodeID string, verified bool) {
	sm.mu.Lock()
	if _, evicted := sm.evictedNodes[nodeID]; evicted {
		sm.mu.Unlock()
		return
	}
	n := sm.nodes[nodeID]
	if n == nil {
		n = newNodeState(nodeID)
		sm.nodes[nodeID] = n
	}
	n.ProbeVerified = verified
	nodePayload, err := json.Marshal(n)
	sm.mu.Unlock()
	if err != nil {
		return
	}

	sm.persistNodeWriteThrough(nodeID, nodePayload)
}

// SetNodeInfo updates per-node info for a node whose sidecar sends no typed
// playback format catalog.
func (sm *StreamStateManager) SetNodeInfo(nodeID, baseURL string, isHealthy bool, lat, lon *float64, location string, outputsRaw string, outputs map[string]any) {
	sm.SetNodeInfoWithPlaybackFormats(nodeID, baseURL, isHealthy, lat, lon, location, outputsRaw, outputs, nil)
}

// SetNodeInfoWithPlaybackFormats updates per-node info. formats is the
// sidecar's typed catalog, nil when it sent none; the node's catalog is
// replaced whenever its outputs are.
func (sm *StreamStateManager) SetNodeInfoWithPlaybackFormats(nodeID, baseURL string, isHealthy bool, lat, lon *float64, location string, outputsRaw string, outputs map[string]any, formats *commonpb.PlaybackFormatCatalog) {
	formatsJSON := playbackFormatsJSON(formats)
	sm.mu.Lock()
	delete(sm.evictedNodes, nodeID)
	n := sm.nodes[nodeID]
	isNew := false
	if n == nil {
		n = newNodeState(nodeID)
		sm.nodes[nodeID] = n
		isNew = true
	}
	if n.BaseURL != baseURL {
		// HOST templates are evidence for the reported address, not a new host.
		n.OutputsObservedAt = time.Time{}
	}
	n.BaseURL = baseURL
	n.IsHealthy = isHealthy
	if isNew && n.LastHeartbeat.IsZero() {
		n.IsStale = true
	}
	n.Latitude = lat
	n.Longitude = lon
	n.Location = location

	// Handle outputs parsing
	outputsUpdated := false
	if outputs != nil {
		n.Outputs = cloneJSONMap(outputs)
		n.OutputsObservedAt = time.Now()
		outputsUpdated = true
	} else if outputsRaw != "" {
		// Try to parse raw JSON if map not provided (e.g. rehydration)
		var parsed map[string]any
		if err := json.Unmarshal([]byte(outputsRaw), &parsed); err == nil {
			n.Outputs = parsed
			n.OutputsObservedAt = time.Now()
			outputsUpdated = true
		}
	}
	if outputsUpdated || formats != nil {
		n.PlaybackFormats = mist.NodePlaybackFormats(formats, n.Outputs)
		n.PlaybackFormatsJSON = formatsJSON
	}

	if outputsRaw != "" {
		n.OutputsRaw = outputsRaw
	}
	n.LastUpdate = time.Now()
	nodePayload := marshalNodeState(n)
	sm.mu.Unlock()

	sm.persistNodeWriteThrough(nodeID, nodePayload)
	sm.MarkNodeDNSChanged(nodeID)
}

// mergeRehydratedNode imports the durable node_outputs fields without treating
// a repository row as a heartbeat. Existing liveness, geo, identity and
// LastUpdate remain owned by authenticated lifecycle reports and disconnect
// handling; a newly discovered row uses its durable age only for stale eviction.
func (sm *StreamStateManager) mergeRehydratedNode(record NodeRecord) {
	sm.mu.Lock()
	if _, evicted := sm.evictedNodes[record.NodeID]; evicted {
		// Repository freshness is not proof that the node returned: an
		// in-flight pre-eviction write can recreate node_outputs after the
		// delete. Only an authenticated lifecycle/register path clears this
		// process-local fence.
		sm.mu.Unlock()
		return
	}
	n := sm.nodes[record.NodeID]
	newlyDiscovered := n == nil
	baseURLChanged := n != nil && n.BaseURL != record.BaseURL
	if n == nil {
		n = newNodeState(record.NodeID)
		n.IsHealthy = false
		n.IsStale = true
		n.ProbeVerified = false
		n.LastUpdate = record.LastUpdated
		sm.nodes[record.NodeID] = n
	}
	n.BaseURL = record.BaseURL
	if baseURLChanged {
		n.OutputsObservedAt = time.Time{}
	}
	// A live node's listeners are owned by its lifecycle reports (local or
	// replicated with their observation time). Importing the repository row
	// would erase that time and make placement treat a connected node as
	// stale until its next report.
	liveObservation := !n.IsStale && !n.OutputsObservedAt.IsZero()
	if record.OutputsJSON != "" && !liveObservation {
		var outputs map[string]any
		if err := json.Unmarshal([]byte(record.OutputsJSON), &outputs); err == nil {
			n.Outputs = outputs
			n.OutputsRaw = record.OutputsJSON
			n.PlaybackFormats, n.PlaybackFormatsJSON = PersistedPlaybackFormats(record.PlaybackFormatsJSON, outputs)
			// Repository data carries no authenticated listener observation time.
			n.OutputsObservedAt = time.Time{}
		}
	}
	sm.mu.Unlock()
	if !newlyDiscovered && baseURLChanged {
		sm.MarkNodeDNSChanged(record.NodeID)
	}
}

// NodeMetrics is the runtime observation of utilization and capabilities.
type NodeMetrics struct {
	CPU                  float64
	RAMMax               float64
	RAMCurrent           float64
	UpSpeed              float64
	DownSpeed            float64
	BWLimit              float64
	CapIngest            bool
	CapEdge              bool
	CapStorage           bool
	CapProcessing        bool
	Roles                []string
	StorageCapacityBytes uint64
	StorageUsedBytes     uint64
	ProcessingClasses    map[string]ClassCapacity
}

func (sm *StreamStateManager) UpdateNodeMetrics(nodeID string, metrics NodeMetrics) {
	sm.updateNodeMetrics(nodeID, metrics, 0, nil)
}

func (sm *StreamStateManager) updateNodeMetrics(nodeID string, metrics NodeMetrics, yieldingUp float64, processingBudget *uint64) {
	sm.mu.Lock()
	if _, evicted := sm.evictedNodes[nodeID]; evicted {
		sm.mu.Unlock()
		return
	}
	n := sm.nodes[nodeID]
	if n == nil {
		n = newNodeState(nodeID)
		sm.nodes[nodeID] = n
	}

	capacityAvailable := (!n.CapProcessing && metrics.CapProcessing) ||
		processingClassesFreed(n.processingHost(), n.ProcessingClasses, newProcessingHost(n.CPUCores, metrics.RAMMax), metrics.ProcessingClasses)
	if processingBudget != nil && (n.ProcessingMemoryBudgetBytes == nil || *n.ProcessingMemoryBudgetBytes != *processingBudget) {
		capacityAvailable = capacityAvailable || n.ProcessingMemoryBudgetBytes == nil || *processingBudget > *n.ProcessingMemoryBudgetBytes
		value := *processingBudget
		n.ProcessingMemoryBudgetBytes = &value
	}
	n.CPU = metrics.CPU
	n.RAMMax = metrics.RAMMax
	n.RAMCurrent = metrics.RAMCurrent
	n.UpSpeed = metrics.UpSpeed
	n.YieldingUpSpeed = yieldingUp
	n.DownSpeed = metrics.DownSpeed
	if n.Capacity == nil {
		n.BWLimit = metrics.BWLimit
	} else {
		n.BWLimit = float64(n.Capacity.GetEgressBudgetBytesPerSec())
	}
	n.CapIngest = metrics.CapIngest
	n.CapEdge = metrics.CapEdge
	n.CapStorage = metrics.CapStorage
	n.CapProcessing = metrics.CapProcessing
	n.Roles = append([]string(nil), metrics.Roles...)
	n.StorageCapacityBytes = metrics.StorageCapacityBytes
	n.StorageUsedBytes = metrics.StorageUsedBytes
	n.ProcessingClasses = metrics.ProcessingClasses
	n.LastUpdate = time.Now()
	n.MetricsObservedAt = n.LastUpdate

	// Recompute cached scores
	sm.recomputeNodeScoresLocked(n)
	nodePayload := marshalNodeState(n)
	sm.mu.Unlock()

	sm.persistNodeWriteThrough(nodeID, nodePayload)
	sm.MarkNodeDNSChanged(nodeID)
	if capacityAvailable {
		sm.processingCapacityChanged(nodeID)
	}
}

// UpdateNodeDiskUsage updates the disk usage statistics for a node
func (sm *StreamStateManager) UpdateNodeDiskUsage(nodeID string, diskTotal, diskUsed uint64) {
	sm.mu.Lock()
	if _, evicted := sm.evictedNodes[nodeID]; evicted {
		sm.mu.Unlock()
		return
	}

	n := sm.nodes[nodeID]
	if n == nil {
		n = newNodeState(nodeID)
		sm.nodes[nodeID] = n
	}

	n.DiskTotalBytes = diskTotal
	n.DiskUsedBytes = diskUsed
	n.LastUpdate = time.Now()

	nodePayload, err := json.Marshal(n)
	sm.mu.Unlock()
	if err != nil {
		logging.NewLogger().WithError(err).WithField("node_id", nodeID).Warn("Could not serialize node disk usage")
		return
	}

	sm.persistNodeWriteThrough(nodeID, nodePayload)
}

// setNodeDiskUsageForLifecycle updates disk fields before UpdateNodeMetrics
// serializes the lifecycle snapshot. It deliberately performs no Redis write
// or changelog publish of its own.
func (sm *StreamStateManager) setNodeDiskUsageForLifecycle(nodeID string, diskTotal, diskUsed uint64) {
	sm.mu.Lock()
	if _, evicted := sm.evictedNodes[nodeID]; evicted {
		sm.mu.Unlock()
		return
	}
	n := sm.nodes[nodeID]
	if n == nil {
		n = newNodeState(nodeID)
		sm.nodes[nodeID] = n
	}
	n.DiskTotalBytes = diskTotal
	n.DiskUsedBytes = diskUsed
	sm.mu.Unlock()
}

// MarkNodeDisconnected immediately flags a node as unhealthy/stale after disconnect.
func (sm *StreamStateManager) MarkNodeDisconnected(nodeID string) {
	sm.mu.Lock()

	n := sm.nodes[nodeID]
	if n == nil {
		sm.mu.Unlock()
		return
	}
	n.IsHealthy = false
	n.IsStale = true
	// Keep the disconnected state sticky until a new heartbeat arrives.
	if n.DisconnectedAt.IsZero() {
		n.DisconnectedAt = time.Now()
	}
	n.LastHeartbeat = time.Time{}
	n.LastUpdate = time.Now()
	nodePayload := marshalNodeState(n)
	sm.mu.Unlock()

	sm.persistNodeWriteThrough(nodeID, nodePayload)
	sm.MarkNodeDNSChanged(nodeID)
}

func (sm *StreamStateManager) SetNodeOperationalMode(ctx context.Context, nodeID string, mode NodeOperationalMode, setBy string) error {
	normalized, err := normalizeNodeOperationalMode(mode)
	if err != nil {
		return err
	}

	// Persist first so we don't change in-memory balancing behavior unless the DB write succeeds.
	var version int64
	if sm.nodeRepo != nil {
		saved, err := sm.nodeRepo.UpsertNodeMaintenance(ctx, nodeID, normalized, setBy)
		if err != nil {
			return err
		}
		version = saved
	}
	sm.recordNodeMode(nodeID, normalized, setBy, version)
	return nil
}

// SetNodeOperationalModeForUpdateFlow sets a mode the edge update flow chose,
// only over the mode version this replica holds and only over a mode setBy
// set or the normal mode, so it never replaces an operator's or a newer mode.
// It reports whether the mode was set.
func (sm *StreamStateManager) SetNodeOperationalModeForUpdateFlow(ctx context.Context, nodeID string, mode NodeOperationalMode, setBy string) (bool, error) {
	normalized, err := normalizeNodeOperationalMode(mode)
	if err != nil {
		return false, err
	}
	sm.mu.RLock()
	var read int64
	held, heldBy := NodeModeNormal, setBy
	if n := sm.nodes[nodeID]; n != nil {
		read = n.OperationalModeVersion
		if n.OperationalMode != "" {
			held, heldBy = n.OperationalMode, n.OperationalModeSetBy
		}
	}
	sm.mu.RUnlock()
	var version int64
	if sm.nodeRepo != nil {
		saved, ok, err := sm.nodeRepo.SetNodeMaintenanceIfOwned(ctx, nodeID, normalized, setBy, read)
		if err != nil || !ok {
			return false, err
		}
		version = saved
	} else if held != NodeModeNormal && heldBy != setBy {
		return false, nil
	}
	sm.recordNodeMode(nodeID, normalized, setBy, version)
	return true, nil
}

// applyNodeModeLocked sets the node's mode when version is higher than the one
// it holds. Version 0 is a write of a replica that keeps no versions and
// applies as before. It reports whether the mode was set.
func applyNodeModeLocked(n *NodeState, mode NodeOperationalMode, setBy string, version int64) bool {
	if version > 0 && version <= n.OperationalModeVersion {
		return false
	}
	n.OperationalMode = mode
	n.OperationalModeSetBy = setBy
	if version > 0 {
		n.OperationalModeVersion = version
	}
	return true
}

// recordNodeMode applies a saved mode at its version to memory, Redis and the
// node snapshot. Without a database the next version is counted here.
func (sm *StreamStateManager) recordNodeMode(nodeID string, mode NodeOperationalMode, setBy string, version int64) {
	now := time.Now()
	sm.mu.Lock()
	n := sm.nodes[nodeID]
	if n == nil {
		n = newNodeState(nodeID)
		sm.nodes[nodeID] = n
	}
	if version == 0 {
		version = n.OperationalModeVersion + 1
	}
	wasMode := n.OperationalMode
	if !applyNodeModeLocked(n, mode, setBy, version) {
		// A peer's newer mode arrived first; it is already in memory and Redis.
		sm.mu.Unlock()
		return
	}
	n.LastUpdate = now
	nodePayload := marshalNodeState(n)
	modePayload, modeMarshalErr := json.Marshal(nodeModeRecord{NodeID: nodeID, Mode: mode, SetBy: setBy, SetAt: now, Version: version})
	sm.mu.Unlock()

	// Dedicated entity is authoritative for replicas; the node snapshot still
	// carries the mode so not-yet-upgraded peers converge during a rolling
	// deploy (they ignore the unknown node_mode entity).
	if modeMarshalErr == nil {
		sm.persistNodeModeWriteThrough(nodeID, modePayload, version)
	}
	sm.persistNodeWriteThrough(nodeID, nodePayload)
	if mode == NodeModeNormal && wasMode != mode {
		sm.processingCapacityChanged(nodeID)
	}
}

func (sm *StreamStateManager) GetNodeOperationalMode(nodeID string) NodeOperationalMode {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	if node := sm.nodes[nodeID]; node != nil && node.OperationalMode != "" {
		return node.OperationalMode
	}
	return NodeModeNormal
}

func (sm *StreamStateManager) GetNodeActiveViewers(nodeID string) int {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	total := 0
	for streamName := range sm.nodeStreamCounts[nodeID].snapshot.Streams {
		total += sm.audienceViewersLocked(nodeID, streamName)
	}
	return total
}

func (sm *StreamStateManager) GetNodeActiveStreams(nodeID string) int {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	total := 0
	for _, nodes := range sm.streamInstances {
		if inst := nodes[nodeID]; inst != nil && inst.TotalConnections > 0 {
			total++
		}
	}
	return total
}

// ClusterLoad returns a 0–100 percent capacity pressure signal across healthy,
// non-stale nodes in the given cluster. The signal is max(avg_cpu_pct,
// uplink_utilization_pct) — whichever resource is more constrained governs
// the decision. Returns (0, 0) when no nodes report metrics, which callers
// must treat as "no signal" rather than "idle." Used by Foghorn admission to
// decide whether to gate free-tier over-allowance ingest.
//
// Bandwidth utilization is sum(observed + reserved egress) / sum(budget) across nodes that
// declare a non-zero BWLimit. Nodes without BWLimit contribute only to the
// CPU average. If no node declares BWLimit, the bandwidth term is treated as
// zero (CPU alone gates the decision).
func (sm *StreamStateManager) ClusterLoad(clusterID string) (loadPercent float64, sampleCount int) {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	var cpuSum, upSum, bwSum float64
	for _, n := range sm.nodes {
		if n == nil || n.ClusterID != clusterID {
			continue
		}
		if !n.IsHealthy || n.IsStale {
			continue
		}
		cpuSum += n.CPU
		if n.BWLimit > 0 {
			upSum += float64(n.EgressLink().Committed())
			bwSum += float64(n.EgressLink().Budget)
		}
		sampleCount++
	}
	if sampleCount == 0 {
		return 0, 0
	}
	avgCPU := cpuSum / float64(sampleCount)
	bwPercent := 0.0
	if bwSum > 0 {
		bwPercent = (upSum / bwSum) * 100
	}
	if bwPercent > avgCPU {
		return bwPercent, sampleCount
	}
	return avgCPU, sampleCount
}

// SetNodeGPUInfo updates GPU information for a node
func (sm *StreamStateManager) SetNodeGPUInfo(nodeID string, gpuVendor string, gpuCount int, gpuMemMB int, gpuCC string) {
	sm.mu.Lock()

	n := sm.nodes[nodeID]
	if n == nil {
		n = newNodeState(nodeID)
		sm.nodes[nodeID] = n
	}

	n.GPUVendor = gpuVendor
	n.GPUCount = gpuCount
	n.GPUMemMB = gpuMemMB
	n.GPUCC = gpuCC
	n.LastUpdate = time.Now()

	nodePayload := marshalNodeState(n)
	sm.mu.Unlock()

	sm.persistNodeWriteThrough(nodeID, nodePayload)
}

// SetNodeStoragePaths updates storage path information for a node
func (sm *StreamStateManager) SetNodeStoragePaths(nodeID string, storageLocal, storageBucket, storagePrefix string) {
	sm.mu.Lock()

	n := sm.nodes[nodeID]
	if n == nil {
		n = newNodeState(nodeID)
		sm.nodes[nodeID] = n
	}

	n.StorageLocal = storageLocal
	n.StorageBucket = storageBucket
	n.StoragePrefix = storagePrefix
	n.LastUpdate = time.Now()

	nodePayload := marshalNodeState(n)
	sm.mu.Unlock()

	sm.persistNodeWriteThrough(nodeID, nodePayload)
}

// BalancerStreamSummary provides per-stream metrics for balancer decisions
type BalancerStreamSummary struct {
	RuntimeName string    `json:"runtime_name,omitempty"`
	TenantID    string    `json:"tenant_id"`
	BufferState string    `json:"buffer_state"`
	Playable    bool      `json:"playable"`
	Status      string    `json:"status"`
	ObservedAt  time.Time `json:"observed_at"`
	Total       uint64    `json:"total"`
	Viewers     uint64    `json:"viewers"`
	Inputs      uint32    `json:"inputs"`
	Bandwidth   uint32    `json:"bandwidth"`
	BytesUp     uint64    `json:"bytes_up"`
	BytesDown   uint64    `json:"bytes_down"`
	Replicated  bool      `json:"replicated"`
}

// GetStreamInstances returns copies of per-node instances for a stream
func (sm *StreamStateManager) GetStreamInstances(internalName string) map[string]StreamInstanceState {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	out := make(map[string]StreamInstanceState)
	for nodeID, inst := range sm.streamInstances[internalName] {
		if inst == nil {
			continue
		}
		c := *inst
		c.ProcessObservation = cloneProcessObservation(inst.ProcessObservation)
		c.BufferObservation = cloneBufferObservation(inst.BufferObservation)
		if inst.RawDetails != nil {
			copied := make(map[string]any, len(inst.RawDetails))
			maps.Copy(copied, inst.RawDetails)
			c.RawDetails = copied
		}
		c.Tracks = slices.Clone(inst.Tracks)
		out[nodeID] = c
	}
	return out
}

// GetAllStreamInstances returns all stream instances (internalName -> nodeID -> instance)
func (sm *StreamStateManager) GetAllStreamInstances() map[string]map[string]StreamInstanceState {
	sm.mu.RLock()
	defer sm.mu.RUnlock()

	out := make(map[string]map[string]StreamInstanceState)
	for internalName, nodeInstances := range sm.streamInstances {
		nodeMap := make(map[string]StreamInstanceState)
		for nodeID, inst := range nodeInstances {
			if inst == nil {
				continue
			}
			c := *inst
			c.ProcessObservation = cloneProcessObservation(inst.ProcessObservation)
			c.BufferObservation = cloneBufferObservation(inst.BufferObservation)
			if inst.RawDetails != nil {
				copied := make(map[string]any, len(inst.RawDetails))
				maps.Copy(copied, inst.RawDetails)
				c.RawDetails = copied
			}
			c.Tracks = slices.Clone(inst.Tracks)
			nodeMap[nodeID] = c
		}
		if len(nodeMap) > 0 {
			out[internalName] = nodeMap
		}
	}
	return out
}

// GetNodeState returns an independent copy of the node state (safe to read after the lock is released).
func (sm *StreamStateManager) GetNodeState(nodeID string) *NodeState {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	return cloneNodeStateLocked(sm.nodes[nodeID])
}

// GetClusterSnapshot returns copies of streams and nodes
func (sm *StreamStateManager) GetClusterSnapshot() (streams []*StreamState, nodes []*NodeState) {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	for internalName, s := range sm.streams {
		c := *s
		c.Tracks = make([]StreamTrack, len(s.Tracks))
		copy(c.Tracks, s.Tracks)
		sm.deriveUnionStatsLocked(internalName, &c)
		streams = append(streams, &c)
	}
	for _, n := range sm.nodes {
		nodes = append(nodes, cloneNodeStateLocked(n))
	}
	return
}

// SetNodeConnectionInfo updates connection-related information for a node.
// It primarily focuses on setting the binary host IP for same-host avoidance in the balancer.
// Node tags are updated only if explicitly provided, allowing for flexible tag management.
func (sm *StreamStateManager) SetNodeConnectionInfo(_ context.Context, nodeID string, host string, tenantID string, clusterID string, tags []string) {
	sm.mu.Lock()

	n := sm.nodes[nodeID]
	if n == nil {
		n = newNodeState(nodeID)
		sm.nodes[nodeID] = n
	}

	if tenantID != "" {
		n.TenantID = tenantID
	}
	if clusterID != "" {
		n.ClusterID = clusterID
	}

	// Update node tags only if explicitly provided (non-nil slice)
	if tags != nil {
		n.Tags = append([]string(nil), tags...) // Copy to avoid shared slices
	}

	// Compute binary IP for fast comparison in load balancing decisions.
	if host != "" {
		n.BinHost = hostToBinary(host)
	}

	n.LastUpdate = time.Now() // Update timestamp since node info changed.

	// Recompute cached scores as node connection info (like BinHost) affects eligibility.
	sm.recomputeNodeScoresLocked(n)

	nodePayload := marshalNodeState(n)
	sm.mu.Unlock()

	sm.persistNodeWriteThrough(nodeID, nodePayload)
	sm.notifyNodeStreamsChanged(nodeID)
	sm.MarkNodeDNSChanged(nodeID)
}

// ArtifactNodeInfo contains node information for artifact routing
type ArtifactNodeInfo struct {
	NodeID       string
	Host         string // Base URL
	ClusterID    string // Virtual cluster of the holding node — for tenant-entitlement filtering by the consumer
	Score        int64  // Load balancing score (higher is better — idleness scale, same direction as the balancer's rate())
	Artifact     *ipcpb.StoredArtifact
	GeoLatitude  float64
	GeoLongitude float64
}

// FindNodesByArtifactHash searches for ALL nodes hosting the specified artifact (Clip/DVR).
// Returns a slice of nodes with their scores for load balancing. A copy recorded as a previous
// version of the artifact (a chapter finalized again elsewhere) does not count.
func (sm *StreamStateManager) FindNodesByArtifactHash(hash string) []ArtifactNodeInfo {
	snapshot := sm.GetBalancerSnapshotAtomic()
	if snapshot == nil {
		return nil
	}

	var nodes []ArtifactNodeInfo
	for _, node := range snapshot.Nodes {
		// Skip inactive nodes
		if !node.IsActive {
			continue
		}
		// Artifact-only readiness cordon: a node whose active connection hasn't delivered a versioned
		// complete inventory (freshly rehydrated-but-unconfirmed, or an incomplete-scan report) is excluded
		// from ARTIFACT routing even though it stays eligible for live-stream routing. Its in-memory Artifacts
		// list can't be trusted as authoritative yet, so serving from it risks routing to a copy the node no
		// longer holds. Readiness lifts only on an AUTHORITATIVE versioned report that wins the fenced CAS.
		if !node.ArtifactInventoryReady {
			continue
		}
		for _, artifact := range node.Artifacts {
			if artifact.GetClipHash() == hash {
				if sm.isSupersededCopy(node.NodeID, artifact) {
					break
				}
				// Combine CPU and RAM scores for load balancing (higher is better)
				combinedScore := int64(node.CPUScore + node.RAMScore)
				nodes = append(nodes, ArtifactNodeInfo{
					NodeID:       node.NodeID,
					Host:         node.Host,
					ClusterID:    node.ClusterID,
					Score:        combinedScore,
					Artifact:     artifact,
					GeoLatitude:  node.GeoLatitude,
					GeoLongitude: node.GeoLongitude,
				})
				break // Only count once per node
			}
		}
	}
	return nodes
}

// ArtifactHolderNodeIDs lists every node whose last inventory names the
// artifact, at any size, complete or not, previous version or not, and whether
// or not its inventory is ready for routing.
func (sm *StreamStateManager) ArtifactHolderNodeIDs(hash string) []string {
	snapshot := sm.GetAllNodesSnapshot()
	if snapshot == nil || hash == "" {
		return nil
	}
	var ids []string
	for _, node := range snapshot.Nodes {
		for _, artifact := range node.Artifacts {
			if artifact.GetClipHash() == hash {
				ids = append(ids, node.NodeID)
				break
			}
		}
	}
	return ids
}

// FindNodeByArtifactHash searches for a node hosting the specified artifact (Clip/DVR).
// Returns the best node's host/base URL and the artifact details if found.
// For multi-node support with load balancing, use FindNodesByArtifactHash instead.
func (sm *StreamStateManager) FindNodeByArtifactHash(hash string) (string, *ipcpb.StoredArtifact) {
	nodes := sm.FindNodesByArtifactHash(hash)
	if len(nodes) == 0 {
		return "", nil
	}

	// If multiple nodes have the artifact, pick the one with the best (highest) score
	best := nodes[0]
	for _, n := range nodes[1:] {
		if n.Score > best.Score {
			best = n
		}
	}

	return best.Host, best.Artifact
}

// ArtifactReportOrder is the ordering identity of a whole-node artifact report: the ownership fence
// Foghorn issued to the delivering control connection, plus the sidecar's per-connection sequence.
type ArtifactReportOrder struct {
	Fence        int64
	Seq          int64
	ReportedAtMs int64
}

func (o ArtifactReportOrder) versioned() bool { return o.Fence > 0 && o.Seq > 0 }

// incOrder totally orders reports lexicographically by (fence, seq), so a higher-fence connection
// (a reconnect) always wins and a delayed report from a superseded connection always loses.
type incOrder struct {
	fence int64
	seq   int64
}

func (o incOrder) newerThan(prev incOrder) bool {
	if o.fence != prev.fence {
		return o.fence > prev.fence
	}
	return o.seq > prev.seq
}

// storedArtifactsToStates converts an in-memory whole-node artifact slice into the peer-envelope
// representation (NodeArtifactState) so a cordon marker can carry the retained last-good inventory to
// HA peers with Ready=false, rather than clobbering their copy with an empty list.
func storedArtifactsToStates(nodeID string, artifacts []*ipcpb.StoredArtifact) []*NodeArtifactState {
	states := make([]*NodeArtifactState, 0, len(artifacts))
	for _, artifact := range artifacts {
		aType := artifactTypeToString(artifact.GetArtifactType())
		if aType == "" {
			aType = inferArtifactType(artifact.GetFilePath())
		}
		states = append(states, &NodeArtifactState{
			NodeID:       nodeID,
			ClipHash:     artifact.GetClipHash(),
			FilePath:     artifact.GetFilePath(),
			SizeBytes:    artifact.GetSizeBytes(),
			StreamName:   artifact.GetStreamName(),
			ArtifactType: aType,
			Format:       artifact.GetFormat(),
		})
	}
	return states
}

// RecordNodeArtifactFence installs a new connection's fence as the local acceptance floor AND, when the
// fence is newer, publishes a FENCED Ready=false takeover marker (seq=0) so HA peers cordon the node
// too, until this owner's first versioned report lifts it. The marker (fence, 0) wins over any lower
// fence and loses to a real report (seq>=1). It returns an error if the marker could not be durably
// published: the caller (Register) MUST fail closed on that — a connection that couldn't cordon peers
// must not become active/healthy, or peers keep the previous owner's Ready=true inventory and route to
// stale copies. If the marker CAS loses to a strictly-higher fence (a concurrent reconnect won
// ownership in the window after AcquireConnOwnerFenced), it returns ErrArtifactInventorySuperseded so
// the caller rejects the superseded connection rather than making it ready. A nil redis store
// (single-Foghorn) has no peers, so publishing is a no-op success.
func (sm *StreamStateManager) RecordNodeArtifactFence(nodeID string, fence int64) (err error) {
	if fence <= 0 {
		return nil
	}
	sm.mu.Lock()
	incoming := incOrder{fence: fence, seq: 0}
	newFence := false
	if prev, known := sm.lastAcceptedArtifactOrder[nodeID]; !known || incoming.newerThan(prev) {
		sm.lastAcceptedArtifactOrder[nodeID] = incoming
		newFence = true
		// A strictly-newer fence means a NEW control connection: re-arm the artifact-readiness cordon so
		// the node is excluded from artifact routing until this connection delivers its first versioned
		// complete inventory (SetNodeArtifacts lifts it). Live-stream routing is unaffected.
		if n := sm.nodes[nodeID]; n != nil {
			n.ArtifactInventoryReady = false
		}
	}
	redisStore := sm.redisStore
	instanceID := sm.instanceID
	sm.mu.Unlock()

	if newFence {
		defer func() {
			if err != nil {
				return
			}
			sm.mu.Lock()
			defer sm.mu.Unlock()
			// Only a successful fenced takeover can revive an evicted node. A concurrent
			// eviction advances the sequence to MaxInt64 and must keep its tombstone.
			current := sm.lastAcceptedArtifactOrder[nodeID]
			if current.fence == fence && current.seq != math.MaxInt64 {
				delete(sm.evictedNodes, nodeID)
			}
		}()
	}
	if !newFence || redisStore == nil {
		return nil
	}
	sm.artifactPublishMu.Lock()
	defer sm.artifactPublishMu.Unlock()
	marker := incOrder{fence: fence, seq: 0}
	if prev, known := sm.lastPublishedArtifactOrder[nodeID]; known && !marker.newerThan(prev) {
		return nil // a newer publish already covers this fence
	}
	delete(sm.lastPublishedArtifactContent, nodeID)
	env := &NodeArtifactSnapshot{NodeID: nodeID, Fence: fence, Seq: 0, Ready: false, Artifacts: nil}
	envBytes, merr := json.Marshal(env)
	if merr != nil {
		return fmt.Errorf("marshal takeover marker: %w", merr)
	}
	change := StateChange{InstanceID: instanceID, Entity: StateEntityArtifact, Operation: StateOpUpsert, NodeID: nodeID, Payload: envBytes}
	changeBytes, cerr := json.Marshal(change)
	if cerr != nil {
		return fmt.Errorf("marshal takeover changelog entry: %w", cerr)
	}
	applied, werr := redisStore.SetNodeArtifactsFenced(context.Background(), nodeID, envBytes, changeBytes, fence, 0)
	if werr != nil {
		return fmt.Errorf("publish fenced takeover marker: %w", werr)
	}
	if !applied {
		// A strictly-higher fence won ownership in the window between AcquireConnOwnerFenced and this
		// marker write: this connection LOST the takeover race. Do not record the publish; surface the
		// loss so the caller (Register) releases the ownership it just acquired and rejects the
		// superseded connection before it can become dispatch-visible.
		return ErrArtifactInventorySuperseded
	}
	sm.lastPublishedArtifactOrder[nodeID] = marker
	return nil
}

// CordonNodeArtifactsIncomplete re-arms the artifact-routing cordon (ArtifactInventoryReady=false) when
// the sidecar reports a scan it could NOT complete (a lost mount / read error). The node's last-good
// in-memory inventory is RETAINED for observability, but the node is excluded from artifact routing
// until a fresh COMPLETE inventory lifts the cordon via SetNodeArtifacts. Merely SKIPPING an incomplete
// report (not applying it) is insufficient: it leaves a stale ArtifactInventoryReady=true, so a vanished
// disk's copies stay routable indefinitely. Ordered by the report's (fence, seq) exactly like a real
// report — a stale/superseded incomplete report never cordons a node a newer report already made ready —
// and the Ready=false marker is published to HA peers so they cordon too. Returns
// ErrArtifactInventorySuperseded when the report is a drop rather than an apply: either a newer order
// already owns the node locally (stale at entry) or a strictly-higher fence owns it on another replica.
// A nil Redis store (single-Foghorn) cordons locally.
func (sm *StreamStateManager) CordonNodeArtifactsIncomplete(nodeID string, order ArtifactReportOrder) error {
	if !order.versioned() {
		// An unversioned report has no ordering identity; the caller already skips it upstream. Nothing
		// to cordon on without an order to fence against.
		return nil
	}
	sm.mu.Lock()
	incoming := incOrder{fence: order.Fence, seq: order.Seq}
	if prev, known := sm.lastAcceptedArtifactOrder[nodeID]; known && !incoming.newerThan(prev) {
		sm.mu.Unlock()
		// Stale: a newer report already owns the node's inventory. We correctly do NOT cordon it, but this
		// is a DROP, not an apply — surface it as superseded (like SetNodeArtifacts and the CAS path below)
		// so the caller logs "not applied" instead of falsely reporting the node as freshly cordoned.
		return ErrArtifactInventorySuperseded
	}
	sm.lastAcceptedArtifactOrder[nodeID] = incoming
	var retained []*NodeArtifactState
	if n := sm.nodes[nodeID]; n != nil {
		// Retain n.Artifacts (last-good) for observability; readiness=false is what removes it from routing.
		n.ArtifactInventoryReady = false
		n.LastUpdate = time.Now()
		// Carry the retained inventory in the marker (with Ready=false) so a peer apply / restart
		// rehydration keeps the last-good list instead of replacing it with an empty one. This is what
		// distinguishes an incomplete-scan cordon from a takeover-empty marker (which carries no artifacts).
		retained = storedArtifactsToStates(nodeID, n.Artifacts)
	}
	redisStore := sm.redisStore
	instanceID := sm.instanceID
	sm.mu.Unlock()

	if redisStore == nil {
		return nil // single-Foghorn: the local cordon is authoritative
	}
	sm.artifactPublishMu.Lock()
	defer sm.artifactPublishMu.Unlock()
	// The cordon replaces the stored Ready envelope, so the next complete report is published in full.
	delete(sm.lastPublishedArtifactContent, nodeID)
	if prev, known := sm.lastPublishedArtifactOrder[nodeID]; known && !incoming.newerThan(prev) {
		// A newer publish already covers this order: this cordon was OVERTAKEN, so it is a drop, not an
		// apply. Surface superseded (like the stale-at-entry and CAS-rejection paths) so the caller does
		// not log a successful cordon it never performed.
		return ErrArtifactInventorySuperseded
	}
	env := &NodeArtifactSnapshot{NodeID: nodeID, Fence: order.Fence, Seq: order.Seq, Ready: false, Artifacts: retained}
	envBytes, merr := json.Marshal(env)
	if merr != nil {
		return fmt.Errorf("marshal incomplete-scan cordon marker: %w", merr)
	}
	change := StateChange{InstanceID: instanceID, Entity: StateEntityArtifact, Operation: StateOpUpsert, NodeID: nodeID, Payload: envBytes}
	changeBytes, cerr := json.Marshal(change)
	if cerr != nil {
		return fmt.Errorf("marshal incomplete-scan cordon changelog entry: %w", cerr)
	}
	applied, werr := redisStore.SetNodeArtifactsFenced(context.Background(), nodeID, envBytes, changeBytes, order.Fence, order.Seq)
	if werr != nil {
		return fmt.Errorf("publish incomplete-scan cordon marker: %w", werr)
	}
	if !applied {
		return ErrArtifactInventorySuperseded
	}
	sm.lastPublishedArtifactOrder[nodeID] = incoming
	return nil
}

// ErrArtifactInventorySuperseded means the fenced cross-instance CAS rejected a write because a
// strictly-higher fence already owns the node's inventory on another Foghorn replica. It is returned by
// both SetNodeArtifacts (a losing versioned report) and RecordNodeArtifactFence (a losing registration
// takeover marker). This replica LOST the race: it keeps the node cordoned locally
// (ArtifactInventoryReady=false) so nothing routes to an inventory it does not authoritatively own, and
// on the registration path the caller rejects the superseded connection outright.
var ErrArtifactInventorySuperseded = errors.New("node artifact inventory superseded by a higher fenced report")

// SetNodeArtifacts applies an AUTHORITATIVE whole-node inventory report (in-memory, Redis, and
// persistent). order is the report's (connection fence, seq) — mandatory and versioned for a real
// sidecar report. Acceptance happens FIRST, synchronously under mu: a report that does not beat the
// last accepted (fence, seq) for the node is dropped before any state is mutated, and the durable
// (fence, seq) CAS is the shared backstop for goroutine-reordered DB commits.
//
// The local readiness cordon lifts ONLY after the cross-instance fenced CAS confirms this replica won
// ownership: the in-memory artifacts are copied first, but ArtifactInventoryReady is set to true only
// when SetNodeArtifactsFenced returns applied=true (or when there is no Redis tier). If the CAS is lost
// (applied=false — a higher fence owns the node elsewhere), the node stays cordoned and
// ErrArtifactInventorySuperseded is returned, so a losing replica never serves from a stale local copy.
//
// A non-versioned order (fence==0 or seq==0) is NOT an authoritative report: it is a memory-only
// seed (test setup, in-process rehydration refinement). It is applied to in-memory state ONLY —
// never Redis, never the durable placement table, never a peer StateChange — so a caller without an
// ordering identity can never emit unordered durable/peer state or clobber a versioned report. The
// authoritative writers are the versioned sidecar report (here) and the point deltas
// AddNodeArtifact/RemoveNodeArtifact, whose durable effect is committed at their call site.
//
// HA tier: the Redis value + StateChange carry the report envelope's (fence, seq), and the
// fenced-CAS writer (SetNodeArtifactsFenced) + envelope-gated peer apply (applyRedisChange) reject a
// stale write from a PREVIOUS owner on ANOTHER Foghorn replica. See redis_store.go / cache.go.
func (sm *StreamStateManager) SetNodeArtifacts(nodeID string, artifacts []*ipcpb.StoredArtifact, order ArtifactReportOrder) error {
	reportOrder := order

	// Non-authoritative memory-only seed: apply to in-memory state and return without touching any
	// durable or peer-visible sink. Unlike rehydration, this is a live seed so it stamps LastUpdate.
	if !reportOrder.versioned() {
		sm.mu.Lock()
		n := sm.nodes[nodeID]
		if n == nil {
			n = newNodeState(nodeID)
			sm.nodes[nodeID] = n
		}
		n.Artifacts = make([]*ipcpb.StoredArtifact, len(artifacts))
		copy(n.Artifacts, artifacts)
		n.LastUpdate = time.Now()
		sm.mu.Unlock()
		return nil
	}

	sm.mu.Lock()

	// Acceptance gate FIRST: drop a stale whole-node report before touching any state, ordered by
	// the connection ownership fence then the per-connection sequence.
	accepted := incOrder{fence: reportOrder.Fence, seq: reportOrder.Seq}
	if prev, known := sm.lastAcceptedArtifactOrder[nodeID]; known && !accepted.newerThan(prev) {
		sm.mu.Unlock()
		if stateLogger != nil {
			stateLogger.WithField("node_id", nodeID).Debug("Dropped stale out-of-order node artifact report")
		}
		// Superseded at entry (a newer report already advanced the accepted order): NOT applied. Return the
		// superseded sentinel — like the publish-overtake and fenced-CAS-loss paths — so the caller does not
		// treat this as an apply and emit NotifyArtifactMapUpdated on an inventory that never landed.
		return ErrArtifactInventorySuperseded
	}
	sm.lastAcceptedArtifactOrder[nodeID] = accepted

	n := sm.nodes[nodeID]
	if n == nil {
		n = newNodeState(nodeID)
		sm.nodes[nodeID] = n
	}

	// Deep copy artifacts to avoid shared slices. Readiness is NOT lifted here: the local routing cordon
	// stays as-is until the cross-instance fenced CAS below confirms this replica owns the inventory.
	n.Artifacts = make([]*ipcpb.StoredArtifact, len(artifacts))
	copy(n.Artifacts, artifacts)
	n.LastUpdate = time.Now()
	// Versioned current-sidecar reports carry the node-clock instant captured
	// with the snapshot. Keep an absent timestamp at zero: substituting Foghorn's
	// receipt clock during a rolling upgrade would make it incomparable with a
	// legacy sidecar's node-clock deletion timestamp. Zero is the explicit
	// permissive compatibility value in the database fence.
	reportedAtMs := reportOrder.ReportedAtMs

	// Get artifact repo reference while holding lock
	artifactRepo := sm.repos.Artifacts
	redisStore := sm.redisStore
	instanceID := sm.instanceID
	sm.mu.Unlock()

	// inventoryReady decides whether the local routing cordon lifts. Single-Foghorn (no Redis peers) is
	// authoritative locally, so it lifts. With a Redis tier the fenced CAS is authoritative: readiness
	// lifts ONLY if this report wins it, otherwise the node stays cordoned (fail closed).
	inventoryReady := true
	var supersededErr error
	// writeErr is set when the authoritative Redis write genuinely fails (marshal or the fenced CAS
	// call). It is distinct from supersededErr (a valid CAS loss): a write failure means the report
	// never became durable, so the caller must not notify/side-effect on it.
	var writeErr error

	if redisStore != nil {
		inventoryReady = false
		artifactStates := make([]*NodeArtifactState, 0, len(artifacts))
		for _, artifact := range artifacts {
			aType := artifactTypeToString(artifact.GetArtifactType())
			if aType == "" {
				aType = inferArtifactType(artifact.GetFilePath())
			}
			artifactStates = append(artifactStates, &NodeArtifactState{
				NodeID:       nodeID,
				ClipHash:     artifact.GetClipHash(),
				FilePath:     artifact.GetFilePath(),
				SizeBytes:    artifact.GetSizeBytes(),
				StreamName:   artifact.GetStreamName(),
				ArtifactType: aType,
				Format:       artifact.GetFormat(),
			})
		}
		// Serialize the whole-report write so envelopes land in report order. Two ordering gates apply:
		//  1. lastPublishedArtifactOrder is the fast in-instance gate (skip a locally-overtaken write).
		//  2. SetNodeArtifactsFenced is the CROSS-instance backstop — ONE Lua op that CAS-compares the
		//     (fence, seq), then writes the envelope value + advances the watermark + appends the
		//     changelog atomically. The envelope carries (fence, seq) even when EMPTY, and the write +
		//     publish can't diverge, so a stalled old owner can't clear a newer inventory.
		sm.artifactPublishMu.Lock()
		skip := false
		if prev, known := sm.lastPublishedArtifactOrder[nodeID]; known && !accepted.newerThan(prev) {
			skip = true
			// Locally overtaken: a newer report already published in this instance. This report was NOT
			// published, so it is superseded exactly like a lost fenced CAS — surface that so the code
			// returns BEFORE the durable upsert / DTSH dispatch / caller notification, never running side
			// effects on an inventory that did not become the published one.
			supersededErr = ErrArtifactInventorySuperseded
			if stateLogger != nil {
				stateLogger.WithField("node_id", nodeID).Debug("Node artifact report locally overtaken by a newer report; not published, treating as superseded")
			}
		} else {
			sm.lastPublishedArtifactOrder[nodeID] = accepted
		}
		content := artifactEnvelopeContent(artifactStates)
		if published, ok := sm.lastPublishedArtifactContent[nodeID]; !skip && ok && published.fence == reportOrder.Fence && published.digest == content {
			// The stored envelope already holds this inventory: run the same cross-instance CAS, advancing
			// only the watermark, so peers decode nothing and the changelog does not grow.
			skip = true
			if applied, werr := redisStore.AdvanceNodeArtifactsFence(context.Background(), nodeID, reportOrder.Fence, reportOrder.Seq); werr != nil {
				writeErr = fmt.Errorf("advance node artifact fence in redis: %w", werr)
				delete(sm.lastPublishedArtifactContent, nodeID)
				if stateLogger != nil {
					stateLogger.WithError(werr).WithField("node_id", nodeID).Warn("Failed to advance node artifact fence in redis")
				}
			} else if applied {
				inventoryReady = true
			} else {
				delete(sm.lastPublishedArtifactContent, nodeID)
				supersededErr = ErrArtifactInventorySuperseded
				if stateLogger != nil {
					stateLogger.WithField("node_id", nodeID).Warn("Node artifact report lost the fenced CAS to a higher owner; keeping node cordoned")
				}
			}
		}
		if !skip {
			// Ready=true: this is an accepted versioned complete inventory, so peers/rehydration lift the cordon.
			envelope := &NodeArtifactSnapshot{NodeID: nodeID, Fence: reportOrder.Fence, Seq: reportOrder.Seq, Ready: true, Artifacts: artifactStates}
			envBytes, merr := json.Marshal(envelope)
			if merr != nil {
				writeErr = fmt.Errorf("marshal node artifact envelope: %w", merr)
				if stateLogger != nil {
					stateLogger.WithError(merr).WithField("node_id", nodeID).Warn("Failed to marshal node artifact envelope for redis")
				}
			} else {
				// The changelog entry is the SAME envelope wrapped as a StateChange, so peers apply it
				// with its ordering identity (fence, seq) — including an empty inventory.
				change := StateChange{InstanceID: instanceID, Entity: StateEntityArtifact, Operation: StateOpUpsert, NodeID: nodeID, Payload: envBytes}
				changeBytes, cerr := json.Marshal(change)
				if cerr != nil {
					writeErr = fmt.Errorf("marshal node artifact changelog entry: %w", cerr)
					if stateLogger != nil {
						stateLogger.WithError(cerr).WithField("node_id", nodeID).Warn("Failed to marshal artifact changelog entry")
					}
				} else if applied, werr := redisStore.SetNodeArtifactsFenced(context.Background(), nodeID, envBytes, changeBytes, reportOrder.Fence, reportOrder.Seq); werr != nil {
					writeErr = fmt.Errorf("write node artifact envelope to redis: %w", werr)
					delete(sm.lastPublishedArtifactContent, nodeID)
					if stateLogger != nil {
						stateLogger.WithError(werr).WithField("node_id", nodeID).Warn("Failed to write node artifact envelope to redis")
					}
				} else if applied {
					// This replica won cross-instance ownership of the inventory: it may serve from it.
					inventoryReady = true
					sm.lastPublishedArtifactContent[nodeID] = publishedArtifactContent{fence: reportOrder.Fence, digest: content}
				} else {
					delete(sm.lastPublishedArtifactContent, nodeID)
					// A strictly-higher fence already owns this node's inventory on another replica. Keep the
					// node cordoned locally and surface the loss so nothing routes to a stale local copy.
					supersededErr = ErrArtifactInventorySuperseded
					if stateLogger != nil {
						stateLogger.WithField("node_id", nodeID).Warn("Node artifact report lost the fenced CAS to a higher owner; keeping node cordoned")
					}
				}
			}
		}
		sm.artifactPublishMu.Unlock()
	}

	// Apply the cross-instance CAS outcome to the local readiness cordon. Guard against a newer report
	// having advanced the accepted order in the meantime — only THIS report may set the readiness it
	// computed, so a concurrent newer report's decision is never overwritten.
	sm.mu.Lock()
	if cur, ok := sm.lastAcceptedArtifactOrder[nodeID]; ok && cur == accepted {
		if node := sm.nodes[nodeID]; node != nil {
			node.ArtifactInventoryReady = inventoryReady
		}
	}
	sm.mu.Unlock()

	// A genuine failure of the authoritative Redis write (marshal or the fenced CAS call) leaves this
	// report non-durable: inventoryReady stayed false (applied above, node fail-closed cordoned) and we
	// must NOT run the downstream side effects — DB placement persist, DTSH sync — nor let the caller
	// notify peers on state that never landed in Redis. Return the error before any side effect.
	if writeErr != nil {
		return writeErr
	}

	// This report LOST the fenced cross-instance CAS: a strictly-higher fence owns this node's inventory
	// on another replica, so the node is already cordoned (inventoryReady=false, applied to local
	// readiness above). Return the supersession NOW — BEFORE the durable placement upsert and BEFORE the
	// .dtsh trigger — so a losing snapshot can never persist placement or schedule a downstream command
	// from state it does not authoritatively own. (The single-Foghorn/no-Redis path never sets this.)
	if supersededErr != nil {
		return supersededErr
	}

	// Durable placement is written by the bounded per-node inventory writer, which keeps only this
	// node's latest snapshot pending and runs the .dtsh follow-up after a full write.
	if artifactRepo != nil {
		if len(artifacts) > 0 {
			// A report says which files the node has, never what they are worth: whatever role or
			// completeness it carries, the copy is recorded as an incomplete cache. Only Foghorn's own
			// finalizers make a copy the origin that other nodes read from.
			records := make([]ArtifactRecord, 0, len(artifacts))
			for _, a := range artifacts {
				artifactType := artifactTypeToString(a.GetArtifactType())
				if artifactType == "" {
					artifactType = inferArtifactType(a.GetFilePath())
				}
				records = append(records, ArtifactRecord{
					ArtifactHash: a.GetClipHash(),
					ArtifactType: artifactType,
					StreamName:   a.GetStreamName(),
					FilePath:     a.GetFilePath(),
					SizeBytes:    int64(a.GetSizeBytes()),
					CreatedAt:    a.GetCreatedAt(),
					HasDtsh:      a.GetHasDtsh(),
					AccessCount:  int64(a.GetAccessCount()),
					LastAccessed: a.GetLastAccessed(),
					// The node that wrote an artifact becomes its origin through the finalizer that
					// accepted its result; a report of any node only claims a cached copy that other
					// nodes may not read, so it is never recorded as complete either.
					Role:                  "cache",
					ReportedAtMs:          reportedAtMs,
					ReportConnectionFence: reportOrder.Fence,
					ReportSeq:             reportOrder.Seq,
				})
			}
			snapshot := make([]*ipcpb.StoredArtifact, len(artifacts))
			copy(snapshot, artifacts)
			sm.inventoryWriter.submit(nodeID, inventoryJob{records: records, fence: reportOrder.Fence, artifacts: snapshot})
		} else {
			// An empty report asserts no presence; it does NOT negatively diff. The node's rows converge
			// through the stale sweep / cordon / fenced-takeover (explicit eviction/disconnect orphans via
			// its own path). Its next nonempty snapshot is written in full.
			sm.inventoryWriter.forget(nodeID)
		}
	}

	// A superseded report already returned above (before these side effects), so this report won the CAS
	// (or there is no Redis tier): success.
	return nil
}

// AddNodeArtifact is a best-effort IN-MEMORY point delta: it upserts a single artifact into the
// node's in-memory inventory for read-freshness between authoritative sidecar reports. It does NOT
// write Redis, the durable placement table, or a peer StateChange — the durable GAINED for a
// server-authored copy (finalize/processing completion) is committed in the same transaction at the
// call site, and cross-instance convergence is the next versioned sidecar report. It is a single-row
// upsert, never a whole-snapshot rewrite, so it cannot clobber a concurrent versioned report's set.
func (sm *StreamStateManager) AddNodeArtifact(nodeID string, artifact *ipcpb.StoredArtifact) {
	if artifact == nil {
		return
	}

	sm.mu.Lock()
	defer sm.mu.Unlock()

	n := sm.nodes[nodeID]
	if n == nil {
		n = newNodeState(nodeID)
		sm.nodes[nodeID] = n
	}

	for i, existing := range n.Artifacts {
		if existing.GetClipHash() == artifact.GetClipHash() {
			n.Artifacts[i] = artifact
			n.LastUpdate = time.Now()
			return
		}
	}

	n.Artifacts = append(n.Artifacts, artifact)
	n.LastUpdate = time.Now()
}

// setNodeArtifactsMemoryOnly updates artifacts in memory without persisting to DB.
// Used during rehydration to avoid corrupting warm-cache state.
func (sm *StreamStateManager) setNodeArtifactsMemoryOnly(nodeID string, artifacts []*ipcpb.StoredArtifact) {
	sm.mu.Lock()
	defer sm.mu.Unlock()

	n := sm.nodes[nodeID]
	if n == nil {
		n = &NodeState{NodeID: nodeID}
		sm.nodes[nodeID] = n
	}

	n.Artifacts = make([]*ipcpb.StoredArtifact, len(artifacts))
	copy(n.Artifacts, artifacts)
	// Don't update LastUpdate - this is stale data from DB, not a fresh node report
}

// inferArtifactType determines artifact type from file path
func inferArtifactType(filePath string) string {
	if strings.Contains(filePath, "/dvr/") {
		return "dvr"
	}
	if strings.Contains(filePath, "/vod/") {
		return "vod"
	}
	return "clip"
}

func artifactTypeToString(artifactType ipcpb.ArtifactEvent_ArtifactType) string {
	switch artifactType {
	case ipcpb.ArtifactEvent_ARTIFACT_TYPE_CLIP:
		return "clip"
	case ipcpb.ArtifactEvent_ARTIFACT_TYPE_DVR:
		return "dvr"
	case ipcpb.ArtifactEvent_ARTIFACT_TYPE_VOD:
		return "vod"
	default:
		return ""
	}
}

func artifactTypeFromString(s string) ipcpb.ArtifactEvent_ArtifactType {
	switch s {
	case "clip":
		return ipcpb.ArtifactEvent_ARTIFACT_TYPE_CLIP
	case "dvr":
		return ipcpb.ArtifactEvent_ARTIFACT_TYPE_DVR
	case "vod":
		return ipcpb.ArtifactEvent_ARTIFACT_TYPE_VOD
	default:
		return ipcpb.ArtifactEvent_ARTIFACT_TYPE_UNSPECIFIED
	}
}

// DtshSyncNeed is one reported artifact whose index a node should upload.
type DtshSyncNeed struct {
	ArtifactHash string
	ArtifactType string
	Replaces     bool // an older index is stored and stays in use until this one is published
	// MediaSizeBytes is the size of the stored media the index must describe; 0 when unknown.
	MediaSizeBytes int64
	// MediaKey is the stored media object key the index must describe.
	MediaKey string
}

// maxDtshReplacementsPerReport bounds the index replacements one report starts. The reports that
// follow start the rest, so a node whose indexes are all newer does not upload them all at once.
const maxDtshReplacementsPerReport = 4

// checkAndTriggerDtshSync checks, in one query, which of the node's .dtsh-bearing clips and VODs
// are stored without their .dtsh index, or with an older one than the node has, and asks the node
// to upload just that index. This catches a .dtsh created or rebuilt after the initial sync. Recordings are absent: their replay index is produced per
// chapter. The inventory writer runs it after each write and presence refresh of the node.
func (sm *StreamStateManager) checkAndTriggerDtshSync(ctx context.Context, nodeID string, artifacts []*ipcpb.StoredArtifact) {
	sm.mu.RLock()
	artifactsRepo := sm.repos.Artifacts
	sm.mu.RUnlock()
	if artifactsRepo == nil {
		return
	}

	paths := make(map[string]string)
	sizes := make(map[string]uint64)
	reported := make(map[string]*int64)
	for _, artifact := range artifacts {
		if !artifact.GetHasDtsh() {
			continue // No .dtsh locally, nothing to sync
		}
		hash := artifact.GetClipHash()
		paths[hash] = artifact.GetFilePath()
		sizes[hash] = artifact.GetSizeBytes()
		reported[hash] = artifact.IndexVersion
	}
	if len(reported) == 0 {
		return
	}
	needing, err := artifactsRepo.ArtifactsNeedingDtshSync(ctx, reported)
	if err != nil {
		if stateLogger != nil {
			stateLogger.WithError(err).WithField("node_id", nodeID).Warn("Failed to check reported artifacts for a pending .dtsh sync")
		}
		return
	}
	replacements := 0
	for _, need := range needing {
		if need.MediaSizeBytes <= 0 || sizes[need.ArtifactHash] != uint64(need.MediaSizeBytes) {
			// The node holds another version of the media, or nothing names the
			// version it holds; its index describes those bytes.
			continue
		}
		if need.Replaces {
			if replacements == maxDtshReplacementsPerReport {
				continue
			}
			replacements++
		}
		go triggerIncrementalDtshSync(nodeID, need.ArtifactHash, need.ArtifactType, paths[need.ArtifactHash], reported[need.ArtifactHash], need.MediaKey)
	}
}

// triggerIncrementalDtshSync requests Helmsman to upload just the .dtsh file
// This is called when .dtsh appeared after the main file was already synced
func triggerIncrementalDtshSync(nodeID, artifactHash, artifactType, filePath string, indexVersion *int64, mediaKey string) {
	if dtshSyncHandler != nil {
		dtshSyncHandler(nodeID, artifactHash, artifactType, filePath, indexVersion, mediaKey)
	}
}

// RemoveNodeArtifact is a best-effort IN-MEMORY point delta: it drops a single artifact from the
// node's in-memory inventory so routing stops selecting this copy between authoritative reports. Like
// AddNodeArtifact it does NOT write Redis, the durable placement table, or a peer StateChange — the
// durable LOST is committed by the caller (e.g. DeleteNodeArtifact) and the next versioned sidecar
// report reconciles peers. Single-row removal, never a whole-snapshot rewrite.
func (sm *StreamStateManager) RemoveNodeArtifact(nodeID string, clipHash string) {
	sm.mu.Lock()
	defer sm.mu.Unlock()

	n := sm.nodes[nodeID]
	if n == nil || len(n.Artifacts) == 0 {
		return
	}

	// Filter out the deleted artifact
	newArtifacts := make([]*ipcpb.StoredArtifact, 0, len(n.Artifacts))
	for _, a := range n.Artifacts {
		if a.ClipHash != clipHash {
			newArtifacts = append(newArtifacts, a)
		}
	}

	n.Artifacts = newArtifacts
	n.LastUpdate = time.Now()
}

// ApplyArtifactDeleted updates state and persists artifact deletion
func (sm *StreamStateManager) ApplyArtifactDeleted(ctx context.Context, clipHash string, nodeID string) error {
	// Remove from in-memory state
	sm.RemoveNodeArtifact(nodeID, clipHash)

	// Track metric
	if writeCounter != nil {
		writeCounter(map[string]string{"entity": "artifact", "op": "deleted"})
	}

	return nil
}

// recomputeNodeScoresLocked recalculates cached score components for a node (must hold write lock)
func (sm *StreamStateManager) recomputeNodeScoresLocked(n *NodeState) {
	if n == nil {
		return
	}

	// Pre-compute scoring components to avoid repeated calculations during balancing
	// These use the actual weights from the state manager
	// Formulas match exactly: WeightCPU - (node.CPU*WeightCPU)/1000

	// CPU Score: WeightCPU - (node.CPU*WeightCPU)/1000
	// CPU is stored as 0-100 percentage, but balancer expects 0-1000 (tenths)
	if n.CPU <= 100 {
		cpuTenths := uint64(n.CPU * 10) // Convert to tenths of percentage
		n.CPUScore = sm.WeightCPU - (cpuTenths * sm.WeightCPU / 1000)
	} else {
		n.CPUScore = 0
	}

	// RAM Score: WeightRAM - ((node.RAMCurrent * WeightRAM) / node.RAMMax)
	if n.RAMMax > 0 {
		n.RAMScore = sm.WeightRAM - (uint64(n.RAMCurrent) * sm.WeightRAM / uint64(n.RAMMax))
	} else {
		n.RAMScore = 0
	}

	n.BWAvailable = n.EgressLink().RawAvailable()

	n.LastScoreTime = time.Now()
}

// SetWeights updates the scoring weights and triggers score recomputation (like C++ /?weights= endpoint)
func (sm *StreamStateManager) SetWeights(cpu, ram, bandwidth, geo, streamBonus uint64) {
	sm.mu.Lock()
	defer sm.mu.Unlock()

	sm.WeightCPU = cpu
	sm.WeightRAM = ram
	sm.WeightBW = bandwidth
	sm.WeightGeo = geo
	sm.WeightBonus = streamBonus

	// Recompute all cached scores since weights changed
	for _, node := range sm.nodes {
		if node != nil {
			sm.recomputeNodeScoresLocked(node)
		}
	}
}

// GetWeights returns current weights
func (sm *StreamStateManager) GetWeights() map[string]uint64 {
	sm.mu.RLock()
	defer sm.mu.RUnlock()

	return map[string]uint64{
		"cpu":   sm.WeightCPU,
		"ram":   sm.WeightRAM,
		"bw":    sm.WeightBW,
		"geo":   sm.WeightGeo,
		"bonus": sm.WeightBonus,
	}
}

// EnhancedBalancerNodeSnapshot includes pre-computed fields for fast scoring
type EnhancedBalancerNodeSnapshot struct {
	// Basic node info
	Host              string              `json:"host"`
	NodeID            string              `json:"node_id"`
	GeoLatitude       float64             `json:"geo_latitude"`
	GeoLongitude      float64             `json:"geo_longitude"`
	HasCoordinates    bool                `json:"has_coordinates"`
	LocationName      string              `json:"location_name"`
	IsActive          bool                `json:"is_active"`
	LastUpdate        time.Time           `json:"last_update"`
	LastHeartbeat     time.Time           `json:"last_heartbeat"`
	MetricsObservedAt time.Time           `json:"metrics_observed_at"`
	OutputsObservedAt time.Time           `json:"outputs_observed_at"`
	OperationalMode   NodeOperationalMode `json:"operational_mode"`

	// Performance-critical fields
	BinHost       [16]byte       `json:"-"` // Binary IP for fast comparison
	Port          int            `json:"port"`
	DTSCPort      int            `json:"dtsc_port"`
	Tags          []string       `json:"tags"`
	ConfigStreams []string       `json:"config_streams"`
	Outputs       map[string]any `json:"outputs,omitempty"`
	// PlaybackFormats is the node's catalog (NodeState.NodePlaybackFormats);
	// shared with the node, never mutated.
	PlaybackFormats            mist.PlaybackFormatCatalog `json:"playback_formats,omitempty"`
	AddBandwidth               uint64                     `json:"add_bandwidth"`
	IngressReservedBytesPerSec uint64                     `json:"ingress_reserved_bytes_per_sec"`

	// Virtual Viewer Tracking
	PendingRedirects    int    `json:"pending_redirects"`      // Redirects awaiting USER_NEW confirmation
	EstBandwidthPerUser uint64 `json:"est_bandwidth_per_user"` // Estimated bytes/sec per viewer

	// Raw metrics
	CPU                     float64                      `json:"cpu"`
	RAMMax                  float64                      `json:"ram_max"`
	RAMCurrent              float64                      `json:"ram_current"`
	UpSpeed                 float64                      `json:"up_speed"`
	YieldingUpSpeed         float64                      `json:"yielding_up_speed"`
	DownSpeed               float64                      `json:"down_speed"`
	BWLimit                 float64                      `json:"bw_limit"`
	Capacity                *ipcpb.NodeBandwidthCapacity `json:"capacity,omitempty"`
	CapacityRevisionApplied *uint64                      `json:"capacity_revision_applied,omitempty"`
	ObservedSource          ipcpb.ObservedSource         `json:"observed_source,omitempty"`

	// Pre-computed scoring components
	CPUScore       uint64 `json:"-"`               // Pre-computed CPU score
	RAMScore       uint64 `json:"-"`               // Pre-computed RAM score
	BWAvailable    uint64 `json:"-"`               // Available bandwidth
	AvailBandwidth uint64 `json:"avail_bandwidth"` // Available bandwidth

	// Ownership
	TenantID  string `json:"tenant_id"`
	ClusterID string `json:"cluster_id"`

	// Capabilities and storage
	Roles                []string `json:"roles"`
	CapIngest            bool     `json:"cap_ingest"`
	CapEdge              bool     `json:"cap_edge"`
	CapStorage           bool     `json:"cap_storage"`
	CapProcessing        bool     `json:"cap_processing"`
	StorageCapacityBytes uint64   `json:"storage_capacity_bytes"`
	StorageUsedBytes     uint64   `json:"storage_used_bytes"`

	// GPU information
	GPUVendor string `json:"gpu_vendor"`
	GPUCount  int    `json:"gpu_count"`
	GPUMemMB  int    `json:"gpu_mem_mb"`
	GPUCC     string `json:"gpu_cc"`

	// Storage paths
	StorageLocal  string `json:"storage_local"`
	StorageBucket string `json:"storage_bucket"`
	StoragePrefix string `json:"storage_prefix"`

	// Disk Usage (Real-time)
	DiskTotalBytes uint64 `json:"disk_total_bytes"`
	DiskUsedBytes  uint64 `json:"disk_used_bytes"`

	// Per-class processing capacity (video_transcode today)
	ProcessingClasses map[string]ClassCapacity `json:"processing_classes,omitempty"`

	// Artifacts stored on this node
	Artifacts []*ipcpb.StoredArtifact `json:"artifacts"`
	// ArtifactInventoryReady gates artifact routing — see NodeState.ArtifactInventoryReady.
	ArtifactInventoryReady bool `json:"artifact_inventory_ready"`

	// Stream summaries for this node
	Streams map[string]BalancerStreamSummary `json:"streams"`
}

// BalancerSnapshot provides an immutable, consistent view for load balancing
type BalancerSnapshot struct {
	Nodes     []EnhancedBalancerNodeSnapshot `json:"nodes"`
	Timestamp time.Time                      `json:"timestamp"`
}

// GetBalancerSnapshotAtomic returns an immutable snapshot with pre-computed values for consistent load balancing
func (sm *StreamStateManager) GetBalancerSnapshotAtomic() *BalancerSnapshot {
	return sm.getBalancerSnapshotInternal(false, false)
}

// GetBalancerSnapshotAtomicWithOptions returns a snapshot with optional inclusion of stale nodes.
func (sm *StreamStateManager) GetBalancerSnapshotAtomicWithOptions(includeStale bool) *BalancerSnapshot {
	return sm.getBalancerSnapshotInternal(includeStale, false)
}

// GetAllNodesSnapshot returns ALL nodes regardless of health/stale status (for debugging dashboards)
func (sm *StreamStateManager) GetAllNodesSnapshot() *BalancerSnapshot {
	return sm.getBalancerSnapshotInternal(true, true)
}

// getBalancerSnapshotInternal is the internal implementation with full control over filtering
func (sm *StreamStateManager) getBalancerSnapshotInternal(includeStale, includeUnhealthy bool) *BalancerSnapshot {
	sm.mu.RLock()
	defer sm.mu.RUnlock()

	nodes := make([]EnhancedBalancerNodeSnapshot, 0, len(sm.nodes))

	// Build stream summaries by node
	nodeStreams := make(map[string]map[string]BalancerStreamSummary)
	for internalName, instances := range sm.streamInstances {
		for nodeID, inst := range instances {
			if inst == nil {
				continue
			}
			m := nodeStreams[nodeID]
			if m == nil {
				m = make(map[string]BalancerStreamSummary)
				nodeStreams[nodeID] = m
			}
			m[internalName] = BalancerStreamSummary{
				RuntimeName: inst.RuntimeName,
				TenantID:    inst.TenantID, BufferState: inst.BufferState, Playable: inst.Playable,
				Status:     inst.Status,
				ObservedAt: inst.LastUpdate,
				Total:      uint64(inst.TotalConnections),
				Viewers:    uint64(sm.audienceViewersLocked(nodeID, internalName)),
				Inputs:     uint32(inst.Inputs),
				Bandwidth:  0, // TODO: Calculate from BytesUp/BytesDown if needed
				BytesUp:    uint64(inst.BytesUp),
				BytesDown:  uint64(inst.BytesDown),
				Replicated: inst.Replicated,
			}
		}
	}

	// Create enhanced snapshots for each node
	for nodeID, n := range sm.nodes {
		if n == nil {
			continue
		}

		// Skip unhealthy/stale nodes unless explicitly included (for debugging dashboards)
		if !includeUnhealthy && !n.IsHealthy {
			continue
		}
		if !includeStale && n.IsStale {
			continue
		}

		mode := n.OperationalMode
		if mode == "" {
			mode = NodeModeNormal
		}
		isActive := n.IsHealthy && n.ProbeVerified && mode != NodeModeMaintenance
		snapshot := EnhancedBalancerNodeSnapshot{
			Host:   n.BaseURL,
			NodeID: nodeID,
			GeoLatitude: func() float64 {
				if n.Latitude != nil {
					return *n.Latitude
				}
				return 0
			}(),
			GeoLongitude: func() float64 {
				if n.Longitude != nil {
					return *n.Longitude
				}
				return 0
			}(),
			HasCoordinates: n.Latitude != nil && n.Longitude != nil &&
				!math.IsNaN(*n.Latitude) && !math.IsNaN(*n.Longitude) &&
				math.Abs(*n.Latitude) <= 90 && math.Abs(*n.Longitude) <= 180,
			MetricsObservedAt: n.MetricsObservedAt,
			OutputsObservedAt: n.OutputsObservedAt,
			LocationName:      n.Location,
			IsActive:          isActive,
			LastUpdate:        n.LastUpdate,
			LastHeartbeat:     n.LastHeartbeat,
			OperationalMode:   mode,

			// Performance-critical fields
			BinHost:                    n.BinHost,
			Port:                       n.Port,
			DTSCPort:                   n.DTSCPort,
			Tags:                       append([]string(nil), n.Tags...),
			ConfigStreams:              append([]string(nil), n.ConfigStreams...),
			Outputs:                    cloneJSONMap(n.Outputs),
			PlaybackFormats:            n.NodePlaybackFormats(),
			AddBandwidth:               n.AddBandwidth,
			IngressReservedBytesPerSec: n.IngressReservedBytesPerSec,

			// Virtual Viewer Tracking
			PendingRedirects:    n.PendingRedirects,
			EstBandwidthPerUser: n.recentViewerEstimate(time.Now()),

			// Raw metrics
			CPU:                     n.CPU,
			RAMMax:                  n.RAMMax,
			RAMCurrent:              n.RAMCurrent,
			UpSpeed:                 n.UpSpeed,
			YieldingUpSpeed:         n.YieldingUpSpeed,
			DownSpeed:               n.DownSpeed,
			BWLimit:                 n.BWLimit,
			Capacity:                proto.CloneOf(n.Capacity),
			CapacityRevisionApplied: cloneUint64Ptr(n.CapacityRevisionApplied),
			ObservedSource:          n.ObservedSource,

			// Pre-computed scoring components
			CPUScore:       n.CPUScore,
			RAMScore:       n.RAMScore,
			BWAvailable:    n.BWAvailable,
			AvailBandwidth: n.EgressLink().Available(),

			// Capabilities
			Roles:                append([]string(nil), n.Roles...),
			CapIngest:            n.CapIngest,
			CapEdge:              n.CapEdge,
			CapStorage:           n.CapStorage,
			CapProcessing:        n.CapProcessing,
			StorageCapacityBytes: n.StorageCapacityBytes,
			StorageUsedBytes:     n.StorageUsedBytes,
			TenantID:             n.TenantID,
			ClusterID:            n.ClusterID,

			// GPU information
			GPUVendor: n.GPUVendor,
			GPUCount:  n.GPUCount,
			GPUMemMB:  n.GPUMemMB,
			GPUCC:     n.GPUCC,

			// Storage paths
			StorageLocal:  n.StorageLocal,
			StorageBucket: n.StorageBucket,
			StoragePrefix: n.StoragePrefix,

			// Disk Usage
			DiskTotalBytes: n.DiskTotalBytes,
			DiskUsedBytes:  n.DiskUsedBytes,

			// Transcoding info — deep-cloned: the snapshot is an immutable view and must not share the
			// live map (or its Ready slices) with concurrent capacity updates.
			ProcessingClasses: cloneProcessingClasses(n.ProcessingClasses),

			// Artifacts stored on this node — deep-cloned pointees (AddNodeArtifact rewrites n.Artifacts[i]
			// in place under the lock, which would otherwise race a caller reading this snapshot).
			Artifacts:              cloneStoredArtifacts(n.Artifacts),
			ArtifactInventoryReady: n.ArtifactInventoryReady,

			// Stream summaries
			Streams: nodeStreams[nodeID],
		}

		// Ensure empty streams map instead of nil
		if snapshot.Streams == nil {
			snapshot.Streams = make(map[string]BalancerStreamSummary)
		}

		nodes = append(nodes, snapshot)
	}

	return &BalancerSnapshot{
		Nodes:     nodes,
		Timestamp: time.Now(),
	}
}

// hostToBinary converts an IP address to binary format for fast comparison. Any
// other host gives zeros. It never looks up a name: a node can choose its own
// host, and callers hold the state lock.
func hostToBinary(host string) [16]byte {
	var binHost [16]byte
	// To16 writes an IPv4 address as an IPv4-mapped IPv6 address.
	copy(binHost[:], net.ParseIP(host).To16())
	return binHost
}

// KnownHost reports whether a binary host address names a host. All zeros
// (no IP, or an address this replica never saw) and the unspecified addresses
// name none.
func KnownHost(host [16]byte) bool {
	return host != [16]byte{} && !net.IP(host[:]).IsUnspecified()
}

// SameKnownHost reports whether two binary host addresses name the same host.
// It is false when either address is unknown, so two unknown addresses never
// count as one host.
func SameKnownHost(host1, host2 [16]byte) bool {
	return KnownHost(host1) && host1 == host2
}

// runStalenessChecker runs a background goroutine to detect stale nodes
func (sm *StreamStateManager) runStalenessChecker() {
	for {
		ticker := time.NewTicker(sm.getStalenessCheckInterval())
		for {
			select {
			case <-ticker.C:
				sm.checkStaleNodes()
			case <-sm.stalenessConfigRefreshC:
				ticker.Stop()
				goto Restart
			case <-sm.stalenessChecker:
				ticker.Stop()
				return
			}
		}
	Restart:
	}
}

// nodeRemovalThreshold is how long a disconnected node stays in state before eviction.
// Disconnected nodes have LastHeartbeat zeroed by MarkNodeDisconnected.
const nodeRemovalThreshold = 5 * time.Minute

type nodeEvictionTombstone struct {
	at             time.Time
	durableDeleted bool
}

// checkStaleNodes marks nodes as stale and evicts long-disconnected nodes.
func (sm *StreamStateManager) checkStaleNodes() {
	sm.expireVirtualViewerLeases("")
	sm.mu.Lock()

	now := time.Now()
	staleThreshold := sm.getStaleThreshold()
	var retryNodeOutputDeletes []string
	for nodeID, tombstone := range sm.evictedNodes {
		if tombstone.durableDeleted && now.Sub(tombstone.at) > nodeRemovalThreshold {
			delete(sm.evictedNodes, nodeID)
		} else if !tombstone.durableDeleted {
			retryNodeOutputDeletes = append(retryNodeOutputDeletes, nodeID)
		}
	}

	var toRemove []string

	for nodeID, node := range sm.nodes {
		if node.LastHeartbeat.IsZero() {
			if !node.IsStale {
				node.IsStale = true
			}
			if node.IsHealthy {
				node.IsHealthy = false
			}
			// Evict disconnected nodes after grace period
			if !node.LastUpdate.IsZero() && now.Sub(node.LastUpdate) > nodeRemovalThreshold {
				toRemove = append(toRemove, nodeID)
			}
			continue
		}

		timeSinceHeartbeat := now.Sub(node.LastHeartbeat)
		if timeSinceHeartbeat > staleThreshold {
			if !node.IsStale {
				node.IsStale = true
			}
			if node.IsHealthy {
				node.IsHealthy = false
			}
		} else {
			if node.IsStale {
				node.IsStale = false
			}
		}
	}

	sm.mu.Unlock()
	for _, nodeID := range retryNodeOutputDeletes {
		err := sm.withNodeEvictionGuard(nodeID, func() error { sm.deleteDurableNodeOutputs(nodeID); return nil })
		reportBandwidthError("retry node output eviction", nodeID, err)
	}
	for _, nodeID := range toRemove {
		err := sm.withNodeEvictionGuard(nodeID, func() error { return sm.evictDisconnectedNode(nodeID) })
		reportBandwidthError("evict disconnected node", nodeID, err)
	}
}

// The registration barrier keeps a different replica's reconnect ahead of every eviction effect.
func (sm *StreamStateManager) withNodeEvictionGuard(nodeID string, work func() error) error {
	if sm.redisStore == nil {
		return work()
	}
	store := sm.redisStore
	token := uuid.NewString()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	acquired, err := store.AcquireNodeReapGuard(ctx, nodeID, token, 90*time.Second)
	cancel()
	if err != nil {
		return err
	}
	if !acquired {
		return nil
	}
	defer func() {
		releaseCtx, cancelRelease := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancelRelease()
		reportBandwidthError("release node eviction guard", nodeID, store.ReleaseNodeReapGuard(releaseCtx, nodeID, token))
	}()
	return work()
}

func (sm *StreamStateManager) retryEvictedNodeDelete(nodeID string, del func(string) error) error {
	return sm.withNodeEvictionGuard(nodeID, func() error {
		persistenceLock := sm.nodePersistenceLock(nodeID)
		persistenceLock.Lock()
		defer persistenceLock.Unlock()
		sm.mu.RLock()
		_, evicted := sm.evictedNodes[nodeID]
		sm.mu.RUnlock()
		if !evicted {
			return nil
		}
		return del(nodeID)
	})
}

func (sm *StreamStateManager) evictDisconnectedNode(nodeID string) error {
	reportLock := sm.nodeStreamReportLock(nodeID)
	reportLock.Lock()
	defer reportLock.Unlock()
	sm.mu.Lock()
	node := sm.nodes[nodeID]
	now := time.Now()
	if node == nil || !node.LastHeartbeat.IsZero() || node.LastUpdate.IsZero() || now.Sub(node.LastUpdate) <= nodeRemovalThreshold {
		sm.mu.Unlock()
		return nil
	}
	delete(sm.nodes, nodeID)
	sm.evictedNodes[nodeID] = nodeEvictionTombstone{at: now}
	if counts, ok := sm.nodeStreamCounts[nodeID]; ok {
		counts.snapshot.Streams = nil
		counts.snapshot.Seq = math.MaxInt64
		counts.appliedAt = time.Time{}
		sm.nodeStreamCounts[nodeID] = counts
	}

	fenced := sm.lastAcceptedArtifactOrder[nodeID]
	fenced.seq = math.MaxInt64
	sm.lastAcceptedArtifactOrder[nodeID] = fenced
	sm.mu.Unlock()
	artifactRepo := sm.repos.Artifacts
	sm.bandwidthReservations.clearNode(nodeID)
	sm.deleteDurableNodeOutputs(nodeID)
	if sm.redisStore != nil {
		persistenceLock := sm.nodePersistenceLock(nodeID)
		persistenceLock.Lock()
		sm.mu.RLock()
		_, stillEvicted := sm.evictedNodes[nodeID]
		sm.mu.RUnlock()
		if !stillEvicted {
			persistenceLock.Unlock()
			return nil
		}
		if err := sm.redisStore.DeleteNode(nodeID); err != nil {
			if stateLogger != nil {
				stateLogger.WithError(err).WithField("node_id", nodeID).Warn("Failed to delete stale node from Redis; retrying in background")
			}
			store := sm.redisStore
			nid := nodeID
			retryRedisDeleteAsync("node", nid, func() error { return sm.retryEvictedNodeDelete(nid, store.DeleteNode) })
		}
		if err := sm.redisStore.DeleteNodeMode(nodeID); err != nil {
			store := sm.redisStore
			nid := nodeID
			retryRedisDeleteAsync("node_mode", nid, func() error { return sm.retryEvictedNodeDelete(nid, store.DeleteNodeMode) })
		}
		if err := sm.redisStore.deleteNodeStreamCounts(nodeID); err != nil {
			store, nid := sm.redisStore, nodeID
			retryRedisDeleteAsync("node_counts", nid, func() error { return sm.retryEvictedNodeDelete(nid, store.deleteNodeStreamCounts) })
		}
		sm.publishStateChange(StateChange{InstanceID: sm.instanceID, Entity: StateEntityNode, Operation: StateOpDelete, NodeID: nodeID})
		persistenceLock.Unlock()
	}
	if artifactRepo != nil {
		evictedAtMs := time.Now().UnixMilli()
		// Orphan with a DURABLE tombstone: advance the watermark to (currentFence, MaxInt64) so a
		// stale in-flight upsert from that fence can't commit afterward and resurrect the rows. A
		// node that never carried a fence orphans unversioned (0,0). A returning node's higher
		// fence still supersedes the tombstone.
		tomb := fenced
		sm.inventoryWriter.forget(nodeID)
		go func(nid string, t incOrder) {
			if err := artifactRepo.MarkNodeArtifactsOrphaned(context.Background(), nid, evictedAtMs, t.fence, t.seq); err != nil && stateLogger != nil {
				stateLogger.WithError(err).WithField("node_id", nid).Warn("Failed to orphan artifacts for evicted node (placement may stay present)")
			}
		}(nodeID, tomb)
	}
	if stateLogger != nil {
		stateLogger.WithField("node_id", nodeID).Info("Evicted disconnected node from state")
	}
	return nil
}

func (sm *StreamStateManager) deleteDurableNodeOutputs(nodeID string) {
	persistenceLock := sm.nodePersistenceLock(nodeID)
	persistenceLock.Lock()
	defer persistenceLock.Unlock()
	sm.mu.RLock()
	tombstone, exists := sm.evictedNodes[nodeID]
	sm.mu.RUnlock()
	if !exists {
		return
	}
	if sm.nodeRepo != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err := sm.nodeRepo.DeleteNodeOutputs(ctx, nodeID)
		cancel()
		if err != nil {
			if stateLogger != nil {
				stateLogger.WithError(err).WithField("node_id", nodeID).Warn("Failed to delete evicted node outputs")
			}
			return
		}
	}
	sm.mu.Lock()
	if current, exists := sm.evictedNodes[nodeID]; exists && current.at.Equal(tombstone.at) {
		current.durableDeleted = true
		sm.evictedNodes[nodeID] = current
	}
	sm.mu.Unlock()
}

// SetStalenessConfig overrides staleness thresholds for detection and checks.
func (sm *StreamStateManager) SetStalenessConfig(staleThreshold, checkInterval time.Duration) {
	sm.stalenessConfigMu.Lock()
	if staleThreshold > 0 {
		sm.staleThreshold = staleThreshold
	}
	if checkInterval > 0 {
		sm.stalenessCheckInterval = checkInterval
	}
	sm.stalenessConfigMu.Unlock()

	select {
	case sm.stalenessConfigRefreshC <- struct{}{}:
	default:
	}
}

func (sm *StreamStateManager) getStaleThreshold() time.Duration {
	sm.stalenessConfigMu.RLock()
	defer sm.stalenessConfigMu.RUnlock()
	return sm.staleThreshold
}

func (sm *StreamStateManager) getStalenessCheckInterval() time.Duration {
	sm.stalenessConfigMu.RLock()
	defer sm.stalenessConfigMu.RUnlock()
	return sm.stalenessCheckInterval
}

// Shutdown gracefully shuts down the state manager
func (sm *StreamStateManager) Shutdown() {
	// Shutdown may be called multiple times in tests.
	// stalenessChecker is a stop channel; closing twice panics.
	defer func() { _ = recover() }()
	close(sm.stalenessChecker)
	if sm.reconcileTicker != nil {
		sm.reconcileTicker.Stop()
	}
	select {
	case <-sm.reconcileStop:
		// already closed
	default:
		close(sm.reconcileStop)
	}
	if sm.redisCancel != nil {
		sm.redisCancel()
		sm.redisWg.Wait()
	}
	sm.inventoryWriter.stop()
}

// ConfigurePolicies applies policies and repos, then optionally rehydrates and starts reconciler
func (sm *StreamStateManager) ConfigurePolicies(cfg PoliciesConfig) {
	sm.mu.Lock()
	if cfg.WritePolicies != nil {
		sm.writePolicies = cfg.WritePolicies
	}
	if cfg.SyncPolicies != nil {
		sm.syncPolicies = cfg.SyncPolicies
	}
	if cfg.CachePolicies != nil {
		sm.cachePolicies = cfg.CachePolicies
	}
	sm.repos.Clips = cfg.ClipRepo
	sm.repos.DVR = cfg.DVRRepo
	sm.repos.Artifacts = cfg.ArtifactRepo
	sm.nodeRepo = cfg.NodeRepo
	sm.startReconcilerLocked()
	sm.mu.Unlock()

	if sm.shouldBootRehydrate() {
		_ = sm.Rehydrate(context.Background())
	}
}

func (sm *StreamStateManager) shouldBootRehydrate() bool {
	if p, ok := sm.syncPolicies[EntityClip]; ok && p.BootRehydrate {
		return true
	}
	if p, ok := sm.syncPolicies[EntityDVR]; ok && p.BootRehydrate {
		return true
	}
	return false
}

func (sm *StreamStateManager) startReconcilerLocked() {
	var interval time.Duration
	if p, ok := sm.syncPolicies[EntityClip]; ok {
		if p.ReconcileInterval > 0 && (interval == 0 || p.ReconcileInterval < interval) {
			interval = p.ReconcileInterval
		}
	}
	if p, ok := sm.syncPolicies[EntityDVR]; ok {
		if p.ReconcileInterval > 0 && (interval == 0 || p.ReconcileInterval < interval) {
			interval = p.ReconcileInterval
		}
	}
	if interval <= 0 {
		if sm.reconcileTicker != nil {
			sm.reconcileTicker.Stop()
			sm.reconcileTicker = nil
		}
		return
	}
	if sm.reconcileTicker != nil {
		sm.reconcileTicker.Reset(interval)
		return
	}
	sm.reconcileTicker = time.NewTicker(interval)
	go sm.runReconciler(sm.reconcileTicker)
}

func (sm *StreamStateManager) runReconciler(t *time.Ticker) {
	for {
		select {
		case <-t.C:
			_ = sm.Rehydrate(context.Background())
		case <-sm.reconcileStop:
			return
		}
	}
}

// Rehydrate refreshes in-memory state from durable repositories based on sync policies
func (sm *StreamStateManager) Rehydrate(ctx context.Context) error {
	start := time.Now()
	var rehydrateErr error

	// Nodes
	if sm.nodeRepo != nil {
		recs, err := sm.nodeRepo.ListAllNodes(ctx)
		if err != nil {
			rehydrateErr = err
			if stateLogger != nil {
				stateLogger.WithError(err).Warn("Failed to rehydrate nodes from repository")
			}
		} else {
			for _, r := range recs {
				sm.mergeRehydratedNode(r)
			}
		}

		maintenance, err := sm.nodeRepo.ListNodeMaintenance(ctx)
		if err != nil {
			if rehydrateErr == nil {
				rehydrateErr = err
			}
			if stateLogger != nil {
				stateLogger.WithError(err).Warn("Failed to rehydrate node maintenance modes")
			}
		} else {
			sm.mu.Lock()
			for _, rec := range maintenance {
				mode, modeErr := normalizeNodeOperationalMode(rec.Mode)
				if modeErr != nil {
					if stateLogger != nil {
						stateLogger.WithFields(logging.Fields{
							"node_id": rec.NodeID,
							"mode":    rec.Mode,
						}).Warn("Skipping invalid operational mode during rehydrate")
					}
					continue
				}
				node := sm.nodes[rec.NodeID]
				if node == nil {
					node = newNodeState(rec.NodeID)
					sm.nodes[rec.NodeID] = node
				}
				node.OperationalMode = mode
				node.OperationalModeSetBy = rec.SetBy
				node.OperationalModeVersion = rec.Version
			}
			sm.mu.Unlock()
		}
	}
	// DVR
	if sm.repos.DVR != nil {
		var recs []DVRRecord
		err := database.RetryPostgres(ctx, database.DefaultRetryAttempts, 25*time.Millisecond, func() error {
			var listErr error
			recs, listErr = sm.repos.DVR.ListAllDVR(ctx)
			return listErr
		})
		if err != nil {
			if rehydrateErr == nil {
				rehydrateErr = err
			}
			if stateLogger != nil {
				stateLogger.WithError(err).Warn("Failed to rehydrate DVR records")
			}
		} else {
			for _, r := range recs {
				if r.InternalName == "" || r.StorageNodeID == "" {
					continue
				}
				sm.UpdateStreamInstanceInfo(r.InternalName, r.StorageNodeID, map[string]any{
					"dvr_status":           r.Status,
					"dvr_hash":             r.Hash,
					"dvr_manifest_path":    r.ManifestPath,
					"dvr_duration_seconds": r.DurationSec,
					"dvr_size_bytes":       r.SizeBytes,
					"dvr_source_uri":       r.SourceURL,
				})
			}
		}
	}
	// Clips
	if sm.repos.Clips != nil {
		recs, err := sm.repos.Clips.ListActiveClips(ctx)
		if err != nil {
			if rehydrateErr == nil {
				rehydrateErr = err
			}
			if stateLogger != nil {
				stateLogger.WithError(err).Warn("Failed to rehydrate clip records")
			}
		} else {
			for _, r := range recs {
				if r.InternalName == "" || r.NodeID == "" {
					continue
				}
				sm.UpdateStreamInstanceInfo(r.InternalName, r.NodeID, map[string]any{
					"clip_status": r.Status,
					"clip_path":   r.StoragePath,
					"clip_size":   r.SizeBytes,
					"clip_hash":   r.ClipHash,
				})
			}
		}
	}
	// Artifacts (warm cache for FindNodesByArtifactHash) - memory only, no DB writes
	if sm.repos.Artifacts != nil {
		nodeArtifacts, err := sm.repos.Artifacts.ListAllNodeArtifacts(ctx)
		if err != nil {
			if rehydrateErr == nil {
				rehydrateErr = err
			}
			if stateLogger != nil {
				stateLogger.WithError(err).Warn("Failed to rehydrate artifact records")
			}
		} else {
			for nodeID, records := range nodeArtifacts {
				artifacts := make([]*ipcpb.StoredArtifact, 0, len(records))
				for _, r := range records {
					artifacts = append(artifacts, &ipcpb.StoredArtifact{
						ClipHash:     r.ArtifactHash,
						StreamName:   r.StreamName,
						FilePath:     r.FilePath,
						SizeBytes:    uint64(r.SizeBytes),
						CreatedAt:    r.CreatedAt,
						AccessCount:  uint64(r.AccessCount),
						LastAccessed: r.LastAccessed,
					})
				}
				sm.setNodeArtifactsMemoryOnly(nodeID, artifacts)
			}
		}
	}
	if rehydrateDurationObserve != nil {
		rehydrateDurationObserve(time.Since(start).Seconds(), map[string]string{"entity": "all"})
	}

	sm.rehydrateMu.Lock()
	sm.lastRehydrateAt = time.Now()
	if rehydrateErr != nil {
		sm.lastRehydrateErr = rehydrateErr.Error()
	} else {
		sm.lastRehydrateErr = ""
	}
	sm.rehydrateMu.Unlock()

	return rehydrateErr
}

// RehydrateStatus returns the last rehydrate attempt timestamp and error message (if any).
func (sm *StreamStateManager) RehydrateStatus() (time.Time, string) {
	sm.rehydrateMu.Lock()
	defer sm.rehydrateMu.Unlock()
	return sm.lastRehydrateAt, sm.lastRehydrateErr
}

// ApplyDVRProgress updates state and persists DVR progress by hash. The DB write is the durable
// promotion of a 'starting' recording into 'recording' and — on that FIRST transition — the atomic
// enqueue of the STATUS_RECORDING lifecycle event; its error is propagated (never discarded) so a
// lost recording event surfaces to the caller instead of leaving analytics stuck at STARTED.
//
// The durable write also authorizes and classifies the report. It rejects a node that is not this DVR's
// dispatch owner (error) and reports whether the write was APPLIED: applied=true only for an accepted
// active transition ('recording'); applied=false for a terminal/finalizing no-op. Stream-instance state
// is mirrored ONLY when the write applied and the canonical status is 'recording' — a late report
// against a terminal row is a no-op that leaves the instance mirror untouched — and only Foghorn's
// canonical 'recording' status is mirrored, never the advisory node-supplied `status`. Returns the
// applied result so callers (e.g. processDVRProgress) can gate their own sinks the same way.
//
// When write-through is disabled (memory-only rehydrate mode) there is no durable no-op to distinguish,
// so the mirror runs and applied is reported true.
func (sm *StreamStateManager) ApplyDVRProgress(ctx context.Context, dvrHash string, status string, sizeBytes uint64, segmentCount uint32, nodeID string) (bool, error) {
	applied := true
	canonicalStatus := "recording"
	if sm.repos.DVR != nil && sm.writePolicies[EntityDVR].Enabled && sm.writePolicies[EntityDVR].Mode == WriteThrough {
		a, current, progressErr := sm.repos.DVR.UpdateDVRProgressByHash(ctx, dvrHash, status, int64(sizeBytes), segmentCount, nodeID)
		if writeCounter != nil {
			writeCounter(map[string]string{"entity": "dvr", "op": "progress"})
		}
		if progressErr != nil {
			// Dispatch-owner rejection or durable write failure: do not mirror to stream-instance state.
			return false, progressErr
		}
		applied = a
		canonicalStatus = current
	}
	// Mirror ONLY an accepted active transition whose canonical status is 'recording'. A terminal no-op
	// (applied=false) leaves stream-instance state untouched so a late report cannot resurrect it.
	if applied && canonicalStatus == "recording" && sm.repos.DVR != nil {
		if internal, err := sm.repos.DVR.ResolveInternalNameByHash(ctx, dvrHash); err == nil && internal != "" {
			sm.UpdateStreamInstanceInfo(internal, nodeID, map[string]any{
				"dvr_status":        "recording",
				"dvr_segment_count": segmentCount,
				"dvr_size_bytes":    sizeBytes,
			})
		}
	}
	return applied, nil
}

// ApplyDVRStopped updates state and persists DVR completion by hash
func (sm *StreamStateManager) ApplyDVRStopped(ctx context.Context, dvrHash string, finalStatus string, durationSeconds int64, sizeBytes uint64, manifestPath string, errorMsg string, nodeID string) error {
	if sm.repos.DVR != nil && sm.writePolicies[EntityDVR].Enabled && sm.writePolicies[EntityDVR].Mode == WriteThrough {
		_ = sm.repos.DVR.UpdateDVRCompletionByHash(ctx, dvrHash, finalStatus, durationSeconds, int64(sizeBytes), manifestPath, errorMsg)
		if writeCounter != nil {
			writeCounter(map[string]string{"entity": "dvr", "op": "stopped"})
		}
	}
	if sm.repos.DVR != nil {
		if internal, err := sm.repos.DVR.ResolveInternalNameByHash(ctx, dvrHash); err == nil && internal != "" {
			sm.UpdateStreamInstanceInfo(internal, nodeID, map[string]any{
				"dvr_status":           finalStatus,
				"dvr_manifest_path":    manifestPath,
				"dvr_duration_seconds": durationSeconds,
				"dvr_size_bytes":       sizeBytes,
				"dvr_error":            errorMsg,
			})
		}
	}
	return nil
}

// NodeLifecycleHealthy is the node health Foghorn records for a lifecycle
// report. An explicit mist_api_reachable=false overrides is_healthy: a node
// whose Mist controller API stopped answering cannot start pushes, processes
// or sessions, so it must leave placement even when its resource metrics look
// fine. An unset field (older sidecars) defers to is_healthy.
func NodeLifecycleHealthy(update *ipcpb.NodeLifecycleUpdate) bool {
	if update == nil || !update.GetIsHealthy() {
		return false
	}
	return update.MistApiReachable == nil || update.GetMistApiReachable()
}

// ApplyNodeLifecycle updates node info/metrics and persists outputs/base_url if configured
func (sm *StreamStateManager) ApplyNodeLifecycle(ctx context.Context, update *ipcpb.NodeLifecycleUpdate) error {
	if update == nil {
		return nil
	}
	ramTotal, ramUsed, _, _ := mist.NodeMemoryBytes(update)
	// Update in-memory node info and metrics
	var latPtr, lonPtr *float64
	if geo.IsValidLatLon(update.GetLatitude(), update.GetLongitude()) {
		v := update.GetLatitude()
		latPtr = &v
		lon := update.GetLongitude()
		lonPtr = &lon
	}
	healthy := NodeLifecycleHealthy(update)
	sm.SetNodeMistPackageProof(update.GetNodeId(), update.GetMistPackageProof())
	sm.SetNodeLocalWarmupCheck(update.GetNodeId(), update.GetLocalWarmupCheck())
	sm.TouchNode(update.GetNodeId(), healthy)
	sm.SetNodeInfoWithPlaybackFormats(update.GetNodeId(), update.GetBaseUrl(), healthy, latPtr, lonPtr, update.GetLocation(), update.GetOutputsJson(), nil, update.GetPlaybackFormats())
	sm.SetNodeRuntimeInfo(update.GetNodeId(), update.GetDeployMode(), update.GetOs(), update.GetArch(), update.GetOnnxProfile())
	sm.SetNodeProvisionedConfig(update.GetNodeId(), update.GetProvisionedConfig())
	sm.SetNodeHostFacts(update.GetNodeId(), update.GetHostFacts())
	sm.SetNodeMediaIndexRules(update.GetNodeId(), update.GetMediaIndexRules())
	sm.setNodeDiskUsageForLifecycle(update.GetNodeId(), update.GetDiskTotalBytes(), update.GetDiskUsedBytes())
	budget, up, yielding, down := sm.nodeCapacityObservation(update)
	sm.updateNodeMetrics(update.GetNodeId(), NodeMetrics{
		CPU:           float64(update.GetCpuTenths()) / 10.0,
		RAMMax:        float64(ramTotal),
		RAMCurrent:    float64(ramUsed),
		UpSpeed:       up,
		DownSpeed:     down,
		BWLimit:       budget,
		CapIngest:     update.GetCapabilities() != nil && update.GetCapabilities().GetIngest(),
		CapEdge:       update.GetCapabilities() != nil && update.GetCapabilities().GetEdge(),
		CapStorage:    update.GetCapabilities() != nil && update.GetCapabilities().GetStorage(),
		CapProcessing: update.GetCapabilities() != nil && update.GetCapabilities().GetProcessing(),
		Roles: func() []string {
			if update.GetCapabilities() == nil {
				return nil
			}
			return update.GetCapabilities().GetRoles()
		}(),
		StorageCapacityBytes: func() uint64 {
			if update.GetLimits() == nil {
				return 0
			}
			return update.GetLimits().GetStorageCapacityBytes()
		}(),
		StorageUsedBytes: func() uint64 {
			if update.GetLimits() == nil {
				return 0
			}
			return update.GetLimits().GetStorageUsedBytes()
		}(),
		ProcessingClasses: ProcessingClassesFromLimits(update.GetLimits()),
	}, yielding, update.ProcessingMemoryBudgetBytes)

	if update.ObservedValid == nil || update.GetObservedValid() {
		if err := sm.SettleNodeBandwidth(ctx, update.GetNodeId(), update.GetSampleWindowStartMs(), update.GetSampleWindowEndMs(), time.Now()); err != nil {
			return err
		}
	}
	// Write-through: persist outputs/base_url and lifecycle snapshot if policy allows
	if sm.nodeRepo != nil {
		if update.GetOutputsJson() != "" {
			persistenceLock := sm.nodePersistenceLock(update.GetNodeId())
			persistenceLock.Lock()
			sm.mu.RLock()
			_, evicted := sm.evictedNodes[update.GetNodeId()]
			sm.mu.RUnlock()
			if !evicted {
				if err := sm.nodeRepo.UpsertNodeOutputs(ctx, update.GetNodeId(), update.GetBaseUrl(), update.GetOutputsJson(), playbackFormatsJSON(update.GetPlaybackFormats())); err != nil && stateLogger != nil {
					stateLogger.WithError(err).WithField("node_id", update.GetNodeId()).Warn("Failed to persist node outputs")
				}
			}
			persistenceLock.Unlock()
		}
		sm.queueNodeLifecycleWrite(update)
	}
	return nil
}

func (sm *StreamStateManager) SetNodeRuntimeInfo(nodeID, deployMode, osName, arch, onnxProfile string) {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	n := sm.nodes[nodeID]
	if n == nil {
		n = newNodeState(nodeID)
		sm.nodes[nodeID] = n
	}
	if deployMode = strings.TrimSpace(deployMode); deployMode != "" {
		n.DeployMode = deployMode
	}
	if osName = strings.TrimSpace(osName); osName != "" {
		n.OS = osName
	}
	if arch = strings.TrimSpace(arch); arch != "" {
		n.Arch = arch
	}
	if onnxProfile = strings.TrimSpace(onnxProfile); onnxProfile != "" {
		n.ONNXProfile = onnxProfile
	}
}

// SetNodeProvisionedConfig records the edge config marker a node reported.
// A report without a marker (the restart announcement, or an older sidecar)
// keeps the recorded value, like the other runtime fields.
func (sm *StreamStateManager) SetNodeProvisionedConfig(nodeID string, cfg *ipcpb.EdgeProvisionedConfig) {
	if strings.TrimSpace(nodeID) == "" || cfg == nil {
		return
	}
	sm.mu.Lock()
	defer sm.mu.Unlock()
	n := sm.nodes[nodeID]
	if n == nil {
		n = newNodeState(nodeID)
		sm.nodes[nodeID] = n
	}
	n.ProvisionedConfigCLIVersion = strings.TrimSpace(cfg.GetCliVersion())
	n.ProvisionedConfigDigest = strings.TrimSpace(cfg.GetDigest())
	n.ProvisionedConfigRenderDigest = strings.TrimSpace(cfg.GetRenderDigest())
}

// SetNodeHostFacts records the host facts a node reported. A report without
// them (the restart announcement, or an older sidecar) keeps the recorded
// facts.
func (sm *StreamStateManager) SetNodeHostFacts(nodeID string, facts *ipcpb.EdgeHostFacts) {
	if strings.TrimSpace(nodeID) == "" || facts == nil {
		return
	}
	copied := proto.CloneOf(facts)
	sm.mu.Lock()
	defer sm.mu.Unlock()
	n := sm.nodes[nodeID]
	if n == nil {
		n = newNodeState(nodeID)
		sm.nodes[nodeID] = n
	}
	n.HostFacts = copied
}

// SetNodeCPUCores records the CPU count the node's Helmsman registered with.
// A registration without one keeps the recorded count.
func (sm *StreamStateManager) SetNodeCPUCores(nodeID string, cores int) {
	if strings.TrimSpace(nodeID) == "" || cores <= 0 {
		return
	}
	sm.mu.Lock()
	n := sm.nodes[nodeID]
	if n == nil {
		n = newNodeState(nodeID)
		sm.nodes[nodeID] = n
	}
	if n.CPUCores == cores {
		sm.mu.Unlock()
		return
	}
	before := n.processingHost()
	n.CPUCores = cores
	freed := processingClassesFreed(before, n.ProcessingClasses, n.processingHost(), n.ProcessingClasses)
	payload := marshalNodeState(n)
	sm.mu.Unlock()
	sm.persistNodeWriteThrough(nodeID, payload)
	if freed {
		sm.processingCapacityChanged(nodeID)
	}
}

// SetNodeMistPackageProofReported records whether the node's Helmsman
// registered as one that checks the installed MistServer and reports the
// proof. Every registration replaces it.
func (sm *StreamStateManager) SetNodeMistPackageProofReported(nodeID string, reported bool) {
	if strings.TrimSpace(nodeID) == "" {
		return
	}
	sm.mu.Lock()
	defer sm.mu.Unlock()
	n := sm.nodes[nodeID]
	if n == nil {
		n = newNodeState(nodeID)
		sm.nodes[nodeID] = n
	}
	n.MistPackageProofReported = reported
	n.MistPackageProofReportedAt = time.Now()
}

// SetNodeMistPackageProof records the newest check of the installed
// MistServer a node reported. A report without one (the restart announcement,
// or a Helmsman before its first check) keeps the recorded proof.
func (sm *StreamStateManager) SetNodeMistPackageProof(nodeID string, proof *ipcpb.MistPackageProof) {
	if strings.TrimSpace(nodeID) == "" || proof == nil {
		return
	}
	copied := proto.CloneOf(proof)
	sm.mu.Lock()
	defer sm.mu.Unlock()
	n := sm.nodes[nodeID]
	if n == nil {
		n = newNodeState(nodeID)
		sm.nodes[nodeID] = n
	}
	n.MistPackageProof = copied
	n.MistPackageProofAt = time.Now()
}

// SetNodeLocalWarmupCheckReported records whether the node's Helmsman
// registered as one that answers LocalWarmupCheckRequest. Every registration
// replaces it.
func (sm *StreamStateManager) SetNodeLocalWarmupCheckReported(nodeID string, reported bool) {
	if strings.TrimSpace(nodeID) == "" {
		return
	}
	sm.mu.Lock()
	defer sm.mu.Unlock()
	n := sm.nodes[nodeID]
	if n == nil {
		n = newNodeState(nodeID)
		sm.nodes[nodeID] = n
	}
	n.LocalWarmupCheckReported = reported
	n.LocalWarmupCheckReportedAt = time.Now()
}

// SetNodeLocalWarmupCheck records the newest check of its own endpoint a
// node reported. A report without one keeps the recorded check.
func (sm *StreamStateManager) SetNodeLocalWarmupCheck(nodeID string, check *ipcpb.LocalWarmupCheck) {
	if strings.TrimSpace(nodeID) == "" || check == nil {
		return
	}
	copied := proto.CloneOf(check)
	sm.mu.Lock()
	defer sm.mu.Unlock()
	n := sm.nodes[nodeID]
	if n == nil {
		n = newNodeState(nodeID)
		sm.nodes[nodeID] = n
	}
	n.LocalWarmupCheck = copied
	n.LocalWarmupCheckAt = time.Now()
}

func (sm *StreamStateManager) queueNodeLifecycleWrite(update *ipcpb.NodeLifecycleUpdate) {
	if sm.nodeRepo == nil || update == nil {
		return
	}
	// The processor enriches and strips this report after queuing it. Delayed
	// persistence and its retries must own all mutable fields they serialize.
	snapshot := proto.CloneOf(update)
	// The inventory writer persists artifacts to foghorn.artifact_nodes. In the lifecycle row they
	// would rewrite the node's whole inventory on every report, through the foreground pool.
	snapshot.Artifacts = nil
	sm.nodeLifecycleBatchMu.Lock()
	sm.nodeLifecycleBatch = append(sm.nodeLifecycleBatch, snapshot)

	if len(sm.nodeLifecycleBatch) >= sm.nodeLifecycleBatchSize {
		batch := sm.nodeLifecycleBatch
		sm.nodeLifecycleBatch = nil
		if sm.nodeLifecycleBatchTimer != nil {
			sm.nodeLifecycleBatchTimer.Stop()
			sm.nodeLifecycleBatchTimer = nil
		}
		sm.nodeLifecycleBatchMu.Unlock()
		sm.flushNodeLifecycleBatch(batch)
		return
	}

	if sm.nodeLifecycleBatchTimer == nil {
		sm.nodeLifecycleBatchTimer = time.AfterFunc(sm.nodeLifecycleBatchFlushInterval, sm.flushNodeLifecycleBatchFromTimer)
	}
	sm.nodeLifecycleBatchMu.Unlock()
}

func (sm *StreamStateManager) flushNodeLifecycleBatchFromTimer() {
	sm.flushNodeLifecycleBatch(nil)
}

func (sm *StreamStateManager) flushNodeLifecycleBatch(batch []*ipcpb.NodeLifecycleUpdate) {
	if sm.nodeRepo == nil {
		return
	}
	if batch == nil {
		sm.nodeLifecycleBatchMu.Lock()
		batch = sm.nodeLifecycleBatch
		sm.nodeLifecycleBatch = nil
		sm.nodeLifecycleBatchTimer = nil
		sm.nodeLifecycleBatchMu.Unlock()
	}
	if len(batch) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := database.RetryPostgres(ctx, database.DefaultRetryAttempts, 25*time.Millisecond, func() error {
		return sm.nodeRepo.UpsertNodeLifecycles(ctx, batch)
	}); err != nil && stateLogger != nil {
		stateLogger.WithError(err).Warn("Failed to batch upsert node lifecycle updates")
	}
	if err := database.RetryPostgres(ctx, database.DefaultRetryAttempts, 25*time.Millisecond, func() error {
		return sm.nodeRepo.UpsertNodeComponents(ctx, batch)
	}); err != nil && stateLogger != nil {
		stateLogger.WithError(err).Warn("Failed to upsert node component versions")
	}
}

// === Policy and repository types ===

type EntityType string

const (
	EntityClip EntityType = "clip"
	EntityDVR  EntityType = "dvr"
)

type WriteMode string

const (
	WriteThrough WriteMode = "write_through"
	WriteBack    WriteMode = "write_back"
)

type WritePolicy struct {
	Enabled bool
	Mode    WriteMode
}

type SyncPolicy struct {
	BootRehydrate     bool
	ReconcileInterval time.Duration
}

type CachePolicy struct {
	TTL                  time.Duration
	StaleWhileRevalidate time.Duration
	NegativeTTL          time.Duration
	MaxEntries           int
	Strategy             string
}

type PoliciesConfig struct {
	WritePolicies map[EntityType]WritePolicy
	SyncPolicies  map[EntityType]SyncPolicy
	CachePolicies map[string]CachePolicy
	ClipRepo      ClipRepository
	DVRRepo       DVRRepository
	NodeRepo      NodeRepository
	ArtifactRepo  ArtifactRepository
}

// Records used by repositories

type ClipRecord struct {
	ClipHash        string
	TenantID        string
	InternalName    string
	NodeID          string
	Status          string
	StoragePath     string
	SizeBytes       int64
	StorageLocation string
}

type DVRRecord struct {
	Hash          string
	TenantID      string
	InternalName  string
	StorageNodeID string
	SourceURL     string
	Status        string
	DurationSec   int64
	SizeBytes     int64
	ManifestPath  string
}

type NodeRecord struct {
	NodeID      string
	BaseURL     string
	OutputsJSON string
	// PlaybackFormatsJSON is the node's typed playback format catalog as
	// protojson, "" when its sidecar sent none.
	PlaybackFormatsJSON string
	LastUpdated         time.Time
}

type NodeMaintenanceRecord struct {
	NodeID  string
	Mode    NodeOperationalMode
	SetAt   time.Time
	SetBy   string
	Version int64
}

// Repository interfaces

type ClipRepository interface {
	ListActiveClips(ctx context.Context) ([]ClipRecord, error)
	ResolveInternalNameByRequestID(ctx context.Context, requestID string) (string, error)
	// NeedsDtshSync returns true if the clip is synced to S3 but .dtsh wasn't included
	NeedsDtshSync(ctx context.Context, clipHash string) bool
}

type DVRRepository interface {
	ListAllDVR(ctx context.Context) ([]DVRRecord, error)
	ResolveInternalNameByHash(ctx context.Context, dvrHash string) (string, error)
	UpdateDVRProgressByHash(ctx context.Context, dvrHash string, status string, sizeBytes int64, segmentCount uint32, nodeID string) (applied bool, currentStatus string, err error)
	UpdateDVRCompletionByHash(ctx context.Context, dvrHash string, finalStatus string, durationSeconds int64, sizeBytes int64, manifestPath string, errorMsg string) error
}

type NodeRepository interface {
	ListAllNodes(ctx context.Context) ([]NodeRecord, error)
	ListNodeMaintenance(ctx context.Context) ([]NodeMaintenanceRecord, error)
	DeleteNodeOutputs(ctx context.Context, nodeID string) error
	// UpsertNodeOutputs saves a node's outputs and its typed playback format
	// catalog; an empty playbackFormatsJSON stores none.
	UpsertNodeOutputs(ctx context.Context, nodeID string, baseURL string, outputsJSON string, playbackFormatsJSON string) error
	UpsertNodeLifecycles(ctx context.Context, updates []*ipcpb.NodeLifecycleUpdate) error
	UpsertNodeComponents(ctx context.Context, updates []*ipcpb.NodeLifecycleUpdate) error
	// UpsertNodeMaintenance saves a mode over any other and returns its version.
	UpsertNodeMaintenance(ctx context.Context, nodeID string, mode NodeOperationalMode, setBy string) (int64, error)
	// SetNodeMaintenanceIfOwned saves the update flow's mode only over
	// readVersion and over a mode setBy set or the normal mode; saved is false
	// when the saved mode is another.
	SetNodeMaintenanceIfOwned(ctx context.Context, nodeID string, mode NodeOperationalMode, setBy string, readVersion int64) (version int64, saved bool, err error)
}

type NodeArtifactDeletionOutcome string

const (
	NodeArtifactDeletionApplied       NodeArtifactDeletionOutcome = "applied"
	NodeArtifactDeletionFenced        NodeArtifactDeletionOutcome = "fenced"
	NodeArtifactDeletionAbsent        NodeArtifactDeletionOutcome = "absent"
	NodeArtifactDeletionParentMissing NodeArtifactDeletionOutcome = "parent_missing"
)

// ArtifactRepository handles persistence of artifact registry (clips/DVR on storage nodes)
type ArtifactRepository interface {
	// UpsertArtifacts inserts or updates artifacts for a node, and marks stale artifacts as orphaned
	UpsertArtifacts(ctx context.Context, nodeID string, artifacts []ArtifactRecord) error
	// WriteNodeInventory persists one full versioned inventory snapshot for a node.
	WriteNodeInventory(ctx context.Context, nodeID string, artifacts []ArtifactRecord) (NodeInventoryWrite, error)
	// RefreshNodesPresence refreshes presence for several nodes' unchanged snapshots without
	// rewriting their copies, then runs the stale-copy sweep of the refreshed nodes, and returns one
	// result per node in the given order.
	RefreshNodesPresence(ctx context.Context, nodes []NodePresenceRefresh) []NodePresenceResult
	// RaiseArtifactReportStats applies reported access statistics to their artifacts.
	RaiseArtifactReportStats(ctx context.Context, artifacts []ArtifactRecord) error
	// ArtifactsNeedingDtshSync returns the reported artifacts, given with their local index
	// version, whose .dtsh index still has to be synced or is stored in an older version.
	ArtifactsNeedingDtshSync(ctx context.Context, reported map[string]*int64) ([]DtshSyncNeed, error)

	// Sync tracking methods for dual-storage architecture
	// GetArtifactSyncInfo retrieves sync status for an artifact (across all nodes)
	GetArtifactSyncInfo(ctx context.Context, artifactHash string) (*ArtifactSyncInfo, error)
	// SetSyncStatus updates sync status and S3 URL for an artifact
	SetSyncStatus(ctx context.Context, artifactHash, status, s3URL string) error
	// AddCachedNode adds a node to the cached_nodes array for an artifact
	AddCachedNode(ctx context.Context, artifactHash, nodeID string) error
	// AddCachedNodeWithPath updates cache tracking with file path and size info.
	AddCachedNodeWithPath(ctx context.Context, artifactHash, nodeID, filePath string, sizeBytes int64) error
	// RegisterOriginArtifact marks a node as the origin (canonical full-file
	// holder) for an artifact. Called by finalizer RPCs that wrote the file
	// to disk. complete=true flips is_complete to authoritative-true; pass
	// false at recording start (DVR) to record the row before finalization.
	// Origin-wins semantics: once role='origin' is set, subsequent cache
	// upserts on the same (artifact, node) cannot downgrade it.
	RegisterOriginArtifact(ctx context.Context, artifactHash, nodeID, filePath string, sizeBytes int64, complete bool) error
	// ListOriginNodes returns node IDs that hold the canonical full file
	// for an artifact and have is_complete=true. Empty when no peer-relay
	// fallback is available.
	ListOriginNodes(ctx context.Context, artifactHash string) ([]string, error)
	// IsSynced returns true if the artifact is synced to S3
	IsSynced(ctx context.Context, artifactHash string) (bool, error)
	// GetCachedAt retrieves the cached_at timestamp (Unix ms) for calculating warm duration
	GetCachedAt(ctx context.Context, artifactHash string) (int64, error)
	// ListAllNodeArtifacts returns all non-orphaned artifacts grouped by node ID (for rehydration)
	ListAllNodeArtifacts(ctx context.Context) (map[string][]ArtifactRecord, error)
	// MarkNodeArtifactsOrphaned sets is_orphaned=true for a node's copies on the explicit
	// eviction/disconnect path (NOT report-driven negative diff). reportedAtMs (UnixMilli) is the emitted
	// LOST events' timestamp; 0 falls back to emit-time. reportFence + reportSeq are the ordering
	// identity: an orphan that loses the atomic CAS to the last applied (fence, seq) is dropped as stale
	// (0 fence / 0 seq = unversioned, always applies).
	MarkNodeArtifactsOrphaned(ctx context.Context, nodeID string, reportedAtMs int64, reportFence, reportSeq int64) error
	// DeleteNodeArtifact removes one node's local-copy row on explicit deletion/eviction
	// and emits a LOST placement in the same transaction. Its result distinguishes a
	// newer node-clock placement fence from an already-absent copy or missing parent.
	DeleteNodeArtifact(ctx context.Context, artifactHash, nodeID string, nodeClockDeletedAtMs int64) (NodeArtifactDeletionOutcome, error)
	// ReconcileNodeCopies emits GAINED for present copies that have never been emitted
	// (last_emitted_version=0) — boot seed + non-emitting-writer healing. Idempotent and
	// safe on every replica; returns the number of copies emitted.
	ReconcileNodeCopies(ctx context.Context) (int, error)
	// RefreshNodeCopy synchronously emits GAINED for one present copy whose analytics
	// projection is absent (last_emitted_version=0) — called by writers that restore/create
	// presence outside the transactional emit paths, so the transition lands immediately
	// (reconciliation is only the backstop). Locked (FOR UPDATE) and idempotent.
	RefreshNodeCopy(ctx context.Context, artifactHash, nodeID string) error
	// RegisterDVRRecordingOrigin registers the DVR recording node as origin (with
	// base_url) through the atomic transition path so a cache→origin promotion emits
	// UPDATED. Keeps the parent DVR row incomplete.
	RegisterDVRRecordingOrigin(ctx context.Context, artifactHash, nodeID, baseURL string) error
	// NeedsDtshSync returns true if the VOD artifact is synced to S3 but .dtsh wasn't included.
	// Chapter-VOD artifacts depend on this catch-up path to flip dtsh_synced=true so the chapter
	// row can advance from finalized → frozen → reclaimed without waiting for a viewer.
	NeedsVODDtshSync(ctx context.Context, artifactHash string) bool
}

// ArtifactRecord represents an artifact (clip or DVR) stored on a node
type ArtifactRecord struct {
	ArtifactHash string
	ArtifactType string // "clip" or "dvr"
	StreamName   string
	FilePath     string
	SizeBytes    int64
	CreatedAt    int64 // Unix timestamp
	SegmentCount int   // DVR only
	SegmentBytes int64 // DVR only
	HasDtsh      bool  // True if .dtsh index file exists locally
	AccessCount  int64
	LastAccessed int64 // Unix timestamp
	// Role identifies which presence model this report describes.
	// "origin" rows are written by the sidecar that finalized the file
	// and are eligible to serve cross-cluster peer-relay reads when
	// IsComplete=true. "cache" rows (default for poller reports) are a
	// synced pulled copy of the whole file; IsComplete marks it full.
	// Read-through block caches (`<asset>.blocks/`) are NOT reported here
	// at all — the poller skips directories — so no row represents partial
	// cache content. Empty string is treated as "cache" by the repo.
	Role       string
	IsComplete bool
	// ReportedAtMs is the node wall-clock (UnixMilli) captured atomically with this
	// node report. It is the node-copy event's *timestamp* (event time), NOT its
	// ordering key — the analytics current-state projection is versioned by the
	// monotonic sequence (see enqueueNodeCopies), not this value. Zero means a legacy
	// report with no comparable node-clock timestamp and keeps deletion fencing permissive.
	ReportedAtMs int64
	// ReportConnectionFence + ReportSeq are the report's ordering identity: the ownership fence
	// Foghorn issued to the delivering control connection + the sidecar's per-connection sequence.
	// The durable upsert's atomic CAS drops a report that loses to the last applied (fence, seq) for
	// the node, so out-of-order goroutine commits can't let a stale report overwrite newer placement.
	// 0 fence / 0 seq = unversioned (always applied; watermark untouched — internal/eviction path).
	ReportConnectionFence int64
	ReportSeq             int64
}

// ArtifactSyncInfo represents sync tracking state for an artifact
type ArtifactSyncInfo struct {
	ArtifactHash    string
	ArtifactType    string
	LifecycleStatus string   // ready, deleted, expired, aborted, etc.
	SyncStatus      string   // pending, in_progress, synced, failed
	S3URL           string   // S3 location when synced
	CachedNodes     []string // Node IDs with local copies
	LastSyncAttempt int64    // Unix timestamp
	SyncError       string
	CachedAt        int64 // When asset was last cached locally (Unix timestamp ms)
}

// =============================================================================
// Virtual Viewer Lifecycle Methods (Option B: Full Per-Session Tracking)
// =============================================================================

// Virtual viewers and the AddBandwidth/PendingRedirects they derive are this
// instance's own routing state. Their operations never publish the node
// snapshot: receivers drop those fields (mergeIncomingNode), and a snapshot
// published from here would carry this instance's copy of the facts the node
// owner reports, which can be older than what peers already hold.

// CreateVirtualViewer creates a new PENDING virtual viewer when a redirect is issued.
// Returns the viewer ID for correlation.
func (sm *StreamStateManager) CreateVirtualViewer(nodeID, streamName, clientIP string) string {
	id := uuid.New().String()
	if !sm.ReservePendingViewer(id, nodeID, streamName) {
		return ""
	}
	sm.mu.Lock()
	if viewer := sm.virtualViewers[id]; viewer != nil {
		viewer.ClientIP = clientIP
	}
	sm.mu.Unlock()
	return id
}

// EnsurePendingVirtualViewer creates a PENDING virtual viewer unless this client already has one.
func (sm *StreamStateManager) EnsurePendingVirtualViewer(nodeID, streamName, clientIP string) (string, bool) {
	sm.mu.Lock()

	for _, viewerID := range sm.viewersByNode[nodeID] {
		viewer := sm.virtualViewers[viewerID]
		if viewer == nil || viewer.StreamName != streamName || viewer.ClientIP != clientIP {
			continue
		}
		if viewer.State == VirtualViewerPending || viewer.State == VirtualViewerActive {
			sm.mu.Unlock()
			return viewer.ID, false
		}
	}

	sm.mu.Unlock()
	viewerID := sm.CreateVirtualViewer(nodeID, streamName, clientIP)
	return viewerID, viewerID != ""
}

// ReservePendingViewer records a live viewer this cell prepared for one of its
// nodes, under the preparation's attempt ID. The viewer's playback URL carries
// that ID, so its connection activates this reservation; until then the node
// carries the viewer's estimated bandwidth. A repeated ID is a no-op, so a
// retried preparation reserves once.
func (sm *StreamStateManager) ReservePendingViewer(viewerID, nodeID, streamName string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	created, err := sm.prepareViewerBandwidth(ctx, viewerID, nodeID, streamName)
	if !errors.Is(err, ErrNodeEgressCapacityExhausted) {
		reportBandwidthError("reserve viewer", nodeID, err)
	}
	return created
}

// PrepareViewerBandwidth reserves a serving attempt and records its correlation
// locally. A refusal is ErrNodeEgressCapacityExhausted, ErrNodeNotConnected or
// ErrViewerSessionOtherStream; any other error is the bandwidth store's.
func (sm *StreamStateManager) PrepareViewerBandwidth(ctx context.Context, viewerID, nodeID, streamName string) error {
	_, err := sm.prepareViewerBandwidth(ctx, viewerID, nodeID, streamName)
	return err
}

func (sm *StreamStateManager) prepareViewerBandwidth(ctx context.Context, viewerID, nodeID, streamName string) (created bool, err error) {
	if viewerID == "" || nodeID == "" || streamName == "" {
		return false, errors.New("viewer bandwidth identity is required")
	}
	// The reservation runs without the state lock, so another stream can take
	// the ID meanwhile. The second pass then uses this stream's own ID.
	for range 2 {
		sm.mu.RLock()
		id := sm.viewerIDForStreamLocked(viewerID, nodeID, streamName)
		sm.mu.RUnlock()
		id, result, reserveErr := sm.reserveViewerBandwidth(ctx, id, nodeID, streamName)
		if reserveErr != nil {
			return false, reserveErr
		}
		sm.mu.Lock()
		if sm.viewerIDForStreamLocked(id, nodeID, streamName) == id {
			existing := sm.virtualViewerForNodeLocked(id, nodeID) != nil
			if !existing {
				key := sm.virtualViewerKeyLocked(id, nodeID)
				sm.createVirtualViewerWithIDLocked(id, nodeID, streamName, "")
				if result.Entry != nil {
					sm.virtualViewers[key].EstBandwidth = result.Entry.Bytes
				}
			}
			sm.mu.Unlock()
			return !existing, nil
		}
		sm.mu.Unlock()
		cleanupCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		releaseErr := sm.ReleasePendingNodeBandwidth(cleanupCtx, id, nodeID)
		cancel()
		if releaseErr != nil {
			return false, releaseErr
		}
	}
	return false, ErrViewerSessionOtherStream
}

// viewerStreamNamespace scopes the IDs streamViewerID derives.
var viewerStreamNamespace = uuid.MustParse("5f0c1f5e-0f0c-4c36-9f2b-6a1f3a7d9f10")

// streamViewerID is the ID a playback session uses on one stream when the
// session's own ID already serves another stream. Every replica derives the
// same ID, so the viewer keeps one reservation in the cell.
func streamViewerID(viewerID, streamName string) string {
	return uuid.NewSHA1(viewerStreamNamespace, []byte(viewerID+"\x00"+streamName)).String()
}

// viewerIDForStreamLocked returns the ID that identifies viewerID's playback of
// streamName: viewerID itself, or the stream's own ID when this replica knows
// viewerID as a viewer of another stream. A player can present one session on
// two streams, because MistServer keeps the session token in a cookie. A viewer
// that started under the stream's own ID keeps it after the other stream's
// viewer is forgotten.
func (sm *StreamStateManager) viewerIDForStreamLocked(viewerID, nodeID, streamName string) string {
	if viewerID == "" {
		return ""
	}
	own := streamViewerID(viewerID, streamName)
	if sm.virtualViewerForNodeLocked(own, nodeID) != nil {
		return own
	}
	if v := sm.virtualViewers[viewerID]; v != nil && v.StreamName != streamName {
		return own
	}
	if v := sm.virtualViewerForNodeLocked(viewerID, nodeID); v != nil && v.StreamName != streamName {
		return own
	}
	return viewerID
}

// reserveViewerBandwidth reserves one viewer's estimated egress and returns the
// ID it is held under: viewerID, or the stream's own ID when the cell already
// holds viewerID for another stream.
func (sm *StreamStateManager) reserveViewerBandwidth(ctx context.Context, viewerID, nodeID, streamName string) (string, bandwidthResult, error) {
	estimate := sm.EstimateStreamBandwidth(nodeID, streamName)
	for _, id := range []string{viewerID, streamViewerID(viewerID, streamName)} {
		result, err := sm.reserveNodeBandwidth(ctx, id, nodeID, streamName, BandwidthEgress, estimate)
		switch {
		case err != nil:
			return "", bandwidthResult{}, err
		case result.Allowed:
			return id, result, nil
		case result.NodeEvicted:
			return "", bandwidthResult{}, ErrNodeNotConnected
		case result.Entry == nil:
			return "", bandwidthResult{}, ErrNodeEgressCapacityExhausted
		}
		// A refusal that names an entry means the ID is held for other traffic.
	}
	return "", bandwidthResult{}, ErrViewerSessionOtherStream
}

// HoldViewerBandwidth reserves and activates the egress of a viewer that is
// connecting now, or finds the hold its playback already has, and returns the
// ID it is held under. Refusals are those of PrepareViewerBandwidth.
func (sm *StreamStateManager) HoldViewerBandwidth(ctx context.Context, viewerID, nodeID, streamName string) (string, error) {
	sm.mu.RLock()
	id := sm.viewerIDForStreamLocked(viewerID, nodeID, streamName)
	sm.mu.RUnlock()
	id, _, err := sm.reserveViewerBandwidth(ctx, id, nodeID, streamName)
	if err != nil {
		return "", err
	}
	active, err := sm.ActivateNodeBandwidth(ctx, id, nodeID)
	if err != nil {
		return "", err
	}
	if !active {
		return "", ErrNodeEgressCapacityExhausted
	}
	return id, nil
}

// Playback IDs are shared by primary and fallback URLs; each serving node owns
// a separate virtual viewer and Redis reservation for that playback.
func (sm *StreamStateManager) virtualViewerKeyLocked(viewerID, nodeID string) string {
	scoped := nodeID + "\x00" + viewerID
	if sm.virtualViewers[scoped] != nil {
		return scoped
	}
	if v := sm.virtualViewers[viewerID]; v != nil && v.NodeID != nodeID {
		return scoped
	}
	return viewerID
}

func (sm *StreamStateManager) virtualViewerForNodeLocked(viewerID, nodeID string) *VirtualViewer {
	v := sm.virtualViewers[sm.virtualViewerKeyLocked(viewerID, nodeID)]
	if v != nil && v.NodeID == nodeID {
		return v
	}
	return nil
}

// ReleasePendingViewer drops only this preparation's unconsumed reservation.
// An already connected viewer and other attempts retain their accounting.
func (sm *StreamStateManager) ReleasePendingViewer(viewerID, nodeID, streamName string) {
	sm.mu.Lock()
	viewerID = sm.viewerIDForStreamLocked(viewerID, nodeID, streamName)
	viewer := sm.virtualViewerForNodeLocked(viewerID, nodeID)
	if viewer == nil || viewer.State != VirtualViewerPending || viewer.NodeID != nodeID || viewer.StreamName != streamName {
		sm.mu.Unlock()
		return
	}
	viewer.State = VirtualViewerAbandoned
	viewer.DisconnectTime = time.Now()
	sm.reconcilePendingViewersLocked(nodeID)
	sm.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	reportBandwidthError("release pending viewer", nodeID, sm.ReleasePendingNodeBandwidth(ctx, viewerID, nodeID))
}

func (sm *StreamStateManager) createVirtualViewerWithIDLocked(viewerID, nodeID, streamName, clientIP string) string {
	// Ensure node exists
	node := sm.nodes[nodeID]
	if node == nil {
		node = newNodeState(nodeID)
		sm.nodes[nodeID] = node
	}

	// Calculate estimated bandwidth for this viewer
	estBW := sm.estimateStreamBandwidthLocked(nodeID, streamName)

	// Create the virtual viewer
	viewer := &VirtualViewer{
		ID:           viewerID,
		NodeID:       nodeID,
		StreamName:   streamName,
		ClientIP:     clientIP,
		State:        VirtualViewerPending,
		RedirectTime: time.Now(),
		EstBandwidth: estBW,
	}

	// Store in maps
	key := sm.virtualViewerKeyLocked(viewerID, nodeID)
	sm.virtualViewers[key] = viewer
	sm.viewersByNode[nodeID] = append(sm.viewersByNode[nodeID], key)

	// Update node's pending count and add bandwidth
	node.PendingRedirects++

	// Recompute scores since AddBandwidth changed
	sm.recomputeNodeScoresLocked(node)

	return viewerID
}

// StartVirtualViewerByID marks filtered playback intent as an active viewer.
// If viewerID is present it correlates a prior gateway redirect; otherwise it
// deduplicates direct edge playback by node, stream, and client IP. A viewer
// that cannot start returns a refusal of PrepareViewerBandwidth or the bandwidth
// store's error.
func (sm *StreamStateManager) StartVirtualViewerByID(viewerID, nodeID, streamName, clientIP string) (string, bool, error) {
	sm.mu.RLock()
	if viewerID != "" {
		viewerID = sm.viewerIDForStreamLocked(viewerID, nodeID, streamName)
		if v := sm.virtualViewerForNodeLocked(viewerID, nodeID); v != nil && v.State == VirtualViewerActive {
			sm.mu.RUnlock()
			return v.ID, false, nil
		}
	} else {
		var pending *VirtualViewer
		for _, id := range sm.viewersByNode[nodeID] {
			v := sm.virtualViewers[id]
			if v == nil || v.StreamName != streamName || v.ClientIP != clientIP {
				continue
			}
			if v.State == VirtualViewerActive {
				sm.mu.RUnlock()
				return v.ID, false, nil
			}
			if v.State == VirtualViewerPending && (pending == nil || v.RedirectTime.Before(pending.RedirectTime)) {
				pending = v
			}
		}
		if pending != nil {
			viewerID = pending.ID
		} else {
			viewerID = uuid.New().String()
		}
	}
	sm.mu.RUnlock()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	result, err := sm.bandwidthMutation(ctx, "activate", viewerID, nodeID, bandwidthReservation{Stream: streamName}, 0, time.Now())
	if err != nil {
		return "", false, fmt.Errorf("activate viewer bandwidth: %w", err)
	}
	if !result.Allowed {
		reservedID, _, reserveErr := sm.reserveViewerBandwidth(ctx, viewerID, nodeID, streamName)
		if reserveErr != nil {
			return "", false, fmt.Errorf("reserve viewer bandwidth: %w", reserveErr)
		}
		viewerID = reservedID
		if ok, err := sm.ActivateNodeBandwidth(ctx, viewerID, nodeID); err != nil {
			return "", false, fmt.Errorf("activate viewer bandwidth: %w", err)
		} else if !ok {
			return "", false, ErrNodeEgressCapacityExhausted
		}
	}
	id, started := sm.startVirtualViewerByID(viewerID, nodeID, streamName, clientIP)
	return id, started, nil
}

func (sm *StreamStateManager) startVirtualViewerByID(viewerID, nodeID, streamName, clientIP string) (string, bool) {
	sm.mu.Lock()

	node := sm.nodes[nodeID]
	if node == nil {
		node = newNodeState(nodeID)
		sm.nodes[nodeID] = node
	}

	if viewerID != "" {
		if viewer := sm.virtualViewerForNodeLocked(viewerID, nodeID); viewer != nil &&
			viewer.NodeID == nodeID &&
			viewer.StreamName == streamName && (viewer.State == VirtualViewerPending || viewer.State == VirtualViewerActive) {
			started := sm.activateVirtualViewerLocked(node, viewer)
			sm.mu.Unlock()
			return viewer.ID, started
		}
		// A playback session this replica holds no reservation for is still its own viewer:
		// matching it by client address would merge every player behind one address.
		if viewer := sm.virtualViewerForNodeLocked(viewerID, nodeID); viewer == nil || viewer.State == VirtualViewerAbandoned || viewer.State == VirtualViewerDisconnected {
			sm.addActiveVirtualViewerLocked(viewerID, nodeID, streamName, clientIP)
			sm.mu.Unlock()
			return viewerID, true
		}
	}

	var oldestPending *VirtualViewer
	var oldestPendingTime time.Time
	for _, candidateID := range sm.viewersByNode[nodeID] {
		viewer := sm.virtualViewers[candidateID]
		if viewer == nil || viewer.StreamName != streamName || viewer.ClientIP != clientIP {
			continue
		}
		if viewer.State == VirtualViewerActive {
			sm.mu.Unlock()
			return viewer.ID, false
		}
		if viewer.State == VirtualViewerPending && (oldestPending == nil || viewer.RedirectTime.Before(oldestPendingTime)) {
			oldestPending = viewer
			oldestPendingTime = viewer.RedirectTime
		}
	}
	if oldestPending != nil {
		started := sm.activateVirtualViewerLocked(node, oldestPending)
		sm.mu.Unlock()
		return oldestPending.ID, started
	}

	activeViewerID := uuid.New().String()
	sm.addActiveVirtualViewerLocked(activeViewerID, nodeID, streamName, clientIP)
	sm.mu.Unlock()
	return activeViewerID, true
}

func (sm *StreamStateManager) addActiveVirtualViewerLocked(viewerID, nodeID, streamName, clientIP string) {
	key := sm.virtualViewerKeyLocked(viewerID, nodeID)
	existing := sm.virtualViewers[key] != nil
	sm.virtualViewers[key] = &VirtualViewer{
		ID:          viewerID,
		NodeID:      nodeID,
		StreamName:  streamName,
		ClientIP:    clientIP,
		State:       VirtualViewerActive,
		ConnectTime: time.Now(),
	}
	if !existing {
		sm.viewersByNode[nodeID] = append(sm.viewersByNode[nodeID], key)
	}
}

func (sm *StreamStateManager) activateVirtualViewerLocked(node *NodeState, viewer *VirtualViewer) bool {
	if viewer.State == VirtualViewerActive {
		return false
	}
	if viewer.State != VirtualViewerPending {
		return false
	}

	viewer.State = VirtualViewerActive
	viewer.ConnectTime = time.Now()

	node.PendingRedirects--
	if node.PendingRedirects < 0 {
		node.PendingRedirects = 0
	}

	sm.recomputeNodeScoresLocked(node)
	return true
}

// AttachVirtualViewerSession records Mist's session id on an already counted playback intent.
func (sm *StreamStateManager) AttachVirtualViewerSession(viewerID, nodeID, streamName, clientIP, mistSessionID string) bool {
	if mistSessionID == "" {
		return false
	}

	sm.mu.Lock()
	defer sm.mu.Unlock()
	viewerID = sm.viewerIDForStreamLocked(viewerID, nodeID, streamName)

	if viewerID != "" {
		if viewer := sm.virtualViewerForNodeLocked(viewerID, nodeID); viewer != nil &&
			viewer.State == VirtualViewerActive &&
			viewer.NodeID == nodeID &&
			viewer.StreamName == streamName {
			viewer.addMistSessionID(mistSessionID)
			return true
		}
	}

	for _, candidateID := range sm.viewersByNode[nodeID] {
		viewer := sm.virtualViewers[candidateID]
		if viewer == nil || viewer.State != VirtualViewerActive {
			continue
		}
		if viewer.StreamName != streamName || viewer.ClientIP != clientIP {
			continue
		}
		viewer.addMistSessionID(mistSessionID)
		return true
	}

	return false
}

func (sm *StreamStateManager) HasActiveVirtualViewerSession(mistSessionID, nodeID, streamName string) bool {
	return sm.ActiveVirtualViewerIDForSession(mistSessionID, nodeID, streamName) != ""
}

func (sm *StreamStateManager) ActiveVirtualViewerIDForSession(mistSessionID, nodeID, streamName string) string {
	if mistSessionID == "" {
		return ""
	}

	sm.mu.RLock()
	defer sm.mu.RUnlock()

	for _, candidateID := range sm.viewersByNode[nodeID] {
		viewer := sm.virtualViewers[candidateID]
		if viewer == nil || viewer.State != VirtualViewerActive {
			continue
		}
		if viewer.StreamName == streamName && viewer.hasMistSessionID(mistSessionID) {
			return viewer.ID
		}
	}

	return ""
}

// ConfirmVirtualViewer transitions a PENDING viewer to ACTIVE when USER_NEW arrives.
// Matches by (nodeID, streamName, clientIP), oldest PENDING first.
// Returns true if a matching viewer was found and confirmed.
func (sm *StreamStateManager) ConfirmVirtualViewer(nodeID, streamName, clientIP string) bool {
	return sm.ConfirmVirtualViewerByID("", nodeID, streamName, clientIP, "")
}

// ConfirmVirtualViewerByID transitions a PENDING viewer to ACTIVE when USER_NEW arrives.
// If viewerID is provided, match the exact virtual viewer; otherwise fallback to IP matching.
func (sm *StreamStateManager) ConfirmVirtualViewerByID(viewerID, nodeID, streamName, clientIP, mistSessionID string) bool {
	sm.mu.Lock()

	node := sm.nodes[nodeID]
	if node == nil {
		sm.mu.Unlock()
		return false
	}

	// Find oldest PENDING viewer matching criteria
	var matchedViewer *VirtualViewer
	var oldestTime time.Time

	if viewerID != "" {
		if viewer := sm.virtualViewerForNodeLocked(viewerID, nodeID); viewer != nil &&
			viewer.State == VirtualViewerPending &&
			viewer.NodeID == nodeID &&
			viewer.StreamName == streamName {
			matchedViewer = viewer
		}
	}

	if matchedViewer == nil {
		for _, candidateID := range sm.viewersByNode[nodeID] {
			viewer := sm.virtualViewers[candidateID]
			if viewer == nil || viewer.State != VirtualViewerPending {
				continue
			}
			// Match by node, stream, and client IP
			if viewer.StreamName == streamName && viewer.ClientIP == clientIP {
				if matchedViewer == nil || viewer.RedirectTime.Before(oldestTime) {
					matchedViewer = viewer
					oldestTime = viewer.RedirectTime
				}
			}
		}
	}

	if matchedViewer == nil {
		// No matching PENDING viewer - this is a direct connection (not redirected by us)
		sm.mu.Unlock()
		return false
	}

	if mistSessionID != "" {
		matchedViewer.addMistSessionID(mistSessionID)
	}

	confirmed := sm.activateVirtualViewerLocked(node, matchedViewer)
	id := matchedViewer.ID
	sm.mu.Unlock()
	if confirmed {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_, activateErr := sm.ActivateNodeBandwidth(ctx, id, nodeID)
		reportBandwidthError("activate viewer", nodeID, activateErr)
	}
	return confirmed
}

// RejectUnconfirmedVirtualViewer abandons PLAY_REWRITE intent when USER_NEW
// refuses it. Already admitted Mist connections keep their shared viewer.
func (sm *StreamStateManager) RejectUnconfirmedVirtualViewer(viewerID, nodeID, streamName string) bool {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	viewerID = sm.viewerIDForStreamLocked(viewerID, nodeID, streamName)
	viewer := sm.virtualViewerForNodeLocked(viewerID, nodeID)
	if viewer == nil || viewer.StreamName != streamName || viewer.MistSessionID != "" || len(viewer.MistSessionIDs) > 0 {
		return false
	}
	if viewer.State != VirtualViewerActive && viewer.State != VirtualViewerPending {
		return false
	}
	viewer.State = VirtualViewerAbandoned
	viewer.DisconnectTime = time.Now()
	sm.reconcilePendingViewersLocked(nodeID)
	return true
}

// DisconnectVirtualViewer transitions an ACTIVE viewer to DISCONNECTED when USER_END arrives.
// Matches by (nodeID, streamName, clientIP), oldest ACTIVE first.
func (sm *StreamStateManager) DisconnectVirtualViewer(nodeID, streamName, clientIP string) bool {
	return sm.DisconnectVirtualViewerBySessionID("", nodeID, streamName, clientIP)
}

// DisconnectVirtualViewerBySessionID transitions an ACTIVE viewer to DISCONNECTED when USER_END arrives.
// If mistSessionID is provided, match by Mist session ID; otherwise fallback to IP matching.
func (sm *StreamStateManager) DisconnectVirtualViewerBySessionID(mistSessionID, nodeID, streamName, clientIP string) bool {
	sm.mu.Lock()

	// Find oldest ACTIVE viewer matching criteria
	var matchedViewer *VirtualViewer
	var oldestTime time.Time

	if mistSessionID != "" {
		for _, candidateID := range sm.viewersByNode[nodeID] {
			viewer := sm.virtualViewers[candidateID]
			if viewer == nil || viewer.State != VirtualViewerActive {
				continue
			}
			if viewer.StreamName == streamName && viewer.hasMistSessionID(mistSessionID) {
				if matchedViewer == nil || viewer.ConnectTime.Before(oldestTime) {
					matchedViewer = viewer
					oldestTime = viewer.ConnectTime
				}
			}
		}
	}

	if matchedViewer == nil {
		for _, candidateID := range sm.viewersByNode[nodeID] {
			viewer := sm.virtualViewers[candidateID]
			if viewer == nil || viewer.State != VirtualViewerActive {
				continue
			}
			if viewer.StreamName == streamName && viewer.ClientIP == clientIP {
				if matchedViewer == nil || viewer.ConnectTime.Before(oldestTime) {
					matchedViewer = viewer
					oldestTime = viewer.ConnectTime
				}
			}
		}
	}

	if matchedViewer != nil {
		if mistSessionID != "" && !matchedViewer.removeMistSessionID(mistSessionID) {
			sm.mu.Unlock()
			return false
		}
		matchedViewer.State = VirtualViewerDisconnected
		matchedViewer.DisconnectTime = time.Now()
		sm.cleanupOldViewersLocked(nodeID, 5*time.Minute)
		sm.mu.Unlock()
		return true
	} else {
		var pendingViewer *VirtualViewer
		var pendingTime time.Time
		for _, viewerID := range sm.viewersByNode[nodeID] {
			viewer := sm.virtualViewers[viewerID]
			if viewer == nil || viewer.State != VirtualViewerPending {
				continue
			}
			if viewer.StreamName == streamName && viewer.ClientIP == clientIP {
				if pendingViewer == nil || viewer.RedirectTime.Before(pendingTime) {
					pendingViewer = viewer
					pendingTime = viewer.RedirectTime
				}
			}
		}
		if pendingViewer != nil {
			pendingViewer.State = VirtualViewerAbandoned
			pendingViewer.DisconnectTime = time.Now()
			if node := sm.nodes[nodeID]; node != nil {
				node.PendingRedirects--
				if node.PendingRedirects < 0 {
					node.PendingRedirects = 0
				}
				if node.AddBandwidth >= pendingViewer.EstBandwidth {
					node.AddBandwidth -= pendingViewer.EstBandwidth
				} else {
					node.AddBandwidth = 0
				}
				sm.recomputeNodeScoresLocked(node)
				sm.mu.Unlock()
				return false
			}
		}
	}

	// Cleanup old DISCONNECTED viewers (keep for a short retention period)
	sm.cleanupOldViewersLocked(nodeID, 5*time.Minute)
	sm.mu.Unlock()
	return false
}

// ReconcileVirtualViewers is called on NODE_LIFECYCLE_UPDATE to reconcile state with reality.
// It updates the bandwidth estimate and times out stale local pending viewers.
func (sm *StreamStateManager) ReconcileVirtualViewers(nodeID string, realTotalConnections int, realUpSpeed uint64) {
	sm.expireVirtualViewerLeases(nodeID)
	sm.mu.Lock()

	node := sm.nodes[nodeID]
	if node == nil {
		sm.mu.Unlock()
		return
	}

	// Metrics are applied once by ApplyNodeLifecycle, which preserves invalid observations.
	node.LastPollTime = time.Now()

	// 2. Update bandwidth estimate for future redirects. A node without
	// connections has no per-viewer rate.
	if realTotalConnections == 0 {
		node.EstBandwidthPerUser = 0
	} else if realTotalConnections > 0 && realUpSpeed > 0 {
		node.EstBandwidthPerUser = sm.clampBandwidth(realUpSpeed / uint64(realTotalConnections))
	}

	// Pending correlations expire independently of the shared reservation ledger.
	sm.reconcilePendingViewersLocked(nodeID)

	// 5. Recompute scores
	sm.recomputeNodeScoresLocked(node)
	sm.mu.Unlock()
}

// timeoutStalePendingViewersLocked marks old PENDING viewers as ABANDONED (must hold lock)
// viewerEstimateLifetime is how long a node's measured per-viewer rate is used
// without a newer report from that node. A replica that no longer receives the
// node's reports then stops using the rate it last measured.
const viewerEstimateLifetime = time.Minute

// maximumViewerEstimate bounds what one viewer reserves before its traffic is
// measured: a 100 Mbit/s stream with transport overhead. A node's upload rate
// also carries recording uploads and replication, and a new track's bitrate is
// measured over a few packets, so either can come out near the whole link. An
// estimate that large refuses every viewer of an idle node.
var maximumViewerEstimate = capacity.EstimateFromTopBitrateKbps(100_000)

// recentViewerEstimate is the per-viewer rate measured from the node's latest
// report, or zero when that report is too old to describe the node.
func (n *NodeState) recentViewerEstimate(now time.Time) uint64 {
	if now.Sub(n.LastPollTime) > viewerEstimateLifetime {
		return 0
	}
	return n.EstBandwidthPerUser
}

// pendingViewerTimeout is how long a redirect waits for the edge's USER_NEW
// before its reserved bandwidth is released.
const pendingViewerTimeout = 30 * time.Second

// reconcilePendingViewersLocked times out stale pending redirects to nodeID
// without overwriting the shared reservation sums. It runs on the node's
// lifecycle update: directly on the replica holding the node's control
// stream, and on every other replica when that update's node state is
// replicated to it (applyRedisChange). Without the second path a replica's
// own redirects to a node it does not hold would never time out.
func (sm *StreamStateManager) reconcilePendingViewersLocked(nodeID string) {
	node := sm.nodes[nodeID]
	if node == nil {
		return
	}
	sm.timeoutStalePendingViewersLocked(nodeID, pendingViewerTimeout)
	sm.cleanupOldViewersLocked(nodeID, 5*time.Minute)
	pending := 0
	for _, viewerID := range sm.viewersByNode[nodeID] {
		if viewer := sm.virtualViewers[viewerID]; viewer != nil && viewer.State == VirtualViewerPending {
			pending++
		}
	}
	node.PendingRedirects = pending
}

func (sm *StreamStateManager) timeoutStalePendingViewersLocked(nodeID string, maxAge time.Duration) {
	now := time.Now()
	cutoff := now.Add(-maxAge)

	for _, viewerID := range sm.viewersByNode[nodeID] {
		viewer := sm.virtualViewers[viewerID]
		if viewer == nil || viewer.State != VirtualViewerPending {
			continue
		}
		if viewer.RedirectTime.Before(cutoff) {
			viewer.State = VirtualViewerAbandoned
			viewer.DisconnectTime = now
		}
	}
}

// cleanupOldViewersLocked removes DISCONNECTED and ABANDONED viewers older than retention (must hold lock)
func (sm *StreamStateManager) cleanupOldViewersLocked(nodeID string, retention time.Duration) {
	now := time.Now()
	cutoff := now.Add(-retention)

	var remainingViewers []string
	for _, viewerID := range sm.viewersByNode[nodeID] {
		viewer := sm.virtualViewers[viewerID]
		if viewer == nil {
			continue
		}
		// Keep if still PENDING or ACTIVE, or if recently completed
		if viewer.State == VirtualViewerPending || viewer.State == VirtualViewerActive {
			remainingViewers = append(remainingViewers, viewerID)
		} else if viewer.DisconnectTime.After(cutoff) {
			remainingViewers = append(remainingViewers, viewerID)
		} else {
			// Remove from main map
			delete(sm.virtualViewers, viewerID)
		}
	}
	sm.viewersByNode[nodeID] = remainingViewers
}

// calculateEstBandwidthPerUserLocked estimates per-viewer bandwidth (must hold lock)
func (sm *StreamStateManager) calculateEstBandwidthPerUserLocked(node *NodeState) uint64 {
	// Priority 1: Use cached estimate if recent
	if estimate := node.recentViewerEstimate(time.Now()); estimate > 0 {
		return sm.clampBandwidth(estimate)
	}

	// Priority 2: Calculate from this node's current metrics
	if viewerUp := viewerUpSpeed(node.UpSpeed, node.YieldingUpSpeed); viewerUp > 0 {
		// Count total viewers on this node
		totalViewers := uint64(0)
		for _, nodeInstances := range sm.streamInstances {
			if inst := nodeInstances[node.NodeID]; inst != nil && inst.TotalConnections > 0 {
				totalViewers += uint64(inst.TotalConnections)
			}
		}
		if totalViewers > 0 {
			return sm.clampBandwidth(uint64(viewerUp) / totalViewers)
		}
	}

	// Priority 3: Use cluster-wide average
	clusterUp, clusterViewers := sm.getClusterTotalsLocked()
	if clusterUp > 0 && clusterViewers > 0 {
		return sm.clampBandwidth(clusterUp / clusterViewers)
	}

	// Priority 4: Default assumption (1 Mbps)
	return 131072
}

// getClusterTotalsLocked returns total upload speed and viewer count across all nodes (must hold lock)
func (sm *StreamStateManager) getClusterTotalsLocked() (totalUp uint64, totalViewers uint64) {
	for _, node := range sm.nodes {
		if node == nil || !node.IsHealthy {
			continue
		}
		totalUp += uint64(viewerUpSpeed(node.UpSpeed, node.YieldingUpSpeed))
	}
	for _, nodeInstances := range sm.streamInstances {
		for _, inst := range nodeInstances {
			if inst != nil && inst.TotalConnections > 0 {
				totalViewers += uint64(inst.TotalConnections)
			}
		}
	}
	return
}

// clampBandwidth retains a minimum estimate without capping high-bitrate streams.
func (sm *StreamStateManager) clampBandwidth(bw uint64) uint64 {
	const minBW = 64 * 1024 // 0.5 Mbps (64 KB/s)
	return min(max(bw, minBW), maximumViewerEstimate)
}

// GetVirtualViewerStats returns statistics about virtual viewers for observability
// VirtualViewerStats is the typed snapshot of virtual-viewer tracking returned
// by GetVirtualViewerStats. EstPendingBandwidth is bytes/sec, summed across
// nodes as PendingRedirects × EstBandwidthPerUser.
type VirtualViewerStats struct {
	TotalViewers        int
	Pending             int
	Active              int
	Abandoned           int
	Disconnected        int
	PendingByNode       map[string]int
	DriftByNode         map[string]int
	EstPendingBandwidth uint64
}

func (sm *StreamStateManager) GetVirtualViewerStats() VirtualViewerStats {
	sm.mu.RLock()
	defer sm.mu.RUnlock()

	stats := VirtualViewerStats{
		TotalViewers:  len(sm.virtualViewers),
		PendingByNode: make(map[string]int),
		DriftByNode:   make(map[string]int),
	}

	// Count by state
	for _, viewer := range sm.virtualViewers {
		switch viewer.State {
		case VirtualViewerPending:
			stats.Pending++
		case VirtualViewerActive:
			stats.Active++
		case VirtualViewerAbandoned:
			stats.Abandoned++
		case VirtualViewerDisconnected:
			stats.Disconnected++
		}
	}

	// Per-node pending counts and estimated pending bandwidth.
	for nodeID, node := range sm.nodes {
		if node == nil {
			continue
		}
		stats.PendingByNode[nodeID] = node.PendingRedirects
		if node.PendingRedirects > 0 {
			stats.EstPendingBandwidth += uint64(node.PendingRedirects) * node.EstBandwidthPerUser
		}
	}

	// Drift: virtual ACTIVE count vs Helmsman real count per node
	activeByNode := make(map[string]int)
	for _, viewer := range sm.virtualViewers {
		if viewer != nil && viewer.State == VirtualViewerActive {
			activeByNode[viewer.NodeID]++
		}
	}
	realByNode := make(map[string]int)
	for _, instances := range sm.streamInstances {
		for nodeID, inst := range instances {
			if inst != nil {
				realByNode[nodeID] += inst.TotalConnections
			}
		}
	}
	for nodeID := range sm.nodes {
		stats.DriftByNode[nodeID] = activeByNode[nodeID] - realByNode[nodeID]
	}

	return stats
}

// GetViewerDrift returns the difference between event-based ACTIVE viewer count and Helmsman total connections per node.
// Positive = more virtual than real (potential ghosts), Negative = more real than virtual (missed USER_NEW).
func (sm *StreamStateManager) GetViewerDrift() map[string]int {
	sm.mu.RLock()
	defer sm.mu.RUnlock()

	drift := make(map[string]int)

	// Count ACTIVE virtual viewers per node
	activeByNode := make(map[string]int)
	for _, viewerID := range sm.virtualViewers {
		if viewerID != nil && viewerID.State == VirtualViewerActive {
			activeByNode[viewerID.NodeID]++
		}
	}

	// Get real totals from Helmsman per node
	realByNode := make(map[string]int)
	for _, instances := range sm.streamInstances {
		for nodeID, inst := range instances {
			if inst != nil {
				realByNode[nodeID] += inst.TotalConnections
			}
		}
	}

	// Calculate drift for each node that has either virtual or real viewers
	allNodes := make(map[string]bool)
	for nodeID := range activeByNode {
		allNodes[nodeID] = true
	}
	for nodeID := range realByNode {
		allNodes[nodeID] = true
	}

	for nodeID := range allNodes {
		drift[nodeID] = activeByNode[nodeID] - realByNode[nodeID]
	}

	return drift
}

// GetVirtualViewersForNode returns all virtual viewers for a specific node
func (sm *StreamStateManager) GetVirtualViewersForNode(nodeID string) []*VirtualViewer {
	sm.mu.RLock()
	defer sm.mu.RUnlock()

	var viewers []*VirtualViewer
	for _, viewerID := range sm.viewersByNode[nodeID] {
		if viewer := sm.virtualViewers[viewerID]; viewer != nil {
			// Return a copy
			viewerCopy := *viewer
			viewers = append(viewers, &viewerCopy)
		}
	}
	return viewers
}

func addrMatches(addrs []string, ip net.IP) bool {
	for _, addr := range addrs {
		if parsed := net.ParseIP(addr); parsed != nil && parsed.Equal(ip) {
			return true
		}
	}
	return false
}

// nodeHostAddrs caches what node BaseURL hosts resolve to.
var nodeHostAddrs = &hostAddrCache{
	ttl:     5 * time.Minute,
	timeout: time.Second,
	lookup:  (&net.Resolver{}).LookupHost,
	entries: map[string]hostAddrEntry{},
}

type hostAddrCache struct {
	mu      sync.Mutex
	ttl     time.Duration
	timeout time.Duration
	lookup  func(context.Context, string) ([]string, error)
	entries map[string]hostAddrEntry
}

// failedHostLookupTTL is how long a failed lookup is remembered before the
// host is looked up again. With DNS down, an unmatched request waits on at
// most one lookup per host in this window instead of one per request.
const failedHostLookupTTL = 30 * time.Second

type hostAddrEntry struct {
	addrs      []string
	resolvedAt time.Time
	failedAt   time.Time
}

// cached returns the last addresses resolved for host and whether they are
// fresh: resolved within the TTL, or last looked up in a failed lookup within
// failedHostLookupTTL.
func (c *hostAddrCache) cached(host string) ([]string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[host]
	if !ok {
		return nil, false
	}
	fresh := time.Since(entry.resolvedAt) < c.ttl ||
		(!entry.failedAt.IsZero() && time.Since(entry.failedAt) < failedHostLookupTTL)
	return entry.addrs, fresh
}

// resolve looks host up and caches the answer. A failed lookup keeps the
// last known addresses, so a DNS hiccup does not make a node unknown, and is
// remembered so the host is not looked up again within failedHostLookupTTL.
func (c *hostAddrCache) resolve(host string) []string {
	ctx, cancel := context.WithTimeout(context.Background(), c.timeout)
	defer cancel()
	addrs, err := c.lookup(ctx, host)
	c.mu.Lock()
	defer c.mu.Unlock()
	if err != nil {
		entry := c.entries[host]
		entry.failedAt = time.Now()
		c.entries[host] = entry
		return entry.addrs
	}
	c.entries[host] = hostAddrEntry{addrs: addrs, resolvedAt: time.Now()}
	return addrs
}

func (sm *StreamStateManager) UpdateRuntimeNodeStats(internal, node, runtime string, total, inputs int, up, down int64, replicated bool) {
	sm.updateNodeStats(internal, node, total, inputs, up, down, replicated, false, runtime)
}
func (sm *StreamStateManager) ObserveRuntimeNodeSnapshotStream(internal, node, runtime string, total, inputs int, up, down int64, replicated bool) {
	sm.updateNodeStats(internal, node, total, inputs, up, down, replicated, true, runtime)
}

// publishedArtifactContent is the inventory of the Ready envelope an instance last published for a node,
// with the connection fence it was published under.
type publishedArtifactContent struct {
	fence  int64
	digest [sha256.Size]byte
}

// artifactEnvelopeContent digests an envelope's inventory independent of report order.
func artifactEnvelopeContent(states []*NodeArtifactState) [sha256.Size]byte {
	sorted := append([]*NodeArtifactState(nil), states...)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].ClipHash != sorted[j].ClipHash {
			return sorted[i].ClipHash < sorted[j].ClipHash
		}
		return sorted[i].FilePath < sorted[j].FilePath
	})
	h := sha256.New()
	if err := json.NewEncoder(h).Encode(sorted); err != nil {
		// Marshalling these plain fields cannot fail; a digest no envelope matches forces a full publish.
		return [sha256.Size]byte{0xff}
	}
	var out [sha256.Size]byte
	copy(out[:], h.Sum(nil))
	return out
}
