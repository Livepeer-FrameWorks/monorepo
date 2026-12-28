package cmd

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	fwcfg "frameworks/cli/internal/config"
	"frameworks/cli/internal/controlplane"
	fwcredentials "frameworks/cli/internal/credentials"
	"frameworks/cli/internal/platformauth"
	"frameworks/cli/internal/ux"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients"
	commodore "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/commodore"
	fhclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/foghorn"
	foghornfed "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/foghorn/federation"
	purserclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/purser"
	qmclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/quartermaster"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	commonpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/common"
	foghornfederationpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_federation"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"github.com/google/uuid"
	"github.com/spf13/cobra"
	"golang.org/x/term"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	// Client timeouts are transport ceilings. Individual admin commands apply
	// the narrower operation deadline through adminRPCContextTimeout.
	adminQuartermasterClientTimeout = 30 * time.Second
	adminPurserClientTimeout        = 90 * time.Second
	adminFoghornClientTimeout       = 60 * time.Second
	enableSelfHostingRPCTimeout     = 30 * time.Second
	artifactMigrationRPCTimeout     = 60 * time.Second
)

// uuidRegex validates UUID format (with or without hyphens)
var uuidRegex = regexp.MustCompile(`^[0-9a-fA-F]{8}-?[0-9a-fA-F]{4}-?[0-9a-fA-F]{4}-?[0-9a-fA-F]{4}-?[0-9a-fA-F]{12}$`)

// validateUUID checks if a string is a valid UUID
func validateUUID(id string) error {
	if !uuidRegex.MatchString(id) {
		return fmt.Errorf("invalid UUID format: %q", id)
	}
	return nil
}

// validateIP checks if a string is a valid IPv4 or IPv6 address
func validateIP(ip string) error {
	if net.ParseIP(ip) == nil {
		return fmt.Errorf("invalid IP address: %q", ip)
	}
	return nil
}

// validateTokenName ensures token name is not empty and reasonable length
func validateTokenName(name string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return fmt.Errorf("token name cannot be empty")
	}
	if len(name) > 256 {
		return fmt.Errorf("token name too long (max 256 characters)")
	}
	return nil
}

// validateBootstrapTokenKind ensures kind is valid
func validateBootstrapTokenKind(kind string) error {
	validKinds := map[string]bool{"edge_node": true, "service": true, "infrastructure_node": true}
	if !validKinds[kind] {
		return fmt.Errorf("invalid token kind %q: must be 'edge_node', 'service', or 'infrastructure_node'", kind)
	}
	return nil
}

func normalizeDuration(d string) (string, error) {
	if d == "" {
		return "", nil
	}
	normalized := d
	if strings.HasSuffix(d, "d") {
		daysStr := strings.TrimSuffix(d, "d")
		days, err := strconv.Atoi(daysStr)
		if err != nil {
			return "", fmt.Errorf("invalid duration %q: %w", d, err)
		}
		if days <= 0 {
			return "", fmt.Errorf("invalid duration %q: must be greater than 0", d)
		}
		normalized = fmt.Sprintf("%dh", days*24)
	}
	_, err := time.ParseDuration(normalized)
	if err != nil {
		return "", fmt.Errorf("invalid duration %q: %w", d, err)
	}
	return normalized, nil
}

func parseCommaList(value string) []string {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	parts := strings.Split(value, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func parseStructJSON(value string) (*structpb.Struct, error) {
	if strings.TrimSpace(value) == "" {
		return nil, nil
	}
	var m map[string]interface{}
	if err := json.Unmarshal([]byte(value), &m); err != nil {
		return nil, fmt.Errorf("invalid JSON: %w", err)
	}
	return structpb.NewStruct(m)
}

func mergeMetadataStringList(metadata map[string]any, key string, values []string) {
	if len(values) == 0 {
		return
	}
	seen := map[string]struct{}{}
	var out []any
	if existing, ok := metadata[key]; ok {
		if existingValues, ok := existing.([]any); ok {
			for _, raw := range existingValues {
				value, ok := raw.(string)
				if !ok {
					continue
				}
				value = strings.TrimSpace(value)
				if value == "" {
					continue
				}
				seen[value] = struct{}{}
				out = append(out, value)
			}
		}
	}
	for _, raw := range values {
		value := strings.TrimSpace(raw)
		if value == "" {
			continue
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	if len(out) > 0 {
		metadata[key] = out
	}
}

func optionalStringFlag(cmd *cobra.Command, name, value string) *string {
	if cmd.Flags().Changed(name) {
		v := value
		return &v
	}
	return nil
}

func optionalInt32Flag(cmd *cobra.Command, name string, value int) *int32 {
	if cmd.Flags().Changed(name) {
		v := int32(value)
		return &v
	}
	return nil
}

func optionalBoolFlag(cmd *cobra.Command, name string, value bool) *bool {
	if cmd.Flags().Changed(name) {
		v := value
		return &v
	}
	return nil
}

// promptConfirm asks user for confirmation. Returns true if user confirms.
// If skipConfirm is true (--yes flag), returns true without prompting.
func promptConfirm(prompt string, skipConfirm bool) bool {
	if skipConfirm {
		return true
	}

	_, _ = fmt.Fprintf(os.Stderr, "%s [y/N]: ", prompt)
	reader := bufio.NewReader(os.Stdin)
	response, err := reader.ReadString('\n')
	if err != nil {
		return false
	}

	response = strings.TrimSpace(strings.ToLower(response))
	return response == "y" || response == "yes"
}

// buildCreateBootstrapTokenRequest assembles the gRPC request from already-parsed
// flag values. Optional fields are set as pointers only when non-empty/positive so
// the server distinguishes "unset" from a zero value.
func buildCreateBootstrapTokenRequest(name, kind, ttl string, metadata *structpb.Struct, tenantID, clusterID, expectedIP string, usageLimit int) *quartermasterpb.CreateBootstrapTokenRequest {
	req := &quartermasterpb.CreateBootstrapTokenRequest{
		Name:     name,
		Kind:     kind,
		Ttl:      ttl,
		Metadata: metadata,
	}
	if tenantID != "" {
		req.TenantId = &tenantID
	}
	if clusterID != "" {
		req.ClusterId = &clusterID
	}
	if expectedIP != "" {
		req.ExpectedIp = &expectedIP
	}
	if usageLimit > 0 {
		ul := int32(usageLimit)
		req.UsageLimit = &ul
	}
	return req
}

// buildCreateClusterRequest assembles the gRPC request from parsed flag values.
// The bool fields are pointers set only when their flag was explicitly changed,
// so an unspecified flag leaves the field nil (server keeps its default).
func buildCreateClusterRequest(cmd *cobra.Command, clusterID, clusterName, clusterType, baseURL, kafkaBrokers, databaseURL, periscopeURL, ownerTenantID, deploymentModel string, maxStreams, maxViewers, foghornCount int, isPlatformOfficial, isDefaultCluster bool) *quartermasterpb.CreateClusterRequest {
	req := &quartermasterpb.CreateClusterRequest{
		ClusterId:            clusterID,
		ClusterName:          clusterName,
		ClusterType:          clusterType,
		BaseUrl:              baseURL,
		KafkaBrokers:         parseCommaList(kafkaBrokers),
		MaxConcurrentStreams: int32(maxStreams),
		MaxConcurrentViewers: int32(maxViewers),
		DeploymentModel:      deploymentModel,
	}
	if databaseURL != "" {
		req.DatabaseUrl = &databaseURL
	}
	if periscopeURL != "" {
		req.PeriscopeUrl = &periscopeURL
	}
	if ownerTenantID != "" {
		req.OwnerTenantId = &ownerTenantID
	}
	if foghornCount > 0 {
		req.FoghornCount = int32(foghornCount)
	}
	if cmd.Flags().Changed("is-platform-official") {
		req.IsPlatformOfficial = &isPlatformOfficial
	}
	if cmd.Flags().Changed("is-default-cluster") {
		req.IsDefaultCluster = &isDefaultCluster
	}
	return req
}

func newAdminCmd() *cobra.Command {
	adm := &cobra.Command{Use: "admin", Short: "Provider/admin operations"}
	adm.AddCommand(newAdminTokensCmd())
	adm.AddCommand(newAdminBootstrapTokensCmd())
	adm.AddCommand(newAdminTenantsCmd())
	adm.AddCommand(newAdminClustersCmd())
	adm.AddCommand(newAdminNodesCmd())
	adm.AddCommand(newAdminServicePoolCmd())
	adm.AddCommand(newAdminBillingCmd())
	adm.AddCommand(newAdminUsersCmd())
	adm.AddCommand(newAdminSignalsCmd())
	adm.AddCommand(newAdminSignupsCmd())
	adm.AddCommand(newAdminEnrollmentCmd())
	adm.AddCommand(newAdminActivityCmd())
	adm.AddCommand(newAdminReadTokensCmd())
	adm.AddCommand(newAdminBlocklistCmd())
	adm.AddCommand(newAdminCertificatesCmd())
	adm.AddCommand(newAdminStreamsCmd())
	return adm
}

func newAdminTokensCmd() *cobra.Command {
	tok := &cobra.Command{Use: "tokens", Short: "Manage API tokens (developer)"}
	tok.AddCommand(newAdminTokensCreateCmd())
	tok.AddCommand(newAdminTokensListCmd())
	tok.AddCommand(newAdminTokensRevokeCmd())
	return tok
}

// activeContextWithAuth is the shared entry point for admin gRPC client
// factories. It loads config, resolves the active context strictly
// (errors when none configured), fills JWT from the credential store
// (user identity), and resolves SERVICE_TOKEN from the active context's
// manifest/gitops source (platform configuration). Service tokens are
// never read from the credential store or env vars.
func activeContextWithAuth(ctx context.Context) (fwcfg.Context, error) {
	cfg, ctxCfg, err := loadUserControlContext()
	if err != nil {
		return fwcfg.Context{}, err
	}
	token, err := platformauth.ResolveManifestServiceToken(ctx, ctxCfg, cfg)
	if err != nil {
		return fwcfg.Context{}, err
	}
	ctxCfg.Auth.ServiceToken = token
	return ctxCfg, nil
}

func loadUserControlContext() (fwcfg.Config, fwcfg.Context, error) {
	cfg, err := fwcfg.Load()
	if err != nil {
		return fwcfg.Config{}, fwcfg.Context{}, err
	}
	rt := fwcfg.GetRuntimeOverrides()
	ctxCfg, err := fwcfg.ResolveActiveContext(rt, fwcfg.OSEnv{}, cfg)
	if err != nil {
		return fwcfg.Config{}, fwcfg.Context{}, err
	}
	jwt, err := fwcredentials.ResolveUserAuth(fwcfg.OSEnv{}, fwcredentials.DefaultStore())
	if err != nil {
		return fwcfg.Config{}, fwcfg.Context{}, err
	}
	ctxCfg.Auth = fwcfg.Auth{JWT: jwt}
	return cfg, ctxCfg, nil
}

// Some operator RPCs use only the operator JWT. Their context carries no
// service token or storage keys; endpoint resolution may still read the
// internal CA certificates (see controlplane manifestTLSRoots).
func operatorJWTControlContext() (fwcfg.Context, error) {
	_, cfg, err := loadUserControlContext()
	if err != nil {
		return fwcfg.Context{}, err
	}
	return cfg, requireOperatorSession(cfg.Auth.JWT)
}

func commodoreGRPCClientFromContext(ctx context.Context) (*commodore.GRPCClient, fwcfg.Context, func(), error) {
	ctxCfg, err := activeContextWithAuth(ctx)
	if err != nil {
		return nil, fwcfg.Context{}, nil, err
	}
	return commodoreClientForContext(ctx, ctxCfg)
}

func operatorJWTCommodoreClient(ctx context.Context) (*commodore.GRPCClient, fwcfg.Context, func(), error) {
	ctxCfg, err := operatorJWTControlContext()
	if err != nil {
		return nil, fwcfg.Context{}, nil, err
	}
	return commodoreClientForContext(ctx, ctxCfg)
}

func commodoreClientForContext(ctx context.Context, ctxCfg fwcfg.Context) (*commodore.GRPCClient, fwcfg.Context, func(), error) {
	ep, err := controlplane.ResolveGRPC(ctx, ctxCfg, "commodore")
	if err != nil {
		return nil, fwcfg.Context{}, nil, err
	}

	cli, err := commodore.NewGRPCClient(commodore.GRPCConfig{
		GRPCAddr:      ep.Address,
		Timeout:       15 * time.Second,
		Logger:        logging.NewLogger(),
		ServiceToken:  ctxCfg.Auth.ServiceToken,
		AllowInsecure: ep.AllowInsecure,
		CACertFile:    ep.CACertFile,
		CACertPEM:     ep.CACertPEM,
		ServerName:    ep.ServerName,
	})
	if err != nil {
		ep.Cleanup()
		return nil, fwcfg.Context{}, nil, fmt.Errorf("failed to connect to Commodore gRPC: %w", err)
	}
	return cli, ctxCfg, ep.Cleanup, nil
}

// adminTokensClient is the narrow Commodore surface the developer-API-token
// commands use. Keeping it cmd-local (rather than the broad client Interface)
// makes the dependency explicit and the test fake small — mirrors
// serviceClusterAssignmentClient in cluster_provision.go.
type adminTokensClient interface {
	CreateAPIToken(ctx context.Context, req *commodorepb.CreateAPITokenRequest) (*commodorepb.CreateAPITokenResponse, error)
	ListAPITokens(ctx context.Context, pagination *commonpb.CursorPaginationRequest) (*commodorepb.ListAPITokensResponse, error)
	RevokeAPIToken(ctx context.Context, tokenID string) (*commodorepb.RevokeAPITokenResponse, error)
}

// runTokensCreate builds the create request, calls Commodore, and renders the
// result. Inputs are assumed already validated/normalized by the caller.
func runTokensCreate(ctx context.Context, w io.Writer, cli adminTokensClient, jwt, name, normalizedExpires, perms string, outputJSON bool) error {
	req := &commodorepb.CreateAPITokenRequest{TokenName: name}
	if strings.TrimSpace(perms) != "" {
		req.Permissions = strings.Split(perms, ",")
	}
	if strings.TrimSpace(normalizedExpires) != "" {
		d, err := time.ParseDuration(normalizedExpires)
		if err != nil {
			return fmt.Errorf("--expires: %w", err)
		}
		req.ExpiresAt = timestamppb.New(time.Now().Add(d))
	}

	cctx, cancel := adminRPCContextTimeout(ctx, jwt, 15*time.Second)
	defer cancel()
	resp, err := cli.CreateAPIToken(cctx, req)
	if err != nil {
		return err
	}
	if outputJSON {
		return writeProtoJSON(w, resp)
	}
	ux.Success(w, fmt.Sprintf("Created token %q (id=%s)", resp.TokenName, resp.Id))
	if resp.TokenValue != "" {
		_, _ = fmt.Fprintf(w, "Token value: %s\n", resp.TokenValue)
	}
	return nil
}

func runTokensList(ctx context.Context, w io.Writer, cli adminTokensClient, jwt string, outputJSON bool) error {
	cctx, cancel := adminRPCContextTimeout(ctx, jwt, 15*time.Second)
	defer cancel()
	resp, err := cli.ListAPITokens(cctx, nil)
	if err != nil {
		return err
	}
	if outputJSON {
		return writeProtoJSON(w, resp)
	}
	ux.Heading(w, fmt.Sprintf("Tokens (%d)", len(resp.Tokens)))
	for _, t := range resp.Tokens {
		_, _ = fmt.Fprintf(w, " - %s (%s) status=%s\n", t.TokenName, t.Id, t.Status)
	}
	return nil
}

// runTokensRevoke resolves the token (by ID or by name lookup), asks the caller
// to confirm, and revokes. confirm receives the display name and returns
// whether to proceed — the interactive prompt lives in the thin RunE closure so
// this logic stays testable.
func runTokensRevoke(ctx context.Context, w io.Writer, cli adminTokensClient, jwt, idArg, name string, confirm func(displayName string) bool) error {
	cctx, cancel := adminRPCContextTimeout(ctx, jwt, 15*time.Second)
	defer cancel()

	var tokenID string
	var tokenName string
	if idArg != "" {
		tokenID = idArg
		if errValidate := validateUUID(tokenID); errValidate != nil {
			return fmt.Errorf("token ID: %w", errValidate)
		}
	} else if name != "" {
		resp, errList := cli.ListAPITokens(cctx, nil)
		if errList != nil {
			return fmt.Errorf("failed to list tokens: %w", errList)
		}
		for _, t := range resp.Tokens {
			if t.TokenName == name {
				tokenID = t.Id
				tokenName = t.TokenName
				break
			}
		}
		if tokenID == "" {
			return fmt.Errorf("no token found with name %q", name)
		}
	} else {
		return fmt.Errorf("either token ID or --name is required")
	}

	displayName := tokenID
	if tokenName != "" {
		displayName = fmt.Sprintf("%s (%s)", tokenName, tokenID)
	}
	if !confirm(displayName) {
		_, _ = fmt.Fprintln(w, "Cancelled")
		return nil
	}

	if _, err := cli.RevokeAPIToken(cctx, tokenID); err != nil {
		return err
	}
	ux.Success(w, fmt.Sprintf("Revoked token %s", tokenID))
	return nil
}

func newAdminTokensCreateCmd() *cobra.Command {
	var name string
	var expires string
	var perms string
	cmd := &cobra.Command{Use: "create", Short: "Create developer API token", RunE: func(cmd *cobra.Command, args []string) error {
		// Validate inputs
		if err := validateTokenName(name); err != nil {
			return fmt.Errorf("--name: %w", err)
		}
		normalizedExpires, err := normalizeDuration(expires)
		if err != nil {
			return fmt.Errorf("--expires: %w", err)
		}

		cli, ctxCfg, cleanup, err := commodoreGRPCClientFromContext(cmd.Context())
		if err != nil {
			return err
		}
		defer cleanup()
		defer func() { _ = cli.Close() }()

		return runTokensCreate(cmd.Context(), cmd.OutOrStdout(), cli, ctxCfg.Auth.JWT, name, normalizedExpires, perms, output == "json")
	}}
	cmd.Flags().StringVar(&name, "name", "", "token name (label)")
	cmd.Flags().StringVar(&expires, "expires", "", "expiry duration (e.g., 24h, 7d, 720h)")
	cmd.Flags().StringVar(&perms, "perms", "", "comma-separated permissions")
	return cmd
}

func newAdminTokensListCmd() *cobra.Command {
	var allTenants, unsupportedScopes bool
	var tenantID string
	cmd := &cobra.Command{Use: "list", Short: "List developer API tokens", RunE: func(cmd *cobra.Command, args []string) error {
		filter := adminAllTenantTokensFilter{TenantID: strings.TrimSpace(tenantID), UnsupportedScopesOnly: unsupportedScopes}
		if !allTenants && (filter.TenantID != "" || filter.UnsupportedScopesOnly) {
			return fmt.Errorf("--tenant-id and --unsupported-scopes require --all-tenants")
		}
		if filter.TenantID != "" {
			if err := validateUUID(filter.TenantID); err != nil {
				return fmt.Errorf("--tenant-id: %w", err)
			}
		}
		cli, ctxCfg, cleanup, err := commodoreGRPCClientFromContext(cmd.Context())
		if err != nil {
			return err
		}
		defer cleanup()
		defer func() { _ = cli.Close() }()

		if allTenants {
			return runTokensListAllTenants(cmd.Context(), cmd.OutOrStdout(), cli, ctxCfg.Auth.JWT, filter, output == "json")
		}
		return runTokensList(cmd.Context(), cmd.OutOrStdout(), cli, ctxCfg.Auth.JWT, output == "json")
	}}
	cmd.Flags().BoolVar(&allTenants, "all-tenants", false, "list token metadata across every tenant (platform operator)")
	cmd.Flags().StringVar(&tenantID, "tenant-id", "", "with --all-tenants: only this tenant's tokens")
	cmd.Flags().BoolVar(&unsupportedScopes, "unsupported-scopes", false, "with --all-tenants: only tokens holding a permission this release no longer accepts")
	return cmd
}

func newAdminTokensRevokeCmd() *cobra.Command {
	var name string
	var yes bool
	cmd := &cobra.Command{Use: "revoke [id]", Short: "Revoke developer API token by ID or name", Args: cobra.MaximumNArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		cli, ctxCfg, cleanup, err := commodoreGRPCClientFromContext(cmd.Context())
		if err != nil {
			return err
		}
		defer cleanup()
		defer func() { _ = cli.Close() }()

		idArg := ""
		if len(args) > 0 {
			idArg = args[0]
		}
		confirm := func(displayName string) bool {
			return promptConfirm(fmt.Sprintf("Revoke API token %s? This cannot be undone", displayName), yes)
		}
		return runTokensRevoke(cmd.Context(), cmd.OutOrStdout(), cli, ctxCfg.Auth.JWT, idArg, name, confirm)
	}}
	cmd.Flags().StringVar(&name, "name", "", "revoke token by name instead of ID")
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "skip confirmation prompt")
	return cmd
}

// === Quartermaster Bootstrap Tokens ===

func newAdminBootstrapTokensCmd() *cobra.Command {
	bt := &cobra.Command{Use: "bootstrap-tokens", Short: "Manage Quartermaster bootstrap tokens"}
	bt.AddCommand(newAdminBootstrapTokensCreateCmd())
	bt.AddCommand(newAdminBootstrapTokensListCmd())
	bt.AddCommand(newAdminBootstrapTokensRevokeCmd())
	return bt
}

func qmGRPCClientFromContext(ctx context.Context) (*qmclient.GRPCClient, fwcfg.Context, func(), error) {
	ctxCfg, err := activeContextWithAuth(ctx)
	if err != nil {
		return nil, fwcfg.Context{}, nil, err
	}
	qm, cleanup, err := quartermasterClientForContext(ctx, ctxCfg)
	return qm, ctxCfg, cleanup, err
}

func quartermasterClientForContext(ctx context.Context, ctxCfg fwcfg.Context) (*qmclient.GRPCClient, func(), error) {
	ep, err := controlplane.ResolveGRPC(ctx, ctxCfg, "quartermaster")
	if err != nil {
		return nil, nil, err
	}

	qm, err := qmclient.NewGRPCClient(adminQuartermasterGRPCConfig(ep, ctxCfg))
	if err != nil {
		ep.Cleanup()
		return nil, nil, fmt.Errorf("failed to connect to Quartermaster gRPC: %w", err)
	}
	return qm, ep.Cleanup, nil
}

func adminQuartermasterGRPCConfig(ep controlplane.Endpoint, ctxCfg fwcfg.Context) qmclient.GRPCConfig {
	return qmclient.GRPCConfig{
		GRPCAddr:      ep.Address,
		Timeout:       adminQuartermasterClientTimeout,
		Logger:        logging.NewLogger(),
		ServiceToken:  ctxCfg.Auth.ServiceToken,
		AllowInsecure: ep.AllowInsecure,
		CACertFile:    ep.CACertFile,
		CACertPEM:     ep.CACertPEM,
		ServerName:    ep.ServerName,
	}
}

func foghornGRPCClientFromContext(ctx context.Context) (*fhclient.GRPCClient, fwcfg.Context, func(), error) {
	ctxCfg, err := activeContextWithAuth(ctx)
	if err != nil {
		return nil, fwcfg.Context{}, nil, err
	}

	ep, err := controlplane.ResolveGRPC(ctx, ctxCfg, "foghorn")
	if err != nil {
		return nil, fwcfg.Context{}, nil, err
	}

	fh, err := fhclient.NewGRPCClient(adminFoghornGRPCConfig(ep, ctxCfg))
	if err != nil {
		ep.Cleanup()
		return nil, fwcfg.Context{}, nil, fmt.Errorf("failed to connect to Foghorn gRPC: %w", err)
	}
	return fh, ctxCfg, ep.Cleanup, nil
}

func adminFoghornGRPCConfig(ep controlplane.Endpoint, ctxCfg fwcfg.Context) fhclient.GRPCConfig {
	return fhclient.GRPCConfig{
		GRPCAddr:      ep.Address,
		Timeout:       adminFoghornClientTimeout,
		Logger:        logging.NewLogger(),
		ServiceToken:  ctxCfg.Auth.ServiceToken,
		UseTLS:        !ep.AllowInsecure,
		CACertFile:    ep.CACertFile,
		CACertPEM:     ep.CACertPEM,
		ServerName:    ep.ServerName,
		AllowInsecure: ep.AllowInsecure,
	}
}

func purserGRPCClientFromContext(ctx context.Context) (*purserclient.GRPCClient, fwcfg.Context, func(), error) {
	ctxCfg, err := activeContextWithAuth(ctx)
	if err != nil {
		return nil, fwcfg.Context{}, nil, err
	}
	return purserClientForContext(ctx, ctxCfg)
}

func operatorJWTPurserClient(ctx context.Context) (*purserclient.GRPCClient, fwcfg.Context, func(), error) {
	ctxCfg, err := operatorJWTControlContext()
	if err != nil {
		return nil, fwcfg.Context{}, nil, err
	}
	return purserClientForContext(ctx, ctxCfg)
}

func purserClientForContext(ctx context.Context, ctxCfg fwcfg.Context) (*purserclient.GRPCClient, fwcfg.Context, func(), error) {
	ep, err := controlplane.ResolveGRPC(ctx, ctxCfg, "purser")
	if err != nil {
		return nil, fwcfg.Context{}, nil, err
	}

	p, err := purserclient.NewGRPCClient(adminPurserGRPCConfig(ep, ctxCfg))
	if err != nil {
		ep.Cleanup()
		return nil, fwcfg.Context{}, nil, fmt.Errorf("failed to connect to Purser gRPC: %w", err)
	}
	return p, ctxCfg, ep.Cleanup, nil
}

func adminPurserGRPCConfig(ep controlplane.Endpoint, ctxCfg fwcfg.Context) purserclient.GRPCConfig {
	return purserclient.GRPCConfig{
		GRPCAddr:      ep.Address,
		Timeout:       adminPurserClientTimeout,
		Logger:        logging.NewLogger(),
		ServiceToken:  ctxCfg.Auth.ServiceToken,
		AllowInsecure: ep.AllowInsecure,
		CACertFile:    ep.CACertFile,
		CACertPEM:     ep.CACertPEM,
		ServerName:    ep.ServerName,
	}
}

// adminRPCContext applies the standard 15s admin RPC deadline and threads the
// caller's JWT (when present) onto the context the way every Quartermaster
// admin command does. Returned cancel must be deferred by the caller.
func adminRPCContext(ctx context.Context, jwt string) (context.Context, context.CancelFunc) {
	return adminRPCContextTimeout(ctx, jwt, 15*time.Second)
}

// adminRPCContextTimeout is adminRPCContext with an explicit deadline, for the
// few commands (e.g. create-edge) that need a longer budget. Every operator
// JWT the CLI holds is the stored user session, so the call carries the
// session's current token: a paged or long command outlives the one it
// started with.
func adminRPCContextTimeout(ctx context.Context, jwt string, d time.Duration) (context.Context, context.CancelFunc) {
	cctx, cancel := context.WithTimeout(ctx, d)
	if jwt != "" {
		cctx = context.WithValue(cctx, ctxkeys.KeyJWTToken, operatorBearerSource(jwt)())
	}
	return cctx, cancel
}

// resolveOperatorToken reads the operator's stored session token, renewing it
// at its login Bridge when it is within a minute of expiry.
var resolveOperatorToken = func() (string, error) {
	return fwcredentials.ResolveUserAuth(fwcfg.OSEnv{}, fwcredentials.DefaultStore())
}

// operatorBearerSource returns the operator's current token on every call, so
// a command that outlives its access token keeps authenticating; initial is
// used when the store cannot be read.
func operatorBearerSource(initial string) func() string {
	return func() string {
		if token, err := resolveOperatorToken(); err == nil && token != "" {
			return token
		}
		return initial
	}
}

// withOperatorBearer makes Foghorn calls made with ctx send the operator's
// token current at each call instead of the service credential.
func withOperatorBearer(ctx context.Context, jwt string) context.Context {
	return fhclient.WithOperatorBearerSource(ctx, operatorBearerSource(jwt))
}

// adminBootstrapTokensClient is the narrow Quartermaster surface the
// bootstrap-token commands use (see adminTokensClient for the rationale).
type adminBootstrapTokensClient interface {
	CreateBootstrapToken(ctx context.Context, req *quartermasterpb.CreateBootstrapTokenRequest) (*quartermasterpb.CreateBootstrapTokenResponse, error)
	ListBootstrapTokens(ctx context.Context, kind, tenantID string, pagination *commonpb.CursorPaginationRequest) (*quartermasterpb.ListBootstrapTokensResponse, error)
	RevokeBootstrapToken(ctx context.Context, tokenID string) error
}

// runBootstrapTokenCreate sends the already-built request, renders the result,
// and (for edge_node) prints the enrollment next-step.
func runBootstrapTokenCreate(ctx context.Context, w io.Writer, qm adminBootstrapTokensClient, jwt string, req *quartermasterpb.CreateBootstrapTokenRequest, kind string, outputJSON bool) error {
	cctx, cancel := adminRPCContext(ctx, jwt)
	defer cancel()
	resp, err := qm.CreateBootstrapToken(cctx, req)
	if err != nil {
		return err
	}
	if outputJSON {
		return writeProtoJSON(w, resp)
	}
	ux.Result(w, []ux.ResultField{
		{Key: "token", OK: true, Detail: resp.Token.Token},
		{Key: "kind", OK: true, Detail: resp.Token.Kind},
		{Key: "expires", OK: true, Detail: resp.Token.ExpiresAt.AsTime().Format(time.RFC3339)},
	})
	if kind == "edge_node" {
		ux.PrintNextSteps(w, []ux.NextStep{
			{Cmd: fmt.Sprintf("frameworks edge deploy --ssh <user>@<host> --enrollment-token %s", resp.Token.Token), Why: "Use this token to enroll the target host."},
		})
	}
	return nil
}

func runBootstrapTokensList(ctx context.Context, w io.Writer, qm adminBootstrapTokensClient, jwt string, outputJSON bool) error {
	cctx, cancel := adminRPCContext(ctx, jwt)
	defer cancel()
	resp, err := qm.ListBootstrapTokens(cctx, "", "", nil)
	if err != nil {
		return err
	}
	if outputJSON {
		return writeProtoJSON(w, resp)
	}
	ux.Heading(w, fmt.Sprintf("Bootstrap tokens (%d)", len(resp.Tokens)))
	for _, t := range resp.Tokens {
		used := ""
		if t.UsedAt != nil {
			used = " used"
		}
		tenant := "<any>"
		if t.TenantId != nil {
			tenant = *t.TenantId
		}
		cluster := "<any>"
		if t.ClusterId != nil {
			cluster = *t.ClusterId
		}
		_, _ = fmt.Fprintf(w, " - %s (id=%s) kind=%s tenant=%s cluster=%s expires=%s%s\n", t.Name, t.Id, t.Kind, tenant, cluster, t.ExpiresAt.AsTime().Format(time.RFC3339), used)
	}
	return nil
}

func runBootstrapTokensRevoke(ctx context.Context, w io.Writer, qm adminBootstrapTokensClient, jwt, idArg, name string, confirm func(displayName string) bool) error {
	cctx, cancel := adminRPCContext(ctx, jwt)
	defer cancel()

	var tokenID string
	var tokenName string
	if idArg != "" {
		tokenID = idArg
		if err := validateUUID(tokenID); err != nil {
			return fmt.Errorf("token ID: %w", err)
		}
	} else if name != "" {
		resp, err := qm.ListBootstrapTokens(cctx, "", "", nil)
		if err != nil {
			return fmt.Errorf("failed to list bootstrap tokens: %w", err)
		}
		for _, t := range resp.Tokens {
			if t.Name == name {
				tokenID = t.Id
				tokenName = t.Name
				break
			}
		}
		if tokenID == "" {
			return fmt.Errorf("no bootstrap token found with name %q", name)
		}
	} else {
		return fmt.Errorf("either token ID or --name is required")
	}

	displayName := tokenID
	if tokenName != "" {
		displayName = fmt.Sprintf("%s (%s)", tokenName, tokenID)
	}
	if !confirm(displayName) {
		_, _ = fmt.Fprintln(w, "Cancelled")
		return nil
	}

	if err := qm.RevokeBootstrapToken(cctx, tokenID); err != nil {
		return err
	}
	ux.Success(w, fmt.Sprintf("Revoked bootstrap token %s", tokenID))
	return nil
}

func newAdminBootstrapTokensCreateCmd() *cobra.Command {
	var kind string
	var tenantID string
	var clusterID string
	var expectedIP string
	var ttl string
	var name string
	var usageLimit int
	var metadata string
	var desiredServiceTypes []string
	var desiredClusterIDs []string
	cmd := &cobra.Command{Use: "create", Short: "Create bootstrap token (edge_node|service|infrastructure_node)", RunE: func(cmd *cobra.Command, args []string) error {
		out := cmd.OutOrStdout()
		// Validate inputs first
		if err := validateTokenName(name); err != nil {
			return fmt.Errorf("--name: %w", err)
		}
		if err := validateBootstrapTokenKind(kind); err != nil {
			return fmt.Errorf("--kind: %w", err)
		}
		normalizedTTL, err := normalizeDuration(ttl)
		if err != nil {
			return fmt.Errorf("--ttl: %w", err)
		}
		// Fill tenant/cluster from active context when not specified.
		if strings.TrimSpace(tenantID) == "" {
			if ctxTenant := tenantIDFromContext(); ctxTenant != "" {
				tenantID = ctxTenant
				ux.ContextNotice(out, "tenant", tenantID)
			}
		}
		if strings.TrimSpace(clusterID) == "" {
			if ctxCluster := clusterIDFromContext(); ctxCluster != "" {
				clusterID = ctxCluster
				ux.ContextNotice(out, "cluster", clusterID)
			}
		}
		// edge_node requires tenant-id and cluster-id
		if kind == "edge_node" && strings.TrimSpace(tenantID) == "" {
			return fmt.Errorf("--tenant-id is required for edge_node tokens")
		}
		if kind == "edge_node" && strings.TrimSpace(clusterID) == "" {
			return fmt.Errorf("--cluster-id is required for edge_node tokens (binds token to specific cluster)")
		}
		// Validate optional UUIDs if provided
		if tenantID != "" {
			if errValidate := validateUUID(tenantID); errValidate != nil {
				return fmt.Errorf("--tenant-id: %w", errValidate)
			}
		}
		// cluster_id is a string identifier; do not enforce UUID format
		// Validate expected IP if provided
		if expectedIP != "" {
			if errValidate := validateIP(expectedIP); errValidate != nil {
				return fmt.Errorf("--expected-ip: %w", errValidate)
			}
		}
		if usageLimit < 0 {
			return fmt.Errorf("--usage-limit cannot be negative")
		}
		metadataStruct, err := parseStructJSON(metadata)
		if err != nil {
			return fmt.Errorf("--metadata: %w", err)
		}
		metadataMap := map[string]any{}
		if metadataStruct != nil {
			metadataMap = metadataStruct.AsMap()
		}
		mergeMetadataStringList(metadataMap, "desired_service_types", desiredServiceTypes)
		mergeMetadataStringList(metadataMap, "desired_cluster_ids", desiredClusterIDs)
		if len(metadataMap) > 0 {
			metadataStruct, err = structpb.NewStruct(metadataMap)
			if err != nil {
				return fmt.Errorf("metadata: %w", err)
			}
		}

		qm, ctxCfg, cleanup, err := qmGRPCClientFromContext(cmd.Context())
		if err != nil {
			return err
		}
		defer cleanup()
		defer func() { _ = qm.Close() }()
		req := buildCreateBootstrapTokenRequest(name, kind, normalizedTTL, metadataStruct, tenantID, clusterID, expectedIP, usageLimit)
		return runBootstrapTokenCreate(cmd.Context(), out, qm, ctxCfg.Auth.JWT, req, kind, output == "json")
	}}
	cmd.Flags().StringVar(&kind, "kind", "edge_node", "token kind: edge_node|service|infrastructure_node")
	cmd.Flags().StringVar(&tenantID, "tenant-id", "", "tenant id (defaults to active context's SystemTenantID)")
	cmd.Flags().StringVar(&clusterID, "cluster-id", "", "cluster id (defaults to active context's ClusterID)")
	cmd.Flags().StringVar(&expectedIP, "expected-ip", "", "address the machine must connect from; behind NAT its public address (optional)")
	cmd.Flags().StringVar(&ttl, "ttl", "24h", "time-to-live (e.g., 24h, 7d)")
	cmd.Flags().StringVar(&name, "name", "Bootstrap Token", "display name for the token")
	cmd.Flags().IntVar(&usageLimit, "usage-limit", 0, "maximum allowed uses (default 0 = single use)")
	cmd.Flags().StringVar(&metadata, "metadata", "", "metadata JSON (optional)")
	cmd.Flags().StringSliceVar(&desiredServiceTypes, "desired-service-type", nil, "service type expected on runtime-enrolled nodes; repeatable for infrastructure_node tokens")
	cmd.Flags().StringSliceVar(&desiredClusterIDs, "desired-cluster-id", nil, "logical service cluster id expected on runtime-enrolled nodes; repeatable for infrastructure_node tokens")
	return cmd
}

func newAdminBootstrapTokensListCmd() *cobra.Command {
	return &cobra.Command{Use: "list", Short: "List bootstrap tokens", RunE: func(cmd *cobra.Command, args []string) error {
		qm, ctxCfg, cleanup, err := qmGRPCClientFromContext(cmd.Context())
		if err != nil {
			return err
		}
		defer cleanup()
		defer func() { _ = qm.Close() }()
		return runBootstrapTokensList(cmd.Context(), cmd.OutOrStdout(), qm, ctxCfg.Auth.JWT, output == "json")
	}}
}

func newAdminBootstrapTokensRevokeCmd() *cobra.Command {
	var name string
	var yes bool
	cmd := &cobra.Command{Use: "revoke [id]", Short: "Revoke bootstrap token by ID or name", Args: cobra.MaximumNArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		qm, ctxCfg, cleanup, err := qmGRPCClientFromContext(cmd.Context())
		if err != nil {
			return err
		}
		defer cleanup()
		defer func() { _ = qm.Close() }()

		idArg := ""
		if len(args) > 0 {
			idArg = args[0]
		}
		confirm := func(displayName string) bool {
			return promptConfirm(fmt.Sprintf("Revoke bootstrap token %s? This cannot be undone", displayName), yes)
		}
		return runBootstrapTokensRevoke(cmd.Context(), cmd.OutOrStdout(), qm, ctxCfg.Auth.JWT, idArg, name, confirm)
	}}
	cmd.Flags().StringVar(&name, "name", "", "revoke token by name instead of ID")
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "skip confirmation prompt")
	return cmd
}

// === Quartermaster Tenants ===

func newAdminTenantsCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "tenants", Short: "Manage tenants"}
	cmd.AddCommand(newAdminTenantsListCmd())
	cmd.AddCommand(newAdminTenantsActivityCmd(), newAdminTenantsDeactivateCmd(), newAdminTenantsEraseCmd(), newAdminTenantsGetCmd(), newAdminTenantsHistoryCmd(), newAdminTenantsInspectCmd())
	cmd.AddCommand(newAdminTenantsSuspendCmd(), newAdminTenantsUnsuspendCmd(), newAdminTenantsUsersCmd(), newAdminTenantsContainCmd(), newAdminTenantsContainManyCmd())
	cmd.AddCommand(newAdminTenantsVerifyCmd(), newAdminTenantsUnverifyCmd(), newAdminTenantsVerificationCmd(), newAdminTenantsVerificationReviewCmd())
	cmd.AddCommand(newAdminTenantsRelatedCmd(), newAdminTenantsWatchCmd(), newAdminTenantsWatchedCmd(), newAdminTenantsUnwatchCmd())
	return cmd
}

// adminTenantsClient is the narrow Quartermaster surface the tenants commands use.
type adminTenantsClient interface {
	ListTenants(ctx context.Context, pagination *commonpb.CursorPaginationRequest) (*quartermasterpb.ListTenantsResponse, error)
}

func runTenantsList(ctx context.Context, w io.Writer, qm adminTenantsClient, jwt string, outputJSON bool) error {
	resp := &quartermasterpb.ListTenantsResponse{}
	page := &commonpb.CursorPaginationRequest{First: 50}
	seen := make(map[string]bool)
	for {
		cctx, cancel := adminRPCContext(ctx, jwt)
		batch, err := qm.ListTenants(cctx, page)
		cancel()
		if err != nil {
			return err
		}
		if batch == nil {
			return fmt.Errorf("quartermaster returned no tenant page")
		}
		resp.Tenants = append(resp.Tenants, batch.GetTenants()...)
		pagination := batch.GetPagination()
		if pagination != nil {
			if resp.Pagination == nil {
				resp.Pagination = &commonpb.CursorPaginationResponse{StartCursor: pagination.StartCursor}
			}
			resp.Pagination.TotalCount = int32(len(resp.Tenants))
			resp.Pagination.EndCursor = pagination.EndCursor
		}
		if !pagination.GetHasNextPage() {
			break
		}
		cursor := pagination.GetEndCursor()
		if cursor == "" || seen[cursor] {
			return fmt.Errorf("tenant pagination did not advance")
		}
		seen[cursor] = true
		page.After = &cursor
	}
	if outputJSON {
		return writeProtoJSON(w, resp)
	}
	ux.Heading(w, fmt.Sprintf("Tenants (%d)", len(resp.Tenants)))
	for _, t := range resp.Tenants {
		_, _ = fmt.Fprintf(w, " - %s (id=%s) tier=%s\n", t.Name, t.Id, t.DeploymentTier)
	}
	return nil
}

func newAdminTenantsListCmd() *cobra.Command {
	var since string
	cmd := &cobra.Command{Use: "list", Short: "List all tenants, or recent signups with --since", RunE: func(cmd *cobra.Command, args []string) error {
		if since != "" {
			normalized, err := normalizeDuration(since)
			if err != nil {
				return fmt.Errorf("--since: %w", err)
			}
			window, err := time.ParseDuration(normalized)
			if err != nil {
				return fmt.Errorf("--since: %w", err)
			}
			src, jwt, cleanup, err := newLiveTenantRecentSource(cmd.Context())
			if err != nil {
				return err
			}
			defer cleanup()
			return runTenantsRecent(cmd.Context(), cmd.OutOrStdout(), src, jwt, window, time.Now().UTC(), output == "json")
		}
		qm, ctxCfg, cleanup, err := qmGRPCClientFromContext(cmd.Context())
		if err != nil {
			return err
		}
		defer cleanup()
		defer func() { _ = qm.Close() }()
		return runTenantsList(cmd.Context(), cmd.OutOrStdout(), qm, ctxCfg.Auth.JWT, output == "json")
	}}
	cmd.Flags().StringVar(&since, "since", "", "only tenants created within this window (e.g. 24h, 7d), with signup method and first activity; needs a platform-operator login")
	return cmd
}

// === Quartermaster Clusters ===

func newAdminClustersCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "clusters", Short: "Manage clusters"}
	cmd.AddCommand(newAdminClustersListCmd())
	cmd.AddCommand(newAdminClustersCreateCmd())
	cmd.AddCommand(newAdminClustersUpdateCmd())
	cmd.AddCommand(newAdminClustersAccessCmd())
	cmd.AddCommand(newAdminClustersInvitesCmd())
	cmd.AddCommand(newAdminClustersSubscriptionsCmd())
	cmd.AddCommand(newAdminClustersCertStatusCmd())
	cmd.AddCommand(newAdminClustersMigrateArtifactsCmd())
	cmd.AddCommand(newAdminClustersCreateEdgeCmd())
	cmd.AddCommand(newAdminClustersEnrollmentTokenCmd())
	cmd.AddCommand(newAdminClustersReassignControlCellCmd())
	cmd.AddCommand(newAdminClustersControlCellCmd())
	cmd.AddCommand(newAdminClustersRetireCmd())
	cmd.AddCommand(newAdminClustersUnretireCmd())
	return cmd
}

// adminClustersClient is the narrow Quartermaster surface the cluster
// list/create/update commands use.
type adminClustersClient interface {
	ListClusters(ctx context.Context, pagination *commonpb.CursorPaginationRequest) (*quartermasterpb.ListClustersResponse, error)
	CreateCluster(ctx context.Context, req *quartermasterpb.CreateClusterRequest) (*quartermasterpb.ClusterResponse, error)
	UpdateCluster(ctx context.Context, req *quartermasterpb.UpdateClusterRequest) (*quartermasterpb.ClusterResponse, error)
}

func runClustersList(ctx context.Context, w io.Writer, qm adminClustersClient, jwt string, outputJSON bool) error {
	cctx, cancel := adminRPCContext(ctx, jwt)
	defer cancel()
	resp, err := qm.ListClusters(cctx, nil)
	if err != nil {
		return err
	}
	if outputJSON {
		return writeProtoJSON(w, resp)
	}
	ux.Heading(w, fmt.Sprintf("Clusters (%d)", len(resp.Clusters)))
	for _, c := range resp.Clusters {
		_, _ = fmt.Fprintf(w, " - %s (id=%s) type=%s url=%s\n", ux.Text(c.ClusterName), c.ClusterId, c.ClusterType, c.BaseUrl)
	}
	return nil
}

// runClusterCreate sends the already-built request and renders the result.
func runClusterCreate(ctx context.Context, w io.Writer, qm adminClustersClient, jwt string, req *quartermasterpb.CreateClusterRequest, outputJSON bool) error {
	cctx, cancel := adminRPCContext(ctx, jwt)
	defer cancel()
	resp, err := qm.CreateCluster(cctx, req)
	if err != nil {
		return err
	}
	if outputJSON {
		return writeProtoJSON(w, resp)
	}
	ux.Success(w, fmt.Sprintf("Created cluster %s (%s)", resp.Cluster.ClusterName, resp.Cluster.ClusterId))
	return nil
}

func runClusterUpdate(ctx context.Context, w io.Writer, qm adminClustersClient, jwt string, req *quartermasterpb.UpdateClusterRequest, outputJSON bool) error {
	cctx, cancel := adminRPCContext(ctx, jwt)
	defer cancel()
	resp, err := qm.UpdateCluster(cctx, req)
	if err != nil {
		return err
	}
	if outputJSON {
		return writeProtoJSON(w, resp)
	}
	ux.Success(w, fmt.Sprintf("Updated cluster %s (%s)", resp.Cluster.ClusterName, resp.Cluster.ClusterId))
	return nil
}

func newAdminClustersListCmd() *cobra.Command {
	return &cobra.Command{Use: "list", Short: "List all clusters", RunE: func(cmd *cobra.Command, args []string) error {
		qm, ctxCfg, cleanup, err := qmGRPCClientFromContext(cmd.Context())
		if err != nil {
			return err
		}
		defer cleanup()
		defer func() { _ = qm.Close() }()
		return runClustersList(cmd.Context(), cmd.OutOrStdout(), qm, ctxCfg.Auth.JWT, output == "json")
	}}
}

func newAdminClustersCreateCmd() *cobra.Command {
	var clusterID string
	var clusterName string
	var clusterType string
	var baseURL string
	var databaseURL string
	var periscopeURL string
	var kafkaBrokers string
	var maxStreams int
	var maxViewers int
	var ownerTenantID string
	var deploymentModel string
	var foghornCount int
	var isPlatformOfficial bool
	var isDefaultCluster bool
	cmd := &cobra.Command{Use: "create", Short: "Create a cluster", RunE: func(cmd *cobra.Command, args []string) error {
		if strings.TrimSpace(clusterID) == "" {
			return fmt.Errorf("--cluster-id is required")
		}
		if strings.TrimSpace(clusterName) == "" {
			return fmt.Errorf("--cluster-name is required")
		}
		if strings.TrimSpace(clusterType) == "" {
			return fmt.Errorf("--cluster-type is required")
		}
		if strings.TrimSpace(baseURL) == "" {
			return fmt.Errorf("--base-url is required")
		}
		if ownerTenantID != "" {
			if err := validateUUID(ownerTenantID); err != nil {
				return fmt.Errorf("--owner-tenant-id: %w", err)
			}
		}
		if deploymentModel == "" {
			deploymentModel = "managed"
		}
		if deploymentModel != "managed" && deploymentModel != "shared" {
			return fmt.Errorf("--deployment-model must be 'managed' or 'shared'")
		}

		qm, ctxCfg, cleanup, err := qmGRPCClientFromContext(cmd.Context())
		if err != nil {
			return err
		}
		defer cleanup()
		defer func() { _ = qm.Close() }()

		req := buildCreateClusterRequest(cmd, clusterID, clusterName, clusterType, baseURL, kafkaBrokers,
			databaseURL, periscopeURL, ownerTenantID, deploymentModel,
			maxStreams, maxViewers, foghornCount, isPlatformOfficial, isDefaultCluster)

		return runClusterCreate(cmd.Context(), cmd.OutOrStdout(), qm, ctxCfg.Auth.JWT, req, output == "json")
	}}
	cmd.Flags().StringVar(&clusterID, "cluster-id", "", "cluster id (required)")
	cmd.Flags().StringVar(&clusterName, "cluster-name", "", "cluster name (required)")
	cmd.Flags().StringVar(&clusterType, "cluster-type", "", "cluster type (required)")
	cmd.Flags().StringVar(&baseURL, "base-url", "", "base URL (required)")
	cmd.Flags().StringVar(&databaseURL, "database-url", "", "database URL (optional)")
	cmd.Flags().StringVar(&periscopeURL, "periscope-url", "", "periscope URL (optional)")
	cmd.Flags().StringVar(&kafkaBrokers, "kafka-brokers", "", "comma-separated Kafka brokers (host:port)")
	cmd.Flags().IntVar(&maxStreams, "max-concurrent-streams", 0, "max concurrent streams")
	cmd.Flags().IntVar(&maxViewers, "max-concurrent-viewers", 0, "max concurrent viewers")
	cmd.Flags().StringVar(&ownerTenantID, "owner-tenant-id", "", "owner tenant id (UUID, optional)")
	cmd.Flags().StringVar(&deploymentModel, "deployment-model", "managed", "deployment model: managed|shared")
	cmd.Flags().IntVar(&foghornCount, "foghorn-count", 0, "claim N idle Foghorn instances from pool (0 = skip)")
	cmd.Flags().BoolVar(&isPlatformOfficial, "is-platform-official", false, "mark as platform-operated cluster")
	cmd.Flags().BoolVar(&isDefaultCluster, "is-default-cluster", false, "mark as default cluster for new tenant auto-subscription")
	return cmd
}

// clusterUpdateClient connects to Quartermaster for cluster updates and returns
// the client, the JWT to send and a cleanup function.
type clusterUpdateClient func(ctx context.Context) (adminClustersClient, string, func(), error)

func newAdminClustersUpdateCmd() *cobra.Command {
	return newAdminClustersUpdateCmdWith(func(ctx context.Context) (adminClustersClient, string, func(), error) {
		qm, ctxCfg, cleanup, err := qmGRPCClientFromContext(ctx)
		if err != nil {
			return nil, "", nil, err
		}
		return qm, ctxCfg.Auth.JWT, func() {
			_ = qm.Close()
			cleanup()
		}, nil
	})
}

func newAdminClustersUpdateCmdWith(connect clusterUpdateClient) *cobra.Command {
	var clusterID string
	var clusterName string
	var baseURL string
	var databaseURL string
	var periscopeURL string
	var kafkaBrokers string
	var maxStreams int
	var maxViewers int
	var healthStatus string
	var isActive bool
	var ownerTenantID string
	var deploymentModel string
	var isPlatformOfficial bool
	var isDefaultCluster bool
	var allowPrivatePullSources bool
	cmd := &cobra.Command{Use: "update", Short: "Update a cluster", RunE: func(cmd *cobra.Command, args []string) error {
		if strings.TrimSpace(clusterID) == "" {
			return fmt.Errorf("--cluster-id is required")
		}
		if cmd.Flags().Changed("owner-tenant-id") && ownerTenantID != "" {
			if err := validateUUID(ownerTenantID); err != nil {
				return fmt.Errorf("--owner-tenant-id: %w", err)
			}
		}
		if cmd.Flags().Changed("deployment-model") && deploymentModel != "" && deploymentModel != "managed" && deploymentModel != "shared" {
			return fmt.Errorf("--deployment-model must be 'managed' or 'shared'")
		}

		qm, jwt, cleanup, err := connect(cmd.Context())
		if err != nil {
			return err
		}
		defer cleanup()

		req := &quartermasterpb.UpdateClusterRequest{
			ClusterId: clusterID,
		}
		if v := optionalStringFlag(cmd, "cluster-name", clusterName); v != nil {
			req.ClusterName = v
		}
		if v := optionalStringFlag(cmd, "base-url", baseURL); v != nil {
			req.BaseUrl = v
		}
		if v := optionalStringFlag(cmd, "database-url", databaseURL); v != nil {
			req.DatabaseUrl = v
		}
		if v := optionalStringFlag(cmd, "periscope-url", periscopeURL); v != nil {
			req.PeriscopeUrl = v
		}
		if cmd.Flags().Changed("kafka-brokers") {
			req.KafkaBrokers = parseCommaList(kafkaBrokers)
		}
		if v := optionalInt32Flag(cmd, "max-concurrent-streams", maxStreams); v != nil {
			req.MaxConcurrentStreams = v
		}
		if v := optionalInt32Flag(cmd, "max-concurrent-viewers", maxViewers); v != nil {
			req.MaxConcurrentViewers = v
		}
		if v := optionalStringFlag(cmd, "health-status", healthStatus); v != nil {
			req.HealthStatus = v
		}
		if v := optionalBoolFlag(cmd, "is-active", isActive); v != nil {
			req.IsActive = v
		}
		if v := optionalStringFlag(cmd, "owner-tenant-id", ownerTenantID); v != nil {
			req.OwnerTenantId = v
		}
		if v := optionalStringFlag(cmd, "deployment-model", deploymentModel); v != nil {
			req.DeploymentModel = v
		}
		if v := optionalBoolFlag(cmd, "is-platform-official", isPlatformOfficial); v != nil {
			req.IsPlatformOfficial = v
		}
		if v := optionalBoolFlag(cmd, "is-default-cluster", isDefaultCluster); v != nil {
			req.IsDefaultCluster = v
		}
		if v := optionalBoolFlag(cmd, "allow-private-pull-sources", allowPrivatePullSources); v != nil {
			req.AllowPrivatePullSources = v
		}

		return runClusterUpdate(cmd.Context(), cmd.OutOrStdout(), qm, jwt, req, output == "json")
	}}
	cmd.Flags().StringVar(&clusterID, "cluster-id", "", "cluster id (required)")
	cmd.Flags().StringVar(&clusterName, "cluster-name", "", "cluster name")
	cmd.Flags().StringVar(&baseURL, "base-url", "", "base URL")
	cmd.Flags().StringVar(&databaseURL, "database-url", "", "database URL")
	cmd.Flags().StringVar(&periscopeURL, "periscope-url", "", "periscope URL")
	cmd.Flags().StringVar(&kafkaBrokers, "kafka-brokers", "", "comma-separated Kafka brokers (host:port)")
	cmd.Flags().IntVar(&maxStreams, "max-concurrent-streams", 0, "max concurrent streams")
	cmd.Flags().IntVar(&maxViewers, "max-concurrent-viewers", 0, "max concurrent viewers")
	cmd.Flags().StringVar(&healthStatus, "health-status", "", "health status")
	cmd.Flags().BoolVar(&isActive, "is-active", false, "set cluster active flag")
	cmd.Flags().StringVar(&ownerTenantID, "owner-tenant-id", "", "owner tenant id (UUID, empty clears)")
	cmd.Flags().StringVar(&deploymentModel, "deployment-model", "", "deployment model: managed|shared")
	cmd.Flags().BoolVar(&isPlatformOfficial, "is-platform-official", false, "set platform-operated cluster flag")
	cmd.Flags().BoolVar(&isDefaultCluster, "is-default-cluster", false, "set default cluster for new tenant auto-subscription")
	cmd.Flags().BoolVar(&allowPrivatePullSources, "allow-private-pull-sources", false, "allow pull streams to use this cluster's network for private sources (true|false; left out keeps the current value)")
	return cmd
}

func newAdminClustersAccessCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "access", Short: "Manage tenant access to clusters"}
	cmd.AddCommand(newAdminClustersAccessListCmd())
	cmd.AddCommand(newAdminClustersAccessGrantCmd())
	return cmd
}

// adminClusterOpsClient is the Quartermaster surface for the cluster-ops leaf
// commands (access, subscriptions, cert-status, create-edge, enrollment-token).
type adminClusterOpsClient interface {
	ListClustersForTenant(ctx context.Context, tenantID string, pagination *commonpb.CursorPaginationRequest) (*quartermasterpb.ClustersAccessResponse, error)
	GrantClusterAccess(ctx context.Context, req *quartermasterpb.GrantClusterAccessRequest) error
	ListMySubscriptions(ctx context.Context, req *quartermasterpb.ListMySubscriptionsRequest) (*quartermasterpb.ListClustersResponse, error)
	GetCluster(ctx context.Context, clusterID string) (*quartermasterpb.ClusterResponse, error)
	DiscoverServices(ctx context.Context, serviceType, clusterID string, pagination *commonpb.CursorPaginationRequest) (*quartermasterpb.ServiceDiscoveryResponse, error)
	EnableSelfHosting(ctx context.Context, req *quartermasterpb.EnableSelfHostingRequest) (*quartermasterpb.EnableSelfHostingResponse, error)
	CreateEnrollmentToken(ctx context.Context, req *quartermasterpb.CreateEnrollmentTokenRequest) (*quartermasterpb.CreateBootstrapTokenResponse, error)
}

func runClusterAccessList(ctx context.Context, w io.Writer, qm adminClusterOpsClient, jwt, tenantID string, outputJSON bool) error {
	cctx, cancel := adminRPCContext(ctx, jwt)
	defer cancel()
	resp, err := qm.ListClustersForTenant(cctx, tenantID, nil)
	if err != nil {
		return err
	}
	if outputJSON {
		return writeProtoJSON(w, resp)
	}
	ux.Heading(w, fmt.Sprintf("Accessible clusters (%d)", len(resp.Clusters)))
	for _, c := range resp.Clusters {
		_, _ = fmt.Fprintf(w, " - %s (id=%s) access=%s\n", ux.Text(c.ClusterName), c.ClusterId, c.AccessLevel)
	}
	return nil
}

func runClusterAccessGrant(ctx context.Context, w io.Writer, qm adminClusterOpsClient, jwt string, req *quartermasterpb.GrantClusterAccessRequest) error {
	cctx, cancel := adminRPCContext(ctx, jwt)
	defer cancel()
	if err := qm.GrantClusterAccess(cctx, req); err != nil {
		return err
	}
	ux.Success(w, fmt.Sprintf("Granted access to cluster %s for tenant %s", req.ClusterId, req.TenantId))
	return nil
}

func runClusterSubscriptionsList(ctx context.Context, w io.Writer, qm adminClusterOpsClient, jwt, tenantID string, outputJSON bool) error {
	cctx, cancel := adminRPCContext(ctx, jwt)
	defer cancel()
	resp, err := qm.ListMySubscriptions(cctx, &quartermasterpb.ListMySubscriptionsRequest{TenantId: tenantID})
	if err != nil {
		return err
	}
	if outputJSON {
		return writeProtoJSON(w, resp)
	}
	ux.Heading(w, fmt.Sprintf("Subscriptions (%d)", len(resp.Clusters)))
	for _, c := range resp.Clusters {
		_, _ = fmt.Fprintf(w, " - %s (id=%s) type=%s\n", ux.Text(c.ClusterName), c.ClusterId, c.ClusterType)
	}
	return nil
}

func runClusterCertStatus(ctx context.Context, w io.Writer, qm adminClusterOpsClient, jwt, clusterID string) error {
	cctx, cancel := adminRPCContext(ctx, jwt)
	defer cancel()
	cluster, err := qm.GetCluster(cctx, clusterID)
	if err != nil {
		return fmt.Errorf("get cluster: %w", err)
	}
	foghorns, err := qm.DiscoverServices(cctx, "foghorn", clusterID, nil)
	if err != nil {
		return fmt.Errorf("discover foghorns: %w", err)
	}

	c := cluster.Cluster
	_, _ = fmt.Fprintf(w, "Cluster: %s (%s)\n", ux.Text(c.ClusterName), c.ClusterId)
	_, _ = fmt.Fprintf(w, "  type:       %s\n", c.ClusterType)
	_, _ = fmt.Fprintf(w, "  base_url:   %s\n", c.BaseUrl)
	_, _ = fmt.Fprintf(w, "  health:     %s\n", c.HealthStatus)
	_, _ = fmt.Fprintf(w, "  active:     %v\n", c.IsActive)
	_, _ = fmt.Fprintf(w, "  foghorns:   %d registered\n", len(foghorns.Instances))
	for _, inst := range foghorns.Instances {
		_, _ = fmt.Fprintf(w, "    - %s:%d  status=%s\n", inst.GetHost(), inst.GetPort(), inst.GetStatus())
	}
	// Cert readiness correlates with cluster health_status = 'active'.
	if c.HealthStatus == "active" {
		_, _ = fmt.Fprintf(w, "  cert:       ready (cluster active)\n")
	} else {
		_, _ = fmt.Fprintf(w, "  cert:       pending (cluster %s)\n", c.HealthStatus)
	}
	return nil
}

func runClusterCreateEdge(ctx context.Context, w io.Writer, qm adminClusterOpsClient, jwt string, req *quartermasterpb.EnableSelfHostingRequest, outputJSON bool) error {
	cctx, cancel := adminRPCContextTimeout(ctx, jwt, enableSelfHostingRPCTimeout)
	defer cancel()
	resp, err := qm.EnableSelfHosting(cctx, req)
	if err != nil {
		return err
	}
	if outputJSON {
		return writeProtoJSON(w, resp)
	}
	c := resp.Cluster
	t := resp.BootstrapToken
	ux.Result(w, []ux.ResultField{
		{Key: "cluster", OK: true, Detail: fmt.Sprintf("%s (id=%s)", c.ClusterName, c.ClusterId)},
		{Key: "base url", OK: true, Detail: c.BaseUrl},
		{Key: "foghorn", OK: true, Detail: resp.FoghornAddr},
		{Key: "token", OK: true, Detail: t.Token},
		{Key: "expires", OK: true, Detail: t.ExpiresAt.AsTime().Format(time.RFC3339)},
	})
	ux.PrintNextSteps(w, []ux.NextStep{
		{Cmd: fmt.Sprintf("frameworks edge deploy --ssh <user>@<host> --enrollment-token %s", t.Token), Why: "Enroll an edge node against this new cluster."},
	})
	return nil
}

func runClusterEnrollmentToken(ctx context.Context, w io.Writer, qm adminClusterOpsClient, jwt, clusterID string, req *quartermasterpb.CreateEnrollmentTokenRequest, outputJSON bool) error {
	cctx, cancel := adminRPCContext(ctx, jwt)
	defer cancel()
	resp, err := qm.CreateEnrollmentToken(cctx, req)
	if err != nil {
		return err
	}
	if outputJSON {
		return writeProtoJSON(w, resp)
	}
	ux.Result(w, []ux.ResultField{
		{Key: "token", OK: true, Detail: resp.Token.Token},
		{Key: "cluster", OK: true, Detail: clusterID},
		{Key: "expires", OK: true, Detail: resp.Token.ExpiresAt.AsTime().Format(time.RFC3339)},
	})
	ux.PrintNextSteps(w, []ux.NextStep{
		{Cmd: fmt.Sprintf("frameworks edge deploy --ssh <user>@<host> --enrollment-token %s", resp.Token.Token), Why: "Enroll an edge node with this token."},
	})
	return nil
}

func newAdminClustersAccessListCmd() *cobra.Command {
	var tenantID string
	cmd := &cobra.Command{Use: "list", Short: "List clusters accessible to a tenant", RunE: func(cmd *cobra.Command, args []string) error {
		if strings.TrimSpace(tenantID) == "" {
			return fmt.Errorf("--tenant-id is required")
		}
		if err := validateUUID(tenantID); err != nil {
			return fmt.Errorf("--tenant-id: %w", err)
		}
		qm, ctxCfg, cleanup, err := qmGRPCClientFromContext(cmd.Context())
		if err != nil {
			return err
		}
		defer cleanup()
		defer func() { _ = qm.Close() }()
		return runClusterAccessList(cmd.Context(), cmd.OutOrStdout(), qm, ctxCfg.Auth.JWT, tenantID, output == "json")
	}}
	cmd.Flags().StringVar(&tenantID, "tenant-id", "", "tenant id (required)")
	return cmd
}

func newAdminClustersAccessGrantCmd() *cobra.Command {
	var tenantID string
	var clusterID string
	var accessLevel string
	var resourceLimits string
	var expiresAt string
	cmd := &cobra.Command{Use: "grant", Short: "Grant cluster access to a tenant", RunE: func(cmd *cobra.Command, args []string) error {
		if strings.TrimSpace(tenantID) == "" {
			return fmt.Errorf("--tenant-id is required")
		}
		if strings.TrimSpace(clusterID) == "" {
			return fmt.Errorf("--cluster-id is required")
		}
		if err := validateUUID(tenantID); err != nil {
			return fmt.Errorf("--tenant-id: %w", err)
		}
		var expires *timestamppb.Timestamp
		if strings.TrimSpace(expiresAt) != "" {
			t, err := time.Parse(time.RFC3339, expiresAt)
			if err != nil {
				return fmt.Errorf("--expires-at must be RFC3339: %w", err)
			}
			expires = timestamppb.New(t)
		}
		limits, err := parseStructJSON(resourceLimits)
		if err != nil {
			return fmt.Errorf("--resource-limits: %w", err)
		}

		qm, ctxCfg, cleanup, err := qmGRPCClientFromContext(cmd.Context())
		if err != nil {
			return err
		}
		defer cleanup()
		defer func() { _ = qm.Close() }()

		req := &quartermasterpb.GrantClusterAccessRequest{
			TenantId:       tenantID,
			ClusterId:      clusterID,
			AccessLevel:    accessLevel,
			ResourceLimits: limits,
		}
		if expires != nil {
			req.ExpiresAt = expires
		}
		return runClusterAccessGrant(cmd.Context(), cmd.OutOrStdout(), qm, ctxCfg.Auth.JWT, req)
	}}
	cmd.Flags().StringVar(&tenantID, "tenant-id", "", "tenant id (required)")
	cmd.Flags().StringVar(&clusterID, "cluster-id", "", "cluster id (required)")
	cmd.Flags().StringVar(&accessLevel, "access-level", "", "access level (optional)")
	cmd.Flags().StringVar(&resourceLimits, "resource-limits", "", "resource limits JSON (optional)")
	cmd.Flags().StringVar(&expiresAt, "expires-at", "", "expires at (RFC3339, optional)")
	return cmd
}

func newAdminClustersInvitesCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "invites", Short: "Manage cluster invites"}
	cmd.AddCommand(newAdminClustersInvitesCreateCmd())
	cmd.AddCommand(newAdminClustersInvitesListCmd())
	cmd.AddCommand(newAdminClustersInvitesRevokeCmd())
	cmd.AddCommand(newAdminClustersInvitesListMineCmd())
	cmd.AddCommand(newAdminClustersInvitesAcceptCmd())
	return cmd
}

// adminClusterInvitesClient is the narrow Quartermaster surface the cluster
// invite commands use.
type adminClusterInvitesClient interface {
	CreateClusterInvite(ctx context.Context, req *quartermasterpb.CreateClusterInviteRequest) (*quartermasterpb.ClusterInvite, error)
	ListClusterInvites(ctx context.Context, req *quartermasterpb.ListClusterInvitesRequest) (*quartermasterpb.ListClusterInvitesResponse, error)
	RevokeClusterInvite(ctx context.Context, req *quartermasterpb.RevokeClusterInviteRequest) error
	ListMyClusterInvites(ctx context.Context, req *quartermasterpb.ListMyClusterInvitesRequest) (*quartermasterpb.ListClusterInvitesResponse, error)
	AcceptClusterInvite(ctx context.Context, req *quartermasterpb.AcceptClusterInviteRequest) (*quartermasterpb.ClusterSubscription, error)
}

func inviteExpiry(inv *quartermasterpb.ClusterInvite) string {
	if inv.ExpiresAt != nil {
		return inv.ExpiresAt.AsTime().Format(time.RFC3339)
	}
	return "-"
}

func runInviteCreate(ctx context.Context, w io.Writer, qm adminClusterInvitesClient, jwt string, req *quartermasterpb.CreateClusterInviteRequest, outputJSON bool) error {
	cctx, cancel := adminRPCContext(ctx, jwt)
	defer cancel()
	resp, err := qm.CreateClusterInvite(cctx, req)
	if err != nil {
		return err
	}
	if outputJSON {
		return writeProtoJSON(w, resp)
	}
	ux.Success(w, fmt.Sprintf("Created invite %s for tenant %s (token=%s)", resp.Id, resp.InvitedTenantId, resp.InviteToken))
	return nil
}

func runInvitesList(ctx context.Context, w io.Writer, qm adminClusterInvitesClient, jwt string, req *quartermasterpb.ListClusterInvitesRequest, outputJSON bool) error {
	cctx, cancel := adminRPCContext(ctx, jwt)
	defer cancel()
	resp, err := qm.ListClusterInvites(cctx, req)
	if err != nil {
		return err
	}
	if outputJSON {
		return writeProtoJSON(w, resp)
	}
	ux.Heading(w, fmt.Sprintf("Invites (%d)", len(resp.Invites)))
	for _, inv := range resp.Invites {
		_, _ = fmt.Fprintf(w, " - %s tenant=%s status=%s expires=%s\n", inv.Id, inv.InvitedTenantId, inv.Status, inviteExpiry(inv))
	}
	return nil
}

func runInviteRevoke(ctx context.Context, w io.Writer, qm adminClusterInvitesClient, jwt string, req *quartermasterpb.RevokeClusterInviteRequest) error {
	cctx, cancel := adminRPCContext(ctx, jwt)
	defer cancel()
	if err := qm.RevokeClusterInvite(cctx, req); err != nil {
		return err
	}
	ux.Success(w, fmt.Sprintf("Revoked invite %s", req.InviteId))
	return nil
}

func runInvitesListMine(ctx context.Context, w io.Writer, qm adminClusterInvitesClient, jwt string, req *quartermasterpb.ListMyClusterInvitesRequest, outputJSON bool) error {
	cctx, cancel := adminRPCContext(ctx, jwt)
	defer cancel()
	resp, err := qm.ListMyClusterInvites(cctx, req)
	if err != nil {
		return err
	}
	if outputJSON {
		return writeProtoJSON(w, resp)
	}
	ux.Heading(w, fmt.Sprintf("Invites (%d)", len(resp.Invites)))
	for _, inv := range resp.Invites {
		_, _ = fmt.Fprintf(w, " - %s cluster=%s status=%s expires=%s\n", inv.Id, inv.ClusterId, inv.Status, inviteExpiry(inv))
	}
	return nil
}

func runInviteAccept(ctx context.Context, w io.Writer, qm adminClusterInvitesClient, jwt string, req *quartermasterpb.AcceptClusterInviteRequest, outputJSON bool) error {
	cctx, cancel := adminRPCContext(ctx, jwt)
	defer cancel()
	resp, err := qm.AcceptClusterInvite(cctx, req)
	if err != nil {
		return err
	}
	if outputJSON {
		return writeProtoJSON(w, resp)
	}
	ux.Result(w, []ux.ResultField{
		{Key: "cluster", OK: true, Detail: resp.ClusterId},
		{Key: "tenant", OK: true, Detail: resp.TenantId},
		{Key: "access", OK: true, Detail: resp.AccessLevel},
	})
	ux.PrintNextSteps(w, []ux.NextStep{
		{Cmd: fmt.Sprintf("frameworks admin clusters subscriptions list --tenant-id %s", resp.TenantId), Why: "Verify your tenant's subscriptions on this cluster."},
	})
	return nil
}

func newAdminClustersInvitesCreateCmd() *cobra.Command {
	var clusterID string
	var ownerTenantID string
	var invitedTenantID string
	var accessLevel string
	var resourceLimits string
	var expiresInDays int
	cmd := &cobra.Command{Use: "create", Short: "Create a cluster invite", RunE: func(cmd *cobra.Command, args []string) error {
		if strings.TrimSpace(clusterID) == "" {
			return fmt.Errorf("--cluster-id is required")
		}
		if strings.TrimSpace(ownerTenantID) == "" {
			return fmt.Errorf("--owner-tenant-id is required")
		}
		if strings.TrimSpace(invitedTenantID) == "" {
			return fmt.Errorf("--invited-tenant-id is required")
		}
		if err := validateUUID(ownerTenantID); err != nil {
			return fmt.Errorf("--owner-tenant-id: %w", err)
		}
		if err := validateUUID(invitedTenantID); err != nil {
			return fmt.Errorf("--invited-tenant-id: %w", err)
		}
		limits, err := parseStructJSON(resourceLimits)
		if err != nil {
			return fmt.Errorf("--resource-limits: %w", err)
		}

		qm, ctxCfg, cleanup, err := qmGRPCClientFromContext(cmd.Context())
		if err != nil {
			return err
		}
		defer cleanup()
		defer func() { _ = qm.Close() }()

		req := &quartermasterpb.CreateClusterInviteRequest{
			ClusterId:       clusterID,
			OwnerTenantId:   ownerTenantID,
			InvitedTenantId: invitedTenantID,
			AccessLevel:     accessLevel,
			ResourceLimits:  limits,
		}
		if expiresInDays > 0 {
			req.ExpiresInDays = int32(expiresInDays)
		}
		return runInviteCreate(cmd.Context(), cmd.OutOrStdout(), qm, ctxCfg.Auth.JWT, req, output == "json")
	}}
	cmd.Flags().StringVar(&clusterID, "cluster-id", "", "cluster id (required)")
	cmd.Flags().StringVar(&ownerTenantID, "owner-tenant-id", "", "owner tenant id (required)")
	cmd.Flags().StringVar(&invitedTenantID, "invited-tenant-id", "", "invited tenant id (required)")
	cmd.Flags().StringVar(&accessLevel, "access-level", "", "access level (optional)")
	cmd.Flags().StringVar(&resourceLimits, "resource-limits", "", "resource limits JSON (optional)")
	cmd.Flags().IntVar(&expiresInDays, "expires-in-days", 0, "expires in days (default 30)")
	return cmd
}

func newAdminClustersInvitesListCmd() *cobra.Command {
	var clusterID string
	var ownerTenantID string
	cmd := &cobra.Command{Use: "list", Short: "List invites for a cluster (owner)", RunE: func(cmd *cobra.Command, args []string) error {
		if strings.TrimSpace(clusterID) == "" {
			return fmt.Errorf("--cluster-id is required")
		}
		if strings.TrimSpace(ownerTenantID) == "" {
			return fmt.Errorf("--owner-tenant-id is required")
		}
		if err := validateUUID(ownerTenantID); err != nil {
			return fmt.Errorf("--owner-tenant-id: %w", err)
		}
		qm, ctxCfg, cleanup, err := qmGRPCClientFromContext(cmd.Context())
		if err != nil {
			return err
		}
		defer cleanup()
		defer func() { _ = qm.Close() }()

		req := &quartermasterpb.ListClusterInvitesRequest{
			ClusterId:     clusterID,
			OwnerTenantId: ownerTenantID,
		}
		return runInvitesList(cmd.Context(), cmd.OutOrStdout(), qm, ctxCfg.Auth.JWT, req, output == "json")
	}}
	cmd.Flags().StringVar(&clusterID, "cluster-id", "", "cluster id (required)")
	cmd.Flags().StringVar(&ownerTenantID, "owner-tenant-id", "", "owner tenant id (required)")
	return cmd
}

func newAdminClustersInvitesRevokeCmd() *cobra.Command {
	var inviteID string
	var ownerTenantID string
	cmd := &cobra.Command{Use: "revoke", Short: "Revoke an invite (owner)", RunE: func(cmd *cobra.Command, args []string) error {
		if strings.TrimSpace(inviteID) == "" {
			return fmt.Errorf("--invite-id is required")
		}
		if strings.TrimSpace(ownerTenantID) == "" {
			return fmt.Errorf("--owner-tenant-id is required")
		}
		if err := validateUUID(ownerTenantID); err != nil {
			return fmt.Errorf("--owner-tenant-id: %w", err)
		}
		qm, ctxCfg, cleanup, err := qmGRPCClientFromContext(cmd.Context())
		if err != nil {
			return err
		}
		defer cleanup()
		defer func() { _ = qm.Close() }()

		req := &quartermasterpb.RevokeClusterInviteRequest{
			InviteId:      inviteID,
			OwnerTenantId: ownerTenantID,
		}
		return runInviteRevoke(cmd.Context(), cmd.OutOrStdout(), qm, ctxCfg.Auth.JWT, req)
	}}
	cmd.Flags().StringVar(&inviteID, "invite-id", "", "invite id (required)")
	cmd.Flags().StringVar(&ownerTenantID, "owner-tenant-id", "", "owner tenant id (required)")
	return cmd
}

func newAdminClustersInvitesListMineCmd() *cobra.Command {
	var tenantID string
	cmd := &cobra.Command{Use: "list-mine", Short: "List pending invites for a tenant", RunE: func(cmd *cobra.Command, args []string) error {
		if tenantID != "" {
			if err := validateUUID(tenantID); err != nil {
				return fmt.Errorf("--tenant-id: %w", err)
			}
		}
		qm, ctxCfg, cleanup, err := qmGRPCClientFromContext(cmd.Context())
		if err != nil {
			return err
		}
		defer cleanup()
		defer func() { _ = qm.Close() }()

		req := &quartermasterpb.ListMyClusterInvitesRequest{TenantId: tenantID}
		return runInvitesListMine(cmd.Context(), cmd.OutOrStdout(), qm, ctxCfg.Auth.JWT, req, output == "json")
	}}
	cmd.Flags().StringVar(&tenantID, "tenant-id", "", "tenant id (optional; uses auth context if omitted)")
	return cmd
}

func newAdminClustersInvitesAcceptCmd() *cobra.Command {
	var tenantID string
	var inviteToken string
	cmd := &cobra.Command{Use: "accept", Short: "Accept a cluster invite", RunE: func(cmd *cobra.Command, args []string) error {
		if strings.TrimSpace(inviteToken) == "" {
			return fmt.Errorf("--invite-token is required")
		}
		if tenantID != "" {
			if err := validateUUID(tenantID); err != nil {
				return fmt.Errorf("--tenant-id: %w", err)
			}
		}
		qm, ctxCfg, cleanup, err := qmGRPCClientFromContext(cmd.Context())
		if err != nil {
			return err
		}
		defer cleanup()
		defer func() { _ = qm.Close() }()

		req := &quartermasterpb.AcceptClusterInviteRequest{
			TenantId:    tenantID,
			InviteToken: inviteToken,
		}
		return runInviteAccept(cmd.Context(), cmd.OutOrStdout(), qm, ctxCfg.Auth.JWT, req, output == "json")
	}}
	cmd.Flags().StringVar(&tenantID, "tenant-id", "", "tenant id (optional; uses auth context if omitted)")
	cmd.Flags().StringVar(&inviteToken, "invite-token", "", "invite token (required)")
	return cmd
}

func newAdminClustersSubscriptionsCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "subscriptions", Short: "Manage cluster subscriptions"}
	cmd.AddCommand(newAdminClustersSubscriptionsListCmd())
	return cmd
}

func newAdminClustersSubscriptionsListCmd() *cobra.Command {
	var tenantID string
	cmd := &cobra.Command{Use: "list", Short: "List cluster subscriptions for a tenant", RunE: func(cmd *cobra.Command, args []string) error {
		if strings.TrimSpace(tenantID) == "" {
			return fmt.Errorf("--tenant-id is required")
		}
		if err := validateUUID(tenantID); err != nil {
			return fmt.Errorf("--tenant-id: %w", err)
		}
		qm, ctxCfg, cleanup, err := qmGRPCClientFromContext(cmd.Context())
		if err != nil {
			return err
		}
		defer cleanup()
		defer func() { _ = qm.Close() }()
		return runClusterSubscriptionsList(cmd.Context(), cmd.OutOrStdout(), qm, ctxCfg.Auth.JWT, tenantID, output == "json")
	}}
	cmd.Flags().StringVar(&tenantID, "tenant-id", "", "tenant id (required)")
	return cmd
}

// === Cluster Cert Status ===

func newAdminClustersCertStatusCmd() *cobra.Command {
	var clusterID string
	cmd := &cobra.Command{Use: "cert-status", Short: "Show cluster readiness (health, Foghorn, cert)", RunE: func(cmd *cobra.Command, args []string) error {
		out := cmd.OutOrStdout()
		if strings.TrimSpace(clusterID) == "" {
			if ctxCluster := clusterIDFromContext(); ctxCluster != "" {
				clusterID = ctxCluster
				ux.ContextNotice(out, "cluster", clusterID)
			}
		}
		if strings.TrimSpace(clusterID) == "" {
			return fmt.Errorf("--cluster-id is required")
		}
		qm, ctxCfg, cleanup, err := qmGRPCClientFromContext(cmd.Context())
		if err != nil {
			return err
		}
		defer cleanup()
		defer func() { _ = qm.Close() }()
		return runClusterCertStatus(cmd.Context(), cmd.OutOrStdout(), qm, ctxCfg.Auth.JWT, clusterID)
	}}
	cmd.Flags().StringVar(&clusterID, "cluster-id", "", "cluster ID (required)")
	return cmd
}

func newAdminClustersCreateEdgeCmd() *cobra.Command {
	var tenantID string
	var clusterName string
	var shortDesc string
	var controlClusterID string
	cmd := &cobra.Command{Use: "create-edge", Short: "Create an edge cluster with Foghorn assignment and enrollment token", RunE: func(cmd *cobra.Command, args []string) error {
		if strings.TrimSpace(clusterName) == "" {
			return fmt.Errorf("--cluster-name is required")
		}
		if tenantID != "" {
			if err := validateUUID(tenantID); err != nil {
				return fmt.Errorf("--tenant-id: %w", err)
			}
		}
		qm, ctxCfg, cleanup, err := qmGRPCClientFromContext(cmd.Context())
		if err != nil {
			return err
		}
		defer cleanup()
		defer func() { _ = qm.Close() }()

		req := &quartermasterpb.EnableSelfHostingRequest{
			TenantId:         tenantID,
			ClusterName:      clusterName,
			ControlClusterId: strings.TrimSpace(controlClusterID),
		}
		if shortDesc != "" {
			req.ShortDescription = &shortDesc
		}
		return runClusterCreateEdge(cmd.Context(), cmd.OutOrStdout(), qm, ctxCfg.Auth.JWT, req, output == "json")
	}}
	cmd.Flags().StringVar(&tenantID, "tenant-id", "", "tenant id (defaults to JWT tenant)")
	cmd.Flags().StringVar(&clusterName, "cluster-name", "", "display name for the cluster (required)")
	cmd.Flags().StringVar(&shortDesc, "description", "", "short description (optional)")
	cmd.Flags().StringVar(&controlClusterID, "control-cluster-id", "", "explicit platform-official cluster/cell to control this edge cluster")
	return cmd
}

func newAdminClustersEnrollmentTokenCmd() *cobra.Command {
	var clusterID string
	var tenantID string
	var name string
	var ttl string
	cmd := &cobra.Command{Use: "enrollment-token", Short: "Create an enrollment token for a cluster", RunE: func(cmd *cobra.Command, args []string) error {
		out := cmd.OutOrStdout()
		if strings.TrimSpace(clusterID) == "" {
			if ctxCluster := clusterIDFromContext(); ctxCluster != "" {
				clusterID = ctxCluster
				ux.ContextNotice(out, "cluster", clusterID)
			}
		}
		if strings.TrimSpace(clusterID) == "" {
			return fmt.Errorf("--cluster-id is required (no ClusterID in context; pass --cluster-id)")
		}
		if strings.TrimSpace(tenantID) == "" {
			if ctxTenant := tenantIDFromContext(); ctxTenant != "" {
				tenantID = ctxTenant
				ux.ContextNotice(out, "tenant", tenantID)
			}
		}
		if tenantID != "" {
			if err := validateUUID(tenantID); err != nil {
				return fmt.Errorf("--tenant-id: %w", err)
			}
		}
		if ttl != "" {
			if _, err := normalizeDuration(ttl); err != nil {
				return fmt.Errorf("--ttl: %w", err)
			}
		}

		qm, ctxCfg, cleanup, err := qmGRPCClientFromContext(cmd.Context())
		if err != nil {
			return err
		}
		defer cleanup()
		defer func() { _ = qm.Close() }()

		req := &quartermasterpb.CreateEnrollmentTokenRequest{
			ClusterId: clusterID,
		}
		if tenantID != "" {
			req.TenantId = &tenantID
		}
		if name != "" {
			req.Name = &name
		}
		if ttl != "" {
			normalized, _ := normalizeDuration(ttl)
			req.Ttl = &normalized
		}
		return runClusterEnrollmentToken(cmd.Context(), out, qm, ctxCfg.Auth.JWT, clusterID, req, output == "json")
	}}
	cmd.Flags().StringVar(&clusterID, "cluster-id", "", "cluster id (defaults to active context's ClusterID)")
	cmd.Flags().StringVar(&tenantID, "tenant-id", "", "tenant id (defaults to active context's SystemTenantID)")
	cmd.Flags().StringVar(&name, "name", "", "token display name")
	cmd.Flags().StringVar(&ttl, "ttl", "", "time-to-live (e.g. 24h, 7d; default 30d)")
	return cmd
}

// === Quartermaster Nodes ===

func newAdminNodesCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "nodes", Short: "Manage nodes"}
	cmd.AddCommand(newAdminNodesListCmd())
	cmd.AddCommand(newAdminNodesCreateCmd())
	cmd.AddCommand(newAdminNodesHardwareCmd())
	cmd.AddCommand(newAdminNodesFingerprintsCmd())
	return cmd
}

// adminNodesClient is the Quartermaster surface for the node and service-pool
// admin commands.
type adminNodesClient interface {
	ListNodes(ctx context.Context, clusterID, nodeType, region string, pagination *commonpb.CursorPaginationRequest) (*quartermasterpb.ListNodesResponse, error)
	CreateNode(ctx context.Context, req *quartermasterpb.CreateNodeRequest) (*quartermasterpb.NodeResponse, error)
	UpdateNodeHardware(ctx context.Context, req *quartermasterpb.UpdateNodeHardwareRequest) error
	GetServicePoolStatus(ctx context.Context, serviceType string) (*quartermasterpb.GetServicePoolStatusResponse, error)
	AddToServicePool(ctx context.Context, req *quartermasterpb.AddToServicePoolRequest) (*quartermasterpb.AddToServicePoolResponse, error)
	DrainServiceInstance(ctx context.Context, req *quartermasterpb.DrainServiceInstanceRequest) (*quartermasterpb.DrainServiceInstanceResponse, error)
	AssignServiceToCluster(ctx context.Context, req *quartermasterpb.AssignServiceToClusterRequest) error
	UnassignServiceFromCluster(ctx context.Context, req *quartermasterpb.UnassignServiceFromClusterRequest) error
}

func runNodesList(ctx context.Context, w io.Writer, qm adminNodesClient, jwt, clusterID, nodeType, region string, outputJSON bool) error {
	cctx, cancel := adminRPCContext(ctx, jwt)
	defer cancel()
	resp, err := qm.ListNodes(cctx, clusterID, nodeType, region, nil)
	if err != nil {
		return err
	}
	if outputJSON {
		return writeProtoJSON(w, resp)
	}
	ux.Heading(w, fmt.Sprintf("Nodes (%d)", len(resp.Nodes)))
	for _, n := range resp.Nodes {
		_, _ = fmt.Fprintf(w, " - %s (id=%s) type=%s cluster=%s\n", n.NodeName, n.NodeId, n.NodeType, n.ClusterId)
	}
	return nil
}

func runNodeCreate(ctx context.Context, w io.Writer, qm adminNodesClient, jwt string, req *quartermasterpb.CreateNodeRequest, outputJSON bool) error {
	cctx, cancel := adminRPCContext(ctx, jwt)
	defer cancel()
	resp, err := qm.CreateNode(cctx, req)
	if err != nil {
		return err
	}
	if outputJSON {
		return writeProtoJSON(w, resp)
	}
	ux.Success(w, fmt.Sprintf("Created node %s (id=%s)", resp.Node.NodeName, resp.Node.NodeId))
	return nil
}

func runNodeHardware(ctx context.Context, w io.Writer, qm adminNodesClient, jwt string, req *quartermasterpb.UpdateNodeHardwareRequest) error {
	cctx, cancel := adminRPCContext(ctx, jwt)
	defer cancel()
	if err := qm.UpdateNodeHardware(cctx, req); err != nil {
		return err
	}
	ux.Success(w, fmt.Sprintf("Updated node hardware for %s", req.NodeId))
	return nil
}

func runServicePoolStatus(ctx context.Context, w io.Writer, qm adminNodesClient, jwt, serviceType string, outputJSON bool) error {
	cctx, cancel := adminRPCContext(ctx, jwt)
	defer cancel()
	resp, err := qm.GetServicePoolStatus(cctx, serviceType)
	if err != nil {
		return err
	}
	if outputJSON {
		return writeProtoJSON(w, resp)
	}
	ux.Heading(w, fmt.Sprintf("%s service pool: %d total, %d assigned, %d unassigned", serviceType, resp.Total, resp.Assigned, resp.Unassigned))
	for _, c := range resp.Clusters {
		cid := c.ClusterId
		if cid == "" {
			cid = "(pool)"
		}
		_, _ = fmt.Fprintf(w, "\n  %s (%d instances)\n", cid, c.InstanceCount)
		for _, inst := range c.Instances {
			_, _ = fmt.Fprintf(w, "    - %s:%d  status=%s  id=%s\n", inst.GetHost(), inst.GetPort(), inst.GetStatus(), inst.GetId())
		}
	}
	if len(resp.Assignments) > 0 {
		_, _ = fmt.Fprintf(w, "\n  Assignments (many-to-many):\n")
		for _, a := range resp.Assignments {
			active := "active"
			if !a.IsActive {
				active = "inactive"
			}
			_, _ = fmt.Fprintf(w, "    instance=%s → cluster=%s  %s\n", a.InstanceId, a.ClusterId, active)
		}
	}
	return nil
}

func runServicePoolAdd(ctx context.Context, w io.Writer, qm adminNodesClient, jwt string, req *quartermasterpb.AddToServicePoolRequest) error {
	cctx, cancel := adminRPCContext(ctx, jwt)
	defer cancel()
	resp, err := qm.AddToServicePool(cctx, req)
	if err != nil {
		return err
	}
	ux.Success(w, fmt.Sprintf("Released %d %s instance(s) to pool", resp.Released, resolveServiceTypeLabel(req.ServiceType)))
	return nil
}

func runServicePoolDrain(ctx context.Context, w io.Writer, qm adminNodesClient, jwt string, req *quartermasterpb.DrainServiceInstanceRequest) error {
	cctx, cancel := adminRPCContext(ctx, jwt)
	defer cancel()
	resp, err := qm.DrainServiceInstance(cctx, req)
	if err != nil {
		return err
	}
	prev := resp.PreviousClusterId
	if prev == "" || prev == "pool" {
		_, _ = fmt.Fprintf(w, "Instance %s was already in pool\n", req.InstanceId)
	} else {
		ux.Success(w, fmt.Sprintf("Drained instance %s from cluster %s → pool", req.InstanceId, prev))
	}
	return nil
}

func runServicePoolAssign(ctx context.Context, w io.Writer, qm adminNodesClient, jwt string, req *quartermasterpb.AssignServiceToClusterRequest) error {
	cctx, cancel := adminRPCContext(ctx, jwt)
	defer cancel()
	if err := qm.AssignServiceToCluster(cctx, req); err != nil {
		return err
	}
	label := resolveServiceTypeLabel(req.ServiceType)
	if len(req.InstanceIds) > 0 {
		ux.Success(w, fmt.Sprintf("Assigned %d %s instance(s) to cluster %s", len(req.InstanceIds), label, req.ClusterId))
	} else {
		ux.Success(w, fmt.Sprintf("Assigned %d %s instance(s) to cluster %s (least-loaded)", req.Count, label, req.ClusterId))
	}
	return nil
}

func runServicePoolUnassign(ctx context.Context, w io.Writer, qm adminNodesClient, jwt string, req *quartermasterpb.UnassignServiceFromClusterRequest) error {
	cctx, cancel := adminRPCContext(ctx, jwt)
	defer cancel()
	if err := qm.UnassignServiceFromCluster(cctx, req); err != nil {
		return err
	}
	ux.Success(w, fmt.Sprintf("Unassigned %d %s instance(s) from cluster %s", len(req.InstanceIds), req.ServiceType, req.ClusterId))
	return nil
}

func newAdminNodesListCmd() *cobra.Command {
	var clusterID string
	var nodeType string
	var region string
	cmd := &cobra.Command{Use: "list", Short: "List nodes", RunE: func(cmd *cobra.Command, args []string) error {
		qm, ctxCfg, cleanup, err := qmGRPCClientFromContext(cmd.Context())
		if err != nil {
			return err
		}
		defer cleanup()
		defer func() { _ = qm.Close() }()
		return runNodesList(cmd.Context(), cmd.OutOrStdout(), qm, ctxCfg.Auth.JWT, clusterID, nodeType, region, output == "json")
	}}
	cmd.Flags().StringVar(&clusterID, "cluster-id", "", "filter by cluster ID")
	cmd.Flags().StringVar(&nodeType, "type", "", "filter by node type (edge, bridge, chartroom, foredeck, logbook, steward, etc.)")
	cmd.Flags().StringVar(&region, "region", "", "filter by region")
	return cmd
}

func newAdminNodesCreateCmd() *cobra.Command {
	var nodeID string
	var clusterID string
	var nodeName string
	var nodeType string
	var internalIP string
	var externalIP string
	var wireguardIP string
	var wireguardKey string
	var region string
	var availabilityZone string
	var cpuCores int
	var memoryGB int
	var diskGB int
	var tags string
	var metadata string
	cmd := &cobra.Command{Use: "create", Short: "Create a node", RunE: func(cmd *cobra.Command, args []string) error {
		if strings.TrimSpace(clusterID) == "" {
			return fmt.Errorf("--cluster-id is required")
		}
		if strings.TrimSpace(nodeName) == "" {
			return fmt.Errorf("--node-name is required")
		}
		if strings.TrimSpace(nodeType) == "" {
			return fmt.Errorf("--node-type is required")
		}
		if internalIP != "" {
			if err := validateIP(internalIP); err != nil {
				return fmt.Errorf("--internal-ip: %w", err)
			}
		}
		if externalIP != "" {
			if err := validateIP(externalIP); err != nil {
				return fmt.Errorf("--external-ip: %w", err)
			}
		}
		if wireguardIP != "" {
			if err := validateIP(wireguardIP); err != nil {
				return fmt.Errorf("--wireguard-ip: %w", err)
			}
		}

		if nodeID == "" {
			nodeID = nodeName
		}
		if nodeID == "" {
			nodeID = uuid.New().String()
		}

		tagsStruct, err := parseStructJSON(tags)
		if err != nil {
			return fmt.Errorf("--tags: %w", err)
		}
		metaStruct, err := parseStructJSON(metadata)
		if err != nil {
			return fmt.Errorf("--metadata: %w", err)
		}

		qm, ctxCfg, cleanup, err := qmGRPCClientFromContext(cmd.Context())
		if err != nil {
			return err
		}
		defer cleanup()
		defer func() { _ = qm.Close() }()

		req := &quartermasterpb.CreateNodeRequest{
			NodeId:    nodeID,
			ClusterId: clusterID,
			NodeName:  nodeName,
			NodeType:  nodeType,
			Tags:      tagsStruct,
			Metadata:  metaStruct,
		}
		if internalIP != "" {
			req.InternalIp = &internalIP
		}
		if externalIP != "" {
			req.ExternalIp = &externalIP
		}
		if wireguardIP != "" {
			req.WireguardIp = &wireguardIP
		}
		if wireguardKey != "" {
			req.WireguardPublicKey = &wireguardKey
		}
		if region != "" {
			req.Region = &region
		}
		if availabilityZone != "" {
			req.AvailabilityZone = &availabilityZone
		}
		if v := optionalInt32Flag(cmd, "cpu-cores", cpuCores); v != nil {
			req.CpuCores = v
		}
		if v := optionalInt32Flag(cmd, "memory-gb", memoryGB); v != nil {
			req.MemoryGb = v
		}
		if v := optionalInt32Flag(cmd, "disk-gb", diskGB); v != nil {
			req.DiskGb = v
		}

		return runNodeCreate(cmd.Context(), cmd.OutOrStdout(), qm, ctxCfg.Auth.JWT, req, output == "json")
	}}
	cmd.Flags().StringVar(&nodeID, "node-id", "", "node id (defaults to node-name)")
	cmd.Flags().StringVar(&clusterID, "cluster-id", "", "cluster id (required)")
	cmd.Flags().StringVar(&nodeName, "node-name", "", "node name (required)")
	cmd.Flags().StringVar(&nodeType, "node-type", "", "node type (required)")
	cmd.Flags().StringVar(&internalIP, "internal-ip", "", "internal IP (optional)")
	cmd.Flags().StringVar(&externalIP, "external-ip", "", "external IP (optional)")
	cmd.Flags().StringVar(&wireguardIP, "wireguard-ip", "", "wireguard IP (optional)")
	cmd.Flags().StringVar(&wireguardKey, "wireguard-public-key", "", "wireguard public key (optional)")
	cmd.Flags().StringVar(&region, "region", "", "region (optional)")
	cmd.Flags().StringVar(&availabilityZone, "availability-zone", "", "availability zone (optional)")
	cmd.Flags().IntVar(&cpuCores, "cpu-cores", 0, "CPU cores (optional)")
	cmd.Flags().IntVar(&memoryGB, "memory-gb", 0, "memory GB (optional)")
	cmd.Flags().IntVar(&diskGB, "disk-gb", 0, "disk GB (optional)")
	cmd.Flags().StringVar(&tags, "tags", "", "tags JSON (optional)")
	cmd.Flags().StringVar(&metadata, "metadata", "", "metadata JSON (optional)")
	return cmd
}

// === Foghorn Pool ===

func newAdminServicePoolCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "service-pool", Short: "Pool-assigned service operations"}
	cmd.AddCommand(newAdminServicePoolStatusCmd())
	cmd.AddCommand(newAdminServicePoolAddCmd())
	cmd.AddCommand(newAdminServicePoolDrainCmd())
	cmd.AddCommand(newAdminServicePoolAssignCmd())
	cmd.AddCommand(newAdminServicePoolUnassignCmd())
	return cmd
}

func newAdminServicePoolStatusCmd() *cobra.Command {
	var serviceType string
	cmd := &cobra.Command{Use: "status", Short: "Show service pool status", RunE: func(cmd *cobra.Command, args []string) error {
		if strings.TrimSpace(serviceType) == "" {
			return fmt.Errorf("--service-type is required")
		}
		qm, ctxCfg, cleanup, err := qmGRPCClientFromContext(cmd.Context())
		if err != nil {
			return err
		}
		defer cleanup()
		defer func() { _ = qm.Close() }()
		return runServicePoolStatus(cmd.Context(), cmd.OutOrStdout(), qm, ctxCfg.Auth.JWT, serviceType, output == "json")
	}}
	cmd.Flags().StringVar(&serviceType, "service-type", "", "Service type to inspect")
	return cmd
}

func newAdminServicePoolAddCmd() *cobra.Command {
	var count int
	var fromCluster string
	var instanceIDs []string
	var serviceType string
	cmd := &cobra.Command{Use: "add", Short: "Release pool-assigned service instances back to pool", RunE: func(cmd *cobra.Command, args []string) error {
		if len(instanceIDs) == 0 && (count == 0 || fromCluster == "") {
			return fmt.Errorf("provide --instance-id or (--count + --from-cluster)")
		}
		if strings.TrimSpace(serviceType) == "" {
			return fmt.Errorf("--service-type is required")
		}
		qm, ctxCfg, cleanup, err := qmGRPCClientFromContext(cmd.Context())
		if err != nil {
			return err
		}
		defer cleanup()
		defer func() { _ = qm.Close() }()

		req := &quartermasterpb.AddToServicePoolRequest{
			InstanceIds:   instanceIDs,
			Count:         int32(count),
			FromClusterId: fromCluster,
			ServiceType:   serviceType,
		}
		return runServicePoolAdd(cmd.Context(), cmd.OutOrStdout(), qm, ctxCfg.Auth.JWT, req)
	}}
	cmd.Flags().StringSliceVar(&instanceIDs, "instance-id", nil, "instance UUID(s) to release")
	cmd.Flags().IntVar(&count, "count", 0, "number of instances to release from cluster")
	cmd.Flags().StringVar(&fromCluster, "from-cluster", "", "cluster to release instances from")
	cmd.Flags().StringVar(&serviceType, "service-type", "", "service type to operate on (foghorn, chandler, livepeer-gateway)")
	return cmd
}

func newAdminServicePoolDrainCmd() *cobra.Command {
	var instanceID string
	var serviceType string
	cmd := &cobra.Command{Use: "drain", Short: "Drain a pool-assigned service instance from its cluster", RunE: func(cmd *cobra.Command, args []string) error {
		if instanceID == "" {
			return fmt.Errorf("--instance-id is required")
		}
		if strings.TrimSpace(serviceType) == "" {
			return fmt.Errorf("--service-type is required")
		}
		qm, ctxCfg, cleanup, err := qmGRPCClientFromContext(cmd.Context())
		if err != nil {
			return err
		}
		defer cleanup()
		defer func() { _ = qm.Close() }()

		req := &quartermasterpb.DrainServiceInstanceRequest{
			InstanceId:  instanceID,
			ServiceType: serviceType,
		}
		return runServicePoolDrain(cmd.Context(), cmd.OutOrStdout(), qm, ctxCfg.Auth.JWT, req)
	}}
	cmd.Flags().StringVar(&instanceID, "instance-id", "", "instance UUID to drain (required)")
	cmd.Flags().StringVar(&serviceType, "service-type", "", "service type to operate on (foghorn, chandler, livepeer-gateway)")
	return cmd
}

func newAdminServicePoolAssignCmd() *cobra.Command {
	var clusterID string
	var instanceIDs []string
	var count int
	var serviceType string
	cmd := &cobra.Command{Use: "assign", Short: "Assign pool-assigned service instance(s) to a cluster", RunE: func(cmd *cobra.Command, args []string) error {
		if strings.TrimSpace(clusterID) == "" {
			return fmt.Errorf("--cluster-id is required")
		}
		if len(instanceIDs) == 0 && count == 0 {
			return fmt.Errorf("provide --instance-id or --count")
		}
		if strings.TrimSpace(serviceType) == "" {
			return fmt.Errorf("--service-type is required")
		}
		qm, ctxCfg, cleanup, err := qmGRPCClientFromContext(cmd.Context())
		if err != nil {
			return err
		}
		defer cleanup()
		defer func() { _ = qm.Close() }()

		req := &quartermasterpb.AssignServiceToClusterRequest{
			ClusterId:   clusterID,
			InstanceIds: instanceIDs,
			Count:       int32(count),
			ServiceType: serviceType,
		}
		return runServicePoolAssign(cmd.Context(), cmd.OutOrStdout(), qm, ctxCfg.Auth.JWT, req)
	}}
	cmd.Flags().StringVar(&clusterID, "cluster-id", "", "cluster to assign instance(s) to (required)")
	cmd.Flags().StringSliceVar(&instanceIDs, "instance-id", nil, "specific service instance UUID(s)")
	cmd.Flags().IntVar(&count, "count", 0, "pick N least-loaded instances")
	cmd.Flags().StringVar(&serviceType, "service-type", "", "service type (foghorn, chandler, livepeer-gateway)")
	return cmd
}

func resolveServiceTypeLabel(svcType string) string {
	if t := strings.TrimSpace(svcType); t != "" {
		return t
	}
	return "service"
}

func newAdminServicePoolUnassignCmd() *cobra.Command {
	var clusterID string
	var instanceIDs []string
	var serviceType string
	cmd := &cobra.Command{Use: "unassign", Short: "Remove pool-assigned service instance(s) from a cluster", RunE: func(cmd *cobra.Command, args []string) error {
		if strings.TrimSpace(clusterID) == "" {
			return fmt.Errorf("--cluster-id is required")
		}
		if len(instanceIDs) == 0 {
			return fmt.Errorf("--instance-id is required")
		}
		if strings.TrimSpace(serviceType) == "" {
			return fmt.Errorf("--service-type is required")
		}
		qm, ctxCfg, cleanup, err := qmGRPCClientFromContext(cmd.Context())
		if err != nil {
			return err
		}
		defer cleanup()
		defer func() { _ = qm.Close() }()

		req := &quartermasterpb.UnassignServiceFromClusterRequest{
			ClusterId:   clusterID,
			InstanceIds: instanceIDs,
			ServiceType: serviceType,
		}
		return runServicePoolUnassign(cmd.Context(), cmd.OutOrStdout(), qm, ctxCfg.Auth.JWT, req)
	}}
	cmd.Flags().StringVar(&clusterID, "cluster-id", "", "cluster to unassign from (required)")
	cmd.Flags().StringSliceVar(&instanceIDs, "instance-id", nil, "service instance UUID(s) to remove (required)")
	cmd.Flags().StringVar(&serviceType, "service-type", "", "service type (foghorn, chandler, livepeer-gateway)")
	return cmd
}

func newAdminNodesHardwareCmd() *cobra.Command {
	var nodeID string
	var cpuCores int
	var memoryGB int
	var diskGB int
	cmd := &cobra.Command{Use: "hardware", Short: "Update node hardware specs", RunE: func(cmd *cobra.Command, args []string) error {
		if strings.TrimSpace(nodeID) == "" {
			return fmt.Errorf("--node-id is required")
		}
		qm, ctxCfg, cleanup, err := qmGRPCClientFromContext(cmd.Context())
		if err != nil {
			return err
		}
		defer cleanup()
		defer func() { _ = qm.Close() }()
		req := &quartermasterpb.UpdateNodeHardwareRequest{
			NodeId: nodeID,
		}
		if v := optionalInt32Flag(cmd, "cpu-cores", cpuCores); v != nil {
			req.CpuCores = v
		}
		if v := optionalInt32Flag(cmd, "memory-gb", memoryGB); v != nil {
			req.MemoryGb = v
		}
		if v := optionalInt32Flag(cmd, "disk-gb", diskGB); v != nil {
			req.DiskGb = v
		}
		return runNodeHardware(cmd.Context(), cmd.OutOrStdout(), qm, ctxCfg.Auth.JWT, req)
	}}
	cmd.Flags().StringVar(&nodeID, "node-id", "", "node id (required)")
	cmd.Flags().IntVar(&cpuCores, "cpu-cores", 0, "CPU cores (optional)")
	cmd.Flags().IntVar(&memoryGB, "memory-gb", 0, "memory GB (optional)")
	cmd.Flags().IntVar(&diskGB, "disk-gb", 0, "disk GB (optional)")
	return cmd
}

// === Billing Admin Commands ===

func newAdminBillingCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "billing", Short: "Billing and subscription management"}
	cmd.AddCommand(newAdminBillingTiersCmd())
	cmd.AddCommand(newAdminBillingInitPostpaidCmd())
	cmd.AddCommand(newAdminBillingPromoteCmd())
	cmd.AddCommand(newAdminBillingSetClusterPricingCmd())
	cmd.AddCommand(newAdminBillingCreditCmd(), newAdminBillingEntitlementsCmd())
	cmd.AddCommand(newAdminBillingSetTierCmd(), newAdminBillingRefundInvoiceCmd(), newAdminBillingAutomaticTopupCmd())
	cmd.AddCommand(newAdminBillingGrantCmd(), newAdminBillingRecoveryCmd())
	cmd.AddCommand(newAdminBillingRecordPaymentCmd())
	cmd.AddCommand(newAdminBillingPrepaidDoubleChargesCmd())
	cmd.AddCommand(newAdminBillingFinanceCmd())
	return cmd
}

// adminBillingClient is the narrow Purser surface the billing admin commands use.
type adminBillingClient interface {
	GetBillingTiers(ctx context.Context, includeInactive bool, pagination *commonpb.CursorPaginationRequest) (*purserpb.GetBillingTiersResponse, error)
	InitializePostpaidAccount(ctx context.Context, tenantID string) (*purserpb.InitializePostpaidAccountResponse, error)
	PromoteToPaid(ctx context.Context, tenantID, tierID string) (*purserpb.PromoteToPaidResponse, error)
	SetClusterPricing(ctx context.Context, req *purserpb.SetClusterPricingRequest) (*purserpb.ClusterPricing, error)
	AdjustBalance(ctx context.Context, req *purserpb.AdjustBalanceRequest) (*purserpb.BalanceTransaction, error)
	PreviewAdminAssignTier(context.Context, *purserpb.AdminAssignTierRequest) (*purserpb.AdminAssignmentQuote, error)
	AdminAssignTierWithReview(context.Context, *purserpb.AdminAssignTierReviewedRequest) (*purserpb.AdminAssignTierResponse, error)
	AdminGetInvoiceRefund(context.Context, *purserpb.AdminGetInvoiceRefundRequest) (*purserpb.AdminRefundInvoiceResponse, error)
	AdminRefundInvoice(context.Context, *purserpb.AdminRefundInvoiceRequest) (*purserpb.AdminRefundInvoiceResponse, error)
	GetAutomaticTopup(context.Context, *purserpb.GetAutomaticTopupRequest) (*purserpb.AutomaticTopupSettings, error)
	AdminDisableAutomaticTopup(context.Context, *purserpb.AdminDisableAutomaticTopupRequest) (*purserpb.AutomaticTopupSettings, error)
	AdminResolveAutomaticTopup(context.Context, *purserpb.AdminResolveAutomaticTopupRequest) (*purserpb.AdminResolveAutomaticTopupResponse, error)
	AdminAssignTier(ctx context.Context, req *purserpb.AdminAssignTierRequest) (*purserpb.AdminAssignTierResponse, error)
	AdminSetBillingGrant(ctx context.Context, req *purserpb.AdminSetBillingGrantRequest) (*purserpb.AdminBillingGrantResponse, error)
	AdminGetBillingGrant(ctx context.Context, tenantID string) (*purserpb.AdminBillingGrantResponse, error)
	AdminRevokeBillingGrant(ctx context.Context, tenantID, reason, recoveryTier string) (*purserpb.AdminBillingGrantResponse, error)
	AdminRecordInvoicePayment(ctx context.Context, req *purserpb.AdminRecordInvoicePaymentRequest) (*purserpb.AdminRecordInvoicePaymentResponse, error)
}

func runBillingTiers(ctx context.Context, w io.Writer, p adminBillingClient, jwt string, outputJSON bool) error {
	cctx, cancel := adminRPCContext(ctx, jwt)
	defer cancel()
	resp, err := p.GetBillingTiers(cctx, false, nil)
	if err != nil {
		return err
	}
	if outputJSON {
		return writeProtoJSON(w, resp)
	}
	ux.Heading(w, fmt.Sprintf("Billing tiers (%d)", len(resp.Tiers)))
	for _, t := range resp.Tiers {
		defaults := ""
		if t.IsDefaultPrepaid {
			defaults = " [default-prepaid]"
		}
		if t.IsDefaultPostpaid {
			defaults = " [default-postpaid]"
		}
		_, _ = fmt.Fprintf(w, "  %s (level=%d) %s - %s%.2f/mo%s\n",
			t.TierName, t.TierLevel, t.DisplayName, t.Currency, t.BasePrice, defaults)
	}
	return nil
}

func runBillingInitPostpaid(ctx context.Context, w io.Writer, p adminBillingClient, jwt, tenantID string, outputJSON bool) error {
	cctx, cancel := adminRPCContextTimeout(ctx, jwt, 30*time.Second)
	defer cancel()
	resp, err := p.InitializePostpaidAccount(cctx, tenantID)
	if err != nil {
		return err
	}
	if outputJSON {
		return writeProtoJSON(w, resp)
	}
	ux.Success(w, "Initialized postpaid account")
	_, _ = fmt.Fprintf(w, "  Subscription: %s\n", resp.SubscriptionId)
	_, _ = fmt.Fprintf(w, "  Tier level:   %d\n", resp.TierLevel)
	_, _ = fmt.Fprintf(w, "  Primary cluster: %s\n", resp.PrimaryClusterId)
	if len(resp.EligibleClusterIds) > 0 {
		_, _ = fmt.Fprintf(w, "  Eligible clusters: %s\n", strings.Join(resp.EligibleClusterIds, ", "))
	}
	return nil
}

func runBillingPromote(ctx context.Context, w io.Writer, p adminBillingClient, jwt, tenantID string, outputJSON bool) error {
	cctx, cancel := adminRPCContextTimeout(ctx, jwt, 30*time.Second)
	defer cancel()
	resp, err := p.PromoteToPaid(cctx, tenantID, "")
	if err != nil {
		return err
	}
	if outputJSON {
		return writeProtoJSON(w, resp)
	}
	ux.Success(w, "Promoted to postpaid billing")
	_, _ = fmt.Fprintf(w, "  Subscription: %s\n", resp.SubscriptionId)
	_, _ = fmt.Fprintf(w, "  Billing model: %s\n", resp.NewBillingModel)
	_, _ = fmt.Fprintf(w, "  Credit balance: %d cents\n", resp.CreditBalanceCents)
	_, _ = fmt.Fprintf(w, "  Tier level: %d\n", resp.TierLevel)
	_, _ = fmt.Fprintf(w, "  Primary cluster: %s\n", resp.PrimaryClusterId)
	if len(resp.EligibleClusterIds) > 0 {
		_, _ = fmt.Fprintf(w, "  Eligible clusters: %s\n", strings.Join(resp.EligibleClusterIds, ", "))
	}
	return nil
}

func runBillingSetClusterPricing(ctx context.Context, w io.Writer, p adminBillingClient, jwt, clusterID string, req *purserpb.SetClusterPricingRequest, outputJSON bool) error {
	cctx, cancel := adminRPCContext(ctx, jwt)
	defer cancel()
	// One attempt: a re-sent edit whose first reply was lost could land after a
	// newer edit and put the older pricing back.
	resp, err := p.SetClusterPricing(clients.WithSingleAttempt(cctx), req)
	if err != nil {
		switch status.Code(err) {
		case codes.Unavailable, codes.DeadlineExceeded, codes.Canceled, codes.Unknown:
			return fmt.Errorf("the pricing change for %s may have been saved, but Purser did not confirm it; run `frameworks cluster diagnose cluster-pricing` or read the pricing back before retrying: %w", clusterID, err)
		}
		return err
	}
	if outputJSON {
		return writeProtoJSON(w, resp)
	}
	ux.Success(w, fmt.Sprintf("Set cluster pricing for %s (model=%s)", clusterID, resp.PricingModel))
	return nil
}

func newAdminBillingTiersCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "tiers", Short: "List billing tiers", RunE: func(cmd *cobra.Command, args []string) error {
		p, ctxCfg, cleanup, err := purserGRPCClientFromContext(cmd.Context())
		if err != nil {
			return err
		}
		defer cleanup()
		defer func() { _ = p.Close() }()
		return runBillingTiers(cmd.Context(), cmd.OutOrStdout(), p, ctxCfg.Auth.JWT, output == "json")
	}}
	return cmd
}

func newAdminBillingInitPostpaidCmd() *cobra.Command {
	var tenantID string
	cmd := &cobra.Command{Use: "init-postpaid", Short: "Initialize postpaid billing for a tenant", RunE: func(cmd *cobra.Command, args []string) error {
		if strings.TrimSpace(tenantID) == "" {
			return fmt.Errorf("--tenant-id is required")
		}
		if err := validateUUID(tenantID); err != nil {
			return fmt.Errorf("--tenant-id: %w", err)
		}
		p, ctxCfg, cleanup, err := purserGRPCClientFromContext(cmd.Context())
		if err != nil {
			return err
		}
		defer cleanup()
		defer func() { _ = p.Close() }()
		return runBillingInitPostpaid(cmd.Context(), cmd.OutOrStdout(), p, ctxCfg.Auth.JWT, tenantID, output == "json")
	}}
	cmd.Flags().StringVar(&tenantID, "tenant-id", "", "tenant id (required)")
	return cmd
}

func newAdminBillingPromoteCmd() *cobra.Command {
	var tenantID string
	cmd := &cobra.Command{Use: "promote", Short: "Promote tenant from prepaid to postpaid billing", RunE: func(cmd *cobra.Command, args []string) error {
		if strings.TrimSpace(tenantID) == "" {
			return fmt.Errorf("--tenant-id is required")
		}
		if err := validateUUID(tenantID); err != nil {
			return fmt.Errorf("--tenant-id: %w", err)
		}
		p, ctxCfg, cleanup, err := purserGRPCClientFromContext(cmd.Context())
		if err != nil {
			return err
		}
		defer cleanup()
		defer func() { _ = p.Close() }()
		return runBillingPromote(cmd.Context(), cmd.OutOrStdout(), p, ctxCfg.Auth.JWT, tenantID, output == "json")
	}}
	cmd.Flags().StringVar(&tenantID, "tenant-id", "", "tenant id (required)")
	return cmd
}

func newAdminBillingSetClusterPricingCmd() *cobra.Command {
	var clusterID string
	var pricingModel string
	var requiredTierLevel int
	var allowFreeTier bool
	var defaultQuotas string
	cmd := &cobra.Command{Use: "set-cluster-pricing", Short: "Set or update pricing config for a cluster", RunE: func(cmd *cobra.Command, args []string) error {
		if strings.TrimSpace(clusterID) == "" {
			return fmt.Errorf("--cluster-id is required")
		}
		if strings.TrimSpace(pricingModel) == "" {
			return fmt.Errorf("--pricing-model is required")
		}
		validModels := map[string]bool{"free_unmetered": true, "metered": true, "monthly": true, "tier_inherit": true, "custom": true}
		if !validModels[pricingModel] {
			return fmt.Errorf("--pricing-model must be one of: free_unmetered, metered, monthly, tier_inherit, custom")
		}

		p, ctxCfg, cleanup, err := purserGRPCClientFromContext(cmd.Context())
		if err != nil {
			return err
		}
		defer cleanup()
		defer func() { _ = p.Close() }()

		req := &purserpb.SetClusterPricingRequest{
			ClusterId:    clusterID,
			PricingModel: pricingModel,
		}
		if cmd.Flags().Changed("required-tier-level") {
			v := int32(requiredTierLevel)
			req.RequiredTierLevel = &v
		}
		if cmd.Flags().Changed("allow-free-tier") {
			req.AllowFreeTier = &allowFreeTier
		}
		if defaultQuotas != "" {
			quotas, parseErr := parseStructJSON(defaultQuotas)
			if parseErr != nil {
				return fmt.Errorf("--default-quotas: %w", parseErr)
			}
			req.DefaultQuotas = quotas
		}

		return runBillingSetClusterPricing(cmd.Context(), cmd.OutOrStdout(), p, ctxCfg.Auth.JWT, clusterID, req, output == "json")
	}}
	cmd.Flags().StringVar(&clusterID, "cluster-id", "", "cluster id (required)")
	cmd.Flags().StringVar(&pricingModel, "pricing-model", "", "pricing model: free_unmetered|metered|monthly|tier_inherit|custom (required)")
	cmd.Flags().IntVar(&requiredTierLevel, "required-tier-level", 0, "minimum tier level (0-5)")
	cmd.Flags().BoolVar(&allowFreeTier, "allow-free-tier", false, "allow free-tier tenants to access this cluster")
	cmd.Flags().StringVar(&defaultQuotas, "default-quotas", "", `default quotas as JSON (e.g. '{"max_streams":5,"max_viewers":500}')`)
	return cmd
}

// === User Admin Commands ===

func newAdminUsersCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "users", Short: "Manage users"}
	cmd.AddCommand(newAdminUsersCreateCmd(), newAdminUsersActiveCmd(false), newAdminUsersActiveCmd(true))
	return cmd
}

// adminUsersClient is the narrow Commodore surface the users commands use.
type adminUsersClient interface {
	CreateUserInTenant(ctx context.Context, req *commodorepb.CreateUserInTenantRequest) (*commodorepb.CreateUserInTenantResponse, error)
}

func runUserCreate(ctx context.Context, w io.Writer, cli adminUsersClient, jwt, tenantID string, req *commodorepb.CreateUserInTenantRequest, outputJSON bool) error {
	cctx, cancel := adminRPCContext(ctx, jwt)
	defer cancel()
	resp, err := cli.CreateUserInTenant(cctx, req)
	if err != nil {
		return err
	}
	if outputJSON {
		return writeProtoJSON(w, resp)
	}
	ux.Result(w, []ux.ResultField{
		{Key: "email", OK: true, Detail: resp.User.GetEmail()},
		{Key: "user id", OK: true, Detail: resp.User.GetId()},
		{Key: "tenant", OK: true, Detail: tenantID},
		{Key: "role", OK: true, Detail: resp.User.GetRole()},
	})
	ux.PrintNextSteps(w, []ux.NextStep{
		{Cmd: fmt.Sprintf("frameworks login --email %s", resp.User.GetEmail()), Why: "Log in with the new account."},
	})
	return nil
}

func newAdminUsersCreateCmd() *cobra.Command {
	var tenantID string
	var email string
	var password string
	var passwordStdin bool
	var firstName string
	var lastName string
	var role string
	cmd := &cobra.Command{
		Use:   "create",
		Short: "Create a user in an existing tenant",
		Long: `Create a user in an existing tenant.

Tenant-id defaults to the active context's SystemTenantID (populated by a
successful 'cluster provision'). Pass --tenant-id to target a different
tenant.

Password input methods, in precedence order:
  1. --password <plaintext>      (leaks into shell history — avoid)
  2. --password-stdin            (read from stdin; good for CI)
  3. interactive prompt          (hidden echo; default when run at a TTY)`,
		RunE: func(cmd *cobra.Command, args []string) error {
			out := cmd.OutOrStdout()

			if strings.TrimSpace(tenantID) == "" {
				tenantID = tenantIDFromContext()
				if tenantID != "" {
					ux.ContextNotice(out, "tenant", tenantID)
				}
			}
			if strings.TrimSpace(tenantID) == "" {
				return fmt.Errorf("--tenant-id is required (no SystemTenantID in context; run 'cluster provision' first or pass --tenant-id)")
			}
			if err := validateUUID(tenantID); err != nil {
				return fmt.Errorf("--tenant-id: %w", err)
			}
			if strings.TrimSpace(email) == "" {
				return fmt.Errorf("--email is required")
			}
			allowedRoles := map[string]bool{"owner": true, "member": true}
			if !allowedRoles[role] {
				return fmt.Errorf("--role must be 'owner' or 'member', got %q", role)
			}

			resolvedPW, err := resolveUserPassword(password, passwordStdin)
			if err != nil {
				return err
			}

			cli, ctxCfg, cleanup, err := commodoreGRPCClientFromContext(cmd.Context())
			if err != nil {
				return err
			}
			defer cleanup()
			defer func() { _ = cli.Close() }()

			req := &commodorepb.CreateUserInTenantRequest{
				TenantId:  tenantID,
				Email:     email,
				Password:  resolvedPW,
				FirstName: firstName,
				LastName:  lastName,
				Role:      role,
			}
			return runUserCreate(cmd.Context(), out, cli, ctxCfg.Auth.JWT, tenantID, req, output == "json")
		},
	}
	cmd.Flags().StringVar(&tenantID, "tenant-id", "", "existing tenant UUID (defaults to active context's SystemTenantID)")
	cmd.Flags().StringVar(&email, "email", "", "user email address (required)")
	cmd.Flags().StringVar(&password, "password", "", "user password (plaintext; prefer --password-stdin)")
	cmd.Flags().BoolVar(&passwordStdin, "password-stdin", false, "read user password from stdin")
	cmd.Flags().StringVar(&firstName, "first-name", "", "first name")
	cmd.Flags().StringVar(&lastName, "last-name", "", "last name")
	cmd.Flags().StringVar(&role, "role", "owner", "user role: owner|member")
	return cmd
}

// tenantIDFromContext returns the active context's SystemTenantID, or "".
// Safe to call without any context configured (returns "").
func tenantIDFromContext() string {
	cfg, err := fwcfg.Load()
	if err != nil {
		return ""
	}
	active, mErr := fwcfg.MaybeActiveContext(fwcfg.GetRuntimeOverrides(), fwcfg.OSEnv{}, cfg)
	if mErr != nil {
		return ""
	}
	return active.SystemTenantID
}

// clusterIDFromContext returns the active context's ClusterID, or "".
func clusterIDFromContext() string {
	cfg, err := fwcfg.Load()
	if err != nil {
		return ""
	}
	active, mErr := fwcfg.MaybeActiveContext(fwcfg.GetRuntimeOverrides(), fwcfg.OSEnv{}, cfg)
	if mErr != nil {
		return ""
	}
	return active.ClusterID
}

// resolveUserPassword picks the password source in the documented precedence:
// --password flag > --password-stdin > interactive prompt on a TTY.
func resolveUserPassword(passwordFlag string, fromStdin bool) (string, error) {
	if passwordFlag != "" {
		return passwordFlag, nil
	}
	if fromStdin {
		data, err := readAllStdin()
		if err != nil {
			return "", fmt.Errorf("read password from stdin: %w", err)
		}
		pw := strings.TrimRight(strings.TrimRight(data, "\n"), "\r")
		if pw == "" {
			return "", fmt.Errorf("--password-stdin received empty input")
		}
		return pw, nil
	}
	if !term.IsTerminal(int(os.Stdin.Fd())) {
		return "", fmt.Errorf("no password provided (use --password, --password-stdin, or run at a TTY for interactive prompt)")
	}
	fmt.Fprint(os.Stderr, "Password: ")
	b, err := term.ReadPassword(int(os.Stdin.Fd()))
	fmt.Fprintln(os.Stderr)
	if err != nil {
		return "", fmt.Errorf("read password: %w", err)
	}
	if len(b) == 0 {
		return "", fmt.Errorf("empty password")
	}
	return string(b), nil
}

func readAllStdin() (string, error) {
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 1024), 1024*1024)
	if scanner.Scan() {
		return scanner.Text(), nil
	}
	return "", scanner.Err()
}

// adminArtifactMigrator is the narrow Foghorn-federation surface the
// migrate-artifacts command uses. The generated FoghornFederationClient
// (returned by foghornfed.For(fh).Federation()) satisfies it structurally.
type adminArtifactMigrator interface {
	MigrateArtifactMetadata(ctx context.Context, in *foghornfederationpb.MigrateArtifactMetadataRequest, opts ...grpc.CallOption) (*foghornfederationpb.MigrateArtifactMetadataResponse, error)
}

func runMigrateArtifacts(ctx context.Context, w io.Writer, fed adminArtifactMigrator, jwt string, req *foghornfederationpb.MigrateArtifactMetadataRequest, outputJSON bool) error {
	cctx, cancel := adminRPCContextTimeout(ctx, jwt, artifactMigrationRPCTimeout)
	defer cancel()
	resp, err := fed.MigrateArtifactMetadata(cctx, req)
	if err != nil {
		return fmt.Errorf("migrate artifacts: %w", err)
	}
	if resp.Error != "" {
		return fmt.Errorf("migration error: %s", resp.Error)
	}
	if outputJSON {
		return writeProtoJSON(w, resp)
	}
	ux.Success(w, "Artifact metadata migration complete")
	ux.Result(w, []ux.ResultField{
		{Key: "migrated", OK: true, Detail: fmt.Sprintf("%d", resp.MigratedCount)},
		{Key: "already existed", OK: true, Detail: fmt.Sprintf("%d", resp.AlreadyExists)},
	})
	return nil
}

func newAdminClustersMigrateArtifactsCmd() *cobra.Command {
	var tenantID string
	var fromCluster string
	cmd := &cobra.Command{Use: "migrate-artifacts", Short: "Migrate artifact metadata from a source cluster", RunE: func(cmd *cobra.Command, args []string) error {
		if strings.TrimSpace(tenantID) == "" {
			return fmt.Errorf("--tenant-id is required")
		}
		if strings.TrimSpace(fromCluster) == "" {
			return fmt.Errorf("--from-cluster is required")
		}

		fh, ctxCfg, cleanup, err := foghornGRPCClientFromContext(cmd.Context())
		if err != nil {
			return err
		}
		defer cleanup()
		defer func() { _ = fh.Close() }()

		req := &foghornfederationpb.MigrateArtifactMetadataRequest{
			TenantId:        tenantID,
			SourceClusterId: fromCluster,
		}
		return runMigrateArtifacts(cmd.Context(), cmd.OutOrStdout(), foghornfed.For(fh).Federation(), ctxCfg.Auth.JWT, req, output == "json")
	}}
	cmd.Flags().StringVar(&tenantID, "tenant-id", "", "tenant id (required)")
	cmd.Flags().StringVar(&fromCluster, "from-cluster", "", "source cluster id to migrate artifacts from (required)")
	return cmd
}
