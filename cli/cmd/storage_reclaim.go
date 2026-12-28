package cmd

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	fwcfg "frameworks/cli/internal/config"
	"frameworks/cli/internal/controlplane"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
)

// storageRecordReclaimBatch is the most keys one records reclaim request names; Foghorn refuses more.
const storageRecordReclaimBatch = 1000

// storageReclaimAssetID names an asset on a backend; a reclaim removes all of an asset's objects or none.
func storageReclaimAssetID(o storageAuditObject) string {
	return strings.Join([]string{o.Backend, o.Namespace, o.Tenant, o.Artifact}, "\x00")
}

// appendStorageReclaimObjects adds the objects a page lists for a records reclaim. An asset that any page keeps is
// kept: its objects leave the list.
func appendStorageReclaimObjects(report *storageAuditReport, service, backend string, asset *foghornpb.AuditedStorageAsset) {
	if asset.GetRecord() != "no_record" || (asset.GetKeepReason() == "" && len(asset.GetReclaimObjects()) == 0) {
		return
	}
	if report.reclaimIndex == nil {
		report.reclaimIndex = make(map[string]int)
		report.reclaimKept = make(map[string]bool)
	}
	id := strings.Join([]string{backend, asset.GetNamespace(), asset.GetTenantId(), asset.GetAssetKey()}, "\x00")
	if report.reclaimKept[id] {
		return
	}
	if asset.GetKeepReason() != "" {
		report.reclaimKept[id] = true
		kept := report.Reclaim[:0]
		for _, object := range report.Reclaim {
			if storageReclaimAssetID(object) != id {
				kept = append(kept, object)
			}
		}
		report.Reclaim = kept
		clear(report.reclaimIndex)
		for i, object := range report.Reclaim {
			report.reclaimIndex[object.Backend+"\x00"+object.Key] = i
		}
		return
	}
	for _, object := range asset.GetReclaimObjects() {
		item := storageAuditObject{Service: service, Backend: backend, Namespace: asset.GetNamespace(), Tenant: asset.GetTenantId(),
			Artifact: asset.GetAssetKey(), Key: object.GetKey(), Role: object.GetRole(), Size: object.GetSizeBytes()}
		if modified := object.GetModifiedAt(); modified != nil {
			stamp := modified.AsTime().UTC()
			item.Modified = &stamp
		}
		key := backend + "\x00" + item.Key
		if i, ok := report.reclaimIndex[key]; ok {
			report.Reclaim[i] = item
			continue
		}
		report.reclaimIndex[key] = len(report.Reclaim)
		report.Reclaim = append(report.Reclaim, item)
	}
}

// storageReclaimDigest names a reclaim list by every listed object's backend, key, size and modification time, so a
// confirmation matches only the list the operator saw. Empty for an empty list.
func storageReclaimDigest(objects []storageAuditObject) string {
	if len(objects) == 0 {
		return ""
	}
	lines := make([]string, 0, len(objects))
	for _, object := range objects {
		modified := int64(0)
		if object.Modified != nil {
			modified = object.Modified.Unix()
		}
		lines = append(lines, fmt.Sprintf("%s\t%s\t%d\t%d", object.Backend, object.Key, object.Size, modified))
	}
	sort.Strings(lines)
	sum := sha256.Sum256([]byte(strings.Join(lines, "\n")))
	return hex.EncodeToString(sum[:8])
}

// confirmStorageRecordReclaim runs the records dry run on every selected entry again, before anything changes, and
// returns each entry's list when its digest is the confirmed one.
func confirmStorageRecordReclaim(ctx context.Context, resolver *controlplane.Resolver, cfg fwcfg.Context, entries []string, tenant, jwt, confirm string) (map[string][]storageAuditObject, error) {
	dry := storageAuditReport{Tenant: tenant, objectIndex: make(map[string]int)}
	byEntry := make(map[string][]storageAuditObject)
	for _, entry := range entries {
		client, err := diagnosticFoghornClient(ctx, resolver, cfg, entry)
		if err != nil {
			return nil, err
		}
		before := len(dry.Reclaim)
		err = collectStorageRecords(ctx, client.AuditStorageAttempts, &dry, foghornEntryLabel(entry), jwt)
		_ = client.Close()
		if err != nil {
			return nil, fmt.Errorf("records dry run on %s: %w", foghornEntryLabel(entry), err)
		}
		if len(dry.Reclaim) < before {
			return nil, fmt.Errorf("records dry run on %s changed the list of an earlier service", foghornEntryLabel(entry))
		}
		byEntry[entry] = append([]storageAuditObject(nil), dry.Reclaim[before:]...)
	}
	if digest := storageReclaimDigest(dry.Reclaim); digest != confirm {
		if digest == "" {
			return nil, fmt.Errorf("nothing qualifies for a records reclaim now; nothing was changed")
		}
		return nil, fmt.Errorf("the reclaimable list changed since the dry run (reclaim digest now %s); review it with storage audit --records and confirm again; nothing was changed", digest)
	}
	return byEntry, nil
}

// applyStorageRecordReclaim asks one entry to enqueue its confirmed list, namespace by namespace, keeping each
// asset's objects in one request.
func applyStorageRecordReclaim(ctx context.Context, audit func(context.Context, *foghornpb.AuditStorageAttemptsRequest) (*foghornpb.AuditStorageAttemptsResponse, error), report *storageAuditReport, service, jwt string, confirmed []storageAuditObject) error {
	byNamespace := make(map[string][]storageAuditObject)
	var namespaces []string
	for _, object := range confirmed {
		if _, ok := byNamespace[object.Namespace]; !ok {
			namespaces = append(namespaces, object.Namespace)
		}
		byNamespace[object.Namespace] = append(byNamespace[object.Namespace], object)
	}
	var backend string
	send := func(namespace string, batch []storageAuditObject) error {
		keys := make([]string, 0, len(batch))
		for _, object := range batch {
			keys = append(keys, object.Key)
		}
		rpc, cancel := adminRPCContextTimeout(ctx, jwt, dvrDiagnoseRPCTimeout)
		page, err := audit(withOperatorBearer(rpc, jwt), &foghornpb.AuditStorageAttemptsRequest{
			TenantId: report.Tenant, Namespace: namespace, Records: true, Reclaim: true, ReclaimKeys: keys,
		})
		cancel()
		if err != nil {
			return fmt.Errorf("records reclaim of %s/: %w", namespace, err)
		}
		if backend == "" {
			backend = page.GetBackendId()
		}
		if backend == "" || backend != page.GetBackendId() || backend != batch[0].Backend {
			return fmt.Errorf("storage backend changed since the dry run")
		}
		appendStorageAuditPage(report, service, page)
		for _, asset := range page.GetAssets() {
			for _, object := range asset.GetReclaimObjects() {
				if object.GetRole() == "enqueued" {
					report.RecordsEnqueued++
				}
			}
		}
		return nil
	}
	for _, namespace := range namespaces {
		objects := byNamespace[namespace]
		sort.SliceStable(objects, func(i, j int) bool { return storageReclaimAssetID(objects[i]) < storageReclaimAssetID(objects[j]) })
		var batch []storageAuditObject
		for start := 0; start < len(objects); {
			end := start
			for end < len(objects) && storageReclaimAssetID(objects[end]) == storageReclaimAssetID(objects[start]) {
				end++
			}
			if len(batch) > 0 && len(batch)+end-start > storageRecordReclaimBatch {
				if err := send(namespace, batch); err != nil {
					return err
				}
				batch = nil
			}
			batch = append(batch, objects[start:end]...)
			start = end
		}
		if len(batch) > 0 {
			if err := send(namespace, batch); err != nil {
				return err
			}
		}
	}
	return nil
}

// writeStorageReclaim lists the records reclaim's objects and how to confirm them.
func writeStorageReclaim(w io.Writer, report storageAuditReport) error {
	var bytes int64
	assets := make(map[string]bool)
	for _, object := range report.Reclaim {
		modified := "-"
		if object.Modified != nil {
			modified = object.Modified.Format(time.RFC3339)
		}
		if _, err := fmt.Fprintf(w, "%-12s %12d bytes  %s  %s  %q\n", object.Role, object.Size, modified, object.Service, object.Key); err != nil {
			return err
		}
		bytes += object.Size
		assets[storageReclaimAssetID(object)] = true
	}
	if report.ReclaimDigest != "" {
		_, err := fmt.Fprintf(w, "Reclaimable without any record: %d assets, %d objects, %d bytes; remove them with --reclaim --confirm %s\n",
			len(assets), len(report.Reclaim), bytes, report.ReclaimDigest)
		return err
	}
	if report.RecordsEnqueued > 0 {
		_, err := fmt.Fprintf(w, "Enqueued for deletion without any record: %d assets, %d objects, %d bytes\n", len(assets), report.RecordsEnqueued, bytes)
		return err
	}
	return nil
}
