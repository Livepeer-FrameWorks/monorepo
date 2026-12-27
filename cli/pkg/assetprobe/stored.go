package assetprobe

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

const (
	storedHeadBytes = 256 << 10
	storedTailBytes = 16 << 20
	// storedEndGrace is how far the last stored timestamp may fall short of
	// the expected duration: a recording's final segment can be partial.
	storedEndGrace = 10.0
	// restoredEndGrace is how far it may fall short of the duration a
	// restore measured from the published file's own packets.
	restoredEndGrace = 2.0
)

// StoredMediaEnd reads the head and the last bytes of a stored Matroska or
// MPEG-TS file from a download URL and reports the last media timestamp in
// it. With an expected duration it fails when the file ends early, which
// viewer playback can hide behind an index or never reach. Other containers
// are reported as not checked. While an operator restore with a stated
// duration is in effect the file is held to that duration instead: a repair
// may deliberately publish less than the recording covered, and a file that
// ends before the repair's own duration is still truncated.
func StoredMediaEnd(ctx context.Context, downloadURL string, size int64, expectedSeconds float64, restore *Restore, ffprobe string) Step {
	const name = "stored media end"
	if size <= 0 {
		return failed(name, errors.New("storage reports no size for the media"))
	}
	client := &http.Client{Timeout: requestTimeout * 3, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	head, err := storedRange(ctx, client, downloadURL, 0, min(int64(storedHeadBytes), size))
	if err != nil {
		return failed(name, err)
	}
	var format string
	var input []byte
	tailStart := max(0, size-storedTailBytes)
	switch {
	case bytes.HasPrefix(head, []byte{0x1A, 0x45, 0xDF, 0xA3}):
		format = "matroska"
		if tailStart < int64(len(head)) {
			tailStart = int64(len(head))
		}
		input = head
	case len(head) > 188 && head[0] == 0x47 && head[188] == 0x47:
		format = "mpegts"
		tailStart -= tailStart % 188
	default:
		return Step{Name: name, Detail: "container is not Matroska or MPEG-TS; not checked"}
	}
	if tailStart < size {
		tail, tailErr := storedRange(ctx, client, downloadURL, tailStart, size-tailStart)
		if tailErr != nil {
			return failed(name, tailErr)
		}
		input = append(input, tail...)
	}
	last, err := lastPacketEnd(ctx, ffprobe, format, input)
	if err != nil {
		return failed(name, err)
	}
	step := Step{Name: name, ObservedSeconds: &last}
	grace, against := storedEndGrace, "expected"
	if restore != nil && restore.RestoredSeconds > 0 {
		step.OperatorRestore = restore
		expectedSeconds, grace, against = restore.RestoredSeconds, restoredEndGrace, "restored"
	}
	if expectedSeconds <= 0 {
		step.Detail = fmt.Sprintf("media ends at %.2fs; no expected duration to compare", last)
		return step
	}
	step.RequestedSeconds = &expectedSeconds
	if last+grace < expectedSeconds {
		step.Error = fmt.Sprintf("stored media ends at %.2fs of the %s %.2fs", last, against, expectedSeconds)
		if step.OperatorRestore != nil {
			step.Error += "; " + restoreSummary(restore)
		}
		return step
	}
	step.Detail = fmt.Sprintf("media ends at %.2fs of %.2fs", last, expectedSeconds)
	if step.OperatorRestore != nil {
		step.Detail += "; " + restoreSummary(restore)
	}
	return step
}

func restoreSummary(r *Restore) string {
	summary := fmt.Sprintf("operator %s restored %.2fs", r.OperatorID, r.RestoredSeconds)
	if r.OriginalSeconds > 0 {
		summary += fmt.Sprintf(" of the original %.2fs", r.OriginalSeconds)
	}
	return summary + " at " + r.CommittedAt.UTC().Format(time.RFC3339)
}

func storedRange(ctx context.Context, client *http.Client, downloadURL string, offset, length int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, downloadURL, nil)
	if err != nil {
		return nil, errors.New("invalid media download URL")
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", offset, offset+length-1))
	req.Header.Set("Accept-Encoding", "identity")
	resp, err := client.Do(req)
	if err != nil {
		// The error text would carry the signed URL.
		return nil, errors.New("storage request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent || !strings.HasPrefix(resp.Header.Get("Content-Range"), fmt.Sprintf("bytes %d-%d/", offset, offset+length-1)) {
		return nil, fmt.Errorf("storage did not answer the byte range (HTTP %d)", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, length+1))
	if err != nil || int64(len(body)) != length {
		return nil, errors.New("storage response ended before the requested bytes")
	}
	return body, nil
}

// lastPacketEnd returns the latest pts+duration of any packet ffprobe reads.
func lastPacketEnd(ctx context.Context, ffprobe, format string, input []byte) (float64, error) {
	cmd := exec.CommandContext(ctx, ffprobe, "-v", "quiet", "-f", format, "-i", "pipe:0",
		"-show_entries", "packet=pts_time,duration_time", "-of", "csv=p=0")
	cmd.Stdin = bytes.NewReader(input)
	out, err := cmd.Output()
	if err != nil && len(out) == 0 {
		return 0, errors.New("ffprobe could not read the stored media")
	}
	last, found := 0.0, false
	scanner := bufio.NewScanner(bytes.NewReader(out))
	for scanner.Scan() {
		fields := strings.Split(strings.TrimSpace(scanner.Text()), ",")
		pts, perr := strconv.ParseFloat(fields[0], 64)
		if perr != nil {
			continue
		}
		end := pts
		if len(fields) > 1 {
			if d, derr := strconv.ParseFloat(fields[1], 64); derr == nil && d > 0 && d < 60 {
				end += d
			}
		}
		if !found || end > last {
			last, found = end, true
		}
	}
	if !found {
		return 0, errors.New("ffprobe found no timestamped packets in the stored media")
	}
	return last, nil
}
