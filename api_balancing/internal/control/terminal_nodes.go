package control

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"frameworks/api_balancing/internal/database/foghorndb"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// TerminalNodeCheckInterval bounds how long an evicted or retired node keeps a
// control stream that it opened before.
const TerminalNodeCheckInterval = 30 * time.Second

const terminalNodeCheckTimeout = 10 * time.Second

// TerminalNodeEndsWithin is how long a node can still get media from this cell
// after it was evicted or retired, while Quartermaster answers.
const TerminalNodeEndsWithin = TerminalNodeCheckInterval + terminalNodeCheckTimeout

type listTerminalNodesFunc func(ctx context.Context, nodeIDs []string) (*quartermasterpb.ListTerminalNodesResponse, error)

// StartTerminalNodeLoop ends what this cell holds for nodes that Quartermaster
// has evicted or retired. A registration checks the node only when it connects,
// and a saved admission is used without Quartermaster during an outage.
func StartTerminalNodeLoop(ctx context.Context, interval time.Duration, logger logging.Logger) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			client := quartermasterClient
			if client == nil {
				continue
			}
			checkCtx, cancel := context.WithTimeout(ctx, terminalNodeCheckTimeout)
			err := endTerminalNodes(checkCtx, client.ListTerminalNodes)
			cancel()
			if err != nil {
				logger.WithError(err).Warn("Could not end every evicted or retired node; the next check repeats it")
			}
		}
	}
}

// TerminalNodes returns which of nodeIDs Quartermaster has evicted or retired
// and since when, and which no cell ever reported.
func TerminalNodes(ctx context.Context, nodeIDs []string) (*quartermasterpb.ListTerminalNodesResponse, error) {
	client := quartermasterClient
	if client == nil {
		return nil, errors.New("no connection to Quartermaster")
	}
	return client.ListTerminalNodes(ctx, nodeIDs)
}

// endTerminalNodes deletes the saved admission of each terminal node and ends
// its streams on every replica. A failed lookup changes nothing.
func endTerminalNodes(ctx context.Context, listTerminal listTerminalNodesFunc) error {
	identities, err := heldNodeIdentities(ctx)
	if err != nil || len(identities) == 0 {
		return err
	}
	terminal, err := listTerminal(ctx, slices.Sorted(maps.Keys(identities)))
	if status.Code(err) == codes.Unimplemented {
		// This Quartermaster is older than the call. It still refuses the node's
		// next registration.
		return nil
	}
	if err != nil {
		return fmt.Errorf("list terminal nodes: %w", err)
	}
	var failures []error
	for _, nodeID := range terminal.GetNodeIds() {
		if db != nil {
			if err := foghorndb.New(db).DeleteNodeAdmission(ctx, nodeID); err != nil {
				failures = append(failures, fmt.Errorf("delete admission of node %s: %w", nodeID, err))
			}
		}
		for digest := range identities[nodeID] {
			if err := endRefusedIdentity(ctx, digest); err != nil {
				failures = append(failures, fmt.Errorf("end streams of node %s: %w", nodeID, err))
			}
		}
	}
	return errors.Join(failures...)
}

// heldNodeIdentities returns the key digests this replica's streams and the
// cell's saved admissions hold for each canonical node.
func heldNodeIdentities(ctx context.Context) (map[string]map[string]struct{}, error) {
	identities := map[string]map[string]struct{}{}
	add := func(nodeID, digest string) {
		if nodeID == "" || digest == "" {
			return
		}
		if identities[nodeID] == nil {
			identities[nodeID] = map[string]struct{}{}
		}
		identities[nodeID][digest] = struct{}{}
	}
	if registry != nil {
		registry.mu.RLock()
		for _, c := range registry.conns {
			add(c.canonicalID, c.identityDigest)
		}
		registry.mu.RUnlock()
	}
	if db != nil {
		admissions, err := foghorndb.New(db).ListNodeAdmissionIdentities(ctx)
		if err != nil {
			return nil, fmt.Errorf("list node admissions: %w", err)
		}
		for _, admission := range admissions {
			add(admission.CanonicalNodeID, nodeIdentityDigest(admission.PublicKeyEd25519))
		}
	}
	return identities, nil
}
