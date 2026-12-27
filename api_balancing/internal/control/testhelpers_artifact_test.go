package control

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"frameworks/api_balancing/internal/storage"
	"strings"
	"sync"
	"testing"
	"time"

	"frameworks/api_balancing/internal/identity"
	"frameworks/api_balancing/internal/state"

	"github.com/DATA-DOG/go-sqlmock"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// mockS3Client implements S3ClientInterface for testing.
type mockS3Client struct {
	mu sync.Mutex

	generatePresignedPUTFn func(key string, expiry time.Duration) (string, error)
	generatePresignedGETFn func(key string, expiry time.Duration) (string, error)
	listPrefixFn           func(ctx context.Context, prefix string) ([]string, error)
	deleteFn               func(ctx context.Context, key string) error
	deleteByURLFn          func(ctx context.Context, s3URL string) error
	deletePrefixFn         func(ctx context.Context, prefix string) (int, error)
	parseS3URLFn           func(s3URL string) (string, error)
	parseLocalS3URLFn      func(s3URL string) (string, error)
	buildClipS3KeyFn       func(tenantID, streamName, clipHash, format string) string
	buildDVRS3KeyFn        func(tenantID, internalName, dvrHash string) string
	buildVodS3KeyFn        func(tenantID, artifactHash, filename string) string
	buildS3URLFn           func(key string) string
	existsFn               func(ctx context.Context, key string) (bool, error)
	getObjectSizeFn        func(ctx context.Context, key string) (int64, error)
	headObjectInfoFn       func(ctx context.Context, key string) (bool, int64, string, error)
	promoteObjectFn        func(ctx context.Context, srcKey, dstKey, ifMatchETag string) error
	promoteETag            string
	createMultipartFn      func(key string) (string, error)
	listPartsFn            func(key, uploadID string) ([]storage.UploadedPart, error)
	completeMultipartFn    func(key, uploadID string, parts []storage.CompletedPart) error
	multipartCalls         []string
	promoteCalls           []string
	headCalls              []string

	// Optional descriptor override for BackendDescriptor (immutable-backend guard tests). Empty bucket → defaults.
	descBucket, descEndpoint, descRegion, descPrefix string

	presignPUTCalls   []string
	presignGETCalls   []string
	deleteCalls       []string
	deleteByURLCalls  []string
	deletePrefixCalls []string
	clipKeyCalls      int
	dvrKeyCalls       int
	vodKeyCalls       int
}

func (m *mockS3Client) GeneratePresignedPUT(key string, expiry time.Duration) (string, error) {
	m.mu.Lock()
	m.presignPUTCalls = append(m.presignPUTCalls, key)
	m.mu.Unlock()
	if m.generatePresignedPUTFn != nil {
		return m.generatePresignedPUTFn(key, expiry)
	}
	return "https://s3.test/put/" + key, nil
}

func (m *mockS3Client) GeneratePresignedGET(key string, expiry time.Duration) (string, error) {
	m.mu.Lock()
	m.presignGETCalls = append(m.presignGETCalls, key)
	m.mu.Unlock()
	if m.generatePresignedGETFn != nil {
		return m.generatePresignedGETFn(key, expiry)
	}
	return "https://s3.test/get/" + key, nil
}

func (m *mockS3Client) ListPrefix(ctx context.Context, prefix string) ([]string, error) {
	if m.listPrefixFn != nil {
		return m.listPrefixFn(ctx, prefix)
	}
	return nil, nil
}

func (m *mockS3Client) Delete(ctx context.Context, key string) error {
	m.mu.Lock()
	m.deleteCalls = append(m.deleteCalls, key)
	m.mu.Unlock()
	if m.deleteFn != nil {
		return m.deleteFn(ctx, key)
	}
	return nil
}

func (m *mockS3Client) DeleteByURL(ctx context.Context, s3URL string) error {
	m.mu.Lock()
	m.deleteByURLCalls = append(m.deleteByURLCalls, s3URL)
	m.mu.Unlock()
	if m.deleteByURLFn != nil {
		return m.deleteByURLFn(ctx, s3URL)
	}
	return nil
}

func (m *mockS3Client) DeletePrefix(ctx context.Context, prefix string) (int, error) {
	m.mu.Lock()
	m.deletePrefixCalls = append(m.deletePrefixCalls, prefix)
	m.mu.Unlock()
	if m.deletePrefixFn != nil {
		return m.deletePrefixFn(ctx, prefix)
	}
	return 0, nil
}

func (m *mockS3Client) ParseS3URL(s3URL string) (string, error) {
	if m.parseS3URLFn != nil {
		return m.parseS3URLFn(s3URL)
	}
	if strings.HasPrefix(s3URL, "s3://") {
		parts := strings.SplitN(strings.TrimPrefix(s3URL, "s3://"), "/", 2)
		if len(parts) == 2 {
			return parts[1], nil
		}
	}
	return s3URL, nil
}

func (m *mockS3Client) ParseLocalS3URL(s3URL string) (string, error) {
	if m.parseLocalS3URLFn != nil {
		return m.parseLocalS3URLFn(s3URL)
	}
	// Default: the conventional test bucket "bucket" is local; any other bucket is foreign.
	if strings.HasPrefix(s3URL, "s3://bucket/") {
		return m.ParseS3URL(s3URL)
	}
	return "", errors.New("not a local s3 URL: " + s3URL)
}

func (m *mockS3Client) PutObject(ctx context.Context, key string, body []byte, contentType string) error {
	return nil
}

func (m *mockS3Client) BuildClipS3Key(tenantID, streamName, clipHash, format string) string {
	m.mu.Lock()
	m.clipKeyCalls++
	m.mu.Unlock()
	if m.buildClipS3KeyFn != nil {
		return m.buildClipS3KeyFn(tenantID, streamName, clipHash, format)
	}
	return tenantID + "/" + streamName + "/clips/" + clipHash + "." + format
}

func (m *mockS3Client) BuildDVRS3Key(tenantID, internalName, dvrHash string) string {
	m.mu.Lock()
	m.dvrKeyCalls++
	m.mu.Unlock()
	if m.buildDVRS3KeyFn != nil {
		return m.buildDVRS3KeyFn(tenantID, internalName, dvrHash)
	}
	return tenantID + "/" + internalName + "/dvr/" + dvrHash
}

func (m *mockS3Client) BuildVodS3Key(tenantID, artifactHash, filename string) string {
	m.mu.Lock()
	m.vodKeyCalls++
	m.mu.Unlock()
	if m.buildVodS3KeyFn != nil {
		return m.buildVodS3KeyFn(tenantID, artifactHash, filename)
	}
	return tenantID + "/vods/" + artifactHash + "/" + filename
}

// Exists / GetObjectSize default to "object present, nonzero size" so completion tests that don't opt into
// verification still promote. The default size is a fixed nonzero sentinel (verifiedMockObjectSize): a 0
// would now FAIL the completion closed (a durable clip/vod is never empty), which would mask nothing —
// tests that care about the exact billed size set getObjectSizeFn explicitly.
const verifiedMockObjectSize int64 = 1024

func (m *mockS3Client) Exists(ctx context.Context, key string) (bool, error) {
	if m.existsFn != nil {
		return m.existsFn(ctx, key)
	}
	return true, nil
}

func (m *mockS3Client) GetObjectSize(ctx context.Context, key string) (int64, error) {
	if m.getObjectSizeFn != nil {
		return m.getObjectSizeFn(ctx, key)
	}
	return verifiedMockObjectSize, nil
}

// HeadObjectInfo defaults to "present, nonzero size, stable etag" so completion promotes; tests override
// headObjectInfoFn to exercise missing / zero-size / changed-etag behavior.
func (m *mockS3Client) HeadObjectInfo(ctx context.Context, key string) (bool, int64, string, error) {
	m.mu.Lock()
	m.headCalls = append(m.headCalls, key)
	m.mu.Unlock()
	if m.headObjectInfoFn != nil {
		return m.headObjectInfoFn(ctx, key)
	}
	return true, verifiedMockObjectSize, "etag-mock", nil
}

// PromoteObject returns promoteETag as the destination ETag on success; the default "" models a provider that
// omits it from the copy result.
func (m *mockS3Client) PromoteObject(ctx context.Context, srcKey, dstKey, ifMatchETag string) (string, error) {
	m.mu.Lock()
	m.promoteCalls = append(m.promoteCalls, srcKey+"->"+dstKey)
	m.mu.Unlock()
	if m.promoteObjectFn != nil {
		if err := m.promoteObjectFn(ctx, srcKey, dstKey, ifMatchETag); err != nil {
			return "", err
		}
	}
	return m.promoteETag, nil
}

func (m *mockS3Client) recordMultipart(call string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.multipartCalls = append(m.multipartCalls, call)
}

func (m *mockS3Client) CreateMultipartUpload(_ context.Context, key, _ string) (string, error) {
	m.recordMultipart("create " + key)
	if m.createMultipartFn != nil {
		return m.createMultipartFn(key)
	}
	return "upload-1", nil
}

func (m *mockS3Client) GeneratePresignedUploadParts(key, uploadID string, count int, _ time.Duration) ([]storage.UploadPart, error) {
	m.recordMultipart("sign " + key)
	parts := make([]storage.UploadPart, count)
	for i := range parts {
		parts[i] = storage.UploadPart{PartNumber: i + 1, PresignedURL: fmt.Sprintf("https://s3.test/part/%s/%s/%d", key, uploadID, i+1)}
	}
	return parts, nil
}

func (m *mockS3Client) ListUploadedParts(_ context.Context, key, uploadID string) ([]storage.UploadedPart, error) {
	m.recordMultipart("list " + key)
	if m.listPartsFn != nil {
		return m.listPartsFn(key, uploadID)
	}
	return nil, nil
}

func (m *mockS3Client) CompleteMultipartUpload(_ context.Context, key, uploadID string, parts []storage.CompletedPart) error {
	m.recordMultipart("complete " + key)
	if m.completeMultipartFn != nil {
		return m.completeMultipartFn(key, uploadID, parts)
	}
	return nil
}

func (m *mockS3Client) AbortMultipartUpload(_ context.Context, key, uploadID string) error {
	m.recordMultipart("abort " + key + " " + uploadID)
	return nil
}

func (m *mockS3Client) BackendDescriptor() (bucket, endpoint, region, prefix string) {
	if m.descBucket != "" {
		return m.descBucket, m.descEndpoint, m.descRegion, m.descPrefix
	}
	return "mock-bucket", "https://mock.s3", "us-east-1", "thumbnails"
}

func (m *mockS3Client) BuildS3URL(key string) string {
	if m.buildS3URLFn != nil {
		return m.buildS3URLFn(key)
	}
	return "s3://bucket/" + key
}

// mockArtifactRepo implements state.ArtifactRepository for testing.
type mockArtifactRepo struct {
	mu sync.Mutex

	setSyncStatusFn         func(ctx context.Context, hash, status, s3URL string) error
	getArtifactSyncInfoFn   func(ctx context.Context, hash string) (*state.ArtifactSyncInfo, error)
	isSyncedFn              func(ctx context.Context, hash string) (bool, error)
	addCachedNodeFn         func(ctx context.Context, hash, nodeID string) error
	addCachedNodeWithPathFn func(ctx context.Context, hash, nodeID, path string, size int64) error
	markNodeOrphanedFn      func(ctx context.Context, nodeID string) error

	syncStatusCalls        []syncStatusCall
	addCachedNodeCalls     []cachedNodeCall
	addCachedNodePathCalls []cachedNodePathCall
	originArtifactCalls    []originArtifactCall
	markOrphanedCalls      []string
	deleteNodeCalls        [][2]string
}

type syncStatusCall struct {
	Hash, Status, S3URL string
}
type cachedNodeCall struct {
	Hash, NodeID string
}
type cachedNodePathCall struct {
	Hash, NodeID, Path string
	Size               int64
}
type originArtifactCall struct {
	Hash, NodeID, Path string
	Size               int64
	Complete           bool
}

func (m *mockArtifactRepo) UpsertArtifacts(_ context.Context, _ string, _ []state.ArtifactRecord) error {
	return nil
}

func (m *mockArtifactRepo) WriteNodeInventory(_ context.Context, _ string, records []state.ArtifactRecord) (state.NodeInventoryWrite, error) {
	return state.NodeInventoryWrite{Present: len(records)}, nil
}

func (m *mockArtifactRepo) RefreshNodesPresence(_ context.Context, nodes []state.NodePresenceRefresh) []state.NodePresenceResult {
	out := make([]state.NodePresenceResult, len(nodes))
	for i, n := range nodes {
		out[i].Present = len(n.Artifacts)
	}
	return out
}

func (m *mockArtifactRepo) RaiseArtifactReportStats(_ context.Context, _ []state.ArtifactRecord) error {
	return nil
}

func (m *mockArtifactRepo) ArtifactsNeedingDtshSync(_ context.Context, _ map[string]*int64) ([]state.DtshSyncNeed, error) {
	return nil, nil
}

func (m *mockArtifactRepo) GetArtifactSyncInfo(ctx context.Context, hash string) (*state.ArtifactSyncInfo, error) {
	if m.getArtifactSyncInfoFn != nil {
		return m.getArtifactSyncInfoFn(ctx, hash)
	}
	return nil, nil
}

func (m *mockArtifactRepo) SetSyncStatus(ctx context.Context, hash, status, s3URL string) error {
	m.mu.Lock()
	m.syncStatusCalls = append(m.syncStatusCalls, syncStatusCall{hash, status, s3URL})
	m.mu.Unlock()
	if m.setSyncStatusFn != nil {
		return m.setSyncStatusFn(ctx, hash, status, s3URL)
	}
	return nil
}

func (m *mockArtifactRepo) AddCachedNode(ctx context.Context, hash, nodeID string) error {
	m.mu.Lock()
	m.addCachedNodeCalls = append(m.addCachedNodeCalls, cachedNodeCall{hash, nodeID})
	m.mu.Unlock()
	if m.addCachedNodeFn != nil {
		return m.addCachedNodeFn(ctx, hash, nodeID)
	}
	return nil
}

func (m *mockArtifactRepo) AddCachedNodeWithPath(ctx context.Context, hash, nodeID, path string, size int64) error {
	m.mu.Lock()
	m.addCachedNodePathCalls = append(m.addCachedNodePathCalls, cachedNodePathCall{hash, nodeID, path, size})
	m.mu.Unlock()
	if m.addCachedNodeWithPathFn != nil {
		return m.addCachedNodeWithPathFn(ctx, hash, nodeID, path, size)
	}
	return nil
}

func (m *mockArtifactRepo) RegisterOriginArtifact(_ context.Context, hash, nodeID, path string, size int64, complete bool) error {
	m.mu.Lock()
	m.originArtifactCalls = append(m.originArtifactCalls, originArtifactCall{hash, nodeID, path, size, complete})
	m.mu.Unlock()
	return nil
}

func (m *mockArtifactRepo) ListOriginNodes(_ context.Context, _ string) ([]string, error) {
	return nil, nil
}

func (m *mockArtifactRepo) IsSynced(ctx context.Context, hash string) (bool, error) {
	if m.isSyncedFn != nil {
		return m.isSyncedFn(ctx, hash)
	}
	return false, nil
}

func (m *mockArtifactRepo) GetCachedAt(_ context.Context, _ string) (int64, error) {
	return 0, nil
}

func (m *mockArtifactRepo) ListAllNodeArtifacts(_ context.Context) (map[string][]state.ArtifactRecord, error) {
	return nil, nil
}

func (m *mockArtifactRepo) MarkNodeArtifactsOrphaned(ctx context.Context, nodeID string, _ int64, _ int64, _ int64) error {
	m.mu.Lock()
	m.markOrphanedCalls = append(m.markOrphanedCalls, nodeID)
	m.mu.Unlock()
	if m.markNodeOrphanedFn != nil {
		return m.markNodeOrphanedFn(ctx, nodeID)
	}
	return nil
}

func (m *mockArtifactRepo) DeleteNodeArtifact(_ context.Context, artifactHash, nodeID string, _ int64) (state.NodeArtifactDeletionOutcome, error) {
	m.mu.Lock()
	m.deleteNodeCalls = append(m.deleteNodeCalls, [2]string{artifactHash, nodeID})
	m.mu.Unlock()
	return state.NodeArtifactDeletionApplied, nil
}

func (m *mockArtifactRepo) ReconcileNodeCopies(_ context.Context) (int, error) {
	return 0, nil
}

func (m *mockArtifactRepo) RefreshNodeCopy(_ context.Context, _, _ string) error {
	return nil
}

func (m *mockArtifactRepo) RegisterDVRRecordingOrigin(_ context.Context, _, _, _ string) error {
	return nil
}

func (m *mockArtifactRepo) NeedsDtshSync(_ context.Context, _ string) bool {
	return false
}

func (m *mockArtifactRepo) NeedsVODDtshSync(_ context.Context, _ string) bool {
	return false
}

func (m *mockArtifactRepo) UpdateDVRProgressByHash(_ context.Context, _ string, _ string, _ int64, _ uint32, _ string) (bool, string, error) {
	return true, "recording", nil
}

func (m *mockArtifactRepo) UpdateDVRCompletionByHash(_ context.Context, _ string, _ string, _ int64, _ int64, _ string, _ string) error {
	return nil
}

// setupArtifactTestDeps swaps package-level vars (db, s3Client, artifactRepo) and returns
// the sqlmock handle plus mock objects. Restores originals on t.Cleanup.
// waitDVRUploadFollowups waits for the work stored segments started after
// their reports were answered, which reads the package's database handle and
// dependencies, before a test restores them.
func waitDVRUploadFollowups(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := WaitDVRUploadFollowups(ctx); err != nil {
		t.Errorf("DVR upload follow-ups still running at cleanup: %v", err)
	}
}

func setupArtifactTestDeps(t *testing.T) (sqlmock.Sqlmock, *mockS3Client, *mockArtifactRepo) {
	t.Helper()

	mockDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}

	prevDB := db
	prevS3 := s3Client
	prevRepo := artifactRepo
	prevSize := freezeSourceSizeFn
	freezeSourceSizeFn = func(context.Context, string, string, string) (int64, error) { return 100, nil }
	prevIndexCheck := checkStagedIndex
	checkStagedIndex = func(context.Context, string, string, string) (string, error) { return "", nil }
	t.Cleanup(func() { checkStagedIndex = prevIndexCheck })

	s3Mock := &mockS3Client{}
	repoMock := &mockArtifactRepo{}

	db = mockDB
	s3Client = s3Mock
	artifactRepo = repoMock

	// The completion path resolves the owner tenant via the identity facade before its tenant-scoped reads;
	// stub it to attribute every hash to tenant-1 (the tenant the completion tests use).
	identity.SetDefault(identity.NewResolver(identity.Config{
		RegistryArtifact: func(_ context.Context, hash string) (identity.ArtifactIdentity, error) {
			return identity.ArtifactIdentity{ArtifactHash: hash, TenantID: "tenant-1"}, nil
		},
	}))

	sm := freshStateManager(t)

	t.Cleanup(func() {
		waitDVRUploadFollowups(t)
		db = prevDB
		freezeSourceSizeFn = prevSize
		s3Client = prevS3
		artifactRepo = prevRepo
		identity.SetDefault(nil)
		sm.Shutdown()
		mockDB.Close()
	})

	return mock, s3Mock, repoMock
}

// setupArtifactTestDepsWithDB is like setupArtifactTestDeps but also returns the *sql.DB.
func setupArtifactTestDepsWithDB(t *testing.T) (*sql.DB, sqlmock.Sqlmock, *mockS3Client, *mockArtifactRepo) {
	t.Helper()

	mockDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}

	prevDB := db
	prevS3 := s3Client
	prevRepo := artifactRepo
	prevSize := freezeSourceSizeFn
	freezeSourceSizeFn = func(context.Context, string, string, string) (int64, error) { return 100, nil }

	s3Mock := &mockS3Client{}
	repoMock := &mockArtifactRepo{}

	db = mockDB
	s3Client = s3Mock
	artifactRepo = repoMock

	sm := freshStateManager(t)

	t.Cleanup(func() {
		waitDVRUploadFollowups(t)
		db = prevDB
		freezeSourceSizeFn = prevSize
		s3Client = prevS3
		artifactRepo = prevRepo
		sm.Shutdown()
		mockDB.Close()
	})

	return mockDB, mock, s3Mock, repoMock
}

// captureStream is a fake HelmsmanControl_ConnectServer that captures sent messages.
type captureStream struct {
	ipcpb.HelmsmanControl_ConnectServer
	mu   sync.Mutex
	sent []*ipcpb.ControlMessage
	ctx  context.Context
}

func (cs *captureStream) Send(msg *ipcpb.ControlMessage) error {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	cs.sent = append(cs.sent, msg)
	return nil
}

func (cs *captureStream) Context() context.Context {
	if cs.ctx != nil {
		return cs.ctx
	}
	return context.Background()
}

func (cs *captureStream) lastSent() *ipcpb.ControlMessage {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	if len(cs.sent) == 0 {
		return nil
	}
	return cs.sent[len(cs.sent)-1]
}
