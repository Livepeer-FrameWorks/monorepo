package assetprobe

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
)

const (
	mp4ReadBudget    = 128 << 20
	seekTolerance    = 6.0
	packetProbeLimit = 20 * time.Second
)

type packetEvidence struct {
	first    float64
	start    float64
	duration float64
}

func readPackets(ctx context.Context, binary, input, demuxer, interval string, body []byte) (packetEvidence, error) {
	ctx, cancel := context.WithTimeout(ctx, packetProbeLimit)
	defer cancel()
	// Inputs are either bounded MPEG-TS bytes on stdin or the local MP4 proxy.
	args := []string{"-v", "error"}
	if demuxer == "mov" {
		args = append(args, "-protocol_whitelist", "http,tcp", "-enable_drefs", "0")
	} else {
		args = append(args, "-protocol_whitelist", "pipe")
	}
	args = append(args, "-f", demuxer, "-read_intervals", interval, "-show_packets", "-show_streams", "-show_format",
		"-show_entries", "format=duration,start_time:stream=index,codec_type:packet=pts_time,stream_index", "-of", "json", "-i", input)
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Env = append(os.Environ(), "http_proxy=", "HTTP_PROXY=", "https_proxy=", "HTTPS_PROXY=", "all_proxy=", "ALL_PROXY=")
	if body != nil {
		cmd.Stdin = bytes.NewReader(body)
	}
	output, err := cmd.Output()
	if err != nil {
		if ctx.Err() != nil {
			return packetEvidence{}, errors.New("packet probe timed out")
		}
		return packetEvidence{}, errors.New("ffprobe could not read media packets")
	}
	return parsePacketEvidence(output)
}

func parsePacketEvidence(output []byte) (packetEvidence, error) {
	var data struct {
		Format struct {
			Duration string `json:"duration"`
			Start    string `json:"start_time"`
		} `json:"format"`
		Streams []struct {
			Index int    `json:"index"`
			Codec string `json:"codec_type"`
		} `json:"streams"`
		Packets []struct {
			Index int    `json:"stream_index"`
			PTS   string `json:"pts_time"`
		} `json:"packets"`
	}
	if json.Unmarshal(output, &data) != nil {
		return packetEvidence{}, errors.New("ffprobe returned invalid packet evidence")
	}
	var evidence packetEvidence
	evidence.duration, _ = finiteSeconds(data.Format.Duration)
	evidence.start, _ = finiteSeconds(data.Format.Start)
	media := make(map[int]bool, len(data.Streams))
	for _, stream := range data.Streams {
		media[stream.Index] = stream.Codec == "audio" || stream.Codec == "video"
	}
	for _, packet := range data.Packets {
		if pts, ok := finiteSeconds(packet.PTS); media[packet.Index] && ok {
			evidence.first = pts
			return evidence, nil
		}
	}
	return packetEvidence{}, errors.New("no timestamped audio or video packet in the requested sample")
}

func finiteSeconds(value string) (float64, bool) {
	seconds, err := strconv.ParseFloat(value, 64)
	if err != nil || math.IsNaN(seconds) || math.IsInf(seconds, 0) {
		return 0, false
	}
	return seconds, true
}

func (v viewer) inspectMP4(ctx context.Context, raw string) []Step {
	if raw == "" {
		return []Step{failed("MP4 range", errors.New("edge did not advertise MP4"))}
	}
	target, err := parsePlaybackURL(raw)
	if err != nil {
		return []Step{failed("MP4 range", err)}
	}
	const firstRange = "bytes=0-4095"
	resp, err := v.request(ctx, http.MethodGet, target, firstRange)
	if err != nil {
		return []Step{failed("MP4 range", err)}
	}
	length, err := checkContentRange(resp, firstRange)
	if err == nil {
		_, err = io.CopyN(io.Discard, resp.Body, length)
	}
	_ = resp.Body.Close()
	if err != nil {
		return []Step{failed("MP4 range", err)}
	}
	steps := []Step{{Name: "MP4 range", Detail: resp.Header.Get("Content-Range")}}
	localURL, closeProxy, err := v.openMP4Proxy(ctx, target)
	if err != nil {
		return append(steps, failed("MP4 probe", err))
	}
	defer closeProxy()
	first, err := readPackets(ctx, v.opts.FFprobe, localURL, "mov", "%+#32", nil)
	if err != nil {
		return append(steps, failed("MP4 start", err))
	}
	steps = append(steps, mp4SeekStep("MP4 start", 0, first.first-first.start))
	if err = durationMismatch(first.duration, v.opts.DurationSeconds, 2); err != nil {
		return append(steps, failed("MP4 duration", err))
	}
	for _, sample := range []struct {
		name string
		at   float64
	}{{"MP4 middle", v.opts.DurationSeconds / 2}, {"MP4 end", v.opts.DurationSeconds - min(1.0, v.opts.DurationSeconds/4)}} {
		interval := fmt.Sprintf("%.3f%%+#32", first.start+sample.at)
		evidence, sampleErr := readPackets(ctx, v.opts.FFprobe, localURL, "mov", interval, nil)
		if sampleErr != nil {
			step := failed(sample.name, sampleErr)
			step.RequestedSeconds = &sample.at
			steps = append(steps, step)
			continue
		}
		steps = append(steps, mp4SeekStepWithGaps(sample.name, sample.at, evidence.first-first.start, v.opts.Gaps))
	}
	return steps
}

func mp4SeekStep(name string, want, got float64) Step {
	return mp4SeekStepWithGaps(name, want, got, nil)
}

// mp4SeekStepWithGaps judges a seek: the first packet must be within
// seekTolerance of the requested time, unless that time falls in a recorded
// gap and the packet is the first media after it.
func mp4SeekStepWithGaps(name string, want, got float64, gaps []Gap) Step {
	step := Step{Name: name, RequestedSeconds: &want, ObservedSeconds: &got}
	if math.Abs(want-got) <= seekTolerance {
		return step
	}
	for _, gap := range gaps {
		if want >= gap.StartSeconds-seekTolerance && want <= gap.EndSeconds && got >= want && got <= gap.EndSeconds+seekTolerance {
			step.Detail = fmt.Sprintf("falls in a recorded gap (%s-%s s); the next media starts at %.2f s",
				strconv.FormatFloat(gap.StartSeconds, 'f', -1, 64), strconv.FormatFloat(gap.EndSeconds, 'f', -1, 64), got)
			return step
		}
	}
	step.Error = fmt.Sprintf("first packet was %.2fs from the requested timestamp", math.Abs(want-got))
	return step
}

func checkContentRange(resp *http.Response, request string) (int64, error) {
	if resp.StatusCode != http.StatusPartialContent {
		return 0, fmt.Errorf("MP4 range returned HTTP %d instead of 206", resp.StatusCode)
	}
	requested, requestedEnd, _ := strings.Cut(strings.TrimPrefix(request, "bytes="), "-")
	var start, end, size int64
	_, err := fmt.Sscanf(resp.Header.Get("Content-Range"), "bytes %d-%d/%d", &start, &end, &size)
	if err != nil || start < 0 || end < start || size <= end || requested != strconv.FormatInt(start, 10) ||
		(resp.ContentLength >= 0 && resp.ContentLength != end-start+1) || resp.Header.Get("Content-Encoding") != "" {
		return 0, errors.New("MP4 returned an invalid or mismatched Content-Range")
	}
	if requestedEnd != "" {
		last, parseErr := strconv.ParseInt(requestedEnd, 10, 64)
		if parseErr != nil || end != min(last, size-1) {
			return 0, errors.New("MP4 did not return the requested byte interval")
		}
	}
	return end - start + 1, nil
}

func (v viewer) openMP4Proxy(ctx context.Context, target *url.URL) (string, func(), error) {
	var config net.ListenConfig
	listener, err := config.Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		return "", nil, errors.New("could not start the local MP4 probe listener")
	}
	resource := "/" + uuid.NewString() + ".mp4"
	var used atomic.Int64
	// Keep credentials in the Go HTTP client and give ffprobe a single fixed
	// loopback resource. The proxy never takes an upstream URL from a request.
	server := &http.Server{ReadHeaderTimeout: 5 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != resource || r.Method != http.MethodGet {
			http.NotFound(w, r)
			return
		}
		v.proxyMP4Range(w, r, target, &used)
	})}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if serveErr := server.Serve(listener); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			_ = server.Close()
		}
	}()
	return "http://" + listener.Addr().String() + resource, func() {
		_ = server.Close()
		<-done
	}, nil
}

func (v viewer) proxyMP4Range(w http.ResponseWriter, r *http.Request, target *url.URL, used *atomic.Int64) {
	limit := int64(mp4ReadBudget) - used.Load()
	if limit <= 0 {
		http.Error(w, "MP4 probe read budget exhausted", http.StatusServiceUnavailable)
		return
	}
	requested := r.Header.Get("Range")
	if requested == "" {
		requested = "bytes=0-"
	}
	resp, err := v.request(r.Context(), http.MethodGet, target, requested)
	if err != nil {
		http.Error(w, "MP4 edge request failed", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	length, err := checkContentRange(resp, requested)
	if err != nil {
		http.Error(w, "MP4 edge returned an invalid range", http.StatusBadGateway)
		return
	}
	for _, header := range []string{"Content-Range", "Content-Type", "Accept-Ranges"} {
		if value := resp.Header.Get(header); value != "" {
			w.Header().Set(header, value)
		}
	}
	w.Header().Set("Content-Length", strconv.FormatInt(length, 10))
	w.WriteHeader(resp.StatusCode)
	if _, copyErr := io.Copy(w, &mp4BudgetReader{source: resp.Body, used: used}); copyErr != nil {
		panic(http.ErrAbortHandler)
	}
}

type mp4BudgetReader struct {
	source io.Reader
	used   *atomic.Int64
}

func (r *mp4BudgetReader) Read(buffer []byte) (int, error) {
	for {
		used := r.used.Load()
		remaining := int64(mp4ReadBudget) - used
		if remaining <= 0 {
			return 0, errors.New("MP4 probe read budget exhausted")
		}
		limit := min(int64(len(buffer)), remaining)
		if r.used.CompareAndSwap(used, used+limit) {
			n, err := r.source.Read(buffer[:limit])
			r.used.Add(int64(n) - limit)
			return n, err
		}
	}
}
