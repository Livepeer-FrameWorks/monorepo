package relay

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sync"
	"time"

	"frameworks/api_sidecar/internal/control"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/restream"
)

// importHostLifetime is how long Foghorn's admission of a host is reused. Every
// block of an import is a request that can be redirected again.
const importHostLifetime = 15 * time.Second

// sourceNotAllowed is the import's error for a refused source or redirect. It
// names no rule; the log has the cause.
const sourceNotAllowed = "the source is not allowed"

// errSourceUnchecked is a redirect or address Foghorn gave no answer about. The
// next attempt asks again.
var errSourceUnchecked = errors.New("the source could not be checked")

type importAssetKey struct{}

// importHosts asks Foghorn whether an import may read from a host: one it is
// redirected to, or the IP address it connects to.
type importHosts struct {
	ask func(ctx context.Context, assetHash, host string) (bool, error)

	mu       sync.Mutex
	admitted map[string]time.Time
}

// admit is the redirect and address check of the tenant-source client. A
// refused host is an error of the destination policy; only an admission is
// remembered.
func (r *importHosts) admit(ctx context.Context, host string) error {
	assetHash, ok := ctx.Value(importAssetKey{}).(string)
	if !ok || assetHash == "" {
		return fmt.Errorf("%w: the request names no import", errSourceUnchecked)
	}
	key := assetHash + "\x00" + host
	r.mu.Lock()
	until := r.admitted[key]
	r.mu.Unlock()
	if time.Now().Before(until) {
		return nil
	}
	allowed, err := r.ask(ctx, assetHash, host)
	if err != nil {
		return fmt.Errorf("%w: %w", errSourceUnchecked, err)
	}
	if !allowed {
		return &restream.DialBlockedError{Reason: restream.ErrBlockedHost}
	}
	now := time.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.admitted == nil {
		r.admitted = make(map[string]time.Time)
	}
	for other, end := range r.admitted {
		if !now.Before(end) {
			delete(r.admitted, other)
		}
	}
	r.admitted[key] = now.Add(importHostLifetime)
	return nil
}

// askImportHost asks Foghorn over the control stream.
func askImportHost(ctx context.Context, assetHash, host string) (bool, error) {
	id, err := newRequestID()
	if err != nil {
		return false, err
	}
	resp, err := control.RequestRelayResolve(ctx, &ipcpb.RelayResolveRequest{
		RequestId: id, AssetKind: "upload", AssetHash: assetHash, RedirectHost: host,
	})
	if err != nil {
		return false, err
	}
	if resp.GetError() != "" {
		return false, errors.New(resp.GetError())
	}
	return resp.GetState() == ipcpb.AssetState_ASSET_STATE_PLAYABLE, nil
}

// tenantSourceClient sends the requests of one VOD import to its
// tenant-supplied source.
type tenantSourceClient struct {
	base      upstreamClient
	assetHash string
	logger    logging.Logger
}

// Do names the import in the request's context for importHosts and returns
// errors as tenantSourceError, those of the response body included.
func (c tenantSourceClient) Do(req *http.Request) (*http.Response, error) {
	resp, err := c.base.Do(req.WithContext(context.WithValue(req.Context(), importAssetKey{}, c.assetHash)))
	if err != nil {
		return nil, c.failed(req, err)
	}
	resp.Body = &tenantSourceBody{ReadCloser: resp.Body, failed: func(err error) error { return c.failed(req, err) }}
	return resp, nil
}

func (c tenantSourceClient) failed(req *http.Request, err error) error {
	if errors.Is(err, context.Canceled) {
		return err
	}
	// The error of http.Client quotes the URL, whose query can be a credential.
	cause := err
	if urlErr := (*url.Error)(nil); errors.As(err, &urlErr) {
		cause = urlErr.Err
	}
	if c.logger != nil {
		c.logger.WithError(cause).WithFields(logging.Fields{
			"asset_hash": c.assetHash, "host": req.URL.Hostname(),
		}).Warn("relay: reading an import source failed")
	}
	return tenantSourceError{cause: cause}
}

type tenantSourceBody struct {
	io.ReadCloser
	failed func(error) error
}

func (b *tenantSourceBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		err = b.failed(err)
	}
	return n, err
}

// tenantSourceError is a failed read of an import source. Its text can become
// the error message of the import, so it names no address, resolver or URL.
type tenantSourceError struct{ cause error }

func (e tenantSourceError) Error() string { return "import source: " + e.reason() }

func (e tenantSourceError) Unwrap() error { return e.cause }

func (e tenantSourceError) reason() string {
	if errors.Is(e.cause, restream.ErrDialBlocked) {
		return sourceNotAllowed
	}
	for _, known := range []error{errSourceUnchecked, errUpstreamStalled} {
		if errors.Is(e.cause, known) {
			return known.Error()
		}
	}
	return restream.RequestErrorText(e.cause)
}

// refusedTenantSource returns the error text of an import whose source or
// redirect the destination policy or Foghorn refused. Another attempt is
// refused again.
func refusedTenantSource(err error) (string, bool) {
	var source tenantSourceError
	if !errors.As(err, &source) || !errors.Is(source.cause, restream.ErrDialBlocked) {
		return "", false
	}
	return source.reason(), true
}

// clientKey identifies the client that serves an upstream request. Clients of
// one import are equal although each resolution holds its own.
func clientKey(client upstreamClient) string {
	if source, ok := client.(tenantSourceClient); ok {
		return fmt.Sprintf("%p\x00%s", source.base, source.assetHash)
	}
	return fmt.Sprintf("%p", client)
}
