package cmd

import (
	"context"
	"crypto/md5" //nolint:gosec // The S3 Content-MD5 header verifies transport integrity.
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	fhclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/foghorn"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	"github.com/spf13/cobra"
	"google.golang.org/protobuf/encoding/protojson"
)

func newAssetRestoreCmd() *cobra.Command {
	var from, service string
	var repair, allowTrackChange bool
	var wait time.Duration
	cmd := &cobra.Command{
		Use:   "restore <playback-id|chapter-id|artifact-hash>",
		Short: "Publish a verified backup as a new media attempt on its storage backend",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if from == "" {
				return fmt.Errorf("--from requires a media backup file or HTTP(S) URL")
			}
			return withOperatorAssetCell(cmd.Context(), args[0], service, func(ctx context.Context, client *fhclient.GRPCClient, identity *commodorepb.AdminResolveAssetResponse) error {
				opts := assetRestoreOptions{Repair: repair, AllowTrackChange: allowTrackChange, JSON: output == "json", Wait: wait}
				if dvrHash := identity.GetDvrHash(); dvrHash != "" && dvrHash != identity.GetArtifactHash() {
					opts.CoverageCommand = "frameworks asset restore-segments " + dvrHash + " --apply"
					opts.RecordCoverage = func(ctx context.Context, attemptID string) error {
						out := cmd.OutOrStdout()
						if output == "json" {
							out = os.Stderr
						}
						return recordRestoredChapterCoverage(ctx, out, client, identity, from, attemptID)
					}
				}
				opts.Inspect = func(ctx context.Context) (*foghornpb.InspectAssetResponse, error) {
					return client.InspectAsset(ctx, &foghornpb.InspectAssetRequest{TenantId: identity.GetTenantId(), ArtifactHash: identity.GetArtifactHash()})
				}
				opts.StoredTracks = func(ctx context.Context) ([]assetRestoreTrack, error) {
					grant, err := issueAssetShare(ctx, assetShareCalls{
						record: func(_ context.Context, req *commodorepb.AdminRecordDiagnosticReadRequest) error {
							return recordDiagnosticAccess(cmd.Context(), req)
						},
						share: client.ShareAsset,
					}, identity, 15*time.Minute, "", service)
					if err != nil {
						return nil, err
					}
					return probeAssetRestoreTracks(ctx, grant.GetDownloadUrl(), false)
				}
				return runAssetRestore(ctx, cmd.OutOrStdout(), client, identity, from, opts)
			})
		},
	}
	cmd.Flags().StringVar(&from, "from", "", "media backup file, or an HTTP(S) URL that answers byte ranges (streamed to storage, not copied locally)")
	cmd.Flags().StringVar(&service, "service", "", "manifest Foghorn service entry to query")
	cmd.Flags().BoolVar(&repair, "repair", false, "publish a repaired file of a VOD or chapter whose size differs from the stored media, with its probed duration")
	cmd.Flags().DurationVar(&wait, "wait", 30*time.Minute, "with --repair, how long to wait until every node copy and the stored index describe the repaired media (0 returns at publish)")
	cmd.Flags().BoolVar(&allowTrackChange, "allow-track-change", false, "accept audio and video tracks that differ from the stored media's in type, codec or order")
	return cmd
}

// assetRestoreClient is the part of the Foghorn client a restore uses.
type assetRestoreClient interface {
	BeginAssetRestore(ctx context.Context, req *foghornpb.BeginAssetRestoreRequest) (*foghornpb.BeginAssetRestoreResponse, error)
	CompleteAssetRestore(ctx context.Context, req *foghornpb.CompleteAssetRestoreRequest) (*foghornpb.CompleteAssetRestoreResponse, error)
}

// probeAssetRestoreMedia identifies the source container and its duration in
// milliseconds with ffprobe.
var probeAssetRestoreMedia = probeAssetRestoreSource

// assetRestoreOptions are the choices of one restore. StoredTracks reads the
// stored media's tracks; nil, or an error, leaves them unknown.
type assetRestoreOptions struct {
	Repair, AllowTrackChange, JSON bool
	StoredTracks                   func(context.Context) ([]assetRestoreTrack, error)
	// Wait bounds how long a repair waits for the nodes and the index (see
	// waitForRepairedMedia), which Inspect reads; 0 or nil returns at publish.
	Wait    time.Duration
	Inspect func(context.Context) (*foghornpb.InspectAssetResponse, error)
	// Published, when set, receives the attempt Foghorn committed, before the
	// wait.
	Published func(attemptID string)
	// SegmentRepair marks the file as a chapter's media rebuilt by
	// asset restore-segments.
	SegmentRepair bool
	// RecordCoverage, when set, records which ledger rows the published file
	// of a chapter holds, after the restore committed attemptID. Until then no
	// row counts as held by the chapter's media and reclaim keeps every copy.
	RecordCoverage func(ctx context.Context, attemptID string) error
	// CoverageCommand is the command that records it later, printed when
	// RecordCoverage fails.
	CoverageCommand string
}

func runAssetRestore(ctx context.Context, w io.Writer, client assetRestoreClient, identity *commodorepb.AdminResolveAssetResponse, from string, opts assetRestoreOptions) error {
	repair, jsonOutput := opts.Repair, opts.JSON
	source, cleanup, err := openAssetRestoreSource(ctx, from)
	if err != nil {
		return err
	}
	defer cleanup()
	container, durationMs, err := probeAssetRestoreMedia(ctx, from)
	if err != nil {
		return err
	}
	// Every track must cover the media: a track that stops early, starts late
	// or has no packets plays as silence or a frozen picture.
	tracks, err := probeAssetRestoreTracks(ctx, from, true)
	if err != nil {
		return err
	}
	if durationMs <= 0 {
		// Matroska written live, as Mist writes chapters, states no duration:
		// the packets of the main tracks give it.
		if start, end, ok := mainMediaSpan(tracks); ok {
			durationMs = end - start
		}
	}
	if repair && durationMs <= 0 {
		return fmt.Errorf("neither the container nor the packets of the repaired file give its duration")
	}
	trackOut := w
	if jsonOutput {
		trackOut = os.Stderr
	}
	writeAssetRestoreTracks(trackOut, tracks)
	var stored []assetRestoreTrack
	if opts.StoredTracks != nil {
		if stored, err = opts.StoredTracks(ctx); err != nil {
			return fmt.Errorf("could not read the stored media's tracks to compare with: %w", err)
		}
	}
	if err = checkAssetRestoreTracks(tracks, stored, opts.AllowTrackChange); err != nil {
		return err
	}
	sourceDigest, err := assetRestoreDigest(ctx, source)
	if err != nil {
		return err
	}
	begin, err := client.BeginAssetRestore(ctx, &foghornpb.BeginAssetRestoreRequest{
		TenantId: identity.GetTenantId(), ArtifactHash: identity.GetArtifactHash(), Sha256: sourceDigest,
		SizeBytes: source.Size(), Container: container, Repair: repair,
	})
	if err != nil {
		return err
	}
	if begin.GetStatus() == "uploading" {
		if err = uploadAssetRestoreParts(ctx, source, begin); err != nil {
			return err
		}
		currentDigest, digestErr := assetRestoreDigest(ctx, source)
		if digestErr != nil || sourceDigest != currentDigest {
			return fmt.Errorf("source changed during upload; the attempt was not published")
		}
	}
	if begin.GetAttemptId() == "" {
		return fmt.Errorf("missing restore attempt in Foghorn response")
	}
	complete := &foghornpb.CompleteAssetRestoreRequest{
		TenantId: identity.GetTenantId(), ArtifactHash: identity.GetArtifactHash(), AttemptId: begin.GetAttemptId(),
	}
	if repair {
		complete.DurationMs = durationMs
	}
	complete.SegmentRepair = opts.SegmentRepair
	result, err := client.CompleteAssetRestore(ctx, complete)
	if err != nil {
		return err
	}
	if opts.Published != nil {
		opts.Published(begin.GetAttemptId())
	}
	if err = writeAssetRestore(w, result, jsonOutput); err != nil {
		return err
	}
	progress := w
	if jsonOutput {
		progress = os.Stderr
	}
	for _, failure := range result.GetDropFailures() {
		_, _ = fmt.Fprintf(progress, "Node %s was not told to drop the previous version (%s); it is told again on its next report\n", failure.GetNodeId(), failure.GetError())
	}
	if opts.RecordCoverage != nil && !opts.SegmentRepair {
		if coverErr := opts.RecordCoverage(ctx, begin.GetAttemptId()); coverErr != nil {
			_, _ = fmt.Fprintf(progress, "Could not record which recorded segments the restored chapter media holds (%v); until it is, reclaim keeps all of the chapter's segment copies. Record it with: %s\n",
				coverErr, opts.CoverageCommand)
		}
	}
	if !repair || opts.Wait <= 0 || opts.Inspect == nil {
		return nil
	}
	return waitForRepairedMedia(ctx, progress, opts.Inspect, result.GetSizeBytes(), opts.Wait)
}

// assetRestoreSource is the backup being restored. Every read opens a fresh
// byte range, so a backup served over HTTP streams through to storage and no
// copy of the media is kept on the machine running the CLI.
type assetRestoreSource interface {
	Size() int64
	Section(ctx context.Context, offset, length int64) (io.ReadCloser, error)
}

type assetRestoreFile struct {
	file *os.File
	size int64
}

func (f assetRestoreFile) Size() int64 { return f.size }

func (f assetRestoreFile) Section(_ context.Context, offset, length int64) (io.ReadCloser, error) {
	return io.NopCloser(io.NewSectionReader(f.file, offset, length)), nil
}

type assetRestoreURL struct {
	client *http.Client
	url    string
	size   int64
	etag   string
}

func (u assetRestoreURL) Size() int64 { return u.size }

func (u assetRestoreURL) Section(ctx context.Context, offset, length int64) (io.ReadCloser, error) {
	response, total, err := u.rangeRequest(ctx, offset, length)
	if err != nil {
		return nil, err
	}
	if total != u.size || (u.etag != "" && response.Header.Get("ETag") != u.etag) {
		_ = response.Body.Close()
		return nil, fmt.Errorf("restore source changed while it was read")
	}
	return response.Body, nil
}

// rangeRequest asks for one byte range and accepts only a 206 answer that
// covers exactly that range, returning the source's total size.
func (u assetRestoreURL) rangeRequest(ctx context.Context, offset, length int64) (*http.Response, int64, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, u.url, nil)
	if err != nil {
		return nil, 0, fmt.Errorf("invalid restore source URL")
	}
	request.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", offset, offset+length-1))
	response, err := u.client.Do(request)
	if err != nil {
		return nil, 0, fmt.Errorf("could not read restore source URL")
	}
	var start, end, total int64
	if response.StatusCode == http.StatusPartialContent {
		_, err = fmt.Sscanf(response.Header.Get("Content-Range"), "bytes %d-%d/%d", &start, &end, &total)
	}
	if response.StatusCode != http.StatusPartialContent || err != nil || start != offset || end < start || total <= end ||
		(u.size > 0 && end != offset+length-1) {
		_ = response.Body.Close()
		if response.StatusCode != http.StatusPartialContent && response.StatusCode != http.StatusOK {
			return nil, 0, fmt.Errorf("restore source returned HTTP %d", response.StatusCode)
		}
		return nil, 0, fmt.Errorf("restore source URL must answer byte ranges, so the media streams to storage without a local copy")
	}
	return response, total, nil
}

func openAssetRestoreSource(ctx context.Context, from string) (assetRestoreSource, func(), error) {
	if !strings.HasPrefix(from, "https://") && !strings.HasPrefix(from, "http://") {
		file, err := os.Open(from)
		if err != nil {
			return nil, nil, err
		}
		info, err := file.Stat()
		if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
			_ = file.Close()
			return nil, nil, fmt.Errorf("restore source must be a nonempty media file")
		}
		return assetRestoreFile{file: file, size: info.Size()}, func() { _ = file.Close() }, nil
	}
	parsed, err := url.Parse(from)
	if err != nil || parsed.User != nil {
		return nil, nil, fmt.Errorf("invalid restore source URL")
	}
	source := assetRestoreURL{
		client: &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		url:    from,
	}
	response, total, err := source.rangeRequest(ctx, 0, 1)
	if err != nil {
		return nil, nil, err
	}
	_ = response.Body.Close()
	source.size = total
	source.etag = response.Header.Get("ETag")
	return source, func() {}, nil
}

func probeAssetRestoreSource(ctx context.Context, from string) (string, int64, error) {
	target, protocols := from, "http,https,tcp,tls,crypto"
	if !strings.HasPrefix(from, "https://") && !strings.HasPrefix(from, "http://") {
		path, err := filepath.Abs(from)
		if err != nil {
			return "", 0, err
		}
		target, protocols = path, "file"
	}
	out, err := exec.CommandContext(ctx, "ffprobe", "-v", "error", "-protocol_whitelist", protocols,
		"-format_whitelist", "matroska,webm,mov,mp4,mpegts", "-show_entries", "format=format_name,duration", "-of", "default=nw=1", target).Output()
	if err != nil {
		return "", 0, fmt.Errorf("ffprobe could not identify the restore source container: %w", err)
	}
	format, durationMs := parseAssetRestoreProbe(string(out))
	container, err := assetRestoreContainer(format, from)
	return container, durationMs, err
}

// parseAssetRestoreProbe reads ffprobe's format_name and duration lines. An
// absent or unparsable duration is 0.
func parseAssetRestoreProbe(out string) (string, int64) {
	var format string
	var durationMs int64
	for _, line := range strings.Split(out, "\n") {
		key, value, _ := strings.Cut(strings.TrimSpace(line), "=")
		switch key {
		case "format_name":
			format = value
		case "duration":
			if seconds, err := strconv.ParseFloat(value, 64); err == nil && seconds > 0 && seconds < math.MaxInt64/1000 {
				durationMs = int64(math.Round(seconds * 1000))
			}
		}
	}
	return format, durationMs
}

func assetRestoreContainer(format, source string) (string, error) {
	formats := strings.Split(format, ",")
	switch formats[0] {
	case "matroska":
		if parsed, err := url.Parse(source); err == nil && strings.HasSuffix(strings.ToLower(parsed.Path), ".webm") {
			return "webm", nil
		}
		return "mkv", nil
	case "mov":
		return "mp4", nil
	case "mpegts":
		return "ts", nil
	default:
		return "", fmt.Errorf("unsupported restore container %q", format)
	}
}

func assetRestoreDigest(ctx context.Context, source assetRestoreSource) (string, error) {
	body, err := source.Section(ctx, 0, source.Size())
	if err != nil {
		return "", err
	}
	defer body.Close()
	digest := sha256.New()
	n, err := io.Copy(digest, body)
	if err != nil || n != source.Size() {
		return "", fmt.Errorf("could not hash the expected restore source bytes")
	}
	return hex.EncodeToString(digest.Sum(nil)), nil
}

func uploadAssetRestoreParts(ctx context.Context, source assetRestoreSource, plan *foghornpb.BeginAssetRestoreResponse) error {
	size := source.Size()
	partSize := plan.GetPartSizeBytes()
	if partSize <= 0 || int64(len(plan.GetPartUrls())) != (size-1)/partSize+1 {
		return fmt.Errorf("invalid multipart upload plan from Foghorn")
	}
	uploaded := make(map[int32]bool)
	for _, number := range plan.GetUploadedParts() {
		uploaded[number] = true
	}
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	for i, raw := range plan.GetPartUrls() {
		if uploaded[int32(i+1)] { //nolint:gosec // Foghorn bounds the plan at 1000 parts
			continue
		}
		offset := partSize * int64(i)
		length := min(size-offset, partSize)
		checksum, err := assetRestorePartMD5(ctx, source, offset, length)
		if err != nil {
			return fmt.Errorf("could not read restore part %d", i+1)
		}
		body, err := source.Section(ctx, offset, length)
		if err != nil {
			return fmt.Errorf("could not read restore part %d", i+1)
		}
		request, err := http.NewRequestWithContext(ctx, http.MethodPut, raw, body)
		if err != nil {
			_ = body.Close()
			return fmt.Errorf("invalid Foghorn URL for restore part %d", i+1)
		}
		request.ContentLength = length
		request.Header.Set("Content-MD5", checksum)
		resp, err := client.Do(request)
		if err != nil {
			return fmt.Errorf("could not upload restore part %d; retry with the same source to resume", i+1)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("restore part %d returned HTTP %d; retry with the same source to resume", i+1, resp.StatusCode)
		}
	}
	return nil
}

func assetRestorePartMD5(ctx context.Context, source assetRestoreSource, offset, length int64) (string, error) {
	body, err := source.Section(ctx, offset, length)
	if err != nil {
		return "", err
	}
	defer body.Close()
	checksum := md5.New() //nolint:gosec // S3 Content-MD5 verifies the bytes sent with this part.
	if n, err := io.Copy(checksum, body); err != nil || n != length {
		return "", fmt.Errorf("short restore part read")
	}
	return base64.StdEncoding.EncodeToString(checksum.Sum(nil)), nil
}

func writeAssetRestore(w io.Writer, result *foghornpb.CompleteAssetRestoreResponse, jsonOutput bool) error {
	if jsonOutput {
		body, err := (protojson.MarshalOptions{UseProtoNames: true}).Marshal(result)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(w, string(body))
		return err
	}
	_, err := fmt.Fprintf(w, "Asset %s published from backup (%d bytes)\n", result.GetArtifactHash(), result.GetSizeBytes())
	return err
}
