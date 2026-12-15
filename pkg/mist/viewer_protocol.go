package mist

import (
	"errors"
	"net/url"
	"strings"
	"unicode"
)

// ErrUnsupportedViewerProtocol marks a connector that serves no playback
// format placement can evaluate.
var ErrUnsupportedViewerProtocol = errors.New("unsupported viewer connector")

// mistWebSocketSuffix is what Mist appends to a connector's name once a
// session upgrades to a WebSocket (output_http.cpp: capa name + "/WS").
const mistWebSocketSuffix = "/WS"

// Mist's WSRaw connector names its sessions "Raw/WS" rather than "WSRaw/WS"
// (output_wsraw.cpp).
const (
	mistRawWebSocketName = "Raw"
	mistRawConnector     = "WSRaw"
)

// nonPlaybackConnectors are Mist's push-only and ingest connectors. They serve
// no playback format, so a session one of them reports without an INPUT: or
// OUTPUT: prefix is a client reading the stream through a path the platform
// never offers: it counts as a viewer so that policy and admission refuse it,
// instead of passing as a non-viewer that skips both.
var nonPlaybackConnectors = []string{"Forward", "TSRIST", "NDI", "TS", "JSONLine", "JPEGReceiver", "RAW", "SanityCheck"}

// ViewerFormat classifies a Mist viewer session as the playback format it
// plays. The connector Mist reported decides which formats are possible; the
// request path only chooses among the formats of that one connector (EBML
// serves webm and mkv, CMAF serves llhls, dash and mss), so a client-chosen
// URL can never move a session to another connector's format. A path that
// names none of them (a CMAF segment under the shared prefix, a WHEP offer on
// /webrtc/$) is attributed to the connector's first format in registry order.
//
// Mist joins the connectors of one session with commas. HTTP and HTTPS are
// transport companions, and JSON is a metadata companion when a media
// connector is also present; any two different formats fail.
func ViewerFormat(connector, requestURL string) (FormatID, error) {
	if len(connector) > 255 || strings.IndexFunc(connector, unicode.IsControl) >= 0 {
		return "", errors.New("invalid viewer connector")
	}
	paths := requestPathCandidates(requestURL)
	var selected FormatID
	var jsonCompanion []Format
	for part := range strings.SplitSeq(connector, ",") {
		part = strings.TrimSpace(part)
		if strings.EqualFold(part, "HTTP") || strings.EqualFold(part, "HTTPS") {
			continue
		}
		formats := connectorFormats(part)
		if len(formats) == 0 {
			return "", ErrUnsupportedViewerProtocol
		}
		if strings.EqualFold(part, "JSON") {
			jsonCompanion = formats
			continue
		}
		format := chooseConnectorFormat(formats, paths)
		if selected != "" && selected != format {
			return "", errors.New("ambiguous viewer connector")
		}
		selected = format
	}
	if selected == "" && jsonCompanion != nil {
		selected = chooseConnectorFormat(jsonCompanion, paths)
	}
	if selected == "" {
		return "", errors.New("viewer media protocol is unavailable")
	}
	return selected, nil
}

// PlayRewriteFormat classifies a PLAY_REWRITE request, which arrives before
// stream discovery. Mist's HTTP stream-info and player-page requests and the
// ThumbVTT preview connector are not media sessions; they admit as mist_html,
// which still requires an observed HTTP listener, and the eventual media
// connection must independently pass ViewerFormat admission. Every other
// connector classifies exactly as ViewerFormat does.
func PlayRewriteFormat(connector, requestURL string) (FormatID, error) {
	switch strings.ToLower(connector) {
	case "http", "https", "thumbvtt":
		return FormatMistHTML, nil
	}
	return ViewerFormat(connector, requestURL)
}

// connectorFormats returns the registry formats one connector name of a Mist
// session serves. A "/WS" name selects the connector's WebSocket formats and a
// plain name the others; a connector that serves only WebSocket formats
// (WSRaw) can report either name.
func connectorFormats(name string) []Format {
	base, websocket := name, false
	if len(name) > len(mistWebSocketSuffix) && strings.EqualFold(name[len(name)-len(mistWebSocketSuffix):], mistWebSocketSuffix) {
		base, websocket = name[:len(name)-len(mistWebSocketSuffix)], true
		if strings.EqualFold(base, mistRawWebSocketName) {
			base = mistRawConnector
		}
	}
	all := FormatsForConnector(base)
	var matched []Format
	onlyWebSocket := len(all) > 0
	for _, f := range all {
		if (f.Handler == "ws") == websocket {
			matched = append(matched, f)
		}
		onlyWebSocket = onlyWebSocket && f.Handler == "ws"
	}
	if len(matched) == 0 && onlyWebSocket {
		return all
	}
	return matched
}

func chooseConnectorFormat(formats []Format, paths []string) FormatID {
	if len(formats) == 1 {
		return formats[0].ID
	}
	for _, candidate := range paths {
		for _, named := range FormatsForRequestPath(candidate) {
			for _, f := range formats {
				if f.ID == named.ID {
					return f.ID
				}
			}
		}
	}
	return formats[0].ID
}

// requestPathCandidates returns the request paths to match against Mist's
// path templates, longest first. Edges serve Mist under a public path prefix
// (https://edge/view/live+x.mp4), so every "/"-bounded suffix of the path is a
// candidate; a lowercased copy follows for clients that change the case of a
// suffix Mist routes either way. The query never names a format.
func requestPathCandidates(requestURL string) []string {
	requestURL = strings.TrimSpace(requestURL)
	if requestURL == "" {
		return nil
	}
	u, err := url.Parse(requestURL)
	if err != nil || u.Path == "" {
		return nil
	}
	variants := []string{u.Path}
	if lower := strings.ToLower(u.Path); lower != u.Path {
		variants = append(variants, lower)
	}
	var out []string
	for _, p := range variants {
		for rest := p; rest != ""; {
			out = append(out, rest)
			next := strings.IndexByte(rest[1:], '/')
			if next < 0 {
				break
			}
			rest = rest[next+1:]
		}
	}
	return out
}
