package worker

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"frameworks/api_dns/internal/logic"
	commonpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/common"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
)

// tlsScopeClient reads from Quartermaster which platform TLS bundles are
// still declared.
type tlsScopeClient interface {
	ListClusters(ctx context.Context, pagination *commonpb.CursorPaginationRequest) (*quartermasterpb.ListClustersResponse, error)
	ListTLSBundles(ctx context.Context, clusterID string, pagination *commonpb.CursorPaginationRequest) (*quartermasterpb.ListTLSBundlesResponse, error)
}

const tlsScopePageSize = 500

// declaredTLSBundles holds the IDs of the platform TLS bundles that something
// still consumes:
//
//   - every bundle Quartermaster lists. Its tls_bundles rows reference their
//     cluster ON DELETE CASCADE, so removing a cluster removes its bundles;
//   - the cluster wildcard bundle of every active cluster, which Foghorn hands
//     to that cluster's edges;
//   - the code-owned platform multi-SAN bundles.
//
// Navigator keeps its own copy of every bundle it issued, and that copy
// outlives the declaration. Tenant bundles are governed by tenant alias
// authority and are not part of this set.
type declaredTLSBundles map[string]struct{}

func (d declaredTLSBundles) declares(bundleID string) bool {
	_, ok := d[strings.TrimSpace(bundleID)]
	return ok
}

// readDeclaredTLSBundles reads the declared set from every page of
// Quartermaster's cluster and TLS bundle lists. A partial read is an error:
// a missing page would make a declared bundle look undeclared.
func readDeclaredTLSBundles(ctx context.Context, qm tlsScopeClient) (declaredTLSBundles, error) {
	if qm == nil {
		return nil, errors.New("no Quartermaster client")
	}
	declared := declaredTLSBundles{
		logic.BundleIDPoolAssignedGlobal: {},
		logic.BundleIDPlatformEdgeGlobal: {},
	}
	err := forEachScopePage(func(page *commonpb.CursorPaginationRequest) (*commonpb.CursorPaginationResponse, error) {
		resp, listErr := qm.ListClusters(ctx, page)
		if listErr != nil {
			return nil, listErr
		}
		for _, cluster := range resp.GetClusters() {
			if !cluster.GetIsActive() {
				continue
			}
			if slug := logic.ClusterSlug(cluster); slug != "" && slug != "default" {
				declared[logic.ClusterBundleID(slug)] = struct{}{}
			}
		}
		return resp.GetPagination(), nil
	})
	if err != nil {
		return nil, fmt.Errorf("list clusters: %w", err)
	}
	err = forEachScopePage(func(page *commonpb.CursorPaginationRequest) (*commonpb.CursorPaginationResponse, error) {
		resp, listErr := qm.ListTLSBundles(ctx, "", page)
		if listErr != nil {
			return nil, listErr
		}
		for _, bundle := range resp.GetBundles() {
			if id := strings.TrimSpace(bundle.GetBundleId()); id != "" {
				declared[id] = struct{}{}
			}
		}
		return resp.GetPagination(), nil
	})
	if err != nil {
		return nil, fmt.Errorf("list tls bundles: %w", err)
	}
	return declared, nil
}

func forEachScopePage(fetch func(*commonpb.CursorPaginationRequest) (*commonpb.CursorPaginationResponse, error)) error {
	after := ""
	for {
		req := &commonpb.CursorPaginationRequest{First: tlsScopePageSize}
		if after != "" {
			cursor := after
			req.After = &cursor
		}
		page, err := fetch(req)
		if err != nil {
			return err
		}
		if page == nil || !page.GetHasNextPage() {
			return nil
		}
		end := page.GetEndCursor()
		if end == "" || end == after {
			return fmt.Errorf("inconsistent pagination: has_next_page but cursor %q did not advance", end)
		}
		after = end
	}
}
