package control

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	neturl "net/url"
	"strings"
	"time"

	"frameworks/api_balancing/internal/database/foghorndb"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// dvrSourceTimeout is below the time that Helmsman waits for the answer. Tests
// shorten it.
var dvrSourceTimeout = 1500 * time.Millisecond

// DVRSourceURL returns the source to send to storageNodeID for a recording of
// sourceNodeID's stream. raw is the source's own URL, which stays in the stored
// start so that every send decides again. It is empty when both are one node.
// When the facts cannot be read, the error is no noderelay.ErrRefused and
// nothing may be sent, so that a later try decides.
func DVRSourceURL(ctx context.Context, tenantID, sourceNodeID, storageNodeID, raw string) (string, error) {
	url, _, err := dvrSource(ctx, tenantID, sourceNodeID, storageNodeID, raw)
	return url, err
}

// dvrSource puts the source credential of the writer's pull on the URL, so the
// source node admits the pull as that pull and not as a viewer. A pull that
// cannot be bound (see LocalSourcePullURL) is sent without one and the source
// evaluates it as a viewer. The URL always names an address instead of a
// name: MistServer accepts a private name with the credential only for pull+
// relays, and a recording's source is a live stream.
func dvrSource(ctx context.Context, tenantID, sourceNodeID, storageNodeID, raw string) (string, RelayDecision, error) {
	if strings.TrimSpace(raw) == "" {
		return "", RelayDecision{}, nil
	}
	decision, err := decideRelay(ctx, tenantID, LocalRelaySource(sourceNodeID), storageNodeID)
	if err != nil {
		return "", RelayDecision{}, err
	}
	credentialed, _ := LocalSourcePullURL(ctx, tenantID, dtscRuntimeName(raw), sourceNodeID, storageNodeID, raw)
	url, err := RelaySourceURL(ctx, credentialed, decision, true)
	return url, decision, err
}

// dtscRuntimeName is the stream that a DTSC URL names in its path.
func dtscRuntimeName(raw string) string {
	u, err := neturl.Parse(raw)
	if err != nil {
		return ""
	}
	return strings.Trim(u.Path, "/")
}

// processDVRSourceRequest answers where nodeID, which is the authenticated
// node, may read the source of a recording that it writes. An empty answer
// ends the node's last answer, which leaves public addresses only. There is no
// answer when a read fails, or when the time ends while the facts allow private
// addresses. The node's last answer then counts until it expires.
func processDVRSourceRequest(req *ipcpb.DVRSourceRequest, nodeID string, stream ipcpb.HelmsmanControl_ConnectServer, logger logging.Logger) {
	ctx, cancel := context.WithTimeout(context.Background(), dvrSourceTimeout)
	defer cancel()
	resp := &ipcpb.DVRSourceResponse{RequestId: req.GetRequestId()}
	url, decision, err := recordingSource(ctx, req, nodeID, logger)
	if errors.Is(err, errRelayReadFailed) || (err != nil && decision.PrivateAllowed && ctx.Err() != nil) {
		logger.WithError(err).WithFields(logging.Fields{"dvr_hash": req.GetDvrHash(), "node_id": nodeID}).
			Warn("No decision about a recording's source")
		return
	}
	if err != nil {
		logger.WithError(err).WithFields(logging.Fields{"dvr_hash": req.GetDvrHash(), "node_id": nodeID}).
			Warn("No source address for a recording")
	} else {
		resp.SourceUrl = url
		if decision.PrivateAllowed {
			resp.ValidSeconds = max(0, int64(time.Until(decision.ValidUntil)/time.Second))
		}
	}
	if err := stream.Send(&ipcpb.ControlMessage{
		RequestId: req.GetRequestId(),
		SentAt:    timestamppb.Now(),
		Payload:   &ipcpb.ControlMessage_DvrSourceResponse{DvrSourceResponse: resp},
	}); err != nil {
		logger.WithError(err).WithField("node_id", nodeID).Warn("Failed to send a recording's source address")
	}
}

func recordingSource(ctx context.Context, req *ipcpb.DVRSourceRequest, nodeID string, logger logging.Logger) (string, RelayDecision, error) {
	runtimeName := strings.TrimSpace(req.GetSourceRuntimeName())
	if db == nil || runtimeName == "" || req.GetDvrHash() == "" || nodeID == "" {
		return "", RelayDecision{}, errors.New("recording source request is incomplete")
	}
	recording, err := foghorndb.New(db).GetRecordingSource(ctx, req.GetDvrHash())
	if errors.Is(err, sql.ErrNoRows) {
		return "", RelayDecision{}, errors.New("recording is not active")
	}
	if err != nil {
		return "", RelayDecision{}, fmt.Errorf("%w: %w", errRelayReadFailed, err)
	}
	if recording.NodeID != nodeID || recording.SourceNodeID == "" || recording.SourceNodeID == nodeID ||
		(runtimeName != recording.SourceRuntimeName && runtimeName != recording.PreviousSourceRuntimeName) {
		return "", RelayDecision{}, errors.New("recording has another writer or source")
	}
	raw := BuildDTSCURI(recording.SourceNodeID, runtimeName, logger)
	if raw == "" {
		return "", RelayDecision{}, errors.New("recording source has no DTSC output")
	}
	return dvrSource(ctx, recording.TenantID, recording.SourceNodeID, nodeID, raw)
}
