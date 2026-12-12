package cmd

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"regexp"
	"sort"
	"strings"
	"time"

	fwcfg "frameworks/cli/internal/config"
	"frameworks/cli/internal/controlplane"
	"frameworks/cli/pkg/inventory"
	"frameworks/cli/pkg/ssh"
	fhclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/foghorn"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"github.com/google/uuid"
	"github.com/spf13/cobra"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

//go:embed tenant_export_receiver.py
var tenantExportReceiver string

var tenantExportSSHHost = regexp.MustCompile(`^([a-zA-Z0-9_][a-zA-Z0-9_.-]*@)?[a-zA-Z0-9_][a-zA-Z0-9_.-]*$`)

type tenantExportManifest struct {
	Version   int                `json:"version"`
	TenantID  string             `json:"tenant_id"`
	StartedAt time.Time          `json:"started_at"`
	Services  []string           `json:"foghorn_services"`
	Objects   []tenantExportFile `json:"objects"`
	Bytes     int64              `json:"bytes"`
}

type tenantExportFile struct {
	Backend    string `json:"backend_id"`
	Key        string `json:"key"`
	Path       string `json:"path"`
	Size       int64  `json:"size_bytes"`
	ETag       string `json:"etag,omitempty"`
	ModifiedAt string `json:"modified_at,omitempty"`
	SHA256     string `json:"sha256"`
	Artifact   string `json:"artifact_hash,omitempty"`
	Type       string `json:"artifact_type,omitempty"`
	PlaybackID string `json:"playback_id,omitempty"`
	DVR        string `json:"dvr_hash,omitempty"`
	Chapter    string `json:"chapter_id,omitempty"`
}

type tenantExportDownload struct {
	Path string `json:"path"`
	Size int64  `json:"size_bytes"`
	ETag string `json:"etag,omitempty"`
	URL  string `json:"download_url"`
}

func newTenantCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "tenant", Short: "Work with tenant media"}
	cmd.AddCommand(newTenantExportCmd())
	return cmd
}

func newTenantExportCmd() *cobra.Command {
	var service, destination string
	cmd := &cobra.Command{
		Use:   "export <tenant>",
		Short: "Back up a tenant's stored media and write a verified manifest",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			host, directory, err := parseTenantExportDestination(destination)
			if err != nil {
				return err
			}
			cm, cfg, cleanup, err := operatorJWTCommodoreClient(ctx)
			if err != nil {
				return err
			}
			defer cleanup()
			defer cm.Close()
			jwt := cfg.Auth.JWT
			tenant, err := resolveTenantExportID(ctx, cfg, args[0])
			if err != nil {
				return err
			}
			auditCtx, cancel := adminRPCContext(ctx, jwt)
			err = cm.AdminRecordDiagnosticRead(auditCtx, &commodorepb.AdminRecordDiagnosticReadRequest{Kind: "tenant-export", TargetId: tenant, Service: service})
			cancel()
			if err != nil {
				return diagnosticAccessError("tenant-export", err)
			}
			resolver := controlplane.NewResolver(cfg)
			defer resolver.Close()
			manifest, err := resolver.Manifest(ctx)
			if err != nil {
				return err
			}
			entries, err := tenantExportServices(manifest, service)
			if err != nil {
				return err
			}
			catalog, err := loadTenantExportCatalog(ctx, cm.AdminListTenantMediaCatalog, jwt, tenant)
			if err != nil {
				return err
			}
			receiver, err := startTenantExportReceiver(ctx, host, directory, tenant)
			if err != nil {
				return err
			}
			defer receiver.Close()
			result := &tenantExportManifest{Version: 1, TenantID: tenant, StartedAt: time.Now().UTC(), Objects: []tenantExportFile{}}
			seen := make(map[string]string)
			for _, entry := range entries {
				fh, err := diagnosticFoghornClient(ctx, resolver, cfg, entry)
				if err != nil {
					return err
				}
				available, err := collectTenantExportCell(ctx, fh.ListTenantMediaExport, receiver, result, seen, catalog, jwt)
				_ = fh.Close()
				if err != nil {
					return fmt.Errorf("export from %s: %w", foghornEntryLabel(entry), err)
				}
				if available {
					result.Services = append(result.Services, foghornEntryLabel(entry))
				}
			}
			if len(result.Services) == 0 {
				return fmt.Errorf("no selected Foghorn cell has durable media storage")
			}
			sort.Slice(result.Objects, func(i, j int) bool {
				a, b := result.Objects[i], result.Objects[j]
				return a.Key < b.Key || a.Key == b.Key && a.Backend < b.Backend
			})
			if _, err := receiver.send(tenantExportReceiverRequest{Manifest: result}); err != nil {
				return err
			}
			if err := receiver.Close(); err != nil {
				return fmt.Errorf("finish export destination: %w", err)
			}
			return writeTenantExportSummary(cmd.OutOrStdout(), result, destination, output == "json")
		},
	}
	cmd.Flags().StringVar(&service, "service", "", "only export from the named Foghorn service")
	cmd.Flags().StringVar(&destination, "dest", "", "local directory or [user@]ssh-host:path")
	return cmd
}

func parseTenantExportDestination(destination string) (string, string, error) {
	if strings.TrimSpace(destination) == "" || strings.ContainsAny(destination, "\x00\r\n") {
		return "", "", fmt.Errorf("export destination is required")
	}
	host, path, remote := strings.Cut(destination, ":")
	if !remote || strings.Contains(host, "/") {
		return "", destination, nil
	}
	if !tenantExportSSHHost.MatchString(host) || path == "" {
		return "", "", fmt.Errorf("expected an export destination of [user@]ssh-host:path")
	}
	return host, path, nil
}

func resolveTenantExportID(ctx context.Context, cfg fwcfg.Context, identifier string) (string, error) {
	identifier = strings.TrimSpace(identifier)
	if identifier == "" {
		return "", fmt.Errorf("tenant identifier is required")
	}
	qm, cleanup, err := quartermasterClientForContext(ctx, cfg)
	if err != nil {
		return "", err
	}
	defer cleanup()
	defer qm.Close()
	ctx, cancel := adminRPCContext(ctx, cfg.Auth.JWT)
	defer cancel()
	if id, parseErr := uuid.Parse(identifier); parseErr == nil {
		info, lookupErr := qm.GetTenant(ctx, id.String())
		if lookupErr != nil {
			return "", fmt.Errorf("read tenant: %w", lookupErr)
		}
		if info.GetTenant() == nil {
			return "", fmt.Errorf("tenant %s was not found", id)
		}
		return id.String(), nil
	}
	match, err := qm.ResolveTenant(ctx, &quartermasterpb.ResolveTenantRequest{Subdomain: strings.ToLower(identifier)})
	if err != nil {
		return "", fmt.Errorf("resolve tenant alias: %w", err)
	}
	id, err := uuid.Parse(match.GetTenantId())
	if err != nil || !match.GetFound() {
		return "", fmt.Errorf("tenant alias %q was not found", identifier)
	}
	return id.String(), nil
}

func tenantExportServices(manifest *inventory.Manifest, service string) ([]string, error) {
	if service != "" || manifest == nil {
		entry, err := foghornEntryForDVR(manifest, "", service)
		return []string{entry}, err
	}
	var entries []string
	for name, svc := range manifest.Services {
		if svc.Enabled && serviceDeployMatches(name, svc, "foghorn") {
			entries = append(entries, name)
		}
	}
	if len(entries) == 0 {
		return nil, fmt.Errorf("manifest has no enabled Foghorn service")
	}
	sort.Strings(entries)
	return entries, nil
}

func loadTenantExportCatalog(ctx context.Context, list func(context.Context, *commodorepb.AdminListTenantMediaCatalogRequest) (*commodorepb.AdminListTenantMediaCatalogResponse, error), jwt, tenant string) (map[string]*commodorepb.TenantMediaCatalogEntry, error) {
	catalog := make(map[string]*commodorepb.TenantMediaCatalogEntry)
	for after := ""; ; {
		rpc, cancel := adminRPCContext(ctx, jwt)
		page, err := list(rpc, &commodorepb.AdminListTenantMediaCatalogRequest{TenantId: tenant, AfterHash: after})
		cancel()
		if err != nil {
			return nil, fmt.Errorf("read tenant media catalog: %w", err)
		}
		for _, entry := range page.GetEntries() {
			catalog[entry.GetArtifactHash()] = entry
		}
		next := page.GetNextHash()
		if next == "" {
			return catalog, nil
		}
		if next <= after {
			return nil, fmt.Errorf("tenant media catalog cursor did not advance")
		}
		after = next
	}
}

func collectTenantExportCell(ctx context.Context, list func(context.Context, *foghornpb.ListTenantMediaExportRequest) (*foghornpb.ListTenantMediaExportResponse, error), receiver *tenantExportProcess, result *tenantExportManifest, seen map[string]string, catalog map[string]*commodorepb.TenantMediaCatalogEntry, jwt string) (bool, error) {
	var backend string
	for _, namespace := range []string{"vod", "clips", "dvr", "thumbnails"} {
		cursors := make(map[string]bool)
		for cursor := ""; ; {
			rpc, cancel := adminRPCContextTimeout(ctx, jwt, dvrDiagnoseRPCTimeout)
			page, err := list(fhclient.WithOperatorBearer(rpc, jwt), &foghornpb.ListTenantMediaExportRequest{TenantId: result.TenantID, Namespace: namespace, Cursor: cursor})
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
				return false, fmt.Errorf("storage backend changed during export")
			}
			if err := copyTenantExportPage(receiver, result, page, seen, catalog); err != nil {
				return false, err
			}
			cursor = page.GetNextCursor()
			if cursor == "" {
				break
			}
			if cursors[cursor] {
				return false, fmt.Errorf("%s storage cursor did not advance", namespace)
			}
			cursors[cursor] = true
		}
	}
	return true, nil
}

func copyTenantExportPage(receiver *tenantExportProcess, result *tenantExportManifest, page *foghornpb.ListTenantMediaExportResponse, seen map[string]string, catalog map[string]*commodorepb.TenantMediaCatalogEntry) error {
	var downloads []tenantExportDownload
	var files []tenantExportFile
	for _, object := range page.GetObjects() {
		file := tenantExportFileFor(page.GetBackendId(), object, catalog)
		identity := file.Backend + "\x00" + file.Key
		if previous, exists := seen[identity]; exists {
			if previous != file.Path {
				return fmt.Errorf("storage object %q changed during export", file.Key)
			}
			continue
		}
		seen[identity] = file.Path
		files = append(files, file)
		downloads = append(downloads, tenantExportDownload{Path: file.Path, Size: file.Size, ETag: file.ETag, URL: object.GetDownloadUrl()})
	}
	if len(downloads) == 0 {
		return nil
	}
	reply, err := receiver.send(tenantExportReceiverRequest{Downloads: downloads})
	if err != nil {
		return err
	}
	for _, file := range files {
		file.SHA256 = reply.Checksums[file.Path]
		if digest, err := hex.DecodeString(file.SHA256); err != nil || len(digest) != sha256.Size {
			return fmt.Errorf("destination did not verify object %q", file.Key)
		}
		result.Objects = append(result.Objects, file)
		result.Bytes += file.Size
	}
	return nil
}

func tenantExportFileFor(backend string, object *foghornpb.TenantMediaExportObject, catalog map[string]*commodorepb.TenantMediaCatalogEntry) tenantExportFile {
	file := tenantExportFile{Backend: backend, Key: object.GetKey(), Size: object.GetSizeBytes(), ETag: object.GetEtag()}
	if modified := object.GetModifiedAt(); modified != nil {
		file.ModifiedAt = modified.AsTime().UTC().Format(time.RFC3339Nano)
	}
	version := sha256.Sum256(fmt.Appendf(nil, "%s\x00%s\x00%s\x00%s\x00%d", backend, file.Key, file.ETag, file.ModifiedAt, file.Size))
	file.Path = "objects/" + hex.EncodeToString(version[:])
	parts := strings.SplitN(file.Key, "/", 5)
	var hash string
	switch {
	case len(parts) >= 3 && parts[0] == "vod":
		hash = parts[2]
	case len(parts) >= 4 && parts[0] == "dvr":
		hash = parts[3]
	case len(parts) >= 4 && parts[0] == "clips":
		hash, _, _ = strings.Cut(parts[3], ".")
	case len(parts) >= 2 && parts[0] == "thumbnails":
		hash = parts[1]
	}
	if asset := catalog[hash]; asset != nil {
		file.Artifact, file.Type, file.PlaybackID = hash, asset.GetArtifactType(), asset.GetPlaybackId()
		file.DVR, file.Chapter = asset.GetDvrHash(), asset.GetChapterId()
	}
	return file
}

func writeTenantExportSummary(w io.Writer, result *tenantExportManifest, destination string, jsonOutput bool) error {
	if jsonOutput {
		return json.NewEncoder(w).Encode(map[string]any{
			"tenant_id": result.TenantID, "destination": destination, "objects": len(result.Objects),
			"bytes": result.Bytes, "manifest": "manifest.json", "checksums": "SHA256SUMS", "foghorn_services": result.Services,
		})
	}
	_, err := fmt.Fprintf(w, "Exported %d objects (%d bytes) for tenant %s to %s\nWrote manifest.json and SHA256SUMS\n", len(result.Objects), result.Bytes, result.TenantID, destination)
	return err
}

type tenantExportProcess struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout io.ReadCloser
	in     *json.Encoder
	out    *json.Decoder
}

type tenantExportReceiverRequest struct {
	Downloads []tenantExportDownload `json:"downloads,omitempty"`
	Manifest  *tenantExportManifest  `json:"manifest,omitempty"`
}

type tenantExportReceiverReply struct {
	Error     string            `json:"error"`
	Checksums map[string]string `json:"checksums"`
}

func startTenantExportReceiver(ctx context.Context, host, directory, tenant string) (*tenantExportProcess, error) {
	cmd := exec.CommandContext(ctx, "python3", "-u", "-c", tenantExportReceiver, directory, tenant)
	if host != "" {
		remote := "python3 -u -c " + ssh.ShellQuote(tenantExportReceiver) + " " + ssh.ShellQuote(directory) + " " + ssh.ShellQuote(tenant)
		cmd = exec.CommandContext(ctx, "ssh", "-T", "-o", "BatchMode=yes", "--", host, remote)
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, err
	}
	if err = cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, fmt.Errorf("start export destination (requires Python 3): %w", err)
	}
	worker := &tenantExportProcess{cmd: cmd, stdin: stdin, stdout: stdout, in: json.NewEncoder(stdin), out: json.NewDecoder(stdout)}
	if _, err = worker.read(); err != nil {
		_ = worker.Close()
		return nil, fmt.Errorf("connect to export destination (requires Python 3 and SSH access for remote destinations): %w", err)
	}
	return worker, nil
}

func (p *tenantExportProcess) read() (tenantExportReceiverReply, error) {
	var reply tenantExportReceiverReply
	if err := p.out.Decode(&reply); err != nil {
		return reply, fmt.Errorf("export destination stopped responding: %w", err)
	}
	if reply.Error != "" {
		return reply, errors.New(reply.Error)
	}
	return reply, nil
}

func (p *tenantExportProcess) send(request tenantExportReceiverRequest) (tenantExportReceiverReply, error) {
	if err := p.in.Encode(request); err != nil {
		return tenantExportReceiverReply{}, fmt.Errorf("send request to export destination: %w", err)
	}
	return p.read()
}

func (p *tenantExportProcess) Close() error {
	if p.cmd == nil {
		return nil
	}
	cmd := p.cmd
	p.cmd = nil
	_ = p.stdin.Close()
	_ = p.stdout.Close()
	return cmd.Wait()
}
