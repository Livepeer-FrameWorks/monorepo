package resolvers

import (
	"errors"
	"fmt"

	"frameworks/api_gateway/graph/model"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	sharedpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/shared"
)

// deprecatedMewsWebM is the MediaViewerProtocol value for WebM over
// WebSocket. Mist's EBML output has no WebSocket mode, so no node serves it.
const deprecatedMewsWebM = "MEWS_WEBM"

var errViewerProtocolUnavailable = errors.New("requested viewer protocol is not available")

// viewerProtocolRequirement maps a MediaViewerProtocol value to the canonical
// format id Foghorn places by. SRT is the srt:// pull ("srt_pull"); the
// registry id "srt" is the SubRip file.
func viewerProtocolRequirement(requested string) (string, error) {
	if requested == "" {
		return "", nil
	}
	if requested == deprecatedMewsWebM {
		return "", errViewerProtocolUnavailable
	}
	format, ok := mist.FormatForGraphQLValue(requested)
	if !ok {
		return "", fmt.Errorf("unsupported viewer protocol")
	}
	return string(format.ID), nil
}

func viewerDemoForProtocol(response *sharedpb.ViewerEndpointResponse, protocol string) (*sharedpb.ViewerEndpointResponse, error) {
	if protocol == "" {
		return response, nil
	}
	var matches []*sharedpb.ViewerEndpoint
	for _, endpoint := range append([]*sharedpb.ViewerEndpoint{response.Primary}, response.Fallbacks...) {
		if endpoint == nil {
			continue
		}
		for key, output := range endpoint.Outputs {
			if format, ok := mist.FormatForOutputKey(key); ok && output != nil && string(format.ID) == protocol {
				endpoint.Protocol, endpoint.Url = protocol, output.Url
				endpoint.Outputs = map[string]*sharedpb.OutputEndpoint{key: output}
				matches = append(matches, endpoint)
				break
			}
		}
	}
	if len(matches) == 0 {
		return nil, fmt.Errorf("requested viewer protocol is unavailable in demo")
	}
	response.Primary, response.Fallbacks = matches[0], matches[1:]
	return response, nil
}

// ViewerEndpointFormats describes every output of an endpoint whose key names
// a registry format, in registry order. Keys that name no format (PLAYER_JS,
// keys of a newer Foghorn) are left out.
func ViewerEndpointFormats(endpoint *sharedpb.ViewerEndpoint) []*model.ViewerEndpointFormat {
	if endpoint == nil {
		return []*model.ViewerEndpointFormat{}
	}
	out := []*model.ViewerEndpointFormat{}
	for _, format := range mist.Formats() {
		output := endpoint.GetOutputs()[format.OutputKey]
		if output == nil || output.GetUrl() == "" {
			continue
		}
		entry := &model.ViewerEndpointFormat{
			OutputKey: format.OutputKey,
			Protocol:  model.MediaViewerProtocol(format.GraphQLValues[0]),
			Format:    string(format.ID),
			URL:       output.GetUrl(),
			Transport: playbackFormatTransport(format.Transport),
			Kind:      playbackFormatKind(format.Kind),
		}
		if format.MIME != "" {
			mime := format.MIME
			entry.MimeType = &mime
		}
		out = append(out, entry)
	}
	return out
}

func playbackFormatTransport(transport mist.Transport) model.PlaybackFormatTransport {
	switch transport {
	case mist.TransportWebSocket:
		return model.PlaybackFormatTransportWebsocket
	case mist.TransportWebRTC:
		return model.PlaybackFormatTransportWebrtc
	case mist.TransportDirect:
		return model.PlaybackFormatTransportDirect
	default:
		return model.PlaybackFormatTransportHTTP
	}
}

func playbackFormatKind(kind mist.FormatKind) model.PlaybackFormatKind {
	switch kind {
	case mist.KindSubtitle:
		return model.PlaybackFormatKindSubtitle
	case mist.KindMetadata:
		return model.PlaybackFormatKindMetadata
	case mist.KindImage:
		return model.PlaybackFormatKindImage
	case mist.KindPage:
		return model.PlaybackFormatKindPage
	default:
		return model.PlaybackFormatKindMedia
	}
}
