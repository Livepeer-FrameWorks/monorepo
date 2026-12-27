package assetprobe

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	sharedpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/shared"
)

const (
	requestTimeout   = 20 * time.Second
	playlistMaxBytes = 4 << 20
	sampleMaxBytes   = 32 << 20
)

type Step struct {
	Name             string   `json:"name"`
	RequestedSeconds *float64 `json:"requested_seconds,omitempty"`
	ObservedSeconds  *float64 `json:"observed_seconds,omitempty"`
	Detail           string   `json:"detail,omitempty"`
	Error            string   `json:"error,omitempty"`
	// OperatorRestore is the restore the stored media was judged against.
	OperatorRestore *Restore `json:"operator_restore,omitempty"`
}

// Restore is the operator restore whose file is the stored media.
type Restore struct {
	CommittedAt time.Time `json:"committed_at"`
	OperatorID  string    `json:"operator_id"`
	// RestoredSeconds is the media duration of the published file.
	RestoredSeconds float64 `json:"restored_seconds"`
	// OriginalSeconds is what the media covered before the restore: the
	// recording's span of a chapter, otherwise the replaced media's duration;
	// 0 when unknown.
	OriginalSeconds float64 `json:"original_seconds,omitempty"`
}

type Options struct {
	PlaybackID      string
	DurationSeconds float64
	ViewerToken     string
	Origin          string
	FFprobe         string
	// Gaps are the spans of the asset without recorded media, in seconds from
	// its start; a seek into one lands at the media after it.
	Gaps []Gap
}

// Gap is a span of an asset's timeline that the recording has no media for.
type Gap struct {
	StartSeconds, EndSeconds float64
}

type viewer struct {
	client  *http.Client
	base    *url.URL
	opts    Options
	session string
}

// SelectEndpoint keeps an explicit edge within the normal routing response.
func SelectEndpoint(resolution *sharedpb.ViewerEndpointResponse, edge string) (*sharedpb.ViewerEndpoint, error) {
	primary := resolution.GetPrimary()
	if primary.GetNodeId() == "" {
		return nil, errors.New("viewer resolution returned no serving edge")
	}
	if edge == "" || primary.GetNodeId() == edge {
		return primary, nil
	}
	for _, candidate := range resolution.GetFallbacks() {
		if candidate.GetNodeId() == edge {
			return candidate, nil
		}
	}
	return nil, fmt.Errorf("edge %q was not offered by viewer routing", edge)
}

// Run checks the selected edge's metadata and both advertised media outputs.
func Run(ctx context.Context, endpoint *sharedpb.ViewerEndpoint, opts Options) []Step {
	base, err := parsePlaybackURL(endpoint.GetBaseUrl())
	if err != nil {
		return []Step{failed("stream info", err)}
	}
	v := viewer{base: base, opts: opts, session: mist.ViewerSessionID(endpoint.GetUrl())}
	v.client = &http.Client{Timeout: requestTimeout, CheckRedirect: v.checkRedirect}
	defer v.client.CloseIdleConnections()
	steps := []Step{v.inspectStream(ctx)}
	steps = append(steps, v.inspectHLS(ctx, endpoint.GetOutputs()["HLS"].GetUrl())...)
	steps = append(steps, v.inspectMP4(ctx, endpoint.GetOutputs()["MP4"].GetUrl())...)
	return steps
}

func parsePlaybackURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || (u.Scheme != "https" && u.Scheme != "http") {
		return nil, errors.New("edge did not advertise a valid HTTP playback URL")
	}
	return u, nil
}

func sameOrigin(left, right *url.URL) bool {
	return left.Scheme == right.Scheme && strings.EqualFold(left.Host, right.Host) && right.User == nil
}

func (v viewer) checkRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 5 || !sameOrigin(v.base, req.URL) {
		return errors.New("redirect leaves the selected edge or repeats")
	}
	v.applyViewerCredential(req.URL)
	return nil
}

func (v viewer) applyViewerCredential(u *url.URL) {
	q := u.Query()
	if v.session != "" && q.Get(mist.ViewerSessionParam) == "" {
		q.Set(mist.ViewerSessionParam, v.session)
	}
	if v.opts.ViewerToken != "" {
		q.Set(mist.ViewerJWTParam, v.opts.ViewerToken)
	}
	u.RawQuery = q.Encode()
}

func (v viewer) request(ctx context.Context, method string, target *url.URL, byteRange string) (*http.Response, error) {
	if !sameOrigin(v.base, target) {
		return nil, errors.New("media URL leaves the selected edge")
	}
	u := *target
	v.applyViewerCredential(&u)
	req, err := http.NewRequestWithContext(ctx, method, u.String(), nil)
	if err != nil {
		return nil, errors.New("invalid playback request")
	}
	req.Header.Set("Accept-Encoding", "identity")
	if v.opts.Origin != "" {
		req.Header.Set("Origin", v.opts.Origin)
	}
	if byteRange != "" {
		req.Header.Set("Range", byteRange)
	}
	resp, err := v.client.Do(req)
	if err != nil {
		// url.Error includes the full URL and its viewer credential.
		var transportErr *url.Error
		if errors.As(err, &transportErr) && transportErr.Timeout() {
			return nil, errors.New("edge request timed out")
		}
		return nil, errors.New("edge request failed or redirected outside the selected edge")
	}
	return resp, nil
}

func (v viewer) fetch(ctx context.Context, target *url.URL, limit int64) ([]byte, *url.URL, error) {
	resp, err := v.request(ctx, http.MethodGet, target, "")
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, nil, fmt.Errorf("edge returned HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, nil, errors.New("edge response ended before it could be read")
	}
	if int64(len(body)) > limit {
		return nil, nil, errors.New("edge response exceeded the probe byte limit")
	}
	return body, resp.Request.URL, nil
}

// streamInfoWait bounds how long stream info may report an error or no
// sources: a stored video's input starts on its first request and the edge
// answers that the stream is booting until it loaded the index, the way a
// player keeps polling until then. streamInfoRetry spaces those requests.
var (
	streamInfoWait  = 30 * time.Second
	streamInfoRetry = time.Second
)

func (v viewer) inspectStream(ctx context.Context) Step {
	target := *v.base
	target.Path = strings.TrimRight(target.Path, "/") + "/json_" + v.opts.PlaybackID + ".js"
	target.RawPath = ""
	deadline := time.Now().Add(streamInfoWait)
	for {
		body, _, err := v.fetch(ctx, &target, playlistMaxBytes)
		if err != nil {
			return failed("stream info", err)
		}
		var info struct {
			Error  string            `json:"error"`
			Source []json.RawMessage `json:"source"`
		}
		if json.Unmarshal(body, &info) != nil {
			return failed("stream info", errors.New("edge returned invalid stream info JSON"))
		}
		if info.Error == "" && len(info.Source) > 0 {
			return Step{Name: "stream info", Detail: fmt.Sprintf("%d advertised sources", len(info.Source))}
		}
		if !time.Now().Add(streamInfoRetry).Before(deadline) {
			reason := "no media sources"
			if info.Error != "" {
				reason = info.Error
			}
			return failed("stream info", fmt.Errorf("edge reported %q after %s", reason, streamInfoWait))
		}
		select {
		case <-ctx.Done():
			return failed("stream info", ctx.Err())
		case <-time.After(streamInfoRetry):
		}
	}
}

func failed(name string, err error) Step {
	return Step{Name: name, Error: err.Error()}
}

func durationMismatch(got, expected, tolerance float64) error {
	if expected <= 0 {
		return errors.New("no catalog duration to verify the start, middle, and end")
	}
	if math.Abs(got-expected) > tolerance {
		return fmt.Errorf("served duration %.2fs differs from the catalog duration %.2fs", got, expected)
	}
	return nil
}
