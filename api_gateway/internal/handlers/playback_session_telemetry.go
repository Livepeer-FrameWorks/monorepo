package handlers

import (
	sharedmw "github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	"net/http"
	"strings"
	"time"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"

	"github.com/gin-gonic/gin"
)

// playbackSessionMaxBody caps the session beacon body. Session deltas are small;
// the larger ceiling (vs boot) leaves room for the VOD retention histogram that
// folds into this beacon for VOD content.
const playbackSessionMaxBody = 32 * 1024

// PlaybackSessionHandler ingests browser-originated viewer-experienced QoE deltas.
//
// Unlike the one-shot boot trace, a session emits a sequence of these beacons
// (heartbeats + a final on page hide); every counter is an additive delta and
// earlier heartbeats remain useful when the final beacon is lost. Trust model is
// identical to the boot beacon: the shared BeaconIntake derives attribution
// from Commodore, rate-limits per IP, and verifies the telemetry token; this
// handler mints the canonical event_id and forwards a PlaybackSessionQoe to
// Decklog.
type PlaybackSessionHandler struct {
	intake  *BeaconIntake
	decklog triggerSink
}

// NewPlaybackSessionHandler builds the session beacon handler on a shared
// BeaconIntake (see NewPlaybackTelemetryHandler).
func NewPlaybackSessionHandler(intake *BeaconIntake, decklogClient triggerSink) *PlaybackSessionHandler {
	return &PlaybackSessionHandler{
		intake:  intake,
		decklog: decklogClient,
	}
}

// playbackSessionBody mirrors the player's session QoE beacon (camelCase).
// Ownership fields are deliberately absent — attribution is server-derived.
type playbackSessionBody struct {
	ContentID      string `json:"contentId"`
	SessionID      string `json:"sessionId"`
	ContentType    string `json:"contentType"`
	IsLive         bool   `json:"isLive"`
	PlayerType     string `json:"playerType"`
	Protocol       string `json:"protocol"`
	PlayerVersion  string `json:"playerVersion"`
	ConnectionType string `json:"connectionType"`

	BeaconSeq   uint32 `json:"beaconSeq"`
	IsFinal     bool   `json:"isFinal"`
	FlushReason string `json:"flushReason"`

	// Additive deltas for the window since the previous beacon.
	PlayedMs      beaconCount `json:"playedMs"`
	RebufferMs    beaconCount `json:"rebufferMs"`
	RebufferCount uint32      `json:"rebufferCount"`
	SeekWaitMs    beaconCount `json:"seekWaitMs"`

	FrameStatsSupported bool        `json:"frameStatsSupported"`
	FramesDecoded       beaconCount `json:"framesDecoded"`
	FramesDropped       beaconCount `json:"framesDropped"`
	FramesCorrupted     beaconCount `json:"framesCorrupted"`

	FirstFrame bool   `json:"firstFrame"`
	FatalError bool   `json:"fatalError"`
	ErrorCode  string `json:"errorCode"`

	// Delivery quality (time-weighted bitrate, ABR switches, EBVS, live-edge).
	BitrateBpsSeconds  beaconCount `json:"bitrateBpsSeconds"`
	AbrUpswitchCount   uint32      `json:"abrUpswitchCount"`
	AbrDownswitchCount uint32      `json:"abrDownswitchCount"`
	PlayIntent         bool        `json:"playIntent"`
	LiveEdgeLatencyMs  uint32      `json:"liveEdgeLatencyMs"`

	// VOD retention histogram (absent for live). Sparse parallel arrays of
	// per-bucket watched-seconds deltas for this window.
	BucketWidthS            uint32    `json:"bucketWidthS"`
	AssetDurationS          uint32    `json:"assetDurationS"`
	RetentionBuckets        []uint32  `json:"retentionBuckets"`
	RetentionSecondsWatched []float32 `json:"retentionSecondsWatched"`
	MaxBucketReached        uint32    `json:"maxBucketReached"`

	// TelemetryToken is the signed resolve-time token; when valid and its content
	// id matches, Bridge stamps the serving node/cluster and cluster_attributed.
	TelemetryToken string `json:"telemetryToken"`
}

// Handle is the POST /playback/telemetry/session entrypoint.
func (h *PlaybackSessionHandler) Handle(c *gin.Context) {
	setBeaconCORS(c)

	// Generous per-IP backstop before we read a body — bounds a client flooding by
	// rotating session ids, without starving a large NAT.
	if h.intake.rateLimitedKey(c, "sessionqoe-ip:"+sharedmw.IPRateLimitKey(sharedmw.AttributedClientIP(c)), beaconSessionIPLimit, beaconSessionIPBurst) {
		h.intake.observe("session", "rate_limited")
		return
	}

	var body playbackSessionBody
	if !bindBeaconBody(c, playbackSessionMaxBody, &body) {
		h.intake.observe("session", "invalid_body")
		return
	}

	contentID, ok := validContentID(body.ContentID)
	if !ok {
		h.intake.observe("session", "invalid_content_id")
		c.Status(http.StatusNoContent)
		return
	}

	// session_id is the dedupe + retention identity (ReplacingMergeTree key, per-session
	// rollups). An empty/oversized one would collapse unrelated sessions together and
	// bypass the per-session limiter — drop the beacon rather than corrupt the data.
	sessionID := strings.TrimSpace(body.SessionID)
	if sessionID == "" || len(sessionID) > 256 {
		h.intake.observe("session", "invalid_session_id")
		c.Status(http.StatusNoContent)
		return
	}
	body.SessionID = sessionID // store the trimmed id (the dedupe key)

	if !body.possible() {
		h.intake.observe("session", "invalid_values")
		c.Status(http.StatusNoContent)
		return
	}

	// Per-(IP, session) budget: each viewer session gets its own allowance so many
	// viewers behind one NAT don't starve each other's heartbeats.
	if h.intake.rateLimitedKey(c, "sessionqoe:"+sharedmw.AttributedClientIP(c)+":"+sessionID, beaconSessionLimit, beaconSessionBurst) {
		h.intake.observe("session", "rate_limited")
		return
	}

	attr, ok := h.intake.resolveAttribution(c.Request.Context(), contentID)
	if !ok || attr.tenantID == "" {
		h.intake.observe("session", "unresolved")
		c.Status(http.StatusNoContent)
		return
	}

	trigger, outcome := h.buildTrigger(contentID, &body, attr)
	if err := h.decklog.SendTriggerContext(c.Request.Context(), trigger); err != nil {
		outcome = "decklog_error"
		h.intake.logger.WithError(err).Warn("playback session telemetry: Decklog send failed")
		// Still 204 — the client neither retries nor learns the backend state.
	}
	h.intake.observe("session", outcome)
	c.Status(http.StatusNoContent)
}

// HandleOptions answers CORS preflight for the public beacon.
func (h *PlaybackSessionHandler) HandleOptions(c *gin.Context) {
	setBeaconCORS(c)
	c.Status(http.StatusNoContent)
}

func (h *PlaybackSessionHandler) buildTrigger(contentID string, body *playbackSessionBody, attr beaconAttribution) (*ipcpb.MistTrigger, string) {
	contentType := body.ContentType
	if contentType == "" {
		contentType = attr.contentType
	}

	qoe := &ipcpb.PlaybackSessionQoe{
		ArtifactHash:      attr.artifactHash,
		InternalName:      attr.internalName,
		OriginClusterId:   attr.originClusterID,
		ClusterAttributed: false,

		ContentId:         contentID,
		SessionId:         body.SessionID,
		ClientTimestampMs: time.Now().UnixMilli(),

		BeaconSeq:   body.BeaconSeq,
		IsFinal:     body.IsFinal,
		FlushReason: beaconLabel(body.FlushReason),

		PlayerType:     beaconLabel(body.PlayerType),
		Protocol:       beaconLabel(body.Protocol),
		ContentType:    beaconLabel(contentType),
		IsLive:         body.IsLive,
		ConnectionType: beaconLabel(body.ConnectionType),
		PlayerVersion:  beaconLabel(body.PlayerVersion),

		PlayedMs:      uint64(body.PlayedMs),
		RebufferMs:    uint64(body.RebufferMs),
		RebufferCount: body.RebufferCount,
		SeekWaitMs:    uint64(body.SeekWaitMs),

		FrameStatsSupported: body.FrameStatsSupported,
		FramesDecoded:       uint64(body.FramesDecoded),
		FramesDropped:       uint64(body.FramesDropped),
		FramesCorrupted:     uint64(body.FramesCorrupted),

		FirstFrame: body.FirstFrame,
		FatalError: body.FatalError,
		ErrorCode:  beaconLabel(body.ErrorCode),

		BitrateBpsSeconds:  uint64(body.BitrateBpsSeconds),
		AbrUpswitchCount:   body.AbrUpswitchCount,
		AbrDownswitchCount: body.AbrDownswitchCount,
		PlayIntent:         body.PlayIntent,
		LiveEdgeLatencyMs:  body.LiveEdgeLatencyMs,
	}
	// The VOD timeline and the furthest position are carried whenever the client
	// knows the timeline, independent of watched buckets, so a seek-only session
	// still counts in the retention curve.
	body.applyTimeline(qoe)
	if attr.tenantID != "" {
		qoe.TenantId = &attr.tenantID
	}
	if attr.streamID != "" {
		qoe.StreamId = &attr.streamID
	}

	// Cluster attribution is trusted ONLY from a valid telemetry token whose
	// content id matches this beacon (same rule as the boot beacon).
	claims, attributed, outcome := h.intake.clusterClaims(contentID, body.TelemetryToken)
	if attributed {
		qoe.NodeId = claims.NodeID
		qoe.ServingClusterId = claims.ServingClusterID
		if claims.OriginClusterID != "" {
			qoe.OriginClusterId = claims.OriginClusterID
		}
		qoe.ClusterAttributed = true
	}

	trigger := &ipcpb.MistTrigger{
		TriggerType: "PLAYBACK_SESSION_QOE",
		Timestamp:   time.Now().Unix(),
		EventId:     newBeaconEventID(), // Bridge mints the canonical (Kafka-replay) dedup key
		TriggerPayload: &ipcpb.MistTrigger_PlaybackSessionQoe{
			PlaybackSessionQoe: qoe,
		},
	}
	if attr.tenantID != "" {
		trigger.TenantId = &attr.tenantID
	}
	if attr.streamID != "" {
		trigger.StreamId = &attr.streamID
	}
	if attr.originClusterID != "" {
		trigger.OriginClusterId = &attr.originClusterID
	}
	return trigger, outcome
}
