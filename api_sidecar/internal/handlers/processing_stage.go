package handlers

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"frameworks/api_sidecar/internal/admission"
	"frameworks/api_sidecar/internal/storage"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/noderelay"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/vodupload"
	"github.com/google/uuid"

	"github.com/sirupsen/logrus"
)

// unsafeWrapperExt inspects a source URL and returns the wrapper extension
// when it's one Mist cannot open over HTTP (.avi/.flv/.m4v). Returns "" for
// safe wrappers or unrecognized URLs.
//
// FLV uses fopen directly (mistserver/src/input/input_flv.cpp); AV input
// only auto-matches local paths (input_av.cpp); .m4v has no http
// source_match anywhere in MistServer.
func unsafeWrapperExt(sourceURL string) string {
	if sourceURL == "" {
		return ""
	}
	u, err := url.Parse(sourceURL)
	if err != nil {
		return ""
	}
	ext := strings.ToLower(filepath.Ext(u.Path))
	if vodupload.NeedsStaging(ext) {
		return ext
	}
	return ""
}

func (h *ProcessingJobHandler) buildLocalProcessingSourceURL(req *ipcpb.ProcessingJobRequest) string {
	params := req.GetParams()
	sourceStream := strings.TrimSpace(params["source_stream_name"])
	if sourceStream == "" {
		return ""
	}
	// Only clip sources are read with remoteSourceClient. Mist would read any
	// other job's source without an address check.
	if remoteProcessingSource(req) && !isClipProcessingSource(req) {
		return ""
	}
	sourceFormat := strings.TrimSpace(params["source_format"])
	if sourceFormat == "" {
		sourceFormat = "mkv"
	}
	startUnix, startErr := strconv.ParseInt(params["source_start_unix"], 10, 64)
	stopUnix, stopErr := strconv.ParseInt(params["source_stop_unix"], 10, 64)
	if startErr != nil || stopErr != nil || stopUnix <= startUnix {
		return ""
	}

	query := url.Values{}
	query.Set("audio", "all")
	query.Set("video", "all,!JPEG")
	query.Set("meta", "all,!thumbvtt")
	query.Set("subtitle", "all")
	// rate=0 disables Mist's realtime pacing (realTime=0): without it a cut
	// from a live stream is delivered at 1x media speed, so staging takes
	// about as long as the clip itself.
	query.Set("rate", "0")
	// Foghorn's processing-source credential: Mist raises PLAY_REWRITE for this
	// read like for a viewer, and the credential is what admits it as the
	// platform's own read instead of a viewer subject to serve placement.
	if credential := strings.TrimSpace(params["source_credential"]); credential != "" {
		query.Set("token", credential)
	}
	// The read's own Mist session token keeps its end out of viewer accounting: Mist treats an
	// HTTP read as a viewer session and reports its end with this token.
	query.Set("tkn", mist.ProcessingReadSessionPrefix+uuid.NewString())
	chapterMediaStartMs, chapterErr := strconv.ParseInt(params["source_chapter_media_start_ms"], 10, 64)
	switch {
	case params["source_kind"] == "live":
		query.Set("startunix", strconv.FormatInt(startUnix-time.Now().Unix(), 10))
		query.Set("duration", strconv.FormatInt(stopUnix-startUnix, 10))
	case params["source_kind"] == "chapter" && chapterErr == nil && chapterMediaStartMs > 0:
		// A chapter MKV's timeline starts at 0 at the chapter's first media, which
		// Foghorn recorded as the chapter's media start at finalize. The cut is
		// placed by that media position: the MKV's own DateUTC is the finalize
		// time in chapters finalized before Mist kept the source's wall clock, and
		// Mist would map the requested times outside the chapter.
		startMs := startUnix*1000 - chapterMediaStartMs
		stopMs := stopUnix*1000 - chapterMediaStartMs
		if startMs < 0 {
			return ""
		}
		query.Set("start", strconv.FormatInt(startMs, 10))
		query.Set("stop", strconv.FormatInt(stopMs, 10))
	default:
		query.Set("startunix", strconv.FormatInt(startUnix, 10))
		query.Set("stopunix", strconv.FormatInt(stopUnix, 10))
	}

	base := deriveProcessingMistHTTPBase(h.mistServerURL)
	if sourceBase := strings.TrimSpace(params["source_base_url"]); sourceBase != "" {
		// Another node's Mist: Foghorn sends that node's public playback base,
		// whose proxy routes to Mist. It is used as given; Mist's own HTTP
		// port listens only on that node's loopback.
		base = strings.TrimRight(sourceBase, "/")
	}
	u, err := url.Parse(strings.TrimRight(base, "/"))
	if err != nil || u.Host == "" {
		return fmt.Sprintf("%s/%s.%s?%s", strings.TrimRight(base, "/"), sourceStream, sourceFormat, query.Encode())
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/" + sourceStream + "." + sourceFormat
	u.RawQuery = query.Encode()
	return u.String()
}

func isClipProcessingSource(req *ipcpb.ProcessingJobRequest) bool {
	params := req.GetParams()
	switch strings.TrimSpace(params["source_kind"]) {
	case "live", "dvr_rolling", "chapter":
		return strings.TrimSpace(params["source_stream_name"]) != ""
	default:
		return false
	}
}

// processingOutput names the files of one VOD or clip attempt. The push
// records to staged, a per-attempt file in the processing dir, and only a
// validated recording is renamed over served (publishProcessedOutput). A
// version this node already serves stays untouched until then: Foghorn may
// have recorded it ready from an earlier attempt whose result was lost, and a
// freeze may be uploading it. A failed or interrupted attempt removes only its
// staged file.
type processingOutput struct {
	servedDir string
	served    string
	staged    string
}

// processingStagingKindOutput names the staged recordings of VOD and clip
// attempts; chapter attempts use processingStagingKindFinalize.
const (
	processingStagingKindOutput   = "output"
	processingStagingKindFinalize = "finalize"
)

// prepareProcessingOutput creates the served and processing dirs and removes
// the staged recordings an earlier attempt for the artifact left behind when
// Helmsman stopped mid-write. The caller holds the artifact's processing
// claim, so no attempt on this node is writing one.
func (h *ProcessingJobHandler) prepareProcessingOutput(log *logrus.Entry, req *ipcpb.ProcessingJobRequest, clipSource bool) (processingOutput, error) {
	servedDir := filepath.Join(h.storagePath, "vod")
	if clipSource {
		outputStreamName := strings.TrimSpace(req.GetParams()["output_stream_name"])
		if outputStreamName == "" {
			return processingOutput{}, fmt.Errorf("clip processing output stream unavailable")
		}
		servedDir = filepath.Join(h.storagePath, "clips", outputStreamName)
	}
	procDir := filepath.Join(h.storagePath, "processing")
	for _, dir := range []string{servedDir, procDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return processingOutput{}, fmt.Errorf("mkdir failed: %w", err)
		}
	}
	removeStaleProcessingStagingOutputs(log, procDir, req.GetArtifactHash(), processingStagingKindOutput)
	return processingOutput{
		servedDir: servedDir,
		served:    filepath.Join(servedDir, req.GetArtifactHash()+".mkv"),
		staged:    processingStagingOutputPath(procDir, req.GetArtifactHash(), processingStagingKindOutput, req.GetJobId()),
	}, nil
}

// processingStagingOutputPath is where one attempt writes its .mkv: in the
// processing dir, named per attempt, so neither the served file nor another
// attempt's output is written to. The job id is reduced to filename-safe
// characters.
func processingStagingOutputPath(procDir, artifactHash, kind, jobID string) string {
	safe := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			return r
		default:
			return '_'
		}
	}, jobID)
	return filepath.Join(procDir, artifactHash+"."+kind+"-"+safe+".mkv")
}

// removeStaleProcessingStagingOutputs removes the staged outputs of one kind an
// earlier attempt for the artifact left behind when Helmsman stopped
// mid-write. The caller holds the artifact's processing claim.
func removeStaleProcessingStagingOutputs(log *logrus.Entry, procDir, artifactHash, kind string) {
	entries, err := os.ReadDir(procDir)
	if err != nil {
		return
	}
	prefix := artifactHash + "." + kind + "-"
	for _, e := range entries {
		if e.IsDir() || !strings.HasPrefix(e.Name(), prefix) || !strings.HasSuffix(e.Name(), ".mkv") {
			continue
		}
		cleanupProcessingStagePath(log, filepath.Join(procDir, e.Name()))
	}
}

// publishProcessedOutput makes a validated staged output the served file. The
// rename replaces the served path in one step: a reader that opened the
// previous version (a viewer, a freeze upload) keeps its bytes, the next open
// gets the new one. When the processing dir is on another filesystem the
// output is first copied next to the served path under a name no scanner
// treats as media. The .dtsh and .gop of the previous version describe its
// bytes, so they are removed; the DTSH boot that follows writes the new header.
// A vod+ input that opened the previous version can still write its index
// after the rename, so stopIndexers stops it before the sidecars are removed:
// anything it wrote before it stopped goes with them, and no input of the
// previous version is left to write one later. ctx carries the artifact's
// deletion fence: a delete that arrived during the attempt refuses the rename.
func publishProcessedOutput(ctx context.Context, stagedPath, servedPath string, stopIndexers func()) error {
	// The relay serves the new file as the artifact's current version until
	// Foghorn records it.
	noteRelayProducedVersion(stagedPath, servedPath)
	if err := nodeArtifactDeletions.publishFile(ctx, stagedPath, servedPath); err != nil {
		if !errors.Is(err, syscall.EXDEV) {
			return err
		}
		if err := copyProcessedOutputBeside(ctx, stagedPath, servedPath); err != nil {
			return err
		}
		if err := os.Remove(stagedPath); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	if stopIndexers != nil {
		stopIndexers()
	}
	for _, sidecar := range []string{servedPath + ".dtsh", servedPath + ".gop"} {
		if err := os.Remove(sidecar); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("remove previous %s: %w", filepath.Base(sidecar), err)
		}
	}
	return nil
}

func copyProcessedOutputBeside(ctx context.Context, stagedPath, servedPath string) error {
	// A delete removes the staged file as well, so report the delete itself.
	if err := context.Cause(ctx); err != nil {
		return err
	}
	tmp := filepath.Join(filepath.Dir(servedPath), "."+filepath.Base(servedPath)+".publishing")
	src, err := os.Open(stagedPath)
	if err != nil {
		return err
	}
	defer func() { _ = src.Close() }()
	dst, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(dst, src)
	if copyErr == nil {
		copyErr = dst.Sync()
	}
	if closeErr := dst.Close(); copyErr == nil {
		copyErr = closeErr
	}
	if copyErr == nil {
		copyErr = nodeArtifactDeletions.publishFile(ctx, tmp, servedPath)
	}
	if copyErr != nil {
		_ = os.Remove(tmp)
	}
	return copyErr
}

// stopServedVODInput returns the stopIndexers step of publishProcessedOutput
// for the served version's vod+ stream, or nil when the job names none.
func stopServedVODInput(log *logrus.Entry, mistClient *mist.Client, vodStream string) func() {
	if vodStream == "" {
		return nil
	}
	return func() {
		if err := mistClient.NukeStream(vodStream); err != nil {
			log.WithError(err).Debug("Stopping the served version's vod input returned an error; confirming it stopped")
		}
		if err := drainProcessingGeneration(log, mistClient, vodStream); err != nil {
			log.WithError(err).Error("The served version's vod input did not stop; an index it writes later would describe the previous bytes")
		}
	}
}

func processingSourceExt(req *ipcpb.ProcessingJobRequest) string {
	format := strings.Trim(strings.ToLower(strings.TrimSpace(req.GetParams()["source_format"])), ".")
	switch format {
	case "mp4", "mov", "mkv", "webm", "ts":
		return "." + format
	default:
		return ".mkv"
	}
}

func deriveProcessingMistHTTPBase(base string) string {
	u, err := url.Parse(strings.TrimSpace(base))
	if err != nil || u.Host == "" {
		host := strings.TrimPrefix(base, "http://")
		host = strings.TrimPrefix(host, "https://")
		host = strings.Split(host, "/")[0]
		host = strings.Split(host, ":")[0]
		if host == "" {
			return strings.TrimRight(base, "/")
		}
		return "http://" + host + ":8080"
	}
	port := u.Port()
	if port == "" || port == "4242" {
		port = "8080"
	}
	return u.Scheme + "://" + u.Hostname() + ":" + port
}

// stageUnsafeWrapper downloads the source URL to {storage}/processing/<hash><ext>
// before Mist's PushStart fires. The STREAM_SOURCE handler returns this
// staged path locally (no Foghorn roundtrip) so Mist's local-only FLV/AV
// inputs can open the file.
//
// Goes through Decide(IntentUnsafeImportStage) so admission can reject when
// disk is too tight — Foghorn picks another node, or the job retries later.
// The staged file is cleanup-eligible once processing completes (no playback
// lease against it).
func (h *ProcessingJobHandler) stageUnsafeWrapper(log *logrus.Entry, req *ipcpb.ProcessingJobRequest, ext string) (string, error) {
	return h.stageSourceToProcessingDir(log, req, req.GetSourceUrl(), ext, admission.IntentUnsafeImportStage, "unsafe-wrapper")
}

func (h *ProcessingJobHandler) stageProcessingSource(log *logrus.Entry, req *ipcpb.ProcessingJobRequest, sourceURL string) (string, error) {
	return h.stageSourceToProcessingDir(log, req, sourceURL, processingSourceExt(req), admission.IntentProcessingSourceStage, "processing-source")
}

func cleanupProcessingStagePath(log *logrus.Entry, path string) {
	if path == "" {
		return
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		log.WithError(err).WithField("path", path).Warn("Failed to remove processing stage file")
	}
	for _, sidecar := range []string{path + ".dtsh", path + ".gop"} {
		if err := os.Remove(sidecar); err != nil && !os.IsNotExist(err) {
			log.WithError(err).WithField("path", sidecar).Warn("Failed to remove processing stage sidecar")
		}
	}
	if err := os.RemoveAll(path + ".blocks"); err != nil && !os.IsNotExist(err) {
		log.WithError(err).WithField("path", path+".blocks").Warn("Failed to remove processing stage block cache")
	}
}

func (h *ProcessingJobHandler) stageSourceToProcessingDir(log *logrus.Entry, req *ipcpb.ProcessingJobRequest, sourceURL, ext string, intent admission.StorageIntent, label string) (string, error) {
	sourceURL = strings.TrimSpace(sourceURL)
	if sourceURL == "" {
		return "", fmt.Errorf("source URL is required")
	}
	stageTimeout := stageTimeoutFor(req)
	stageCtx, cancel := context.WithTimeout(context.Background(), stageTimeout)
	defer cancel()

	procDir := filepath.Join(h.storagePath, "processing")
	if err := os.MkdirAll(procDir, 0o755); err != nil {
		return "", fmt.Errorf("mkdir processing dir: %w", err)
	}

	target := filepath.Join(procDir, req.GetArtifactHash()+ext)

	// Stored sources can supply their size for admission. A failed probe leaves
	// size=0; the admission engine handles unknown sizes.
	var sizeBytes uint64
	// A bounded extraction from live media has no Content-Length until muxing
	// finishes. Do not open a second live reader just to probe an unknown size.
	if !isClipProcessingSource(req) {
		if size, ok := headContentLength(stageCtx, processingSourceClient(req), sourceURL); ok {
			sizeBytes = size
		}
	}
	sm := GetStorageManager()
	if sm != nil {
		decision, err := sm.Decide(stageCtx, procDir, intent, sizeBytes)
		if err != nil || decision == admission.CacheReject {
			return "", fmt.Errorf("admission rejected %s stage (size=%d): %w", label, sizeBytes, err)
		}
	}

	// Download to a tmpfile, atomic-rename. Existing target is removed so
	// a retry doesn't serve stale content from a previous failed attempt.
	tmp := target + ".partial"
	if err := os.Remove(target); err != nil && !os.IsNotExist(err) {
		return "", fmt.Errorf("clear stale stage: %w", err)
	}
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return "", fmt.Errorf("create stage tmpfile: %w", err)
	}
	resp, err := httpGetSource(stageCtx, processingSourceClient(req), sourceURL)
	if err != nil {
		_ = out.Close()
		_ = os.Remove(tmp)
		return "", sourceDownloadError("fetch source", 0, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_ = out.Close()
		_ = os.Remove(tmp)
		return "", sourceDownloadError("fetch source", resp.StatusCode, nil)
	}
	var body io.Reader = resp.Body
	limit := remoteCutLimit(req)
	if limit > 0 {
		body = io.LimitReader(resp.Body, limit+1)
	}
	written, copyErr := io.Copy(out, body)
	if limit > 0 && written > limit {
		_ = out.Close()
		_ = os.Remove(tmp)
		return "", fmt.Errorf("source node sent more than %d bytes for this cut", limit)
	}
	if copyErr != nil {
		log.WithFields(logging.Fields{
			"bytes_received": written,
			"content_length": resp.ContentLength,
			"stage_type":     label,
		}).WithError(storage.SanitizeRequestError(copyErr)).Warn("Processing source body incomplete")
		_ = out.Close()
		_ = os.Remove(tmp)
		return "", sourceDownloadError("copy source", 0, copyErr)
	}
	if err := out.Sync(); err != nil {
		_ = out.Close()
		_ = os.Remove(tmp)
		return "", fmt.Errorf("fsync stage: %w", err)
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(tmp)
		return "", fmt.Errorf("close stage: %w", err)
	}
	if err := os.Rename(tmp, target); err != nil {
		_ = os.Remove(tmp)
		return "", fmt.Errorf("rename stage: %w", err)
	}
	log.WithFields(logging.Fields{
		"bytes":      written,
		"timeout":    stageTimeout.String(),
		"stage_type": label,
	}).Debug("Wrote processing source stage")
	return target, nil
}

// maxClipStageTimeout is the longest time to download the source of a clip.
const maxClipStageTimeout = 15 * time.Minute

// A cut read from another node may take the bytes of its length at 200 Mbit/s
// over all its tracks, plus container overhead. The node can belong to another
// tenant, and nothing else bounds what it writes to this disk.
var (
	remoteCutBytesPerSecond int64 = 25_000_000
	remoteCutOverheadBytes  int64 = 64 << 20
)

// remoteCutLimit returns the most bytes the job's source may take, or 0 when
// the source is not another node's Mist.
func remoteCutLimit(req *ipcpb.ProcessingJobRequest) int64 {
	if !remoteProcessingSource(req) {
		return 0
	}
	params := req.GetParams()
	startUnix, startErr := strconv.ParseInt(params["source_start_unix"], 10, 64)
	stopUnix, stopErr := strconv.ParseInt(params["source_stop_unix"], 10, 64)
	if startErr != nil || stopErr != nil || stopUnix <= startUnix {
		return remoteCutOverheadBytes
	}
	return (stopUnix-startUnix)*remoteCutBytesPerSecond + remoteCutOverheadBytes
}

// stageTimeoutFor is replaced by tests.
var stageTimeoutFor = processingSourceStageTimeout

func processingSourceStageTimeout(req *ipcpb.ProcessingJobRequest) time.Duration {
	if isClipProcessingSource(req) {
		params := req.GetParams()
		startUnix, startErr := strconv.ParseInt(params["source_start_unix"], 10, 64)
		stopUnix, stopErr := strconv.ParseInt(params["source_stop_unix"], 10, 64)
		if startErr == nil && stopErr == nil && stopUnix > startUnix {
			d := time.Duration(stopUnix-startUnix)*time.Second + 30*time.Second
			if d < 2*time.Minute {
				return 2 * time.Minute
			}
			if d > maxClipStageTimeout {
				return maxClipStageTimeout
			}
			return d
		}
		return 2 * time.Minute
	}
	return 30 * time.Minute
}

// headContentLength issues a HEAD to learn the source size for admission.
// Returns (size, true) on success.
func headContentLength(ctx context.Context, client sourceClient, sourceURL string) (uint64, bool) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, sourceURL, nil)
	if err != nil {
		return 0, false
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.ContentLength <= 0 {
		return 0, false
	}
	return uint64(resp.ContentLength), true
}

// sourceClient reads a processing job's source.
type sourceClient interface {
	Do(req *http.Request) (*http.Response, error)
}

// remoteSourceClients read clip sources from another node's Mist. A cut can take
// long to start, and can pause while Mist waits for more media. Both limits are
// the longest stage timeout, so only the job's own one ends its download.
var (
	remoteSourceTimeouts = noderelay.HTTPTimeouts{ResponseHeader: maxClipStageTimeout, ReadStall: maxClipStageTimeout}
	remoteSourceClients  = noderelay.NewHTTPClients(remoteSourceTimeouts)
)

// remoteProcessingSource reports a job whose source is another node's Mist.
// A job with a source URL of its own does not use that node.
func remoteProcessingSource(req *ipcpb.ProcessingJobRequest) bool {
	return strings.TrimSpace(req.GetSourceUrl()) == "" && strings.TrimSpace(req.GetParams()["source_base_url"]) != ""
}

func processingSourceClient(req *ipcpb.ProcessingJobRequest) sourceClient {
	if remoteProcessingSource(req) {
		return remoteSourceClients.For(req.GetParams()[mist.ProcessingSourcePrivateParam] == "true")
	}
	return http.DefaultClient
}

func httpGetSource(ctx context.Context, client sourceClient, sourceURL string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, sourceURL, nil)
	if err != nil {
		return nil, err
	}
	return client.Do(req)
}
