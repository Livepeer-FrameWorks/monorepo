package triggers

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/state"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	clusterpeerpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/cluster_peer"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/streamident"
)

// reportScope is the entitlement a node's cluster needs before its report
// about a tenant's media is attributed to that tenant.
type reportScope string

const (
	// reportServe covers delivery reports (viewer sessions, buffer ends, output
	// pushes) and reports from storage nodes (recordings, processes of stored
	// DVR and VOD), which storage placement picks under the serve predicate.
	// The predicate is the one USER_NEW admits viewers under.
	reportServe reportScope = "serve"
	// reportRun covers ingest and transcode reports: the cluster must be the
	// tenant's official cluster or a granted one, where its publishers are
	// admitted and its processing jobs routed.
	reportRun reportScope = "run"
)

// processReportScope picks the scope of a process billing sample: processes of
// a stored DVR or VOD run on its storage node, any other on the publisher or
// the processing job's node.
func processReportScope(sourceName string) reportScope {
	switch streamident.Parse(sourceName).Kind {
	case streamident.KindArtifactDVR, streamident.KindArtifactVOD:
		return reportServe
	}
	return reportRun
}

// errReportRefused marks a report from a node whose cluster may not serve or
// run the claimed tenant's media and that holds no session admitted for it.
// The report is acknowledged and discarded.
var errReportRefused = errors.New("reporting node is not entitled to the claimed tenant")

// Seams so tests decide entitlement and session evidence without Quartermaster
// or a database.
var (
	tenantClusterEntitlement = control.TenantClusterEntitlement
	ingestSessionHeldOnNode  = control.IngestSessionHeldOnNode
	artifactJobHeldOnNode    = control.ArtifactJobHeldOnNode
)

// attributeNodeReport is the attribution gate every handler calls. Handler
// tests that are not about attribution replace it; attribution tests restore
// (*Processor).attributeReport.
var attributeNodeReport = (*Processor).attributeReport

// attributeReport decides whether a node's usage or lifecycle report about
// streamName may be attributed to tenantID. Any node can name any stream, and
// tenants run their own private-cluster edges, so the resolved owner alone
// proves nothing about the reporter. The reporter's cluster comes from
// server-owned node state or its authenticated session, never the payload.
//
// The report is attributed when that cluster is entitled for the tenant now,
// or when the node holds a session admitted for it (a viewer admitted by
// USER_NEW for sessionID, a push or pull ingest of the stream, or the
// processing job or DVR recording behind a processing+ or dvr+ stream): a session
// admitted while the cluster had access keeps reporting after the access is
// revoked. It returns errReportRefused when neither holds, and another error
// when entitlement or session evidence could not be read, so durable reports
// are retried from Helmsman's WAL instead of dropped or accepted unchecked.
func (p *Processor) attributeReport(ctx context.Context, trigger *ipcpb.MistTrigger, sessionCluster, tenantID, streamName string, scope reportScope, sessionID string) error {
	nodeID := strings.TrimSpace(trigger.GetNodeId())
	cluster := strings.TrimSpace(p.resolveNodeClusterIDWithContext(ctx, nodeID))
	if cluster == "" {
		cluster = strings.TrimSpace(sessionCluster)
	}
	entitled, known := false, false
	if cluster != "" && nodeID != "" {
		entitled, known = p.reportClusterEntitled(ctx, cluster, tenantID, scope)
		if entitled {
			return nil
		}
	}
	bound, bindErr := p.reportSessionBound(ctx, tenantID, streamName, nodeID, sessionID)
	if bound {
		p.observeReportAttribution(trigger, "session_bound")
		return nil
	}
	if !known || bindErr != nil {
		p.observeReportAttribution(trigger, "deferred")
		p.logger.WithFields(logging.Fields{
			"trigger_type":   trigger.GetTriggerType(),
			"node_id":        nodeID,
			"cluster_id":     cluster,
			"claimed_tenant": tenantID,
			"scope":          string(scope),
			"error":          bindErr,
		}).Warn("Deferring node report: reporting cluster entitlement could not be verified")
		if bindErr != nil {
			return fmt.Errorf("verify reporting node session: %w", bindErr)
		}
		return fmt.Errorf("verify reporting node entitlement: %w", control.ErrTenantEntitlementUnavailable)
	}
	p.observeReportAttribution(trigger, "refused")
	p.logger.WithFields(logging.Fields{
		"trigger_type":   trigger.GetTriggerType(),
		"node_id":        nodeID,
		"cluster_id":     cluster,
		"claimed_tenant": tenantID,
		"internal_name":  streamident.Parse(streamName).Concrete,
		"scope":          string(scope),
	}).Warn("Refusing node report: reporting cluster is not entitled for the stream's tenant and holds no session admitted for it")
	return errReportRefused
}

// reportClusterEntitled evaluates the cluster against the tenant's signed
// authority held by this cell, then against Quartermaster's grants. known is
// false only when neither could be read.
func (p *Processor) reportClusterEntitled(ctx context.Context, cluster, tenantID string, scope reportScope) (entitled, known bool) {
	key := string(scope) + "\x1f" + cluster + "\x1f" + tenantID
	if held, ok := p.reportEntitled.Load(key); ok {
		if until, isTime := held.(time.Time); isTime && time.Now().Before(until) {
			return true, true
		}
		p.reportEntitled.Delete(key)
	}
	entitled, known = p.reportClusterEntitlement(ctx, cluster, tenantID, scope)
	if entitled {
		p.reportEntitled.Store(key, time.Now().Add(reportEntitlementTTL))
	}
	return entitled, known
}

// Periodic client samples arrive once a minute per viewer, so a positive
// decision is held for the TTL Quartermaster's entitlement cache uses:
// revocation reaches reports as soon as it reaches admission. Refusals are
// never held.
const reportEntitlementTTL = 30 * time.Second

func (p *Processor) reportClusterEntitlement(ctx context.Context, cluster, tenantID string, scope reportScope) (entitled, known bool) {
	if p.mediaAuthorityStore != nil {
		if snapshot, err := p.mediaAuthorityStore.Tenant(ctx, tenantID); err == nil && snapshot.Authority != nil {
			known = true
			if p.reportEnvelopeAllows(scope, cluster, tenantID, snapshot.Authority.GetOfficialClusterId(), localClusterPeers(snapshot.Authority)) {
				return true, true
			}
		}
	}
	// The cell's copy can lag a new grant; Quartermaster decides before a refusal.
	official, peers, err := tenantClusterEntitlement(ctx, tenantID)
	if err != nil {
		return false, known
	}
	return p.reportEnvelopeAllows(scope, cluster, tenantID, official, peers), true
}

func (p *Processor) reportEnvelopeAllows(scope reportScope, cluster, tenantID, official string, peers []*clusterpeerpb.TenantClusterPeer) bool {
	if scope == reportRun {
		return control.ClusterRunAccessibleForTenantEnvelope(cluster, tenantID, official, peers)
	}
	return p.viewerClusterAccess != nil && p.viewerClusterAccess(cluster, tenantID, official, peers)
}

// reportSessionBound looks for a session the node was admitted for under the
// tenant's entitlement. Only admission and Foghorn's job and recording
// dispatch write these records; a node's own reports never create one.
func (p *Processor) reportSessionBound(ctx context.Context, tenantID, streamName, nodeID, sessionID string) (bool, error) {
	if nodeID == "" {
		return false, nil
	}
	var firstErr error
	if sessionID = strings.TrimSpace(sessionID); sessionID != "" {
		admitted, err := state.DefaultTenantCapacity().ViewerAdmitted(ctx, tenantID, nodeID, sessionID)
		if admitted {
			return true, nil
		}
		firstErr = err
	}
	parsed := streamident.Parse(streamName)
	if parsed.Concrete != "" && (parsed.IsSource() || parsed.Kind == streamident.KindBare) {
		held, err := ingestSessionHeldOnNode(ctx, tenantID, mist.ExtractInternalName(streamName), nodeID)
		if held {
			return true, nil
		}
		if firstErr == nil {
			firstErr = err
		}
	}
	if parsed.Concrete != "" && (parsed.Kind == streamident.KindArtifactProcessing || parsed.Kind == streamident.KindArtifactDVR) {
		held, err := artifactJobHeldOnNode(ctx, tenantID, streamName, nodeID)
		if held {
			return true, nil
		}
		if firstErr == nil {
			firstErr = err
		}
	}
	return false, firstErr
}

func (p *Processor) observeReportAttribution(trigger *ipcpb.MistTrigger, outcome string) {
	if p != nil && p.metrics != nil && p.metrics.ReportAttribution != nil {
		p.metrics.ReportAttribution.WithLabelValues(control.TriggerTypeLabel(trigger.GetTriggerType()), outcome).Inc()
	}
}
