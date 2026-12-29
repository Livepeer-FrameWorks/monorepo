package mist

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
)

// LivepeerJSONProfile is the go-livepeer JSON profile shape embedded in
// MistServer Livepeer process configs.
type LivepeerJSONProfile map[string]interface{}

// Workload identifiers stamped onto Livepeer process configs. The go-livepeer
// gateway uses them to own deadline/selection/retry policy instead of letting
// MistProcLivepeer's HTTP timeout set transcode policy.
const (
	WorkloadLive = "live"
	WorkloadVOD  = "vod"
)

// Processing classes name the kind of processing capacity a job needs and a
// node advertises (see ipc.ProcessingClassCapacity). A transcode slot is not
// comparable to an inference slot, so the scheduler routes per class.
const (
	ProcessingClassVideoTranscode = "video_transcode"
	ProcessingClassAIInference    = "ai_inference"
	ProcessingClassCPUHeavy       = "cpu_heavy"
)

// ProcessingJobTypeThumbnail is a processing job that regenerates the
// thumbnails of an already published clip or VOD from its stored media. It
// runs only Thumbs processes, never changes the asset's media or state, and
// completes once a thumbnail upload of the asset was confirmed.
const ProcessingJobTypeThumbnail = "thumbnail"

// ProcessingJobTypeIndex is a processing job that makes the node's MistServer
// rebuild the index (.dtsh) of a published clip or VOD. Its media stays
// untouched. A sidecar that does not know the type would transcode the asset,
// so it may only reach sidecars that declare support.
const ProcessingJobTypeIndex = "index"

// Params of an index job. Its completed result carries the version it
// produced, under the same key, and the local media path of the index.
const (
	IndexJobAssetTypeParam = "index_asset_type" // "clip" or "vod"
	IndexJobFormatParam    = "index_format"
	IndexJobVersionParam   = "index_version" // the version the index must reach
	IndexJobPathResult     = "index_media_path"
	// IndexJobForceParam ("true") rebuilds an index that is current in
	// version: the node drops its copy and reports only an index written
	// after the job started.
	IndexJobForceParam = "index_force"
	// IndexJobMediaSizeParam is the size of the stored media the index must
	// describe. A node holding a copy of another size drops it before it
	// indexes the asset. The result carries, under the same key, the size of
	// the media the index was built from, when the node knows it.
	IndexJobMediaSizeParam = "index_media_size"
	// IndexJobMediaKeyParam is the stored media object key the index must
	// describe: the asset's media when the job was queued. Foghorn stores the
	// index only while that key is still the asset's media. A node drops a
	// relay cache of another object before it indexes the asset, and the
	// result carries the key once the node found the indexed media to be that
	// object, or of its size when the node holds a whole file.
	IndexJobMediaKeyParam = "index_media_key"
	// IndexJobIndexDurationResult is the end, in milliseconds, of the longest
	// track in the index a completed job built.
	IndexJobIndexDurationResult = "index_duration_ms"
)

// ProcessingResultRetryCause is the ProcessingJobResult output that names why a
// "retryable" attempt failed. ProcessingRetryCauseSourceStall is an attempt whose
// stream did not boot while its source read stalled in storage or upstream: a
// condition of the infrastructure, not of the job, so it does not draw from the
// job's retry budget. ProcessingRetryCauseSlotsFull is a job the node did not
// start because all its processing slots were taken; it was never run and does
// not count as an attempt.
const (
	ProcessingRetryCauseSlotsFull          = "processing_slots_full"
	ProcessingResultRetryCause             = "retry_cause"
	ProcessingResultTenantID               = "tenant_id"
	ProcessingRetryCauseSourceStall        = "source_stall"
	ProcessingRetryCauseMemoryPressure     = "memory_pressure"
	ProcessingRetryCauseMemoryNodeTooSmall = "memory_node_too_small"
	ProcessingRetryCauseNodeUnavailable    = "processing_node_unavailable"
	ProcessingRequiredMemoryBytes          = "required_memory_bytes"
	ProcessingOOMRequiredMemoryBytes       = "oom_required_memory_bytes"
	ProcessingMemoryPolicy                 = "memory_processes_json"
	ProcessingNodeMemoryBudget             = "processing_memory_budget_bytes"
)

// Terminal failure causes survive diagnostic error wrapping across the edge RPC.
const (
	ProcessingResultFailureCause            = "failure_cause"
	ProcessingFailureCauseSourceUnavailable = "source_unavailable"
)

// LivepeerVODSegmentDeadlineMs is the default per-segment gateway response
// budget for VOD/processing transcodes. It is generous versus realtime so a slow
// first segment or a momentarily-loaded orchestrator does not trip the client,
// yet bounded so the gateway exhausts its own retry/fallback and returns a
// definitive result well before the job-level processing timeout. Operators
// override it at the emitter via LIVEPEER_VOD_DEADLINE_MS (see
// triggers.livepeerVODDeadlineMs).
const LivepeerVODSegmentDeadlineMs = 30000

// LivepeerVODMinSpeed is the default minimum sustained speed factor
// (segment-duration / round-trip) tolerated for a VOD orchestrator before the
// gateway judges it too slow. Below realtime is acceptable for VOD; the gateway
// only swaps when an orchestrator drops under this. Operators override it via
// LIVEPEER_VOD_MIN_SPEED (see triggers.livepeerVODMinSpeed).
const LivepeerVODMinSpeed = 0.5

// SourceMediaInfo is the source video track metadata used to complete
// height-only or width-only Livepeer target_profiles.
type SourceMediaInfo struct {
	VideoCodec string
	Width      int
	Height     int
	FPS        float64
	Rotation   int
	Mirror     bool
}

// DisplaySize returns the dimensions after applying the source display matrix.
func (s SourceMediaInfo) DisplaySize() (int, int) {
	if s.Rotation%180 == 90 || s.Rotation%180 == -90 {
		return s.Height, s.Width
	}
	return s.Width, s.Height
}

// LivepeerJobSpec is the token-bound, Foghorn-authoritative transcode policy.
// It intentionally excludes routing and job_token so a broadcaster-list refresh
// or capability rotation cannot change the semantic digest.
type LivepeerJobSpec struct {
	Profiles   []LivepeerJSONProfile `json:"profiles"`
	Workload   string                `json:"workload"`
	DeadlineMs int                   `json:"deadlineMs"`
	MinSpeed   float64               `json:"minSpeed"`
}

// StripLivepeerProcesses removes Livepeer process entries from a MistServer
// processes JSON array. Used when no Livepeer gateway is available in the cluster
// (self-hosted without transcoding). Audio transcode and thumbnail processes are kept.
func StripLivepeerProcesses(processesJSON string) string {
	var processes []map[string]interface{}
	if err := json.Unmarshal([]byte(processesJSON), &processes); err != nil {
		return processesJSON
	}
	var filtered []map[string]interface{}
	for _, p := range processes {
		if procType, ok := p["process"].(string); ok && procType == "Livepeer" {
			continue
		}
		filtered = append(filtered, p)
	}
	out, err := json.Marshal(filtered)
	if err != nil {
		return processesJSON
	}
	return string(out)
}

// ThumbnailProcesses keeps only the Thumbs entries of a process config, the
// part a thumbnail-only run of an already published asset applies. It returns
// "[]" when the config has none or does not parse, so a caller never runs an
// encoder it did not ask for.
func ThumbnailProcesses(processesJSON string) string {
	var processes []map[string]interface{}
	if err := json.Unmarshal([]byte(processesJSON), &processes); err != nil {
		return "[]"
	}
	filtered := make([]map[string]interface{}, 0, len(processes))
	for _, p := range processes {
		if procType, ok := p["process"].(string); ok && procType == "Thumbs" {
			filtered = append(filtered, p)
		}
	}
	out, err := json.Marshal(filtered)
	if err != nil {
		return "[]"
	}
	return string(out)
}

// StripLiveVideoRenditions removes live video encoders while retaining audio
// conversion and non-rendition processing such as thumbnails.
func StripLiveVideoRenditions(processesJSON string) string {
	var processes []map[string]interface{}
	if err := json.Unmarshal([]byte(processesJSON), &processes); err != nil {
		return processesJSON
	}
	filtered := make([]map[string]interface{}, 0, len(processes))
	for _, process := range processes {
		typeName, typeOK := process["process"].(string)
		if !typeOK {
			filtered = append(filtered, process)
			continue
		}
		if typeName == "Livepeer" {
			continue
		}
		if typeName == "AV" {
			if avCodecKind(process["codec"]) != "audio" {
				continue
			}
		}
		filtered = append(filtered, process)
	}
	encoded, err := json.Marshal(filtered)
	if err != nil {
		return processesJSON
	}
	return string(encoded)
}

// ReplaceLivepeerWithLocal converts Livepeer process entries into equivalent
// local MistProcAV entries. Each Livepeer target_profile becomes a separate
// AV process entry using MistProcAV's native option names.
// Non-Livepeer entries are preserved as-is.
func ReplaceLivepeerWithLocal(processesJSON string) string {
	var processes []map[string]interface{}
	if err := json.Unmarshal([]byte(processesJSON), &processes); err != nil {
		return processesJSON
	}

	var result []map[string]interface{}
	for _, p := range processes {
		procType, ok := p["process"].(string)
		if !ok || procType != "Livepeer" {
			result = append(result, p)
			continue
		}

		profilesRaw, ok := p["target_profiles"]
		if !ok {
			continue
		}
		profiles, ok := profilesRaw.([]interface{})
		if !ok {
			continue
		}

		for _, profRaw := range profiles {
			prof, ok := profRaw.(map[string]interface{})
			if !ok {
				continue
			}
			av := map[string]interface{}{
				"process": "AV",
			}
			if profile, ok := prof["profile"].(string); ok {
				av["codec"] = livepeerProfileToCodec(profile)
				if localProfile := livepeerProfileToAVProfile(profile); localProfile != "" {
					av["profile"] = localProfile
				}
			}
			if bitrate, ok := prof["bitrate"].(float64); ok {
				av["bitrate"] = int(bitrate)
			}
			if resolution := livepeerProfileResolution(prof); resolution != "" {
				av["resolution"] = resolution
			}
			if fps, ok := prof["fps"].(float64); ok {
				if fps > 0 {
					av["framerate"] = int(math.Round(fps))
				}
			}
			if trackSelect, ok := prof["track_select"].(string); ok && trackSelect != "" {
				av["track_select"] = canonicalAVTrackSelect(trackSelect, av["codec"])
			} else {
				av["track_select"] = "video=maxbps&audio=none&subtitle=none&meta=none"
			}
			// The local ladder must never render above the source, so every AV
			// rendition keeps an inhibit. MistServer evaluates process inhibitors
			// against source tracks only, so a sibling rendition's output cannot
			// stop this process.
			if inhibit := localRenditionInhibit(prof, p); inhibit != "" {
				av["track_inhibit"] = inhibit
			}
			// An original track the rung's track_retain selects is the
			// rendition; the process that runs masks the originals it replaces.
			copyProcessOption(av, prof, "track_retain")
			copyProcessOption(av, p, "mask_replaced_originals")
			copyProcessOption(av, prof, "inconsequential")
			copyProcessOption(av, prof, "exit_unmask")
			copyProcessOptionWithFallback(av, prof, p, "source_mask")
			copyProcessOptionWithFallback(av, prof, p, "target_mask")
			copyProcessOptionWithFallback(av, prof, p, "restart_type")
			copyProcessOptionWithFallback(av, prof, p, "restart_delay")
			if av["restart_type"] != "disabled" {
				av["restart_type"] = "backoff"
				delay, present := av["restart_delay"].(float64)
				if !present || delay <= 0 {
					av["restart_delay"] = 30000
				}
			}
			copyProcessOptionWithFallback(av, prof, p, "memory_budgeted")
			copyProcessOption(av, prof, "source_track")
			copyProcessOption(av, prof, "gopsize")
			if name, ok := prof["name"].(string); ok {
				av["x-LSP-name"] = "Local " + name
			}
			result = append(result, av)
		}
	}

	out, err := json.Marshal(result)
	if err != nil {
		return processesJSON
	}
	return string(out)
}

// MaskLivepeerSourceForVOD hides the source video track from processing output
// recordings while keeping it readable by Mist processes. Source codecs and GOPs
// are not guaranteed to be compatible with the delivery ladder; original upload
// retention preserves source quality separately. The mask is attached
// to Livepeer process entries only; if a gateway is unavailable,
// ReplaceLivepeerWithLocal inherits it into the generated MistProcAV entries.
func MaskLivepeerSourceForVOD(processesJSON string) string {
	var processes []map[string]interface{}
	if err := json.Unmarshal([]byte(processesJSON), &processes); err != nil {
		return processesJSON
	}
	changed := false
	for _, proc := range processes {
		if procType, ok := proc["process"].(string); ok && procType == "Livepeer" {
			proc["source_mask"] = 4
			changed = true
		}
	}
	if !changed {
		return processesJSON
	}
	out, err := json.Marshal(processes)
	if err != nil {
		return processesJSON
	}
	return string(out)
}

// DisableProcessRestarts marks every process entry restart_type "disabled".
// Processing jobs are one-shot: a process that finished its pass must not be
// restarted by Mist's supervisor: the restart immediately trips its own
// track_inhibit dedupe ("matches tracks from another producer") and, worse,
// keeps hasProcessDrainConsumers() true so the buffer waits out its 30s idle
// timer instead of signalling output drain when the job completes.
func DisableProcessRestarts(processesJSON string) string {
	var processes []map[string]interface{}
	if err := json.Unmarshal([]byte(processesJSON), &processes); err != nil {
		return processesJSON
	}
	changed := false
	for _, proc := range processes {
		if _, ok := proc["process"].(string); ok {
			proc["restart_type"] = "disabled"
			changed = true
		}
	}
	if !changed {
		return processesJSON
	}
	out, err := json.Marshal(processes)
	if err != nil {
		return processesJSON
	}
	return string(out)
}

// SetLivepeerBroadcasters fills the hardcoded_broadcasters list on every
// Livepeer process entry with the supplied gateway addresses, in order — the
// failover set MistProcLivepeer consumes. The field is a stringified JSON array
// of {"address":...} objects. When addrs is empty there is no gateway to reach,
// so Livepeer entries fall back to local MistProcAV (same as
// ReplaceLivepeerWithLocal) so processing still runs.
func SetLivepeerBroadcasters(processesJSON string, addrs []string) string {
	if len(addrs) == 0 {
		return ReplaceLivepeerWithLocal(processesJSON)
	}

	// If we can't parse/encode to inject the broadcaster list, do NOT dispatch a
	// Livepeer config with no broadcasters (MistProcLivepeer would have no
	// gateway). Fall back to local MistProcAV deliberately.
	var processes []map[string]interface{}
	if err := json.Unmarshal([]byte(processesJSON), &processes); err != nil {
		return ReplaceLivepeerWithLocal(processesJSON)
	}

	broadcasters := make([]map[string]string, 0, len(addrs))
	for _, addr := range addrs {
		if addr = strings.TrimSpace(addr); addr != "" {
			broadcasters = append(broadcasters, map[string]string{"address": addr})
		}
	}
	if len(broadcasters) == 0 {
		return ReplaceLivepeerWithLocal(processesJSON)
	}
	encoded, err := json.Marshal(broadcasters)
	if err != nil {
		return ReplaceLivepeerWithLocal(processesJSON)
	}

	changed := false
	for _, proc := range processes {
		if procType, ok := proc["process"].(string); ok && procType == "Livepeer" {
			proc["hardcoded_broadcasters"] = string(encoded)
			changed = true
		}
	}
	if !changed {
		// No Livepeer process to inject into; pass the config through unchanged.
		return processesJSON
	}
	out, err := json.Marshal(processes)
	if err != nil {
		return ReplaceLivepeerWithLocal(processesJSON)
	}
	return string(out)
}

// SetLivepeerGatewayClusters records the exact gateway cell selected alongside
// hardcoded_broadcasters. Mist ignores this private option; Foghorn consumes it
// only when minting the signed job capability at STREAM_PROCESS time.
func SetLivepeerGatewayClusters(processesJSON string, clusterIDs []string) string {
	clean := make([]string, 0, len(clusterIDs))
	seen := map[string]struct{}{}
	for _, id := range clusterIDs {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		clean = append(clean, id)
	}
	if len(clean) == 0 {
		return processesJSON
	}
	var processes []map[string]interface{}
	if err := json.Unmarshal([]byte(processesJSON), &processes); err != nil {
		return processesJSON
	}
	changed := false
	for _, proc := range processes {
		if processName, ok := proc["process"].(string); ok && processName == "Livepeer" {
			proc["frameworks_gateway_cluster_ids"] = clean
			changed = true
		}
	}
	if !changed {
		return processesJSON
	}
	out, err := json.Marshal(processes)
	if err != nil {
		return processesJSON
	}
	return string(out)
}

func LivepeerGatewayClusters(processesJSON string) []string {
	var processes []map[string]json.RawMessage
	if err := json.Unmarshal([]byte(processesJSON), &processes); err != nil {
		return nil
	}
	for _, proc := range processes {
		var processName string
		if err := json.Unmarshal(proc["process"], &processName); err != nil || processName != "Livepeer" {
			continue
		}
		var ids []string
		if err := json.Unmarshal(proc["frameworks_gateway_cluster_ids"], &ids); err != nil {
			return nil
		}
		return ids
	}
	return nil
}

// SetLivepeerWorkload stamps the workload-aware transcode contract onto every
// Livepeer process entry: the workload tag plus, when supplied, a per-segment
// gateway response budget (deadline_ms) and a minimum sustained speed factor
// (min_speed). MistProcLivepeer reads these to size its HTTP timeout and folds
// workload/min_speed into the Livepeer-Transcode-Configuration header; the
// go-livepeer gateway uses them to own deadline, orchestrator selection, and
// retry policy. A deadline_ms/min_speed of zero is omitted (live leaves the
// gateway's existing timeout untouched). Configs without a Livepeer process —
// e.g. after a local-AV fallback — pass through unchanged.
func SetLivepeerWorkload(processesJSON, workload string, deadlineMs int, minSpeed float64) string {
	var processes []map[string]interface{}
	if err := json.Unmarshal([]byte(processesJSON), &processes); err != nil {
		return processesJSON
	}
	changed := false
	for _, proc := range processes {
		if procType, ok := proc["process"].(string); ok && procType == "Livepeer" {
			if workload != "" {
				proc["workload"] = workload
			}
			if deadlineMs > 0 {
				proc["deadline_ms"] = deadlineMs
			}
			if minSpeed > 0 {
				proc["min_speed"] = minSpeed
			}
			changed = true
		}
	}
	if !changed {
		return processesJSON
	}
	out, err := json.Marshal(processes)
	if err != nil {
		return processesJSON
	}
	return string(out)
}

// SetLivepeerJobToken stamps the mandatory capability on every Livepeer
// process. MistProcLivepeer forwards it as jobToken in the strict ingest header.
func SetLivepeerJobToken(processesJSON, token string) string {
	if strings.TrimSpace(token) == "" {
		return processesJSON
	}
	var processes []map[string]interface{}
	if err := json.Unmarshal([]byte(processesJSON), &processes); err != nil {
		return processesJSON
	}
	changed := false
	for _, proc := range processes {
		if processName, ok := proc["process"].(string); ok && processName == "Livepeer" {
			proc["job_token"] = token
			changed = true
		}
	}
	if !changed {
		return processesJSON
	}
	out, err := json.Marshal(processes)
	if err != nil {
		return processesJSON
	}
	return string(out)
}

// StripLivepeerJobToken removes capabilities before a process config is
// exposed through public/control-plane projections or structured logs.
func StripLivepeerJobToken(processesJSON string) string {
	var processes []map[string]interface{}
	if err := json.Unmarshal([]byte(processesJSON), &processes); err != nil {
		return processesJSON
	}
	changed := false
	for _, proc := range processes {
		if _, ok := proc["job_token"]; ok {
			delete(proc, "job_token")
			changed = true
		}
	}
	if !changed {
		return processesJSON
	}
	out, err := json.Marshal(processes)
	if err != nil {
		return processesJSON
	}
	return string(out)
}

// LivepeerJobSpecFromProcessesJSON extracts the first Livepeer process's
// semantic contract. A valid dispatch has exactly the workload-stamped policy
// Mist will send; source-dependent width/FPS normalization happens only after
// the gateway reports parsed media facts to Foghorn.
func LivepeerJobSpecFromProcessesJSON(processesJSON string) (LivepeerJobSpec, error) {
	var processes []map[string]json.RawMessage
	if err := json.Unmarshal([]byte(processesJSON), &processes); err != nil {
		return LivepeerJobSpec{}, fmt.Errorf("parse process config: %w", err)
	}
	for _, proc := range processes {
		var processName string
		if err := json.Unmarshal(proc["process"], &processName); err != nil || processName != "Livepeer" {
			continue
		}
		var spec LivepeerJobSpec
		if err := json.Unmarshal(proc["target_profiles"], &spec.Profiles); err != nil || len(spec.Profiles) == 0 {
			return LivepeerJobSpec{}, fmt.Errorf("livepeer process has invalid target_profiles")
		}
		if raw, ok := proc["workload"]; ok {
			if err := json.Unmarshal(raw, &spec.Workload); err != nil {
				return LivepeerJobSpec{}, fmt.Errorf("livepeer process has invalid workload: %w", err)
			}
		}
		if raw, ok := proc["deadline_ms"]; ok {
			if err := json.Unmarshal(raw, &spec.DeadlineMs); err != nil {
				return LivepeerJobSpec{}, fmt.Errorf("livepeer process has invalid deadline_ms: %w", err)
			}
		}
		if raw, ok := proc["min_speed"]; ok {
			if err := json.Unmarshal(raw, &spec.MinSpeed); err != nil {
				return LivepeerJobSpec{}, fmt.Errorf("livepeer process has invalid min_speed: %w", err)
			}
		}
		if spec.Workload != WorkloadLive && spec.Workload != WorkloadVOD {
			return LivepeerJobSpec{}, fmt.Errorf("livepeer process has invalid workload %q", spec.Workload)
		}
		return spec, nil
	}
	return LivepeerJobSpec{}, fmt.Errorf("process config has no Livepeer process")
}

func LivepeerJobSpecDigest(processesJSON string) (string, error) {
	spec, err := LivepeerJobSpecFromProcessesJSON(processesJSON)
	if err != nil {
		return "", err
	}
	encoded, err := json.Marshal(spec)
	if err != nil {
		return "", fmt.Errorf("encode Livepeer job spec: %w", err)
	}
	return fmt.Sprintf("%x", sha256.Sum256(encoded)), nil
}

// HasLivepeerProcesses returns true if the config contains a Livepeer process entry.
func HasLivepeerProcesses(processesJSON string) bool {
	return strings.Contains(processesJSON, `"Livepeer"`)
}

// NormalizeProcessConfigSelectors makes process track selection explicit before
// returning configs to MistServer. Missing values are filled with the defaults
// advertised and consumed by the corresponding Mist process binary, and every
// AV selector names each track type (see canonicalAVTrackSelect).
func NormalizeProcessConfigSelectors(processesJSON string) string {
	var processes []map[string]interface{}
	if err := json.Unmarshal([]byte(processesJSON), &processes); err != nil {
		return processesJSON
	}
	changed := false
	for _, proc := range processes {
		processName, ok := proc["process"].(string)
		if !ok {
			continue
		}
		switch processName {
		case "AV":
			current, ok := nonEmptyString(proc["track_select"])
			if !ok {
				current = avTrackSelectForCodec(proc["codec"])
			}
			if canonical := canonicalAVTrackSelect(current, proc["codec"]); canonical != proc["track_select"] {
				proc["track_select"] = canonical
				changed = true
			}
		case "Thumbs":
			if _, ok := nonEmptyString(proc["track_select"]); !ok {
				proc["track_select"] = "video=lowres"
				changed = true
			}
		case "Livepeer":
			if _, ok := nonEmptyString(proc["source_track"]); !ok {
				proc["source_track"] = "maxbps"
				changed = true
			}
			if _, ok := nonEmptyString(proc["track_select"]); !ok {
				proc["track_select"] = "video=maxbps"
				changed = true
			}
		}
	}
	if !changed {
		return processesJSON
	}
	out, err := json.Marshal(processes)
	if err != nil {
		return processesJSON
	}
	return string(out)
}

// LivepeerProfilesFromProcessesJSON extracts the first Livepeer target_profiles
// entry and normalizes it to match MistProcLivepeer's request header. Used per
// Livepeer process (e.g. building one process's transcode request).
func LivepeerProfilesFromProcessesJSON(processesJSON string, source SourceMediaInfo) []LivepeerJSONProfile {
	var processes []map[string]json.RawMessage
	if err := json.Unmarshal([]byte(processesJSON), &processes); err != nil {
		return nil
	}
	for _, proc := range processes {
		var processName string
		if err := json.Unmarshal(proc["process"], &processName); err != nil || processName != "Livepeer" {
			continue
		}
		var profiles []LivepeerJSONProfile
		if err := json.Unmarshal(proc["target_profiles"], &profiles); err != nil {
			return nil
		}
		return NormalizeLivepeerProfiles(profiles, source)
	}
	return nil
}

// NormalizeLivepeerProfiles mirrors MistProcLivepeer's target_profiles defaults
// before it sets the Livepeer-Transcode-Configuration header.
func NormalizeLivepeerProfiles(profiles []LivepeerJSONProfile, source SourceMediaInfo) []LivepeerJSONProfile {
	return normalizeLivepeerProfiles(profiles, source, true)
}

// normalizeLivepeerProfiles applies MistProcLivepeer's target_profiles defaults.
// With fillFPS false a profile without a frame rate keeps fps unset (0), which
// lpms treats as passing the source rate through.
func normalizeLivepeerProfiles(profiles []LivepeerJSONProfile, source SourceMediaInfo, fillFPS bool) []LivepeerJSONProfile {
	source.Width, source.Height = source.DisplaySize()
	source.Rotation = 0
	if len(profiles) == 0 {
		return nil
	}
	out := make([]LivepeerJSONProfile, 0, len(profiles))
	for _, profile := range profiles {
		p := copyLivepeerProfile(profile)
		if _, ok := p["gop"]; !ok {
			p["gop"] = "0.0"
		}
		if fillFPS && !livepeerProfileNumberSet(p, "fps") {
			fpks := int(math.Round(source.FPS * 1000))
			if fpks == 0 {
				fpks = 25000
			}
			p["fps"] = fpks
			p["fpsDen"] = 1000
		}
		if _, ok := p["profile"]; !ok {
			p["profile"] = "H264High"
		}
		if source.Width > 0 && source.Height > 0 {
			width, hasWidth := livepeerProfileInt(p, "width")
			height, hasHeight := livepeerProfileInt(p, "height")
			switch {
			case (!hasWidth || width == 0) && (!hasHeight || height == 0):
				width = source.Width
				height = source.Height
			case !hasWidth || width == 0:
				if source.Width < source.Height {
					width = height
					height = evenScaledDimension(source.Height, width, source.Width)
				} else {
					width = evenScaledDimension(source.Width, height, source.Height)
				}
			case !hasHeight || height == 0:
				height = evenScaledDimension(source.Height, width, source.Width)
			}
			if width > 0 {
				p["width"] = width
			}
			if height > 0 {
				p["height"] = height
			}
		}
		if shouldInhibitLivepeerProfile(p, source) {
			continue
		}
		delete(p, "track_inhibit")
		out = append(out, p)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func evenScaledDimension(numerator, requested, denominator int) int {
	if denominator <= 0 || requested <= 0 {
		return 0
	}
	value := int(math.Round(float64(numerator) * float64(requested) / float64(denominator)))
	if value%2 != 0 {
		value++
	}
	return value
}

// ValidateProcessConfigShape checks that explicit MistServer process configs use
// option names consumed by the target process binary. Livepeer profile *content*
// stays go-livepeer's schema (validated separately), but a Livepeer process must
// request at least one rendition — a missing/empty target_profiles is a no-op
// transcode that would otherwise become a silent source-only job, so it is
// rejected here as the single config-shape invariant rather than only downstream.
func ValidateProcessConfigShape(processesJSON string) error {
	var processes []map[string]interface{}
	if err := json.Unmarshal([]byte(processesJSON), &processes); err != nil {
		return fmt.Errorf("parse process config: %w", err)
	}
	for idx, proc := range processes {
		processName, ok := proc["process"].(string)
		if !ok {
			continue
		}
		if processName == "Livepeer" {
			raw, ok := proc["target_profiles"]
			if !ok {
				return fmt.Errorf("process[%d] Livepeer has no target_profiles", idx)
			}
			profiles, ok := raw.([]interface{})
			if !ok {
				return fmt.Errorf("process[%d] Livepeer target_profiles is not an array", idx)
			}
			if len(profiles) == 0 {
				return fmt.Errorf("process[%d] Livepeer has empty target_profiles", idx)
			}
			continue
		}
		if processName != "AV" {
			continue
		}
		for _, badKey := range []string{"height", "width", "fps"} {
			if _, ok := proc[badKey]; ok {
				return fmt.Errorf("process[%d] AV uses %q; MistProcAV expects resolution/framerate", idx, badKey)
			}
		}
		if profile, ok := proc["profile"].(string); ok {
			switch profile {
			case "", "high", "main", "baseline":
			default:
				return fmt.Errorf("process[%d] AV profile %q is not a local MistProcAV profile", idx, profile)
			}
		}
	}
	return nil
}

// localRenditionInhibit returns the track_inhibit for one local AV rendition:
// the profile's own, else one derived from the rendition size, so a source
// smaller than the rendition never gets upscaled. The Livepeer process's
// inhibit only applies to a rendition without any size. A height-only
// rendition is sized 16:9, the shape the catalog ladder uses.
func localRenditionInhibit(profile, process map[string]interface{}) string {
	if inhibit, ok := profile["track_inhibit"].(string); ok && strings.TrimSpace(inhibit) != "" {
		return inhibit
	}
	width, _ := numberAsInt(profile["width"])
	height, _ := numberAsInt(profile["height"])
	switch {
	case width > 0 && height > 0:
	case height > 0:
		width = height * 16 / 9
	case width > 0:
		height = width * 9 / 16
	default:
		if inhibit, ok := process["track_inhibit"].(string); ok {
			return inhibit
		}
		return ""
	}
	return fmt.Sprintf("video=<%dx%d", width, height)
}

func livepeerProfileResolution(profile map[string]interface{}) string {
	if resolution, ok := profile["resolution"].(string); ok && resolution != "" {
		return resolution
	}
	width, widthOK := numberAsInt(profile["width"])
	height, heightOK := numberAsInt(profile["height"])
	if (!widthOK || width <= 0) && (!heightOK || height <= 0) {
		return ""
	}
	switch {
	case widthOK && width > 0 && heightOK && height > 0:
		return fmt.Sprintf("%dx%d", width, height)
	case widthOK && width > 0:
		return fmt.Sprintf("%dx", width)
	default:
		return fmt.Sprintf("x%d", height)
	}
}

func numberAsInt(v interface{}) (int, bool) {
	switch n := v.(type) {
	case float64:
		return int(math.Round(n)), true
	case float32:
		return int(math.Round(float64(n))), true
	case int:
		return n, true
	case int64:
		return int(n), true
	case json.Number:
		f, err := n.Float64()
		if err != nil {
			return 0, false
		}
		return int(math.Round(f)), true
	default:
		return 0, false
	}
}

func copyProcessOption(dst, src map[string]interface{}, key string) {
	if value, ok := src[key]; ok {
		dst[key] = value
	}
}

func copyProcessOptionWithFallback(dst, primary, fallback map[string]interface{}, key string) {
	if value, ok := primary[key]; ok {
		dst[key] = value
		return
	}
	if value, ok := fallback[key]; ok {
		dst[key] = value
	}
}

func nonEmptyString(value interface{}) (string, bool) {
	str, ok := value.(string)
	return str, ok && str != ""
}

func avTrackSelectForCodec(value interface{}) string {
	switch avCodecKind(value) {
	case "audio":
		return "audio=all&video=none&subtitle=none&meta=none"
	case "video":
		return "video=maxbps&audio=none&subtitle=none&meta=none"
	default:
		return "audio=all&video=all"
	}
}

func avCodecKind(value interface{}) string {
	codec, ok := value.(string)
	if !ok {
		return ""
	}
	switch strings.ToLower(codec) {
	case "aac", "opus", "mp3", "mp2", "ac3", "eac3", "e-ac3", "eac-3", "flac", "wav", "pcm", "vorbis":
		return "audio"
	case "h264", "h265", "hevc", "vp8", "vp9", "av1", "mpeg2":
		return "video"
	default:
		return ""
	}
}

// canonicalAVTrackSelect appends <type>=none for every track type an AV
// selector leaves unnamed. Mist adds unnamed types to a selection, so
// "audio=all" alone also matches meta tracks (a Thumbs output) and, on a
// video-only source, starts an audio encoder on them. Subtitle and meta are
// always excluded; the A/V type opposite to the one selected (or to the
// codec's kind when neither is named) is excluded. Keys already present are
// kept as written.
func canonicalAVTrackSelect(selector string, codec interface{}) string {
	named := map[string]bool{}
	for _, part := range strings.Split(selector, "&") {
		key, _, _ := strings.Cut(part, "=")
		if key = strings.TrimSpace(key); key != "" {
			named[key] = true
		}
	}
	var missing []string
	switch {
	case named["audio"] && !named["video"]:
		missing = append(missing, "video")
	case named["video"] && !named["audio"]:
		missing = append(missing, "audio")
	case !named["audio"] && !named["video"]:
		switch avCodecKind(codec) {
		case "audio":
			missing = append(missing, "video")
		case "video":
			missing = append(missing, "audio")
		}
	}
	for _, key := range []string{"subtitle", "meta"} {
		if !named[key] {
			missing = append(missing, key)
		}
	}
	out := selector
	for _, key := range missing {
		if out != "" {
			out += "&"
		}
		out += key + "=none"
	}
	return out
}

func copyLivepeerProfile(profile LivepeerJSONProfile) LivepeerJSONProfile {
	out := make(LivepeerJSONProfile, len(profile))
	for k, v := range profile {
		out[k] = v
	}
	return out
}

func livepeerProfileNumberSet(profile LivepeerJSONProfile, key string) bool {
	v, ok := livepeerProfileFloat(profile, key)
	return ok && v != 0
}

func livepeerProfileInt(profile LivepeerJSONProfile, key string) (int, bool) {
	v, ok := livepeerProfileFloat(profile, key)
	return int(v), ok
}

func livepeerProfileFloat(profile LivepeerJSONProfile, key string) (float64, bool) {
	switch v := profile[key].(type) {
	case float64:
		return v, true
	case int:
		return float64(v), true
	case int64:
		return float64(v), true
	case json.Number:
		f, err := v.Float64()
		return f, err == nil
	default:
		return 0, false
	}
}

func processTrackInhibited(proc map[string]json.RawMessage, source SourceMediaInfo) bool {
	var selection string
	if err := json.Unmarshal(proc["track_select"], &selection); err == nil {
		for _, selector := range strings.Split(selection, "&") {
			if selector == "video=none" {
				return true
			}
		}
	}
	var raw string
	if err := json.Unmarshal(proc["track_inhibit"], &raw); err != nil {
		return false
	}
	return shouldInhibitLivepeerSelector(raw, source)
}

func shouldInhibitLivepeerProfile(profile LivepeerJSONProfile, source SourceMediaInfo) bool {
	raw, ok := profile["track_inhibit"].(string)
	if !ok {
		return false
	}
	return shouldInhibitLivepeerSelector(raw, source)
}

func shouldInhibitLivepeerSelector(raw string, source SourceMediaInfo) bool {
	if source.Width <= 0 || source.Height <= 0 {
		return false
	}
	if !strings.HasPrefix(raw, "video=<") {
		return false
	}
	dims := strings.TrimPrefix(raw, "video=<")
	parts := strings.SplitN(dims, "x", 2)
	if len(parts) != 2 {
		return false
	}
	maxWidth, errW := strconv.Atoi(parts[0])
	maxHeight, errH := strconv.Atoi(parts[1])
	if errW != nil || errH != nil {
		return false
	}
	if maxWidth == 0 && maxHeight > 0 {
		return min(source.Width, source.Height) < maxHeight
	}
	// Area comparison matches Mist's "video=<WxH" selector, so Foghorn's
	// expected ladder and the rendition set Mist actually produces agree for
	// portrait and ultrawide sources as well as landscape ones.
	return source.Width*source.Height < maxWidth*maxHeight
}

// livepeerProfileToCodec maps Livepeer profile names to MistProcAV codec names.
func livepeerProfileToCodec(profile string) string {
	switch {
	case strings.HasPrefix(profile, "H264"):
		return "H264"
	case strings.HasPrefix(profile, "VP9"):
		return "VP9"
	case strings.HasPrefix(profile, "VP8"):
		return "VP8"
	case strings.HasPrefix(profile, "AV1"):
		return "AV1"
	case strings.HasPrefix(profile, "H265"), strings.HasPrefix(profile, "HEVC"):
		return "H265"
	default:
		return profile
	}
}

func livepeerProfileToAVProfile(profile string) string {
	switch {
	case strings.Contains(profile, "ConstrainedHigh"), strings.Contains(profile, "High"):
		return "high"
	case strings.Contains(profile, "ConstrainedBaseline"), strings.Contains(profile, "Baseline"):
		return "baseline"
	case strings.Contains(profile, "Main"):
		return "main"
	default:
		return ""
	}
}

// ApplyAudioChannelPolicy keeps platform Opus outputs browser-compatible while
// AAC retains surround and a mono source remains mono.
func ApplyAudioChannelPolicy(raw string) string {
	var processes []map[string]any
	if json.Unmarshal([]byte(raw), &processes) != nil {
		return raw
	}
	changed := false
	for _, p := range processes {
		if p["process"] == "AV" && p["codec"] == "opus" && p["max_channels"] != float64(2) {
			p["max_channels"] = 2
			changed = true
		}
	}
	if !changed {
		return raw
	}
	encoded, err := json.Marshal(processes)
	if err != nil {
		return raw
	}
	return string(encoded)
}

// LiveThumbsInconsequential marks every Thumbs process of a live config inconsequential. Mist
// marks a live stream READY only once each of its processes that is not inconsequential runs, so a
// Thumbs process that fails or restarts would hold back playback; thumbnails never gate it. The
// flag changes nothing else for a live stream: Mist restarts the process as before, and the feed
// rate and buffer holds it also exempts apply to processing streams only.
func LiveThumbsInconsequential(raw string) string {
	var processes []map[string]any
	if json.Unmarshal([]byte(raw), &processes) != nil {
		return raw
	}
	changed := false
	for _, p := range processes {
		if p["process"] != "Thumbs" || p["inconsequential"] == true {
			continue
		}
		p["inconsequential"] = true
		changed = true
	}
	if !changed {
		return raw
	}
	out, err := json.Marshal(processes)
	if err != nil {
		return raw
	}
	return string(out)
}

// BoundLiveProcessRestarts prevents an unavailable live decoder from respawning
// continuously. Deliberately disabled or explicitly delayed restarts are kept.
func BoundLiveProcessRestarts(raw string) string {
	var processes []map[string]any
	if json.Unmarshal([]byte(raw), &processes) != nil {
		return raw
	}
	changed := false
	for _, p := range processes {
		if p["process"] != "AV" || p["restart_type"] == "disabled" {
			continue
		}
		delay, delayed := p["restart_delay"].(float64)
		if delayed && delay > 0 {
			continue
		}
		p["restart_type"] = "backoff"
		p["restart_delay"] = 30000
		changed = true
	}
	if !changed {
		return raw
	}
	out, err := json.Marshal(processes)
	if err != nil {
		return raw
	}
	return string(out)
}
