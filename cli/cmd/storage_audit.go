package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"frameworks/cli/internal/controlplane"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	"github.com/spf13/cobra"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type storageAuditOptions struct {
	tenant, cluster, service, confirm string
	reclaim, records                  bool
}

// storageAuditAsset is one asset's objects in one namespace on one backend, with the Foghorn record of the asset.
type storageAuditAsset struct {
	Service        string     `json:"service"`
	Backend        string     `json:"backend_id"`
	Namespace      string     `json:"namespace"`
	Tenant         string     `json:"tenant_id,omitempty"`
	Asset          string     `json:"asset_key"`
	Record         string     `json:"record"`
	Status         string     `json:"status,omitempty"`
	Objects        int64      `json:"object_count"`
	Size           int64      `json:"size_bytes"`
	StagingObjects int64      `json:"staging_object_count,omitempty"`
	StagingSize    int64      `json:"staging_size_bytes,omitempty"`
	PurgeEligible  *time.Time `json:"purge_eligible_at,omitempty"`
	RetainUntil    *time.Time `json:"retain_until,omitempty"`
	NewestModified *time.Time `json:"newest_modified_at,omitempty"`
	// KeepReason is why a vod or thumbnails asset without a record keeps its objects.
	KeepReason string `json:"keep_reason,omitempty"`
}

// storageAuditIndexProblem is a stored media index that does not describe its asset's current media.
type storageAuditIndexProblem struct {
	Service        string     `json:"service"`
	Tenant         string     `json:"tenant_id"`
	Artifact       string     `json:"artifact_hash"`
	ArtifactType   string     `json:"artifact_type"`
	Kind           string     `json:"kind"`
	Problem        string     `json:"problem"`
	IndexKey       string     `json:"index_key,omitempty"`
	IndexMediaKey  string     `json:"index_media_key,omitempty"`
	MediaKey       string     `json:"media_key,omitempty"`
	Served         bool       `json:"index_served"`
	RepairAttempts int32      `json:"repair_attempts"`
	RepairState    string     `json:"repair_state"`
	NextRepairAt   *time.Time `json:"next_repair_at,omitempty"`
}

type storageRecordTotal struct {
	Assets  int   `json:"assets"`
	Objects int64 `json:"objects"`
	Bytes   int64 `json:"bytes"`
}

// storageRecordNamespaces are the namespaces --records classifies; vod covers every object but .att- attempts.
var storageRecordNamespaces = []string{"dvr", "thumbnails", "vod"}

type storageAuditObject struct {
	Service   string     `json:"service"`
	Backend   string     `json:"backend_id"`
	Namespace string     `json:"namespace,omitempty"`
	Tenant    string     `json:"tenant_id"`
	Artifact  string     `json:"artifact_hash"`
	Key       string     `json:"key"`
	Role      string     `json:"role"`
	Size      int64      `json:"size_bytes"`
	Modified  *time.Time `json:"modified_at,omitempty"`
}

type storageAuditReport struct {
	Tenant      string               `json:"tenant_id,omitempty"`
	Scanned     int64                `json:"scanned_objects"`
	OrphanCount int                  `json:"orphan_count"`
	OrphanBytes int64                `json:"orphan_bytes"`
	Enqueued    int                  `json:"enqueued"`
	Objects     []storageAuditObject `json:"objects"`
	// Assets, RecordTotals and the index findings are filled by --records.
	Assets            []storageAuditAsset           `json:"assets,omitempty"`
	RecordTotals      map[string]storageRecordTotal `json:"record_totals,omitempty"`
	IndexProblems     []storageAuditIndexProblem    `json:"index_problems,omitempty"`
	UnverifiedIndexes int64                         `json:"unverified_indexes,omitempty"`
	UnboundIndexes    int64                         `json:"unbound_indexes,omitempty"`
	// Reclaim lists the objects without any record that a records reclaim removes (role "reclaimable") or enqueued
	// (role "enqueued"); ReclaimDigest names the reclaimable list for --confirm.
	Reclaim         []storageAuditObject `json:"reclaim,omitempty"`
	ReclaimDigest   string               `json:"reclaim_digest,omitempty"`
	RecordsEnqueued int                  `json:"records_enqueued,omitempty"`
	objectIndex     map[string]int
	assetIndex      map[string]int
	reclaimIndex    map[string]int
	reclaimKept     map[string]bool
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
	audit.Flags().BoolVar(&opts.records, "records", false, "also report dvr/, thumbnails/ and non-attempt vod/ objects by the Foghorn record of their asset, stored indexes that do not describe their media, and the objects without any record a reclaim would remove")
	audit.Flags().StringVar(&opts.confirm, "confirm", "", "with --records --reclaim: the reclaim digest of the dry run whose list is removed")
	cmd.AddCommand(audit)
	return cmd
}

func runStorageAudit(cmd *cobra.Command, opts storageAuditOptions) error {
	ctx := cmd.Context()
	recordsReclaim := opts.records && opts.reclaim
	if recordsReclaim != (opts.confirm != "") {
		return fmt.Errorf("--records --reclaim removes only the list a dry run showed: run storage audit --records with the same filters, then add --reclaim --confirm <reclaim digest>")
	}
	cm, cfg, cleanup, err := operatorJWTCommodoreClient(ctx)
	if err != nil {
		return err
	}
	defer cleanup()
	defer cm.Close()
	jwt := cfg.Auth.JWT
	report := storageAuditReport{Objects: []storageAuditObject{}, objectIndex: make(map[string]int)}
	if opts.tenant != "" {
		report.Tenant, err = resolveTenantExportID(ctx, cfg, opts.tenant)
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
	var confirmed map[string][]storageAuditObject
	if recordsReclaim {
		if confirmed, err = confirmStorageRecordReclaim(ctx, resolver, cfg, entries, report.Tenant, jwt, opts.confirm); err != nil {
			return err
		}
	}
	var backends int
	for _, entry := range entries {
		client, connErr := diagnosticFoghornClient(ctx, resolver, cfg, entry)
		if connErr != nil {
			return connErr
		}
		available, auditErr := collectStorageAudit(ctx, client.AuditStorageAttempts, &report, foghornEntryLabel(entry), jwt, opts.reclaim)
		switch {
		case auditErr != nil || !available || !opts.records:
		case recordsReclaim:
			auditErr = applyStorageRecordReclaim(ctx, client.AuditStorageAttempts, &report, foghornEntryLabel(entry), jwt, confirmed[entry])
		default:
			auditErr = collectStorageRecords(ctx, client.AuditStorageAttempts, &report, foghornEntryLabel(entry), jwt)
		}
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
	if opts.records && !opts.reclaim {
		report.ReclaimDigest = storageReclaimDigest(report.Reclaim)
	}
	return writeStorageAudit(cmd.OutOrStdout(), report, output == "json")
}

func collectStorageAudit(ctx context.Context, audit func(context.Context, *foghornpb.AuditStorageAttemptsRequest) (*foghornpb.AuditStorageAttemptsResponse, error), report *storageAuditReport, service, jwt string, reclaim bool) (bool, error) {
	var backend string
	for _, namespace := range []string{"vod", "clips"} {
		seen := make(map[string]bool)
		for cursor := ""; ; {
			rpc, cancel := adminRPCContextTimeout(ctx, jwt, dvrDiagnoseRPCTimeout)
			page, err := audit(withOperatorBearer(rpc, jwt), &foghornpb.AuditStorageAttemptsRequest{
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

// collectStorageRecords pages through the record namespaces of one Foghorn entry as a dry run: it never asks for
// reclaim.
func collectStorageRecords(ctx context.Context, audit func(context.Context, *foghornpb.AuditStorageAttemptsRequest) (*foghornpb.AuditStorageAttemptsResponse, error), report *storageAuditReport, service, jwt string) error {
	var backend string
	for _, namespace := range storageRecordNamespaces {
		seen := make(map[string]bool)
		for cursor := ""; ; {
			rpc, cancel := adminRPCContextTimeout(ctx, jwt, dvrDiagnoseRPCTimeout)
			page, err := audit(withOperatorBearer(rpc, jwt), &foghornpb.AuditStorageAttemptsRequest{
				TenantId: report.Tenant, Namespace: namespace, Cursor: cursor, Records: true,
			})
			cancel()
			if backend == "" && status.Code(err) == codes.FailedPrecondition {
				return nil
			}
			if err != nil {
				return fmt.Errorf("records audit of %s/: %w", namespace, err)
			}
			if backend == "" {
				backend = page.GetBackendId()
			}
			if backend == "" || backend != page.GetBackendId() {
				return fmt.Errorf("storage backend changed during audit")
			}
			appendStorageAuditPage(report, service, page)
			cursor = page.GetNextCursor()
			if cursor == "" {
				break
			}
			if seen[cursor] {
				return fmt.Errorf("storage cursor did not advance")
			}
			seen[cursor] = true
		}
	}
	return nil
}

func appendStorageAuditPage(report *storageAuditReport, service string, page *foghornpb.AuditStorageAttemptsResponse) {
	report.Scanned += int64(page.GetScannedObjects())
	appendStorageAuditAssets(report, service, page)
	appendStorageAuditIndexes(report, service, page)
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

// appendStorageAuditAssets adds a page's assets to the report: an asset listed across pages is one entry whose counts
// add up, with the record of its latest page.
func appendStorageAuditAssets(report *storageAuditReport, service string, page *foghornpb.AuditStorageAttemptsResponse) {
	if len(page.GetAssets()) == 0 {
		return
	}
	if report.assetIndex == nil {
		report.assetIndex = make(map[string]int)
	}
	stamp := func(ts interface{ AsTime() time.Time }, valid bool) *time.Time {
		if !valid {
			return nil
		}
		t := ts.AsTime().UTC()
		return &t
	}
	for _, a := range page.GetAssets() {
		item := storageAuditAsset{Service: service, Backend: page.GetBackendId(), Namespace: a.GetNamespace(), Tenant: a.GetTenantId(),
			Asset: a.GetAssetKey(), Record: a.GetRecord(), Status: a.GetStatus(), Objects: int64(a.GetObjectCount()), Size: a.GetSizeBytes(),
			StagingObjects: int64(a.GetStagingObjectCount()), StagingSize: a.GetStagingSizeBytes(),
			PurgeEligible: stamp(a.GetPurgeEligibleAt(), a.GetPurgeEligibleAt() != nil), RetainUntil: stamp(a.GetRetainUntil(), a.GetRetainUntil() != nil),
			NewestModified: stamp(a.GetNewestModifiedAt(), a.GetNewestModifiedAt() != nil), KeepReason: a.GetKeepReason()}
		appendStorageReclaimObjects(report, service, page.GetBackendId(), a)
		key := strings.Join([]string{item.Backend, item.Namespace, item.Tenant, item.Asset}, "\x00")
		i, ok := report.assetIndex[key]
		if !ok {
			report.assetIndex[key] = len(report.Assets)
			report.Assets = append(report.Assets, item)
			continue
		}
		prev := report.Assets[i]
		item.Objects += prev.Objects
		item.Size += prev.Size
		if item.KeepReason == "" {
			item.KeepReason = prev.KeepReason
		}
		item.StagingObjects += prev.StagingObjects
		item.StagingSize += prev.StagingSize
		if prev.NewestModified != nil && (item.NewestModified == nil || prev.NewestModified.After(*item.NewestModified)) {
			item.NewestModified = prev.NewestModified
		}
		report.Assets[i] = item
	}
	report.RecordTotals = make(map[string]storageRecordTotal)
	for _, a := range report.Assets {
		total := report.RecordTotals[a.Record]
		total.Assets++
		total.Objects += a.Objects
		total.Bytes += a.Size
		report.RecordTotals[a.Record] = total
	}
}

// appendStorageAuditIndexes adds a page's stored index findings and counts to the report.
func appendStorageAuditIndexes(report *storageAuditReport, service string, page *foghornpb.AuditStorageAttemptsResponse) {
	report.UnverifiedIndexes += page.GetUnverifiedIndexes()
	report.UnboundIndexes += page.GetUnboundIndexes()
	for _, p := range page.GetIndexProblems() {
		item := storageAuditIndexProblem{Service: service, Tenant: p.GetTenantId(), Artifact: p.GetArtifactHash(), ArtifactType: p.GetArtifactType(),
			Kind: p.GetKind(), Problem: p.GetProblem(), IndexKey: p.GetIndexKey(), IndexMediaKey: p.GetIndexMediaKey(), MediaKey: p.GetMediaKey(),
			Served: p.GetIndexServed(), RepairAttempts: p.GetRepairAttempts(), RepairState: p.GetRepairState()}
		if next := p.GetNextRepairAt(); next != nil {
			stamp := next.AsTime().UTC()
			item.NextRepairAt = &stamp
		}
		report.IndexProblems = append(report.IndexProblems, item)
	}
}

func writeStorageAudit(w io.Writer, report storageAuditReport, jsonOutput bool) error {
	if jsonOutput {
		return json.NewEncoder(w).Encode(report)
	}
	if err := writeStorageAuditAssets(w, report); err != nil {
		return err
	}
	if err := writeStorageAuditIndexes(w, report); err != nil {
		return err
	}
	if err := writeStorageReclaim(w, report); err != nil {
		return err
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

// writeStorageAuditIndexes lists the stored indexes that do not describe their media, then how many served
// indexes are not verified yet or name no media they were built from.
func writeStorageAuditIndexes(w io.Writer, report storageAuditReport) error {
	for _, p := range report.IndexProblems {
		served := "served"
		if !p.Served {
			served = "retired"
		}
		detail := ""
		if p.NextRepairAt != nil {
			detail = "  next rebuild " + p.NextRepairAt.Format(time.RFC3339)
		}
		if _, err := fmt.Fprintf(w, "index %-10s %-12s %s  %s/%s  tenant=%s  %s, %d rebuilds%s: %s\n",
			p.Kind, p.RepairState, p.Service, p.ArtifactType, p.Artifact, p.Tenant, served, p.RepairAttempts, detail, p.Problem); err != nil {
			return err
		}
	}
	if len(report.IndexProblems) == 0 && report.UnverifiedIndexes == 0 && report.UnboundIndexes == 0 {
		return nil
	}
	_, err := fmt.Fprintf(w, "Stored indexes: %d do not describe their media, %d not verified yet, %d stored without a media identity\n",
		len(report.IndexProblems), report.UnverifiedIndexes, report.UnboundIndexes)
	return err
}

// writeStorageAuditAssets lists the --records assets, then the totals per record class.
func writeStorageAuditAssets(w io.Writer, report storageAuditReport) error {
	if len(report.Assets) == 0 {
		return nil
	}
	for _, a := range report.Assets {
		detail := ""
		if a.PurgeEligible != nil {
			detail += "  purge-eligible " + a.PurgeEligible.Format(time.RFC3339)
		}
		if a.RetainUntil != nil {
			detail += "  retained until " + a.RetainUntil.Format(time.RFC3339)
		}
		if a.StagingObjects > 0 {
			detail += fmt.Sprintf("  %d staged objects (%d bytes)", a.StagingObjects, a.StagingSize)
		}
		if a.KeepReason != "" {
			detail += "  kept: " + a.KeepReason
		}
		tenant := a.Tenant
		if tenant == "" {
			tenant = "-"
		}
		if _, err := fmt.Fprintf(w, "%-22s %8d objects %14d bytes  %s  %s/%s  tenant=%s%s\n",
			a.Record, a.Objects, a.Size, a.Service, a.Namespace, a.Asset, tenant, detail); err != nil {
			return err
		}
	}
	records := make([]string, 0, len(report.RecordTotals))
	for record := range report.RecordTotals {
		records = append(records, record)
	}
	sort.Strings(records)
	for _, record := range records {
		total := report.RecordTotals[record]
		if _, err := fmt.Fprintf(w, "%s: %d assets, %d objects, %d bytes\n", record, total.Assets, total.Objects, total.Bytes); err != nil {
			return err
		}
	}
	return nil
}
