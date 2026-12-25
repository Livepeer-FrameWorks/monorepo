package config

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/user"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"frameworks/api_sidecar/internal/appconfig"
	"frameworks/api_sidecar/internal/localauth"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/maintenance"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	commonpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/common"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/pullsource"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/restream"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/servicedefs"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Manager maintains desired vs current MistServer configuration and reconciles them via the Mist API.
type Manager struct {
	mu                      sync.Mutex
	reconcileMu             sync.Mutex
	ackDeliveryMu           sync.Mutex
	mistClient              mistAPI
	logger                  logging.Logger
	lastSeed                *ipcpb.ConfigSeed
	lastAppliedSum          string
	lastSeedReady           bool
	capacityRevisionApplied *uint64
	retryTimer              *time.Timer
	retryAttempt            int
	driftRepairOnce         sync.Once
	lastCaddyHash           string
	caddyActivated          bool
	caddyTLSLoaded          string
	ackSender               ApplySeedSender
	lastAckedSeedVer        uint64
	lastAckedSeedSum        string
	ackRetryTimer           *time.Timer
	ackRetryAttempt         int
	pendingApplyAck         *ipcpb.ControlMessage
	pendingAckSender        ApplySeedSender
}

type mistAPI interface {
	ConfigBackup() (map[string]interface{}, error)
	UpdateConfig(partial map[string]interface{}) (map[string]interface{}, error)
	SetDeviceDiscovery(enabled bool) error
	SetBandwidthLimit(bytesPerSec uint64) error
	SetBandwidthExceptions(exceptions []string) error
	Save() error
	AddProtocols(protocols []map[string]interface{}) error
	UpdateProtocol(oldConfig, newConfig map[string]interface{}) error
	DeleteProtocols(protocols []map[string]interface{}) error
	AddStreams(streams map[string]map[string]interface{}) error
	DeleteStreams(names []string) error
}

// ApplySeedSender is the signature for the function Helmsman uses to send
// ConfigSeedApplyResult back to Foghorn over the existing bidi control
// stream.
type ApplySeedSender func(*ipcpb.ControlMessage) error

const (
	maxReconcileRetryDelay = 30 * time.Second
	mistConfigRepairEvery  = 30 * time.Second
	mistTriggerStringLimit = 127
	inertMistSource        = "/tmp/none"
	edgeBundleDirMode      = fs.ModeSetgid | 0o770
)

const (
	// StreamSourceUnavailable is the value Helmsman returns when it cannot
	// resolve a STREAM_SOURCE. A non-empty STREAM_SOURCE body is a *source
	// override*, so a made-up name would make Mist try to open it as a source;
	// the `offline:` prefix is the contract Mist's input_balancer recognizes
	// for a clean disconnect. Mirrors api_balancing control.OfflineUnavailable.
	StreamSourceUnavailable = "offline:unavailable"
)

type TriggerDefinition struct {
	Handler string   `json:"handler"`
	Sync    bool     `json:"sync"`
	Streams []string `json:"streams,omitempty"`
	Params  string   `json:"params,omitempty"`
	Default string   `json:"default,omitempty"`
	OnFail  string   `json:"onfail,omitempty"`
}

var manager *Manager

// localAuth adds this node's trigger token to Mist's trigger URLs and learns
// from Mist's configuration whether they have it. Set before InitManager.
var localAuth *localauth.Auth

// SetLocalAuth sets localAuth. A refused trigger call makes the manager check
// Mist's trigger definitions at once.
func SetLocalAuth(auth *localauth.Auth) {
	localAuth = auth
	auth.OnUnknownTrigger(func() {
		if manager != nil {
			manager.repairConfigDrift()
		}
	})
}

// InitManager initializes the singleton config manager with logger and Mist client.
func InitManager(logger logging.Logger) {
	if manager != nil {
		return
	}
	manager = &Manager{
		mistClient: mist.NewClient(logger, appconfig.MistClient()),
		logger:     logger,
	}
	loadBlockedAddresses(logger)
	if seed, err := loadPersistedConfigSeed(); err != nil {
		logger.WithError(err).Error("Refusing corrupt persisted ConfigSeed")
	} else if seed != nil {
		manager.lastSeed = seed
		logger.WithFields(logging.Fields{"node_id": seed.GetNodeId(), "seed_version": seed.GetSeedVersion()}).Info("Recovered persisted ConfigSeed")
		manager.startDriftRepairLoop()
		go manager.reconcile()
	}
}

// RepairMistConfigAfterReload is the SIGHUP callback that writes Mist stream
// templates built from the reloaded configuration, such as a changed
// multistream destination policy, without waiting for the periodic drift
// repair. It runs the repair in the background so the reload does not wait
// on Mist's API.
func RepairMistConfigAfterReload() error {
	if manager == nil {
		return nil
	}
	go manager.repairConfigDrift()
	return nil
}

// ApplySeed stores the latest ConfigSeed and triggers reconcile. The
// optional sender is invoked with a ConfigSeedApplyResult after Helmsman
// has applied the seed's TLS bundles and reloaded Caddy. Pass nil to
// skip ACK (e.g. tests).
func ApplySeed(seed *ipcpb.ConfigSeed, sender ApplySeedSender) {
	if manager == nil || seed == nil {
		return
	}
	cloned := proto.CloneOf(seed)
	manager.applySeed(cloned, sender)
}

func (m *Manager) applySeed(seed *ipcpb.ConfigSeed, sender ApplySeedSender) {
	m.reconcileMu.Lock()
	m.mu.Lock()
	current := m.lastSeed
	if current != nil && seed.GetNodeId() != current.GetNodeId() {
		m.mu.Unlock()
		m.reconcileMu.Unlock()
		m.logger.WithFields(logging.Fields{"node_id": seed.GetNodeId(), "expected_node_id": current.GetNodeId()}).Error("Refusing ConfigSeed for a different node")
		return
	}
	if current != nil && seed.GetSeedVersion() < current.GetSeedVersion() {
		m.mu.Unlock()
		m.reconcileMu.Unlock()
		m.logger.WithFields(logging.Fields{"seed_version": seed.GetSeedVersion(), "applied_version": current.GetSeedVersion()}).Warn("Refusing stale ConfigSeed")
		return
	}
	if current != nil && seed.GetSeedVersion() > 0 && seed.GetSeedVersion() == current.GetSeedVersion() && !proto.Equal(seed, current) {
		m.mu.Unlock()
		m.reconcileMu.Unlock()
		m.logger.WithField("seed_version", seed.GetSeedVersion()).Error("Refusing conflicting ConfigSeed at the applied version")
		return
	}
	capacityOnly := current != nil && m.lastSeedReady && capacityOnlySeedChange(current, seed)
	m.mu.Unlock()
	if err := persistConfigSeed(seed); err != nil {
		m.reconcileMu.Unlock()
		m.logger.WithError(err).WithFields(logging.Fields{"node_id": seed.GetNodeId(), "seed_version": seed.GetSeedVersion()}).Error("Refusing to apply ConfigSeed that was not persisted")
		return
	}
	m.mu.Lock()
	m.lastSeed = seed
	m.lastSeedReady = false
	if sender != nil {
		m.ackSender = sender
	}
	if m.pendingApplyAck != nil && m.pendingApplyAck.GetConfigSeedApplyResult().GetSeedVersion() < seed.GetSeedVersion() {
		if m.ackRetryTimer != nil {
			m.ackRetryTimer.Stop()
		}
		m.ackRetryTimer = nil
		m.ackRetryAttempt = 0
		m.pendingApplyAck = nil
		m.pendingAckSender = nil
	}
	m.cancelRetryLocked()
	m.mu.Unlock()
	if capacityOnly {
		if err := m.applySeedCapacity(seed); err != nil {
			m.logger.WithError(err).Warn("Could not apply live node capacity")
			m.scheduleRetry()
		} else {
			m.mu.Lock()
			m.lastAppliedSum, m.lastSeedReady = hashSeed(seed), true
			m.mu.Unlock()
			if sender != nil && len(seed.GetTlsBundles()) > 0 {
				results := make([]bundleApplyResult, 0, len(seed.GetTlsBundles()))
				for _, bundle := range seed.GetTlsBundles() {
					results = append(results, bundleApplyResult{BundleID: bundle.GetBundleId(), Version: bundle.GetVersion(), Success: true})
				}
				m.sendApplyResultLocked(seed, results, true, sender)
			}
		}
		m.reconcileMu.Unlock()
		m.startDriftRepairLoop()
		return
	}
	m.reconcileMu.Unlock()
	m.startDriftRepairLoop()
	m.reconcile()
}

const persistedConfigSeedFilename = "config-seed.pb"

func persistedConfigSeedPath() string {
	root := strings.TrimSpace(appconfig.StateDir())
	if root == "" {
		return ""
	}
	return filepath.Join(root, persistedConfigSeedFilename)
}

func persistConfigSeed(seed *ipcpb.ConfigSeed) error {
	path := persistedConfigSeedPath()
	if path == "" || seed == nil {
		return nil
	}
	if seed.GetNodeId() == "" || seed.GetSeedVersion() == 0 {
		return errors.New("durable ConfigSeed requires node identity and positive version")
	}
	encoded, err := proto.MarshalOptions{Deterministic: true}.Marshal(seed)
	if err != nil {
		return fmt.Errorf("encode ConfigSeed: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create ConfigSeed directory: %w", err)
	}
	if err := atomicWriteFile(path, encoded, 0o600); err != nil {
		return fmt.Errorf("persist ConfigSeed: %w", err)
	}
	return nil
}

func loadPersistedConfigSeed() (*ipcpb.ConfigSeed, error) {
	path := persistedConfigSeedPath()
	if path == "" {
		return nil, nil
	}
	encoded, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read ConfigSeed: %w", err)
	}
	seed := &ipcpb.ConfigSeed{}
	if err := (proto.UnmarshalOptions{DiscardUnknown: false}).Unmarshal(encoded, seed); err != nil {
		return nil, fmt.Errorf("decode ConfigSeed: %w", err)
	}
	if seed.GetNodeId() == "" || seed.GetSeedVersion() == 0 {
		return nil, errors.New("persisted ConfigSeed is missing node identity or version")
	}
	if expected := strings.TrimSpace(appconfig.NodeID()); expected != "" && seed.GetNodeId() != expected {
		return nil, fmt.Errorf("persisted ConfigSeed belongs to node %q, expected %q", seed.GetNodeId(), expected)
	}
	return seed, nil
}

// ApplyBalancerCapability rotates the source-lookup capability embedded in
// managed Mist stream templates. It intentionally avoids the full ConfigSeed
// reconcile, which includes TLS files, Caddy, protocols, baseline config, and
// a complete Mist backup/save cycle unrelated to capability rotation.
func ApplyBalancerCapability(update *ipcpb.BalancerCapabilityUpdate) {
	if manager == nil || update == nil || strings.TrimSpace(update.GetFoghornBalancerBase()) == "" || update.GetSeedVersion() == 0 {
		return
	}
	go manager.applyBalancerCapability(proto.CloneOf(update))
}

func (m *Manager) applyBalancerCapability(update *ipcpb.BalancerCapabilityUpdate) {
	m.reconcileMu.Lock()
	defer m.reconcileMu.Unlock()

	m.mu.Lock()
	if m.lastSeed == nil || (update.GetNodeId() != "" && m.lastSeed.GetNodeId() != "" && update.GetNodeId() != m.lastSeed.GetNodeId()) {
		m.mu.Unlock()
		return
	}
	if update.GetSeedVersion() <= m.lastSeed.GetSeedVersion() {
		m.mu.Unlock()
		return
	}
	seed := &ipcpb.ConfigSeed{}
	proto.Merge(seed, m.lastSeed)
	seed.FoghornBalancerBase = strings.TrimSpace(update.GetFoghornBalancerBase())
	seed.SeedVersion = update.GetSeedVersion()
	m.mu.Unlock()
	if err := persistConfigSeed(seed); err != nil {
		m.logger.WithError(err).WithFields(logging.Fields{"node_id": update.GetNodeId(), "seed_version": update.GetSeedVersion()}).Error("Refusing balancer capability update that was not persisted")
		return
	}
	m.mu.Lock()
	m.lastSeed = seed
	m.mu.Unlock()

	streams := streamConfigsFromSeed(seed, seed.GetFoghornBalancerBase(), appconfig.NodeID())
	if len(streams) == 0 {
		return
	}
	if err := m.mistClient.AddStreams(streams); err != nil {
		m.logger.WithError(err).Warn("Mist balancer capability refresh failed")
		return
	}
	if err := m.mistClient.Save(); err != nil {
		m.logger.WithError(err).Warn("Mist balancer capability refresh save failed")
	}
}

// CurrentSeedVersion returns the highest durable configuration version known
// locally. It is included in Register so Foghorn can reason about restarts
// without guessing from connection lifetime.
func CurrentSeedVersion() uint64 {
	if manager == nil {
		return 0
	}
	manager.mu.Lock()
	defer manager.mu.Unlock()
	if manager.lastSeed == nil {
		return 0
	}
	return manager.lastSeed.GetSeedVersion()
}

// CurrentEdgeDomain returns the edge domain of the last applied ConfigSeed,
// and whether a seed was applied at all.
func CurrentEdgeDomain() (string, bool) {
	if manager == nil {
		return "", false
	}
	manager.mu.Lock()
	defer manager.mu.Unlock()
	if manager.lastSeed == nil {
		return "", false
	}
	return strings.TrimSpace(manager.lastSeed.GetSite().GetEdgeDomain()), true
}

// GetTenantID returns the tenant_id from the last applied ConfigSeed
func GetTenantID() string {
	if manager == nil {
		return ""
	}
	manager.mu.Lock()
	defer manager.mu.Unlock()
	if manager.lastSeed == nil {
		return ""
	}
	return manager.lastSeed.GetTenantId()
}

// GetOperationalMode returns the authoritative operational mode from the last applied ConfigSeed.
// Foghorn is the authority; this is what Helmsman should report in heartbeats.
func GetOperationalMode() ipcpb.NodeOperationalMode {
	if manager == nil {
		return ipcpb.NodeOperationalMode_NODE_OPERATIONAL_MODE_NORMAL
	}
	manager.mu.Lock()
	defer manager.mu.Unlock()
	if manager.lastSeed == nil {
		return ipcpb.NodeOperationalMode_NODE_OPERATIONAL_MODE_NORMAL
	}
	mode := manager.lastSeed.GetOperationalMode()
	if mode == ipcpb.NodeOperationalMode_NODE_OPERATIONAL_MODE_UNSPECIFIED {
		return ipcpb.NodeOperationalMode_NODE_OPERATIONAL_MODE_NORMAL
	}
	return mode
}

// reconcile computes desired config from seed + env and applies minimal changes idempotently.
func (m *Manager) reconcile() {
	m.reconcileMu.Lock()
	defer m.reconcileMu.Unlock()

	m.mu.Lock()
	seed := m.lastSeed
	ackSender := m.ackSender
	m.mu.Unlock()
	if seed == nil {
		return
	}

	if len(seed.GetCaBundle()) > 0 {
		m.applyCABundle(seed.GetCaBundle())
	}
	m.applyTelemetryConfig(seed.GetTelemetry())

	certChanged := false
	var bundleResults []bundleApplyResult

	// New path: multi-bundle TLS. Used when Foghorn sends ConfigSeed v2.
	if bundles := seed.GetTlsBundles(); len(bundles) > 0 {
		certChanged, bundleResults = m.applyTLSBundles(bundles)
	} else if tls := seed.GetTls(); tls != nil {
		// Legacy path: single TLS bundle. Old-style ConfigSeed.
		certChanged = m.applyTLSBundle(tls)
	} else {
		m.removeTLSBundle()
		m.removeAllBundleFiles()
	}

	caddyReloadOK := true
	if site := seed.GetSite(); site != nil || len(seed.GetTlsBundles()) > 0 {
		caddyReloadOK = m.activateCaddy(seed, certChanged)
		if !caddyReloadOK {
			m.scheduleRetry()
		}
	} else if certChanged {
		caddyReloadOK = m.loadCaddy(nil, true)
		if !caddyReloadOK {
			m.scheduleRetry()
		}
	}

	// Send ConfigSeedApplyResult ACK when this seed carries the
	// multi-bundle set that DNS publishing depends on.
	if ackSender != nil && seed.GetSeedVersion() > 0 && len(seed.GetTlsBundles()) > 0 {
		m.sendApplyResultLocked(seed, bundleResults, caddyReloadOK, ackSender)
	}
	current, err := m.configBackup()
	if err != nil {
		m.logger.WithError(err).Warn("ConfigBackup failed, retrying Mist config reconcile")
		m.scheduleRetry()
		return
	}
	desiredConfig := map[string]any{}
	applyBaselineMistConfig(desiredConfig)

	// Location (from seed)
	if seed.GetLatitude() != 0 || seed.GetLongitude() != 0 || seed.GetLocationName() != "" {
		desiredConfig["location"] = map[string]any{
			"lat":  math.Round(seed.GetLatitude()*1e4) / 1e4,
			"lon":  math.Round(seed.GetLongitude()*1e4) / 1e4,
			"name": seed.GetLocationName(),
		}
	}

	// Triggers (pointed at Helmsman webhooks)
	triggers := desiredTriggers()
	if err := validateTriggerDefinitions(triggers); err != nil {
		m.logger.WithError(err).Error("refusing to write invalid Mist trigger configuration")
		m.scheduleRetry()
		return
	}
	desiredConfig["triggers"] = triggers
	observeTriggers(current, triggers)

	if err := m.ensureProtocols(current); err != nil {
		m.logger.WithError(err).Warn("ensureProtocols failed")
		m.scheduleRetry()
		return
	}
	if err := m.ensureStreams(current, seed); err != nil {
		m.logger.WithError(err).Warn("ensureStreams failed")
		m.scheduleRetry()
		return
	}

	if len(desiredConfig) > 0 {
		if _, err := m.mistClient.UpdateConfig(desiredConfig); err != nil {
			m.logger.WithError(err).Warn("UpdateConfig failed")
			m.scheduleRetry()
			return
		}
	}

	if err := m.applyDedicatedMistSettings(); err != nil {
		m.logger.WithError(err).Warn("Mist dedicated settings failed")
		m.scheduleRetry()
		return
	}

	if err := m.mistClient.Save(); err != nil {
		m.logger.WithError(err).Warn("Mist config save failed")
		m.scheduleRetry()
		return
	}
	m.confirmTriggers(triggers)

	if err := m.repairMissingManagedStreams(seed); err != nil {
		m.logger.WithError(err).Warn("Mist stream template verification failed")
		m.scheduleRetry()
		return
	}

	m.mu.Lock()
	recoveredAfterAttempts := m.retryAttempt
	m.mu.Unlock()
	fields := logging.Fields{
		"node_id":        seed.GetNodeId(),
		"template_count": len(seed.GetTemplates()),
	}
	if recoveredAfterAttempts > 0 {
		fields["recovered_after_attempts"] = recoveredAfterAttempts
	}
	m.logger.WithFields(fields).Info("Mist config reconcile succeeded")

	// Record applied signature
	if sum := hashSeed(seed); sum != "" {
		m.mu.Lock()
		m.lastAppliedSum = sum
		m.lastSeedReady = caddyReloadOK
		m.retryAttempt = 0
		m.mu.Unlock()
	}
}

func webhookBaseURL() string {
	return appconfig.Runtime().MistWebhookBaseURL
}

// processSupervisedStreams are the wildcard stream families whose buffers run
// FrameWorks-configured processes (live and pull transcodes, VOD processing).
var processSupervisedStreams = []string{"live+", "pull+", "processing+"}

// desiredTriggers builds the complete Mist trigger config managed by Helmsman.
func desiredTriggers() map[string]any {
	webhookBase := webhookBaseURL()
	definitions := map[string]TriggerDefinition{
		"PUSH_REWRITE":                        {Handler: join(webhookBase, "/webhooks/mist/push_rewrite"), Sync: true, OnFail: "deny"},
		"PLAY_REWRITE":                        {Handler: join(webhookBase, "/webhooks/mist/play_rewrite"), Sync: true, OnFail: "deny"},
		"STREAM_SOURCE":                       {Handler: join(webhookBase, "/webhooks/mist/stream_source"), Sync: true, OnFail: "offline"},
		"PUSH_OUT_START":                      {Handler: join(webhookBase, "/webhooks/mist/push_out_start"), Sync: true, OnFail: "keep"},
		"PUSH_END":                            {Handler: join(webhookBase, "/webhooks/mist/push_end")},
		"PUSH_INPUT_CLOSE":                    {Handler: join(webhookBase, "/webhooks/mist/push_input_close")},
		"USER_NEW":                            {Handler: join(webhookBase, "/webhooks/mist/user_new"), Sync: true, OnFail: "deny"},
		"USER_END":                            {Handler: join(webhookBase, "/webhooks/mist/user_end")},
		"STREAM_BUFFER":                       {Handler: join(webhookBase, "/webhooks/mist/stream_buffer")},
		"STREAM_END":                          {Handler: join(webhookBase, "/webhooks/mist/stream_end")},
		"LIVE_TRACK_LIST":                     {Handler: join(webhookBase, "/webhooks/mist/live_track_list")},
		"RECORDING_END":                       {Handler: join(webhookBase, "/webhooks/mist/recording_end")},
		"RECORDING_SEGMENT":                   {Handler: join(webhookBase, "/webhooks/mist/recording_segment")},
		"LIVEPEER_SEGMENT_COMPLETE":           {Handler: join(webhookBase, "/webhooks/mist/livepeer_segment_complete")},
		"PROCESS_AV_VIRTUAL_SEGMENT_COMPLETE": {Handler: join(webhookBase, "/webhooks/mist/process_av_segment_complete")},
		"THUMBNAIL_UPDATED":                   {Handler: join(webhookBase, "/webhooks/mist/thumbnail_updated")},
		"STREAM_PROCESS":                      {Handler: join(webhookBase, "/webhooks/mist/stream_process"), Sync: true, OnFail: "keep"},
		"PROCESS_EXIT":                        {Handler: join(webhookBase, "/webhooks/mist/process_exit"), Streams: processSupervisedStreams},
		"PROCESS_REPLACE":                     {Handler: join(webhookBase, "/webhooks/mist/process_replace"), Sync: true, Streams: processSupervisedStreams},
	}
	result := make(map[string]any, len(definitions))
	for name, definition := range definitions {
		entry := map[string]any{"handler": localAuth.TriggerURL(definition.Handler), "sync": definition.Sync}
		if len(definition.Streams) != 0 {
			entry["streams"] = definition.Streams
		}
		if definition.Params != "" {
			entry["params"] = definition.Params
		}
		if definition.Default != "" {
			entry["default"] = definition.Default
		}
		if definition.OnFail != "" {
			entry["onfail"] = definition.OnFail
		}
		result[name] = []any{entry}
	}
	return result
}

func validateTriggerDefinitions(value any) error {
	definitions, ok := normalizeTriggerConfig(value)
	if !ok {
		return fmt.Errorf("unrecognized trigger configuration shape")
	}
	for name, entries := range definitions {
		for _, entry := range entries {
			if len(entry.Handler) > mistTriggerStringLimit {
				return fmt.Errorf("%s handler is %d bytes; Mist stores at most %d", name, len(entry.Handler), mistTriggerStringLimit)
			}
			if len(entry.Default) > mistTriggerStringLimit {
				return fmt.Errorf("%s default is %d bytes; Mist stores at most %d", name, len(entry.Default), mistTriggerStringLimit)
			}
		}
	}
	return nil
}

func applyBaselineMistConfig(desiredConfig map[string]any) {
	desiredConfig["accesslog"] = "LOG"
	desiredConfig["debug"] = 4
	desiredConfig["prometheus"] = mist.MetricsConfigValue
	desiredConfig["sessionInputMode"] = 15
	desiredConfig["sessionOutputMode"] = 15
	// Stream info requests (json_, player.js) form no Mist session: sessions are bundled by tkn,
	// and an info request sharing a viewer's tkn would otherwise become the session's first
	// connection, so USER_NEW would arrive as a non-media request and never admit the viewer.
	desiredConfig["sessionStreamInfoMode"] = "3"
	desiredConfig["sessionUnspecifiedMode"] = 0
	desiredConfig["sessionViewerMode"] = 14
	desiredConfig["tknMode"] = 15
	desiredConfig["trustedproxy"] = []string{"127.0.0.1", "::1", "localhost", "nginx"}
}

// applyDedicatedMistSettings writes the managed values Mist's generic config
// command does not accept: device discovery (camera_config), the bandwidth
// exception list and the node bandwidth limit (bandwidth). FrameWorks does not
// use Mist's NDI/ONVIF/VISCA camera auto-discovery, whose probe loop sends UDP
// broadcast and multicast datagrams every few seconds, so discovery is always
// off; enabling cameras later flips this managed value, not an app-level
// toggle. The ::/127 exception excludes only Mist's internal IPv6 loopback
// reads from stream byte totals; external traffic remains counted. Seeds
// without capacity leave Mist's limit in place.
func (m *Manager) applyDedicatedMistSettings() error {
	if err := m.mistClient.SetDeviceDiscovery(false); err != nil {
		return fmt.Errorf("device discovery: %w", err)
	}
	if err := m.mistClient.SetBandwidthExceptions(mist.ExcludeInternalConnections); err != nil {
		return fmt.Errorf("bandwidth exceptions: %w", err)
	}
	m.mu.Lock()
	seed := m.lastSeed
	m.mu.Unlock()
	return m.applySeedCapacity(seed)
}

// dedicatedMistSettingsDrifted reports whether a config_backup shows device
// discovery not disabled, or a bandwidth exception list or limit other than
// the managed one. Mist treats an absent device_discovery key as enabled.
func dedicatedMistSettingsDrifted(current map[string]any, limit uint64) (discovery, bandwidth bool) {
	discovery = true
	if configSection, ok := current["config"].(map[string]any); ok {
		if enabled, isBool := configSection["device_discovery"].(bool); isBool {
			discovery = enabled
		}
	}
	bandwidthSection, hasBandwidth := current["bandwidth"].(map[string]any)
	bandwidth = !hasBandwidth || !mist.BandwidthExceptionsEqual(bandwidthSection["exceptions"], mist.ExcludeInternalConnections)
	if limit > 0 {
		got, isNumber := bandwidthSection["limit"].(float64)
		bandwidth = bandwidth || !isNumber || uint64(got) != limit
	}
	return discovery, bandwidth
}

func (m *Manager) repairDedicatedMistSettings() {
	current, err := m.configBackup()
	if err != nil {
		m.logger.WithError(err).Warn("Mist settings drift check: ConfigBackup failed")
		return
	}
	m.mu.Lock()
	limit := m.lastSeed.GetCapacity().GetEgressBudgetBytesPerSec()
	m.mu.Unlock()
	discovery, bandwidth := dedicatedMistSettingsDrifted(current, limit)
	if !discovery && !bandwidth {
		return
	}
	m.logger.WithFields(logging.Fields{
		"device_discovery_drift": discovery,
		"bandwidth_limit_drift":  bandwidth,
	}).Warn("Mist device discovery or bandwidth limit drifted — re-applying")
	if err := m.applyDedicatedMistSettings(); err != nil {
		m.logger.WithError(err).Warn("Mist settings drift repair failed")
		return
	}
	if err := m.mistClient.Save(); err != nil {
		m.logger.WithError(err).Warn("Mist settings drift repair: Save failed")
	}
}

func (m *Manager) startDriftRepairLoop() {
	m.driftRepairOnce.Do(func() {
		go func() {
			ticker := time.NewTicker(mistConfigRepairEvery)
			defer ticker.Stop()
			for range ticker.C {
				m.repairConfigDrift()
			}
		}()
	})
}

func (m *Manager) repairConfigDrift() {
	m.reconcileMu.Lock()
	defer m.reconcileMu.Unlock()

	m.mu.Lock()
	seed := m.lastSeed
	m.mu.Unlock()
	if seed == nil {
		return
	}
	if err := m.repairMissingManagedStreams(seed); err != nil {
		m.logger.WithError(err).Warn("Mist managed stream repair failed")
	}
	m.repairTriggerDefinitions()
	m.repairDedicatedMistSettings()
}

func (m *Manager) repairTriggerDefinitions() {
	desired := desiredTriggers()
	if err := validateTriggerDefinitions(desired); err != nil {
		m.logger.WithError(err).Error("trigger drift repair refused invalid desired configuration")
		return
	}
	current, err := m.configBackup()
	if err != nil {
		m.logger.WithError(err).Warn("trigger drift check: ConfigBackup failed")
		return
	}
	if observeTriggers(current, desired) {
		return
	}
	m.logger.Warn("Mist trigger definitions missing or drifted — re-applying complete managed set")
	if _, err := m.mistClient.UpdateConfig(map[string]any{"triggers": desired}); err != nil {
		m.logger.WithError(err).Warn("trigger drift repair: UpdateConfig failed")
		return
	}
	if err := m.mistClient.Save(); err != nil {
		m.logger.WithError(err).Warn("trigger drift repair: Save failed")
	}
	m.confirmTriggers(desired)
}

// observeTriggers reports whether a config_backup has exactly the desired
// trigger definitions, and tells localAuth.
func observeTriggers(backup map[string]any, desired map[string]any) bool {
	var current any
	if section, ok := backup["config"].(map[string]any); ok {
		current = section["triggers"]
	}
	got, ok := normalizeTriggerConfig(current)
	want, _ := normalizeTriggerConfig(desired)
	matches := ok && reflect.DeepEqual(got, want)
	localAuth.ObserveMistTriggers(matches)
	return matches
}

// confirmTriggers reads back what Mist made of a trigger update. When the read
// fails, the periodic drift check does it.
func (m *Manager) confirmTriggers(desired map[string]any) {
	if localAuth == nil {
		return
	}
	current, err := m.configBackup()
	if err != nil {
		m.logger.WithError(err).Warn("Could not read back Mist's trigger definitions")
		return
	}
	observeTriggers(current, desired)
}

func normalizeTriggerConfig(value any) (map[string][]TriggerDefinition, bool) {
	encoded, err := json.Marshal(value)
	if err != nil {
		return nil, false
	}
	var decoded map[string][]TriggerDefinition
	if err := json.Unmarshal(encoded, &decoded); err != nil || decoded == nil {
		return nil, false
	}
	for name, entries := range decoded {
		for i := range entries {
			sort.Strings(entries[i].Streams)
		}
		decoded[name] = entries
	}
	return decoded, true
}

func (m *Manager) scheduleRetry() {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.lastSeed == nil || m.retryTimer != nil {
		return
	}

	m.retryAttempt++
	delay := time.Second << min(m.retryAttempt-1, 5)
	if delay > maxReconcileRetryDelay {
		delay = maxReconcileRetryDelay
	}

	m.logger.WithFields(logging.Fields{
		"attempt":  m.retryAttempt,
		"delay_ms": delay.Milliseconds(),
	}).Info("Scheduled Mist config reconcile retry")

	m.retryTimer = time.AfterFunc(delay, func() {
		m.mu.Lock()
		m.retryTimer = nil
		m.mu.Unlock()
		m.reconcile()
	})
}

func (m *Manager) cancelRetryLocked() {
	if m.retryTimer != nil {
		m.retryTimer.Stop()
		m.retryTimer = nil
	}
	m.retryAttempt = 0
}

func grpcCABundlePath() string {
	if path := strings.TrimSpace(appconfig.Runtime().GRPCTLSCAPath); path != "" {
		return path
	}
	return "/etc/frameworks/pki/ca.crt"
}

func edgeTLSPaths() (string, string) {
	rt := appconfig.Runtime()
	return rt.EdgeTLSCertPath, rt.EdgeTLSKeyPath
}

// edgeBundleDir returns the directory where per-bundle cert/key files
// are written. Each bundle gets two files in this directory keyed by a
// sanitized bundle_id.
func edgeBundleDir() string {
	return appconfig.Runtime().EdgeTLSBundleDir
}

// sanitizeBundleID maps an arbitrary bundle identity (e.g. "tenant:acme",
// "cluster:media-us-1") to a filesystem-safe filename stem.
func sanitizeBundleID(id string) string {
	var sb strings.Builder
	for _, r := range id {
		switch {
		case r >= 'a' && r <= 'z',
			r >= 'A' && r <= 'Z',
			r >= '0' && r <= '9',
			r == '.', r == '_', r == '-':
			sb.WriteRune(r)
		default:
			sb.WriteRune('_')
		}
	}
	s := sb.String()
	if s == "" {
		return "bundle"
	}
	return s
}

// edgeBundleTLSPaths returns the cert/key file paths for a given bundle_id.
func edgeBundleTLSPaths(bundleID string) (string, string) {
	stem := sanitizeBundleID(bundleID)
	dir := edgeBundleDir()
	return filepath.Join(dir, stem+".crt"), filepath.Join(dir, stem+".key")
}

func edgeTelemetryTokenPath() string {
	return "/etc/frameworks/telemetry/token"
}

func (m *Manager) applyTelemetryConfig(cfg *commonpb.EdgeTelemetryConfig) bool {
	tokenPath := edgeTelemetryTokenPath()
	if cfg == nil || !cfg.GetEnabled() || strings.TrimSpace(cfg.GetBearerToken()) == "" {
		if err := os.Remove(tokenPath); err != nil && !os.IsNotExist(err) {
			m.logger.WithError(err).WithField("path", tokenPath).Warn("Failed to remove edge telemetry token")
			return false
		}
		return false
	}
	if err := os.MkdirAll(filepath.Dir(tokenPath), 0o755); err != nil {
		m.logger.WithError(err).Warn("Failed to create edge telemetry token directory")
		return false
	}
	tokenContent := []byte(cfg.GetBearerToken() + "\n")
	if existing, err := os.ReadFile(tokenPath); err == nil && bytes.Equal(existing, tokenContent) {
		return false
	}
	if err := atomicWriteFile(tokenPath, tokenContent, 0o600); err != nil {
		m.logger.WithError(err).WithField("path", tokenPath).Warn("Failed to write edge telemetry token")
		return false
	}
	m.logger.WithFields(logging.Fields{
		"path":       tokenPath,
		"expires_at": cfg.GetExpiresAt(),
	}).Info("Applied edge telemetry token from ConfigSeed")
	return true
}

func (m *Manager) applyCABundle(bundle []byte) bool {
	caPath := grpcCABundlePath()
	if len(bundle) == 0 {
		return false
	}
	if err := os.MkdirAll(filepath.Dir(caPath), 0o755); err != nil {
		m.logger.WithError(err).Warn("Failed to create gRPC CA bundle directory")
		return false
	}
	if existing, err := os.ReadFile(caPath); err == nil && bytes.Equal(existing, bundle) {
		return false
	}

	caTmp, err := writeManagedFileTemp(caPath, bundle, 0o644)
	if err != nil {
		m.logger.WithError(err).Warn("Failed to stage gRPC CA bundle")
		return false
	}
	defer func() { removeIfNotEmpty(caTmp) }()
	if err := os.Rename(caTmp, caPath); err != nil {
		m.logger.WithError(err).Warn("Failed to install gRPC CA bundle")
		return false
	}
	caTmp = ""
	m.logger.WithField("path", caPath).Info("Applied gRPC CA bundle from ConfigSeed")
	return true
}

// bundleApplyResult records the per-bundle outcome of applyTLSBundles.
type bundleApplyResult struct {
	BundleID string
	Version  string
	Success  bool
	Err      string
}

// applyTLSBundles writes cert/key files for every bundle into the
// per-bundle directory, removes files for bundle_ids no longer in the
// set, and returns per-bundle apply results plus whether any file on
// disk changed.
func (m *Manager) applyTLSBundles(bundles []*ipcpb.TLSCertBundle) (bool, []bundleApplyResult) {
	results := make([]bundleApplyResult, 0, len(bundles))
	anyChanged := false

	dir := edgeBundleDir()
	if err := os.MkdirAll(dir, edgeBundleDirMode.Perm()); err != nil {
		m.logger.WithError(err).Warn("Failed to create TLS bundle directory")
		// Surface the failure per-bundle so Foghorn ACK reflects it.
		for _, b := range bundles {
			results = append(results, bundleApplyResult{
				BundleID: b.GetBundleId(),
				Version:  b.GetVersion(),
				Success:  false,
				Err:      "create bundle dir: " + err.Error(),
			})
		}
		return false, results
	}
	if err := os.Chmod(dir, edgeBundleDirMode); err != nil {
		m.logger.WithError(err).WithField("path", dir).Warn("Failed to set TLS bundle directory mode")
	}

	keepFiles := make(map[string]struct{}, len(bundles)*2)
	for _, bundle := range bundles {
		bundleID := bundle.GetBundleId()
		if bundleID == "" {
			results = append(results, bundleApplyResult{
				BundleID: "",
				Version:  bundle.GetVersion(),
				Success:  false,
				Err:      "empty bundle_id",
			})
			continue
		}
		certPath, keyPath := edgeBundleTLSPaths(bundleID)
		keepFiles[filepath.Base(certPath)] = struct{}{}
		keepFiles[filepath.Base(keyPath)] = struct{}{}

		changed, err := writeBundleFiles(certPath, keyPath, bundle)
		if err != nil {
			results = append(results, bundleApplyResult{
				BundleID: bundleID,
				Version:  bundle.GetVersion(),
				Success:  false,
				Err:      err.Error(),
			})
			continue
		}
		if changed {
			anyChanged = true
			m.logger.WithFields(logging.Fields{
				"bundle_id":  bundleID,
				"domain":     bundle.GetDomain(),
				"expires_at": bundle.GetExpiresAt(),
			}).Info("Applied TLS bundle from ConfigSeed")
		}
		results = append(results, bundleApplyResult{BundleID: bundleID, Version: bundle.GetVersion(), Success: true})
	}

	// Clean up files for bundles no longer in the seed.
	if entries, err := os.ReadDir(dir); err == nil {
		for _, e := range entries {
			name := e.Name()
			if !strings.HasSuffix(name, ".crt") && !strings.HasSuffix(name, ".key") {
				continue
			}
			if _, ok := keepFiles[name]; ok {
				continue
			}
			if err := os.Remove(filepath.Join(dir, name)); err == nil {
				anyChanged = true
				m.logger.WithField("file", name).Info("Removed stale TLS bundle file")
			}
		}
	}

	return anyChanged, results
}

// writeBundleFiles atomically writes cert + key for one bundle. Returns
// true if either file content changed.
func writeBundleFiles(certPath, keyPath string, bundle *ipcpb.TLSCertBundle) (bool, error) {
	certBytes := []byte(bundle.GetCertPem())
	keyBytes := []byte(bundle.GetKeyPem())
	if len(certBytes) == 0 || len(keyBytes) == 0 {
		return false, fmt.Errorf("empty cert or key")
	}

	if managedFileUpToDate(certPath, certBytes, 0o644) && managedFileUpToDate(keyPath, keyBytes, 0o640) {
		return false, nil
	}

	certTmp, err := writeManagedFileTemp(certPath, certBytes, 0o644)
	if err != nil {
		return false, fmt.Errorf("stage cert: %w", err)
	}
	defer func() { removeIfNotEmpty(certTmp) }()

	keyTmp, err := writeManagedFileTemp(keyPath, keyBytes, 0o640)
	if err != nil {
		return false, fmt.Errorf("stage key: %w", err)
	}
	defer func() { removeIfNotEmpty(keyTmp) }()

	if err := os.Rename(keyTmp, keyPath); err != nil {
		return false, fmt.Errorf("install key: %w", err)
	}
	keyTmp = ""
	if err := os.Rename(certTmp, certPath); err != nil {
		return false, fmt.Errorf("install cert: %w", err)
	}
	certTmp = ""
	if err := repairManagedFileMetadata(certPath, 0o644); err != nil {
		return false, fmt.Errorf("repair cert metadata: %w", err)
	}
	if err := repairManagedFileMetadata(keyPath, 0o640); err != nil {
		return false, fmt.Errorf("repair key metadata: %w", err)
	}
	return true, nil
}

// removeAllBundleFiles deletes everything in the per-bundle dir. Used
// when the seed has no bundles at all.
func (m *Manager) removeAllBundleFiles() {
	dir := edgeBundleDir()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		_ = os.Remove(filepath.Join(dir, e.Name()))
	}
}

// sendApplyResultLocked composes a ConfigSeedApplyResult from per-bundle
// results and the Caddy reload outcome, and dispatches via the sender.
// Results send once per outcome transition at a seed version. Equal-version
// success-to-failure withdraws DNS eligibility; failure-to-success makes the
// recovered edge eligible for publication again.
func (m *Manager) sendApplyResultLocked(seed *ipcpb.ConfigSeed, results []bundleApplyResult, caddyOK bool, sender ApplySeedSender) {
	if sender == nil {
		return
	}

	applied := make([]string, 0, len(results))
	failed := make([]string, 0)
	bundleVersions := make(map[string]string, len(results))
	var firstErr string
	allOK := true
	for _, r := range results {
		if r.BundleID != "" && r.Version != "" {
			bundleVersions[r.BundleID] = r.Version
		}
		if r.Success {
			applied = append(applied, r.BundleID)
		} else {
			failed = append(failed, r.BundleID)
			if firstErr == "" {
				firstErr = r.Err
			}
			allOK = false
		}
	}
	if !caddyOK {
		// Reload did not happen; files are on disk but Caddy is still
		// serving the old config. No bundle is actually "applied" from
		// the perspective of TLS termination, so demote the per-file
		// successes to failures. Foghorn's DNS gate must see this as
		// a non-ready state.
		allOK = false
		if firstErr == "" {
			firstErr = "caddy reload failed"
		}
		failed = append(failed, applied...)
		applied = applied[:0]
	}
	sort.Strings(applied)
	sort.Strings(failed)
	resultSum := applyResultSignature(allOK, applied, failed, bundleVersions)

	m.mu.Lock()
	if seed.GetSeedVersion() < m.lastAckedSeedVer {
		m.mu.Unlock()
		return
	}
	if seed.GetSeedVersion() == m.lastAckedSeedVer && resultSum == m.lastAckedSeedSum {
		// A not-yet-accepted opposite outcome is now stale: Foghorn still has
		// the same state we just observed, so allowing its retry to land later
		// would manufacture a demotion or recovery that is no longer true.
		if m.pendingApplyAck != nil && m.pendingApplyAck.GetConfigSeedApplyResult().GetSeedVersion() <= seed.GetSeedVersion() {
			if m.ackRetryTimer != nil {
				m.ackRetryTimer.Stop()
			}
			m.ackRetryTimer = nil
			m.ackRetryAttempt = 0
			m.pendingApplyAck = nil
			m.pendingAckSender = nil
		}
		m.mu.Unlock()
		return
	}
	m.mu.Unlock()

	ack := &ipcpb.ConfigSeedApplyResult{
		NodeId:           seed.GetNodeId(),
		SeedVersion:      seed.GetSeedVersion(),
		AppliedBundleIds: applied,
		FailedBundleIds:  failed,
		Success:          allOK,
		Error:            firstErr,
		AppliedAt:        timestamppb.Now(),
		BundleVersions:   bundleVersions,
	}
	msg := &ipcpb.ControlMessage{
		SentAt: timestamppb.Now(),
		Payload: &ipcpb.ControlMessage_ConfigSeedApplyResult{
			ConfigSeedApplyResult: ack,
		},
	}
	m.queueApplyResult(msg, sender)
}

func (m *Manager) queueApplyResult(msg *ipcpb.ControlMessage, sender ApplySeedSender) {
	m.mu.Lock()
	if m.ackRetryTimer != nil {
		m.ackRetryTimer.Stop()
		m.ackRetryTimer = nil
	}
	m.ackRetryAttempt = 0
	m.pendingApplyAck = msg
	m.pendingAckSender = sender
	m.mu.Unlock()
	go m.deliverApplyResult(msg, sender)
}

func (m *Manager) deliverApplyResult(msg *ipcpb.ControlMessage, sender ApplySeedSender) {
	result := msg.GetConfigSeedApplyResult()
	if result == nil || sender == nil {
		return
	}
	m.ackDeliveryMu.Lock()
	defer m.ackDeliveryMu.Unlock()

	// A retry can already be waiting to deliver when reconciliation observes a
	// newer outcome at the same seed version. Recheck after serializing delivery
	// so the durable outbox cannot record the replacement before the stale row.
	m.mu.Lock()
	current := m.pendingApplyAck == msg
	m.mu.Unlock()
	if !current {
		return
	}
	if err := sender(msg); err != nil {
		m.logger.WithError(err).WithField("seed_version", result.GetSeedVersion()).Warn("Config seed apply result was not durably accepted")
		m.mu.Lock()
		if m.pendingApplyAck == msg {
			m.scheduleApplyResultRetryLocked()
		}
		m.mu.Unlock()
		return
	}

	m.mu.Lock()
	if result.GetSeedVersion() >= m.lastAckedSeedVer {
		m.lastAckedSeedVer = result.GetSeedVersion()
		m.lastAckedSeedSum = applyResultSignature(result.GetSuccess(), result.GetAppliedBundleIds(), result.GetFailedBundleIds(), result.GetBundleVersions())
	}
	if m.pendingApplyAck == msg {
		if m.ackRetryTimer != nil {
			m.ackRetryTimer.Stop()
		}
		m.ackRetryTimer = nil
		m.ackRetryAttempt = 0
		m.pendingApplyAck = nil
		m.pendingAckSender = nil
	}
	m.mu.Unlock()
}

func applyResultSignature(success bool, applied, failed []string, versions map[string]string) string {
	appliedCopy := append([]string(nil), applied...)
	failedCopy := append([]string(nil), failed...)
	sort.Strings(appliedCopy)
	sort.Strings(failedCopy)
	versionKeys := make([]string, 0, len(versions))
	for bundleID := range versions {
		versionKeys = append(versionKeys, bundleID)
	}
	sort.Strings(versionKeys)
	versionPairs := make([]string, 0, len(versionKeys))
	for _, bundleID := range versionKeys {
		versionPairs = append(versionPairs, bundleID+"\x00"+versions[bundleID])
	}
	return fmt.Sprintf("%t\x02%s\x01%s\x03%s", success, strings.Join(appliedCopy, "\x00"), strings.Join(failedCopy, "\x00"), strings.Join(versionPairs, "\x01"))
}

func (m *Manager) scheduleApplyResultRetryLocked() {
	if m.pendingApplyAck == nil || m.pendingAckSender == nil || m.ackRetryTimer != nil {
		return
	}
	m.ackRetryAttempt++
	delay := time.Second << min(m.ackRetryAttempt-1, 5)
	if delay > maxReconcileRetryDelay {
		delay = maxReconcileRetryDelay
	}
	m.logger.WithFields(logging.Fields{
		"attempt":  m.ackRetryAttempt,
		"delay_ms": delay.Milliseconds(),
	}).Info("Scheduled config seed apply result retry")
	m.ackRetryTimer = time.AfterFunc(delay, func() {
		m.mu.Lock()
		m.ackRetryTimer = nil
		msg := m.pendingApplyAck
		sender := m.pendingAckSender
		m.mu.Unlock()
		if msg != nil && sender != nil {
			m.deliverApplyResult(msg, sender)
		}
	})
}

// applyTLSBundle writes cert/key files to disk. Returns true if files were changed.
func (m *Manager) applyTLSBundle(bundle *ipcpb.TLSCertBundle) bool {
	certPath, keyPath := edgeTLSPaths()

	if err := os.MkdirAll(filepath.Dir(certPath), 0o755); err != nil {
		m.logger.WithError(err).Warn("Failed to create TLS certificate directory")
		return false
	}

	certBytes := []byte(bundle.GetCertPem())
	keyBytes := []byte(bundle.GetKeyPem())
	if len(certBytes) == 0 || len(keyBytes) == 0 {
		m.logger.Warn("Received empty TLS bundle in ConfigSeed")
		return false
	}

	if managedFileUpToDate(certPath, certBytes, 0o644) && managedFileUpToDate(keyPath, keyBytes, 0o640) {
		return false
	}

	certTmp, err := writeManagedFileTemp(certPath, certBytes, 0o644)
	if err != nil {
		m.logger.WithError(err).Warn("Failed to stage TLS certificate file")
		return false
	}
	defer func() { removeIfNotEmpty(certTmp) }()

	keyTmp, err := writeManagedFileTemp(keyPath, keyBytes, 0o640)
	if err != nil {
		m.logger.WithError(err).Warn("Failed to stage TLS key file")
		return false
	}
	defer func() { removeIfNotEmpty(keyTmp) }()

	if err := os.Rename(keyTmp, keyPath); err != nil {
		m.logger.WithError(err).Warn("Failed to install TLS key file")
		return false
	}
	keyTmp = ""
	if err := os.Rename(certTmp, certPath); err != nil {
		m.logger.WithError(err).Warn("Failed to install TLS certificate file")
		return false
	}
	certTmp = ""
	if err := repairManagedFileMetadata(certPath, 0o644); err != nil {
		m.logger.WithError(err).Warn("Failed to repair TLS certificate metadata")
		return false
	}
	if err := repairManagedFileMetadata(keyPath, 0o640); err != nil {
		m.logger.WithError(err).Warn("Failed to repair TLS key metadata")
		return false
	}

	m.logger.WithFields(logging.Fields{
		"domain":     bundle.GetDomain(),
		"expires_at": bundle.GetExpiresAt(),
	}).Info("Applied TLS certificate bundle from ConfigSeed")

	return true
}

func (m *Manager) removeTLSBundle() {
	certPath, keyPath := edgeTLSPaths()

	certGone := true
	if _, err := os.Stat(certPath); err == nil {
		if err := os.Remove(certPath); err != nil {
			m.logger.WithError(err).Warn("Failed to remove TLS certificate file")
			certGone = false
		}
	}
	if _, err := os.Stat(keyPath); err == nil {
		if err := os.Remove(keyPath); err != nil {
			m.logger.WithError(err).Warn("Failed to remove TLS key file")
			certGone = false
		}
	}

	if certGone {
		m.logger.Info("Removed TLS certificate files")
		m.reloadCaddy(nil)
	}
}

func writeManagedFileTemp(path string, data []byte, mode os.FileMode) (string, error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return "", err
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return "", err
	}
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return "", err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return "", err
	}
	return tmpPath, nil
}

func managedFileUpToDate(path string, data []byte, mode os.FileMode) bool {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != mode {
		return false
	}
	targetGID, ok := caddyReadableGroupID(filepath.Dir(path))
	if !ok || !sameGroup(info, targetGID) {
		return false
	}
	existing, err := os.ReadFile(path)
	return err == nil && bytes.Equal(existing, data)
}

func repairManagedFileMetadata(path string, mode os.FileMode) error {
	if err := os.Chmod(path, mode); err != nil {
		return err
	}
	targetGID, ok := caddyReadableGroupID(filepath.Dir(path))
	if !ok {
		return fmt.Errorf("resolve caddy-readable group for %s", path)
	}
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if sameGroup(info, targetGID) {
		return nil
	}
	return os.Chown(path, -1, targetGID)
}

func caddyReadableGroupID(parentDir string) (int, bool) {
	if groupName := strings.TrimSpace(appconfig.Runtime().CaddyTLSGroup); groupName != "" {
		if gid, err := strconv.Atoi(groupName); err == nil {
			return gid, true
		}
		if gid, ok := lookupGroupID(groupName); ok {
			return gid, true
		}
	}
	if gid, ok := lookupGroupID("caddy"); ok {
		return gid, true
	}
	parentInfo, err := os.Stat(parentDir)
	if err != nil {
		return 0, false
	}
	parentStat, ok := parentInfo.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return int(parentStat.Gid), true
}

func lookupGroupID(name string) (int, bool) {
	g, err := user.LookupGroup(name)
	if err != nil {
		return 0, false
	}
	gid, err := strconv.Atoi(g.Gid)
	if err != nil {
		return 0, false
	}
	return gid, true
}

func sameGroup(fileInfo os.FileInfo, gid int) bool {
	fileStat, ok := fileInfo.Sys().(*syscall.Stat_t)
	if !ok {
		return false
	}
	return int(fileStat.Gid) == gid
}

func removeIfNotEmpty(path string) {
	if path != "" {
		_ = os.Remove(path)
	}
}

// activateCaddy renders the production Caddyfile from ConfigSeed and pushes it to Caddy.
// It always reloads the rendered config because Caddy may have been restarted
// independently after Helmsman last activated it.
// Returns false if rendering, persistence, or reload failed; callers ACK accordingly.
func (m *Manager) activateCaddy(seed *ipcpb.ConfigSeed, certChanged bool) bool {
	bundles := composeCaddyBundles(seed)
	if len(bundles) == 0 {
		// Nothing to render: no bundles AND no legacy site address.
		if certChanged {
			return m.loadCaddy(nil, true)
		}
		return true
	}

	rendered, err := RenderCaddyfile(caddyfileParamsForSeed(seed, bundles))
	if err != nil {
		m.logger.WithError(err).Warn("Failed to render production Caddyfile")
		return false
	}
	if err = m.persistCaddyfile([]byte(rendered)); err != nil {
		m.logger.WithError(err).WithField("path", caddyConfigPath()).Warn("Failed to persist production Caddyfile")
		return false
	}
	if err = repairCaddyTLSFiles(bundles); err != nil {
		m.logger.WithError(err).Warn("Caddy TLS bundle metadata repair failed")
		return false
	}
	if err = verifyCaddyTLSFiles(bundles); err != nil {
		m.logger.WithError(err).Warn("Caddy TLS bundle preflight failed")
		return false
	}
	material, err := caddyTLSDigest(bundles)
	if err != nil {
		m.logger.WithError(err).Warn("Failed to read Caddy TLS files")
		return false
	}

	hash := fmt.Sprintf("%x", sha256.Sum256([]byte(rendered)))
	logActivation := hash != m.lastCaddyHash || certChanged || !m.caddyActivated
	materialChanged := material != m.loadedCaddyTLSDigest()
	if m.loadCaddy([]byte(rendered), materialChanged) {
		m.lastCaddyHash = hash
		m.caddyActivated = true
		if materialChanged {
			m.recordLoadedCaddyTLSDigest(material)
		}
		if logActivation {
			m.logger.WithField("bundle_count", len(bundles)).Info("Activated production Caddyfile via ConfigSeed")
		}
		return true
	}
	return false
}

const caddyTLSLoadedFilename = "caddy-tls-loaded.sha256"

// caddyTLSDigest names the certificate and key files of bundles by path and content.
func caddyTLSDigest(bundles []CaddyfileBundle) (string, error) {
	digest := sha256.New()
	for _, bundle := range bundles {
		for _, path := range []string{bundle.TLSCertPath, bundle.TLSKeyPath} {
			if strings.TrimSpace(path) == "" {
				continue
			}
			content, err := os.ReadFile(path)
			if err != nil {
				return "", err
			}
			sum := sha256.Sum256(content)
			fmt.Fprintf(digest, "%q %x\n", path, sum)
		}
	}
	return hex.EncodeToString(digest.Sum(nil)), nil
}

// loadedCaddyTLSDigest returns the digest of the TLS files Caddy last loaded.
// It is kept on disk: a Helmsman that ends between writing the files and
// loading them would otherwise leave Caddy on the previous certificate.
func (m *Manager) loadedCaddyTLSDigest() string {
	if m.caddyTLSLoaded == "" {
		if root := strings.TrimSpace(appconfig.StateDir()); root != "" {
			if stored, err := os.ReadFile(filepath.Join(root, caddyTLSLoadedFilename)); err == nil {
				m.caddyTLSLoaded = strings.TrimSpace(string(stored))
			}
		}
	}
	return m.caddyTLSLoaded
}

func (m *Manager) recordLoadedCaddyTLSDigest(digest string) {
	m.caddyTLSLoaded = digest
	root := strings.TrimSpace(appconfig.StateDir())
	if root == "" {
		return
	}
	err := os.MkdirAll(root, 0o700)
	if err == nil {
		err = atomicWriteFile(filepath.Join(root, caddyTLSLoadedFilename), []byte(digest+"\n"), 0o600)
	}
	if err != nil {
		m.logger.WithError(err).Warn("Failed to record the TLS files Caddy loaded; the next Helmsman start loads them again")
	}
}

// caddyfileParamsForSeed builds the production Caddyfile parameters for seed's
// composed bundles. The seed's Site.EdgeDomain is the only host the
// operator-only routes, /internal/artifact/* included, are rendered for;
// Foghorn addresses peer relay reads to that same seeded value.
func caddyfileParamsForSeed(seed *ipcpb.ConfigSeed, bundles []CaddyfileBundle) CaddyfileParams {
	params := CaddyfileParams{
		Bundles:          bundles,
		CaddyAdminAddr:   caddyfileAdminAddr(),
		HelmsmanUpstream: appconfig.Runtime().MistWebhookBaseURL,
		ChandlerUpstream: appconfig.Runtime().ChandlerUpstream,
		MistUpstream:     appconfig.Runtime().MistHTTPUpstream,
		MaintenanceRoot:  filepath.Dir(caddyConfigPath()),
	}
	if site := seed.GetSite(); site != nil {
		params.AcmeEmail = site.GetAcmeEmail()
		params.EdgeDomain = site.GetEdgeDomain()
	}
	params.MetricsListen = caddyMetricsListen()
	// Strip http:// prefix for Caddy reverse_proxy upstream
	params.HelmsmanUpstream = strings.TrimPrefix(params.HelmsmanUpstream, "http://")
	params.MistUpstream = strings.TrimPrefix(params.MistUpstream, "http://")
	return params
}

func repairCaddyTLSFiles(bundles []CaddyfileBundle) error {
	for _, bundle := range bundles {
		if strings.TrimSpace(bundle.TLSCertPath) == "" && strings.TrimSpace(bundle.TLSKeyPath) == "" {
			continue
		}
		if err := repairManagedFileMetadata(bundle.TLSCertPath, 0o644); err != nil {
			return fmt.Errorf("cert %s: %w", bundle.TLSCertPath, err)
		}
		if err := repairManagedFileMetadata(bundle.TLSKeyPath, 0o640); err != nil {
			return fmt.Errorf("key %s: %w", bundle.TLSKeyPath, err)
		}
	}
	return nil
}

// persistCaddyfile writes the rendered Caddyfile and the maintenance page that
// its error handler serves from the same directory. The page is written here
// because an edge installed before the page existed has none, and the
// Caddyfile refers to it on every edge.
func (m *Manager) persistCaddyfile(content []byte) error {
	path := caddyConfigPath()
	if err := replaceManagedFile(filepath.Join(filepath.Dir(path), "maintenance.html"), maintenance.HTML); err != nil {
		return fmt.Errorf("maintenance page: %w", err)
	}
	return replaceManagedFile(path, content)
}

// replaceManagedFile makes path hold content, replacing it in one step. A
// file that already holds content is left untouched.
func replaceManagedFile(path string, content []byte) error {
	if existing, err := os.ReadFile(path); err == nil && bytes.Equal(existing, content) {
		return nil
	}
	tmpPath, err := writeManagedFileTemp(path, content, 0o644)
	if err != nil {
		return err
	}
	defer func() { removeIfNotEmpty(tmpPath) }()
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	tmpPath = ""
	return nil
}

// composeCaddyBundles builds the list of CaddyfileBundle entries from a
// ConfigSeed. Multi-bundle TLS is authoritative when present; otherwise
// a single SiteConfig/Tls pair renders one site block.
func composeCaddyBundles(seed *ipcpb.ConfigSeed) []CaddyfileBundle {
	if bundles := seed.GetTlsBundles(); len(bundles) > 0 {
		out := make([]CaddyfileBundle, 0, len(bundles))
		for _, b := range bundles {
			addrs := b.GetSiteAddresses()
			if len(addrs) == 0 {
				// Bundle without explicit site addresses: skip; cannot
				// render a Caddy block without a hostname.
				continue
			}
			cert, key := edgeBundleTLSPaths(b.GetBundleId())
			out = append(out, CaddyfileBundle{
				SiteAddress: strings.Join(addrs, " "),
				TLSCertPath: cert,
				TLSKeyPath:  key,
			})
		}
		if site := seed.GetSite(); site != nil {
			edgeDomain := strings.TrimSpace(site.GetEdgeDomain())
			if _, _, served := bundleServingHost(out, edgeDomain); edgeDomain != "" && !served {
				out = append(out, CaddyfileBundle{SiteAddress: edgeDomain})
			}
		}
		return out
	}
	// Single-bundle seed: one site block from SiteConfig + Tls.
	site := seed.GetSite()
	if site == nil || site.GetSiteAddress() == "" {
		return nil
	}
	b := CaddyfileBundle{SiteAddress: site.GetSiteAddress()}
	if seed.GetTls() != nil {
		b.TLSCertPath, b.TLSKeyPath = edgeTLSPaths()
	}
	return []CaddyfileBundle{b}
}

func verifyCaddyTLSFiles(bundles []CaddyfileBundle) error {
	for _, bundle := range bundles {
		if strings.TrimSpace(bundle.TLSCertPath) == "" && strings.TrimSpace(bundle.TLSKeyPath) == "" {
			continue
		}
		if err := verifyCaddyTLSFile(bundle.TLSCertPath, 0o644, false); err != nil {
			return fmt.Errorf("cert %s: %w", bundle.TLSCertPath, err)
		}
		if err := verifyCaddyTLSFile(bundle.TLSKeyPath, 0o640, true); err != nil {
			return fmt.Errorf("key %s: %w", bundle.TLSKeyPath, err)
		}
	}
	return nil
}

func verifyCaddyTLSFile(path string, wantMode os.FileMode, requireGroupRead bool) error {
	path = strings.TrimSpace(path)
	if path == "" {
		return fmt.Errorf("empty path")
	}
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("not a regular file")
	}
	if mode := info.Mode().Perm(); mode != wantMode {
		return fmt.Errorf("mode %o, want %o", mode, wantMode)
	}
	if requireGroupRead && info.Mode().Perm()&0o040 == 0 {
		return fmt.Errorf("group read bit is not set")
	}
	targetGID, ok := caddyReadableGroupID(filepath.Dir(path))
	if !ok {
		return fmt.Errorf("resolve caddy-readable group")
	}
	if !sameGroup(info, targetGID) {
		return fmt.Errorf("group is not caddy-readable")
	}
	return nil
}

func caddyAdminAddr() string {
	rt := appconfig.Runtime()
	if sock := rt.CaddyAdminSocket; sock != "" {
		return "unix/" + sock
	}
	if url := rt.CaddyAdminURL; url != "" {
		return url
	}
	return "localhost:2019"
}

func caddyfileAdminAddr() string {
	raw := caddyAdminAddr()
	if strings.HasPrefix(raw, "unix/") {
		if strings.Contains(raw, "|") {
			return raw
		}
		// Group-accessible mode: helmsman (frameworks, in the caddy group)
		// must still reach the admin socket caddy re-creates on every
		// config load.
		return raw + "|0660"
	}
	u, err := url.Parse(raw)
	if err == nil && u.Host != "" {
		return u.Host
	}
	return raw
}

// caddyMetricsListen is where a native edge's Caddy serves its metrics when its
// admin API is on a unix socket: the loopback port the edge vmagent scrapes,
// which the TCP admin API serves otherwise. The edge image scrapes no Caddy
// metrics and keeps no such listener.
func caddyMetricsListen() string {
	rt := appconfig.Runtime()
	if rt.CaddyAdminSocket == "" || strings.TrimSpace(rt.DeployMode) != "native" {
		return ""
	}
	return net.JoinHostPort("127.0.0.1", strconv.Itoa(servicedefs.CaddyAdminPort))
}

func caddyConfigPath() string {
	return appconfig.Runtime().CaddyConfigPath
}

func (m *Manager) reloadCaddy(content []byte) bool {
	return m.loadCaddy(content, false)
}

// loadCaddy loads a Caddy config via the admin API.
// If content is provided, it is POSTed directly. Otherwise reads from CADDY_CONFIG_PATH.
//
// Caddy reads certificate files only when it applies a config, and does not
// apply one that equals the running config unless force is set. A replaced
// certificate keeps its file path, so it needs force. Applying a config ends
// the WebSockets Caddy proxies, so force is only for changed TLS files.
//
// The edge image and native Linux edges: CADDY_ADMIN_SOCKET=/run/caddy/admin.sock (unix socket, caddy group)
// Native macOS: CADDY_ADMIN_URL=http://localhost:2019 (loopback only)
// loadCaddy returns true on success.
func (m *Manager) loadCaddy(content []byte, force bool) bool {
	rt := appconfig.Runtime()
	socketPath := rt.CaddyAdminSocket
	adminURL := rt.CaddyAdminURL

	var client *http.Client
	var baseURL string

	switch {
	case socketPath != "":
		client = &http.Client{
			Timeout: 5 * time.Second,
			Transport: &http.Transport{
				DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					return (&net.Dialer{}).DialContext(ctx, "unix", socketPath)
				},
			},
		}
		baseURL = "http://caddy"
	case adminURL != "":
		client = &http.Client{Timeout: 5 * time.Second}
		baseURL = strings.TrimRight(adminURL, "/")
	default:
		return false
	}

	body := content
	if body == nil {
		var err error
		body, err = os.ReadFile(caddyConfigPath())
		if err != nil {
			m.logger.WithError(err).Warn("Failed to read Caddyfile for reload")
			return false
		}
	}

	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, baseURL+"/load", bytes.NewReader(body))
	if err != nil {
		m.logger.WithError(err).Warn("Failed to create Caddy reload request")
		return false
	}
	req.Header.Set("Content-Type", "text/caddyfile")
	if force {
		req.Header.Set("Cache-Control", "must-revalidate")
	}

	resp, err := client.Do(req)
	if err != nil {
		m.logger.WithError(err).Warn("Failed to reload Caddy configuration")
		return false
	}
	defer resp.Body.Close()
	respBody, readErr := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if readErr != nil {
		m.logger.WithError(readErr).Warn("Failed to read Caddy reload response body")
		return false
	}
	bodyText := strings.TrimSpace(string(respBody))

	if resp.StatusCode != http.StatusOK {
		fields := logging.Fields{"status": resp.StatusCode}
		if bodyText != "" {
			fields["response"] = bodyText
		}
		m.logger.WithFields(fields).Warn("Caddy reload returned non-200")
		return false
	}
	if bodyText != "" {
		if isCaddyLoadWarningBody(bodyText) {
			m.logger.WithField("response", bodyText).Warn("Caddy reload returned adapter warnings")
			m.logger.Info("Caddy configuration reloaded")
			return true
		}
		m.logger.WithField("response", bodyText).Warn("Caddy reload returned an unexpected body")
		return false
	}
	m.logger.Info("Caddy configuration reloaded")
	return true
}

func isCaddyLoadWarningBody(bodyText string) bool {
	var warnings []struct {
		File    string `json:"file"`
		Line    int    `json:"line"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal([]byte(bodyText), &warnings); err != nil {
		return false
	}
	if len(warnings) == 0 {
		return false
	}
	for _, warning := range warnings {
		if strings.TrimSpace(warning.Message) == "" {
			return false
		}
	}
	return true
}

func (m *Manager) ensureProtocols(current map[string]any) error {
	// Get EDGE_PUBLIC_URL (full URL like http://localhost:18090/view)
	edgeURL := appconfig.EdgePublicURL()

	// pubaddr is used for HTTP URLs (full public URL, typically including /view/).
	// pubhost is used by MistServer WebRTC for ICE candidates (hostname only; no scheme/path).
	httpPubURL := ""
	webrtcPubHost := ""
	if edgeURL == "" {
		m.logger.Warn("EDGE_PUBLIC_URL not set, skipping protocol pubaddr/pubhost configuration")
	} else {
		httpPubURL = strings.TrimRight(edgeURL, "/") + "/"
		webrtcPubHost = hostnameFromPublicURL(edgeURL)
		if webrtcPubHost == "" {
			m.logger.WithFields(logging.Fields{"edge_public_url": edgeURL}).Warn("Could not derive WebRTC pubhost from EDGE_PUBLIC_URL; leaving pubhost unchanged")
		}
	}

	// Build a map of currently configured connectors with their settings
	existingProtos := map[string]map[string]any{}
	if cfg, ok := current["config"].(map[string]any); ok {
		if protos, ok := cfg["protocols"].([]any); ok {
			for _, p := range protos {
				if pm, ok := p.(map[string]any); ok {
					if name, ok := pm["connector"].(string); ok && name != "" {
						existingProtos[name] = pm
					}
				}
			}
		}
	}

	need := []map[string]any{}
	var protocolUpdates []protocolUpdate

	for _, desired := range managedProtocolDefinitions(httpPubURL, webrtcPubHost) {
		connector, ok := desired["connector"].(string)
		if !ok || connector == "" {
			continue
		}

		existing, ok := existingProtos[connector]
		if !ok {
			need = append(need, desired)
			continue
		}

		if protocolUpdateNeeded(existing, desired, connector) {
			m.logger.WithFields(logging.Fields{
				"connector": connector,
			}).Info("Mist protocol settings need update")
			updated := cloneStringAnyMap(existing)
			for _, key := range obsoleteManagedProtocolOptions(connector) {
				delete(updated, key)
			}
			for key, value := range desired {
				updated[key] = value
			}
			protocolUpdates = append(protocolUpdates, protocolUpdate{old: existing, new: updated})
		}
	}

	// Remove unwanted protocols (TSRIST is push-system-only, generates warnings)
	unwanted := []string{"TSRIST"}
	var toDelete []map[string]any
	for _, name := range unwanted {
		if _, ok := existingProtos[name]; ok {
			toDelete = append(toDelete, map[string]any{"connector": name})
		}
	}
	if len(toDelete) > 0 {
		if err := m.mistClient.DeleteProtocols(toDelete); err != nil {
			m.logger.WithError(err).Warn("Failed to remove unwanted protocols")
		}
	}

	// Add missing protocols
	if len(need) > 0 {
		if err := m.mistClient.AddProtocols(need); err != nil {
			return err
		}
	}

	for _, update := range protocolUpdates {
		if err := m.mistClient.UpdateProtocol(update.old, update.new); err != nil {
			return err
		}
	}
	if len(protocolUpdates) > 0 {
		m.logger.WithField("count", len(protocolUpdates)).Info("Updated protocol settings")
	}

	return nil
}

// mistHTTPInterface is the address Mist's HTTP connector listens on.
const mistHTTPInterface = "127.0.0.1"

func managedProtocolDefinitions(httpPubURL, webrtcPubHost string) []map[string]any {
	// The HTTP connector serves only the bundle's Caddy and Helmsman, both on
	// loopback; off-host HTTP reads go through Caddy's TLS (the /view route).
	// RTMP, RTSP, DTSC, SRT and WebRTC stay on every interface: viewers,
	// publishers and peer edges outside the mesh dial them directly, and Mist
	// admits each connection through USER_NEW or PUSH_REWRITE.
	http := map[string]any{"connector": "HTTP", "default_track_sorting": "id_lth", "interface": mistHTTPInterface}
	if httpPubURL != "" {
		// Mist's metrics reporter consumes a scalar public address; an array
		// is serialized into its URL despite working for HTTP playback.
		http["pubaddr"] = httpPubURL
	}

	webrtc := map[string]any{
		"bindhost":              "0.0.0.0",
		"connector":             "WebRTC",
		"default_track_sorting": "id_lth",
		"jitterlog":             false,
		"mergesessions":         false,
		"nackdisable":           false,
		"nolocal":               false,
		"noresolve":             false,
		"packetlog":             false,
		// Pinned to the Mist compiled-in default: container deployments
		// publish this exact UDP port, so the value is a contract, not a
		// preference. float64 because Mist's JSON round-trips numbers that
		// way and protocolUpdateNeeded compares with DeepEqual.
		"port": float64(servicedefs.MistWebRTCPort),
	}
	if webrtcPubHost != "" {
		webrtc["pubhost"] = webrtcPubHost
	}

	return []map[string]any{
		{"connector": "AAC"},
		{"connector": "CMAF", "mergesessions": true, "dashlowlatency": true},
		{"connector": "DTSC"},
		{"connector": "EBML"},
		{"connector": "FLAC"},
		{"connector": "FLV"},
		{"connector": "H264"},
		{"connector": "HDS"},
		{"connector": "HLS"},
		http,
		{"connector": "HTTPTS"},
		{"connector": "JSON"},
		{"connector": "MP3"},
		{"connector": "MP4"},
		{"connector": "OGG"},
		{"connector": "RTMP"},
		{"connector": "RTSP"},
		{"connector": "SDP"},
		{"connector": "SubRip"},
		// Port pinned to the Mist default; published 1:1 by container
		// deployments (same contract as the WebRTC port below).
		{"connector": "TSSRT", "port": float64(servicedefs.MistSRTPort)},
		{"connector": "WAV"},
		webrtc,
		{"connector": "JPG"},
		{"connector": "WSRaw"},
		{"connector": "ThumbVTT"},
	}
}

func protocolUpdateNeeded(existing, desired map[string]any, connector string) bool {
	for key, desiredValue := range desired {
		if !protocolValuesEqual(existing[key], desiredValue) {
			return true
		}
	}
	for _, key := range obsoleteManagedProtocolOptions(connector) {
		if _, ok := existing[key]; ok {
			return true
		}
	}
	return false
}

func obsoleteManagedProtocolOptions(connector string) []string {
	switch connector {
	case "CMAF":
		return []string{"dashllchunked", "nonchunked", "chunkedsegments"}
	case "HLS":
		return []string{"nonchunked", "chunkedsegments"}
	default:
		return nil
	}
}

func protocolValuesEqual(existing, desired any) bool {
	desiredStrings, ok := desired.([]string)
	if !ok {
		return reflect.DeepEqual(existing, desired)
	}

	switch existingTyped := existing.(type) {
	case []string:
		return reflect.DeepEqual(existingTyped, desiredStrings)
	case []any:
		if len(existingTyped) != len(desiredStrings) {
			return false
		}
		for i, value := range existingTyped {
			if value != desiredStrings[i] {
				return false
			}
		}
		return true
	default:
		return false
	}
}

type protocolUpdate struct {
	old map[string]any
	new map[string]any
}

func cloneStringAnyMap(src map[string]any) map[string]any {
	dst := make(map[string]any, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

func hostnameFromPublicURL(edgePublicURL string) string {
	raw := strings.TrimSpace(edgePublicURL)
	if raw == "" {
		return ""
	}

	// Accept forms like:
	// - http://localhost:18090/view
	// - https://edge-egress.example.com/view
	// - //localhost:18090/view
	// - localhost:18090/view
	if strings.HasPrefix(raw, "//") {
		raw = "http:" + raw
	} else if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}

	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}

	return u.Hostname()
}

func (m *Manager) ensureStreams(current map[string]any, seed *ipcpb.ConfigSeed) error {
	if seed == nil || len(seed.GetTemplates()) == 0 {
		return nil
	}
	base := strings.TrimSpace(seed.GetFoghornBalancerBase())
	if base == "" {
		return fmt.Errorf("ConfigSeed missing foghorn_balancer_base; cannot wire MistServer balancer")
	}
	if stale := staleManagedWildcardStreams(current); len(stale) > 0 {
		if err := m.mistClient.DeleteStreams(stale); err != nil {
			return fmt.Errorf("delete stale wildcard streams: %w", err)
		}
	}
	streams := streamConfigsFromSeed(seed, base, appconfig.NodeID())
	if len(streams) == 0 {
		return nil
	}
	return m.mistClient.AddStreams(streams)
}

func (m *Manager) repairMissingManagedStreams(seed *ipcpb.ConfigSeed) error {
	if seed == nil || len(seed.GetTemplates()) == 0 {
		return nil
	}
	base := strings.TrimSpace(seed.GetFoghornBalancerBase())
	if base == "" {
		return fmt.Errorf("ConfigSeed missing foghorn_balancer_base; cannot verify MistServer streams")
	}
	expected := streamConfigsFromSeed(seed, base, appconfig.NodeID())
	if len(expected) == 0 {
		return nil
	}
	current, err := m.configBackup()
	if err != nil {
		return fmt.Errorf("config backup: %w", err)
	}
	drifted := missingManagedStreams(current, expected)
	if len(drifted) == 0 {
		return nil
	}

	m.logger.WithFields(logging.Fields{
		"drifted": drifted,
		"count":   len(drifted),
	}).Warn("Mist managed stream templates drifted; repairing")
	if addErr := m.mistClient.AddStreams(expected); addErr != nil {
		return fmt.Errorf("add managed streams: %w", addErr)
	}
	if saveErr := m.mistClient.Save(); saveErr != nil {
		return fmt.Errorf("save managed stream repair: %w", saveErr)
	}

	current, err = m.configBackup()
	if err != nil {
		return fmt.Errorf("verify repaired streams: %w", err)
	}
	if stillMissing := missingManagedStreams(current, expected); len(stillMissing) > 0 {
		return fmt.Errorf("managed stream templates still missing after repair: %s", strings.Join(stillMissing, ","))
	}
	return nil
}

func streamConfigsFromSeed(seed *ipcpb.ConfigSeed, base, nodeID string) map[string]map[string]any {
	// Both live and pull wildcards use balance:<foghorn> — the source
	// resolution differs (live falls back to push:// for ingest, pull
	// returns the upstream URI for allowed clusters) but the template
	// shape is identical. The per-type terminal answer is decided by
	// Foghorn's /source dispatch, not by template query params.
	sourceBase := sourceBalancerBase(base, nodeID)
	// Read on every call, so the drift repair after a SIGHUP env-file reload
	// writes the reloaded destination policy.
	push := appconfig.Runtime()
	pushSource := "balance:" + sourceBase
	pullSource := "balance:" + sourceBase

	streams := map[string]map[string]any{}
	for _, t := range seed.GetTemplates() {
		def := t.GetDef()
		if def == nil || def.GetName() == "" {
			continue
		}
		if strings.Contains(def.GetName(), "+") {
			continue
		}
		source := pushSource
		if def.GetName() == "pull" {
			source = pullSource
		}
		entry := map[string]any{
			"name":                        def.GetName(),
			"source":                      source,
			"realtime":                    def.GetRealtime(),
			"process_controlled_realtime": def.GetProcessControlledRealtime(),
			"stop_sessions":               def.GetStopSessions(),
			"tags":                        def.GetTags(),
		}

		// processing+ and dvr+ sources are resolved dynamically via
		// STREAM_SOURCE. Their base templates exist only to give Mist a
		// configured source for the wildcard families.
		if def.GetName() == "processing" || def.GetName() == "dvr" {
			entry["source"] = inertMistSource
		}
		// Pin processing streams to INFO logging. Release Mist builds compile
		// at debug level 3 (WARN) and the boot-on-demand processing+ spawn
		// chain bottoms out at the compiled default, silently hiding all proc
		// activity (track creation, packet buffering, encoder fallbacks) for
		// exactly the jobs that need debugging. The per-stream debug config
		// propagates through input → buffer → process spawns.
		if def.GetName() == "processing" {
			entry["debug"] = 4
		}
		// Customers choose the URLs of pull sources. Foghorn approves the
		// private addresses a URL names literally, but what a hostname leads to
		// is only known when Mist connects, so Mist has to refuse private ones.
		// Mist reads this for every pull+ stream, and applies it to HTTP, HLS,
		// RTSP, SRT, RIST and DTSC sources that connect out. It does not cover
		// sources that open a port.
		if def.GetName() == "pull" {
			entry["public_source_names"] = true
			// Edges relay pull streams to each other, also over a private
			// network. Foghorn gives those relays a token with this prefix,
			// which pullsource refuses in the URLs of customers.
			entry["relay_token_prefix"] = pullsource.RelayTokenPrefix
			// Mist refuses these for every connection of a source, redirects and
			// playlist entries included, but not for those relays. Always written,
			// so that clearing the list counts as drift.
			entry["source_denied_cidrs"] = withBlockedAddresses("")
		}
		if def.GetName() == "live" {
			entry["DVR"] = 120000
			entry["resume"] = 1
			entry["inputtimeout"] = int(mist.LiveInputTimeout / time.Second)
		}
		// Tenant multistream targets are pushed from live+ and pull+ streams.
		// Helmsman checks a target's resolution before it starts the push, but
		// only Mist sees the address it connects to, so Mist applies the same
		// destination policy at connect time. The other families push only to
		// local files. The keys are always written, so that clearing an
		// exception counts as drift and reaches Mist.
		if def.GetName() == "live" || def.GetName() == "pull" {
			entry["public_push_targets"] = true
			entry["push_allow_private"] = restream.AllowPrivateValue(push.RestreamAllowPrivateDestinations)
			entry["push_allowed_cidrs"] = strings.TrimSpace(push.RestreamAllowedPrivateCIDRs)
			entry["push_denied_cidrs"] = withBlockedAddresses(push.RestreamDeniedCIDRs)
		}
		if def.GetName() == "dvr" {
			entry["DVR"] = 120000
			entry["bufferTime"] = 120000
			entry["inputtimeout"] = int(mist.LiveInputTimeout / time.Second)
		}

		// All stream types use STREAM_PROCESS trigger for per-instance process config.
		// No static processes in wildcard definitions.
		streams[def.GetName()] = entry
	}
	return streams
}

func sourceBalancerBase(base, nodeID string) string {
	nodeID = strings.TrimSpace(nodeID)
	if nodeID == "" {
		return base
	}
	u, err := url.Parse(strings.TrimSpace(base))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return base
	}
	pathPrefix := strings.TrimRight(u.Path, "/")
	rawPrefix := strings.TrimRight(u.EscapedPath(), "/")
	u.Path = pathPrefix + "/source/by-node/" + nodeID
	u.RawPath = rawPrefix + "/source/by-node/" + url.PathEscape(nodeID)
	return u.String()
}

func staleManagedWildcardStreams(current map[string]any) []string {
	if current == nil {
		return nil
	}
	rawStreams, ok := current["streams"].(map[string]any)
	if !ok {
		return nil
	}
	var stale []string
	for name := range rawStreams {
		if isStaleManagedWildcardStream(name) {
			stale = append(stale, name)
		}
	}
	sort.Strings(stale)
	return stale
}

func missingManagedStreams(current map[string]any, expected map[string]map[string]any) []string {
	if len(expected) == 0 {
		return nil
	}
	rawStreams, ok := current["streams"].(map[string]any)
	if !ok {
		rawStreams = map[string]any{}
	}
	missing := make([]string, 0, len(expected))
	for name, desired := range expected {
		currentStream, ok := rawStreams[name]
		if !ok || !managedStreamDefinitionMatches(currentStream, desired) {
			missing = append(missing, name)
		}
	}
	sort.Strings(missing)
	return missing
}

func managedStreamDefinitionMatches(current any, desired map[string]any) bool {
	normalize := func(value any) map[string]any {
		encoded, err := json.Marshal(value)
		if err != nil {
			return nil
		}
		var normalized map[string]any
		if err := json.Unmarshal(encoded, &normalized); err != nil {
			return nil
		}
		return normalized
	}
	got, want := normalize(current), normalize(desired)
	if got == nil || want == nil {
		return false
	}
	for key, wantValue := range want {
		gotValue, present := got[key]
		if !present {
			if wantValue == nil || reflect.ValueOf(wantValue).IsZero() {
				continue
			}
			return false
		}
		if !reflect.DeepEqual(gotValue, wantValue) {
			return false
		}
	}
	return true
}

func isStaleManagedWildcardStream(name string) bool {
	for _, prefix := range []string{"live+", "vod+", "processing+", "pull+", "dvr+"} {
		if strings.HasPrefix(name, prefix) && (name == prefix || strings.Contains(name, "$")) {
			return true
		}
	}
	return false
}

func join(base, path string) string {
	base = strings.TrimRight(base, "/")
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	return base + path
}

func hashSeed(seed *ipcpb.ConfigSeed) string {
	if seed == nil {
		return ""
	}
	// Create a stable representation of seed fields we care about
	flat := struct {
		Node     string                       `json:"n"`
		Lat      float64                      `json:"a"`
		Lon      float64                      `json:"o"`
		Loc      string                       `json:"l"`
		TplIDs   []string                     `json:"t"`
		Capacity *ipcpb.NodeBandwidthCapacity `json:"capacity,omitempty"`
	}{
		Node:     seed.GetNodeId(),
		Lat:      seed.GetLatitude(),
		Lon:      seed.GetLongitude(),
		Loc:      seed.GetLocationName(),
		Capacity: seed.GetCapacity(),
	}
	ids := make([]string, 0, len(seed.GetTemplates()))
	for _, t := range seed.GetTemplates() {
		ids = append(ids, t.GetId())
	}
	sort.Strings(ids)
	flat.TplIDs = ids
	b, _ := json.Marshal(flat)
	sum := sha256.Sum256(b)
	return string(sum[:])
}

func atomicWriteFile(path string, content []byte, mode os.FileMode) error {
	tmp, createErr := os.CreateTemp(filepath.Dir(path), ".frameworks-*")
	if createErr != nil {
		return createErr
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, writeErr := tmp.Write(content); writeErr != nil {
		_ = tmp.Close()
		return writeErr
	}
	if chmodErr := tmp.Chmod(mode); chmodErr != nil {
		_ = tmp.Close()
		return chmodErr
	}
	if syncErr := tmp.Sync(); syncErr != nil {
		_ = tmp.Close()
		return syncErr
	}
	if closeErr := tmp.Close(); closeErr != nil {
		return closeErr
	}
	if renameErr := os.Rename(tmpPath, path); renameErr != nil {
		return renameErr
	}
	dir, openErr := os.Open(filepath.Dir(path))
	if openErr != nil {
		return fmt.Errorf("open parent directory after atomic rename: %w", openErr)
	}
	if syncErr := dir.Sync(); syncErr != nil {
		_ = dir.Close()
		return fmt.Errorf("sync parent directory after atomic rename: %w", syncErr)
	}
	if closeErr := dir.Close(); closeErr != nil {
		return fmt.Errorf("close parent directory after atomic rename: %w", closeErr)
	}
	cleanup = false
	return nil
}
