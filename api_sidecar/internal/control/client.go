package control

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"frameworks/api_sidecar/internal/appconfig"
	sidecarcfg "frameworks/api_sidecar/internal/config"
	"frameworks/api_sidecar/internal/leases"
	"frameworks/api_sidecar/internal/storage"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/nodeidentity"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/restream"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/streamident"

	"github.com/google/uuid"
	"golang.org/x/sync/singleflight"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const foghornInternalServerName = "foghorn.internal"

// controlProtocolVersion is the control-protocol version this sidecar declares to Foghorn at registration.
// Foghorn gates protocol-dependent dispatch on this OBSERVED value. Bump only in lockstep with a wire-contract
// change Foghorn must gate on (and raise the corresponding *StagedProtocolMin there).
//   - Version 1 = honors the staged freeze contract: uploads to the attempt-scoped staging key the presigned PUT
//     targets and echoes the server-minted attempt id as SyncComplete.request_id.
//   - Version 2 = ALSO honors the staged THUMBNAIL contract: the presigned thumbnail PUTs target per-attempt
//     staging keys and this sidecar echoes ThumbnailUploadResponse.attempt_id in ThumbnailUploaded
//     (ThumbnailStagedProtocolMin=2 on Foghorn). Serving it below this version gets no thumbnail mint.
//   - Version 3 = durably records admitted ingest generations and rejects stale drain/push-target
//     commands whose exact source generation no longer owns the local runtime.
//   - Version 4 = signs every registration with the node's persisted Ed25519 identity.
//   - Version 5 = echoes the exact desired push-target revision in activation
//     and deactivation results.
//   - Version 7 = reports the processing jobs it is running in Register, so Foghorn can re-dispatch the
//     jobs a restarted sidecar lost (ProcessingJobInventoryProtocolMin on Foghorn).
//   - Version 8 = honors the video choice carried by restream activation and passes the
//     corresponding media policy to a capable Mist controller.
//   - Version 9 = acknowledges session termination only after verifying Mist session counts.
//   - Version 10 = authorizes a session stop against its live owner waiter and uses local duration budgets.
//   - Version 11 = isolates publisher and relay executions, confirms exact runtime drains,
//     and persists recording source transitions with writer-bound progress and stop reports.
//   - Version 12 = durably rejects delayed admissions for explicitly stopped generations.
//   - Version 13 = echoes the tenant supplied with every processing job result.
//   - Version 14 = uploads every clip and VOD freeze in parts (MultipartFreezeProtocolMin on Foghorn).
//   - Version 15 = runs index jobs and reports index versions (MediaIndexProtocolMin on Foghorn).
//   - Version 16 = checks the addresses of artifact peers and clip sources when it connects, and allows private
//     ones only where Foghorn does (NodeFetchPolicyProtocolMin on Foghorn).
const controlProtocolVersion int32 = 16

// DeleteClipFunc is the function type for clip deletion
type DeleteClipFunc func(clipHash string) (uint64, error)

// DeleteDVRFunc is the function type for DVR deletion
type DeleteDVRFunc func(dvrHash string) (uint64, error)

// DeleteVodFunc is the function type for VOD deletion
type DeleteVodFunc func(vodHash string) (uint64, error)

// ReplacedVodDrop is what a node did with its copies of a previous version
// of a VOD replaced under the same hash.
type ReplacedVodDrop struct {
	FreedBytes uint64
	// Dropped reports that a whole copy of a previous version went.
	Dropped bool
	// Removed reports that anything went: a whole copy, its index or a relay
	// block cache.
	Removed bool
	// HeldSizeBytes is the size of the whole copy the node still holds, 0 for
	// none.
	HeldSizeBytes uint64
	// RelayCacheBytes is what the node still holds in relay block caches of
	// the hash.
	RelayCacheBytes uint64
}

// DropReplacedVodFunc drops a node's copies of a previous version of a VOD
// replaced under the same hash. objectVersion, when set, names the current
// version's stored object (see ipc VodDeleteRequest.current_object_version).
type DropReplacedVodFunc func(vodHash string, currentSize uint64, objectVersion string) (ReplacedVodDrop, error)

type streamConn struct {
	publisher *publisherAdmissionConnection
	stream    ipcpb.HelmsmanControl_ConnectClient
	nodeID    string
	epoch     string
	// ended is closed once this connection's stream has ended; a wait for a reply to something
	// sent on it ends with it.
	ended chan struct{}
	// delivery is how this connection confirms durable outbox rows; see durable_delivery.go.
	delivery *durableDeliveryContract
	// updates is what Foghorn announced for edge updates on this stream; see
	// update_stream.go.
	updates *updateStream
}

// lockedClientStream serializes Send on the single Helmsman→Foghorn control
// stream. gRPC's ClientStream.SendMsg is NOT safe for concurrent goroutines,
// but the Recv loop dispatches handlers as separate goroutines and many
// Request*/Send* helpers (the high-frequency RequestAuthorizeRelayPull among
// them) send on this same bidi stream. Wrapping the stream once at connect and
// storing that wrapper funnels every Send through one cancellable lane with no
// call-site changes. Recv stays on the embedded stream: gRPC allows concurrent
// Send+Recv, only Send+Send is unsafe.
type lockedClientStream struct {
	ipcpb.HelmsmanControl_ConnectClient
	sendOnce sync.Once
	sendLane chan struct{}
	cancel   context.CancelFunc
}

func (s *lockedClientStream) Send(msg *ipcpb.ControlMessage) error {
	return s.sendContext(context.Background(), msg)
}

func (s *lockedClientStream) SendContext(ctx context.Context, msg *ipcpb.ControlMessage) error {
	return s.sendContext(ctx, msg)
}

func (s *lockedClientStream) sendContext(waitCtx context.Context, msg *ipcpb.ControlMessage) error {
	if err := waitCtx.Err(); err != nil {
		return err
	}
	if !s.lockSend(waitCtx) {
		return waitCtx.Err()
	}
	// Cancellation that becomes ready while the lane handoff wins still belongs
	// to the waiter. Once this check passes, the send owns the lane until gRPC
	// completes. A caller deadline may stop waiting for that completion, but only
	// the fixed transport watchdog may recycle the shared stream.
	if err := waitCtx.Err(); err != nil {
		s.unlockSend()
		return err
	}
	callerDeadline, hasCallerDeadline := waitCtx.Deadline()

	var stateMu sync.Mutex
	finished := false
	timedOut := false
	transportTimer := time.AfterFunc(controlStreamSendTimeout, func() {
		stateMu.Lock()
		defer stateMu.Unlock()
		if !finished && s.cancel != nil {
			timedOut = true
			s.cancel()
		}
	})
	result := make(chan error, 1)
	go func() {
		err := s.HelmsmanControl_ConnectClient.Send(msg)
		stateMu.Lock()
		finished = true
		transportTimedOut := timedOut
		stateMu.Unlock()
		transportTimer.Stop()
		s.unlockSend()
		if transportTimedOut {
			// A Send that completed successfully owns the result even if the
			// watchdog won the scheduler race immediately after Send returned.
			// Replaying it would duplicate a write that gRPC already accepted.
			if err == nil {
				result <- nil
				return
			}
			result <- errors.Join(context.DeadlineExceeded, err)
			return
		}
		result <- err
	}()

	if !hasCallerDeadline {
		// Explicit cancellation after lane ownership does not tear down or
		// abandon a send. Runtime and request cancellation remain relevant while
		// waiting for the lane; the transport watchdog bounds an owned write.
		return <-result
	}
	remaining := time.Until(callerDeadline)
	if remaining <= 0 {
		return context.DeadlineExceeded
	}
	callerTimer := time.NewTimer(remaining)
	defer callerTimer.Stop()
	select {
	case err := <-result:
		return err
	case <-callerTimer.C:
		// Prefer a concurrently completed send over reporting a deadline. The
		// buffered result keeps the owner independent if completion comes later.
		select {
		case err := <-result:
			return err
		default:
			return context.DeadlineExceeded
		}
	}
}

func (s *lockedClientStream) lockSend(ctx context.Context) bool {
	s.sendOnce.Do(func() { s.sendLane = make(chan struct{}, 1) })
	select {
	case s.sendLane <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}

func (s *lockedClientStream) unlockSend() {
	<-s.sendLane
}

var (
	activeConn               atomic.Pointer[streamConn]
	controlStreamSendTimeout = 15 * time.Second
)

type ingestGenerationFence struct {
	sync.Mutex
	generation   string
	connectorPID int64
	active       bool
	references   int
	evictPending bool
}

type lockedIngestGenerationFence struct {
	*ingestGenerationFence
	runtimeName string
}

var admittedIngestGenerations = struct {
	sync.Mutex
	byRuntime map[string]*ingestGenerationFence
}{byRuntime: make(map[string]*ingestGenerationFence)}

var (
	ingestGenerationStoreMu sync.RWMutex
	ingestGenerationStore   *storage.IngestGenerationStore
)

// lockIngestFence pins the map entry before waiting for its runtime lock. The global map mutex is
// never held across that wait, so a blocked operation for one runtime cannot convoy other streams.
func lockIngestFence(runtimeName string, create bool) (*lockedIngestGenerationFence, bool) {
	runtimeName = strings.TrimSpace(runtimeName)
	if runtimeName == "" {
		return nil, false
	}
	admittedIngestGenerations.Lock()
	fence := admittedIngestGenerations.byRuntime[runtimeName]
	if fence == nil && create {
		fence = &ingestGenerationFence{}
		admittedIngestGenerations.byRuntime[runtimeName] = fence
	}
	if fence != nil {
		fence.references++
	}
	admittedIngestGenerations.Unlock()
	if fence == nil {
		return nil, false
	}
	fence.Lock()
	return &lockedIngestGenerationFence{ingestGenerationFence: fence, runtimeName: runtimeName}, true
}

func (f *lockedIngestGenerationFence) Unlock() {
	f.ingestGenerationFence.Unlock()
	admittedIngestGenerations.Lock()
	f.references--
	if f.references == 0 && f.evictPending {
		f.Lock()
		if !f.active && admittedIngestGenerations.byRuntime[f.runtimeName] == f.ingestGenerationFence {
			delete(admittedIngestGenerations.byRuntime, f.runtimeName)
		}
		f.evictPending = false
		f.ingestGenerationFence.Unlock()
	}
	admittedIngestGenerations.Unlock()
}

// RecordAdmittedIngestGeneration records the generation returned with an accepted PUSH_REWRITE.
// After stream end the value becomes a bounded tombstone that lets late control commands prove
// they still target the exact local publisher generation they were created for.
func RecordAdmittedIngestGeneration(runtimeName, generation string, connectorPID int64) error {
	return recordAdmittedIngestGeneration(runtimeName, generation, connectorPID, "")
}

// recordAdmittedIngestGeneration also remembers which runtime the admitting stream key (by digest)
// went into, so that key's next PUSH_REWRITE is ordered after this runtime's end triggers.
func recordAdmittedIngestGeneration(runtimeName, generation string, connectorPID int64, admissionKey string) error {
	runtimeName = strings.TrimSpace(runtimeName)
	generation = strings.TrimSpace(generation)
	if runtimeName == "" || generation == "" || connectorPID <= 0 {
		return errors.New("accepted ingest requires runtime, generation, and positive connector PID")
	}
	fence, _ := lockIngestFence(runtimeName, true)
	defer fence.Unlock()
	ingestGenerationStoreMu.RLock()
	store := ingestGenerationStore
	ingestGenerationStoreMu.RUnlock()
	if store != nil {
		if err := store.PutAdmission(runtimeName, generation, connectorPID, admissionKey); err != nil {
			return err
		}
	}
	fence.generation = generation
	fence.connectorPID = connectorPID
	fence.active = true
	rememberAdmittedRuntime(admissionKey, runtimeName)
	return nil
}

// MarkAdmittedIngestGenerationEnded converts the current generation to a bounded tombstone after
// PUSH_INPUT_CLOSE is durably accepted. The in-memory value remains available for reordered
// commands, while the disk store can age/cap ended runtimes without evicting active publishers.
func MarkAdmittedIngestGenerationEnded(runtimeName string, connectorPID int64) error {
	return markAdmittedIngestGenerationEnded(runtimeName, "", connectorPID)
}

// MarkAdmittedIngestGenerationEndedExact tombstones only the exact admitted generation. Runtime
// absence reconciliation uses this after Foghorn acknowledges its event-time-fenced retirement; a
// delayed acknowledgement must not end a replacement generation even if Mist reuses a connector PID.
func MarkAdmittedIngestGenerationEndedExact(runtimeName, generation string, connectorPID int64) error {
	generation = strings.TrimSpace(generation)
	if generation == "" {
		return errors.New("ended ingest requires generation")
	}
	return markAdmittedIngestGenerationEnded(runtimeName, generation, connectorPID)
}

func markAdmittedIngestGenerationEnded(runtimeName, expectedGeneration string, connectorPID int64) error {
	runtimeName = strings.TrimSpace(runtimeName)
	if runtimeName == "" || connectorPID <= 0 {
		return errors.New("ended ingest requires runtime and positive connector PID")
	}
	fence, ok := lockIngestFence(runtimeName, false)
	if !ok {
		return nil
	}
	if fence.generation == "" {
		fence.Unlock()
		return nil
	}
	ingestGenerationStoreMu.RLock()
	store := ingestGenerationStore
	ingestGenerationStoreMu.RUnlock()
	if connectorPID != fence.connectorPID || (expectedGeneration != "" && expectedGeneration != fence.generation) {
		fence.Unlock()
		return nil
	}
	if store != nil {
		if err := store.MarkEnded(runtimeName, fence.generation, connectorPID); err != nil {
			fence.Unlock()
			return err
		}
	}
	fence.active = false
	fence.Unlock()
	if store != nil {
		store.SchedulePrune(func(evicted []string, maintenanceErr error) {
			evictInMemoryGenerationFences(evicted)
			if maintenanceErr != nil && pkgLogger != nil {
				pkgLogger.WithError(maintenanceErr).Warn("Ingest generation tombstone maintenance failed; automatic retry scheduled")
			}
		})
	}
	return nil
}

// AdmittedIngestGeneration is the persisted local identity of a runtime Helmsman approved.
type AdmittedIngestGeneration struct {
	RuntimeName  string
	Generation   string
	ConnectorPID int64
	UpdatedAt    time.Time
}

// ActiveAdmittedIngestGenerations returns a stable snapshot for authoritative Mist-runtime
// reconciliation. The persistent store is the source so the snapshot survives Helmsman restarts.
func ActiveAdmittedIngestGenerations() ([]AdmittedIngestGeneration, error) {
	ingestGenerationStoreMu.RLock()
	store := ingestGenerationStore
	ingestGenerationStoreMu.RUnlock()
	if store == nil {
		return nil, nil
	}
	records, err := store.Load()
	if err != nil {
		return nil, err
	}
	active := make([]AdmittedIngestGeneration, 0, len(records))
	for _, record := range records {
		if !record.Active {
			continue
		}
		active = append(active, AdmittedIngestGeneration{
			RuntimeName:  record.RuntimeName,
			Generation:   record.Generation,
			ConnectorPID: record.ConnectorPID,
			UpdatedAt:    time.UnixMilli(record.UpdatedAt),
		})
	}
	sort.Slice(active, func(i, j int) bool {
		return active[i].RuntimeName < active[j].RuntimeName
	})
	return active, nil
}

func initIngestGenerationStore(logger logging.Logger) {
	store, err := storage.NewIngestGenerationStore(storage.DefaultIngestGenerationStorePath())
	if err != nil {
		logger.WithError(err).Fatal("Failed to open ingest-generation fence store")
		return
	}
	records, err := store.Load()
	if err != nil {
		logger.WithError(err).Fatal("Failed to load ingest-generation fence store")
		return
	}
	rehydrateIngestGenerationFences(records)
	ingestGenerationStoreMu.Lock()
	ingestGenerationStore = store
	ingestGenerationStoreMu.Unlock()
	logger.WithField("generation_fences", len(records)).Info("Rehydrated persisted ingest-generation fences")
}

func rehydrateIngestGenerationFences(records map[string]storage.IngestGenerationRecord) {
	for runtimeName, record := range records {
		fence, _ := lockIngestFence(runtimeName, true)
		fence.generation = record.Generation
		fence.connectorPID = record.ConnectorPID
		fence.active = record.Active
		fence.Unlock()
		rememberAdmittedRuntime(record.AdmissionKey, runtimeName)
	}
}

func evictInMemoryGenerationFences(runtimeNames []string) {
	forgetAdmittedRuntimes(runtimeNames)
	for _, runtimeName := range runtimeNames {
		admittedIngestGenerations.Lock()
		fence := admittedIngestGenerations.byRuntime[runtimeName]
		if fence != nil {
			if fence.references > 0 {
				fence.evictPending = true
			} else {
				fence.Lock()
				if !fence.active {
					delete(admittedIngestGenerations.byRuntime, runtimeName)
				}
				fence.Unlock()
			}
		}
		admittedIngestGenerations.Unlock()
	}
}

func admittedIngestGeneration(runtimeName string) (string, bool) {
	fence, ok := lockIngestFence(runtimeName, false)
	if !ok {
		return "", false
	}
	generation := fence.generation
	fence.Unlock()
	return generation, generation != ""
}

func getStream() ipcpb.HelmsmanControl_ConnectClient {
	c := getConnection()
	if c == nil {
		return nil
	}
	return c.stream
}

func getConnection() *streamConn {
	return activeConn.Load()
}

func getNodeID() string {
	c := activeConn.Load()
	if c == nil {
		return ""
	}
	return c.nodeID
}

// GetNodeID returns the current node ID from the active control stream connection.
func GetNodeID() string {
	return getNodeID()
}

func storeConn(stream ipcpb.HelmsmanControl_ConnectClient, nodeID string) *streamConn {
	conn := newStreamConn(stream, nodeID)
	publishConn(conn)
	return conn
}

func newStreamConn(stream ipcpb.HelmsmanControl_ConnectClient, nodeID string) *streamConn {
	return &streamConn{stream: stream, nodeID: nodeID, epoch: uuid.NewString(), ended: make(chan struct{}), delivery: newDurableDeliveryContract(), updates: newUpdateStream(), publisher: &publisherAdmissionConnection{}}
}

func publishConn(conn *streamConn) {
	activeConn.Store(conn)
}

func updateConnNodeID(conn *streamConn, nodeID string) {
	if conn == nil || strings.TrimSpace(nodeID) == "" {
		return
	}
	updated := &streamConn{stream: conn.stream, nodeID: nodeID, epoch: conn.epoch, ended: conn.ended, delivery: conn.delivery, updates: conn.updates, publisher: conn.publisher}
	activeConn.CompareAndSwap(conn, updated)
}

func clearConn() {
	activeConn.Store(nil)
}

// Global state for metrics streaming
var (
	pkgLogger      logging.Logger
	currentConfig  *sidecarcfg.HelmsmanConfig
	onSeed         func()
	onStorageWrite func()
	deleteClipFn   DeleteClipFunc
	deleteDVRFn    DeleteDVRFunc
	deleteVodFn    DeleteVodFunc
	dropReplacedFn DropReplacedVodFunc

	blockingGraceMs     int
	streamReconnected   = make(chan struct{})
	streamReconnectedM  sync.Mutex
	onControlConnected  func()
	onControlConnectedM sync.Mutex

	disconnectNotify   = make(chan struct{})
	disconnectNotifyMu sync.Mutex

	jitterRandMu sync.Mutex
	jitterRand   = rand.New(rand.NewSource(time.Now().UnixNano()))

	// Outbox for messages that failed to send during disconnect.
	// Drained on reconnect after successful re-registration.
	outboxMu  sync.Mutex
	outbox    []*ipcpb.ControlMessage
	maxOutbox = 100

	// Serializes durable-file transitions (.pb pending -> .sent in flight ->
	// removal once the connection's delivery contract confirms the row).
	durableOutboxMu           sync.Mutex
	durableOutboxReadFile     = os.ReadFile
	durableOutboxReadFailures = make(map[string]int)
)

const (
	blockingTriggerTimeout           = mist.PublisherResponseTimeout
	lifecycleReconciliationTimeout   = 30 * time.Second
	mistTriggerTransportSendTimeout  = 5 * time.Second
	maxBlockingAttempts              = 3
	reconnectJitterPct               = 25
	durableOutboxQuarantineRetention = 30 * 24 * time.Hour
	durableOutboxReadFailureLimit    = 3
)

// desiredStateComponentApplyTimeout covers one component until it first changes
// its installed files. The steps after that have their own limits. Tests
// replace it.
var desiredStateComponentApplyTimeout = 30 * time.Minute

func blockingTimeoutForTrigger(triggerType string) time.Duration {
	if triggerType == string(mist.TriggerStreamLifecycle) {
		return lifecycleReconciliationTimeout
	}
	return blockingTriggerTimeout
}

// SetOnSeed sets a callback invoked when Foghorn requests immediate JSON seed
func SetOnSeed(cb func()) {
	onSeed = cb
}

// SetOnStorageWrite sets a callback for successful local storage writes.
func SetOnStorageWrite(cb func()) {
	onStorageWrite = cb
}

// SetDeleteClipHandler sets the callback for clip deletion
func SetDeleteClipHandler(fn DeleteClipFunc) {
	deleteClipFn = fn
}

// SetDeleteDVRHandler sets the callback for DVR deletion
func SetDeleteDVRHandler(fn DeleteDVRFunc) {
	deleteDVRFn = fn
}

// SetDeleteVodHandler sets the callback for VOD deletion
func SetDeleteVodHandler(fn DeleteVodFunc) {
	deleteVodFn = fn
}

// SetDropReplacedVodHandler sets the callback for dropping a replaced VOD version
func SetDropReplacedVodHandler(fn DropReplacedVodFunc) {
	dropReplacedFn = fn
}

var (
	activeProcessingJobsMu sync.Mutex
	activeProcessingJobs   func() []string
)

// SetActiveProcessingJobsProvider sets the source of the processing job ids
// reported in Register.
func SetActiveProcessingJobsProvider(fn func() []string) {
	activeProcessingJobsMu.Lock()
	activeProcessingJobs = fn
	activeProcessingJobsMu.Unlock()
}

// liveIngestGenerationsForRegister lists the publisher generations this sidecar admitted and has not
// seen end, for Register. The persisted store is the source (not Mist) because it is the record of
// which Foghorn session owns each local publisher: a generation whose publisher vanished from Mist
// while the control connection was down is still listed, and the Mist absence reconciler ends it
// through INGEST_RUNTIME_ABSENT once the connection is back. reported=false means the store is
// missing or unreadable; Foghorn must not read an empty list as "no live publishers" then.
func liveIngestGenerationsForRegister() (generations []*ipcpb.LiveIngestGeneration, reported bool) {
	ingestGenerationStoreMu.RLock()
	store := ingestGenerationStore
	ingestGenerationStoreMu.RUnlock()
	if store == nil {
		return nil, false
	}
	active, err := ActiveAdmittedIngestGenerations()
	if err != nil {
		if pkgLogger != nil {
			pkgLogger.WithError(err).Warn("Cannot read admitted ingest generations for registration; Foghorn will not reconcile this node's ingest sessions")
		}
		return nil, false
	}
	generations = make([]*ipcpb.LiveIngestGeneration, 0, len(active))
	for _, record := range active {
		generations = append(generations, &ipcpb.LiveIngestGeneration{
			RuntimeName:  record.RuntimeName,
			Generation:   record.Generation,
			ConnectorPid: record.ConnectorPID,
		})
	}
	return generations, true
}

func activeProcessingJobIDsForRegister() []string {
	activeProcessingJobsMu.Lock()
	fn := activeProcessingJobs
	activeProcessingJobsMu.Unlock()
	if fn == nil {
		return nil
	}
	return fn()
}

// SetOnControlConnected sets a callback that runs after each successful
// registration with Foghorn and before queued control messages are drained.
func SetOnControlConnected(fn func()) {
	onControlConnectedM.Lock()
	onControlConnected = fn
	onControlConnectedM.Unlock()
}

func notifyControlConnected() {
	onControlConnectedM.Lock()
	fn := onControlConnected
	onControlConnectedM.Unlock()
	if fn != nil {
		go fn()
	}
}

// Start launches the Helmsman control client and maintains the stream to Foghorn
func Start(logger logging.Logger, cfg *sidecarcfg.HelmsmanConfig) {
	pkgLogger = logger
	currentConfig = cfg
	blockingGraceMs = cfg.BlockingGraceMs
	if blockingGraceMs > 0 {
		logger.WithField("grace_ms", blockingGraceMs).Info("Blocking trigger grace period enabled")
	}
	// Recover local completion state before any control-plane connection is
	// attempted. This keeps crash cleanup and uncertain-send replay independent
	// of Foghorn availability; reconnect repeats the preparation for its epoch.
	if err := prepareDurableOutboxAtStartup(); err != nil {
		logger.WithError(err).Error("Failed to prepare durable control outbox at startup")
	}
	initTriggerForwarder(logger)
	initIngestGenerationStore(logger)
	// Recover managed-stream ownership from Mist's persisted config so
	// Foghorn-issued Retract commands work across sidecar restarts.
	HydrateAppliedManagedStreamsFromMist(logger)
	go checkInstalledMist("")
	dialer := &controlDialer{
		addrs:  parseControlAddrs(cfg.FoghornControlAddr),
		lookup: net.DefaultResolver.LookupHost,
		connect: func(endpoint controlEndpoint) error {
			return runClient(endpoint, logger)
		},
		logger: logger,
	}
	go dialer.run()
}

// GetCurrentNodeID returns the current node ID for building triggers
func GetCurrentNodeID() string {
	return getNodeID()
}

// MistTriggerResult carries the full response from Foghorn for blocking triggers
type MistTriggerResult struct {
	Response         string
	Abort            bool
	Action           ipcpb.MistTriggerAction
	Reason           string
	ErrorCode        ipcpb.IngestErrorCode
	IngestGeneration string
	// Forwarded reports that the trigger reached the control stream at least once, so Foghorn may
	// have acted on it whatever this result says.
	Forwarded bool
}

// GetReason is Foghorn's reason for its answer, or "" when there is no answer.
func (r *MistTriggerResult) GetReason() string {
	if r == nil {
		return ""
	}
	return r.Reason
}

// SendMistTrigger forwards a typed MistServer trigger to Foghorn and returns response for blocking triggers
func SendMistTrigger(mistTrigger *ipcpb.MistTrigger, logger logging.Logger) (*MistTriggerResult, error) {
	return SendMistTriggerContext(context.Background(), mistTrigger, logger)
}

// SendMistTriggerContext forwards a trigger while honoring the originating HTTP request lifetime.
func SendMistTriggerContext(ctx context.Context, mistTrigger *ipcpb.MistTrigger, logger logging.Logger) (result *MistTriggerResult, err error) {
	triggerType := mistTrigger.TriggerType
	if !mistTrigger.Blocking {
		sendCtx, cancel := boundedMistTriggerSendContext(ctx, mistTriggerTransportSendTimeout)
		defer cancel()
		if err := sendMistTriggerOnceContext(sendCtx, triggerType, mistTrigger); err != nil {
			return &MistTriggerResult{Abort: true, ErrorCode: ipcpb.IngestErrorCode_INGEST_ERROR_INTERNAL}, err
		}
		return &MistTriggerResult{}, nil
	}

	forwarded := false
	defer func() {
		if result != nil {
			result.Forwarded = forwarded
		}
	}()
	attempts := max(maxBlockingAttempts, 1)
	deadline := time.Now().Add(blockingTimeoutForTrigger(triggerType))
	if requestDeadline, ok := ctx.Deadline(); ok && requestDeadline.Before(deadline) {
		deadline = requestDeadline
	}
	var admissionKey string
	if triggerType == string(mist.TriggerPushRewrite) {
		mistTrigger.PublisherDeadline = timestamppb.New(deadline)
		admissionKey = pushAdmissionKey(mistTrigger.GetPushRewrite().GetStreamName())
		if err := awaitPushRewriteCausalOrder(ctx, deadline, mistTrigger, logger); err != nil {
			TriggersSent.WithLabelValues(triggerType, "prior_end_undelivered").Inc()
			return &MistTriggerResult{Abort: true, ErrorCode: ipcpb.IngestErrorCode_INGEST_ERROR_TIMEOUT}, err
		}
	}

	if triggerType == string(mist.TriggerPushRewrite) {
		if connection := getConnection(); connection != nil && connection.publisher != nil {
			if session := connection.publisher.session.Load(); session != nil {
				forwarded = true
				return sendPublisherAdmission(ctx, deadline, connection, session, mistTrigger, admissionKey)
			}
		}
	}

	var lastErr error
	for attempt := 1; attempt <= attempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return &MistTriggerResult{Abort: true, ErrorCode: ipcpb.IngestErrorCode_INGEST_ERROR_TIMEOUT}, err
		}
		if time.Now().After(deadline) {
			break
		}

		stream := getStream()
		registering := stream == nil && controlRegistrationPending.Load()
		if stream == nil && (blockingGraceMs > 0 || registering) {
			remaining := time.Until(deadline)
			if remaining <= 0 {
				break
			}
			grace := min(time.Duration(blockingGraceMs)*time.Millisecond, remaining)
			if registering {
				// A registered connection is published right after its first node lifecycle
				// report, which Foghorn needs before it can admit anything to this node.
				grace = remaining
			}
			stream = waitForReconnection(grace)
			if stream == nil && registering {
				logger.WithFields(logging.Fields{"trigger_type": triggerType, "request_id": mistTrigger.GetRequestId()}).
					Warn("Blocking trigger not forwarded: the new control connection did not finish its first node lifecycle report within the trigger's budget")
			}
		}
		if time.Now().After(deadline) {
			break
		}
		var disconnectCh <-chan struct{}
		if stream != nil {
			stream, disconnectCh = streamWithDisconnectWatch()
		}
		if stream == nil {
			TriggersSent.WithLabelValues(triggerType, "stream_disconnected").Inc()
			BlockingTriggerRetries.WithLabelValues(triggerType, "stream_disconnected").Inc()
			lastErr = fmt.Errorf("gRPC control stream not connected")
			continue
		}

		// Register response channel BEFORE send — same pattern as RequestFreezePermission.
		// The buffered channel catches Foghorn's reply even if it arrives before the select.
		responseCh := make(chan *ipcpb.MistTriggerResponse, 1)
		pendingMutex <- struct{}{}
		pendingMistTriggers[mistTrigger.RequestId] = pendingMistTrigger{
			responseCh:   responseCh,
			triggerType:  triggerType,
			admissionKey: admissionKey,
		}
		<-pendingMutex

		sendCtx, cancel := context.WithDeadline(context.Background(), deadline)
		sendErr := sendMistTriggerOnStream(sendCtx, stream, triggerType, mistTrigger)
		cancel()
		if sendErr != nil {
			pendingMutex <- struct{}{}
			delete(pendingMistTriggers, mistTrigger.RequestId)
			<-pendingMutex
			BlockingTriggerRetries.WithLabelValues(triggerType, "send_error").Inc()
			lastErr = sendErr
			continue
		}
		forwarded = true

		remaining := time.Until(deadline)
		if remaining <= 0 {
			pendingMutex <- struct{}{}
			delete(pendingMistTriggers, mistTrigger.RequestId)
			<-pendingMutex
			break
		}
		awaited, awaitErr := awaitMistTriggerResponseContext(ctx, responseCh, mistTrigger.RequestId, remaining, disconnectCh)
		if awaitErr == nil {
			return awaited, nil
		}
		if errors.Is(awaitErr, errStreamDisconnected) {
			BlockingTriggerRetries.WithLabelValues(triggerType, "stream_disconnected").Inc()
			lastErr = awaitErr
			continue
		}
		return awaited, awaitErr
	}

	TriggersSent.WithLabelValues(triggerType, "exhausted").Inc()
	if lastErr == nil {
		lastErr = fmt.Errorf("blocking trigger attempts exhausted")
	}
	return &MistTriggerResult{Abort: true, ErrorCode: ipcpb.IngestErrorCode_INGEST_ERROR_TIMEOUT}, lastErr
}

func boundedMistTriggerSendContext(parent context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if timeout <= 0 {
		return context.WithCancel(parent)
	}
	return context.WithTimeout(parent, timeout)
}

type pendingMistTrigger struct {
	responseCh  chan *ipcpb.MistTriggerResponse
	triggerType string
	// admissionKey is the stream-key digest of a PUSH_REWRITE, recorded with the runtime it is
	// admitted into.
	admissionKey string
}

// pendingMistTriggers tracks blocking trigger requests waiting for responses.
// The trigger type is part of the pending request because only an accepted
// PUSH_REWRITE response carries ingest-generation identity.
var (
	pendingMistTriggers = make(map[string]pendingMistTrigger)
	pendingMutex        = make(chan struct{}, 1) // Simple mutex using buffered channel
)

var errStreamDisconnected = errors.New("gRPC control stream disconnected")

const (
	// How long requests already sent get to be answered after Foghorn says it is
	// going away, before the stream is closed under them. Each of them holds a
	// Mist trigger whose whole budget is four seconds.
	goingAwayDrain = 2 * time.Second
	// For this long after the notice the client redials about once a second
	// instead of backing off. The other instances of the cell are dialed at once;
	// this pace applies once every instance has refused, and in a cell of one it
	// is the same instance coming back, which takes seconds, not the doubling
	// backoff.
	goingAwayRedialWindow   = 20 * time.Second
	goingAwayRedialInterval = time.Second
)

// errFoghornGoingAway ends a connection whose Foghorn announced it is shutting
// down. It is not a failure: the node reconnects at once to another instance.
var errFoghornGoingAway = errors.New("foghorn announced it is going away")

// awaitInFlightMistTriggers waits until every blocking trigger already sent has
// been answered, or the drain runs out.
func awaitInFlightMistTriggers(limit time.Duration) {
	deadline := time.Now().Add(limit)
	for time.Now().Before(deadline) {
		pendingMutex <- struct{}{}
		inFlight := len(pendingMistTriggers)
		<-pendingMutex
		if inFlight == 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// nextReconnectDelay decides how long the client waits before dialing again.
// goingAwayAt is when Foghorn last announced it was going away (zero if never).
func nextReconnectDelay(backoff time.Duration, goingAwayAt, now time.Time, firstAfterNotice bool) time.Duration {
	if !goingAwayAt.IsZero() && now.Sub(goingAwayAt) < goingAwayRedialWindow {
		if firstAfterNotice {
			// Spread a cell's worth of nodes over a short moment instead of having
			// them all dial the surviving instances in the same millisecond.
			return applyJitter(goingAwayRedialInterval/4, 100) / 2
		}
		return applyJitter(goingAwayRedialInterval, reconnectJitterPct)
	}
	return applyJitter(backoff, reconnectJitterPct)
}

func offerResponse[T any](ch chan<- T, response T) {
	select {
	case ch <- response:
	default:
		ControlResponseDrops.WithLabelValues("late_or_duplicate").Inc()
	}
}

func sendMistTriggerOnce(triggerType string, mistTrigger *ipcpb.MistTrigger) error {
	return sendMistTriggerOnceContext(context.Background(), triggerType, mistTrigger)
}

func sendMistTriggerOnceContext(ctx context.Context, triggerType string, mistTrigger *ipcpb.MistTrigger) error {
	return sendMistTriggerOnStream(ctx, getStream(), triggerType, mistTrigger)
}

func sendMistTriggerOnStream(ctx context.Context, stream ipcpb.HelmsmanControl_ConnectClient, triggerType string, mistTrigger *ipcpb.MistTrigger) error {
	if stream == nil {
		TriggersSent.WithLabelValues(triggerType, "stream_disconnected").Inc()
		return fmt.Errorf("gRPC control stream not connected")
	}

	msg := &ipcpb.ControlMessage{
		SentAt:  timestamppb.Now(),
		Payload: &ipcpb.ControlMessage_MistTrigger{MistTrigger: mistTrigger},
	}

	var err error
	if contextStream, ok := stream.(interface {
		SendContext(context.Context, *ipcpb.ControlMessage) error
	}); ok {
		err = contextStream.SendContext(ctx, msg)
	} else {
		err = stream.Send(msg)
	}
	if err != nil {
		TriggersSent.WithLabelValues(triggerType, "send_error").Inc()
		return fmt.Errorf("failed to send MistTrigger: %w", err)
	}

	TriggersSent.WithLabelValues(triggerType, "sent").Inc()
	return nil
}

// awaitMistTriggerResponse waits on a pre-registered response channel.
// The channel must be created and inserted into pendingMistTriggers BEFORE
// the trigger is sent — otherwise a fast Foghorn reply races the registration.
func awaitMistTriggerResponse(responseCh chan *ipcpb.MistTriggerResponse, requestID string, timeout time.Duration) (*MistTriggerResult, error) {
	_, disconnectCh := streamWithDisconnectWatch()
	return awaitMistTriggerResponseContext(context.Background(), responseCh, requestID, timeout, disconnectCh)
}

// streamWithDisconnectWatch returns the active stream together with a channel that is closed no
// later than that stream's disconnect. A stream is cleared before notifyDisconnect closes the
// channel, so a channel taken before the stream is read and still open after it cannot miss that
// stream's disconnect, even one that happens while a trigger is still being sent on it.
func streamWithDisconnectWatch() (ipcpb.HelmsmanControl_ConnectClient, <-chan struct{}) {
	for {
		disconnectNotifyMu.Lock()
		disconnectCh := disconnectNotify
		disconnectNotifyMu.Unlock()
		stream := getStream()
		select {
		case <-disconnectCh:
		default:
			return stream, disconnectCh
		}
	}
}

// awaitMistTriggerResponseContext waits for the response, the context, the timeout, or
// disconnectCh, which must come from streamWithDisconnectWatch for the stream the trigger was sent on.
func awaitMistTriggerResponseContext(ctx context.Context, responseCh chan *ipcpb.MistTriggerResponse, requestID string, timeout time.Duration, disconnectCh <-chan struct{}) (*MistTriggerResult, error) {
	select {
	case response := <-responseCh:
		pendingMutex <- struct{}{}
		delete(pendingMistTriggers, requestID)
		<-pendingMutex

		return mistTriggerResultFromResponse(response), nil
	case <-ctx.Done():
		if response, claimed := releasePendingMistTrigger(requestID, responseCh); claimed {
			return mistTriggerResultFromResponse(response), ctx.Err()
		}
		return &MistTriggerResult{Abort: true, ErrorCode: ipcpb.IngestErrorCode_INGEST_ERROR_TIMEOUT}, ctx.Err()
	case <-disconnectCh:
		if response, claimed := releasePendingMistTrigger(requestID, responseCh); claimed {
			return mistTriggerResultFromResponse(response), nil
		}
		return &MistTriggerResult{
			Abort:     true,
			ErrorCode: ipcpb.IngestErrorCode_INGEST_ERROR_INTERNAL,
		}, errStreamDisconnected
	case <-time.After(timeout):
		if response, claimed := releasePendingMistTrigger(requestID, responseCh); claimed {
			return mistTriggerResultFromResponse(response), nil
		}
		return &MistTriggerResult{
			Abort:     true,
			ErrorCode: ipcpb.IngestErrorCode_INGEST_ERROR_TIMEOUT,
		}, fmt.Errorf("timeout waiting for MistTrigger response")
	}
}

// claimedResponseWait bounds how long a waiter whose deadline passed waits for the response that
// handleMistTriggerResponse already took from the pending table. The handler only persists an
// accepted ingest generation before offering it, so the wait is one local fsync.
const claimedResponseWait = 2 * time.Second

// releasePendingMistTrigger ends a wait that stopped before a response was received. If the pending
// entry is still registered it is removed, and a response arriving later finds no waiter. If
// handleMistTriggerResponse already took it, a response is on its way to responseCh: the handler may
// already have applied it (an accepted PUSH_REWRITE's generation is persisted before the offer), so
// the waiter receives it instead of discarding an answer its node has acted on.
func releasePendingMistTrigger(requestID string, responseCh chan *ipcpb.MistTriggerResponse) (*ipcpb.MistTriggerResponse, bool) {
	pendingMutex <- struct{}{}
	_, pending := pendingMistTriggers[requestID]
	if pending {
		delete(pendingMistTriggers, requestID)
	}
	<-pendingMutex
	if pending {
		return nil, false
	}
	select {
	case response := <-responseCh:
		return response, true
	case <-time.After(claimedResponseWait):
		return nil, false
	}
}

func mistTriggerResultFromResponse(response *ipcpb.MistTriggerResponse) *MistTriggerResult {
	return &MistTriggerResult{
		Response:         response.Response,
		Abort:            response.Abort || response.GetAction() == ipcpb.MistTriggerAction_MIST_TRIGGER_ACTION_DENY,
		Action:           response.GetAction(),
		Reason:           response.GetReason(),
		ErrorCode:        response.ErrorCode,
		IngestGeneration: response.GetIngestGeneration(),
	}
}

// handleMistTriggerResponse processes MistTriggerResponse messages from the stream
func handleMistTriggerResponse(response *ipcpb.MistTriggerResponse) {
	if response == nil {
		return
	}
	pendingMutex <- struct{}{}
	pending, exists := pendingMistTriggers[response.GetRequestId()]
	if exists {
		delete(pendingMistTriggers, response.GetRequestId())
	}
	<-pendingMutex
	if !exists {
		return
	}

	acceptedPush := pending.triggerType == string(mist.TriggerPushRewrite) &&
		!response.GetAbort() &&
		response.GetAction() != ipcpb.MistTriggerAction_MIST_TRIGGER_ACTION_DENY
	if acceptedPush {
		// Record before releasing the waiting HTTP handler. The Recv loop may immediately observe a
		// queued control command after this response; updating synchronously makes stream ordering a
		// generation fence even before the PUSH_REWRITE handler returns the approval to Mist.
		if err := recordAdmittedIngestGeneration(response.GetResponse(), response.GetIngestGeneration(), response.GetIngestConnectorPid(), pending.admissionKey); err != nil {
			if pkgLogger != nil {
				pkgLogger.WithError(err).WithField("runtime_name", response.GetResponse()).Error("Failed to persist accepted ingest generation; refusing publisher")
			}
			response.Abort = true
			response.Response = ""
			response.ErrorCode = ipcpb.IngestErrorCode_INGEST_ERROR_INTERNAL
		}
	}
	// The waiter consumes exactly one response. A duplicate or late response
	// must never block the synchronous Recv loop and stall every control message.
	offerResponse(pending.responseCh, response)
}

// handleDesiredStateUpdate applies an update and delivers its result. ctx ends
// with the control connection that delivered the update. A component that has
// not changed anything by then fails, and so do the ones after it. One that has
// goes on. The result has every component, and can be sent on a later
// connection.
//
// requestID names Foghorn's attempt. An attempt that arrives again is not run
// again: its result is. Updates without an id are separate attempts.
func handleDesiredStateUpdate(ctx context.Context, logger logging.Logger, requestID string, update *ipcpb.DesiredStateUpdate, send func(*ipcpb.ControlMessage) error) {
	if update == nil {
		return
	}
	attempt, first := updateAttempts.begin(requestID)
	if !first {
		<-attempt.done
		deliverDesiredStateResult(updateResultMessage(requestID, proto.CloneOf(attempt.result)), false, logger, send)
		return
	}
	result := &ipcpb.UpdateApplyResult{
		NodeId:        update.GetNodeId(),
		TargetRelease: update.GetTargetRelease(),
	}
	restartSelf := false
	for _, component := range update.GetComponents() {
		if component == nil {
			continue
		}
		applyResult := &ipcpb.ComponentApplyResult{
			Component: component.GetComponent(),
			Version:   component.GetVersion(),
		}
		if component.GetDrainRequired() {
			// A refusal below installs nothing.
			applyResult.ProvenUnchanged = true
			switch {
			case strings.TrimSpace(update.GetCordonToken()) == "":
				applyResult.Detail = "drain-required update missing cordon token"
				result.Components = append(result.Components, applyResult)
				continue
			case update.GetCordonTokenExpiresAt() == nil:
				applyResult.Detail = "drain-required update missing cordon token expiry"
				result.Components = append(result.Components, applyResult)
				continue
			case !update.GetCordonTokenExpiresAt().AsTime().After(time.Now()):
				applyResult.Detail = "drain-required update cordon token expired"
				result.Components = append(result.Components, applyResult)
				continue
			}
		}
		applyCtx, cancel := context.WithTimeout(ctx, desiredStateComponentApplyTimeout)
		outcome := applyUpdateComponent(applyCtx, component)
		cancel()
		applyResult.Success = outcome.Success
		applyResult.Detail = outcome.Detail
		applyResult.ProvenUnchanged = !outcome.Success && outcome.Unchanged
		if outcome.Success && strings.TrimSpace(component.GetComponent()) == "mist" {
			applyResult.MistPackageProof = checkInstalledMist(requestID)
		}
		if outcome.RestartSelf {
			restartSelf = true
		}
		result.Components = append(result.Components, applyResult)
	}
	fields := logging.Fields{
		"node_id":        result.GetNodeId(),
		"target_release": result.GetTargetRelease(),
		"components":     len(result.GetComponents()),
	}
	updateAttempts.finish(requestID, attempt, proto.CloneOf(result))
	// Blocked log output must not hold up the result or a restart that waits
	// for it, nor the next update.
	logWithoutWaiting(logger, func() {
		logger.WithFields(fields).Info("Processed desired state update")
	})
	deliverDesiredStateResult(updateResultMessage(requestID, result), restartSelf, logger, send)
}

func updateResultMessage(requestID string, result *ipcpb.UpdateApplyResult) *ipcpb.ControlMessage {
	return &ipcpb.ControlMessage{
		RequestId: requestID,
		SentAt:    timestamppb.Now(),
		Payload:   &ipcpb.ControlMessage_UpdateApplyResult{UpdateApplyResult: result},
	}
}

func sendDesiredStateResult(msg *ipcpb.ControlMessage, restartSelf bool, logger logging.Logger, send func(*ipcpb.ControlMessage) error) bool {
	err := send(msg)
	if err == nil {
		return restartSelf
	}
	if durableControlWasPersisted(err) {
		if logger != nil {
			logger.WithError(err).WithField("request_id", msg.GetRequestId()).Warn("Desired state update result was not delivered immediately")
		}
		return restartSelf
	}
	if controlDeliveryUsedFallback(err) {
		return false
	}
	if durableErr := enqueueDurableOutbox(msg); durableErr == nil {
		if logger != nil {
			logger.WithError(err).WithField("request_id", msg.GetRequestId()).Warn("Persisted desired state update result after delivery failure")
		}
		return restartSelf
	} else if logger != nil {
		logger.WithError(durableErr).WithField("request_id", msg.GetRequestId()).Error("Failed to persist desired state update result")
	}
	enqueueOutbox(msg)
	if logger != nil {
		logger.WithError(err).WithField("request_id", msg.GetRequestId()).Warn("Desired state update result was not delivered immediately")
	}
	return false
}

func scheduleSelfRestart(logger logging.Logger) {
	go func() {
		// A self-update bypasses the signal handler, so announce the
		// planned restart explicitly — otherwise Foghorn sees a bare
		// disconnect and publishes the node unhealthy to DNS. The new program
		// has to run also when the announcement hangs.
		announced := make(chan error, 1)
		go func(announce func(logging.Logger) error) { announced <- announce(logger) }(announceSelfRestart)
		err := errors.New("the announcement took too long")
		select {
		case err = <-announced:
		case <-time.After(selfRestartAnnounceLimit):
		}
		logWithoutWaiting(logger, func() {
			if err != nil {
				logger.WithError(err).Warn("Failed to announce self-update restart to Foghorn")
			}
			logger.Info("Restarting Helmsman after self-update")
		})
		// Also leaves the log lines a moment to be written.
		time.Sleep(500 * time.Millisecond)
		exitForSelfRestart(0)
	}()
}

func notifyDisconnect() {
	disconnectNotifyMu.Lock()
	close(disconnectNotify)
	disconnectNotify = make(chan struct{})
	disconnectNotifyMu.Unlock()
}

func waitForReconnection(timeout time.Duration) ipcpb.HelmsmanControl_ConnectClient {
	if s := getStream(); s != nil {
		return s
	}

	streamReconnectedM.Lock()
	reconnectCh := streamReconnected
	streamReconnectedM.Unlock()
	// A connection published between the first check and taking the channel
	// signalled the channel it replaced.
	if s := getStream(); s != nil {
		return s
	}

	select {
	case <-reconnectCh:
		return getStream()
	case <-time.After(timeout):
		return nil
	}
}

// enqueueOutbox is the bounded, in-memory retry tier for non-terminal control messages.
func enqueueOutbox(msg *ipcpb.ControlMessage) {
	evicted := appendOutbox(msg)
	if evicted == nil {
		return
	}
	// A log line can block, so it comes last and holds no lock.
	restartAfterResult(evicted)
	ControlDeliveryOutcomes.WithLabelValues("bounded", "evicted").Inc()
	if pkgLogger != nil {
		pkgLogger.WithField("outbox_size", maxOutbox).Warn("Outbox full, dropping oldest message")
	}
}

// appendOutbox returns the message that it dropped to make room, if any. That
// is the oldest message that is not an update result: an update result is the
// only record of what an update did, so it waits here until it is stored or
// sent, also beyond maxOutbox.
func appendOutbox(msg *ipcpb.ControlMessage) (evicted *ipcpb.ControlMessage) {
	outboxMu.Lock()
	defer outboxMu.Unlock()
	if len(outbox) >= maxOutbox {
		if i := slices.IndexFunc(outbox, func(queued *ipcpb.ControlMessage) bool { return queued.GetUpdateApplyResult() == nil }); i >= 0 {
			evicted = outbox[i]
			outbox = slices.Delete(outbox, i, i+1)
		}
	}
	outbox = append(outbox, msg)
	return evicted
}

// storeUpdateResultsFromMemory moves the update results that wait in memory
// into the durable outbox, which delivers them with confirmation. One that
// still cannot be stored stays in memory.
func storeUpdateResultsFromMemory() {
	outboxMu.Lock()
	var results []*ipcpb.ControlMessage
	for _, queued := range outbox {
		if queued.GetUpdateApplyResult() != nil {
			results = append(results, queued)
		}
	}
	outboxMu.Unlock()
	for _, result := range results {
		if enqueueDurableOutbox(result) != nil {
			continue
		}
		outboxMu.Lock()
		outbox = slices.DeleteFunc(outbox, func(queued *ipcpb.ControlMessage) bool { return queued == result })
		outboxMu.Unlock()
		restartAfterResult(result)
	}
}

// drainOutbox sends epoch-fenced durable terminal rows first, then the bounded
// in-memory tier. The latter is intentionally best-effort and is not covered by
// the connection-confirmation contract.
func drainOutbox(conn *streamConn) {
	if conn == nil {
		return
	}
	storeUpdateResultsFromMemory()
	if err := drainDurableOutboxForConnection(conn); err != nil && pkgLogger != nil {
		pkgLogger.WithError(err).Warn("Durable control outbox remains pending")
	}

	outboxMu.Lock()
	pending := outbox
	outbox = nil
	outboxMu.Unlock()

	for _, msg := range pending {
		if msg.GetSentAt() == nil {
			msg.SentAt = timestamppb.Now()
		}
		if err := conn.stream.Send(msg); err != nil {
			// Re-enqueue if send fails again
			enqueueOutbox(msg)
			continue
		}
		restartAfterResult(msg)
	}
}

func enqueueDurableOutbox(msg *ipcpb.ControlMessage) error {
	_, err := persistDurableControl(msg)
	return err
}

// persistDurableControl stores msg, or reports it as coalesced when a stored
// row already covers it.
func persistDurableControl(msg *ipcpb.ControlMessage) (coalesced bool, err error) {
	durableOutboxMu.Lock()
	defer durableOutboxMu.Unlock()
	state, err := durableOutboxStateLocked(durableOutboxDir())
	if err != nil {
		return false, err
	}
	if state.storedDuplicate(msg) {
		return true, nil
	}
	return false, writeDurableOutboxRowLocked(state, msg)
}

func writeDurableOutboxRowLocked(state *durableOutboxState, msg *ipcpb.ControlMessage) error {
	dir := state.dir
	if mkdirErr := os.MkdirAll(dir, 0o700); mkdirErr != nil {
		return mkdirErr
	}
	payload, marshalErr := proto.Marshal(msg)
	if marshalErr != nil {
		return marshalErr
	}
	id := fmt.Sprintf("%d-%s", state.nextNano(), safeOutboxID(durableOutboxMessageID(msg)))
	path := filepath.Join(dir, id+".pb")
	tmp := path + ".tmp"
	file, createErr := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if createErr != nil {
		return createErr
	}
	cleanup := true
	defer func() {
		_ = file.Close()
		if cleanup {
			_ = os.Remove(tmp)
		}
	}()
	if _, writeErr := file.Write(payload); writeErr != nil {
		return writeErr
	}
	if syncErr := file.Sync(); syncErr != nil {
		return syncErr
	}
	if closeErr := file.Close(); closeErr != nil {
		return closeErr
	}
	if renameErr := os.Rename(tmp, path); renameErr != nil {
		return renameErr
	}
	state.addReport(id, msg)
	// Until the directory is synced the row can still be lost, so no
	// duplicate may rely on it.
	row := state.row(id)
	row.uncertain = true
	dirHandle, openErr := os.Open(dir)
	if openErr != nil {
		return openErr
	}
	if err := dirHandle.Sync(); err != nil {
		_ = dirHandle.Close()
		return err
	}
	if err := dirHandle.Close(); err != nil {
		return err
	}
	cleanup = false
	row.uncertain = false
	updateDurableOutboxMetricsLocked(dir)
	return nil
}

func durableOutboxMessageID(msg *ipcpb.ControlMessage) string {
	if msg == nil {
		return "message"
	}
	if result := msg.GetUpdateApplyResult(); result != nil {
		if requestID := strings.TrimSpace(msg.GetRequestId()); requestID != "" {
			return updateResultRowMarker + requestID
		}
		return updateResultRowMarker + result.GetNodeId() + "-" + result.GetTargetRelease()
	}
	if requestID := strings.TrimSpace(msg.GetRequestId()); requestID != "" {
		return requestID
	}
	if result := msg.GetProcessingJobResult(); result != nil {
		return "processing-" + result.GetJobId() + "-" + result.GetStatus()
	}
	if stopped := msg.GetDvrStopped(); stopped != nil {
		return "dvr-" + stopped.GetDvrHash() + "-" + stopped.GetStatus()
	}
	if complete := msg.GetSyncComplete(); complete != nil {
		return "sync-" + complete.GetRequestId() + "-" + complete.GetStatus()
	}
	if uploaded := msg.GetThumbnailUploaded(); uploaded != nil {
		return "thumbnail-" + uploaded.GetAttemptId()
	}
	if deleted := msg.GetArtifactDeleted(); deleted != nil {
		return "artifact-deleted-" + deleted.GetArtifactHash() + "-" + deleted.GetReason()
	}
	if uploaded := msg.GetMarkDvrSegmentUploaded(); uploaded != nil {
		return "dvr-segment-uploaded-" + uploaded.GetDvrHash() + "-" + uploaded.GetSegmentName()
	}
	if dropped := msg.GetDvrSegmentDropped(); dropped != nil {
		return "dvr-segment-dropped-" + dropped.GetDvrHash() + "-" + dropped.GetSegmentName()
	}
	if result := msg.GetConfigSeedApplyResult(); result != nil {
		return fmt.Sprintf("config-seed-apply-%s-%d", result.GetNodeId(), result.GetSeedVersion())
	}
	return "message"
}

func drainDurableOutboxForConnection(conn *streamConn) (err error) {
	if conn == nil || conn.stream == nil || strings.TrimSpace(conn.epoch) == "" {
		return errors.New("durable outbox drain requires a connection epoch")
	}
	durableOutboxMu.Lock()
	defer durableOutboxMu.Unlock()
	if active := getConnection(); active == nil || active.epoch != conn.epoch {
		return errStreamDisconnected
	}
	dir := durableOutboxDir()
	files, err := filepath.Glob(filepath.Join(dir, "*.pb"))
	if err != nil {
		if pkgLogger != nil {
			pkgLogger.WithError(err).Warn("Unable to list durable control outbox")
		}
		return err
	}
	sort.Strings(files)
	state, err := durableOutboxStateLocked(dir)
	if err != nil {
		return err
	}
	present := make(map[string]struct{}, len(files))
	for _, path := range files {
		present[path] = struct{}{}
	}
	for path := range durableOutboxReadFailures {
		if _, exists := present[path]; !exists {
			delete(durableOutboxReadFailures, path)
		}
	}
	now := durableOutboxNow()
	// A Foghorn without acks confirms rows only at heartbeats, so nothing
	// would refill a window between them.
	windowed := conn.delivery.current() != durableContractHeartbeat
	unanswered := state.unanswered(now)
	clear(state.limited)
	changed := false
	defer func() {
		if changed {
			err = errors.Join(err, syncDurableOutboxDir(dir))
			updateDurableOutboxMetricsLocked(dir)
		}
	}()
	for _, path := range files {
		deliveryID := durableDeliveryIDForPath(path)
		if row := state.rows[deliveryID]; row != nil && now.Before(row.notBefore) {
			continue
		}
		if state.mustWait(deliveryID) {
			continue
		}
		lane := state.lane(deliveryID)
		if windowed && unanswered[lane] >= durableOutboxLaneWindow {
			state.limited[lane] = struct{}{}
			continue
		}
		payload, readErr := durableOutboxReadFile(path)
		if readErr != nil {
			ControlOutboxScanErrors.WithLabelValues("drain_read").Inc()
			durableOutboxReadFailures[path]++
			failures := durableOutboxReadFailures[path]
			if failures >= durableOutboxReadFailureLimit {
				if pkgLogger != nil {
					pkgLogger.WithError(readErr).WithFields(logging.Fields{
						"path": path, "failures": failures,
					}).Error("Quarantining durable control outbox message after repeated read failures")
				}
				if quarantineErr := quarantineDurableOutboxFile(path); quarantineErr != nil {
					ControlOutboxScanErrors.WithLabelValues("quarantine_rename").Inc()
					return errors.Join(readErr, quarantineErr)
				}
				delete(durableOutboxReadFailures, path)
				state.forget(deliveryID)
				changed = true
				continue
			}
			if pkgLogger != nil {
				pkgLogger.WithError(readErr).WithFields(logging.Fields{
					"path": path, "failures": failures,
				}).Warn("Unable to read durable control outbox message; retaining for retry")
			}
			return readErr
		}
		delete(durableOutboxReadFailures, path)
		var msg ipcpb.ControlMessage
		if unmarshalErr := proto.Unmarshal(payload, &msg); unmarshalErr != nil {
			ControlOutboxScanErrors.WithLabelValues("drain_decode").Inc()
			if pkgLogger != nil {
				pkgLogger.WithError(unmarshalErr).WithField("path", path).Warn("Dropping unreadable durable control outbox message")
			}
			if quarantineErr := quarantineDurableOutboxFile(path); quarantineErr != nil {
				ControlOutboxScanErrors.WithLabelValues("quarantine_rename").Inc()
				return errors.Join(unmarshalErr, quarantineErr)
			}
			state.forget(deliveryID)
			changed = true
			continue
		}
		if msg.GetSentAt() == nil {
			msg.SentAt = timestamppb.Now()
		}
		msg.DurableDeliveryId = deliveryID
		// A failed Send or rename leaves open whether Foghorn got the row.
		row := state.row(deliveryID)
		wasUncertain := row.uncertain
		row.uncertain = true
		if sendErr := conn.stream.Send(&msg); sendErr != nil {
			if pkgLogger != nil {
				pkgLogger.WithError(sendErr).WithField("path", path).Warn("Failed to drain durable control outbox")
			}
			return sendErr
		}
		ControlDeliveryOutcomes.WithLabelValues("durable", "sent").Inc()
		// A successful Send is not an application ack. Preserve the row in an
		// in-flight state until the connection's delivery contract confirms it;
		// reconnect converts unconfirmed rows back to pending.
		inflightPath := path + ".sent." + conn.epoch
		if _, statErr := os.Stat(inflightPath); statErr == nil {
			return fmt.Errorf("durable control outbox in-flight collision: %s", inflightPath)
		} else if !errors.Is(statErr, os.ErrNotExist) {
			return statErr
		}
		if renameErr := os.Rename(path, inflightPath); renameErr != nil {
			if pkgLogger != nil {
				pkgLogger.WithError(renameErr).WithField("path", path).Warn("Failed to mark durable control outbox message in flight")
			}
			return renameErr
		}
		changed = true
		row.uncertain = wasUncertain
		state.sent(deliveryID, lane, now)
		unanswered[lane]++
	}
	return nil
}

func prepareDurableOutboxForReconnect() error {
	return prepareDurableOutboxForEpoch("reconnect-test")
}

func prepareDurableOutboxAtStartup() error {
	return prepareDurableOutboxForEpoch("")
}

func prepareDurableOutboxForEpoch(currentEpoch string) error {
	durableOutboxMu.Lock()
	defer durableOutboxMu.Unlock()
	dir := durableOutboxDir()
	state, err := durableOutboxStateLocked(dir)
	if err != nil {
		return err
	}
	now := durableOutboxNow()
	files, err := filepath.Glob(filepath.Join(dir, "*.pb.sent*"))
	if err != nil {
		return err
	}
	for _, path := range files {
		if currentEpoch != "" && strings.HasSuffix(path, ".sent."+currentEpoch) {
			continue
		}
		sentAt := strings.Index(path, ".pb.sent")
		if sentAt < 0 {
			continue
		}
		pendingPath := path[:sentAt+len(".pb")]
		if _, statErr := os.Stat(pendingPath); statErr == nil {
			// Two copies with the same content are one message; the pending
			// one stays. Different content cannot be decided here.
			if same, sameErr := sameFileContent(path, pendingPath); sameErr != nil || !same {
				return errors.Join(fmt.Errorf("durable control outbox pending collision: %s", pendingPath), sameErr)
			}
			if removeErr := os.Remove(path); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
				return removeErr
			}
			state.requeued(durableDeliveryIDForPath(pendingPath), now)
			continue
		} else if !errors.Is(statErr, os.ErrNotExist) {
			return statErr
		}
		if renameErr := os.Rename(path, pendingPath); renameErr != nil {
			return renameErr
		}
		state.requeued(durableDeliveryIDForPath(pendingPath), now)
	}
	state.forgetMissingInflight(currentEpoch)
	temps, err := filepath.Glob(filepath.Join(dir, "*.pb.tmp"))
	if err != nil {
		return err
	}
	for _, path := range temps {
		if removeErr := os.Remove(path); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			return removeErr
		}
	}
	if currentEpoch == "" {
		// Every row is pending here, so duplicates left by repeated requests
		// can be removed before anything is sent.
		if collapseErr := state.collapseDuplicates(); collapseErr != nil {
			return collapseErr
		}
	}
	if sweepErr := sweepDurableOutboxQuarantineLocked(dir, time.Now()); sweepErr != nil && pkgLogger != nil {
		pkgLogger.WithError(sweepErr).Warn("Could not reap expired durable control outbox quarantine")
	}
	err = syncDurableOutboxDir(dir)
	updateDurableOutboxMetricsLocked(dir)
	return err
}

func confirmDurableOutboxSends() error {
	return confirmDurableOutboxSendsForEpoch("test")
}

func confirmDurableOutboxSendsForEpoch(epoch string) error {
	durableOutboxMu.Lock()
	defer durableOutboxMu.Unlock()
	return confirmDurableOutboxSendsLocked(epoch)
}

func confirmDurableOutboxSendsLocked(epoch string) error {
	dir := durableOutboxDir()
	state, err := durableOutboxStateLocked(dir)
	if err != nil {
		return err
	}
	files, err := filepath.Glob(filepath.Join(dir, "*.pb.sent."+epoch))
	if err != nil {
		return err
	}
	for _, path := range files {
		if removeErr := os.Remove(path); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			return removeErr
		}
		state.forget(durableDeliveryIDForPath(strings.TrimSuffix(path, ".sent."+epoch)))
		ControlDeliveryOutcomes.WithLabelValues("durable", "confirmed").Inc()
	}
	if sweepErr := sweepDurableOutboxQuarantineLocked(dir, time.Now()); sweepErr != nil && pkgLogger != nil {
		pkgLogger.WithError(sweepErr).Warn("Could not reap expired durable control outbox quarantine")
	}
	err = syncDurableOutboxDir(dir)
	updateDurableOutboxMetricsLocked(dir)
	return err
}

// sendHeartbeatAndConfirmDurableOutbox sends a heartbeat and, only on a
// connection to a Foghorn without delivery acks, confirms the rows sent before
// it. With acks, or before the contract is known, rows wait for their ack.
func sendHeartbeatAndConfirmDurableOutbox(conn *streamConn, msg *ipcpb.ControlMessage) error {
	if conn == nil || conn.stream == nil || strings.TrimSpace(conn.epoch) == "" {
		return errors.New("durable confirmation requires a connection epoch")
	}
	// Foghorn keeps this node's control ownership alive on heartbeats, so a
	// heartbeat that confirms nothing never waits for the outbox lock, which a
	// drain of a large outbox holds for as long as its scan takes.
	if conn.delivery.current() == durableContractAck {
		if active := getConnection(); active == nil || active.epoch != conn.epoch {
			return errStreamDisconnected
		}
		return conn.stream.Send(msg)
	}
	// Hold the durable transition lock across the heartbeat and confirmation.
	// Otherwise a terminal message could become .sent immediately after the
	// heartbeat and be incorrectly confirmed by an exchange that preceded it.
	durableOutboxMu.Lock()
	defer durableOutboxMu.Unlock()
	active := getConnection()
	if active == nil || active.epoch != conn.epoch {
		return errStreamDisconnected
	}
	if err := conn.stream.Send(msg); err != nil {
		return err
	}
	if conn.delivery.current() != durableContractHeartbeat {
		return nil
	}
	return confirmDurableOutboxSendsLocked(conn.epoch)
}

func syncDurableOutboxDir(dir string) error {
	if len(dir) == 0 {
		return nil
	}
	handle, err := os.Open(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	defer func() { _ = handle.Close() }()
	return handle.Sync()
}

func updateDurableOutboxMetricsLocked(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			ControlOutboxPending.Set(0)
			controlOutboxOldestAt.Set(0)
			ControlOutboxBytes.Set(0)
			ControlOutboxQuarantined.Set(0)
			ControlOutboxQuarantinedBytes.Set(0)
		}
		if !errors.Is(err, os.ErrNotExist) {
			ControlOutboxScanErrors.WithLabelValues("metrics_readdir").Inc()
		}
		return
	}
	var count, bytes, quarantined, quarantinedBytes int64
	var oldest time.Time
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".dead") {
			info, infoErr := entry.Info()
			if infoErr == nil {
				quarantined++
				quarantinedBytes += info.Size()
			} else {
				ControlOutboxScanErrors.WithLabelValues("metrics_stat").Inc()
			}
			continue
		}
		if entry.IsDir() || (!strings.HasSuffix(entry.Name(), ".pb") && !strings.Contains(entry.Name(), ".pb.sent")) {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			ControlOutboxScanErrors.WithLabelValues("metrics_stat").Inc()
			continue
		}
		count++
		bytes += info.Size()
		if oldest.IsZero() || info.ModTime().Before(oldest) {
			oldest = info.ModTime()
		}
	}
	ControlOutboxPending.Set(float64(count))
	oldestUnix := max(0, oldest.Unix())
	controlOutboxOldestAt.Set(float64(oldestUnix))
	ControlOutboxBytes.Set(float64(bytes))
	ControlOutboxQuarantined.Set(float64(quarantined))
	ControlOutboxQuarantinedBytes.Set(float64(quarantinedBytes))
}

func sameFileContent(a, b string) (bool, error) {
	left, err := os.ReadFile(a)
	if err != nil {
		return false, err
	}
	right, err := os.ReadFile(b)
	if err != nil {
		return false, err
	}
	return bytes.Equal(left, right), nil
}

// updateResultRowMarker is part of the name of every stored update result, so
// a row that cannot be read any more is still known as one.
const updateResultRowMarker = "update-apply-"

func quarantineDurableOutboxFile(path string) error {
	quarantinePath := path + ".dead"
	if err := os.Rename(path, quarantinePath); err != nil {
		if pkgLogger != nil {
			pkgLogger.WithError(err).WithFields(logging.Fields{
				"path":            path,
				"quarantine_path": quarantinePath,
			}).Warn("Failed to quarantine durable control outbox message")
		}
		updateDurableOutboxMetricsLocked(filepath.Dir(path))
		return err
	}
	updateDurableOutboxMetricsLocked(filepath.Dir(path))
	return nil
}

func sweepDurableOutboxQuarantineLocked(dir string, now time.Time) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	var sweepErrors []error
	for _, entry := range entries {
		// A quarantined update result is the only trace of what an update
		// did, so it is never removed here.
		if !strings.HasSuffix(entry.Name(), ".dead") || strings.Contains(entry.Name(), updateResultRowMarker) {
			continue
		}
		info, infoErr := entry.Info()
		if infoErr != nil {
			ControlOutboxScanErrors.WithLabelValues("quarantine_stat").Inc()
			sweepErrors = append(sweepErrors, infoErr)
			continue
		}
		if now.Sub(info.ModTime()) < durableOutboxQuarantineRetention {
			continue
		}
		if removeErr := os.RemoveAll(filepath.Join(dir, entry.Name())); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			ControlOutboxScanErrors.WithLabelValues("quarantine_remove").Inc()
			sweepErrors = append(sweepErrors, removeErr)
		}
	}
	return errors.Join(sweepErrors...)
}

func durableOutboxDir() string {
	if dir := strings.TrimSpace(appconfig.Runtime().ControlOutboxDir); dir != "" {
		return dir
	}
	if stateDir := strings.TrimSpace(appconfig.StateDir()); stateDir != "" {
		return filepath.Join(stateDir, "control-outbox")
	}
	cacheDir, err := os.UserCacheDir()
	if err != nil {
		return filepath.Join(os.TempDir(), "frameworks-control-outbox")
	}
	return filepath.Join(cacheDir, "frameworks", "control-outbox")
}

func safeOutboxID(id string) string {
	id = strings.TrimSpace(id)
	if id == "" {
		return "message"
	}
	var b strings.Builder
	for _, r := range id {
		switch {
		case r >= 'a' && r <= 'z':
			b.WriteRune(r)
		case r >= 'A' && r <= 'Z':
			b.WriteRune(r)
		case r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == '-' || r == '_':
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "message"
	}
	return b.String()
}

// sendOrEnqueue is the bounded best-effort path for control messages that are
// neither high-rate samples nor terminal state transitions. Call
// sendControlMessage when the payload's delivery class matters.
func sendOrEnqueue(msg *ipcpb.ControlMessage) error {
	stream := getStream()
	if stream == nil {
		enqueueOutbox(msg)
		return fmt.Errorf("gRPC control stream not connected (queued for retry)")
	}
	if err := stream.Send(msg); err != nil {
		enqueueOutbox(msg)
		return err
	}
	return nil
}

type controlDeliveryClass uint8

const (
	controlDeliveryBounded controlDeliveryClass = iota
	controlDeliveryEphemeral
	controlDeliveryDurable
)

type controlDeliveryError struct {
	err            error
	persisted      bool
	fallbackQueued bool
}

func (e *controlDeliveryError) Error() string { return e.err.Error() }
func (e *controlDeliveryError) Unwrap() error { return e.err }

func durableControlWasPersisted(err error) bool {
	var deliveryErr *controlDeliveryError
	return errors.As(err, &deliveryErr) && deliveryErr.persisted
}

func controlDeliveryUsedFallback(err error) bool {
	var deliveryErr *controlDeliveryError
	return errors.As(err, &deliveryErr) && deliveryErr.fallbackQueued
}

// classifyControlMessage defines delivery from semantic payload type, so a
// lifecycle cannot silently change when its producer is recovered or refactored.
func classifyControlMessage(msg *ipcpb.ControlMessage) controlDeliveryClass {
	if msg == nil {
		return controlDeliveryBounded
	}
	if msg.GetProcessingJobProgress() != nil || msg.GetDvrProgress() != nil {
		return controlDeliveryEphemeral
	}
	if trigger := msg.GetMistTrigger(); trigger != nil && trigger.GetStorageLifecycleData() != nil {
		return controlDeliveryEphemeral
	}
	if result := msg.GetProcessingJobResult(); result != nil {
		if result.GetStatus() == "cache_update" {
			return controlDeliveryEphemeral
		}
		return controlDeliveryDurable
	}
	if msg.GetDvrStopped() != nil || msg.GetSyncComplete() != nil || msg.GetThumbnailUploaded() != nil ||
		msg.GetArtifactDeleted() != nil || msg.GetMarkDvrSegmentUploaded() != nil ||
		msg.GetDvrSegmentDropped() != nil || msg.GetUpdateApplyResult() != nil ||
		msg.GetConfigSeedApplyResult() != nil {
		return controlDeliveryDurable
	}
	return controlDeliveryBounded
}

// sendControlMessage applies the semantic delivery contract for control-plane
// samples, bounded requests, and replay-safe terminal media transitions.
func sendControlMessage(msg *ipcpb.ControlMessage) error {
	if msg == nil {
		return nil
	}
	switch classifyControlMessage(msg) {
	case controlDeliveryEphemeral:
		stream := getStream()
		if stream == nil {
			ControlDeliveryOutcomes.WithLabelValues("ephemeral", "dropped").Inc()
			return errors.New("gRPC control stream not connected (ephemeral message dropped)")
		}
		if err := stream.Send(msg); err != nil {
			ControlDeliveryOutcomes.WithLabelValues("ephemeral", "dropped").Inc()
			return fmt.Errorf("send ephemeral control message (dropped): %w", err)
		}
		return nil
	case controlDeliveryBounded:
		return sendOrEnqueue(msg)
	case controlDeliveryDurable:
		coalesced, err := persistDurableControl(msg)
		if err != nil {
			ControlDeliveryOutcomes.WithLabelValues("durable", "persist_failed").Inc()
			// Preserve the bounded fallback if durable local storage is unavailable.
			enqueueOutbox(msg)
			return &controlDeliveryError{
				err:            fmt.Errorf("persist durable control message failed (queued in memory): %w", err),
				fallbackQueued: true,
			}
		}
		outcome := "persisted"
		if coalesced {
			outcome = "coalesced"
		}
		ControlDeliveryOutcomes.WithLabelValues("durable", outcome).Inc()
		conn := getConnection()
		if conn == nil {
			return &controlDeliveryError{err: errors.New("gRPC control stream not connected (persisted for reconnect)"), persisted: true}
		}
		if coalesced {
			// Nothing new became sendable.
			return nil
		}
		if err := drainDurableOutboxForConnection(conn); err != nil {
			return &controlDeliveryError{err: fmt.Errorf("send durable control message (persisted for reconnect): %w", err), persisted: true}
		}
		return nil
	default:
		return nil
	}
}

func sendProcessingJobMessage(msg *ipcpb.ControlMessage) error { return sendControlMessage(msg) }

func applyJitter(backoff time.Duration, jitterPct int) time.Duration {
	if jitterPct <= 0 {
		return backoff
	}
	jitterRange := int64(backoff) * int64(jitterPct) / 100
	if jitterRange <= 0 {
		return backoff
	}
	jitterRandMu.Lock()
	jitter := jitterRand.Int63n(jitterRange*2+1) - jitterRange
	jitterRandMu.Unlock()
	return time.Duration(int64(backoff) + jitter)
}

// SendArtifactDeleted notifies Foghorn that an artifact has been deleted
func SendArtifactDeleted(artifactHash, filePath, reason, artifactType string, sizeBytes uint64) error {
	artifactDeleted := &ipcpb.ArtifactDeleted{
		ArtifactHash: artifactHash,
		ArtifactType: artifactType,
		FilePath:     filePath,
		Reason:       reason,
		NodeId:       getNodeID(),
		SizeBytes:    sizeBytes,
		DeletedAtMs:  time.Now().UnixMilli(),
	}

	msg := &ipcpb.ControlMessage{SentAt: timestamppb.Now(), Payload: &ipcpb.ControlMessage_ArtifactDeleted{ArtifactDeleted: artifactDeleted}}
	return sendControlMessage(msg)
}

// SendModeChangeRequest sends an operational mode change request upstream to Foghorn.
// Called by the local HTTP API when an agent or CLI requests a mode change.
func SendModeChangeRequest(mode ipcpb.NodeOperationalMode, reason string) error {
	stream := getStream()
	if stream == nil {
		return fmt.Errorf("gRPC control stream not connected")
	}

	msg := &ipcpb.ControlMessage{
		SentAt: timestamppb.Now(),
		Payload: &ipcpb.ControlMessage_ModeChangeRequest{
			ModeChangeRequest: &ipcpb.ModeChangeRequest{
				RequestedMode: mode,
				Reason:        reason,
			},
		},
	}
	return stream.Send(msg)
}

func runClient(endpoint controlEndpoint, logger logging.Logger) error {
	cfg := currentConfig
	if cfg == nil {
		return fmt.Errorf("config not initialized")
	}
	// Transport security and the server name follow the configured entry, never
	// the address it resolved to: the certificate names the Foghorn, not an IP.
	addr := endpoint.addr
	endpointFields := logging.Fields{"foghorn_addr": endpoint.addr, "foghorn_dial": endpoint.dial}

	// Use TLS whenever the deployment requires secure transport or trust
	// material is present. Bare Docker service names still use insecure
	// transport in local development when explicitly allowed.
	useTLS := !cfg.GRPCAllowInsecure ||
		cfg.GRPCTLSCAPath != "" ||
		(cfg.GRPCTLSCertPath != "" && cfg.GRPCTLSKeyPath != "") ||
		grpcutil.AddrIsFQDN(addr)
	var creds credentials.TransportCredentials
	if useTLS {
		var err error
		creds, err = grpcutil.ClientTransportCredentials(grpcutil.ClientTLSConfig{
			CACertFile:        cfg.GRPCTLSCAPath,
			ServerName:        foghornControlServerName(addr, cfg.GRPCTLSServerName),
			DefaultServerName: foghornInternalServerName,
			CertFile:          cfg.GRPCTLSCertPath,
			KeyFile:           cfg.GRPCTLSKeyPath,
		}, logger)
		if err != nil {
			return err
		}
		logger.WithFields(endpointFields).Info("Connecting to Foghorn with TLS")
	} else {
		var err error
		creds, err = grpcutil.ClientTransportCredentials(grpcutil.ClientTLSConfig{
			AllowInsecure: true,
		}, logger)
		if err != nil {
			return err
		}
		logger.WithFields(endpointFields).Info("Connecting to Foghorn without TLS")
	}

	dialOpts := []grpc.DialOption{
		grpc.WithTransportCredentials(creds),
		grpcutil.WithConnectParams(controlConnectTimeout),
		grpc.WithKeepaliveParams(controlKeepalive),
	}
	// Under TLS the credentials' server name is the authority, so a resolved
	// dial address still presents the configured name; gRPC refuses a second,
	// different authority set beside it. Plaintext has no server name, so the
	// configured entry is set explicitly.
	if !useTLS && endpoint.dial != endpoint.addr {
		dialOpts = append(dialOpts, grpc.WithAuthority(endpoint.addr))
	}
	conn, err := grpc.NewClient(endpoint.dial, dialOpts...)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	if readyErr := awaitControlChannelReady(conn, controlConnectTimeout); readyErr != nil {
		return readyErr
	}
	client := ipcpb.NewHelmsmanControlClient(conn)
	streamCtx, cancelStream := context.WithCancel(context.Background())
	defer cancelStream()
	stream, err := client.Connect(streamCtx)
	if err != nil {
		return err
	}

	// Serialize every Send on this bidi stream for its lifetime: the Recv loop
	// below fans out handler goroutines and many Request*/Send* helpers
	// (RequestAuthorizeRelayPull on the hot relay path among them) send
	// concurrently, but gRPC's ClientStream.SendMsg is not concurrency-safe.
	stream = &lockedClientStream{HelmsmanControl_ConnectClient: stream, cancel: cancelStream}

	// Send Register using config values
	nodeID := cfg.NodeID
	roles := deriveRolesFromConfig(cfg)

	// Detect hardware specs at startup
	hwSpecs := sidecarcfg.DetectHardware(cfg.StorageLocalPath)

	registration := &ipcpb.Register{
		NodeId:                   nodeID,
		Roles:                    roles,
		CapIngest:                cfg.CapIngest,
		CapEdge:                  cfg.CapEdge,
		CapStorage:               cfg.CapStorage,
		CapProcessing:            cfg.CapProcessing,
		StorageLocal:             cfg.StorageLocalPath,
		StorageBucket:            cfg.StorageS3Bucket,
		StoragePrefix:            cfg.StorageS3Prefix,
		Fingerprint:              collectNodeFingerprint(),
		CpuCores:                 &hwSpecs.CPUCores,
		MemoryGb:                 &hwSpecs.MemoryGB,
		DiskGb:                   &hwSpecs.DiskGB,
		RequestedMode:            parseRequestedMode(cfg.RequestedMode),
		RelayBaseUrl:             relayBaseURL(),
		AppliedManagedStreams:    snapshotAppliedManagedStreamsForRegister(),
		ControlProtocolVersion:   controlProtocolVersion,
		AppliedConfigSeedVersion: sidecarcfg.CurrentSeedVersion(),
		ActiveProcessingJobIds:   activeProcessingJobIDsForRegister(),
		// This program sends its login with every Mist API request, see
		// pkg/mist and handlers.MistAdminProxy.
		MistRequestLogin: true,
		// The installed MistServer is checked at start, after every Mist
		// install and on MistPackageProofRequest; see checkInstalledMist.
		MistPackageProof: true,
		// LocalWarmupCheckRequest is answered by checkLocalWarmup.
		LocalWarmupCheck: true,
	}
	registration.LiveIngestGenerations, registration.LiveIngestGenerationsReported = liveIngestGenerationsForRegister()
	registration.LiveSourceBuffers, registration.LiveSourceBuffersReported, registration.LiveSourceBuffersSampledUnixMillis = liveSourceBuffersForRegister(logger, cfg)
	identityKey, identityStatus, err := nodeidentity.LoadOrCreatePrivateKey(
		cfg.StateDir, cfg.NodeID, cfg.StorageLocalPath, cfg.RotateNodeIdentity, cfg.EnrollmentToken,
	)
	if err != nil {
		return fmt.Errorf("load node identity: %w", err)
	}
	rotationRequested := identityStatus == nodeidentity.LoadStatusRotated || identityStatus == nodeidentity.LoadStatusRotationPending
	if rotationRequested && strings.TrimSpace(cfg.EnrollmentToken) == "" {
		return errors.New("node identity rotation requires a fresh enrollment token; set EDGE_ENROLLMENT_TOKEN and HELMSMAN_ROTATE_NODE_IDENTITY=true together")
	}
	registration.EnrollmentToken = enrollmentTokenForRegistration(
		cfg.StateDir, cfg.NodeID, cfg.EnrollmentToken, rotationRequested,
	)
	registration.NodeIdentityRotationRequested = rotationRequested
	logger.WithFields(logging.Fields{"node_id": cfg.NodeID, "identity_state": identityStatus, "state_dir": cfg.StateDir}).Info("Node identity ready")
	if signErr := nodeidentity.SignRegistration(registration, identityKey, time.Now()); signErr != nil {
		return fmt.Errorf("sign node registration: %w", signErr)
	}
	reg := &ipcpb.ControlMessage{SentAt: timestamppb.Now(), Payload: &ipcpb.ControlMessage_Register{Register: registration}}
	connection, err := prepareAndRegisterControlConnection(stream, nodeID, reg)
	if err != nil {
		return err
	}
	connection.publisher.client = client
	defer close(connection.ended)

	// The node's telemetry reaches Foghorn before anything published on this
	// connection can ask Foghorn to place a publisher on the node.
	controlRegistrationPending.Store(true)
	sendConnectionNodeLifecycle(connection, logger)

	// Publish the stream only after old in-flight rows are pending again. A
	// concurrent terminal producer before this point persists a .pb row without
	// trying to send on a connection whose reconnect drain has not run yet.
	publishConn(connection)
	controlRegistrationPending.Store(false)
	ControlStreamStatus.Set(1)
	streamReconnectedM.Lock()
	close(streamReconnected)
	streamReconnected = make(chan struct{})
	streamReconnectedM.Unlock()
	notifyControlConnected()
	notifyPlaybackGrantsConnected()

	// Re-send any messages queued during disconnect.
	drainOutbox(connection)
	// Kick the durable trigger forwarder so pending WAL entries get a
	// fresh send pass without waiting for the periodic tick.
	wakeupTriggerForwarder()
	defer func() {
		clearConn()
		ControlStreamStatus.Set(0)
		notifyDisconnect()
	}()

	hbTicker := time.NewTicker(controlHeartbeatInterval)
	defer hbTicker.Stop()

	// The durable outbox drains beside the heartbeats: a pass over a large
	// outbox must not hold back the next heartbeat.
	drainRequests := make(chan struct{}, 1)
	drainDone := make(chan struct{})
	defer close(drainDone)
	go func() {
		for {
			select {
			case <-drainRequests:
			case <-drainDone:
				return
			}
			// Make a pass over rows persisted since the reconnect edge and rows
			// Foghorn refused; these remain in flight until confirmed.
			if err := drainDurableOutboxForConnection(connection); err != nil && !errors.Is(err, errStreamDisconnected) {
				logger.WithError(err).Warn("Durable control outbox remains pending")
			}
		}
	}()

	// Receive loop and heartbeat sender
	errCh := make(chan error, 1)
	go func() {
		protectionSeen := false
		applyProtection := func(update *ipcpb.ProcessingMemoryReservation) {
			if update == nil {
				return
			}
			before := sidecarcfg.ProcessingProtectedMemory("")
			accepted, applyErr := sidecarcfg.ApplyProcessingMemoryReservation(cfg.StateDir, update, !protectionSeen)
			if accepted {
				protectionSeen = true
			}
			if applyErr != nil {
				logger.WithError(applyErr).Warn("Could not persist processing queue protection")
			}
			if sidecarcfg.ProcessingProtectedMemory("") < before {
				if err := SendProcessingMemoryReleased(update.GetJobId()); err != nil {
					logger.WithError(err).Warn("Could not announce released processing protection")
				}
			}
		}
		for {
			msg, err := stream.Recv()
			if err != nil {
				if errors.Is(err, io.EOF) {
					errCh <- nil
				} else {
					errCh <- err
				}
				return
			}
			connection.delivery.observe(msg)
			connection.updates.observe(msg)
			switch x := msg.GetPayload().(type) {
			case *ipcpb.ControlMessage_PublisherAdmissionSession:
				connection.publisher.session.Store(proto.CloneOf(x.PublisherAdmissionSession))
			case *ipcpb.ControlMessage_DurableDeliveryAck:
				go handleDurableDeliveryAck(connection, x.DurableDeliveryAck)
			case *ipcpb.ControlMessage_DvrStartRequest:
				go handleDVRStart(logger, x.DvrStartRequest, func(m *ipcpb.ControlMessage) {
					if err := sendControlMessage(m); err != nil {
						logger.WithError(err).WithField("dvr_hash", x.DvrStartRequest.GetDvrHash()).Warn("DVR report was not delivered immediately")
					}
				})
			case *ipcpb.ControlMessage_DvrStopRequest:
				go handleDVRStop(logger, x.DvrStopRequest, func(m *ipcpb.ControlMessage) {
					if err := sendControlMessage(m); err != nil {
						logger.WithError(err).WithField("dvr_hash", x.DvrStopRequest.GetDvrHash()).Warn("DVR stop result was not delivered immediately")
					}
				})
			case *ipcpb.ControlMessage_ClipDelete:
				go handleClipDelete(logger, x.ClipDelete, func(m *ipcpb.ControlMessage) {
					if err := sendControlMessage(m); err != nil {
						logger.WithError(err).WithField("clip_hash", x.ClipDelete.GetClipHash()).Warn("Clip deletion result was not delivered immediately")
					}
				})
			case *ipcpb.ControlMessage_DvrDelete:
				go handleDVRDelete(logger, x.DvrDelete, func(m *ipcpb.ControlMessage) {
					if err := sendControlMessage(m); err != nil {
						logger.WithError(err).WithField("dvr_hash", x.DvrDelete.GetDvrHash()).Warn("DVR delete result was not delivered immediately")
					}
				})
			case *ipcpb.ControlMessage_VodDelete:
				go handleVodDelete(logger, x.VodDelete, func(m *ipcpb.ControlMessage) {
					if err := sendControlMessage(m); err != nil {
						logger.WithError(err).WithField("vod_hash", x.VodDelete.GetVodHash()).Warn("VOD deletion result was not delivered immediately")
					}
				})
			case *ipcpb.ControlMessage_MistTriggerResponse:
				// Record accepted ingest generations in receive order. This may briefly wait for an
				// already-running command on the same runtime; that serialization is the fence that
				// prevents the command from mutating Mist after a successor is accepted.
				handleMistTriggerResponse(x.MistTriggerResponse)
			case *ipcpb.ControlMessage_MistTriggerAck:
				go handleMistTriggerAck(x.MistTriggerAck)
			case *ipcpb.ControlMessage_GoingAway:
				// Nothing more is sent on this stream: a new blocking trigger waits
				// for the next connection the way it does through any reconnect, and
				// everything else goes to its outbox. The receive loop keeps running,
				// so requests already sent are still answered; once they are, the
				// connection ends and the client redials at once.
				clearConn()
				go func() {
					awaitInFlightMistTriggers(goingAwayDrain)
					errCh <- errFoghornGoingAway
				}()
			case *ipcpb.ControlMessage_Error:
				if errMsg := x.Error; errMsg != nil {
					code := errMsg.GetCode()
					message := errMsg.GetMessage()
					logger.WithFields(logging.Fields{
						"code":    code,
						"message": message,
					}).Error("Received control error from Foghorn")
					if terminalEnrollmentControlError(code) {
						errCh <- fmt.Errorf("control error %s: %s", code, message)
						return
					}
				}
			case *ipcpb.ControlMessage_MistTrigger:
				// Foghorn-initiated command: seed immediate JSON poll/upload
				if x.MistTrigger != nil {
					if t := x.MistTrigger.GetTriggerType(); t == "seed_poll" || t == "seed_request" {
						if onSeed != nil {
							onSeed()
						}
					}
				}
			case *ipcpb.ControlMessage_ProcessingMemoryReservation:
				applyProtection(x.ProcessingMemoryReservation)
			case *ipcpb.ControlMessage_ConfigSeed:
				// Receive desired config seed and trigger reconcile.
				// The sender callback lets Helmsman ACK back over the
				// existing bidi stream after TLS bundles are applied and
				// Caddy is reloaded; Foghorn gates DNS publishing on this.
				if x.ConfigSeed != nil {
					applyProtection(x.ConfigSeed.GetProcessingMemoryReservation())
					if finalizeErr := finalizeAcceptedEnrollment(cfg.StateDir, cfg.NodeID, cfg.EnrollmentTokenFile, cfg.RuntimeEnvFile, rotationRequested, registration.GetEnrollmentToken()); finalizeErr != nil {
						var deferred *credentialCleanupDeferredError
						if errors.As(finalizeErr, &deferred) {
							logger.WithError(deferred.cause).Warn("Enrollment accepted; credential cleanup is pending")
						} else {
							logger.WithError(finalizeErr).Error("Enrollment finalization failed")
						}
					}
					ackSender := func(m *ipcpb.ControlMessage) error {
						return acceptConfigSeedApplyResult(logger, m)
					}
					go sidecarcfg.ApplySeed(x.ConfigSeed, ackSender)
					// Adopt canonical node_id from seed if provided
					if nid := x.ConfigSeed.GetNodeId(); nid != "" {
						updateConnNodeID(getConnection(), nid)
					}
				}
			case *ipcpb.ControlMessage_BalancerCapabilityUpdate:
				sidecarcfg.ApplyBalancerCapability(x.BalancerCapabilityUpdate)
			case *ipcpb.ControlMessage_BlockedAddresses:
				sidecarcfg.ApplyBlockedAddresses(x.BlockedAddresses, logger)
			case *ipcpb.ControlMessage_DesiredStateUpdate:
				if reason := desiredStateUpdateRefusal(connection, msg); reason != "" {
					logger.WithFields(logging.Fields{
						"request_id":     msg.GetRequestId(),
						"target_release": x.DesiredStateUpdate.GetTargetRelease(),
						"reason":         reason,
					}).Warn("Refused desired state update")
				} else {
					go handleDesiredStateUpdate(stream.Context(), logger, msg.GetRequestId(), x.DesiredStateUpdate, sendControlMessage)
				}
			case *ipcpb.ControlMessage_HelmsmanRestartRequest:
				handleHelmsmanRestartRequest(logger, msg.GetRequestId(), x.HelmsmanRestartRequest)
			case *ipcpb.ControlMessage_MistPackageProofRequest:
				handleMistPackageProofRequest(logger, msg.GetRequestId())
			case *ipcpb.ControlMessage_InstalledPackages:
				go handleInstalledPackages(logger, x.InstalledPackages)
			case *ipcpb.ControlMessage_LocalWarmupCheckRequest:
				handleLocalWarmupCheckRequest(logger, msg.GetRequestId(), x.LocalWarmupCheckRequest)
			case *ipcpb.ControlMessage_FreezePermissionResponse:
				// Handle freeze permission response from Foghorn
				go handleFreezePermissionResponse(x.FreezePermissionResponse)
			case *ipcpb.ControlMessage_RecordDvrSegmentResponse:
				go handleRecordDVRSegmentResponse(x.RecordDvrSegmentResponse)
			case *ipcpb.ControlMessage_EvictableSegmentsResponse:
				go handleEvictableSegmentsResponse(x.EvictableSegmentsResponse)
			case *ipcpb.ControlMessage_RestoreLocalSegmentIndexResponse:
				go handleRestoreLocalSegmentIndexResponse(x.RestoreLocalSegmentIndexResponse)
			case *ipcpb.ControlMessage_RetryDvrSegmentUpload:
				if retryDVRSegmentHandler != nil {
					go retryDVRSegmentHandler(x.RetryDvrSegmentUpload)
				}
			case *ipcpb.ControlMessage_ReclaimDvrSegment:
				if reclaimDVRSegmentHandler != nil {
					go reclaimDVRSegmentHandler(x.ReclaimDvrSegment)
				}
			case *ipcpb.ControlMessage_ReleaseDvrSegmentHolds:
				go handleReleaseDVRSegmentHolds(x.ReleaseDvrSegmentHolds, logger)
			case *ipcpb.ControlMessage_DvrRepairListRequest:
				go handleDVRRepairListRequest(x.DvrRepairListRequest, logger)
			case *ipcpb.ControlMessage_DvrRepairUploadOrder:
				go handleDVRRepairUploadOrder(x.DvrRepairUploadOrder, logger)
			case *ipcpb.ControlMessage_FreezeRequest:
				if freezeRequestHandler != nil {
					go freezeRequestHandler(x.FreezeRequest)
				}
			case *ipcpb.ControlMessage_CanDeleteResponse:
				// Handle can-delete response from Foghorn
				go handleCanDeleteResponse(x.CanDeleteResponse)
			case *ipcpb.ControlMessage_HeldClipCutsResponse:
				go handleHeldClipCutsResponse(x.HeldClipCutsResponse)
			case *ipcpb.ControlMessage_RelayResolveResponse:
				// Relay resolve response: route to the waiting goroutine keyed
				// by request_id.
				go handleRelayResolveResponse(x.RelayResolveResponse)
			case *ipcpb.ControlMessage_DvrSourceResponse:
				handleDVRSourceResponse(x.DvrSourceResponse)
			case *ipcpb.ControlMessage_AuthorizeRelayPullResponse:
				// Authorize-relay-pull response: route to the waiting goroutine.
				go handleAuthorizeRelayPullResponse(x.AuthorizeRelayPullResponse)
			case *ipcpb.ControlMessage_PlaybackGrant:
				handlePlaybackGrant(x.PlaybackGrant)
			case *ipcpb.ControlMessage_PlaybackGrantResponse:
				go handlePlaybackGrantResponse(x.PlaybackGrantResponse)
			case *ipcpb.ControlMessage_DtshSyncRequest:
				// Handle incremental .dtsh sync request from Foghorn
				if dtshSyncRequestHandler != nil {
					go dtshSyncRequestHandler(x.DtshSyncRequest)
				}
			case *ipcpb.ControlMessage_StopSessionsRequest:
				// Handle stop sessions request from Foghorn (billing suspension)
				if x.StopSessionsRequest.GetAuthorizationNonce() != "" {
					acceptStopSessionsAuthorization(x.StopSessionsRequest, connection)
				} else if x.StopSessionsRequest.GetRequestId() == "" {
					go handleStopSessions(logger, x.StopSessionsRequest)
				} else if stopSessionsNodeMatches(x.StopSessionsRequest, connection) {
					go handleConfirmedStopSessions(logger, x.StopSessionsRequest, connection)
				}
			case *ipcpb.ControlMessage_InvalidateSessionsRequest:
				// Re-run USER_NEW for active sessions after a playback policy
				// or signing-key change. Does NOT disconnect viewers.
				go handleInvalidateSessions(logger, x.InvalidateSessionsRequest)
			case *ipcpb.ControlMessage_DrainStreamRequest:
				// Old-owner drain after publisher replacement: unload lingering
				// buffer + disconnect viewers so they reselect via the new
				// owner. Idempotent. STALENESS FENCE: nuke_stream destroys by
				// runtime NAME with no session fencing at Mist, so a drain
				// that sat in a stalled control stream must NOT execute late —
				// by then the name may belong to a replacement publisher. A
				// command older than the acceptance window is refused with an
				// error response; the durable obligation re-dispatches a fresh
				// one if the drain is still owed.
				if sentAt := msg.GetSentAt(); sentAt == nil || time.Since(sentAt.AsTime()) > 15*time.Second {
					logger.WithFields(logging.Fields{
						"runtime_name": x.DrainStreamRequest.GetRuntimeName(),
						"age": func() string {
							if sentAt == nil {
								return "missing"
							}
							return time.Since(sentAt.AsTime()).String()
						}(),
					}).Warn("Refusing stale drain command (possible replacement publisher on this runtime name)")
					resp := &ipcpb.ControlMessage{Payload: &ipcpb.ControlMessage_DrainStreamResponse{
						DrainStreamResponse: &ipcpb.DrainStreamResponse{
							RuntimeName:      x.DrainStreamRequest.GetRuntimeName(),
							Error:            "drain command expired in transit",
							SourceGeneration: x.DrainStreamRequest.GetSourceGeneration(),
							TenantId:         x.DrainStreamRequest.GetTenantId(),
						},
					}}
					if err := stream.Send(resp); err != nil {
						logger.WithError(err).Warn("Failed to send stale-drain refusal")
					}
					continue
				}
				go handleDrainStream(logger, x.DrainStreamRequest, func(m *ipcpb.ControlMessage) {
					if err := stream.Send(m); err != nil {
						logger.WithError(err).Warn("Failed to send DrainStreamResponse")
					}
				})
			case *ipcpb.ControlMessage_ActivatePushTargets:
				if sentAt := msg.GetSentAt(); sentAt == nil || time.Since(sentAt.AsTime()) > 15*time.Second {
					logger.WithField("stream_name", x.ActivatePushTargets.GetStreamName()).Warn("Refusing stale push-target activation command")
					if err := stream.Send(&ipcpb.ControlMessage{Payload: &ipcpb.ControlMessage_ActivatePushTargetsResult{
						ActivatePushTargetsResult: &ipcpb.ActivatePushTargetsResult{
							StreamName:        x.ActivatePushTargets.GetStreamName(),
							Error:             "activation command expired in transit",
							SourceGeneration:  x.ActivatePushTargets.GetSourceGeneration(),
							TargetRevision:    x.ActivatePushTargets.GetTargetRevision(),
							ActivationAttempt: x.ActivatePushTargets.GetActivationAttempt(),
						},
					}}); err != nil {
						logger.WithError(err).Warn("Failed to send stale-activation refusal")
					}
					continue
				}
				dispatchActivatePushTargets(logger, x.ActivatePushTargets, connection, func(m *ipcpb.ControlMessage) {
					if err := stream.Send(m); err != nil {
						logger.WithError(err).Warn("Failed to send ActivatePushTargetsResult")
					}
				})
			case *ipcpb.ControlMessage_DeactivatePushTargets:
				if sentAt := msg.GetSentAt(); sentAt == nil || time.Since(sentAt.AsTime()) > 15*time.Second {
					logger.WithField("stream_name", x.DeactivatePushTargets.GetStreamName()).Warn("Refusing stale push-target deactivation command")
					if err := stream.Send(&ipcpb.ControlMessage{Payload: &ipcpb.ControlMessage_DeactivatePushTargetsResult{
						DeactivatePushTargetsResult: &ipcpb.DeactivatePushTargetsResult{
							StreamName: x.DeactivatePushTargets.GetStreamName(), SourceGeneration: x.DeactivatePushTargets.GetSourceGeneration(),
							TargetRevision: x.DeactivatePushTargets.GetTargetRevision(), Error: "deactivation command expired in transit",
						},
					}}); err != nil {
						logger.WithError(err).Warn("Failed to send stale-deactivation refusal")
					}
					continue
				}
				go handleDeactivatePushTargets(logger, x.DeactivatePushTargets, func(m *ipcpb.ControlMessage) {
					if err := stream.Send(m); err != nil {
						logger.WithError(err).Warn("Failed to send DeactivatePushTargetsResult")
					}
				})
			case *ipcpb.ControlMessage_ApplyManagedStream:
				go handleApplyManagedStream(logger, x.ApplyManagedStream)
			case *ipcpb.ControlMessage_RetractManagedStream:
				go handleRetractManagedStream(logger, x.RetractManagedStream)
			case *ipcpb.ControlMessage_ValidateEdgeTokenResponse:
				handleValidateEdgeTokenResponse(msg.GetRequestId(), x.ValidateEdgeTokenResponse)
			case *ipcpb.ControlMessage_EdgeMistAdminSessionResponse:
				handleEdgeMistAdminSessionResponse(msg.GetRequestId(), x.EdgeMistAdminSessionResponse)
			case *ipcpb.ControlMessage_ThumbnailUploadResponse:
				// ThumbnailUploaded drives Foghorn's verify → CAS → publish transition,
				// so the shared classifier routes it to durable local storage.
				go handleThumbnailUploadResponse(logger, x.ThumbnailUploadResponse, func(m *ipcpb.ControlMessage) {
					if err := sendControlMessage(m); err != nil {
						logger.WithError(err).Warn("ThumbnailUploaded completion queued for retry on reconnect")
					}
				})
			case *ipcpb.ControlMessage_ProcessingJobRequest:
				if processingJobHandler != nil {
					go processingJobHandler(x.ProcessingJobRequest, func(m *ipcpb.ControlMessage) {
						if err := sendControlMessage(m); err != nil {
							entry := logger.WithError(err).WithField("job_id", x.ProcessingJobRequest.GetJobId())
							if m.GetProcessingJobProgress() != nil {
								entry.Debug("Processing progress was not delivered")
							} else {
								entry.Warn("Processing result was not delivered immediately")
							}
						}
					})
				}
			}
		}
	}()

	for {
		select {
		case <-hbTicker.C:
			liveGenerations, generationsReported := liveIngestGenerationsForRegister()
			// Heartbeat carries the verified-applied managed-streams
			// snapshot Foghorn uses as ground truth for the reconciler.
			// A Send error means the bidi stream is broken; surface it
			// so the outer Start loop reconnects (Foghorn will then
			// receive a fresh snapshot via the new Register).
			if err := sendHeartbeatAndConfirmDurableOutbox(connection, &ipcpb.ControlMessage{
				SentAt: timestamppb.Now(),
				Payload: &ipcpb.ControlMessage_Heartbeat{Heartbeat: &ipcpb.Heartbeat{
					NodeId:                        nodeID,
					AppliedManagedStreams:         snapshotAppliedManagedStreamsForRegister(),
					LiveIngestGenerations:         liveGenerations,
					LiveIngestGenerationsReported: generationsReported,
				}},
			}); err != nil {
				return fmt.Errorf("heartbeat send or durable confirmation: %w", err)
			}
			select {
			case drainRequests <- struct{}{}:
			default:
			}
		case e := <-errCh:
			return e
		}
	}
}

func terminalEnrollmentControlError(code string) bool {
	switch code {
	case "ENROLLMENT_REQUIRED", "ENROLLMENT_FAILED", "ENROLLMENT_UNAVAILABLE", "IDENTITY_ROTATION_REQUIRED":
		return true
	default:
		return false
	}
}

func acceptConfigSeedApplyResult(logger logging.Logger, msg *ipcpb.ControlMessage) error {
	sendErr := sendControlMessage(msg)
	if sendErr != nil && !durableControlWasPersisted(sendErr) {
		logger.WithError(sendErr).Warn("Failed to durably accept ConfigSeedApplyResult ACK")
		return sendErr
	}
	return nil
}

// foghornStartsNoUpdateWithoutResultQueue reads Foghorn's first message on
// the stream, before the receive loop starts, settles the connection's
// contracts from it, and reports whether it announced
// starts_no_update_without_result_queue. A Foghorn that sends nothing within
// firstMessageWait did not.
func foghornStartsNoUpdateWithoutResultQueue(stream ipcpb.HelmsmanControl_ConnectClient, connection *streamConn) bool {
	first := make(chan *ipcpb.ControlMessage, 1)
	go func() {
		msg, err := stream.Recv()
		if err != nil {
			msg = nil
		}
		first <- msg
	}()
	select {
	case msg := <-first:
		if msg == nil {
			return false
		}
		connection.delivery.observe(msg)
		connection.updates.observe(msg)
		return msg.GetControlCapabilities().GetStartsNoUpdateWithoutResultQueue()
	case <-time.After(firstMessageWait):
		return false
	}
}

// firstMessageWait bounds how long registration waits for Foghorn's first
// message when it needs it: a Foghorn without ControlCapabilities sends
// nothing before it reads Register.
var firstMessageWait = 10 * time.Second

func prepareAndRegisterControlConnection(stream ipcpb.HelmsmanControl_ConnectClient, nodeID string, reg *ipcpb.ControlMessage) (*streamConn, error) {
	connection := newStreamConn(stream, nodeID)
	// A row sent on the previous connection but not confirmed by a later
	// successful exchange is uncertain; replay it idempotently on this one.
	if err := prepareDurableOutboxForEpoch(connection.epoch); err != nil {
		// Without the outbox an update result could not be kept across a
		// restart. A Foghorn that starts no update on such a node still gets
		// the registration, flagged, so it can reach the node for everything
		// else; with any other Foghorn the connection fails.
		if !foghornStartsNoUpdateWithoutResultQueue(stream, connection) {
			return nil, fmt.Errorf("prepare durable control outbox before registration: %w", err)
		}
		reg.GetRegister().UpdateResultsUnusable = true
		if pkgLogger != nil {
			pkgLogger.WithError(err).Error("Durable control outbox unusable: registering so Foghorn starts no edge update on this node until it is fixed")
		}
	}
	// Registration allocates upstream ownership and capability state. Do not
	// create that state until the local durable queue is safe to replay.
	if err := stream.Send(reg); err != nil {
		return nil, err
	}
	return connection, nil
}

func foghornControlServerName(addr, override string) string {
	if override = strings.TrimSpace(override); override != "" {
		return override
	}
	host := strings.TrimSpace(addr)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.Trim(strings.TrimSpace(host), "[]")
	if grpcutil.AddrIsFQDN(addr) && host != foghornInternalServerName && !strings.HasSuffix(host, ".internal") {
		return host
	}
	return foghornInternalServerName
}

func deriveRolesFromConfig(cfg *sidecarcfg.HelmsmanConfig) []string {
	var roles []string
	if cfg.CapIngest {
		roles = append(roles, "ingest")
	}
	if cfg.CapEdge {
		roles = append(roles, "edge")
	}
	if cfg.CapStorage {
		roles = append(roles, "storage")
	}
	if cfg.CapProcessing {
		roles = append(roles, "processing")
	}
	return roles
}

// collectNodeFingerprint builds a stable fingerprint from local network/machine info.
func collectNodeFingerprint() *ipcpb.NodeFingerprint {
	fp := &ipcpb.NodeFingerprint{}
	// Collect local IPs (exclude loopback, link-local). An interface list or
	// address list that cannot be read contributes no addresses.
	ifaces, err := net.Interfaces()
	if err != nil {
		ifaces = nil
	}
	for _, iface := range ifaces {
		addrs, addrErr := iface.Addrs()
		if addrErr != nil {
			continue
		}
		for _, a := range addrs {
			var ip net.IP
			switch v := a.(type) {
			case *net.IPNet:
				ip = v.IP
			case *net.IPAddr:
				ip = v.IP
			}
			if ip == nil || ip.IsLoopback() || ip.IsLinkLocalUnicast() {
				continue
			}
			if ip.To4() != nil {
				fp.LocalIpv4 = append(fp.LocalIpv4, ip.String())
			} else {
				fp.LocalIpv6 = append(fp.LocalIpv6, ip.String())
			}
		}
	}
	// Aggregate physical MACs (filter virtuals) into a single SHA-256
	var macs []string
	for _, iface := range ifaces {
		name := strings.ToLower(iface.Name)
		if strings.HasPrefix(name, "lo") || strings.HasPrefix(name, "docker") || strings.HasPrefix(name, "veth") || strings.HasPrefix(name, "br-") || strings.HasPrefix(name, "tun") || strings.HasPrefix(name, "tap") || strings.HasPrefix(name, "wg") {
			continue
		}
		if len(iface.HardwareAddr) == 0 {
			continue
		}
		macs = append(macs, strings.ToLower(iface.HardwareAddr.String()))
	}
	if len(macs) > 0 {
		sort.Strings(macs)
		sum := sha256.Sum256([]byte(strings.Join(macs, ",")))
		macHex := hex.EncodeToString(sum[:])
		fp.MacsSha256 = &macHex
	}
	// machine-id if present (host-provided, stable)
	if b, err := os.ReadFile("/etc/machine-id"); err == nil {
		mid := strings.TrimSpace(string(b))
		if mid != "" {
			sum := sha256.Sum256([]byte(mid))
			midHex := hex.EncodeToString(sum[:])
			fp.MachineIdSha256 = &midHex
		}
	}
	return fp
}

func urlEscape(s string) string {
	r := strings.NewReplacer(" ", "%20")
	return r.Replace(s)
}

// handleDVRStart handles DVR start requests from Foghorn (for storage nodes)
func handleDVRStart(logger logging.Logger, req *ipcpb.DVRStartRequest, send func(*ipcpb.ControlMessage)) {
	dvrHash := req.GetDvrHash()
	streamID := req.GetStreamId()
	internalName := req.GetInternalName()
	sourceRuntimeName := req.GetSourceRuntimeName()
	sourceURL := req.GetSourceBaseUrl()
	requestID := req.GetRequestId()
	config := req.GetConfig()

	logger.WithFields(logging.Fields{
		"dvr_hash":            dvrHash,
		"stream_id":           streamID,
		"internal_name":       internalName,
		"source_runtime_name": sourceRuntimeName,
		"source_url":          sourceURL,
		"request_id":          requestID,
		"format":              config.GetFormat(),
		"window_seconds":      config.GetDvrWindowSeconds(),
		"max_entries":         config.GetMaxEntries(),
		"retention_until":     config.GetRetentionUntil(),
	}).Info("Starting DVR recording")

	// Initialize DVR manager if not already done
	initDVRManager()

	// Reject a start that a newer stop has already superseded. This closes the
	// stop-overtakes-start race: if the DVRStop for this recording reached us before
	// its DVRStart (the start committed 'starting' on Foghorn but lost the send race),
	// starting now would leave a live Mist writer behind a terminal Foghorn row. The
	// stop tombstone at generation >= this start's generation means the stop won, so
	// this start is a no-op. Foghorn's row is already stopping/terminal, so we emit no
	// report — the stop path owns the terminal state.
	if dvrManager.dvrStartSupersededByStop(dvrHash, req.GetCommandGeneration()) {
		logger.WithFields(logging.Fields{
			"dvr_hash":         dvrHash,
			"start_generation": req.GetCommandGeneration(),
			"request_id":       requestID,
		}).Warn("DVR start superseded by a newer stop (stop overtook start); rejecting idempotently, not starting")
		return
	}

	// Start the DVR recording job
	if req.GetPreviousSourceRuntimeName() != "" {
		if err := dvrManager.RebindRecording(req, send); err != nil {
			logger.WithError(err).WithField("dvr_hash", dvrHash).Warn("Recording source handoff remains pending")
		}
		return
	}
	if err := dvrManager.StartRecording(dvrHash, streamID, internalName, sourceRuntimeName, sourceURL, config, send); err != nil {
		logger.WithFields(logging.Fields{
			"dvr_hash": dvrHash,
			"error":    err,
		}).Error("Failed to start DVR recording")

		// Send failure notification
		if send != nil {
			send(&ipcpb.ControlMessage{SentAt: timestamppb.Now(), Payload: &ipcpb.ControlMessage_DvrStopped{DvrStopped: &ipcpb.DVRStopped{
				SourceRuntimeName: sourceRuntimeName,
				RequestId:         requestID,
				DvrHash:           dvrHash,
				Status:            "failed",
				Error:             err.Error(),
				ManifestPath:      "",
				DurationSeconds:   0,
				SizeBytes:         0,
			}}})
		}
		return
	}

	logger.WithField("dvr_hash", dvrHash).Info("DVR recording started successfully")
}

// handleDVRStop handles DVR stop requests from Foghorn
func handleDVRStop(logger logging.Logger, req *ipcpb.DVRStopRequest, send func(*ipcpb.ControlMessage)) {
	dvrHash := req.GetDvrHash()
	requestID := req.GetRequestId()

	logger.WithFields(logging.Fields{
		"dvr_hash":   dvrHash,
		"request_id": requestID,
	}).Info("Stopping DVR recording")

	// Initialize DVR manager if not already done
	initDVRManager()

	// Record the stop tombstone FIRST, before applying the stop, so a stop that
	// arrived ahead of its own DVRStart (the start still in flight) blocks that racing
	// start from creating a live writer behind this terminal stop.
	dvrManager.recordDVRStopTombstone(dvrHash, req.GetCommandGeneration())

	// Stop the DVR recording job
	if err := dvrManager.StopRecordingWithSender(dvrHash, send); err != nil {
		logger.WithFields(logging.Fields{
			"dvr_hash": dvrHash,
			"error":    err,
		}).Error("Failed to stop DVR recording")

		// Only a recording this node holds no writer for gets a terminal report, and it names no
		// writer binding: Foghorn settles the recording from its ledger and clears the stop
		// obligation. Any other error leaves a job whose writer may still be live, so no report
		// is sent and the obligation re-sends the stop.
		if send != nil && errors.Is(err, errDVRRecordingNotFound) {
			send(&ipcpb.ControlMessage{SentAt: timestamppb.Now(), Payload: &ipcpb.ControlMessage_DvrStopped{DvrStopped: &ipcpb.DVRStopped{
				RequestId:       requestID,
				DvrHash:         dvrHash,
				Status:          "failed",
				Error:           err.Error(),
				ManifestPath:    "",
				DurationSeconds: 0,
				SizeBytes:       0,
			}}})
		}
		return
	}

	// The manager logs the outcome: stopped, or left open for the stop obligation.
	logger.WithField("dvr_hash", dvrHash).Debug("DVR stop command handled")
}

// handleClipDelete handles a clip delete request from Foghorn
func handleClipDelete(logger logging.Logger, req *ipcpb.ClipDeleteRequest, send func(*ipcpb.ControlMessage)) {
	clipHash := req.GetClipHash()
	requestID := req.GetRequestId()

	logger.WithFields(logging.Fields{
		"clip_hash":  clipHash,
		"request_id": requestID,
	}).Info("Deleting clip files")

	// Use the registered delete handler
	if deleteClipFn == nil {
		logger.Error("Clip delete handler not registered, cannot delete clip")
		return
	}

	sizeBytes, err := deleteClipFn(clipHash)
	if errors.Is(err, leases.ErrLeaseHeld) {
		// Delete was queued because a lease (or boot pause) blocks immediate
		// removal. The deferred-delete drain will send ArtifactDeleted when
		// bytes are actually gone (see leases_init.go onDeleted callback).
		logger.WithField("clip_hash", clipHash).Info("Clip delete queued; awaiting lease release")
		return
	}
	if err != nil {
		logger.WithFields(logging.Fields{
			"clip_hash": clipHash,
			"error":     err,
		}).Error("Failed to delete clip files")
		return
	}

	// Send artifact deleted notification back to Foghorn
	if send != nil {
		send(&ipcpb.ControlMessage{SentAt: timestamppb.Now(), Payload: &ipcpb.ControlMessage_ArtifactDeleted{ArtifactDeleted: &ipcpb.ArtifactDeleted{
			ArtifactHash: clipHash,
			ArtifactType: "clip",
			Reason:       "manual",
			NodeId:       getNodeID(),
			SizeBytes:    sizeBytes,
			DeletedAtMs:  time.Now().UnixMilli(),
		}}})
	}

	logger.WithFields(logging.Fields{
		"clip_hash":  clipHash,
		"size_bytes": sizeBytes,
	}).Info("Clip deleted successfully")
}

// handleDVRDelete handles a DVR delete request from Foghorn
func handleDVRDelete(logger logging.Logger, req *ipcpb.DVRDeleteRequest, send func(*ipcpb.ControlMessage)) {
	dvrHash := req.GetDvrHash()
	requestID := req.GetRequestId()

	logger.WithFields(logging.Fields{
		"dvr_hash":   dvrHash,
		"request_id": requestID,
	}).Info("Deleting DVR recording files")

	// Initialize DVR manager if not already done
	initDVRManager()
	deleteDVRRecording(dvrManager, logger, req, send)
}

// deleteDVRRecording deletes a DVR recording's files on dm once its push is
// confirmed stopped.
func deleteDVRRecording(dm *DVRManager, logger logging.Logger, req *ipcpb.DVRDeleteRequest, send func(*ipcpb.ControlMessage)) {
	dvrHash := req.GetDvrHash()
	requestID := req.GetRequestId()

	// Confirm the recording's Mist push is stopped BEFORE removing files: deleting
	// while a writer is live would leave Mist writing into a removed/recreated path.
	// A push absent from the list defers the delete until its absence converges;
	// Helmsman re-runs it on the evidence's own schedule. Any other unconfirmed
	// stop (list failure, a live push that won't stop) is left for Foghorn to
	// re-drive.
	confirmed, awaitingAbsence := dm.confirmDVRPushStopped(dvrHash)
	if !confirmed {
		if awaitingAbsence {
			dm.rerunWhenAbsenceCanCount(absenceRerunDelete, dvrHash, func() { deleteDVRRecording(dm, logger, req, send) })
			logger.WithField("dvr_hash", dvrHash).Info("DVR delete deferred until the recording's push absence converges")
			return
		}
		logger.WithField("dvr_hash", dvrHash).Warn("DVR delete deferred: recording stop not confirmed; will retry")
		return
	}
	dm.settleAbsenceRerun(absenceRerunDelete, dvrHash)

	// Use the registered delete handler
	if deleteDVRFn == nil {
		logger.Error("DVR delete handler not registered, cannot delete DVR")
		return
	}

	sizeBytes, err := deleteDVRFn(dvrHash)
	if errors.Is(err, leases.ErrLeaseHeld) {
		logger.WithField("dvr_hash", dvrHash).Info("DVR delete queued; awaiting lease release")
		return
	}
	if err != nil {
		logger.WithFields(logging.Fields{
			"dvr_hash": dvrHash,
			"error":    err,
		}).Error("Failed to delete DVR files")
		return
	}

	// Send DVR stopped notification with deleted status
	if send != nil {
		send(&ipcpb.ControlMessage{SentAt: timestamppb.Now(), Payload: &ipcpb.ControlMessage_DvrStopped{DvrStopped: &ipcpb.DVRStopped{
			RequestId: requestID,
			DvrHash:   dvrHash,
			Status:    "deleted",
		}}})
	}

	logger.WithFields(logging.Fields{
		"dvr_hash":   dvrHash,
		"size_bytes": sizeBytes,
	}).Info("DVR recording deleted successfully")
}

// handleVodDelete handles a VOD delete request from Foghorn
func handleVodDelete(logger logging.Logger, req *ipcpb.VodDeleteRequest, send func(*ipcpb.ControlMessage)) {
	vodHash := req.GetVodHash()
	requestID := req.GetRequestId()

	if current := req.GetCurrentSizeBytes(); current > 0 {
		handleReplacedVodDrop(logger, vodHash, requestID, current, req.GetCurrentObjectVersion(), send)
		return
	}
	logger.WithFields(logging.Fields{
		"vod_hash":   vodHash,
		"request_id": requestID,
	}).Info("Deleting VOD asset files")

	// Use the registered delete handler
	if deleteVodFn == nil {
		logger.Error("VOD delete handler not registered, cannot delete VOD")
		return
	}

	sizeBytes, err := deleteVodFn(vodHash)
	if errors.Is(err, leases.ErrLeaseHeld) {
		logger.WithField("vod_hash", vodHash).Info("VOD delete queued; awaiting lease release")
		return
	}
	if err != nil {
		logger.WithFields(logging.Fields{
			"vod_hash": vodHash,
			"error":    err,
		}).Error("Failed to delete VOD files")
		return
	}

	// Send artifact deleted notification back to Foghorn
	if send != nil {
		send(&ipcpb.ControlMessage{SentAt: timestamppb.Now(), Payload: &ipcpb.ControlMessage_ArtifactDeleted{ArtifactDeleted: &ipcpb.ArtifactDeleted{
			ArtifactHash: vodHash,
			ArtifactType: "vod",
			Reason:       "manual",
			NodeId:       getNodeID(),
			SizeBytes:    sizeBytes,
			DeletedAtMs:  time.Now().UnixMilli(),
		}}})
	}

	logger.WithFields(logging.Fields{
		"vod_hash":   vodHash,
		"size_bytes": sizeBytes,
	}).Info("VOD asset deleted successfully")
}

// handleReplacedVodDrop drops this node's copies of a VOD's previous version
// and answers the request with a VodVersionDropResult, whatever the outcome,
// so Foghorn confirms the node or tells it again. A dropped whole copy is
// also reported as deleted: a node that holds the current version keeps its
// placement.
func handleReplacedVodDrop(logger logging.Logger, vodHash, requestID string, currentSize uint64, objectVersion string, send func(*ipcpb.ControlMessage)) {
	if dropReplacedFn == nil {
		logger.Error("Replaced VOD handler not registered, cannot drop the previous version")
		return
	}
	drop, err := dropReplacedFn(vodHash, currentSize, objectVersion)
	result := &ipcpb.VodVersionDropResult{
		RequestId:            requestID,
		VodHash:              vodHash,
		CurrentSizeBytes:     currentSize,
		CurrentObjectVersion: objectVersion,
		FreedBytes:           drop.FreedBytes,
		HeldSizeBytes:        drop.HeldSizeBytes,
		RelayCacheBytes:      drop.RelayCacheBytes,
		NodeId:               getNodeID(),
	}
	switch {
	case err != nil:
		logger.WithError(err).WithField("vod_hash", vodHash).Info("Previous VOD version kept for now; Foghorn asks again")
		result.Outcome = ipcpb.VodVersionDropResult_OUTCOME_REFUSED
		result.Reason = err.Error()
	case drop.Removed:
		result.Outcome = ipcpb.VodVersionDropResult_OUTCOME_DROPPED
	default:
		result.Outcome = ipcpb.VodVersionDropResult_OUTCOME_NOT_HELD
	}
	if send == nil {
		return
	}
	if err == nil && drop.Dropped {
		send(&ipcpb.ControlMessage{SentAt: timestamppb.Now(), Payload: &ipcpb.ControlMessage_ArtifactDeleted{ArtifactDeleted: &ipcpb.ArtifactDeleted{
			ArtifactHash: vodHash,
			ArtifactType: "vod",
			Reason:       "replaced",
			NodeId:       result.NodeId,
			SizeBytes:    drop.FreedBytes,
			DeletedAtMs:  time.Now().UnixMilli(),
		}}})
	}
	send(&ipcpb.ControlMessage{SentAt: timestamppb.Now(), Payload: &ipcpb.ControlMessage_VodVersionDropResult{VodVersionDropResult: result}})
}

// DropReplacedVodLocally drops this node's copies of a previous version of a
// VOD that the node found itself (the relay met a copy of another size than
// the current version) and reports the outcome like an answer to Foghorn's
// request, without a request id.
func DropReplacedVodLocally(logger logging.Logger, vodHash string, currentSize uint64) {
	var send func(*ipcpb.ControlMessage)
	if stream := getStream(); stream != nil {
		send = func(m *ipcpb.ControlMessage) {
			if err := stream.Send(m); err != nil {
				logger.WithError(err).WithField("vod_hash", vodHash).Debug("Could not report a dropped previous VOD version")
			}
		}
	}
	handleReplacedVodDrop(logger, vodHash, "", currentSize, "", send)
}

// SendDVRStreamEndNotification notifies Foghorn that a stream has ended and DVR recording should stop
func SendDVRStreamEndNotification(internalName, nodeID string) error {
	stream := getStream()
	if stream == nil {
		return fmt.Errorf("gRPC control stream not connected")
	}

	// Create a DVR stop request with stream context
	dvrStopRequest := &ipcpb.DVRStopRequest{
		DvrHash:      "", // Empty hash means stop all recordings for this stream
		RequestId:    uuid.New().String(),
		InternalName: &internalName,
	}

	msg := &ipcpb.ControlMessage{SentAt: timestamppb.Now(), Payload: &ipcpb.ControlMessage_DvrStopRequest{DvrStopRequest: dvrStopRequest}}
	return stream.Send(msg)
}

// FreezePermissionHandler is called when Foghorn responds to a freeze permission request
type FreezePermissionHandler func(*ipcpb.FreezePermissionResponse)

// FreezeRequestHandler is called when Foghorn proactively requests a freeze/sync
type FreezeRequestHandler func(*ipcpb.FreezeRequest)

// DtshSyncRequestHandler is called when Foghorn sends a request to sync just the .dtsh file
type DtshSyncRequestHandler func(*ipcpb.DtshSyncRequest)

// ProcessingJobHandler is called when Foghorn sends a VOD processing job request
type ProcessingJobHandler func(*ipcpb.ProcessingJobRequest, func(*ipcpb.ControlMessage))

var (
	freezePermissionHandlers = make(map[string]chan *ipcpb.FreezePermissionResponse)
	freezePermissionMutex    = make(chan struct{}, 1)
	freezeRequestHandler     FreezeRequestHandler
	dtshSyncRequestHandler   DtshSyncRequestHandler
	processingJobHandler     ProcessingJobHandler

	// CanDelete request/response tracking
	canDeleteHandlers = make(map[string][]chan *ipcpb.CanDeleteResponse)
	canDeleteMutex    = make(chan struct{}, 1)

	// RelayResolve request/response tracking. Keyed by request_id (the relay
	// generates a UUID per outstanding resolve) because the same asset can be
	// resolved concurrently for different sessions.
	relayResolveHandlers = make(map[string]chan *ipcpb.RelayResolveResponse)
	relayResolveMutex    = make(chan struct{}, 1)

	// AuthorizeRelayPull request/response tracking (serving edge asks Foghorn
	// to authorize an inbound peer-relay pull). Same keyed-by-request_id model
	// as RelayResolve.
	authorizeRelayPullHandlers = make(map[string]chan *ipcpb.AuthorizeRelayPullResponse)
	authorizeRelayPullMutex    = make(chan struct{}, 1)
)

// SetFreezeRequestHandler sets the callback for proactive freeze requests from Foghorn
func SetFreezeRequestHandler(handler FreezeRequestHandler) {
	freezeRequestHandler = handler
}

// SetDtshSyncRequestHandler sets the callback for incremental .dtsh sync requests from Foghorn
func SetDtshSyncRequestHandler(handler DtshSyncRequestHandler) {
	dtshSyncRequestHandler = handler
}

// SetProcessingJobHandler sets the callback for processing job requests from Foghorn
func SetProcessingJobHandler(handler ProcessingJobHandler) {
	processingJobHandler = handler
}

// RequestFreezePermission asks Foghorn for permission and presigned URL to freeze an asset.
// This is a blocking call that waits for Foghorn's response.
func RequestFreezePermission(ctx context.Context, assetType, assetHash string, sizeBytes uint64) (*ipcpb.FreezePermissionResponse, error) {
	stream := getStream()
	if stream == nil {
		return nil, fmt.Errorf("gRPC control stream not connected")
	}

	requestID := uuid.New().String()
	responseChan := make(chan *ipcpb.FreezePermissionResponse, 1)

	// Register for response
	freezePermissionMutex <- struct{}{}
	freezePermissionHandlers[requestID] = responseChan
	<-freezePermissionMutex

	// Send request
	req := &ipcpb.FreezePermissionRequest{
		RequestId: requestID,
		AssetType: assetType,
		AssetHash: assetHash,
		SizeBytes: sizeBytes,
	}

	msg := &ipcpb.ControlMessage{SentAt: timestamppb.Now(), Payload: &ipcpb.ControlMessage_FreezePermissionRequest{FreezePermissionRequest: req}}
	if err := stream.Send(msg); err != nil {
		// Cleanup
		freezePermissionMutex <- struct{}{}
		delete(freezePermissionHandlers, requestID)
		<-freezePermissionMutex
		return nil, fmt.Errorf("failed to send freeze permission request: %w", err)
	}

	// Wait for response with timeout
	select {
	case resp := <-responseChan:
		// Cleanup
		freezePermissionMutex <- struct{}{}
		delete(freezePermissionHandlers, requestID)
		<-freezePermissionMutex
		return resp, nil
	case <-ctx.Done():
		// Cleanup on timeout
		freezePermissionMutex <- struct{}{}
		delete(freezePermissionHandlers, requestID)
		<-freezePermissionMutex
		return nil, ctx.Err()
	case <-time.After(30 * time.Second):
		// Cleanup on default timeout
		freezePermissionMutex <- struct{}{}
		delete(freezePermissionHandlers, requestID)
		<-freezePermissionMutex
		return nil, fmt.Errorf("timeout waiting for freeze permission response")
	}
}

// handleFreezePermissionResponse processes FreezePermissionResponse messages from the stream
func handleFreezePermissionResponse(response *ipcpb.FreezePermissionResponse) {
	if response == nil {
		return
	}
	freezePermissionMutex <- struct{}{}
	responseChan, exists := freezePermissionHandlers[response.RequestId]
	<-freezePermissionMutex

	if exists {
		offerResponse(responseChan, response)
	}
}

// RetryDVRSegmentUploadHandler is invoked when Foghorn asks the recording
// node to re-attempt upload of specific segments during finalization.
type RetryDVRSegmentUploadHandler func(*ipcpb.RetryDVRSegmentUpload)

// ReclaimDVRSegmentHandler is invoked when Foghorn issues a reclaim
// order for local DVR segment files after every overlapping chapter
// has reached state='frozen'. The handler MUST be idempotent
// (missing-file is success).
type ReclaimDVRSegmentHandler func(*ipcpb.ReclaimDVRSegment)

var (
	recordDVRSegmentHandlers  = make(map[string]chan *ipcpb.RecordDVRSegmentResponse)
	recordDVRSegmentMutex     = make(chan struct{}, 1)
	evictableSegmentsHandlers = make(map[string]chan *ipcpb.EvictableSegmentsResponse)
	evictableSegmentsMutex    = make(chan struct{}, 1)
	retryDVRSegmentHandler    RetryDVRSegmentUploadHandler
	reclaimDVRSegmentHandler  ReclaimDVRSegmentHandler
)

// SetRetryDVRSegmentHandler registers the callback for Foghorn-driven
// finalization retries. The handler runs on its own goroutine; if the local
// segment file still exists it should re-upload via the s3_key returned from
// the original RecordDVRSegment + emit MarkDVRSegmentUploaded on success, or
// emit DVRSegmentDropped(was_uploaded=false) when the local copy is gone.
func SetRetryDVRSegmentHandler(h RetryDVRSegmentUploadHandler) {
	retryDVRSegmentHandler = h
}

// SetReclaimDVRSegmentHandler registers the callback for Foghorn-driven
// reclaim orders. Invoked once every overlapping chapter has reached
// state='frozen'; the local segment file is safe to delete.
func SetReclaimDVRSegmentHandler(h ReclaimDVRSegmentHandler) {
	reclaimDVRSegmentHandler = h
}

// RecordDVRSegment asks Foghorn to insert a 'pending' ledger row for a new
// segment and mints a presigned PUT URL for the upload. Blocking; returns
// the response or an error / timeout. On Accepted=false the caller must
// not upload — the artifact is in a terminal state or the segment was
// rejected for another reason.
func RecordDVRSegment(
	ctx context.Context,
	dvrHash, segmentName, localPath string,
	mediaStartMs, mediaEndMs, durationMs int64,
) (*ipcpb.RecordDVRSegmentResponse, error) {
	return recordDVRSegment(ctx, dvrHash, segmentName, localPath, mediaStartMs, mediaEndMs, durationMs, false)
}

// RecordRecoveredDVRSegment is used only by startup reconciliation after
// reading a local DVR manifest with PDT timing. It lets Foghorn rebuild
// missing ledger rows for finalized artifacts without weakening live
// RECORDING_SEGMENT terminal rejection.
func RecordRecoveredDVRSegment(
	ctx context.Context,
	dvrHash, segmentName, localPath string,
	mediaStartMs, mediaEndMs, durationMs int64,
) (*ipcpb.RecordDVRSegmentResponse, error) {
	return recordDVRSegment(ctx, dvrHash, segmentName, localPath, mediaStartMs, mediaEndMs, durationMs, true)
}

func recordDVRSegment(
	ctx context.Context,
	dvrHash, segmentName, localPath string,
	mediaStartMs, mediaEndMs, durationMs int64,
	recoveryInsert bool,
) (*ipcpb.RecordDVRSegmentResponse, error) {
	stream := getStream()
	if stream == nil {
		return nil, fmt.Errorf("gRPC control stream not connected")
	}
	requestID := uuid.New().String()
	ch := make(chan *ipcpb.RecordDVRSegmentResponse, 1)

	recordDVRSegmentMutex <- struct{}{}
	recordDVRSegmentHandlers[requestID] = ch
	<-recordDVRSegmentMutex

	cleanup := func() {
		recordDVRSegmentMutex <- struct{}{}
		delete(recordDVRSegmentHandlers, requestID)
		<-recordDVRSegmentMutex
	}

	req := &ipcpb.RecordDVRSegmentRequest{
		RequestId:      requestID,
		DvrHash:        dvrHash,
		SegmentName:    segmentName,
		MediaStartMs:   mediaStartMs,
		MediaEndMs:     mediaEndMs,
		DurationMs:     durationMs,
		LocalPath:      localPath,
		NodeId:         getNodeID(),
		RecoveryInsert: recoveryInsert,
	}
	msg := &ipcpb.ControlMessage{SentAt: timestamppb.Now(), Payload: &ipcpb.ControlMessage_RecordDvrSegmentRequest{RecordDvrSegmentRequest: req}}
	if err := stream.Send(msg); err != nil {
		cleanup()
		return nil, fmt.Errorf("failed to send record_dvr_segment_request: %w", err)
	}
	select {
	case resp := <-ch:
		cleanup()
		return resp, nil
	case <-ctx.Done():
		cleanup()
		return nil, ctx.Err()
	case <-time.After(30 * time.Second):
		cleanup()
		return nil, fmt.Errorf("timeout waiting for record_dvr_segment response")
	}
}

func handleRecordDVRSegmentResponse(resp *ipcpb.RecordDVRSegmentResponse) {
	if resp == nil {
		return
	}
	recordDVRSegmentMutex <- struct{}{}
	ch, exists := recordDVRSegmentHandlers[resp.GetRequestId()]
	<-recordDVRSegmentMutex
	if exists {
		offerResponse(ch, resp)
	}
}

// SendMarkDVRSegmentUploaded reports that an S3 upload completed for a
// segment. The report is persisted locally before delivery because finalization
// depends on the ledger leaving its pending state.
func SendMarkDVRSegmentUploaded(dvrHash, segmentName string, sizeBytes uint64) error {
	msg := &ipcpb.ControlMessage{
		SentAt: timestamppb.Now(),
		Payload: &ipcpb.ControlMessage_MarkDvrSegmentUploaded{MarkDvrSegmentUploaded: &ipcpb.MarkDVRSegmentUploaded{
			RequestId:   uuid.New().String(),
			DvrHash:     dvrHash,
			SegmentName: segmentName,
			SizeBytes:   sizeBytes,
		}},
	}
	return sendControlMessage(msg)
}

// SendDVRSegmentDropped reports a forced eviction. wasUploaded distinguishes
// safe local cleanup (Foghorn marks deleted_local; chapter finalization
// recovers from S3) from data loss before upload (Foghorn marks
// lost_local; internal chapter loss moves to failed_source_missing).
func SendDVRSegmentDropped(
	dvrHash, segmentName, reason, localPath string,
	mediaStartMs, mediaEndMs, durationMs int64,
	sizeBytes uint64,
	wasUploaded bool,
) error {
	msg := &ipcpb.ControlMessage{
		SentAt: timestamppb.Now(),
		Payload: &ipcpb.ControlMessage_DvrSegmentDropped{DvrSegmentDropped: &ipcpb.DVRSegmentDropped{
			RequestId:    uuid.New().String(),
			DvrHash:      dvrHash,
			SegmentName:  segmentName,
			Reason:       reason,
			DurationMs:   durationMs,
			MediaStartMs: mediaStartMs,
			MediaEndMs:   mediaEndMs,
			SizeBytes:    sizeBytes,
			DroppedAt:    time.Now().Unix(),
			WasUploaded:  wasUploaded,
			LocalPath:    localPath,
		}},
	}
	return sendControlMessage(msg)
}

// RequestEvictableSegments asks Foghorn for the authoritative list of
// segments safe to delete locally for a DVR. Blocking; returns the
// response or an error / timeout.
func RequestEvictableSegments(ctx context.Context, dvrHash string, maxCount int32) (*ipcpb.EvictableSegmentsResponse, error) {
	stream := getStream()
	if stream == nil {
		return nil, fmt.Errorf("gRPC control stream not connected")
	}
	requestID := uuid.New().String()
	ch := make(chan *ipcpb.EvictableSegmentsResponse, 1)

	evictableSegmentsMutex <- struct{}{}
	evictableSegmentsHandlers[requestID] = ch
	<-evictableSegmentsMutex

	cleanup := func() {
		evictableSegmentsMutex <- struct{}{}
		delete(evictableSegmentsHandlers, requestID)
		<-evictableSegmentsMutex
	}

	req := &ipcpb.EvictableSegmentsRequest{
		RequestId: requestID,
		DvrHash:   dvrHash,
		MaxCount:  maxCount,
	}
	msg := &ipcpb.ControlMessage{SentAt: timestamppb.Now(), Payload: &ipcpb.ControlMessage_EvictableSegmentsRequest{EvictableSegmentsRequest: req}}
	if err := stream.Send(msg); err != nil {
		cleanup()
		return nil, fmt.Errorf("failed to send evictable_segments_request: %w", err)
	}
	select {
	case resp := <-ch:
		cleanup()
		return resp, nil
	case <-ctx.Done():
		cleanup()
		return nil, ctx.Err()
	case <-time.After(15 * time.Second):
		cleanup()
		return nil, fmt.Errorf("timeout waiting for evictable_segments response")
	}
}

func handleEvictableSegmentsResponse(resp *ipcpb.EvictableSegmentsResponse) {
	if resp == nil {
		return
	}
	evictableSegmentsMutex <- struct{}{}
	ch, exists := evictableSegmentsHandlers[resp.GetRequestId()]
	<-evictableSegmentsMutex
	if exists {
		offerResponse(ch, resp)
	}
}

var (
	restoreLocalSegmentIndexHandlers = make(map[string]chan *ipcpb.RestoreLocalSegmentIndexResponse)
	restoreLocalSegmentIndexMutex    = make(chan struct{}, 1)
)

// SendRestoreLocalSegmentIndex sends a bounded reconciliation batch to
// Foghorn after a sidecar restart. Caller batches discovered local
// (artifact_hash, segment_name) pairs into pages of ~500. Foghorn answers
// with current ledger state; the response populates the local cache index.
//
// This is the only sanctioned restart-reconciliation RPC — there is no
// "give me all segments for this DVR" call, in keeping with the
// bounded-operations invariant for unbounded artifact lifetime.
func SendRestoreLocalSegmentIndex(ctx context.Context, dvrHash string, segmentNames []string) (*ipcpb.RestoreLocalSegmentIndexResponse, error) {
	stream := getStream()
	if stream == nil {
		return nil, fmt.Errorf("gRPC control stream not connected")
	}
	if len(segmentNames) == 0 {
		return &ipcpb.RestoreLocalSegmentIndexResponse{DvrHash: dvrHash}, nil
	}
	return sendRestoreLocalSegmentIndexRequest(ctx, stream, dvrHash, segmentNames)
}

// LookupDVRRecordingState asks Foghorn for a recording's status and dispatch node alone, for a
// recording directory that holds no segment to ask about. Foghorn answers them to the recording's
// owner only; a Foghorn that predates the lookup answers neither, which reads as nothing to adopt.
func LookupDVRRecordingState(ctx context.Context, dvrHash string) (status, nodeID string, err error) {
	stream := getStream()
	if stream == nil {
		return "", "", fmt.Errorf("gRPC control stream not connected")
	}
	resp, err := sendRestoreLocalSegmentIndexRequest(ctx, stream, dvrHash, nil)
	if err != nil {
		return "", "", err
	}
	return resp.GetRecordingStatus(), resp.GetRecordingNodeId(), nil
}

func sendRestoreLocalSegmentIndexRequest(ctx context.Context, stream ipcpb.HelmsmanControl_ConnectClient, dvrHash string, segmentNames []string) (*ipcpb.RestoreLocalSegmentIndexResponse, error) {
	// Foghorn runs every lookup it receives on one of the node's two lookup
	// slots, whether or not anyone still waits for the reply.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	requestID := uuid.New().String()
	ch := make(chan *ipcpb.RestoreLocalSegmentIndexResponse, 1)

	restoreLocalSegmentIndexMutex <- struct{}{}
	restoreLocalSegmentIndexHandlers[requestID] = ch
	<-restoreLocalSegmentIndexMutex

	cleanup := func() {
		restoreLocalSegmentIndexMutex <- struct{}{}
		delete(restoreLocalSegmentIndexHandlers, requestID)
		<-restoreLocalSegmentIndexMutex
	}

	req := &ipcpb.RestoreLocalSegmentIndexRequest{
		RequestId:    requestID,
		DvrHash:      dvrHash,
		SegmentNames: segmentNames,
		NodeId:       getNodeID(),
	}
	msg := &ipcpb.ControlMessage{SentAt: timestamppb.Now(), Payload: &ipcpb.ControlMessage_RestoreLocalSegmentIndexRequest{RestoreLocalSegmentIndexRequest: req}}
	if err := stream.Send(msg); err != nil {
		cleanup()
		return nil, fmt.Errorf("failed to send restore_local_segment_index_request: %w", err)
	}
	select {
	case resp := <-ch:
		cleanup()
		if resp.GetUnavailable() {
			return nil, fmt.Errorf("foghorn could not read the segment ledger for %s", dvrHash)
		}
		return resp, nil
	case <-ctx.Done():
		cleanup()
		return nil, ctx.Err()
	case <-time.After(30 * time.Second):
		cleanup()
		return nil, fmt.Errorf("timeout waiting for restore_local_segment_index response")
	}
}

func handleRestoreLocalSegmentIndexResponse(resp *ipcpb.RestoreLocalSegmentIndexResponse) {
	if resp == nil {
		return
	}
	restoreLocalSegmentIndexMutex <- struct{}{}
	ch, exists := restoreLocalSegmentIndexHandlers[resp.GetRequestId()]
	<-restoreLocalSegmentIndexMutex
	if exists {
		offerResponse(ch, resp)
	}
}

// SendFreezeProgress sends upload progress to Foghorn
func SendFreezeProgress(requestID, assetHash string, percent uint32, bytesUploaded uint64) error {
	stream := getStream()
	if stream == nil {
		return fmt.Errorf("gRPC control stream not connected")
	}

	progress := &ipcpb.FreezeProgress{
		RequestId:     requestID,
		AssetHash:     assetHash,
		Percent:       percent,
		BytesUploaded: bytesUploaded,
	}

	msg := &ipcpb.ControlMessage{SentAt: timestamppb.Now(), Payload: &ipcpb.ControlMessage_FreezeProgress{FreezeProgress: progress}}
	return stream.Send(msg)
}

// SendStorageLifecycle sends a live storage telemetry sample to Foghorn.
// It is intentionally dropped while disconnected; authoritative catalog state
// converges through inventory and sync-completion messages.
func SendStorageLifecycle(data *ipcpb.StorageLifecycleData) error {
	trigger := &ipcpb.MistTrigger{
		TriggerType: "storage_lifecycle",
		RequestId:   uuid.New().String(),
		NodeId:      getNodeID(),
		Blocking:    false,
		TriggerPayload: &ipcpb.MistTrigger_StorageLifecycleData{
			StorageLifecycleData: data,
		},
	}

	msg := &ipcpb.ControlMessage{SentAt: timestamppb.Now(), Payload: &ipcpb.ControlMessage_MistTrigger{MistTrigger: trigger}}
	return sendControlMessage(msg)
}

// IsConnected returns true if the control stream is connected
func IsConnected() bool {
	return getStream() != nil
}

// relayBaseURL returns the URL Mist on this node uses to reach Helmsman's
// /internal/artifact/* read-through relay: HELMSMAN_RELAY_BASE_URL, which
// defaults to http://127.0.0.1:18007 because Mist and Helmsman share
// loopback on native hosts and inside the edge container.
func relayBaseURL() string {
	return strings.TrimRight(appconfig.Runtime().RelayBaseURL, "/")
}

// RequestCanDelete asks Foghorn if it's safe to delete a local artifact copy.
// Returns true if the asset is synced to S3 and can be safely deleted locally.
// Also returns warm_duration_ms (how long the asset was cached before eviction).
func RequestCanDelete(ctx context.Context, assetHash string) (bool, string, int64, error) {
	stream := getStream()
	if stream == nil {
		return false, "", 0, fmt.Errorf("gRPC control stream not connected")
	}

	responseChan := make(chan *ipcpb.CanDeleteResponse, 1)

	// Register for response
	canDeleteMutex <- struct{}{}
	canDeleteHandlers[assetHash] = append(canDeleteHandlers[assetHash], responseChan)
	<-canDeleteMutex
	defer func() {
		canDeleteMutex <- struct{}{}
		waiting := slices.DeleteFunc(canDeleteHandlers[assetHash], func(c chan *ipcpb.CanDeleteResponse) bool { return c == responseChan })
		if len(waiting) == 0 {
			delete(canDeleteHandlers, assetHash)
		} else {
			canDeleteHandlers[assetHash] = waiting
		}
		<-canDeleteMutex
	}()

	// Send request
	req := &ipcpb.CanDeleteRequest{
		AssetHash: assetHash,
		NodeId:    getNodeID(),
	}

	msg := &ipcpb.ControlMessage{SentAt: timestamppb.Now(), Payload: &ipcpb.ControlMessage_CanDeleteRequest{CanDeleteRequest: req}}
	if err := stream.Send(msg); err != nil {
		return false, "", 0, fmt.Errorf("failed to send can-delete request: %w", err)
	}

	// Wait for response with timeout
	select {
	case resp := <-responseChan:
		return resp.SafeToDelete, resp.Reason, resp.WarmDurationMs, nil
	case <-ctx.Done():
		return false, "", 0, ctx.Err()
	case <-time.After(10 * time.Second):
		return false, "", 0, fmt.Errorf("timeout waiting for can-delete response")
	}
}

var (
	heldClipCutsMu       sync.Mutex
	heldClipCutsHandlers = map[string]chan *ipcpb.HeldClipCutsResponse{}
)

// RequestEndedClipCuts asks Foghorn which jobs of the given clip cuts have
// ended. A Foghorn that predates the request does not answer, which is an error.
func RequestEndedClipCuts(ctx context.Context, cuts []*ipcpb.HeldClipCut) ([]string, error) {
	stream := getStream()
	if stream == nil {
		return nil, fmt.Errorf("gRPC control stream not connected")
	}
	id := uuid.NewString()
	response := make(chan *ipcpb.HeldClipCutsResponse, 1)
	heldClipCutsMu.Lock()
	heldClipCutsHandlers[id] = response
	heldClipCutsMu.Unlock()
	defer func() {
		heldClipCutsMu.Lock()
		delete(heldClipCutsHandlers, id)
		heldClipCutsMu.Unlock()
	}()
	msg := &ipcpb.ControlMessage{SentAt: timestamppb.Now(), Payload: &ipcpb.ControlMessage_HeldClipCutsRequest{
		HeldClipCutsRequest: &ipcpb.HeldClipCutsRequest{RequestId: id, Cuts: cuts},
	}}
	if err := stream.Send(msg); err != nil {
		return nil, fmt.Errorf("send held clip cuts request: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	select {
	case resp := <-response:
		return resp.GetEndedJobIds(), nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func handleHeldClipCutsResponse(response *ipcpb.HeldClipCutsResponse) {
	heldClipCutsMu.Lock()
	waiting := heldClipCutsHandlers[response.GetRequestId()]
	heldClipCutsMu.Unlock()
	if waiting != nil {
		offerResponse(waiting, response)
	}
}

// handleCanDeleteResponse processes CanDeleteResponse messages from the stream
func handleCanDeleteResponse(response *ipcpb.CanDeleteResponse) {
	if response == nil {
		return
	}
	canDeleteMutex <- struct{}{}
	defer func() { <-canDeleteMutex }()
	for _, waiting := range canDeleteHandlers[response.AssetHash] {
		offerResponse(waiting, response)
	}
}

// RequestRelayResolve asks Foghorn for the durable source coordinates of an
// asset Helmsman is about to serve via the /internal/artifact/* relay. The
// response carries presigned media GET, optional .dtsh GET/PUT, expected
// size, and (for DVR) the full chapter segment ref list.
//
// Caller-side semantics:
//   - requestID must be unique per outstanding request (UUID recommended).
//   - The TTL on media_presigned_url is in the response; the relay should
//     cache resolves in memory for url_ttl_seconds * 0.8 and refresh on TTL
//     expiry to handle long playback sessions.
//   - state != PLAYABLE means the relay should not attempt to fetch S3 —
//     handle SOURCE_MISSING (404/500), ACTIVE_DVR (refuse + retry-after),
//     and GAP (HLS gap marker) at the HTTP layer.
func RequestRelayResolve(ctx context.Context, req *ipcpb.RelayResolveRequest) (*ipcpb.RelayResolveResponse, error) {
	stream := getStream()
	if stream == nil {
		return nil, fmt.Errorf("gRPC control stream not connected")
	}
	if req == nil || req.GetRequestId() == "" {
		return nil, fmt.Errorf("relay resolve request must have a request_id")
	}
	if req.NodeId == "" {
		req.NodeId = getNodeID()
	}

	responseChan := make(chan *ipcpb.RelayResolveResponse, 1)

	relayResolveMutex <- struct{}{}
	relayResolveHandlers[req.GetRequestId()] = responseChan
	<-relayResolveMutex

	msg := &ipcpb.ControlMessage{
		RequestId: req.GetRequestId(),
		SentAt:    timestamppb.Now(),
		Payload:   &ipcpb.ControlMessage_RelayResolveRequest{RelayResolveRequest: req},
	}
	if err := stream.Send(msg); err != nil {
		relayResolveMutex <- struct{}{}
		delete(relayResolveHandlers, req.GetRequestId())
		<-relayResolveMutex
		return nil, fmt.Errorf("failed to send relay resolve request: %w", err)
	}

	defer func() {
		relayResolveMutex <- struct{}{}
		delete(relayResolveHandlers, req.GetRequestId())
		<-relayResolveMutex
	}()

	select {
	case resp := <-responseChan:
		return resp, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(10 * time.Second):
		return nil, fmt.Errorf("timeout waiting for relay resolve response")
	}
}

// handleRelayResolveResponse routes inbound RelayResolveResponse messages to
// the waiting goroutine. Keyed by request_id (NOT asset_hash) because the
// same asset is resolved concurrently per session.
func handleRelayResolveResponse(response *ipcpb.RelayResolveResponse) {
	if response == nil || response.GetRequestId() == "" {
		return
	}
	relayResolveMutex <- struct{}{}
	responseChan, exists := relayResolveHandlers[response.GetRequestId()]
	<-relayResolveMutex
	if exists {
		offerResponse(responseChan, response)
	}
}

// RequestAuthorizeRelayPull asks Foghorn whether an inbound peer-relay pull
// (which presented an opaque grant id) is authorized. The serving edge holds
// no signing key; Foghorn matches the grant it minted at resolve time against
// the artifact + exact request path. Fail-closed: any error/timeout is the
// caller's cue to deny.
func RequestAuthorizeRelayPull(ctx context.Context, req *ipcpb.AuthorizeRelayPullRequest) (*ipcpb.AuthorizeRelayPullResponse, error) {
	stream := getStream()
	if stream == nil {
		return nil, fmt.Errorf("gRPC control stream not connected")
	}
	if req == nil || req.GetRequestId() == "" {
		return nil, fmt.Errorf("authorize relay pull request must have a request_id")
	}

	responseChan := make(chan *ipcpb.AuthorizeRelayPullResponse, 1)

	authorizeRelayPullMutex <- struct{}{}
	authorizeRelayPullHandlers[req.GetRequestId()] = responseChan
	<-authorizeRelayPullMutex

	defer func() {
		authorizeRelayPullMutex <- struct{}{}
		delete(authorizeRelayPullHandlers, req.GetRequestId())
		<-authorizeRelayPullMutex
	}()

	msg := &ipcpb.ControlMessage{
		RequestId: req.GetRequestId(),
		SentAt:    timestamppb.Now(),
		Payload:   &ipcpb.ControlMessage_AuthorizeRelayPullRequest{AuthorizeRelayPullRequest: req},
	}
	if err := stream.Send(msg); err != nil {
		return nil, fmt.Errorf("failed to send authorize relay pull request: %w", err)
	}

	select {
	case resp := <-responseChan:
		return resp, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(5 * time.Second):
		return nil, fmt.Errorf("timeout waiting for authorize relay pull response")
	}
}

// handleAuthorizeRelayPullResponse routes inbound responses to the waiting
// goroutine, keyed by request_id.
func handleAuthorizeRelayPullResponse(response *ipcpb.AuthorizeRelayPullResponse) {
	if response == nil || response.GetRequestId() == "" {
		return
	}
	authorizeRelayPullMutex <- struct{}{}
	responseChan, exists := authorizeRelayPullHandlers[response.GetRequestId()]
	<-authorizeRelayPullMutex
	if exists {
		offerResponse(responseChan, response)
	}
}

// SendSyncComplete notifies Foghorn that a sync operation has completed.
// Called after successfully uploading an artifact to S3 (while keeping the local copy).
// dtshIncluded indicates whether the .dtsh index file was included in the sync.
// localMissing=true signals the local source file is gone (ENOENT) before sync;
// Foghorn marks the row sync_status='lost_local' (terminal) and stops retries.
func SendSyncComplete(requestID, assetHash, status string, sizeBytes uint64, errMsg string, dtshIncluded bool, localMissing bool, indexVersion *int64) error {
	complete := &ipcpb.SyncComplete{
		RequestId:    requestID,
		AssetHash:    assetHash,
		Status:       status,
		SizeBytes:    sizeBytes,
		Error:        errMsg,
		DtshIncluded: dtshIncluded,
		LocalMissing: localMissing,
		IndexVersion: indexVersion,
	}

	msg := &ipcpb.ControlMessage{SentAt: timestamppb.Now(), Payload: &ipcpb.ControlMessage_SyncComplete{SyncComplete: complete}}
	return sendControlMessage(msg)
}

// handleStopSessions terminates all sessions, viewers and publisher input, of
// the given streams on this node. Foghorn sends it when a tenant is suspended.
func handleStopSessions(logger logging.Logger, req *ipcpb.StopSessionsRequest) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := stopSessionsEffect(ctx, logger, req, nil); err != nil {
		logger.WithError(err).WithField("tenant_id", req.GetTenantId()).Warn("Failed to stop sessions via MistServer API")
	}
}

// handleInvalidateSessions re-runs USER_NEW for active sessions on the listed
// streams without disconnecting viewers. Used after a playback policy or
// signing-key change so MistServer's per-session decision cache is rebuilt
// against the fresh policy.
//
// Streams whose playback grant this edge holds are re-checked by the grant
// store instead: one grant fetch per stream and a local re-check that
// invalidates only the sessions that now fail. The rest map to MistServer's
// `invalidate_sessions` JSON API. Distinct from handleStopSessions — stop
// disconnects, invalidate re-evaluates.
func handleInvalidateSessions(logger logging.Logger, req *ipcpb.InvalidateSessionsRequest) {
	if req == nil || len(req.StreamNames) == 0 {
		return
	}
	if sessions := currentPlaybackGrantSessions(); sessions != nil {
		untracked := sessions.RecheckStreams(req.StreamNames)
		if held := len(req.StreamNames) - len(untracked); held > 0 {
			logger.WithFields(logging.Fields{
				"tenant_id": req.TenantId, "reason": req.Reason, "streams_on_grant": held,
			}).Info("Re-checking granted streams' sessions on their playback grants")
		}
		if len(untracked) == 0 {
			return
		}
		req = &ipcpb.InvalidateSessionsRequest{StreamNames: untracked, TenantId: req.GetTenantId(), Reason: req.GetReason()}
	}

	cfg := currentConfig
	if cfg == nil {
		logger.Warn("config not initialized; cannot invalidate sessions")
		return
	}

	mistClient := mist.NewClient(logger, appconfig.MistClient())
	if cfg.MistServerURL != "" {
		mistClient.BaseURL = cfg.MistServerURL
	}

	logger.WithFields(logging.Fields{
		"tenant_id":    req.TenantId,
		"reason":       req.Reason,
		"stream_count": len(req.StreamNames),
		"stream_names": req.StreamNames,
	}).Info("Invalidating sessions to re-run USER_NEW")

	if err := mistClient.InvalidateSessionsMultiple(req.StreamNames); err != nil {
		logger.WithFields(logging.Fields{
			"tenant_id":    req.TenantId,
			"reason":       req.Reason,
			"stream_names": req.StreamNames,
			"error":        err,
		}).Error("Failed to invalidate sessions via MistServer API")
		return
	}

	logger.WithFields(logging.Fields{
		"tenant_id":    req.TenantId,
		"reason":       req.Reason,
		"stream_names": req.StreamNames,
	}).Info("Successfully invalidated sessions; viewers will renegotiate against fresh policy")
}

// handleDrainStream drops the lingering Mist buffer for a runtime name
// and disconnects its viewer sessions on this node. Issued by Foghorn's
// admission-effects worker after the database-confirmed source projection moves to a new publisher
// node; the durable obligation keeps re-dispatching until the DrainStreamResponse confirms the
// drain, so viewers do not remain on a stale buffer. Idempotent — an absent stream returns success
// with unloaded=false.
func handleDrainStream(logger logging.Logger, req *ipcpb.DrainStreamRequest, send func(*ipcpb.ControlMessage)) {
	if send != nil {
		originalSend := send
		send = func(message *ipcpb.ControlMessage) {
			if response := message.GetDrainStreamResponse(); response != nil {
				response.TenantId = req.GetTenantId()
			}
			originalSend(message)
		}
	}
	runtimeName := strings.TrimSpace(req.GetRuntimeName())
	if runtimeName == "" {
		return
	}
	priorGeneration := strings.TrimSpace(req.GetPriorOwnerSourceGeneration())
	generationFence, generationKnown := lockIngestFence(runtimeName, false)
	currentGeneration := ""
	if generationKnown {
		currentGeneration = generationFence.generation
		generationKnown = currentGeneration != ""
	}
	if priorGeneration == "" || !generationKnown {
		if generationFence != nil {
			generationFence.Unlock()
		}
		logger.WithFields(logging.Fields{
			"runtime_name":              runtimeName,
			"expected_prior_generation": priorGeneration,
		}).Warn("Refusing drain without an exact local publisher generation")
		if send != nil {
			send(&ipcpb.ControlMessage{Payload: &ipcpb.ControlMessage_DrainStreamResponse{
				DrainStreamResponse: &ipcpb.DrainStreamResponse{
					RuntimeName:      runtimeName,
					Error:            "local publisher generation is unknown",
					SourceGeneration: req.GetSourceGeneration(),
				},
			}})
		}
		return
	}
	if currentGeneration != priorGeneration {
		generationFence.Unlock()
		logger.WithFields(logging.Fields{
			"runtime_name":              runtimeName,
			"expected_prior_generation": priorGeneration,
			"current_generation":        currentGeneration,
		}).Warn("Refusing drain for a superseded local publisher generation")
		// A different admitted generation proves the exact prior generation is no longer the local
		// runtime owner. Complete the drain obligation without touching Mist.
		if send != nil {
			send(&ipcpb.ControlMessage{Payload: &ipcpb.ControlMessage_DrainStreamResponse{
				DrainStreamResponse: &ipcpb.DrainStreamResponse{
					RuntimeName:      runtimeName,
					SourceGeneration: req.GetSourceGeneration(),
				},
			}})
		}
		return
	}

	cfg := currentConfig
	if cfg == nil {
		generationFence.Unlock()
		logger.WithField("runtime_name", runtimeName).Warn("config not initialized; cannot drain stream")
		if send != nil {
			send(&ipcpb.ControlMessage{Payload: &ipcpb.ControlMessage_DrainStreamResponse{
				DrainStreamResponse: &ipcpb.DrainStreamResponse{
					RuntimeName:      runtimeName,
					Error:            "config not initialized",
					SourceGeneration: req.GetSourceGeneration(),
				},
			}})
		}
		return
	}
	mistClient := mist.NewClient(logger, appconfig.MistClient())
	if cfg.MistServerURL != "" {
		mistClient.BaseURL = cfg.MistServerURL
	}

	logger.WithFields(logging.Fields{
		"runtime_name": runtimeName,
		"reason":       req.GetReason(),
	}).Info("Draining lingering Mist stream after publisher replacement")

	// Disconnect viewer sessions first so they reselect via PLAY_REWRITE
	// at the new owner. The Mist stop_sessions API doesn't return a count;
	// the response counter is best-effort/0 today.
	var partialErr string
	if err := mistClient.StopSessions(runtimeName); err != nil {
		logger.WithFields(logging.Fields{
			"runtime_name": runtimeName,
			"error":        err,
		}).Warn("StopSessions during drain failed; continuing")
		partialErr = "stop_sessions: " + err.Error()
	}

	// NukeStream (MistUtilNuke) is the correct operation for wildcard
	// instances like live+<x> / processing+<x>: deletestream only removes
	// configured stream entries (Controller::Storage["streams"]), and
	// wildcard instances are runtime-only — not in that map. nuke_stream
	// stops input/pull PIDs, wipes stream state, kills lingering
	// processes, and unlinks locks. Asynchronous on the controller side;
	// isolated runtimes require a subsequent authoritative inventory omission
	// before the acknowledgement can complete the drain obligation.
	unloaded := false
	if err := mistClient.NukeStream(runtimeName); err != nil {
		logger.WithFields(logging.Fields{
			"runtime_name": runtimeName,
			"error":        err,
		}).Warn("NukeStream during drain failed")
		if partialErr != "" {
			partialErr += "; "
		}
		partialErr += "nuke_stream: " + err.Error()
	} else {
		unloaded = true
	}
	if unloaded {
		if _, isolated := streamident.ParseRuntimeBinding(runtimeName); isolated {
			probeCtx, cancel := context.WithTimeout(context.Background(), dvrSourceStateTimeout)
			absent, err := isolatedRuntimeAbsent(probeCtx, mistClient, runtimeName)
			cancel()
			unloaded = absent && err == nil
			if !unloaded {
				if partialErr != "" {
					partialErr += "; "
				}
				if err != nil {
					partialErr += "runtime absence unknown: " + err.Error()
				} else {
					partialErr += "runtime stop pending"
				}
			}
		}
	}

	// Clear any DVR override the previous owner registered for this runtime name so publisher
	// replacement does not leave a STREAM_SOURCE override pointing at a closed publisher.
	ClearDVRSourceOverride(runtimeName)
	// The destructive Mist operations and generation recording share this runtime fence. A
	// successor response either won before our check (making this command a no-op) or waits until
	// the exact prior generation is fully drained.
	generationFence.Unlock()

	if send != nil {
		send(&ipcpb.ControlMessage{Payload: &ipcpb.ControlMessage_DrainStreamResponse{
			DrainStreamResponse: &ipcpb.DrainStreamResponse{
				RuntimeName:      runtimeName,
				Unloaded:         unloaded,
				Error:            partialErr,
				SourceGeneration: req.GetSourceGeneration(),
			},
		}})
	}
}

// restreamDestinationPolicyFromEnvironment builds the multistream destination
// policy from the current typed configuration on every activation, so a
// SIGHUP env-file reload applies to the next activation.
var restreamDestinationPolicyFromEnvironment = func() (restream.DestinationPolicy, error) {
	rt := appconfig.Runtime()
	return restreamDestinationPolicy(rt.RestreamAllowPrivateDestinations, rt.RestreamAllowedPrivateCIDRs, rt.RestreamDeniedCIDRs)
}

// restreamDestinationPolicy is the operator's policy for this edge, which is
// the host that connects to the targets, with Foghorn's blocked addresses.
func restreamDestinationPolicy(allowPrivate, allowedCIDRs, deniedCIDRs string) (restream.DestinationPolicy, error) {
	policy, err := restream.DestinationPolicyFromValues(allowPrivate, allowedCIDRs, deniedCIDRs)
	policy.BlockedHost = sidecarcfg.BlockedAddress
	return policy.RefusePlatformAddresses(), err
}

const restreamReconcileLaneCount = 256

var restreamReconcileLanes [restreamReconcileLaneCount]sync.Mutex
var restreamActivationDispatchSequence atomic.Uint64

func lockRestreamReconcileLane(streamName string) func() {
	hash := uint32(2166136261)
	for i := 0; i < len(streamName); i++ {
		hash ^= uint32(streamName[i])
		hash *= 16777619
	}
	lane := &restreamReconcileLanes[hash%restreamReconcileLaneCount]
	lane.Lock()
	return lane.Unlock
}

func dispatchActivatePushTargets(logger logging.Logger, req *ipcpb.ActivatePushTargets, connection *streamConn, respond func(*ipcpb.ControlMessage)) {
	controlEpoch := ""
	if connection != nil {
		controlEpoch = connection.epoch
	}
	dispatchSequence := restreamActivationDispatchSequence.Add(1)
	go handleActivatePushTargets(logger, req, controlEpoch, dispatchSequence, respond)
}

func handleActivatePushTargets(logger logging.Logger, req *ipcpb.ActivatePushTargets, controlEpoch string, dispatchSequence uint64, respond func(*ipcpb.ControlMessage)) {
	if req == nil {
		return
	}
	// report sends the correlated outcome back to Foghorn. converged=true is the ONLY completion
	// signal for the durable activation obligation — a delivery-only model would silently lose the
	// command to a crash, list failure, or PushStart failure.
	report := func(converged bool, cause string, outcomes ...*ipcpb.PushTargetConvergence) {
		if respond == nil {
			return
		}
		respond(&ipcpb.ControlMessage{Payload: &ipcpb.ControlMessage_ActivatePushTargetsResult{
			ActivatePushTargetsResult: &ipcpb.ActivatePushTargetsResult{
				StreamName:        req.StreamName,
				Converged:         converged,
				Error:             cause,
				SourceGeneration:  req.GetSourceGeneration(),
				TargetRevision:    req.GetTargetRevision(),
				ActivationAttempt: req.GetActivationAttempt(),
				Targets:           outcomes,
			},
		}})
	}
	if strings.TrimSpace(req.GetStreamName()) == "" {
		report(false, "stream name is required")
		return
	}
	requestedGeneration := strings.TrimSpace(req.GetSourceGeneration())
	generationFence, generationKnown := lockIngestFence(req.GetStreamName(), false)
	currentGeneration := ""
	activeGeneration := false
	if generationKnown {
		currentGeneration = generationFence.generation
		activeGeneration = generationFence.active
	}
	if requestedGeneration == "" || currentGeneration == "" || currentGeneration != requestedGeneration || !activeGeneration {
		if generationFence != nil {
			generationFence.Unlock()
		}
		logger.WithFields(logging.Fields{
			"stream_name":        req.GetStreamName(),
			"command_generation": requestedGeneration,
			"current_generation": currentGeneration,
		}).Warn("Refusing push-target activation for a superseded ingest generation")
		report(false, "activation generation is not current")
		return
	}
	generationFence.Unlock()

	cfg := currentConfig
	if cfg == nil {
		logger.Warn("config not initialized; cannot activate push targets")
		report(false, "config not initialized")
		return
	}
	policy, policyErr := restreamDestinationPolicyFromEnvironment()
	if policyErr != nil {
		outcomes := make([]*ipcpb.PushTargetConvergence, 0, len(req.GetTargets()))
		for _, target := range req.GetTargets() {
			outcomes = append(outcomes, activationFailureOutcome(target, ipcpb.RestreamReason_RESTREAM_REASON_PROCESS_ERROR, "destination policy configuration is unavailable"))
			sendActivationRetryStatus(logger, req, target, ipcpb.RestreamReason_RESTREAM_REASON_PROCESS_ERROR, "destination policy configuration is unavailable")
		}
		report(false, "destination policy configuration is unavailable", outcomes...)
		return
	}
	validationCtx, cancelValidation := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelValidation()
	validTargets := make([]*ipcpb.PushTargetSpec, 0, len(req.GetTargets()))
	rejectedTargets := make([]*ipcpb.PushTargetSpec, 0)
	rejectedOutcomes := make([]*ipcpb.PushTargetConvergence, 0)
	configurationTargets := make([]*ipcpb.PushTargetSpec, 0)
	configurationOutcomes := make([]*ipcpb.PushTargetConvergence, 0)
	retryableTargets := make([]*ipcpb.PushTargetSpec, 0)
	retryableOutcomes := make([]*ipcpb.PushTargetConvergence, 0)
	retryableTargetIDs := make(map[string]struct{})
	seenTargetIDs := make(map[string]struct{}, len(req.GetTargets()))
	seenTargetURIs := make(map[string]struct{}, len(req.GetTargets()))
	for _, target := range req.GetTargets() {
		targetID := strings.TrimSpace(target.GetTargetId())
		if _, duplicate := seenTargetIDs[targetID]; duplicate {
			configurationTargets = append(configurationTargets, target)
			configurationOutcomes = append(configurationOutcomes, activationFailureOutcome(target, ipcpb.RestreamReason_RESTREAM_REASON_CONFIGURATION_ERROR, "duplicate target identity"))
			continue
		}
		seenTargetIDs[targetID] = struct{}{}
		targetURI := strings.TrimSpace(target.GetTargetUri())
		if _, duplicate := seenTargetURIs[targetURI]; duplicate {
			configurationTargets = append(configurationTargets, target)
			configurationOutcomes = append(configurationOutcomes, activationFailureOutcome(target, ipcpb.RestreamReason_RESTREAM_REASON_CONFIGURATION_ERROR, "duplicate destination URI"))
			continue
		}
		seenTargetURIs[targetURI] = struct{}{}
		// The stored target is judged again in full, so one Commodore never
		// checked, or checked under older rules, cannot start another Mist
		// output, listen on this edge, or reach an address the host spelling
		// hides.
		parsed, parseErr := restream.ParsePushTargetURI(targetURI, policy)
		if parseErr != nil {
			logger.WithFields(logging.Fields{
				"stream_name": req.GetStreamName(), "target_id": target.GetTargetId(),
			}).Warn("Refusing restream target rejected by destination policy")
			rejectedTargets = append(rejectedTargets, target)
			rejectedOutcomes = append(rejectedOutcomes, activationFailureOutcome(target, ipcpb.RestreamReason_RESTREAM_REASON_DESTINATION_REJECTED, restream.ErrPushTargetDestination.Error()))
			continue
		}
		validationErr := policy.ValidateURI(validationCtx, parsed)
		if errors.Is(validationErr, restream.ErrDestinationResolution) {
			retryableTargets = append(retryableTargets, target)
			retryableOutcomes = append(retryableOutcomes, activationFailureOutcome(target, ipcpb.RestreamReason_RESTREAM_REASON_NETWORK_ERROR, "destination DNS resolution unavailable"))
			retryableTargetIDs[target.GetTargetId()] = struct{}{}
			continue
		}
		if validationErr != nil {
			logger.WithFields(logging.Fields{
				"stream_name": req.GetStreamName(), "target_id": target.GetTargetId(),
			}).Warn("Refusing restream target rejected by destination policy")
			rejectedTargets = append(rejectedTargets, target)
			rejectedOutcomes = append(rejectedOutcomes, activationFailureOutcome(target, ipcpb.RestreamReason_RESTREAM_REASON_DESTINATION_REJECTED, restream.ErrPushTargetDestination.Error()))
			continue
		}
		validTargets = append(validTargets, target)
	}
	runtimeReq := proto.CloneOf(req)
	// Retryable DNS targets stay in desired state so an existing healthy push is
	// retained, but they are skipped for starts and must-be-live confirmation.
	// Healthy siblings can still converge while the unresolved target retries.
	runtimeReq.Targets = append(validTargets, retryableTargets...)
	unlockReconcile := lockRestreamReconcileLane(req.GetStreamName())
	defer unlockReconcile()
	generationFence, generationKnown = lockIngestFence(req.GetStreamName(), false)
	currentGeneration = ""
	activeGeneration = false
	if generationKnown {
		currentGeneration = generationFence.generation
		activeGeneration = generationFence.active
	}
	if requestedGeneration == "" || currentGeneration != requestedGeneration || !activeGeneration {
		if generationFence != nil {
			generationFence.Unlock()
		}
		report(false, "activation generation is no longer current")
		return
	}
	desired, installResult := installRestreamDesiredStateForControlEpoch(runtimeReq, controlEpoch, dispatchSequence)
	generationFence.Unlock()
	if installResult == restreamInstallSuperseded {
		// A newer revision is already authoritative on this runtime. Treat the
		// older command as superseded without emitting FAILED statuses that could
		// overwrite the current revision in Commodore.
		report(true, "")
		return
	}
	if installResult != restreamInstallApplied {
		outcomes := make([]*ipcpb.PushTargetConvergence, 0, len(req.GetTargets()))
		for _, target := range req.GetTargets() {
			outcomes = append(outcomes, activationFailureOutcome(target, ipcpb.RestreamReason_RESTREAM_REASON_CONFIGURATION_ERROR, "invalid or stale desired target set"))
			sendActivationFailureStatus(logger, req, target, ipcpb.RestreamReason_RESTREAM_REASON_CONFIGURATION_ERROR, "invalid or stale desired target set")
		}
		report(false, "invalid or stale desired target set", outcomes...)
		return
	}

	mistClient := mist.NewClient(logger, appconfig.MistClient())
	if cfg.MistServerURL != "" {
		mistClient.BaseURL = cfg.MistServerURL
	}

	logger.WithFields(logging.Fields{
		"stream_name":     req.StreamName,
		"target_count":    len(runtimeReq.Targets),
		"target_revision": req.GetTargetRevision(),
	}).Info("Reconciling multistream push targets")

	firstFailure := ""
	if len(configurationOutcomes) > 0 {
		firstFailure = "one or more destinations have duplicate identities or URIs"
	} else if len(retryableTargets) > 0 {
		firstFailure = "destination DNS resolution unavailable"
	}
	pushes, err := mistClient.PushList()
	if err != nil {
		for _, target := range rejectedTargets {
			sendActivationFailureStatus(logger, req, target, ipcpb.RestreamReason_RESTREAM_REASON_DESTINATION_REJECTED, restream.ErrPushTargetDestination.Error())
		}
		for _, target := range retryableTargets {
			sendActivationRetryStatus(logger, req, target, ipcpb.RestreamReason_RESTREAM_REASON_NETWORK_ERROR, "destination DNS resolution unavailable")
		}
		for _, target := range configurationTargets {
			sendActivationFailureStatus(logger, req, target, ipcpb.RestreamReason_RESTREAM_REASON_CONFIGURATION_ERROR, "duplicate target identity or destination URI")
		}
		outcomes := append(append(append([]*ipcpb.PushTargetConvergence{}, rejectedOutcomes...), configurationOutcomes...), retryableOutcomes...)
		for _, target := range validTargets {
			outcomes = append(outcomes, activationFailureOutcome(target, ipcpb.RestreamReason_RESTREAM_REASON_PROCESS_ERROR, "push inventory unavailable"))
			sendActivationRetryStatus(logger, req, target, ipcpb.RestreamReason_RESTREAM_REASON_PROCESS_ERROR, "push inventory unavailable")
		}
		report(false, "push inventory unavailable", outcomes...)
		return
	}
	needsTrackParams := false
	trackParamsSupported := true
	trackPolicyBlocked := make(map[string]ipcpb.RestreamReason)
	for _, target := range desired.byID {
		if restreamIsRTMPURI(target.targetURI) {
			needsTrackParams = true
			break
		}
	}
	if needsTrackParams {
		supported, capabilityErr := mistClient.SupportsPushTrackParams()
		trackParamsSupported = supported && capabilityErr == nil
		if capabilityErr != nil || !supported {
			reason := ipcpb.RestreamReason_RESTREAM_REASON_EDGE_UPGRADE_REQUIRED
			if capabilityErr != nil {
				reason = ipcpb.RestreamReason_RESTREAM_REASON_PROCESS_ERROR
			}
			for _, target := range validTargets {
				if restreamIsRTMPURI(target.GetTargetUri()) &&
					strings.TrimSpace(target.GetVideoChoice()) != "" && target.GetVideoChoice() != "AUTO" {
					trackPolicyBlocked[target.GetTargetId()] = reason
				}
			}
		}
	}
	live := livePushTargetURIs(pushes, req.GetStreamName())
	for targetID, reason := range trackPolicyBlocked {
		if reason != ipcpb.RestreamReason_RESTREAM_REASON_PROCESS_ERROR {
			continue
		}
		if target, found := desired.byID[targetID]; found {
			if _, active := findDesiredRestreamPush(pushes, req.GetStreamName(), target, !trackParamsSupported); active {
				delete(trackPolicyBlocked, targetID)
			}
		}
	}
	if len(trackPolicyBlocked) > 0 && firstFailure == "" {
		firstFailure = "Mist track selection unavailable"
	}
	pushByURI := make(map[string]mist.PushInfo, len(pushes))
	for _, push := range pushes {
		if push.StreamName == req.GetStreamName() {
			pushByURI[push.TargetURI] = push
		}
	}
	for _, push := range pushes {
		if push.StreamName != req.GetStreamName() || !IsExternalRestreamURI(push.TargetURI) {
			continue
		}
		if _, keep := desired.uriToID[push.TargetURI]; keep {
			continue
		}
		if stopErr := mistClient.PushStop(push.ID); stopErr != nil && firstFailure == "" {
			firstFailure = "obsolete push could not be stopped"
		}
	}
	for _, target := range desired.byID {
		if _, retryable := retryableTargetIDs[target.targetID]; retryable {
			continue
		}
		targetURI := target.targetURI
		if reason, blocked := trackPolicyBlocked[target.targetID]; blocked {
			if reason == ipcpb.RestreamReason_RESTREAM_REASON_EDGE_UPGRADE_REQUIRED && live[targetURI] {
				if stopErr := mistClient.PushStop(pushByURI[targetURI].ID); stopErr != nil && firstFailure == "" {
					firstFailure = "incompatible push could not be stopped"
				}
			}
			continue
		}
		isRTMP := restreamIsRTMPURI(targetURI)
		params := restreamTrackParams(target.platform, target.videoChoice)
		if live[targetURI] {
			if !isRTMP || restreamPushParamsMatch(pushByURI[targetURI].Params, params) ||
				(!trackParamsSupported && target.videoChoice == "AUTO" && len(pushByURI[targetURI].Params) == 0) {
				continue
			}
			if stopErr := mistClient.PushStop(pushByURI[targetURI].ID); stopErr != nil {
				if firstFailure == "" {
					firstFailure = "outdated push could not be stopped"
				}
				continue
			}
			deadline := time.Now().Add(5 * time.Second)
			stopped := false
			for time.Now().Before(deadline) {
				remaining, listErr := mistClient.PushList()
				if listErr != nil {
					if firstFailure == "" {
						firstFailure = "replacement push inventory unavailable"
					}
					break
				}
				stopped = true
				for _, push := range remaining {
					if push.ID == pushByURI[targetURI].ID {
						stopped = false
						break
					}
				}
				if stopped {
					break
				}
				time.Sleep(100 * time.Millisecond)
			}
			if !stopped {
				if firstFailure == "" {
					firstFailure = "outdated push has not stopped"
				}
				continue
			}
		}
		var err error
		if isRTMP && trackParamsSupported {
			err = mistClient.PushStartWithParams(runtimeReq.StreamName, targetURI, params)
		} else {
			err = mistClient.PushStart(runtimeReq.StreamName, targetURI)
		}
		if err != nil {
			logger.WithFields(logging.Fields{
				"stream_name": req.StreamName,
				"target_id":   target.targetID,
			}).Error("Failed to start push to target")
			if firstFailure == "" {
				firstFailure = "target push could not be started"
			}
			continue
		}
		logger.WithFields(logging.Fields{
			"stream_name": req.StreamName,
			"target_id":   target.targetID,
		}).Info("Started push to multistream target")
	}
	confirm, confirmErr := mistClient.PushList()
	if confirmErr != nil {
		firstFailure = "post-reconcile push inventory unavailable"
	} else {
		for _, target := range desired.byID {
			if _, retryable := retryableTargetIDs[target.targetID]; retryable {
				continue
			}
			if _, blocked := trackPolicyBlocked[target.targetID]; blocked {
				continue
			}
			if _, found := findDesiredRestreamPush(confirm, req.StreamName, target, !trackParamsSupported); !found {
				firstFailure = "push process not created for " + target.targetID
				break
			}
		}
		if firstFailure == "" {
			for _, push := range confirm {
				if push.StreamName == req.GetStreamName() && IsExternalRestreamURI(push.TargetURI) {
					if _, wanted := desired.uriToID[push.TargetURI]; !wanted {
						firstFailure = "obsolete push remains active"
						break
					}
				}
			}
		}
	}
	// The publisher generation can change while Mist is responding. Revalidate
	// immediately before binding runtime state; if authority moved, remove every
	// external push this stale activation could have left behind while still
	// holding the stream reconciliation lane.
	finalFence, finalKnown := lockIngestFence(req.GetStreamName(), false)
	finalGeneration := ""
	finalActive := false
	if finalKnown {
		finalGeneration = finalFence.generation
		finalActive = finalFence.active
	}
	if !finalKnown || finalGeneration != requestedGeneration || !finalActive {
		if finalFence != nil {
			finalFence.Unlock()
		}
		if confirmErr == nil {
			// Bind before retiring the stale generation. PUSH_END can arrive as
			// soon as PushStop runs; the retired registry entry must already know
			// each Mist push id so that final usage is still attributable.
			bindRestreamPushIDs(runtimeReq.GetStreamName(), runtimeReq.GetSourceGeneration(), runtimeReq.GetTargetRevision(), confirm)
			clearRestreamDesiredState(req.GetStreamName(), requestedGeneration)
			for _, push := range confirm {
				if push.StreamName == req.GetStreamName() && IsExternalRestreamURI(push.TargetURI) {
					if stopErr := mistClient.PushStop(push.ID); stopErr != nil {
						logger.WithError(stopErr).WithField("stream_name", req.GetStreamName()).Warn("Failed to remove stale-generation restream push")
					}
				}
			}
		} else {
			clearRestreamDesiredState(req.GetStreamName(), requestedGeneration)
		}
		report(false, "activation generation changed during reconciliation")
		return
	}
	if confirmErr == nil {
		bindRestreamPushIDs(runtimeReq.GetStreamName(), runtimeReq.GetSourceGeneration(), runtimeReq.GetTargetRevision(), confirm)
	}
	if finalFence != nil {
		finalFence.Unlock()
	}
	outcomes := make([]*ipcpb.PushTargetConvergence, 0, len(desired.byID)+len(rejectedOutcomes)+len(configurationOutcomes)+len(retryableOutcomes))
	outcomes = append(outcomes, rejectedOutcomes...)
	outcomes = append(outcomes, configurationOutcomes...)
	outcomes = append(outcomes, retryableOutcomes...)
	for _, target := range validTargets {
		if reason, blocked := trackPolicyBlocked[target.GetTargetId()]; blocked {
			message := "Mist track selection unavailable"
			if reason == ipcpb.RestreamReason_RESTREAM_REASON_EDGE_UPGRADE_REQUIRED {
				message = "edge Mist upgrade required for restream video selection"
				sendActivationFailureStatus(logger, req, target, reason, message)
			} else {
				sendActivationRetryStatus(logger, req, target, reason, message)
			}
			outcomes = append(outcomes, activationFailureOutcome(target, reason, message))
		}
	}
	failedReports := make([]restreamTarget, 0, len(desired.byID))
	retryReports := make([]restreamTarget, 0, len(desired.byID))
	if confirmErr != nil {
		for _, target := range desired.byID {
			if _, retryable := retryableTargetIDs[target.targetID]; retryable {
				continue
			}
			if _, blocked := trackPolicyBlocked[target.targetID]; blocked {
				continue
			}
			outcomes = append(outcomes, &ipcpb.PushTargetConvergence{
				TargetId: target.targetID, Active: false,
				Reason:           ipcpb.RestreamReason_RESTREAM_REASON_PROCESS_ERROR,
				SanitizedMessage: "post-reconcile push inventory unavailable",
			})
			retryReports = append(retryReports, target)
		}
	} else {
		for _, target := range desired.byID {
			if _, retryable := retryableTargetIDs[target.targetID]; retryable {
				continue
			}
			if _, blocked := trackPolicyBlocked[target.targetID]; blocked {
				continue
			}
			if push, found := findDesiredRestreamPush(confirm, req.GetStreamName(), target, !trackParamsSupported); found {
				outcomes = append(outcomes, &ipcpb.PushTargetConvergence{
					TargetId: target.targetID, MistPushId: int64(push.ID), Active: true,
					Reason: ipcpb.RestreamReason_RESTREAM_REASON_CONNECTED,
				})
				continue
			}
			outcomes = append(outcomes, &ipcpb.PushTargetConvergence{
				TargetId: target.targetID, Active: false,
				Reason:           ipcpb.RestreamReason_RESTREAM_REASON_PROCESS_ERROR,
				SanitizedMessage: "target push did not become active",
			})
			failedReports = append(failedReports, target)
		}
	}
	for _, target := range rejectedTargets {
		sendActivationFailureStatus(logger, req, target, ipcpb.RestreamReason_RESTREAM_REASON_DESTINATION_REJECTED, restream.ErrPushTargetDestination.Error())
	}
	for _, target := range retryableTargets {
		sendActivationRetryStatus(logger, req, target, ipcpb.RestreamReason_RESTREAM_REASON_NETWORK_ERROR, "destination DNS resolution unavailable")
	}
	for _, target := range configurationTargets {
		sendActivationFailureStatus(logger, req, target, ipcpb.RestreamReason_RESTREAM_REASON_CONFIGURATION_ERROR, "duplicate target identity or destination URI")
	}
	for _, target := range retryReports {
		sendActivationRetryStatus(logger, req, &ipcpb.PushTargetSpec{TargetId: target.targetID, Platform: target.platform}, ipcpb.RestreamReason_RESTREAM_REASON_PROCESS_ERROR, "post-reconcile push inventory unavailable")
	}
	for _, target := range failedReports {
		sendActivationFailureStatus(logger, req, &ipcpb.PushTargetSpec{TargetId: target.targetID, Platform: target.platform}, ipcpb.RestreamReason_RESTREAM_REASON_PROCESS_ERROR, "target push did not become active")
	}
	report(firstFailure == "", firstFailure, outcomes...)
}

func activationFailureOutcome(target *ipcpb.PushTargetSpec, reason ipcpb.RestreamReason, message string) *ipcpb.PushTargetConvergence {
	return &ipcpb.PushTargetConvergence{
		TargetId: target.GetTargetId(), Active: false, Reason: reason, SanitizedMessage: message,
	}
}

func sendActivationFailureStatus(logger logging.Logger, req *ipcpb.ActivatePushTargets, target *ipcpb.PushTargetSpec, reason ipcpb.RestreamReason, message string) {
	if target == nil || strings.TrimSpace(target.GetTargetId()) == "" {
		return
	}
	report := &ipcpb.PushTargetStatusReport{
		TargetId: target.GetTargetId(), TenantId: req.GetTenantId(), StreamId: req.GetStreamId(),
		StreamName: req.GetStreamName(), SourceGeneration: req.GetSourceGeneration(), TargetRevision: req.GetTargetRevision(),
		ActivationAttempt: req.GetActivationAttempt(),
		Platform:          target.GetPlatform(), State: ipcpb.RestreamState_RESTREAM_STATE_FAILED,
		Reason: reason, SanitizedMessage: message,
	}
	if err := SendRestreamStatus(context.Background(), report, logger); err != nil {
		logger.WithFields(logging.Fields{
			"stream_name": req.GetStreamName(), "target_id": target.GetTargetId(), "reason": reason.String(),
		}).Warn("Failed to report push-target activation failure")
	}
}

func sendActivationRetryStatus(logger logging.Logger, req *ipcpb.ActivatePushTargets, target *ipcpb.PushTargetSpec, reason ipcpb.RestreamReason, message string) {
	if target == nil || strings.TrimSpace(target.GetTargetId()) == "" {
		return
	}
	report := &ipcpb.PushTargetStatusReport{
		TargetId: target.GetTargetId(), TenantId: req.GetTenantId(), StreamId: req.GetStreamId(),
		StreamName: req.GetStreamName(), SourceGeneration: req.GetSourceGeneration(), TargetRevision: req.GetTargetRevision(),
		ActivationAttempt: req.GetActivationAttempt(),
		Platform:          target.GetPlatform(), State: ipcpb.RestreamState_RESTREAM_STATE_RETRYING,
		Reason: reason, SanitizedMessage: message,
	}
	if err := SendRestreamStatus(context.Background(), report, logger); err != nil {
		logger.WithFields(logging.Fields{
			"stream_name": req.GetStreamName(), "target_id": target.GetTargetId(),
		}).Warn("Failed to report retryable push-target activation failure")
	}
}

func IsExternalRestreamURI(value string) bool {
	lower := strings.ToLower(strings.TrimSpace(value))
	return strings.HasPrefix(lower, "rtmp://") || strings.HasPrefix(lower, "rtmps://") || strings.HasPrefix(lower, "srt://")
}

// livePushTargetURIs maps the target URIs that currently have a live Mist push for the stream. Used
// for the POST-start confirmation: every requested target must be present before the handler
// acknowledges converged (process creation proof — Mist itself dedupes duplicate starts).
func livePushTargetURIs(pushes []mist.PushInfo, streamName string) map[string]bool {
	live := make(map[string]bool, len(pushes))
	for _, push := range pushes {
		if push.StreamName == streamName && IsExternalRestreamURI(push.TargetURI) {
			live[push.TargetURI] = true
		}
	}
	return live
}

func handleDeactivatePushTargets(logger logging.Logger, req *ipcpb.DeactivatePushTargets, responders ...func(*ipcpb.ControlMessage)) {
	if req == nil || req.StreamName == "" {
		return
	}
	var respond func(*ipcpb.ControlMessage)
	if len(responders) > 0 {
		respond = responders[0]
	}
	reportResult := func(converged bool, cause string) {
		if respond == nil {
			return
		}
		respond(&ipcpb.ControlMessage{Payload: &ipcpb.ControlMessage_DeactivatePushTargetsResult{
			DeactivatePushTargetsResult: &ipcpb.DeactivatePushTargetsResult{
				StreamName: req.GetStreamName(), SourceGeneration: req.GetSourceGeneration(),
				TargetRevision: req.GetTargetRevision(), Converged: converged, Error: cause,
			},
		}})
	}
	requestedGeneration := strings.TrimSpace(req.GetSourceGeneration())
	generationFence, generationKnown := lockIngestFence(req.GetStreamName(), false)
	currentGeneration := ""
	if generationKnown {
		currentGeneration = generationFence.generation
	}
	if requestedGeneration == "" || (currentGeneration != "" && currentGeneration != requestedGeneration) {
		if generationFence != nil {
			generationFence.Unlock()
		}
		logger.WithFields(logging.Fields{
			"stream_name":        req.GetStreamName(),
			"command_generation": requestedGeneration,
			"current_generation": currentGeneration,
		}).Warn("Refusing push-target deactivation for a superseded ingest generation")
		reportResult(false, "deactivation generation is not current")
		return
	}

	cfg := currentConfig
	if cfg == nil {
		if generationFence != nil {
			generationFence.Unlock()
		}
		reportResult(false, "config not initialized")
		return
	}
	if generationFence != nil {
		generationFence.Unlock()
	}

	// All Mist inventory/start/stop operations for a runtime stream share one
	// lane. Publisher generation recording remains independent so a replacement
	// can be admitted while slow Mist I/O is in progress.
	unlockReconcile := lockRestreamReconcileLane(req.GetStreamName())
	defer unlockReconcile()
	generationFence, generationKnown = lockIngestFence(req.GetStreamName(), false)
	currentGeneration = ""
	if generationKnown {
		currentGeneration = generationFence.generation
	}
	if requestedGeneration == "" || (currentGeneration != "" && currentGeneration != requestedGeneration) {
		if generationFence != nil {
			generationFence.Unlock()
		}
		reportResult(false, "deactivation generation is no longer current")
		return
	}
	if generationFence != nil {
		generationFence.Unlock()
	}

	mistClient := mist.NewClient(logger, appconfig.MistClient())
	if cfg.MistServerURL != "" {
		mistClient.BaseURL = cfg.MistServerURL
	}
	if currentGeneration == "" {
		pushes, err := mistClient.PushList()
		if err != nil {
			reportResult(false, "push inventory unavailable")
			return
		}
		for _, push := range pushes {
			if push.StreamName == req.GetStreamName() && IsExternalRestreamURI(push.TargetURI) {
				logger.WithField("stream_name", req.GetStreamName()).Warn("Cannot prove unknown-generation restream teardown safe while pushes remain")
				reportResult(false, "unknown generation still has active restream pushes")
				return
			}
		}
		// A lost/pruned generation fence with an empty runtime inventory is an
		// idempotent teardown success. This lets the durable offline obligation
		// settle instead of replaying forever after Helmsman restart.
		reportResult(true, "")
		return
	}

	reports := restreamTargetReports(req.GetStreamName(), req.GetSourceGeneration())
	for _, statusReport := range reports {
		statusReport.State = ipcpb.RestreamState_RESTREAM_STATE_STOPPING
		statusReport.Reason = ipcpb.RestreamReason_RESTREAM_REASON_STOPPED
		if statusErr := SendRestreamStatus(context.Background(), statusReport, logger); statusErr != nil {
			logger.WithError(statusErr).Warn("Failed to report stopping restream target")
		}
	}

	// Stop only external restream pushes. DVR/processing pushes can share the
	// runtime stream and must never be caught by restream teardown.
	pushes, err := mistClient.PushList()
	if err != nil {
		logger.WithFields(logging.Fields{
			"stream_name": req.StreamName,
			"error":       err,
		}).Warn("Failed to list pushes for deactivation")
		reportResult(false, "push inventory unavailable")
		return
	}

	stopped := 0
	for _, push := range pushes {
		if push.StreamName == req.StreamName && IsExternalRestreamURI(push.TargetURI) {
			if stopErr := mistClient.PushStop(push.ID); stopErr != nil {
				logger.WithFields(logging.Fields{
					"stream_name": req.StreamName,
					"push_id":     push.ID,
					"error":       stopErr,
				}).Warn("Failed to stop push")
			} else {
				stopped++
			}
		}
	}
	confirm, confirmErr := mistClient.PushList()
	if confirmErr != nil {
		reportResult(false, "post-deactivation push inventory unavailable")
		return
	}
	for _, push := range confirm {
		if push.StreamName == req.GetStreamName() && IsExternalRestreamURI(push.TargetURI) {
			reportResult(false, "restream push remains active")
			return
		}
	}
	// Re-read authority after I/O before mutating registry/status state. A
	// successor generation may have been recorded while Mist was responding;
	// generation-specific cleanup below must never clear that successor.
	latestFence, latestKnown := lockIngestFence(req.GetStreamName(), false)
	latestGeneration := ""
	if latestKnown {
		latestGeneration = latestFence.generation
	}
	if latestFence != nil {
		latestFence.Unlock()
	}
	if latestGeneration != "" && latestGeneration != requestedGeneration {
		logger.WithFields(logging.Fields{
			"stream_name": req.GetStreamName(), "command_generation": requestedGeneration,
			"current_generation": latestGeneration,
		}).Info("Restream teardown completed after publisher generation replacement")
	}
	now := time.Now().UnixMilli()
	for _, statusReport := range reports {
		statusReport.State = ipcpb.RestreamState_RESTREAM_STATE_IDLE
		statusReport.Reason = ipcpb.RestreamReason_RESTREAM_REASON_STOPPED
		statusReport.EndedAtMs = now
		if statusErr := SendRestreamStatus(context.Background(), statusReport, logger); statusErr != nil {
			logger.WithError(statusErr).Warn("Failed to report stopped restream target")
		}
	}
	clearRestreamDesiredState(req.GetStreamName(), req.GetSourceGeneration())
	reportResult(true, "")

	if stopped > 0 {
		logger.WithFields(logging.Fields{
			"stream_name":   req.StreamName,
			"stopped_count": stopped,
		}).Info("Deactivated multistream push targets")
	}
}

// parseRequestedMode converts a string mode to protobuf enum for Register message.
// Edge API token validation — Helmsman asks Foghorn, caches results with TTL.

type edgeTokenResult struct {
	resp      *ipcpb.ValidateEdgeTokenResponse
	expiresAt time.Time
}

var (
	pendingEdgeTokenValidations = make(map[string]chan *ipcpb.ValidateEdgeTokenResponse)
	pendingEdgeTokenMutex       = make(chan struct{}, 1)
	edgeTokenCache              sync.Map // token string -> *edgeTokenResult
	edgeTokenCacheTTL           = 5 * time.Minute
)

func handleValidateEdgeTokenResponse(requestID string, resp *ipcpb.ValidateEdgeTokenResponse) {
	if resp == nil {
		return
	}
	pendingEdgeTokenMutex <- struct{}{}
	ch, exists := pendingEdgeTokenValidations[requestID]
	<-pendingEdgeTokenMutex

	if exists {
		offerResponse(ch, resp)
	}
}

// ValidateEdgeToken sends a token to Foghorn for validation and returns the result.
// Results are cached with a TTL to avoid round-tripping on every request.
func ValidateEdgeToken(ctx context.Context, token string) (*ipcpb.ValidateEdgeTokenResponse, error) {
	// Check cache first
	if cached, ok := edgeTokenCache.Load(token); ok {
		entry, _ := cached.(*edgeTokenResult)
		if entry != nil && time.Now().Before(entry.expiresAt) {
			return entry.resp, nil
		}
		edgeTokenCache.Delete(token)
	}

	stream := getStream()
	if stream == nil {
		return nil, fmt.Errorf("gRPC control stream not connected")
	}

	requestID := uuid.New().String()
	responseCh := make(chan *ipcpb.ValidateEdgeTokenResponse, 1)

	pendingEdgeTokenMutex <- struct{}{}
	pendingEdgeTokenValidations[requestID] = responseCh
	<-pendingEdgeTokenMutex

	msg := &ipcpb.ControlMessage{
		RequestId: requestID,
		SentAt:    timestamppb.Now(),
		Payload: &ipcpb.ControlMessage_ValidateEdgeTokenRequest{
			ValidateEdgeTokenRequest: &ipcpb.ValidateEdgeTokenRequest{Token: token},
		},
	}
	if err := stream.Send(msg); err != nil {
		pendingEdgeTokenMutex <- struct{}{}
		delete(pendingEdgeTokenValidations, requestID)
		<-pendingEdgeTokenMutex
		return nil, fmt.Errorf("failed to send token validation request: %w", err)
	}

	select {
	case resp := <-responseCh:
		pendingEdgeTokenMutex <- struct{}{}
		delete(pendingEdgeTokenValidations, requestID)
		<-pendingEdgeTokenMutex

		edgeTokenCache.Store(token, &edgeTokenResult{
			resp:      resp,
			expiresAt: time.Now().Add(edgeTokenCacheTTL),
		})
		return resp, nil
	case <-ctx.Done():
		pendingEdgeTokenMutex <- struct{}{}
		delete(pendingEdgeTokenValidations, requestID)
		<-pendingEdgeTokenMutex
		return nil, ctx.Err()
	case <-time.After(5 * time.Second):
		pendingEdgeTokenMutex <- struct{}{}
		delete(pendingEdgeTokenValidations, requestID)
		<-pendingEdgeTokenMutex
		return nil, fmt.Errorf("timeout waiting for token validation response")
	}
}

// Mist-admin session validation — same control-stream pattern as the
// edge-token path. Mirrored separately so the JWT-shaped session token
// and the opaque API token never share a cache slot.

type mistAdminSessionResult struct {
	resp      *ipcpb.EdgeMistAdminSessionResponse
	expiresAt time.Time
}

var (
	pendingMistAdminSessions = make(map[string]chan *ipcpb.EdgeMistAdminSessionResponse)
	pendingMistAdminMutex    = make(chan struct{}, 1)
	mistAdminSessionCache    sync.Map // token string -> *mistAdminSessionResult
	mistAdminSessionChecks   singleflight.Group
	// mistAdminSessionCacheTTL is how long a revoked session, or one whose node
	// changed owner, can still be served, and bounds the validations that one
	// session causes upstream.
	mistAdminSessionCacheTTL = 10 * time.Second
)

func handleEdgeMistAdminSessionResponse(requestID string, resp *ipcpb.EdgeMistAdminSessionResponse) {
	if resp == nil {
		return
	}
	pendingMistAdminMutex <- struct{}{}
	ch, exists := pendingMistAdminSessions[requestID]
	<-pendingMistAdminMutex
	if exists {
		offerResponse(ch, resp)
	}
}

// ValidateMistAdminSession asks Foghorn to validate a session token; the
// connected nodeID is injected at the Foghorn relay so this client side
// passes only the token. A valid answer is cached for mistAdminSessionCacheTTL
// and concurrent callers share one round trip, so a flurry of LSP asset
// requests does not validate per file.
func ValidateMistAdminSession(ctx context.Context, token string) (*ipcpb.EdgeMistAdminSessionResponse, error) {
	if cached, ok := mistAdminSessionCache.Load(token); ok {
		entry, ok := cached.(*mistAdminSessionResult)
		if ok && entry != nil && time.Now().Before(entry.expiresAt) {
			return entry.resp, nil
		}
		mistAdminSessionCache.Delete(token)
	}
	check := mistAdminSessionChecks.DoChan(token, func() (any, error) {
		return requestMistAdminSessionValidation(token)
	})
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case result := <-check:
		if result.Err != nil {
			return nil, result.Err
		}
		resp, ok := result.Val.(*ipcpb.EdgeMistAdminSessionResponse)
		if !ok {
			return nil, errors.New("unexpected mist admin session response")
		}
		return resp, nil
	}
}

// requestMistAdminSessionValidation is one round trip to Foghorn. It serves
// every caller that waits for the token, so no single caller's context ends it.
func requestMistAdminSessionValidation(token string) (*ipcpb.EdgeMistAdminSessionResponse, error) {
	stream := getStream()
	if stream == nil {
		return nil, fmt.Errorf("gRPC control stream not connected")
	}

	requestID := uuid.New().String()
	responseCh := make(chan *ipcpb.EdgeMistAdminSessionResponse, 1)

	pendingMistAdminMutex <- struct{}{}
	pendingMistAdminSessions[requestID] = responseCh
	<-pendingMistAdminMutex
	defer func() {
		pendingMistAdminMutex <- struct{}{}
		delete(pendingMistAdminSessions, requestID)
		<-pendingMistAdminMutex
	}()

	msg := &ipcpb.ControlMessage{
		RequestId: requestID,
		SentAt:    timestamppb.Now(),
		Payload: &ipcpb.ControlMessage_EdgeMistAdminSessionRequest{
			EdgeMistAdminSessionRequest: &ipcpb.EdgeMistAdminSessionRequest{Token: token},
		},
	}
	asked := time.Now()
	if err := stream.Send(msg); err != nil {
		return nil, fmt.Errorf("send mist admin session validation: %w", err)
	}

	select {
	case resp := <-responseCh:
		if resp.GetValid() {
			cacheMistAdminSession(token, resp, asked)
		}
		return resp, nil
	case <-time.After(5 * time.Second):
		return nil, fmt.Errorf("timeout waiting for mist admin session response")
	}
}

// cacheMistAdminSession keeps a valid answer for mistAdminSessionCacheTTL from
// the moment it was asked for, at most until the token expires, and drops the
// entries that ended before.
func cacheMistAdminSession(token string, resp *ipcpb.EdgeMistAdminSessionResponse, asked time.Time) {
	cacheUntil := asked.Add(mistAdminSessionCacheTTL)
	if exp := resp.GetExpiresAt(); exp > 0 {
		if tokenExp := time.Unix(exp, 0); tokenExp.Before(cacheUntil) {
			cacheUntil = tokenExp
		}
	}
	now := time.Now()
	mistAdminSessionCache.Range(func(key, value any) bool {
		if entry, ok := value.(*mistAdminSessionResult); !ok || !now.Before(entry.expiresAt) {
			mistAdminSessionCache.Delete(key)
		}
		return true
	})
	if cacheUntil.After(now) {
		mistAdminSessionCache.Store(token, &mistAdminSessionResult{resp: resp, expiresAt: cacheUntil})
	}
}

func parseRequestedMode(mode string) ipcpb.NodeOperationalMode {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "draining", "drain":
		return ipcpb.NodeOperationalMode_NODE_OPERATIONAL_MODE_DRAINING
	case "maintenance", "maint":
		return ipcpb.NodeOperationalMode_NODE_OPERATIONAL_MODE_MAINTENANCE
	case "", "normal":
		return ipcpb.NodeOperationalMode_NODE_OPERATIONAL_MODE_NORMAL
	default:
		return ipcpb.NodeOperationalMode_NODE_OPERATIONAL_MODE_UNSPECIFIED
	}
}

// SendThumbnailUploadRequest sends a thumbnail upload request to Foghorn.
// Foghorn resolves internal_name to a stable S3 key and responds with presigned URLs.
func SendThumbnailUploadRequest(internalName string, filePaths []string) error {
	stream := getStream()
	if stream == nil {
		return fmt.Errorf("gRPC control stream not connected")
	}

	requestID := uuid.New().String()
	req := &ipcpb.ThumbnailUploadRequest{
		InternalName: internalName,
		FilePaths:    filePaths,
	}

	msg := &ipcpb.ControlMessage{
		RequestId: requestID,
		SentAt:    timestamppb.Now(),
		Payload:   &ipcpb.ControlMessage_ThumbnailUploadRequest{ThumbnailUploadRequest: req},
	}
	return stream.Send(msg)
}

// Thumbnail uploads share one presigned client so connections to object storage are reused across batches instead
// of each batch dialing its own. thumbnailUploadSlots bounds the PUTs in flight below that client's per-host
// connection limit, and a slot is taken before an attempt's deadline starts, so no attempt spends its time queued
// for a connection.
var (
	thumbnailPresignedOnce   sync.Once
	thumbnailPresignedClient *storage.PresignedClient
	thumbnailUploadSlots     = make(chan struct{}, 4)
)

const (
	// thumbnailUploadMaxAttempts is the PUTs per file. Object storage has left single PUTs unanswered for tens of
	// seconds, including the retry of the same key; a stalled attempt is abandoned at its deadline and retried.
	thumbnailUploadMaxAttempts = 4
	// thumbnailUploadFileDeadline bounds one file, slot wait included, well inside the 15 minute presigned URL TTL.
	thumbnailUploadFileDeadline = 3 * time.Minute
	// thumbnailAttemptBase and thumbnailAttemptMinThroughput size one PUT's deadline: a fixed allowance for
	// connect and response plus the object's bytes at 256 KiB/s.
	thumbnailAttemptBase          = 5 * time.Second
	thumbnailAttemptMinThroughput = 256 * 1024
)

func sharedThumbnailPresignedClient(logger logging.Logger) *storage.PresignedClient {
	thumbnailPresignedOnce.Do(func() {
		thumbnailPresignedClient = storage.NewPresignedClient(logger)
	})
	return thumbnailPresignedClient
}

// thumbnailAttemptTimeout is the deadline of one thumbnail PUT of size bytes.
func thumbnailAttemptTimeout(size int) time.Duration {
	return (thumbnailAttemptBase + time.Duration(size)*time.Second/thumbnailAttemptMinThroughput).Round(100 * time.Millisecond)
}

// handleThumbnailUploadResponse uploads thumbnail files to S3 using presigned URLs from Foghorn, then sends a
// ThumbnailUploaded confirmation. Each file uploads concurrently under its own deadline, so an object-store request
// that stalls on one file does not use up the time of the others.
func handleThumbnailUploadResponse(logger logging.Logger, resp *ipcpb.ThumbnailUploadResponse, send func(*ipcpb.ControlMessage)) {
	thumbnailKey := resp.GetThumbnailKey()
	uploads := resp.GetUploads()

	logger.WithFields(logging.Fields{
		"thumbnail_key": thumbnailKey,
		"upload_count":  len(uploads),
	}).Debug("Received thumbnail presigned URLs from Foghorn")

	accepted := make([]bool, len(uploads))
	var wg sync.WaitGroup
	for i, upload := range uploads {
		wg.Add(1)
		go func() {
			defer wg.Done()
			accepted[i] = uploadThumbnailFile(logger, thumbnailKey, upload)
		}()
	}
	wg.Wait()

	uploadedKeys := make([]string, 0, len(uploads))
	for i, ok := range accepted {
		if ok {
			uploadedKeys = append(uploadedKeys, uploads[i].GetS3Key())
		}
	}
	if len(uploadedKeys) != len(uploads) {
		logger.WithFields(logging.Fields{
			"thumbnail_key":  thumbnailKey,
			"attempt_id":     resp.GetAttemptId(),
			"uploaded_count": len(uploadedKeys),
			"failed_count":   len(uploads) - len(uploadedKeys),
			"expected_count": len(uploads),
		}).Warn("Thumbnail upload incomplete; not marking thumbnail ready")
		return
	}

	// Notify Foghorn that upload is complete. Echo the server-minted attempt id so Foghorn can bind this
	// confirmation to the assignment it minted (the presigned s3_key values were per-attempt STAGING keys).
	uploaded := &ipcpb.ThumbnailUploaded{
		ThumbnailKey: thumbnailKey,
		S3Keys:       uploadedKeys,
		AttemptId:    resp.GetAttemptId(),
	}
	send(&ipcpb.ControlMessage{
		SentAt:  timestamppb.Now(),
		Payload: &ipcpb.ControlMessage_ThumbnailUploaded{ThumbnailUploaded: uploaded},
	})
	thumbnailConfirmedAt.Store(thumbnailKey, time.Now())
}

// thumbnailConfirmedAt holds, per thumbnail key, when this node last confirmed a complete thumbnail upload.
var thumbnailConfirmedAt sync.Map

// LastThumbnailUploadConfirmed reports when this node last confirmed a complete upload of the thumbnails of key
// (an artifact hash or stream id), or the zero time when it never did.
func LastThumbnailUploadConfirmed(key string) time.Time {
	if v, ok := thumbnailConfirmedAt.Load(key); ok {
		if at, ok := v.(time.Time); ok {
			return at
		}
	}
	return time.Time{}
}

// uploadThumbnailFile uploads one staged thumbnail file and reports whether object storage accepted it.
func uploadThumbnailFile(logger logging.Logger, thumbnailKey string, upload *ipcpb.ThumbnailUploadResponse_PresignedUpload) bool {
	log := logger.WithFields(logging.Fields{
		"thumbnail_key": thumbnailKey,
		"file_name":     upload.GetFileName(),
		"s3_key":        upload.GetS3Key(),
	})
	localPath := upload.GetLocalPath()
	if localPath == "" {
		log.Warn("No local_path in thumbnail upload response")
		return false
	}
	if upload.GetPresignedUrl() == "" {
		log.Warn("No presigned URL in thumbnail upload response")
		return false
	}

	// Read the whole file first: Mist can still be rewriting a thumbnail when THUMBNAIL_UPDATED fires, and a
	// stat-then-stream upload dies with a ContentLength/body-length mismatch when the file changes underneath it.
	// A single in-memory snapshot keeps length and body consistent (thumbnails are small) and makes every retry
	// send the same bytes.
	data, err := os.ReadFile(localPath)
	if err != nil {
		log.WithError(err).WithField("local_path", localPath).Error("Failed to read thumbnail file")
		return false
	}
	if upload.GetFileName() == "sprite.vtt" {
		data = []byte(normalizeThumbnailVTTReferences(string(data)))
	}

	ctx, cancel := context.WithTimeout(storage.WithUploadKind(context.Background(), storage.UploadKindThumbnail), thumbnailUploadFileDeadline)
	defer cancel()
	started := time.Now()
	attemptTimeout := thumbnailAttemptTimeout(len(data))
	if err := sharedThumbnailPresignedClient(logger).UploadBytesWithPolicy(ctx, upload.GetPresignedUrl(), data, storage.UploadAttemptPolicy{
		MaxAttempts:    thumbnailUploadMaxAttempts,
		AttemptTimeout: attemptTimeout,
		Slots:          thumbnailUploadSlots,
	}, nil); err != nil {
		log.WithFields(logging.Fields{
			"artifact_kind":      string(storage.UploadKindThumbnail),
			"size":               len(data),
			"attempt_timeout_ms": attemptTimeout.Milliseconds(),
			"elapsed_ms":         time.Since(started).Milliseconds(),
			"error":              err,
		}).Warn("Failed to upload thumbnail to S3")
		return false
	}
	log.WithField("elapsed_ms", time.Since(started).Milliseconds()).Debug("Thumbnail uploaded to S3")
	return true
}

func normalizeThumbnailVTTReferences(vtt string) string {
	lines := strings.Split(vtt, "\n")
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		xywhIdx := strings.Index(trimmed, "#xywh=")
		if xywhIdx < 0 || !strings.Contains(trimmed[:xywhIdx], ".jpg") {
			continue
		}
		lines[i] = "sprite.jpg" + trimmed[xywhIdx:]
	}
	return strings.Join(lines, "\n")
}
