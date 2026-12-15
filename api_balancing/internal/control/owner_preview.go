package control

import (
	"net/url"
	"sync/atomic"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	sharedauthority "github.com/Livepeer-FrameWorks/monorepo/pkg/mediaauthority"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	sharedpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/shared"
)

// ownerPreviewTrust is the media authority trust set owner preview tokens are
// verified with. Commodore signs them with its media authority key.
var ownerPreviewTrust atomic.Pointer[sharedauthority.TrustSet]

// SetOwnerPreviewTrust configures the keys owner preview tokens verify with.
// Without it no owner preview is admitted.
func SetOwnerPreviewTrust(trust sharedauthority.TrustSet) {
	if len(trust) == 0 {
		ownerPreviewTrust.Store(nil)
		return
	}
	ownerPreviewTrust.Store(&trust)
}

// OwnerPreviewAdmits reports whether token admits the owner of tenantID to the
// tenant's own streams.
func OwnerPreviewAdmits(token, tenantID string) bool {
	trust := ownerPreviewTrust.Load()
	if token == "" || tenantID == "" || trust == nil {
		return false
	}
	return sharedauthority.VerifyOwnerPreview(token, *trust, tenantID, time.Now()) == nil
}

// UnverifiedPlaybackRefusal refuses a viewer of an unverified account's
// stream unless the request carries the owner's preview token. It returns nil
// for a verified account.
func UnverifiedPlaybackRefusal(accountUnverified bool, tenantID, previewToken string) error {
	if !accountUnverified || OwnerPreviewAdmits(previewToken, tenantID) {
		return nil
	}
	return &PlaybackRefusal{Reason: grpcutil.TenantUnverifiedPlaybackReason, Message: grpcutil.StreamNotPublicMessage}
}

// AppendOwnerPreview stamps an owner preview token on every URL of a resolved
// playback, so the media requests the player makes carry it to USER_NEW.
func AppendOwnerPreview(resp *sharedpb.ViewerEndpointResponse, token string) {
	if resp == nil || token == "" {
		return
	}
	for _, endpoint := range append([]*sharedpb.ViewerEndpoint{resp.GetPrimary()}, resp.GetFallbacks()...) {
		if endpoint == nil {
			continue
		}
		endpoint.Url = withQueryParam(endpoint.GetUrl(), mist.OwnerPreviewParam, token)
		for _, output := range endpoint.GetOutputs() {
			if output != nil {
				output.Url = withQueryParam(output.GetUrl(), mist.OwnerPreviewParam, token)
			}
		}
	}
}

func withQueryParam(rawURL, name, value string) string {
	if rawURL == "" {
		return rawURL
	}
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return rawURL
	}
	if err := mist.SetViewerParams(parsed, url.Values{name: {value}}); err != nil {
		return rawURL
	}
	return parsed.String()
}
