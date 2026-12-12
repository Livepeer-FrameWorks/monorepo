package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"time"

	"frameworks/cli/internal/controlplane"
	fhclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/foghorn"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	"github.com/spf13/cobra"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type storageAuditOptions struct {
	tenant, cluster, service string
	reclaim                  bool
}

type storageAuditObject struct {
	Service  string     `json:"service"`
	Backend  string     `json:"backend_id"`
	Tenant   string     `json:"tenant_id"`
	Artifact string     `json:"artifact_hash"`
	Key      string     `json:"key"`
	Role     string     `json:"role"`
	Size     int64      `json:"size_bytes"`
	Modified *time.Time `json:"modified_at,omitempty"`
}

type storageAuditReport struct {
	Tenant      string               `json:"tenant_id,omitempty"`
	Scanned     int64                `json:"scanned_objects"`
	OrphanCount int                  `json:"orphan_count"`
	OrphanBytes int64                `json:"orphan_bytes"`
	Enqueued    int                  `json:"enqueued"`
	Objects     []storageAuditObject `json:"objects"`
	objectIndex map[string]int
}

func newStorageCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "storage", Short: "Inspect durable media storage"}
	var opts storageAuditOptions
	audit := &cobra.Command{
		Use:   "audit",
		Short: "Find unreferenced VOD and clip upload attempts",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runStorageAudit(cmd, opts)
		},
	}
	audit.Flags().StringVar(&opts.tenant, "tenant", "", "only scan the tenant UUID or subdomain")
	audit.Flags().StringVar(&opts.cluster, "cluster", "", "only scan storage through this cluster's Foghorn")
	audit.Flags().StringVar(&opts.service, "service", "", "only scan through the named Foghorn service")
	audit.Flags().BoolVar(&opts.reclaim, "reclaim", false, "enqueue verified, unreferenced attempts older than 24 hours")
	cmd.AddCommand(audit)
	return cmd
}

func runStorageAudit(cmd *cobra.Command, opts storageAuditOptions) error {
	ctx := cmd.Context()
	cm, cfg, cleanup, err := commodoreGRPCClientFromContext(ctx)
	if err != nil {
		return err
	}
	defer cleanup()
	defer cm.Close()
	jwt := cfg.Auth.JWT
	if err = requireOperatorSession(jwt); err != nil {
		return err
	}
	report := storageAuditReport{Objects: []storageAuditObject{}, objectIndex: make(map[string]int)}
	if opts.tenant != "" {
		report.Tenant, err = resolveTenantExportID(ctx, opts.tenant)
		if err != nil {
			return err
		}
	}
	target := report.Tenant
	if target == "" {
		target = "all"
	}
	kind := "storage-audit"
	if opts.reclaim {
		kind = "storage-reclaim"
	}
	auditCtx, cancel := adminRPCContext(ctx, jwt)
	err = cm.AdminRecordDiagnosticRead(auditCtx, &commodorepb.AdminRecordDiagnosticReadRequest{Kind: kind, TargetId: target, Service: opts.service})
	cancel()
	if err != nil {
		return diagnosticAccessError(kind, err)
	}
	resolver := controlplane.NewResolver(cfg)
	defer resolver.Close()
	manifest, err := resolver.Manifest(ctx)
	if err != nil {
		return err
	}
	entries, err := tenantExportServices(manifest, opts.service)
	if opts.cluster != "" {
		var entry string
		entry, err = foghornEntryForDVR(manifest, opts.cluster, opts.service)
		entries = []string{entry}
	}
	if err != nil {
		return err
	}
	var backends int
	for _, entry := range entries {
		client, connErr := diagnosticFoghornClient(ctx, resolver, cfg, entry)
		if connErr != nil {
			return connErr
		}
		available, auditErr := collectStorageAudit(ctx, client.AuditStorageAttempts, &report, foghornEntryLabel(entry), jwt, opts.reclaim)
		_ = client.Close()
		if auditErr != nil {
			return fmt.Errorf("audit storage on %s: %w", foghornEntryLabel(entry), auditErr)
		}
		if available {
			backends++
		}
	}
	if backends == 0 {
		return fmt.Errorf("no selected Foghorn cell has durable media storage")
	}
	for _, item := range report.Objects {
		if item.Role == "orphan" || item.Role == "enqueued" {
			report.OrphanCount++
			report.OrphanBytes += item.Size
		}
		if item.Role == "enqueued" {
			report.Enqueued++
		}
	}
	return writeStorageAudit(cmd.OutOrStdout(), report, output == "json")
}

func collectStorageAudit(ctx context.Context, audit func(context.Context, *foghornpb.AuditStorageAttemptsRequest) (*foghornpb.AuditStorageAttemptsResponse, error), report *storageAuditReport, service, jwt string, reclaim bool) (bool, error) {
	var backend string
	for _, namespace := range []string{"vod", "clips"} {
		seen := make(map[string]bool)
		for cursor := ""; ; {
			rpc, cancel := adminRPCContextTimeout(ctx, jwt, dvrDiagnoseRPCTimeout)
			page, err := audit(fhclient.WithOperatorBearer(rpc, jwt), &foghornpb.AuditStorageAttemptsRequest{
				TenantId: report.Tenant, Namespace: namespace, Cursor: cursor, Reclaim: reclaim,
			})
			cancel()
			if backend == "" && status.Code(err) == codes.FailedPrecondition {
				return false, nil
			}
			if err != nil {
				return false, err
			}
			if backend == "" {
				backend = page.GetBackendId()
			}
			if backend == "" || backend != page.GetBackendId() {
				return false, fmt.Errorf("storage backend changed during audit")
			}
			appendStorageAuditPage(report, service, page)
			cursor = page.GetNextCursor()
			if cursor == "" {
				break
			}
			if seen[cursor] {
				return false, fmt.Errorf("storage cursor did not advance")
			}
			seen[cursor] = true
		}
	}
	return true, nil
}

func appendStorageAuditPage(report *storageAuditReport, service string, page *foghornpb.AuditStorageAttemptsResponse) {
	report.Scanned += int64(page.GetScannedObjects())
	for _, attempt := range page.GetAttempts() {
		object := attempt.GetObject()
		item := storageAuditObject{Service: service, Backend: page.GetBackendId(), Tenant: attempt.GetTenantId(), Artifact: attempt.GetArtifactHash(),
			Key: object.GetKey(), Size: object.GetSizeBytes(), Role: object.GetRole()}
		if modified := object.GetModifiedAt(); modified != nil {
			stamp := modified.AsTime().UTC()
			item.Modified = &stamp
		}
		key := item.Backend + "\x00" + item.Key
		if i, ok := report.objectIndex[key]; ok {
			if report.Objects[i].Role == "unattributed" || item.Role == "enqueued" {
				report.Objects[i] = item
			}
			continue
		}
		report.objectIndex[key] = len(report.Objects)
		report.Objects = append(report.Objects, item)
	}
}

func writeStorageAudit(w io.Writer, report storageAuditReport, jsonOutput bool) error {
	if jsonOutput {
		return json.NewEncoder(w).Encode(report)
	}
	for _, object := range report.Objects {
		modified := "-"
		if object.Modified != nil {
			modified = object.Modified.Format(time.RFC3339)
		}
		if _, err := fmt.Fprintf(w, "%-12s %12d bytes  %s  %s  %q\n", object.Role, object.Size, modified, object.Service, object.Key); err != nil {
			return err
		}
	}
	_, err := fmt.Fprintf(w, "Scanned %d objects, found %d unreferenced attempts (%d bytes), enqueued %d\n", report.Scanned, report.OrphanCount, report.OrphanBytes, report.Enqueued)
	return err
}
