package mistdiag

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	fwssh "frameworks/cli/pkg/ssh"
	"frameworks/cli/pkg/system"
)

// mistHTTPBase is Mist's HTTP output on the edge, which serves HLS.
const mistHTTPBase = "http://localhost:8080"

// helmsmanStreamsURL is Helmsman's loopback management route that lists the
// edge's active streams. Mist's own API needs a login the CLI does not hold.
const helmsmanStreamsURL = "http://localhost:18017/mist/streams"

// ActiveStream represents a stream discovered on a MistServer instance.
type ActiveStream struct {
	Name   string
	Source string
	HLSURL string
}

// DiscoverStreams asks the edge's Helmsman for its active streams via the
// runner. Any answer that is not a 200 with a stream list is an error.
func DiscoverStreams(ctx context.Context, runner fwssh.Runner, mode string) ([]ActiveStream, error) {
	apiCmd := fmt.Sprintf(`curl -sS --max-time 10 -w '\n%%{http_code}' '%s'`, helmsmanStreamsURL)

	if mode == "container" || mode == "docker" {
		apiCmd = system.DockerCommand(fmt.Sprintf("exec frameworks-edge sh -c %s", fwssh.ShellQuote(apiCmd)))
	}

	result, err := runner.Run(ctx, apiCmd)
	if err != nil {
		return nil, fmt.Errorf("failed to ask Helmsman for active streams: %w", err)
	}
	if result.ExitCode != 0 {
		return nil, fmt.Errorf("asking Helmsman for active streams exited %d: %s", result.ExitCode, strings.TrimSpace(result.Stderr))
	}
	body, status := splitHTTPStatus(result.Stdout)
	switch status {
	case "200":
	case "404":
		return nil, fmt.Errorf("the edge's Helmsman is too old to list streams (no %s); update the edge", helmsmanStreamsURL)
	default:
		return nil, fmt.Errorf("the edge's Helmsman answered HTTP %s listing streams: %s", status, strings.TrimSpace(body))
	}
	return parseActiveStreams(body)
}

// splitHTTPStatus separates the status code curl's -w appends on the last
// line from the body before it.
func splitHTTPStatus(out string) (body, status string) {
	out = strings.TrimRight(out, "\r\n")
	i := strings.LastIndex(out, "\n")
	if i < 0 {
		return "", strings.TrimSpace(out)
	}
	return out[:i], strings.TrimSpace(out[i+1:])
}

func parseActiveStreams(body string) ([]ActiveStream, error) {
	var resp struct {
		Streams *[]struct {
			Name   string `json:"name"`
			Source string `json:"source"`
		} `json:"streams"`
	}
	if err := json.Unmarshal([]byte(body), &resp); err != nil {
		return nil, fmt.Errorf("failed to parse Helmsman's stream list: %w", err)
	}
	if resp.Streams == nil {
		return nil, errors.New("the edge's Helmsman answered without a stream list")
	}
	streams := make([]ActiveStream, 0, len(*resp.Streams))
	for _, s := range *resp.Streams {
		if s.Name == "" {
			continue
		}
		streams = append(streams, ActiveStream{Name: s.Name, Source: s.Source, HLSURL: StreamHLSURL(s.Name)})
	}
	return streams, nil
}

// StreamHLSURL returns the local HLS manifest URL for a stream.
func StreamHLSURL(streamName string) string {
	safe := strings.ReplaceAll(streamName, "'", "")
	return fmt.Sprintf("%s/hls/%s/index.m3u8", mistHTTPBase, safe)
}
