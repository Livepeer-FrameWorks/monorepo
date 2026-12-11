package handlers

import (
	"context"
	"net/url"
	"testing"
	"time"

	"frameworks/api_balancing/internal/appconfig"
	"frameworks/api_balancing/internal/control"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
)

// A same-cell /source answer is a pull from the origin node to the node that
// asked. A node that authenticated its lookup gets the source credential of
// that pull, so the origin admits the connection as this pull and not as a
// viewer of the stream.
func TestSameCellSourceCarriesTheCallersPullCredential(t *testing.T) {
	useFoghornConfig(t, &appconfig.Foghorn{BalancerCapabilitySecret: "source-pull-handler-secret"})
	sm := withSeededBalancer(t)
	withLoggerGetSource(t)
	withSourceAuthorizationGetSource(t, "tenant-a", true)
	lb.SetClusterServeAuthorizer(control.ClusterServeAccessibleForScope)
	seedNodeWithStream(t, sm, seedNode{
		nodeID: "origin-a", host: "9.9.9.9", active: true,
		tags: []string{"edge"}, ramMax: 100, ramCur: 10, cpu: 50,
	}, "live+tenanta", 0, 0, 0)
	sm.SetNodeConnectionInfo(context.Background(), "viewer-edge", "", "", "cluster-edge-a", nil)

	registry := control.NewStreamRegistry(nil, "cell", time.Minute)
	registry.UpsertLocalSource(control.StreamEntry{InternalName: "tenanta", TenantID: "tenant-a", IngestMode: control.IngestPush})
	if _, applied, err := registry.ProjectSource("tenanta", "origin-a", 100, "trigger-1", "gen-1", 1); err != nil || !applied {
		t.Fatalf("project source: applied=%v err=%v", applied, err)
	}
	previous := control.StreamRegistryInstance
	control.SetStreamRegistry(registry)
	t.Cleanup(func() { control.SetStreamRegistry(previous) })

	lookup := func(authenticated bool) string {
		q := url.Values{}
		c, w := newSourceRequestGetSource("/source/by-node/viewer-edge", q)
		c.Request = c.Request.WithContext(context.WithValue(c.Request.Context(), ctxkeys.KeyAuthenticatedNodeCluster, "cluster-edge-a"))
		if authenticated {
			c.Set("foghorn_authenticated_node_id", "viewer-edge")
		}
		handleGetSource(c, "live+tenanta", q)
		return w.Body.String()
	}

	body := lookup(true)
	if control.SourcePullBaseURL(body) != "dtsc://9.9.9.9:4200/live+tenanta" {
		t.Fatalf("authenticated source = %q, want the origin's address and stream", body)
	}
	credential := control.SourcePullCredential(body)
	if credential == "" {
		t.Fatalf("authenticated source %q carries no source credential", body)
	}
	pull, ok := registry.AcceptedOutboundPull(context.Background(), "live+tenanta", "origin-a", credential, time.Now().Add(time.Millisecond))
	if !ok || pull.DestNodeID != "viewer-edge" || pull.DestClusterID != "cluster-edge-a" {
		t.Fatalf("origin admitted %+v ok=%v, want the caller's pull", pull, ok)
	}

	// A lookup that no capability authenticated names no destination, so it
	// gets the address alone, as before.
	if body := lookup(false); body != "dtsc://9.9.9.9:4200" {
		t.Fatalf("unauthenticated source = %q, want the bare origin address", body)
	}
}
