package triggers

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"net/url"
	"path"
	"strings"
	"time"

	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/federation"
	"frameworks/api_balancing/internal/state"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/placement"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// acceptedSourcePull reports whether a connection at nodeID is the DTSC pull this
// origin accepted for a peer destination (NotifyOriginPull) against the node's
// current publisher generation or configured source mode. Such a connection is
// the prepared source path placement arranged, not a viewer: final viewer
// admission would otherwise evaluate the origin node against the viewer policy
// and refuse the replica. Only the DTSC connector qualifies, and only while the
// accepted pull is current.
func (p *Processor) acceptedSourcePull(ctx context.Context, internalName, nodeID, connector, requestURL string) bool {
	if !strings.EqualFold(strings.TrimSpace(connector), "DTSC") {
		return false
	}
	registry := p.preparedSourceRegistry
	if registry == nil {
		registry = control.StreamRegistryInstance
	}
	if registry == nil {
		return false
	}
	pull, ok := registry.AcceptedOutboundPull(ctx, internalName, nodeID, control.SourcePullCredential(requestURL), time.Now())
	if ok && pull.SourceRuntimeName != "" {
		requested, err := url.Parse(requestURL)
		if err != nil || path.Base(requested.Path) != pull.SourceRuntimeName {
			return false
		}
	}
	if ok && p.logger != nil {
		p.logger.WithFields(map[string]any{"internal_name": internalName, "node_id": nodeID, "dest_cluster": pull.DestClusterID, "dest_node": pull.DestNodeID}).Info("Admitting DTSC connection as accepted origin pull")
	}
	return ok
}

// acceptedProcessingSourceRead reports whether a Mist HTTP output at nodeID is
// Helmsman staging a processing job's node-local source (a /view cut of the
// live buffer, rolling DVR or chapter) with the credential Foghorn minted for
// that job (ProcessingSourceCredential). Such a read is the platform producing
// an artifact on the node that holds the source bytes, not a viewer: without
// this, a serve policy that does not prefer the ingest cluster refuses the
// ingest node its own buffer and every clip from live fails to stage. The DTSC
// connector is the origin-pull path and never qualifies here.
func (p *Processor) acceptedProcessingSourceRead(tenantID, internalName, nodeID, connector, requestURL string) (string, bool) {
	if strings.EqualFold(strings.TrimSpace(connector), "DTSC") || strings.TrimSpace(connector) == "" {
		return "", false
	}
	artifactHash, ok := control.AcceptedProcessingSourceRead(requestURL, tenantID, internalName, nodeID, time.Now())
	if ok && p.logger != nil {
		p.logger.WithFields(map[string]any{"internal_name": internalName, "node_id": nodeID, "connector": connector, "artifact_hash": artifactHash}).Info("Admitting Mist output as processing source read")
	}
	return artifactHash, ok
}

// isMediaPreviewConnector reports whether a Mist connector serves images of a
// stream's media: a JPG snapshot or ThumbVTT preview sprites. Mist opens no
// viewer session for a JPG and USER_NEW admits ThumbVTT as a non-viewer asset,
// so PLAY_REWRITE is where the stream's playback policy applies to them.
func isMediaPreviewConnector(connector string) bool {
	switch strings.ToLower(strings.TrimSpace(connector)) {
	case "jpg", "thumbvtt":
		return true
	}
	return false
}

// isStreamInfoRequest reports whether a Mist HTTP request asks for stream
// info: json_<stream>.js or info_<stream>.js (the stream's tracks, sources and
// state) or <stream>.smil (its video tracks' sizes and bitrates). Mist answers
// them without waiting for a viewer session's USER_NEW. The path is read
// without URL parsing so no spelling of it escapes the check.
func isStreamInfoRequest(connector, requestURL string) bool {
	if !strings.EqualFold(strings.TrimSpace(connector), "HTTP") {
		return false
	}
	requestPath, _, _ := strings.Cut(strings.TrimSpace(requestURL), "?")
	requestPath, _, _ = strings.Cut(requestPath, "#")
	base := strings.ToLower(requestPath[strings.LastIndex(requestPath, "/")+1:])
	if strings.HasSuffix(base, ".smil") {
		return true
	}
	return strings.HasSuffix(base, ".js") && (strings.HasPrefix(base, "json_") || strings.HasPrefix(base, "info_"))
}

// playRewritePolicyRequest returns the kind of a PLAY_REWRITE request whose
// playback policy is applied at PLAY_REWRITE, or "" for one checked later or
// not at all: media previews (no viewer session), stream info (no viewer
// session, and it discloses the stream's sources) and plays Mist may count as
// output sessions, for which USER_NEW never runs (mist.PlayRewriteDecidesPlayback:
// DTSC, and SRT on the protocol port; a platform DTSC pull is admitted by its source
// credential before this). Helmsman's own reads carry
// no viewer credential and are not checked. Stream info from a Mist build that
// does not report the request's headers is not checked either: that build
// cannot report the origin or the bearer token a viewer sends, so the check
// would refuse viewers whose media session USER_NEW admits.
func playRewritePolicyRequest(play *ipcpb.ViewerResolveTrigger) string {
	if play.GetSidecarRead() {
		return ""
	}
	if isMediaPreviewConnector(play.GetOutputType()) {
		return "media preview"
	}
	if mist.PlayRewriteDecidesPlayback(play.GetOutputType()) {
		return "output session play"
	}
	if isStreamInfoRequest(play.GetOutputType(), play.GetRequestUrl()) && play.Origin != nil {
		return "stream info"
	}
	return ""
}

// playRewriteStartingPolicyRequest returns the kind of a PLAY_REWRITE request
// whose playback policy decides before it is told its source is starting, or
// "". Media requests are included, which USER_NEW otherwise checks once the
// source is live, but only from a Mist that reports the request's headers:
// without them the bearer token and origin a viewer presents cannot be
// checked, so the policy would refuse viewers USER_NEW admits.
func playRewriteStartingPolicyRequest(play *ipcpb.ViewerResolveTrigger) string {
	if kind := playRewritePolicyRequest(play); kind != "" {
		return kind
	}
	if play.GetSidecarRead() || play.Origin == nil || !mist.IsPlaybackViewerRequest(play.GetOutputType(), play.GetRequestUrl()) {
		return ""
	}
	return "playback"
}

// ViewerPlacementConnection contains server-resolved identity and Mist connection
// evidence. A resolver must derive the playback format, signed object identity
// and owner generation itself; URL query parameters and prefilled geo are not
// inputs. The request URL's path only chooses among the formats of the
// reported connector.
type ViewerPlacementConnection struct {
	TenantID, InternalName, ClusterID, NodeID string
	Connector, RequestURL, ClientAddress      string
	PreSource                                 bool
}

// protocol is the canonical registry format the connection plays, which
// placement admission requires the node to offer.
func (connection ViewerPlacementConnection) protocol() (string, error) {
	var format mist.FormatID
	var err error
	if connection.PreSource {
		format, err = mist.PlayRewriteFormat(connection.Connector, connection.RequestURL)
	} else {
		format, err = mist.ViewerFormat(connection.Connector, connection.RequestURL)
	}
	return string(format), err
}

type ViewerPlacementAdmission func(context.Context, ViewerPlacementConnection) (federation.PlacementAdmissionDecision, error)

// SetViewerPlacementAdmission configures pre-source and final viewer admission before processing
// starts. Calling it requires placement even when the adapter is unavailable;
// clearing an installed adapter cannot restore the legacy public-marker bypass.
func (p *Processor) SetViewerPlacementAdmission(admission ViewerPlacementAdmission) {
	p.viewerPlacementRequired = true
	p.viewerPlacementAdmission = admission
}

// playbackPlacementError is the PLAY_REWRITE answer to a failed placement
// admission. A policy denial, a connector placement cannot serve here and a
// refused viewer reservation are refusals; authority that has not arrived, an
// unavailable dependency, a timeout and every other failure stay retryable.
func playbackPlacementError(connector string, err error) error {
	wrapped := fmt.Errorf("playback placement admission failed for connector %q: %w", connector, err)
	if refusal := viewerReservationRefusal(err, wrapped); refusal != nil {
		return refusal
	}
	switch {
	case errors.Is(err, mist.ErrUnsupportedViewerProtocol) || errors.Is(err, federation.ErrProtocolNotOffered):
		return &control.PlaybackRefusal{Reason: "protocol_not_offered", Message: wrapped.Error(), Cause: wrapped}
	case control.ClassifyViewerPlacementError(err) == control.ViewerPlacementDenied:
		return &control.PlaybackRefusal{Reason: "placement_denied", Message: wrapped.Error(), Cause: wrapped}
	}
	return &control.PlaybackUnavailable{Stage: control.PlaybackStagePlacement, Err: wrapped}
}

func isPlaybackRefusal(err error) bool {
	var refusal *control.PlaybackRefusal
	return errors.As(err, &refusal)
}

// viewerReservationRefusal is the refusal for a viewer whose egress could not
// be reserved, whichever step reserved it, or nil when err is something else.
// A node out of egress capacity and a session ID held for another stream are
// refusals. A node that is not connected and a bandwidth store that did not
// answer are not: they stay retryable.
func viewerReservationRefusal(err, answer error) error {
	switch {
	case errors.Is(err, state.ErrNodeEgressCapacityExhausted):
		return &control.PlaybackRefusal{Reason: "capacity", Message: answer.Error(), Cause: answer}
	case errors.Is(err, state.ErrViewerSessionOtherStream):
		return &control.PlaybackRefusal{Reason: "session_in_use", Message: answer.Error(), Cause: answer}
	}
	return nil
}

// viewerStartError is the PLAY_REWRITE answer to a viewer that could not
// start: a refusal of its reservation, or a retryable fault.
func viewerStartError(err error) error {
	if refusal := viewerReservationRefusal(err, err); refusal != nil {
		return refusal
	}
	if err == nil {
		return &control.PlaybackUnavailable{Stage: control.PlaybackStageViewer, Err: errors.New("viewer could not be started")}
	}
	return &control.PlaybackUnavailable{Stage: control.PlaybackStageViewer, Err: fmt.Errorf("start viewer: %w", err)}
}

func (p *Processor) checkViewerPlacement(ctx context.Context, tenantID, internalName, clusterID, nodeID string, viewer *ipcpb.ViewerConnectTrigger) (*federation.PlacementAdmissionDecision, error) {
	return p.checkPlacementConnection(ctx, ViewerPlacementConnection{TenantID: tenantID, InternalName: internalName, ClusterID: clusterID, NodeID: nodeID,
		Connector: viewer.GetConnector(), RequestURL: viewer.GetRequestUrl(), ClientAddress: viewer.GetHost()})
}

func (p *Processor) checkPlacementConnection(ctx context.Context, connection ViewerPlacementConnection) (*federation.PlacementAdmissionDecision, error) {
	tenantID, internalName, clusterID, nodeID := connection.TenantID, connection.InternalName, connection.ClusterID, connection.NodeID
	if p.viewerPlacementAdmission == nil {
		return nil, errors.New("viewer placement admission is unavailable")
	}
	for _, identity := range []string{tenantID, internalName, clusterID, nodeID} {
		if identity == "" || identity != strings.TrimSpace(identity) {
			return nil, errors.New("viewer placement identity is unavailable")
		}
	}
	protocol, protocolErr := connection.protocol()
	if protocolErr != nil {
		return nil, protocolErr
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	started := time.Now()
	decision, err := p.viewerPlacementAdmission(ctx, connection)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	digest, digestErr := hex.DecodeString(decision.PolicyDigest)
	if decision.TenantID != tenantID || decision.InternalName != internalName || decision.ClusterID != clusterID || decision.NodeID != nodeID || decision.Verb != placement.Serve ||
		decision.ObjectID == "" || decision.SourceGeneration == "" || decision.Protocol != protocol ||
		decision.PolicyRevision > math.MaxInt64 || decision.ParentRevision > math.MaxInt64 || digestErr != nil || len(digest) != 32 || hex.EncodeToString(digest) != decision.PolicyDigest ||
		decision.TenantAuthorityVersion <= 0 || decision.ObjectAuthorityVersion <= 0 ||
		!time.Now().Before(decision.ExpiresAt) || decision.ExpiresAt.After(started.Add(placement.PreparationLifetime)) {
		return nil, errors.New("viewer placement decision is expired or not bound to this connection")
	}
	return &decision, nil
}
