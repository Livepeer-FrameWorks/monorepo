package erasure

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/erasure/erasureserver"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	erasurepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/erasure"

	"google.golang.org/protobuf/encoding/protojson"
)

const httpAnswerLimit = 1 << 20

// HTTPClient calls EraseTenantData of a service without a gRPC listener.
type HTTPClient struct {
	url, serviceToken string
	client            *http.Client
}

// HTTPConfig configures an HTTPClient.
type HTTPConfig struct {
	BaseURL      string
	ServiceToken string
	Timeout      time.Duration
	// AllowInsecure admits a plain http address.
	AllowInsecure bool
	CACertFile    string
	// ServerName is the identity expected in the internal certificate.
	ServerName string
}

// NewHTTPClient checks the address and prepares the client.
func NewHTTPClient(config HTTPConfig) (*HTTPClient, error) {
	base, err := url.Parse(config.BaseURL)
	if err != nil || base.Host == "" || base.User != nil || (base.Scheme != "https" && (!config.AllowInsecure || base.Scheme != "http")) {
		return nil, errors.New("erasure client needs an https address")
	}
	if config.ServiceToken == "" || config.Timeout <= 0 {
		return nil, errors.New("erasure client needs a service token and a timeout")
	}
	transport := &http.Transport{TLSHandshakeTimeout: 10 * time.Second, IdleConnTimeout: 90 * time.Second}
	if base.Scheme == "https" && config.CACertFile != "" {
		if transport.TLSClientConfig, err = grpcutil.HTTPClientTLSConfig(grpcutil.ClientTLSConfig{CACertFile: config.CACertFile, DefaultServerName: config.ServerName}); err != nil {
			return nil, fmt.Errorf("configure erasure client TLS: %w", err)
		}
	}
	return &HTTPClient{
		url: strings.TrimRight(config.BaseURL, "/") + erasureserver.HTTPPath, serviceToken: config.ServiceToken,
		client: &http.Client{Timeout: config.Timeout, Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	}, nil
}

// Blockers returns none: such a service names no reason against an erasure.
func (c *HTTPClient) Blockers(context.Context, string) ([]*erasurepb.ErasureBlocker, error) {
	return nil, nil
}

// EraseTenantData erases a bounded part of the account's data in the service.
// It must be repeated, with resume_at of the last response, until the response
// is done.
func (c *HTTPClient) EraseTenantData(ctx context.Context, requestID, tenantID, resumeAt string) (*erasurepb.EraseTenantDataResponse, error) {
	body, err := protojson.Marshal(&erasurepb.EraseTenantDataRequest{RequestId: requestID, TenantId: tenantID, ResumeAt: resumeAt})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.serviceToken)
	req.Header.Set("Content-Type", "application/json")
	response, err := c.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	answer, err := io.ReadAll(io.LimitReader(response.Body, httpAnswerLimit))
	if err != nil {
		return nil, err
	}
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d: %s", response.StatusCode, strings.TrimSpace(string(answer[:min(len(answer), 512)])))
	}
	out := &erasurepb.EraseTenantDataResponse{}
	return out, protojson.Unmarshal(answer, out)
}
