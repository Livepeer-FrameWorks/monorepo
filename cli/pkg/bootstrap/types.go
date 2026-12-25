// Package bootstrap defines the desired-state schema for cluster bootstrap. It carries
// three distinct top-level types (Derived, Overlay, Rendered) so the type system enforces
// the layer boundary: Derived is what the manifest produces, Overlay is the GitOps
// addition, Rendered is the resolved-secrets output handed to service bootstrap
// subcommands.
//
// See docs/architecture/bootstrap-desired-state.md for the canonical schema, ownership
// boundaries, and merge precedence.
package bootstrap

import "github.com/Livepeer-FrameWorks/monorepo/pkg/billing"

// The rendered file carries no schema-version field. The Purser/Commodore/QM
// binary that consumes a rendered file ships with the YAML decoder using
// KnownFields(true), so any field it doesn't recognize fails parse. The binary
// version is effectively the schema version. If a real on-the-wire break shows
// up later, we add a `schema:` integer at that moment — not preemptively.

// SecretRef is a deferred secret value carried in Derived and Overlay. The CLI resolves
// SecretRef into plaintext at render time; Rendered files carry plaintext under mode
// 0600 and are removed after the bootstrap subcommand consumes them.
//
// Exactly one of SOPS+Key, Env, File, or Flag must be set. Validation fails any other
// shape.
type SecretRef struct {
	// SOPS path (relative to the gitops repo root or absolute) to a SOPS-encrypted
	// env or yaml file. Key is the field within the decrypted file.
	SOPS string `yaml:"sops,omitempty" json:"sops,omitempty"`
	Key  string `yaml:"key,omitempty"  json:"key,omitempty"`

	// Env names an environment variable read at render time.
	Env string `yaml:"env,omitempty" json:"env,omitempty"`

	// File is a local-filesystem path read at render time. Mode 0400 expected.
	File string `yaml:"file,omitempty" json:"file,omitempty"`

	// Flag names a CLI flag whose value is read at render time (e.g.
	// "bootstrap-admin-password").
	Flag string `yaml:"flag,omitempty" json:"flag,omitempty"`
}

// IsZero reports whether the ref is unset.
func (s SecretRef) IsZero() bool {
	return s == SecretRef{}
}

// === Quartermaster section types (shared shape across layers) ===

// SystemTenantAlias is the canonical alias for the platform/system tenant. It is
// embedded in every Derived/Rendered file's Quartermaster.SystemTenant.Alias.
const SystemTenantAlias = "frameworks"

// MaxAliasLen bounds the alias length so persisted alias→UUID storage and ref
// strings stay readable. Aliases are operator-visible identifiers, not free text.
const MaxAliasLen = 64

// Tenant is a Quartermaster-owned tenant identity carried in the bootstrap file. The
// rendered file does NOT carry the DB UUID — Quartermaster generates UUIDs at apply
// time. Tenants are referenced through the file by Alias, which is the stable key.
//
// Consumer obligation: `quartermaster bootstrap` must persist the alias → UUID
// mapping in QM-owned storage (e.g. `quartermaster.bootstrap_tenant_aliases`) so
// re-runs find the same tenant by alias. Without that, bootstrap is non-idempotent.
type Tenant struct {
	Alias          string `yaml:"alias"`
	Name           string `yaml:"name"`
	DeploymentTier string `yaml:"deployment_tier,omitempty"`
	PrimaryColor   string `yaml:"primary_color,omitempty"`
	SecondaryColor string `yaml:"secondary_color,omitempty"`
}

// Cluster is a Quartermaster-owned infrastructure cluster. Stable keys: ID,
// OwnerTenant (as a ref), Mesh.CIDR (when the cluster already exists).
type Cluster struct {
	ID                 string    `yaml:"id"`
	Name               string    `yaml:"name"`
	Type               string    `yaml:"type"` // "central" | "edge"
	Region             string    `yaml:"region,omitempty"`
	OwnerTenant        TenantRef `yaml:"owner_tenant"`
	IsDefault          bool      `yaml:"is_default,omitempty"`
	IsPlatformOfficial bool      `yaml:"is_platform_official,omitempty"`
	PublicTopology     bool      `yaml:"public_topology,omitempty"`
	// AllowPrivatePullSources is the owner's permission to use the cluster's
	// network for private pull sources (typical for self-hosted edges in a
	// LAN/VPC). pullsource.PrivateSourceAllowed decides who it covers; on a
	// platform-official cluster that is only its owner.
	AllowPrivatePullSources bool        `yaml:"allow_private_pull_sources,omitempty"`
	BaseURL                 string      `yaml:"base_url,omitempty"`
	Mesh                    ClusterMesh `yaml:"mesh"`

	// Cell membership + class + control assignment. See ClusterConfig in
	// cli/pkg/inventory/types.go for field-level docs.
	Cell                 string   `yaml:"cell,omitempty"`
	Class                string   `yaml:"class,omitempty"`
	ControlCell          string   `yaml:"control_cell,omitempty"`
	EligibleServingCells []string `yaml:"eligible_serving_cells,omitempty"`

	// S3 storage backend. Credentials stay in per-cluster env_files; the
	// bucket + endpoint + region + prefix tuple lands on the cluster row.
	S3Bucket   string `yaml:"s3_bucket,omitempty"`
	S3Endpoint string `yaml:"s3_endpoint,omitempty"`
	S3Region   string `yaml:"s3_region,omitempty"`
	S3Prefix   string `yaml:"s3_prefix,omitempty"`

	// Override = true on an Overlay item replaces the manifest-derived entry with
	// the same ID. Ignored on Derived and Rendered.
	Override bool `yaml:"override,omitempty"`
}

type ClusterMesh struct {
	CIDR       string `yaml:"cidr"`
	ListenPort int    `yaml:"listen_port"`
}

// Node is a Quartermaster-owned infrastructure node. Stable keys: ID, ClusterID,
// ExternalIP, WireGuard.IP.
type Node struct {
	ID         string        `yaml:"id"`
	ClusterID  string        `yaml:"cluster_id"`
	Type       string        `yaml:"type"` // "core" | "edge"
	ExternalIP string        `yaml:"external_ip"`
	WireGuard  NodeWireGuard `yaml:"wireguard"`
}

type NodeWireGuard struct {
	IP        string `yaml:"ip"`
	PublicKey string `yaml:"public_key"`
	Port      int    `yaml:"port,omitempty"`
}

// Mesh is the per-cluster mesh configuration (separate from per-node WireGuard
// identities). Stable on CIDR.
type Mesh struct {
	CIDR            string `yaml:"cidr"`
	ListenPort      int    `yaml:"listen_port,omitempty"`
	ManageHostsFile bool   `yaml:"manage_hosts_file,omitempty"`
}

// TLSBundle is a Quartermaster-owned ingress TLS bundle. Stable key: ID.
type TLSBundle struct {
	ID        string   `yaml:"id"`
	ClusterID string   `yaml:"cluster_id"`
	Domains   []string `yaml:"domains"`
	Issuer    string   `yaml:"issuer,omitempty"`
	Email     string   `yaml:"email,omitempty"`
}

// IngressSite is a Quartermaster-owned ingress site. Stable key: ID.
type IngressSite struct {
	ID          string          `yaml:"id"`
	ClusterID   string          `yaml:"cluster_id"`
	NodeID      string          `yaml:"node_id"`
	Domains     []string        `yaml:"domains"`
	TLSBundleID string          `yaml:"tls_bundle_id"`
	Kind        string          `yaml:"kind"` // "http" | "tcp" | …
	Upstream    IngressUpstream `yaml:"upstream"`
}

type IngressUpstream struct {
	Host string `yaml:"host"`
	Port int    `yaml:"port"`
}

// IngressSection groups TLS bundles and sites under quartermaster.ingress.
type IngressSection struct {
	TLSBundles []TLSBundle   `yaml:"tls_bundles,omitempty"`
	Sites      []IngressSite `yaml:"sites,omitempty"`
}

// ServiceRegistryEntry is a Quartermaster-owned service registry record. Stable key:
// (ServiceName, NodeID).
//
// Metadata is always rendered authoritatively from the manifest (or per-service
// derivation, see render.go's deriveServiceMetadata). The bootstrap reconciler
// writes it as-is and must not enrich it from on-host state. If a service needs
// values that are only available at apply time, model them as SecretRef-backed
// fields in this schema, not as silent runtime reads inside the reconciler.
type ServiceRegistryEntry struct {
	ServiceName    string            `yaml:"service_name"`
	Type           string            `yaml:"type"`
	Protocol       string            `yaml:"protocol,omitempty"` // "http" | "grpc" | "tcp" | "kafka"
	ClusterID      string            `yaml:"cluster_id"`
	NodeID         string            `yaml:"node_id"`
	Port           int               `yaml:"port"`
	HealthEndpoint string            `yaml:"health_endpoint,omitempty"`
	Metadata       map[string]string `yaml:"metadata,omitempty"`
}

// SystemTenantClusterAccess controls the post-cluster reconcile that subscribes the
// system tenant to default and platform-official clusters. Reconciled inside
// quartermaster bootstrap after clusters exist.
type SystemTenantClusterAccess struct {
	DefaultClusters          bool `yaml:"default_clusters"`
	PlatformOfficialClusters bool `yaml:"platform_official_clusters"`
}

// QuartermasterSection is the shape of the quartermaster: top-level key. Identical
// shape across Derived, Overlay, and Rendered — Quartermaster carries no secret values
// in the bootstrap path.
type QuartermasterSection struct {
	RegistryScope             *ServiceRegistryScope      `yaml:"registry_scope,omitempty"`
	SystemTenant              *Tenant                    `yaml:"system_tenant,omitempty"`
	Tenants                   []Tenant                   `yaml:"tenants,omitempty"`
	Clusters                  []Cluster                  `yaml:"clusters,omitempty"`
	Nodes                     []Node                     `yaml:"nodes,omitempty"`
	Mesh                      *Mesh                      `yaml:"mesh,omitempty"`
	Ingress                   IngressSection             `yaml:"ingress,omitempty"`
	ServiceRegistry           []ServiceRegistryEntry     `yaml:"service_registry,omitempty"`
	SystemTenantClusterAccess *SystemTenantClusterAccess `yaml:"system_tenant_cluster_access,omitempty"`
}

// === Purser section types ===

// ClusterPricing is a Purser-owned per-cluster pricing record. Stable key: ClusterID.
// Override = true on an overlay entry replaces the derived/earlier entry with the same
// ClusterID. Without Override, a same-ClusterID overlay entry is a configuration error.
type ClusterPricing struct {
	ClusterID         string         `yaml:"cluster_id"`
	PricingModel      string         `yaml:"pricing_model"`
	RequiredTierLevel *int32         `yaml:"required_tier_level,omitempty"`
	AllowFreeTier     *bool          `yaml:"allow_free_tier,omitempty"`
	BasePrice         string         `yaml:"base_price,omitempty"`
	Currency          string         `yaml:"currency,omitempty"`
	MeteredRates      map[string]any `yaml:"metered_rates,omitempty"`
	DefaultQuotas     map[string]any `yaml:"default_quotas,omitempty"`
	Override          bool           `yaml:"override,omitempty"`
}

// BillingTier is a Purser-owned tier definition. The Purser binary embeds the
// canonical catalog at compile time; this slot is the overlay surface for adding
// new tiers or overriding fields on built-in tiers. Stable key: ID.
type BillingTier struct {
	ID               string   `yaml:"id"`
	DisplayName      string   `yaml:"display_name,omitempty"`
	TierLevel        int32    `yaml:"tier_level,omitempty"`
	BasePriceMonthly string   `yaml:"base_price_monthly,omitempty"`
	Currency         string   `yaml:"currency,omitempty"`
	Features         []string `yaml:"features,omitempty"`
	// Entitlements are non-billing grants (e.g. recording_retention_days).
	Entitlements map[string]any `yaml:"entitlements,omitempty"`
	// PricingRules wholly replace the embedded tier's rules when present on an
	// overlay entry — there is no per-rule merge.
	PricingRules []OverlayPricingRule `yaml:"pricing_rules,omitempty"`
	// Override = true on an overlay entry merges field-by-field over the embedded
	// catalog's tier with the same ID. Without Override, an ID collision with the
	// embedded catalog is a configuration error.
	Override bool `yaml:"override,omitempty"`
}

// OverlayPricingRule is the operator-overlay representation of a pricing rule.
// Mirrors api_billing/internal/bootstrap.CatalogPricingRule; kept here as a
// separate type so the CLI doesn't depend on the Purser package.
type OverlayPricingRule struct {
	Meter            string         `yaml:"meter"`
	Model            string         `yaml:"model"`
	Currency         string         `yaml:"currency,omitempty"`
	IncludedQuantity float64        `yaml:"included_quantity,omitempty"`
	UnitPrice        string         `yaml:"unit_price"`
	Config           map[string]any `yaml:"config,omitempty"`
}

// CustomerBilling is a Purser-owned tenant-to-tier billing/subscription record.
// Tenant references the QM tenant by alias; Purser bootstrap resolves the alias to a
// UUID via QM's persisted alias mapping at apply time. Stable key: Tenant ref.
type CustomerBilling struct {
	Tenant               TenantRef                  `yaml:"tenant"`
	Model                string                     `yaml:"model"` // "prepaid" | "postpaid"
	Tier                 string                     `yaml:"tier"`
	ClusterAccess        string                     `yaml:"cluster_access,omitempty"` // "derived"
	EntitlementOverrides map[string]any             `yaml:"entitlement_overrides,omitempty"`
	OperatorGrant        *billing.OperatorGrantSpec `yaml:"operator_grant,omitempty"`
}

// PurserSection is the shape of the purser: top-level key. Identical across layers —
// Purser bootstrap carries no secret values.
//
// BillingTiers carries the layer-4 (overlay) catalog entries: tiers added by GitOps,
// or field-level overrides against the binary-embedded catalog. The embedded catalog
// (layer 2, owned by Purser) is the baseline; this slot is the operator's surface for
// tweaking it without modifying the binary.
type PurserSection struct {
	BillingTiers    []BillingTier     `yaml:"billing_tiers,omitempty"`
	ClusterPricing  []ClusterPricing  `yaml:"cluster_pricing,omitempty"`
	CustomerBilling []CustomerBilling `yaml:"customer_billing,omitempty"`
}

// === Commodore section — operator-owned platform fixtures ===

// CommodoreSection carries declarative state for resources Commodore owns at
// bootstrap time.
type CommodoreSection struct {
	PullStreams       []PullStream       `yaml:"pull_streams,omitempty"`
	MistNativeStreams []MistNativeStream `yaml:"mist_native_streams,omitempty"`
}

// PullStream is an operator-owned pull-input stream provisioned at bootstrap.
// Stable key: PlaybackID (chosen by the operator, surfaced into website config).
//
// Consumer obligation: `commodore bootstrap` must persist (playback_id, tenant_ref)
// → real stream UUID so re-runs find the same row by playback_id. Without that,
// bootstrap is non-idempotent.
type PullStream struct {
	PlaybackID  string    `yaml:"playback_id"`
	OwnerTenant TenantRef `yaml:"owner_tenant"`
	Title       string    `yaml:"title"`
	Description string    `yaml:"description,omitempty"`

	// SourceURI is the upstream URL Mist pulls from. May embed credentials in-URI
	// for RTSP basic-auth; SecretRef is supported via SourceURIRef for cleaner
	// rotation. Exactly one of SourceURI / SourceURIRef must be set.
	SourceURI    string    `yaml:"source_uri,omitempty"`
	SourceURIRef SecretRef `yaml:"source_uri_ref,omitempty"`

	Enabled bool `yaml:"enabled"`

	// SourceLocation restricts where the source may be reached. Absent ⇒ any
	// media (edge) cluster for public sources; private-class sources must list
	// clusters that allow the stream's tenant private sources.
	SourceLocation *SourceLocation `yaml:"source_location,omitempty"`

	// LegacyAllowedClusterIDs captures the retired allowed_cluster_ids key so
	// render can reject it with a message naming source_location instead of a
	// generic unknown-field parse error.
	LegacyAllowedClusterIDs []string `yaml:"allowed_cluster_ids,omitempty"`

	// Override = true on an Overlay item replaces the manifest-derived entry
	// with the same PlaybackID. Ignored on Derived and Rendered.
	Override bool `yaml:"override,omitempty"`
}

// SourceLocation is the manifest form of a stream's source location. Clusters
// are manifest cluster keys; Nodes and AvoidNodes are manifest host keys, which
// are the node IDs Quartermaster registers. Every listed node must belong to a
// listed cluster.
type SourceLocation struct {
	Clusters   []string `yaml:"clusters,omitempty"`
	Nodes      []string `yaml:"nodes,omitempty"`
	AvoidNodes []string `yaml:"avoid_nodes,omitempty"`
}

// SourceLocationRendered is the source location consumed by `commodore
// bootstrap`, which writes it as the stream's own ingest placement rules:
// one allow alternative per cluster (restricted to NodeIDs when present) and
// one deny selector for AvoidNodeIDs.
type SourceLocationRendered struct {
	Clusters     []SourceLocationClusterRendered `yaml:"clusters"`
	AvoidNodeIDs []string                        `yaml:"avoid_node_ids,omitempty"`
}

// SourceLocationClusterRendered is one allowed cluster; empty NodeIDs allows
// every node of the cluster.
type SourceLocationClusterRendered struct {
	ClusterID string   `yaml:"cluster_id"`
	NodeIDs   []string `yaml:"node_ids,omitempty"`
}

// PullStreamRendered is the resolved-secrets shape consumed by `commodore bootstrap`.
type PullStreamRendered struct {
	PlaybackID     string                  `yaml:"playback_id"`
	OwnerTenant    TenantRef               `yaml:"owner_tenant"`
	Title          string                  `yaml:"title"`
	Description    string                  `yaml:"description,omitempty"`
	SourceURI      string                  `yaml:"source_uri"`
	Enabled        bool                    `yaml:"enabled"`
	SourceLocation *SourceLocationRendered `yaml:"source_location,omitempty"`
}

// MistNativeStream is an operator-owned stream whose Mist `source` is a
// literal value (e.g. ts-exec:ffmpeg ...) and which Mist generates itself
// rather than pulling. Foghorn elects an eligible edge from the one allowed
// source cluster (stable-hash placement, PlacementCount nodes), seeds the
// concrete Mist config with always_on=true, and the Mist controller spawns the
// input immediately.
//
// Stable key: PlaybackID. Reconciler must persist (playback_id, tenant_ref)
// → stream UUID for idempotency across re-runs.
type MistNativeStream struct {
	PlaybackID  string    `yaml:"playback_id"`
	OwnerTenant TenantRef `yaml:"owner_tenant"`
	Title       string    `yaml:"title"`
	Description string    `yaml:"description,omitempty"`

	// Source is the literal Mist source string. SourceKind gates which prefixes
	// are accepted at render: 'exec' requires ts-exec: prefix, 'file' requires
	// file:// or absolute path, 'playlist' requires .pls/.m3u. Mist-native
	// streams of any source_kind are restricted to the operator/system tenant
	// (OwnerTenant must resolve to SystemTenantAlias).
	Source     string `yaml:"source"`
	SourceKind string `yaml:"source_kind"`

	// AlwaysOn keeps the input running on the elected edge regardless of viewer
	// demand. MistServer's controller honors this at config load.
	AlwaysOn bool `yaml:"always_on"`

	// IsRecordingEnabled drives auto-DVR materialization on the elected
	// edge when the stream is admitted.
	IsRecordingEnabled bool `yaml:"is_recording_enabled,omitempty"`

	// Monitoring is the per-stream Skipper monitoring toggle: "" / "inherit"
	// (follow tier, default), "on" (monitor regardless of tier), or "off"
	// (never monitor).
	Monitoring string `yaml:"monitoring,omitempty"`

	// ProcessPolicy is the per-stream MistServer process config (transcodes,
	// thumbnails, sprite, etc.). When set, the reconciler writes it to
	// commodore.stream_processing_config; when empty the stream inherits the
	// tenant override or tier default. Free-form YAML mirroring the JSON
	// MistServer expects so authors don't write JSON-in-YAML strings.
	ProcessPolicy any `yaml:"process_policy,omitempty"`

	// PlacementCount is the number of eligible edges Foghorn pins this stream
	// to per reconciler tick. Default 1 = single elected edge. >1 elects
	// N replicas within the allowed source cluster.
	PlacementCount int `yaml:"placement_count,omitempty"`

	// SourceLocation names the source cluster (and optionally nodes) this
	// stream may run on. mist_native requires exactly one cluster because
	// cross-cluster source election is not implemented.
	SourceLocation *SourceLocation `yaml:"source_location,omitempty"`

	// LegacyAllowedClusterIDs captures the retired allowed_cluster_ids key so
	// render can reject it with a message naming source_location.
	LegacyAllowedClusterIDs []string `yaml:"allowed_cluster_ids,omitempty"`

	// LocalAssets declares files Ansible must place on every eligible edge.
	// Informational at the bootstrap layer — reconciler writes them to
	// stream_mist_sources.local_asset_paths for audit/observability, never
	// validates on-disk state.
	LocalAssets []MistNativeStreamAsset `yaml:"local_assets,omitempty"`

	// Override = true on an Overlay item replaces the manifest-derived entry
	// with the same PlaybackID. Ignored on Derived and Rendered.
	Override bool `yaml:"override,omitempty"`
}

// MistNativeStreamAsset is one declared on-disk file for a Mist-native stream.
type MistNativeStreamAsset struct {
	Path   string `yaml:"path"`
	Sha256 string `yaml:"sha256,omitempty"`
	Note   string `yaml:"note,omitempty"`
}

// MistNativeStreamRendered mirrors MistNativeStream after secrets resolution.
// The parallel shape exists so adding secret-ref fields later does not
// require a separate rendered type.
type MistNativeStreamRendered struct {
	PlaybackID         string                  `yaml:"playback_id"`
	OwnerTenant        TenantRef               `yaml:"owner_tenant"`
	Title              string                  `yaml:"title"`
	Description        string                  `yaml:"description,omitempty"`
	Source             string                  `yaml:"source"`
	SourceKind         string                  `yaml:"source_kind"`
	AlwaysOn           bool                    `yaml:"always_on"`
	IsRecordingEnabled bool                    `yaml:"is_recording_enabled,omitempty"`
	Monitoring         string                  `yaml:"monitoring,omitempty"`
	ProcessPolicy      any                     `yaml:"process_policy,omitempty"`
	PlacementCount     int                     `yaml:"placement_count,omitempty"`
	SourceLocation     *SourceLocationRendered `yaml:"source_location,omitempty"`
	LocalAssets        []MistNativeStreamAsset `yaml:"local_assets,omitempty"`
}

// CommodoreRenderedSection is the post-render counterpart to CommodoreSection.
type CommodoreRenderedSection struct {
	PullStreams       []PullStreamRendered       `yaml:"pull_streams,omitempty"`
	MistNativeStreams []MistNativeStreamRendered `yaml:"mist_native_streams,omitempty"`
}

// === Account types — these differ by layer because they carry secrets ===

// AccountKind distinguishes operator/system accounts (skip Purser by design) from
// customer accounts (full QM+Purser+Commodore coordination).
type AccountKind string

const (
	AccountSystemOperator AccountKind = "system_operator"
	AccountCustomer       AccountKind = "customer"
)

// TenantRef is a path-style reference into the same desired-state document. The
// rendered file never carries DB UUIDs; service bootstrap subcommands resolve refs to
// concrete tenant UUIDs via QM's alias-mapping table at apply time.
//
// Forms:
//   - "quartermaster.system_tenant"             — refers to the system tenant.
//   - "quartermaster.tenants[<alias>]"          — refers to a customer tenant by alias.
type TenantRef struct {
	Ref string `yaml:"ref"`
}

// IsSystem reports whether the ref points at the system tenant.
func (r TenantRef) IsSystem() bool { return r.Ref == "quartermaster.system_tenant" }

// IsZero reports whether the ref is unset.
func (r TenantRef) IsZero() bool { return r.Ref == "" }

// TenantRefSystem returns the canonical ref for the system tenant.
func TenantRefSystem() TenantRef { return TenantRef{Ref: "quartermaster.system_tenant"} }

// TenantRefAlias returns the canonical ref for a customer tenant by alias.
func TenantRefAlias(alias string) TenantRef {
	return TenantRef{Ref: "quartermaster.tenants[" + alias + "]"}
}

// AccountUserCommon is the secret-free portion of a user entry, shared across layers.
type AccountUserCommon struct {
	Email            string `yaml:"email"`
	Role             string `yaml:"role"`
	FirstName        string `yaml:"first_name,omitempty"`
	LastName         string `yaml:"last_name,omitempty"`
	ResetCredentials bool   `yaml:"reset_credentials,omitempty"`
	// PlatformOperator grants platform staff access (RFC 9068 platform_operator
	// role). Secret-free, so it lives in the common (committed) layer.
	PlatformOperator bool `yaml:"platform_operator,omitempty"`
	// Wallet is an Ethereum address (0x + 40 hex) that Commodore links to the
	// user for wallet sign-in. A public address, so it lives in this layer.
	Wallet string `yaml:"wallet,omitempty"`
}

// AccountUserDerived is a user entry as it appears in Derived/Overlay layers, with the
// password as a SecretRef.
type AccountUserDerived struct {
	AccountUserCommon `yaml:",inline"`
	PasswordRef       SecretRef `yaml:"password_ref,omitempty"`
}

// AccountUserRendered is a user entry as it appears in Rendered, with the password
// resolved to plaintext. Rendered files carry plaintext under mode 0600.
type AccountUserRendered struct {
	AccountUserCommon `yaml:",inline"`
	Password          string `yaml:"password,omitempty"`
}

// AccountBilling carries the customer-billing declaration for an account. For
// system_operator accounts, Mode is "none".
type AccountBilling struct {
	Mode          string `yaml:"model,omitempty"` // "none" | "prepaid" | "postpaid"
	Tier          string `yaml:"tier,omitempty"`
	ClusterAccess string `yaml:"cluster_access,omitempty"` // "derived"
}

// IsNone reports whether this account explicitly skips Purser (system_operator).
func (b AccountBilling) IsNone() bool { return b.Mode == "" || b.Mode == "none" }

// AccountDerived is an account entry in the Derived/Overlay layers.
type AccountDerived struct {
	Kind    AccountKind          `yaml:"kind"`
	Tenant  TenantRef            `yaml:"tenant"`
	Users   []AccountUserDerived `yaml:"users,omitempty"`
	Billing AccountBilling       `yaml:"billing,omitempty"`
}

// AccountRendered is an account entry in the Rendered output, with all secrets resolved.
type AccountRendered struct {
	Kind    AccountKind           `yaml:"kind"`
	Tenant  TenantRef             `yaml:"tenant"`
	Users   []AccountUserRendered `yaml:"users,omitempty"`
	Billing AccountBilling        `yaml:"billing,omitempty"`
}

// === Top-level layer types ===

// Derived is the bootstrap state computed by the CLI from the cluster manifest. Secret
// values are kept as SecretRef.
type Derived struct {
	Quartermaster QuartermasterSection `yaml:"quartermaster,omitempty"`
	Purser        PurserSection        `yaml:"purser,omitempty"`
	Commodore     CommodoreSection     `yaml:"commodore,omitempty"`
	Accounts      []AccountDerived     `yaml:"accounts,omitempty"`

	MachineServices []MachineServices `yaml:"machine_services,omitempty"`
}

// Overlay is the hand-authored GitOps overlay layered onto the manifest-derived state.
// Secret values stay as SecretRef. Items marked Override = true replace derived entries
// with the same stable key; otherwise overlay items are additive.
type Overlay struct {
	Quartermaster QuartermasterSection `yaml:"quartermaster,omitempty"`
	Purser        PurserSection        `yaml:"purser,omitempty"`
	Commodore     CommodoreSection     `yaml:"commodore,omitempty"`
	Accounts      []AccountDerived     `yaml:"accounts,omitempty"`
}

// Rendered is the final desired-state document handed to a service bootstrap subcommand.
// All secrets are resolved to plaintext. Render produces this; Validate exercises it;
// service bootstrap subcommands consume it.
type Rendered struct {
	Quartermaster QuartermasterSection     `yaml:"quartermaster,omitempty"`
	Purser        PurserSection            `yaml:"purser,omitempty"`
	Commodore     CommodoreRenderedSection `yaml:"commodore,omitempty"`
	Accounts      []AccountRendered        `yaml:"accounts,omitempty"`

	MachineServices []MachineServices `yaml:"machine_services,omitempty"`
}

// MachineServices names the platform services the manifest runs on one mesh
// machine. Quartermaster owns it, but a Quartermaster release that does not know
// it refuses unknown fields inside quartermaster:, so it is a section of its own.
type MachineServices struct {
	NodeID   string   `yaml:"node_id"`
	Services []string `yaml:"services"`
}

// ServiceRegistryScope is an explicit ownership boundary for a complete manifest.
// Omitted scopes preserve the additive bootstrap contract.
type ServiceRegistryScope struct {
	Owner    string                    `yaml:"owner"`
	Clusters []string                  `yaml:"clusters"`
	Complete bool                      `yaml:"complete"`
	Adopt    []ServiceRegistryAdoption `yaml:"adopt,omitempty"`
}

type ServiceRegistryAdoption struct {
	InstanceID  string `yaml:"instance_id"`
	ServiceName string `yaml:"service_name"`
	ClusterID   string `yaml:"cluster_id"`
	NodeID      string `yaml:"node_id"`
	Protocol    string `yaml:"protocol"`
	Port        int    `yaml:"port"`
}
