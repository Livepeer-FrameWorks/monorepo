package handlers

import (
	"net/url"
	"strings"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	sharedpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/shared"
)

// A prepared primary URL can replace a catalog entry only for its own format.
// Otherwise a missing MP4 output could redirect to HLS or an HTML player page.
func resolvedViewerProtocolURL(endpoint *sharedpb.ViewerEndpoint, protocol string) string {
	if endpoint == nil {
		return ""
	}
	// Placement admits MKV through the EBML listener, whose URL is WebM, so only
	// the catalog's native Matroska output can answer an explicit MKV request.
	if protocol == "mkv" || protocol == "matroska" {
		raw := endpoint.GetOutputs()["MKV"].GetUrl()
		u, err := url.Parse(raw)
		if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") || !strings.HasSuffix(u.Path, ".mkv") {
			return ""
		}
		return raw
	}
	if raw := findProtocolURL(endpoint.Outputs, protocol); raw != "" {
		return raw
	}
	requested := mist.PlaybackProtocol(protocol)
	if requested != "" {
		for name, output := range endpoint.Outputs {
			if output != nil && mist.PlaybackProtocol(name) == requested {
				return output.GetUrl()
			}
		}
	}
	if strings.EqualFold(endpoint.GetProtocol(), protocol) || requested != "" && mist.PlaybackProtocol(endpoint.GetProtocol()) == requested {
		return endpoint.GetUrl()
	}
	return ""
}
