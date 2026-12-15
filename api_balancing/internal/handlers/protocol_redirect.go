package handlers

import (
	"frameworks/api_balancing/internal/playbackformat"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	sharedpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/shared"
)

// resolvedViewerProtocolURL is the URL a /play request for one format
// redirects to: that format's advertised output, else the primary when it is
// that format. It never substitutes another format, so "" means 404.
func resolvedViewerProtocolURL(endpoint *sharedpb.ViewerEndpoint, format mist.FormatID) string {
	if endpoint == nil || format == "" {
		return ""
	}
	if output := endpoint.GetOutputs()[playbackformat.OutputKey(format)]; output.GetUrl() != "" {
		return output.GetUrl()
	}
	if primary, ok := playbackformat.FormatForOutputKey(endpoint.GetProtocol()); ok && primary == format {
		return endpoint.GetUrl()
	}
	return ""
}
