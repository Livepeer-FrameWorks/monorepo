package mist

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

const (
	MetricsConfigValue = "metrics"
	MetricsPath        = "/metrics"
	MetricsJSONPath    = "/metrics.json"
)

// ErrMistAmbiguous marks an API error where the request MAY have been accepted
// by Mist despite the error — a transport, response-read, or decode failure that
// happened AFTER the request could have reached Mist. Callers of NON-idempotent
// commands (notably push_start) must NOT blindly retry on this: a second attempt
// could create a duplicate. An HTTP non-200 from Mist is NOT ambiguous — Mist
// answered and rejected, so the command was not accepted.
var ErrMistAmbiguous = errors.New("mist API result ambiguous: request may have been accepted")

// ErrMistLogin marks a CheckLogin error where Mist answered and its answer does
// not show that the login works. Trying again does not change that.
var ErrMistLogin = errors.New("MistServer does not accept the configured login")

// Client handles interactions with MistServer API
type Client struct {
	BaseURL    string
	Username   string
	Password   string
	login      func() (username, password string)
	httpClient *http.Client
	Logger     logging.Logger

	// authMu guards the login state below, so callers can share a client.
	authMu sync.Mutex
	// authenticated is whether Mist answered the client's first request for a
	// challenge, and the credentials have not been refused since.
	authenticated bool
	// challenge is the last one Mist sent. It stays empty while Mist authorizes
	// the client without a login.
	challenge string
}

// maxCommandSends bounds how often a command is sent while Mist answers it with
// a new challenge. The challenge depends on Mist's date and on the address a
// connection comes from, so it can change between requests.
const maxCommandSends = 3

// PushInfo represents a push entry from push_list
type PushInfo struct {
	ID         int                    `json:"id"`
	StreamName string                 `json:"stream_name"`
	TargetURI  string                 `json:"target_uri"`
	ActualURI  string                 `json:"actual_uri"`
	Logs       []string               `json:"logs"`
	Status     map[string]interface{} `json:"status"`
	Params     map[string]interface{} `json:"params"`
}

type PushTrackParams struct {
	Video            string   `json:"video"`
	VideoCodecs      []string `json:"video_codecs,omitempty"`
	MaxVideoWidth    int      `json:"max_video_width,omitempty"`
	MaxVideoHeight   int      `json:"max_video_height,omitempty"`
	MaxVideoFPS      int      `json:"max_video_fps,omitempty"`
	MaxVideoBPS      int      `json:"max_video_bps,omitempty"`
	AudioCodecs      []string `json:"audio_codecs,omitempty"`
	MaxAudioBPS      int      `json:"max_audio_bps,omitempty"`
	MaxAudioChannels int      `json:"max_audio_channels,omitempty"`
	MaxAudioRate     int      `json:"max_audio_rate,omitempty"`
}

// StreamInfo represents stream information
type StreamInfo struct {
	Name     string                 `json:"name"`
	Source   string                 `json:"source"`
	Active   bool                   `json:"active"`
	Metadata map[string]interface{} `json:"metadata"`
}

// ClientConfig locates and authenticates a MistServer API.
type ClientConfig struct {
	// BaseURL is the MistServer API base URL, for example http://localhost:4242.
	// An empty BaseURL makes every API call fail.
	BaseURL  string
	Username string
	Password string
	// Login, if set, returns the login for each request, instead of Username
	// and Password. A client that outlives a change of the login needs it.
	Login func() (username, password string)
}

// singleUseTransport opens a connection for every request. net/http sends a GET
// again by itself when a reused connection fails before the response, but Mist
// may have run the command by then.
var singleUseTransport = &http.Transport{DisableKeepAlives: true}

// NewClient creates a MistServer API client for cfg.
func NewClient(logger logging.Logger, cfg ClientConfig) *Client {
	return &Client{
		BaseURL:  cfg.BaseURL,
		Username: cfg.Username,
		Password: cfg.Password,
		login:    cfg.Login,
		httpClient: &http.Client{
			Timeout:   30 * time.Second,
			Transport: singleUseTransport,
			// A followed redirect would pass the query, which holds the command
			// and its login, to another URL in the Referer header.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		Logger: logger,
	}
}

// credentials returns the login for one request. A challenge does not depend on
// it, so a new login can answer the last one.
func (c *Client) credentials() (username, password string) {
	if c.login != nil {
		return c.login()
	}
	return c.Username, c.Password
}

// makeAPIRequest makes an authenticated request to MistServer TCP API
func (c *Client) makeAPIRequest(command map[string]interface{}) (map[string]interface{}, error) {
	return c.makeAPIRequestContext(context.Background(), command)
}

func (c *Client) makeAPIRequestContext(ctx context.Context, command map[string]interface{}) (map[string]interface{}, error) {
	if c.BaseURL == "" {
		return nil, fmt.Errorf("MISTSERVER_URL not configured")
	}

	// Authentication failure is not an ambiguous command result because the
	// command has not been sent. Return a new error rather than wrapping so an
	// ErrMistAmbiguous from the auth handshake does not escape to the caller.
	challenge, authenticated := c.loginState()
	if !authenticated {
		var err error
		if challenge, err = c.requestChallengeContext(ctx); err != nil {
			return nil, errors.New("authentication failed, command not sent: " + err.Error())
		}
		c.setLoginState(challenge, true)
	}

	// Mist authorizes a connection, and every request has its own, so every
	// command carries its own login. Mist checks it before it runs the command.
	for range maxCommandSends {
		result, err := c.callAPIContext(ctx, c.withLogin(command, challenge))
		if err != nil {
			return nil, err
		}
		status, next := authorizeStatus(result)
		switch status {
		case "CHALL": // Mist did not run the command.
		case "NOACC":
			c.setLoginState("", false)
			return nil, errors.New("command not run: no accounts exist on MistServer")
		default:
			return result, nil
		}
		if next == "" || next == challenge {
			c.setLoginState("", false)
			return nil, errors.New("command not run: MistServer refused the credentials")
		}
		challenge = next
		c.setLoginState(challenge, true)
	}
	return nil, errors.New("command not run: MistServer kept changing its challenge")
}

// CheckLogin proves that Mist accepts the client's login, without running a
// command. A Mist that trusts local clients does not check their logins, except
// for a request with X-Real-IP, so these requests have one. Mist has to ask for
// the login first: a Mist that does not ask cannot show that the login works.
func (c *Client) CheckLogin(ctx context.Context) error {
	if c.BaseURL == "" {
		return errors.New("MISTSERVER_URL not configured")
	}
	username, secret := c.credentials()
	challenge := ""
	for range maxCommandSends {
		password := ""
		if challenge != "" {
			password = ControllerPasswordHash(secret, challenge)
		}
		result, err := c.callAPIWithHeader(ctx, map[string]interface{}{
			"authorize": map[string]interface{}{"username": username, "password": password},
		}, http.Header{"X-Real-Ip": {"127.0.0.1"}})
		if err != nil {
			return err
		}
		status, next := authorizeStatus(result)
		switch {
		case status == "OK" && challenge != "":
			return nil
		case status == "OK":
			return fmt.Errorf("%w: it did not ask for one", ErrMistLogin)
		case status == "NOACC":
			return fmt.Errorf("%w: it has no accounts", ErrMistLogin)
		case status != "CHALL":
			return errors.New("MistServer did not answer the login")
		case next == "":
			return fmt.Errorf("%w: it sent no challenge", ErrMistLogin)
		case next == challenge:
			return fmt.Errorf("%w: wrong username or password", ErrMistLogin)
		}
		challenge = next
	}
	return errors.New("MistServer kept changing its challenge")
}

func (c *Client) loginState() (challenge string, authenticated bool) {
	c.authMu.Lock()
	defer c.authMu.Unlock()
	return c.challenge, c.authenticated
}

func (c *Client) setLoginState(challenge string, authenticated bool) {
	c.authMu.Lock()
	defer c.authMu.Unlock()
	c.challenge, c.authenticated = challenge, authenticated
}

// withLogin returns a copy of command that answers challenge, or command itself
// when there is none to answer.
func (c *Client) withLogin(command map[string]interface{}, challenge string) map[string]interface{} {
	if challenge == "" {
		return command
	}
	authorized := make(map[string]interface{}, len(command)+1)
	for name, value := range command {
		authorized[name] = value
	}
	username, password := c.credentials()
	authorized["authorize"] = map[string]interface{}{
		"username": username,
		"password": ControllerPasswordHash(password, challenge),
	}
	return authorized
}

// authorizeStatus returns the login status and the challenge in a response.
func authorizeStatus(response map[string]interface{}) (status, challenge string) {
	login, ok := response["authorize"].(map[string]interface{})
	if !ok {
		return "", ""
	}
	status, _ = login["status"].(string)       //nolint:errcheck // a missing status is empty
	challenge, _ = login["challenge"].(string) //nolint:errcheck // a missing challenge is empty
	return status, challenge
}

// callAPIContext performs a single API call without triggering authentication.
func (c *Client) callAPIContext(ctx context.Context, command map[string]interface{}) (map[string]interface{}, error) {
	return c.callAPIWithHeader(ctx, command, nil)
}

func (c *Client) callAPIWithHeader(ctx context.Context, command map[string]interface{}, header http.Header) (map[string]interface{}, error) {
	base := strings.TrimRight(c.BaseURL, "/")
	commandJSON, err := json.Marshal(command)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal command: %w", err)
	}
	u := fmt.Sprintf("%s/api2?command=%s", base, url.QueryEscape(string(commandJSON)))

	req, err := http.NewRequestWithContext(ctx, "GET", u, nil)
	if err != nil {
		// The error holds the whole URL, with the command and its login.
		return nil, errors.New("failed to create request: MISTSERVER_URL is not a valid URL")
	}
	for name, values := range header {
		req.Header[name] = values
	}

	c.Logger.WithField("operation", mistCommandName(command)).Debug("Calling MistServer API")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		// The request may have reached Mist and been processed before the
		// transport error (e.g. a read timeout). Ambiguous — do not assume it was
		// rejected. Do not wrap net/http's error: url.Error contains the full
		// command query, including a restream destination secret.
		return nil, fmt.Errorf("MistServer transport failed (%T): %w", err, ErrMistAmbiguous)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		// Mist answered and rejected — the command was NOT accepted (not ambiguous).
		if _, copyErr := io.Copy(io.Discard, resp.Body); copyErr != nil {
			c.Logger.WithError(copyErr).Debug("Failed to drain rejected MistServer response")
		}
		return nil, fmt.Errorf("API returned status %d", resp.StatusCode)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		// Mist accepted the request (200) but the response body was lost.
		return nil, fmt.Errorf("failed to read response: %w: %w", err, ErrMistAmbiguous)
	}

	var result map[string]interface{}
	if err := json.Unmarshal(body, &result); err != nil {
		return nil, fmt.Errorf("failed to unmarshal response: %w: %w", err, ErrMistAmbiguous)
	}

	c.Logger.WithFields(logging.Fields{
		"operation":      mistCommandName(command),
		"response_bytes": len(body),
	}).Debug("MistServer API response")

	return result, nil
}

// PushStart starts a new push from source stream to target URI
func (c *Client) PushStart(streamName, targetURI string) error {
	command := map[string]interface{}{
		"push_start": map[string]interface{}{
			"stream": streamName,
			"target": targetURI,
		},
	}

	result, err := c.makeAPIRequest(command)
	if err != nil {
		return fmt.Errorf("push_start failed: %w", err)
	}
	if response, ok := result["push_start"].(map[string]interface{}); ok {
		if message, ok := response["error"].(string); ok && message != "" {
			return fmt.Errorf("push_start rejected: %s", message)
		}
	}

	c.Logger.WithField("stream", streamName).Info("Started MistServer push")

	return nil
}

func (c *Client) PushStartWithParams(streamName, targetURI string, params PushTrackParams) error {
	command := map[string]interface{}{
		"push_start": map[string]interface{}{
			"stream": streamName,
			"target": targetURI,
			"params": params,
		},
	}
	result, err := c.makeAPIRequest(command)
	if err != nil {
		return fmt.Errorf("push_start failed: %w", err)
	}
	if response, ok := result["push_start"].(map[string]interface{}); ok {
		if message, ok := response["error"].(string); ok && message != "" {
			return fmt.Errorf("push_start rejected: %s", message)
		}
	}
	return nil
}

func (c *Client) SupportsPushTrackParams() (bool, error) {
	result, err := c.makeAPIRequest(map[string]interface{}{"push_track_params_v1": true})
	if err != nil {
		return false, err
	}
	supported, ok := result["push_track_params_v1"].(bool)
	if !ok {
		return false, nil
	}
	return supported, nil
}

func mistCommandName(command map[string]interface{}) string {
	if len(command) == 0 {
		return "unknown"
	}
	names := make([]string, 0, len(command))
	for name := range command {
		names = append(names, name)
	}
	sort.Strings(names)
	return names[0]
}

// PushList returns list of currently active pushes
func (c *Client) PushList() ([]PushInfo, error) {
	command := map[string]interface{}{
		"push_list": true,
	}

	response, err := c.makeAPIRequest(command)
	if err != nil {
		return nil, fmt.Errorf("push_list failed: %w", err)
	}

	// Parse push_list response
	pushListRaw, exists := response["push_list"]
	if !exists {
		return []PushInfo{}, nil
	}

	pushes, err := parsePushList(pushListRaw)
	if err != nil {
		return nil, err
	}
	c.Logger.WithField("push_count", len(pushes)).Debug("Retrieved MistServer push list")
	return pushes, nil
}

func parsePushList(pushListRaw interface{}) ([]PushInfo, error) {
	if pushListRaw == nil {
		return []PushInfo{}, nil
	}
	pushListArray, ok := pushListRaw.([]interface{})
	if !ok {
		return nil, fmt.Errorf("unexpected push_list format")
	}
	var pushes []PushInfo
	for _, pushRaw := range pushListArray {
		pushArray, ok := pushRaw.([]interface{})
		if !ok || len(pushArray) < 4 {
			continue // Skip malformed entries
		}

		push := PushInfo{}

		// Parse ID
		if id, ok := pushArray[0].(float64); ok {
			push.ID = int(id)
		}

		// Parse StreamName
		if streamName, ok := pushArray[1].(string); ok {
			push.StreamName = streamName
		}

		// Parse TargetURI
		if targetURI, ok := pushArray[2].(string); ok {
			push.TargetURI = targetURI
		}

		// Parse ActualURI
		if len(pushArray) > 3 {
			if actualURI, ok := pushArray[3].(string); ok {
				push.ActualURI = actualURI
			}
		}

		// Parse Logs (optional)
		if len(pushArray) > 4 {
			if logs, ok := pushArray[4].([]interface{}); ok {
				for _, logRaw := range logs {
					if logStr, ok := logRaw.(string); ok {
						push.Logs = append(push.Logs, logStr)
					}
				}
			}
		}

		// Parse Status (optional)
		if len(pushArray) > 5 {
			if status, ok := pushArray[5].(map[string]interface{}); ok {
				push.Status = status
			}
		}
		if len(pushArray) > 6 {
			if params, ok := pushArray[6].(map[string]interface{}); ok {
				push.Params = params
			}
		}

		pushes = append(pushes, push)
	}

	return pushes, nil
}

// PushStop stops a push by ID
func (c *Client) PushStop(pushID int) error {
	command := map[string]interface{}{
		"push_stop": pushID,
	}

	_, err := c.makeAPIRequest(command)
	if err != nil {
		return fmt.Errorf("push_stop failed: %w", err)
	}

	c.Logger.WithField("push_id", pushID).Info("Stopped MistServer push")
	return nil
}

func (c *Client) PushKill(pushID int) error {
	command := map[string]interface{}{
		"push_kill": pushID,
	}

	_, err := c.makeAPIRequest(command)
	if err != nil {
		return fmt.Errorf("push_kill failed: %w", err)
	}

	c.Logger.WithField("push_id", pushID).Info("Killed MistServer push")
	return nil
}

// GetStreamInfo gets information about a specific stream
func (c *Client) GetStreamInfo(streamName string) (*StreamInfo, error) {
	return c.GetStreamInfoContext(context.Background(), streamName)
}

// GetStreamInfoContext gets information about a specific stream and cancels
// the Mist API request when the caller's node/request lifetime ends.
func (c *Client) GetStreamInfoContext(ctx context.Context, streamName string) (*StreamInfo, error) {
	command := map[string]interface{}{
		"streams": true,
	}

	response, err := c.makeAPIRequestContext(ctx, command)
	if err != nil {
		return nil, fmt.Errorf("streams query failed: %w", err)
	}

	// Parse streams response
	streamsRaw, exists := response["streams"]
	if !exists {
		return nil, fmt.Errorf("stream %s not found", streamName)
	}

	streamsMap, ok := streamsRaw.(map[string]interface{})
	if !ok {
		return nil, fmt.Errorf("unexpected streams format")
	}

	streamRaw, exists := streamsMap[streamName]
	if !exists {
		return nil, fmt.Errorf("stream %s not found", streamName)
	}

	streamMap, ok := streamRaw.(map[string]interface{})
	if !ok {
		return nil, fmt.Errorf("unexpected stream format")
	}

	stream := &StreamInfo{
		Name:     streamName,
		Metadata: streamMap,
	}

	// Parse source
	if source, ok := streamMap["source"].(string); ok {
		stream.Source = source
	}

	// Determine if active (has viewers or is being pushed)
	if viewers, ok := streamMap["curr"]; ok {
		if viewerArray, ok := viewers.([]interface{}); ok && len(viewerArray) > 0 {
			if totalViewers, ok := viewerArray[0].(float64); ok && totalViewers > 0 {
				stream.Active = true
			}
		}
	}

	return stream, nil
}

// FindPushByStream finds a push by stream name
func (c *Client) FindPushByStream(streamName string) (*PushInfo, error) {
	pushes, err := c.PushList()
	if err != nil {
		return nil, err
	}

	for _, push := range pushes {
		if push.StreamName == streamName {
			return &push, nil
		}
	}

	return nil, fmt.Errorf("no push found for stream %s", streamName)
}

// BuildDVRTarget builds the DVR recording target URI
func BuildDVRTarget(storagePath, dvrHash string, config map[string]interface{}) string {
	// Extract config values with defaults
	segmentDuration := 6
	if duration, ok := config["segment_duration"].(int); ok && duration > 0 {
		segmentDuration = duration
	}

	retentionSeconds := 7200 // 2 hours default
	if retention, ok := config["retention_days"].(int); ok && retention > 0 {
		retentionSeconds = retention * 24 * 3600 // Convert days to seconds
	}

	// Build target path with DVR parameters
	// Format: /path/segments/$minute_$segmentCounter.ts?m3u8=../manifest.m3u8&split=6&targetAge=7200&append=1&noendlist=1
	// (push options follow '?', the upstream Mist push-target syntax)
	target := fmt.Sprintf("%s/%s/$minute_$segmentCounter.ts?m3u8=../%s.m3u8&split=%d&targetAge=%d&append=1&noendlist=1",
		storagePath,
		dvrHash,
		dvrHash,
		segmentDuration,
		retentionSeconds,
	)

	return target
}

// requestChallengeContext asks Mist for the challenge that logins must answer.
// It is empty when Mist authorizes this client without a login.
func (c *Client) requestChallengeContext(ctx context.Context) (string, error) {
	username, _ := c.credentials()
	response, err := c.callAPIContext(ctx, map[string]interface{}{
		"authorize": map[string]interface{}{
			"username": username,
			"password": "",
		},
	})
	if err != nil {
		return "", fmt.Errorf("failed to send challenge request: %w", err)
	}
	switch status, challenge := authorizeStatus(response); status {
	case "OK":
		return "", nil
	case "CHALL":
		if challenge == "" {
			return "", errors.New("no challenge in response")
		}
		return challenge, nil
	case "NOACC":
		return "", errors.New("no accounts exist on MistServer")
	case "":
		return "", errors.New("no status in authorize response")
	default:
		return "", fmt.Errorf("unexpected auth status: %s", status)
	}
}

// ControllerPasswordHash returns MistController's challenge response:
// MD5(hex(MD5(password)) + challenge). The controller WebSocket and HTTP API
// deliberately share this authentication primitive.
func ControllerPasswordHash(password, challenge string) string {
	// First MD5: hash the password
	passwordMD5 := md5.Sum([]byte(password))
	passwordMD5Hex := hex.EncodeToString(passwordMD5[:])

	// Second MD5: hash(passwordMD5 + challenge)
	finalMD5 := md5.Sum([]byte(passwordMD5Hex + challenge))
	return hex.EncodeToString(finalMD5[:])
}

// FetchJSON fetches data from MistServer's JSON metrics endpoint.
func (c *Client) FetchJSON(endpoint string) (map[string]interface{}, error) {
	return c.FetchJSONContext(context.Background(), endpoint)
}

// FetchJSONContext is the cancellation-aware form used by monitor runtimes
// that must stop promptly when their Mist node is replaced.
func (c *Client) FetchJSONContext(ctx context.Context, endpoint string) (map[string]interface{}, error) {
	if c.BaseURL == "" {
		return nil, fmt.Errorf("MISTSERVER_URL not configured")
	}

	base := strings.TrimRight(c.BaseURL, "/")
	var path string
	if endpoint == "" {
		path = MetricsJSONPath
	} else if strings.HasPrefix(endpoint, "/") {
		path = endpoint
	} else if strings.HasSuffix(endpoint, ".json") {
		path = "/" + endpoint
	} else {
		path = "/" + endpoint + ".json"
	}
	urlStr := base + path

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, urlStr, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create JSON request: %w", err)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch JSON from %s: %w", urlStr, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d from %s", resp.StatusCode, urlStr)
	}

	var data map[string]interface{}
	decoder := json.NewDecoder(resp.Body)
	if err := decoder.Decode(&data); err != nil {
		return nil, fmt.Errorf("failed to decode JSON: %w", err)
	}
	return data, nil
}

func activeStreamsCommand(streams []string) map[string]interface{} {
	query := map[string]interface{}{
		"longform": true,
		"fields": []string{
			"clients", "viewers", "inputs", "outputs", "tracks",
			"upbytes", "downbytes", "packsent", "packloss", "packretrans",
			"firstms", "lastms", "health", "pid", "buffer_pid", "sourcepids", "tags", "status",
		},
	}
	if len(streams) > 0 {
		query["streams"] = streams
	}
	return map[string]interface{}{"active_streams": query}
}

// GetActiveStreams fetches all active streams using the authenticated API.
func (c *Client) GetActiveStreams() (map[string]interface{}, error) {
	return c.GetActiveStreamsContext(context.Background())
}

// GetActiveStreamsContext is the cancellation-aware form used by Helmsman's
// generation-scoped node runtime.
func (c *Client) GetActiveStreamsContext(ctx context.Context) (map[string]interface{}, error) {
	response, err := c.makeAPIRequestContext(ctx, activeStreamsCommand(nil))
	if err != nil {
		return nil, fmt.Errorf("active_streams query failed: %w", err)
	}

	return response, nil
}

// GetActiveStreamsFiltered fetches the same long-form fields as
// GetActiveStreams, restricted to the supplied Mist stream names.
func (c *Client) GetActiveStreamsFiltered(streams []string) (map[string]interface{}, error) {
	return c.GetActiveStreamsFilteredContext(context.Background(), streams)
}

// GetActiveStreamsFilteredContext is the cancellation-aware form used by
// Helmsman's stream-change accelerator during node replacement.
func (c *Client) GetActiveStreamsFilteredContext(ctx context.Context, streams []string) (map[string]interface{}, error) {
	if len(streams) == 0 {
		return map[string]interface{}{"active_streams": map[string]interface{}{}}, nil
	}

	response, err := c.makeAPIRequestContext(ctx, activeStreamsCommand(streams))
	if err != nil {
		return nil, fmt.Errorf("filtered active_streams query failed: %w", err)
	}

	return response, nil
}

// GetClients fetches client metrics using the API
func (c *Client) GetClients() (map[string]interface{}, error) {
	return c.GetClientsContext(context.Background())
}

// GetClientsContext is the cancellation-aware form used by Helmsman's
// generation-scoped node runtime.
func (c *Client) GetClientsContext(ctx context.Context) (map[string]interface{}, error) {
	command := map[string]interface{}{
		"clients": map[string]interface{}{
			"time": -5,
			// Explicitly request fields including packet stats (pktcount, pktlost, pktretransmit)
			// MistServer only returns these when explicitly requested
			"fields": []string{
				"stream", "protocol", "host", "conntime", "position",
				"down", "up", "downbps", "upbps", "sessid",
				"pktcount", "pktlost", "pktretransmit", "tags",
			},
		},
	}

	response, err := c.makeAPIRequestContext(ctx, command)
	if err != nil {
		return nil, fmt.Errorf("clients query failed: %w", err)
	}

	return response, nil
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// ConfigBackup retrieves a full backup of the current MistServer configuration
func (c *Client) ConfigBackup() (map[string]interface{}, error) {
	command := map[string]interface{}{
		"config_backup": true,
	}
	resp, err := c.makeAPIRequest(command)
	if err != nil {
		return nil, err
	}
	cfg, ok := resp["config_backup"].(map[string]interface{})
	if !ok {
		return nil, fmt.Errorf("unexpected config_backup response format")
	}
	return cfg, nil
}

// ConfigRestore restores the full MistServer configuration in one operation
func (c *Client) ConfigRestore(fullConfig map[string]interface{}) error {
	command := map[string]interface{}{
		"config_restore": fullConfig,
	}
	_, err := c.makeAPIRequest(command)
	return err
}

// UpdateConfig applies partial configuration changes and returns current config
func (c *Client) UpdateConfig(partial map[string]interface{}) (map[string]interface{}, error) {
	command := map[string]interface{}{
		"config": partial,
	}
	resp, err := c.makeAPIRequest(command)
	if err != nil {
		return nil, err
	}
	cfg, ok := resp["config"].(map[string]interface{})
	if !ok {
		return nil, fmt.Errorf("unexpected config response format")
	}
	return cfg, nil
}

// AddProtocols adds outputs (protocols) without modifying others
func (c *Client) AddProtocols(protocols []map[string]interface{}) error {
	if len(protocols) == 0 {
		return nil
	}
	command := map[string]interface{}{
		"addprotocol": protocols,
	}
	_, err := c.makeAPIRequest(command)
	return err
}

// UpdateProtocol updates an existing output from old to new configuration
func (c *Client) UpdateProtocol(oldConfig, newConfig map[string]interface{}) error {
	command := map[string]interface{}{
		"updateprotocol": []interface{}{oldConfig, newConfig},
	}
	_, err := c.makeAPIRequest(command)
	return err
}

// DeleteProtocols removes specific outputs using exact matches
func (c *Client) DeleteProtocols(protocols []map[string]interface{}) error {
	if len(protocols) == 0 {
		return nil
	}
	command := map[string]interface{}{
		"deleteprotocol": protocols,
	}
	_, err := c.makeAPIRequest(command)
	return err
}

// SetTriggers replaces the configured triggers
func (c *Client) SetTriggers(triggers map[string]interface{}) error {
	_, err := c.UpdateConfig(map[string]interface{}{
		"triggers": triggers,
	})
	return err
}

// SetDeviceDiscovery turns Mist's NDI/ONVIF/VISCA camera discovery loop on or
// off. Mist accepts this key only through the camera_config command (the
// generic config command drops it) and stores it as config.device_discovery.
// The response echoes the stored value; a missing or different echo means Mist
// did not apply it.
func (c *Client) SetDeviceDiscovery(enabled bool) error {
	resp, err := c.makeAPIRequest(map[string]interface{}{
		"camera_config": map[string]interface{}{"device_discovery": enabled},
	})
	if err != nil {
		return err
	}
	echo, ok := resp["camera_config"].(map[string]interface{})
	if !ok {
		return fmt.Errorf("camera_config response missing")
	}
	if got, ok := echo["device_discovery"].(bool); !ok || got != enabled {
		return fmt.Errorf("camera_config device_discovery = %v after setting %v", echo["device_discovery"], enabled)
	}
	return nil
}

// SetBandwidthLimit sets Mist's node bandwidth limit in bytes per second
// through the top-level bandwidth command (the generic config command has no
// bandwidth key). Mist keeps its bandwidth exceptions list when only the limit
// is sent, and ignores a limit that is not a JSON integer. The response echoes
// the stored bandwidth object.
func (c *Client) SetBandwidthLimit(bytesPerSec uint64) error {
	resp, err := c.makeAPIRequest(map[string]interface{}{
		"bandwidth": map[string]interface{}{"limit": bytesPerSec},
	})
	if err != nil {
		return err
	}
	echo, ok := resp["bandwidth"].(map[string]interface{})
	if !ok {
		return fmt.Errorf("bandwidth response missing")
	}
	if got, ok := echo["limit"].(float64); !ok || uint64(got) != bytesPerSec {
		return fmt.Errorf("bandwidth limit = %v after setting %d", echo["limit"], bytesPerSec)
	}
	return nil
}

// ExcludeInternalConnections excludes Mist's file/pipe (::) and input (::1)
// sessions while counting real network peers, including LAN viewers.
var ExcludeInternalConnections = []string{"::/127"}

// SetBandwidthExceptions sets Mist's bandwidth exception list through the
// top-level bandwidth command; Mist keeps its limit when only the list is sent.
// The response echoes the stored bandwidth object.
func (c *Client) SetBandwidthExceptions(exceptions []string) error {
	resp, err := c.makeAPIRequest(map[string]interface{}{
		"bandwidth": map[string]interface{}{"exceptions": exceptions},
	})
	if err != nil {
		return err
	}
	echo, ok := resp["bandwidth"].(map[string]interface{})
	if !ok {
		return fmt.Errorf("bandwidth response missing")
	}
	if !BandwidthExceptionsEqual(echo["exceptions"], exceptions) {
		return fmt.Errorf("bandwidth exceptions = %v after setting %q", echo["exceptions"], exceptions)
	}
	return nil
}

// BandwidthExceptionsEqual reports whether a decoded exceptions value from
// Mist holds exactly want, in order.
func BandwidthExceptionsEqual(got interface{}, want []string) bool {
	list, ok := got.([]interface{})
	if !ok || len(list) != len(want) {
		return false
	}
	for i, entry := range list {
		if s, isString := entry.(string); !isString || s != want[i] {
			return false
		}
	}
	return true
}

// AddStreams adds or updates streams without deleting others
func (c *Client) AddStreams(streams map[string]map[string]interface{}) error {
	return c.AddStreamsContext(context.Background(), streams)
}

func (c *Client) AddStreamsContext(ctx context.Context, streams map[string]map[string]interface{}) error {
	if len(streams) == 0 {
		return nil
	}
	// Cast to generic map for JSON
	generic := make(map[string]interface{}, len(streams))
	for k, v := range streams {
		generic[k] = v
	}
	command := map[string]interface{}{
		"addstream": generic,
	}
	_, err := c.makeAPIRequestContext(ctx, command)
	return err
}

// DeleteStream deletes a single stream by name
func (c *Client) DeleteStream(name string) error {
	return c.DeleteStreamContext(context.Background(), name)
}

func (c *Client) DeleteStreamContext(ctx context.Context, name string) error {
	if strings.TrimSpace(name) == "" {
		return nil
	}
	command := map[string]interface{}{
		"deletestream": name,
	}
	_, err := c.makeAPIRequestContext(ctx, command)
	return err
}

// NukeStream clears a running stream instance and its shared-memory state.
func (c *Client) NukeStream(name string) error {
	if strings.TrimSpace(name) == "" {
		return nil
	}
	command := map[string]interface{}{
		"nuke_stream": name,
	}
	_, err := c.makeAPIRequest(command)
	return err
}

// NotifyProcessingCapacityReleased wakes queued live replacements on this node.
// Admission still checks the durable ledger and current memory before starting work.
func (c *Client) NotifyProcessingCapacityReleased(ctx context.Context) error {
	response, err := c.makeAPIRequestContext(ctx, map[string]interface{}{"processing_capacity_released": true})
	if err != nil {
		return err
	}
	if accepted, ok := response["processing_capacity_released"].(bool); !ok || !accepted {
		return fmt.Errorf("mist did not acknowledge the processing capacity wake-up")
	}
	return nil
}

// DeleteStreams deletes multiple streams by name
func (c *Client) DeleteStreams(names []string) error {
	if len(names) == 0 {
		return nil
	}
	command := map[string]interface{}{
		"deletestream": names,
	}
	_, err := c.makeAPIRequest(command)
	return err
}

// Save persists configuration changes to disk immediately
func (c *Client) Save() error {
	return c.SaveContext(context.Background())
}

func (c *Client) SaveContext(ctx context.Context) error {
	command := map[string]interface{}{
		"save": true,
	}
	_, err := c.makeAPIRequestContext(ctx, command)
	return err
}

// StopSessions stops all sessions for a single stream
func (c *Client) StopSessions(streamName string) error {
	if strings.TrimSpace(streamName) == "" {
		return nil
	}
	command := map[string]interface{}{
		"stop_sessions": streamName,
	}
	_, err := c.makeAPIRequest(command)
	return err
}

// StopSessionsMultiple stops all sessions for multiple streams
func (c *Client) StopSessionsMultiple(streamNames []string) error {
	return c.StopSessionsMultipleContext(context.Background(), streamNames)
}

// StopSessionsMultipleContext stops every session of each exactly named
// stream. Mist reads a stop_sessions object as stream name -> connector, an
// empty connector meaning all of them; each element of an array would be read
// as a connector of every stream instead, which stops nothing.
func (c *Client) StopSessionsMultipleContext(ctx context.Context, streamNames []string) error {
	streams := make(map[string]interface{}, len(streamNames))
	for _, name := range streamNames {
		if name = strings.TrimSpace(name); name != "" {
			streams[name] = ""
		}
	}
	if len(streams) == 0 {
		return nil
	}
	_, err := c.makeAPIRequestContext(ctx, map[string]interface{}{"stop_sessions": streams})
	return err
}

// InvalidateSessions tells MistServer to re-run USER_NEW for active sessions
// on the given streams without disconnecting viewers. Used after a playback
// policy or signing-key change so MistServer's per-session decision cache is
// rebuilt against the fresh policy.
//
// Docs: https://docs.mistserver.org/mistserver/integration/api/calls/invalidate_sessions
//
// Single-stream form. Use InvalidateSessionsMultiple for batches.
func (c *Client) InvalidateSessions(streamName string) error {
	if strings.TrimSpace(streamName) == "" {
		return nil
	}
	command := map[string]interface{}{
		"invalidate_sessions": streamName,
	}
	_, err := c.makeAPIRequest(command)
	return err
}

// InvalidateSessionsMultiple is the batch form of InvalidateSessions. Each
// listed stream's active sessions get USER_NEW re-fired; viewers whose tokens
// still pass continue, viewers who no longer satisfy the policy are denied.
// Clients may observe a brief reconnect at the player layer.
func (c *Client) InvalidateSessionsMultiple(streamNames []string) error {
	if len(streamNames) == 0 {
		return nil
	}
	command := map[string]interface{}{
		"invalidate_sessions": streamNames,
	}
	_, err := c.makeAPIRequest(command)
	return err
}
