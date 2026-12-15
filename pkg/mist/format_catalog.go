package mist

import (
	"context"
	"slices"
	"strings"

	commonpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/common"
)

// PlaybackFormatEntry is one format a node serves.
type PlaybackFormatEntry struct {
	Format FormatID
	// Connector is the Mist connector that serves the format, as Mist names it.
	Connector string
	// URL is a template as Mist reports listeners: "HOST" for the public host
	// and "$" for the stream name. Its scheme is final (ws for ws formats).
	URL string
	// NoLive marks a format Mist serves for VoD only.
	NoLive bool
	// Codecs are the connector's codec combinations; nil means unknown.
	Codecs CodecSets
	// NoBFrames marks a connector that drops video tracks with B-frames.
	NoBFrames bool
}

// PlaybackFormatCatalog lists the formats one node serves, at most one entry
// per format, in registry order.
type PlaybackFormatCatalog []PlaybackFormatEntry

// PlaybackInventory is what one Mist {capabilities, config_backup} call yields.
type PlaybackInventory struct {
	// Outputs is the legacy label→template catalog (PlaybackOutputCatalog).
	Outputs map[string]any
	// Formats is the typed catalog; nil when FormatsErr is set.
	Formats PlaybackFormatCatalog
	// FormatsErr is why the typed catalog could not be built.
	FormatsErr error
	// IndexRules are the index rules of Mist's inputs.
	IndexRules map[string]IndexRule
}

// FetchPlaybackInventoryContext reads Mist's capabilities once and builds both
// the legacy output catalog and the typed format catalog from them. The error
// is the legacy catalog's; the typed catalog's error is in FormatsErr. The
// caller serializes this with other authenticated calls on the client.
func (c *Client) FetchPlaybackInventoryContext(ctx context.Context, reported map[string]any) (PlaybackInventory, error) {
	inventory, err := c.makeAPIRequestContext(ctx, map[string]any{"capabilities": true, "config_backup": true})
	if err != nil {
		return PlaybackInventory{}, err
	}
	outputs, err := PlaybackOutputCatalog(reported, inventory)
	formats, formatsErr := BuildPlaybackFormatCatalog(reported, inventory)
	return PlaybackInventory{Outputs: outputs, Formats: formats, FormatsErr: formatsErr, IndexRules: IndexRules(inventory)}, err
}

// BuildPlaybackFormatCatalog lists the registry formats a Mist node serves,
// from the reported listener templates (the /json "outputs" map) and the
// {capabilities, config_backup} reply. A format is listed when its connector
// is enabled, is neither PUSHONLY nor NODEFAULT, and declares the format:
//   - HTTP formats need an HTTP(S)-dependent connector that routes the
//     format's path (url_rel, url_match, a method url_rel or url_prefix) and
//     an enabled HTTPS or HTTP listener ending in "/$.html" as the base;
//   - ws formats also need a ws method on the format's path;
//   - WebRTC formats need a method of the format's Mist type;
//   - direct formats need a method with the format's handler, the format's
//     path as url_rel and a reported listener of the connector;
//   - mist_html is the HTTP base itself.
//
// Connectors and paths the registry does not know (ThumbVTT, /static/, the
// HTTP connector's player assets) are never listed.
func BuildPlaybackFormatCatalog(reported, inventory map[string]any) (PlaybackFormatCatalog, error) {
	enabled, connectors, err := parsePlaybackInventory(inventory)
	if err != nil {
		return nil, err
	}
	base, baseConnector := playbackHTTPBase(reported, enabled)
	catalog := PlaybackFormatCatalog{}
	for _, f := range formatRegistry {
		if f.ID == FormatMistHTML {
			if base != nil {
				catalog = append(catalog, PlaybackFormatEntry{Format: f.ID, Connector: baseConnector, URL: base.String()})
			}
			continue
		}
		name, capa := lookupConnector(connectors, f.Connector)
		if capa == nil || !enabled[strings.ToLower(name)] || truthy(capa["PUSHONLY"]) || truthy(capa["NODEFAULT"]) {
			continue
		}
		methods := connectorMethods(capa)
		entry := PlaybackFormatEntry{Format: f.ID, Connector: name, Codecs: parseCodecSets(capa["codecs"])}
		for _, m := range methods {
			if truthy(m.raw["nobframes"]) {
				entry.NoBFrames = true
			}
		}
		deps := stringField(capa, "deps")
		if f.Transport == TransportDirect {
			if isHTTPDependency(deps) || stringField(capa, "url_rel") != f.Path || findMethod(methods, func(m connectorMethod) bool { return m.handler == f.Handler }) == nil {
				continue
			}
			template := ingestTemplate(reported, name)
			u := parseIngestTemplate(template)
			if u == nil || !slices.Contains(f.Schemes(), u.Scheme) || strings.Count(template, "$") != 1 {
				continue
			}
			entry.URL = template
			catalog = append(catalog, entry)
			continue
		}
		if base == nil || !isHTTPDependency(deps) || !routesPath(capa, methods, f.Path) {
			continue
		}
		var method *connectorMethod
		switch {
		case f.Transport == TransportWebRTC:
			method = findMethod(methods, func(m connectorMethod) bool { return m.handler == f.Handler && m.mistType == f.MistType })
			if method == nil {
				continue
			}
		case f.Handler == "ws":
			method = findMethod(methods, func(m connectorMethod) bool { return m.handler == "ws" && m.path == f.Path })
			if method == nil {
				continue
			}
		default:
			method = findMethod(methods, func(m connectorMethod) bool { return m.handler == "http" && m.path == f.Path })
		}
		if method != nil {
			entry.NoLive = truthy(method.raw["nolive"])
		}
		entry.URL = playbackMethodURL(base, f.Path, f.Handler)
		if entry.URL == "" {
			continue
		}
		catalog = append(catalog, entry)
	}
	return catalog, nil
}

// Lookup returns the catalog entry of a format.
func (c PlaybackFormatCatalog) Lookup(id FormatID) (PlaybackFormatEntry, bool) {
	for _, entry := range c {
		if entry.Format == id {
			return entry, true
		}
	}
	return PlaybackFormatEntry{}, false
}

// Playable reports whether Mist would play this format for a stream with
// these tracks: a VoD-only format never plays live, unknown tracks (nil) and
// unknown codecs play, and otherwise SelectPlaybackTracks must select a track.
func (e PlaybackFormatEntry) Playable(tracks []PlaybackTrack, live bool) bool {
	if live && e.NoLive {
		return false
	}
	if tracks == nil || e.Codecs == nil {
		return true
	}
	return len(SelectPlaybackTracks(e.Codecs, e.NoBFrames, tracks)) > 0
}

// ResolveURL resolves the entry's template for a public base URL and stream
// name, under the same rules as ResolvePlaybackURL. It returns "" when the
// template cannot be resolved.
func (e PlaybackFormatEntry) ResolveURL(publicBase, streamName string) string {
	f, ok := LookupFormat(e.Format)
	if !ok {
		return ""
	}
	return resolveTemplateURL(e.URL, publicBase, f.Handler, streamName)
}

// Proto converts the catalog for NodeLifecycleUpdate and placement receipts.
func (c PlaybackFormatCatalog) Proto() *commonpb.PlaybackFormatCatalog {
	out := &commonpb.PlaybackFormatCatalog{Formats: make([]*commonpb.PlaybackFormat, 0, len(c))}
	for _, entry := range c {
		format := &commonpb.PlaybackFormat{
			Format:    string(entry.Format),
			Connector: entry.Connector,
			Url:       entry.URL,
			NoLive:    entry.NoLive,
			NoBframes: entry.NoBFrames,
		}
		for _, combination := range entry.Codecs {
			set := &commonpb.PlaybackCodecSet{}
			for _, slot := range combination {
				set.Slots = append(set.Slots, &commonpb.PlaybackCodecSlot{Codecs: append([]string(nil), slot...)})
			}
			format.Codecs = append(format.Codecs, set)
		}
		out.Formats = append(out.Formats, format)
	}
	return out
}

// PlaybackFormatCatalogFromProto converts a received catalog. It reports
// false when the message is absent, which means the sender predates the
// catalog. Entries whose format this registry does not know, and repeats of
// a format, are dropped. An entry without codecs has unknown codecs.
func PlaybackFormatCatalogFromProto(msg *commonpb.PlaybackFormatCatalog) (PlaybackFormatCatalog, bool) {
	if msg == nil {
		return nil, false
	}
	catalog := PlaybackFormatCatalog{}
	seen := make(map[FormatID]bool, len(msg.GetFormats()))
	for _, format := range msg.GetFormats() {
		id := FormatID(format.GetFormat())
		if _, known := LookupFormat(id); !known || seen[id] {
			continue
		}
		seen[id] = true
		entry := PlaybackFormatEntry{
			Format:    id,
			Connector: format.GetConnector(),
			URL:       format.GetUrl(),
			NoLive:    format.GetNoLive(),
			NoBFrames: format.GetNoBframes(),
		}
		for _, set := range format.GetCodecs() {
			combination := make([][]string, 0, len(set.GetSlots()))
			for _, slot := range set.GetSlots() {
				combination = append(combination, append([]string(nil), slot.GetCodecs()...))
			}
			entry.Codecs = append(entry.Codecs, combination)
		}
		catalog = append(catalog, entry)
	}
	slices.SortStableFunc(catalog, func(a, b PlaybackFormatEntry) int {
		return formatsByID[a.Format] - formatsByID[b.Format]
	})
	return catalog, true
}

type connectorMethod struct {
	raw      map[string]any
	handler  string
	mistType string
	// path is the method's url_rel, else the one before it, else the
	// connector's string url_rel, as Mist's json_ source list resolves it.
	path string
}

func connectorMethods(capa map[string]any) []connectorMethod {
	raws, ok := capa["methods"].([]any)
	if !ok {
		return nil
	}
	relative := stringField(capa, "url_rel")
	methods := make([]connectorMethod, 0, len(raws))
	for _, raw := range raws {
		m, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if own, ok := m["url_rel"].(string); ok && strings.Contains(own, "$") {
			relative = own
		}
		if m["enabled"] == false || m["disabled"] == true {
			continue
		}
		methods = append(methods, connectorMethod{raw: m, handler: stringField(m, "handler"), mistType: stringField(m, "type"), path: relative})
	}
	return methods
}

func findMethod(methods []connectorMethod, match func(connectorMethod) bool) *connectorMethod {
	for i := range methods {
		if match(methods[i]) {
			return &methods[i]
		}
	}
	return nil
}

// routesPath reports whether Mist's HTTP router sends a request for path to
// this connector: an exact url_match, url_rel or method url_rel, or a
// url_prefix the path starts with.
func routesPath(capa map[string]any, methods []connectorMethod, path string) bool {
	for _, declared := range stringList(capa["url_rel"]) {
		if declared == path {
			return true
		}
	}
	for _, declared := range stringList(capa["url_match"]) {
		if declared == path {
			return true
		}
	}
	for _, m := range methods {
		if m.path == path {
			return true
		}
	}
	for _, prefix := range stringList(capa["url_prefix"]) {
		if prefix != "" && strings.HasPrefix(path, prefix) {
			return true
		}
	}
	return false
}

func lookupConnector(connectors map[string]any, name string) (string, map[string]any) {
	for key, raw := range connectors {
		if strings.EqualFold(key, name) {
			if capa, ok := raw.(map[string]any); ok {
				return key, capa
			}
			return key, nil
		}
	}
	return "", nil
}

func stringField(m map[string]any, key string) string {
	if value, ok := m[key].(string); ok {
		return value
	}
	return ""
}

func parseCodecSets(raw any) CodecSets {
	combinations, ok := raw.([]any)
	if !ok {
		return nil
	}
	sets := CodecSets{}
	for _, rawCombination := range combinations {
		slots, ok := rawCombination.([]any)
		if !ok {
			continue
		}
		combination := make([][]string, 0, len(slots))
		for _, rawSlot := range slots {
			combination = append(combination, stringList(rawSlot))
		}
		sets = append(sets, combination)
	}
	return sets
}

func stringList(raw any) []string {
	switch value := raw.(type) {
	case string:
		return []string{value}
	case []any:
		out := make([]string, 0, len(value))
		for _, item := range value {
			if text, ok := item.(string); ok {
				out = append(out, text)
			}
		}
		return out
	case []string:
		return value
	}
	return nil
}

func isHTTPDependency(deps string) bool {
	return strings.EqualFold(deps, "HTTP") || strings.EqualFold(deps, "HTTPS")
}

func truthy(raw any) bool {
	switch value := raw.(type) {
	case bool:
		return value
	case float64:
		return value != 0
	case int:
		return value != 0
	case string:
		return value != "" && value != "0" && !strings.EqualFold(value, "false")
	}
	return false
}
