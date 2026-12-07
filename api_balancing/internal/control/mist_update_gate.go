package control

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// ErrMistUpdateHeld marks a MistServer update that was not sent because this
// replica could not confirm that the node's current connection may receive it.
// Nothing reached the node, so the update can be tried again later.
var ErrMistUpdateHeld = errors.New("MistServer update held")

// ErrMistRequestLoginMissing is the hold cause when this replica owns the
// node's current connection and that connection did not report
// Register.mist_request_login. Every other cause is undecided here.
var ErrMistRequestLoginMissing = errors.New("the connected Helmsman did not report that it logs in with every MistServer request; MistServer follows once a Helmsman that does connects")

// IsMistComponent matches a component name the way Helmsman does, ignoring
// surrounding whitespace, and also ignores case.
func IsMistComponent(name string) bool {
	return strings.EqualFold(strings.TrimSpace(name), "mist")
}

func updateIncludesMist(update *ipcpb.DesiredStateUpdate) bool {
	for _, component := range update.GetComponents() {
		if IsMistComponent(component.GetComponent()) {
			return true
		}
	}
	return false
}

// MistUpdateHold returns nil when a MistServer update may be sent to nodeID
// now, and otherwise an error wrapping ErrMistUpdateHeld and its cause. The
// node can reconnect after this returns, so SendLocalDesiredStateUpdate repeats
// the check on the connection it sends on.
func MistUpdateHold(nodeID string) error {
	registry.mu.RLock()
	c := registry.conns[nodeID]
	registry.mu.RUnlock()
	return connMistUpdateHold(nodeID, c)
}

// connMistUpdateHold is the only rule that allows a MistServer update. Only
// the replica that owns the node's current connection can allow one, because
// the capability exists only on that connection.
func connMistUpdateHold(nodeID string, c *conn) error {
	if c == nil {
		return fmt.Errorf("%w: %w", ErrMistUpdateHeld, ErrNotConnected)
	}
	switch readConnAuthority(context.Background(), nodeID, c, connAuthorityReadTimeout) {
	case connAuthorityConfirmed:
	case connAuthorityLost:
		return fmt.Errorf("%w: %w", ErrMistUpdateHeld, ErrConnSuperseded)
	case connAuthorityUnreadable, connAuthorityUnclaimed:
		return fmt.Errorf("%w: %w", ErrMistUpdateHeld, errConnAuthorityUnconfirmed)
	}
	if !c.mistRequestLogin {
		return fmt.Errorf("%w: %w", ErrMistUpdateHeld, ErrMistRequestLoginMissing)
	}
	return nil
}

// sendMistUpdate checks and sends on the same connection. The check runs while
// holding sendGate, as in every fenced dispatch, so a reconnect cannot redirect
// the update to a connection that was not checked.
func sendMistUpdate(nodeID string, c *conn, msg *ipcpb.ControlMessage) error {
	c.sendGate.Lock()
	defer c.sendGate.Unlock()
	if hold := connMistUpdateHold(nodeID, c); hold != nil {
		return hold
	}
	logNodeUpdateSend(nodeID, c, msg)
	return c.stream.Send(msg)
}

const updateSendLogMessage = "Sending node update"

// logNodeUpdateSend records what is about to be sent on connection c. It logs
// a hash of each package URL, never the URL, which can carry a signed token.
func logNodeUpdateSend(nodeID string, c *conn, msg *ipcpb.ControlMessage) {
	update := msg.GetDesiredStateUpdate()
	if registry == nil || registry.log == nil || update == nil {
		return
	}
	components := make([]string, 0, len(update.GetComponents()))
	for _, component := range update.GetComponents() {
		urlHash := sha256.Sum256([]byte(component.GetArtifactUrl()))
		components = append(components, fmt.Sprintf("%s %s %s url-sha256:%s",
			component.GetComponent(), component.GetVersion(), component.GetChecksum(), hex.EncodeToString(urlHash[:8])))
	}
	registry.log.WithFields(logging.Fields{
		"node_id":          nodeID,
		"cluster_id":       update.GetClusterId(),
		"target_release":   update.GetTargetRelease(),
		"attempt_id":       msg.GetRequestId(),
		"components":       components,
		"connection_fence": c.fence,
		"replica":          GetInstanceID(),
	}).Info(updateSendLogMessage)
}

// LogNodeUpdateHold logs why an update was held. A replica without the node's
// connection logs at debug level, because the replica that has it decides.
func LogNodeUpdateHold(nodeID, targetRelease string, hold error) {
	if registry == nil || registry.log == nil {
		return
	}
	entry := registry.log.WithError(hold).WithFields(logging.Fields{"node_id": nodeID, "target_release": targetRelease})
	if errors.Is(hold, ErrNotConnected) {
		entry.Debug("Node update left to the replica that holds its connection")
		return
	}
	entry.Warn("Node update held")
}
