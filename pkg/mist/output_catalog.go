package mist

import (
	"context"
	"errors"
	"net/url"
	"path"
	"strings"
)

// FetchPlaybackOutputsContext reads enabled connectors and their method URLs.
// Metrics alone omit connectors such as MP4 that have only method-level URLs.
// The caller serializes this with other authenticated calls on the client.
func (c *Client) FetchPlaybackOutputsContext(ctx context.Context, reported map[string]any) (map[string]any, error) {
	outputs, _, err := c.FetchOutputsAndIndexRulesContext(ctx, reported)
	return outputs, err
}

// FetchOutputsAndIndexRulesContext is FetchPlaybackOutputsContext that also
// returns the index rules of Mist's inputs, which the same call reads. The
// rules are nil only when that call fails.
func (c *Client) FetchOutputsAndIndexRulesContext(ctx context.Context, reported map[string]any) (map[string]any, map[string]IndexRule, error) {
	inventory, err := c.makeAPIRequestContext(ctx, map[string]any{"capabilities": true, "config_backup": true})
	if err != nil {
		return nil, nil, err
	}
	outputs, err := PlaybackOutputCatalog(reported, inventory)
	return outputs, IndexRules(inventory), err
}

// PlaybackOutputCatalog retains observed listeners and adds declared methods
// only for enabled HTTP-dependent connectors with an observed HTTP listener.
func PlaybackOutputCatalog(reported, inventory map[string]any) (map[string]any, error) {
	enabled, connectors, err := parsePlaybackInventory(inventory)
	if err != nil {
		return nil, err
	}
	owners := make(map[string]string, len(connectors))
	for name, raw := range connectors {
		owners[strings.ToLower(name)] = strings.ToLower(name)
		connector, valid := raw.(map[string]any)
		if !valid {
			continue
		}
		methods, declared := connector["methods"].([]any)
		if !declared {
			continue
		}
		for _, rawMethod := range methods {
			method, valid := rawMethod.(map[string]any)
			if !valid {
				continue
			}
			if label, named := method["hrn"].(string); named && label != "" {
				owners[strings.ToLower(label)] = strings.ToLower(name)
			}
		}
	}
	catalog := make(map[string]any, len(reported))
	for name, value := range reported {
		if strings.EqualFold(name, nativeMatroskaOutput) {
			continue
		}
		if owner, known := owners[strings.ToLower(name)]; known && !enabled[owner] {
			continue
		}
		catalog[name] = value
	}

	httpBase, _ := playbackHTTPBase(catalog, enabled)
	if httpBase == nil {
		return catalog, nil
	}

	for name, raw := range connectors {
		if !enabled[strings.ToLower(name)] {
			continue
		}
		connector, valid := raw.(map[string]any)
		if !valid {
			continue
		}
		dependency, dependent := connector["deps"].(string)
		if !dependent || (!strings.EqualFold(dependency, "HTTP") && !strings.EqualFold(dependency, "HTTPS")) {
			continue
		}
		// Mist's EBML listener URL is its WebM url_rel; a request path matching
		// its "/$.mkv" url_match is served with the Matroska doctype instead.
		if strings.EqualFold(name, "EBML") && declaresURLMatch(connector, "/$.mkv") {
			if endpoint := playbackMethodURL(httpBase, "/$.mkv", "http"); endpoint != "" {
				catalog[nativeMatroskaOutput] = endpoint
			}
		}
		if hasReportedListener(catalog, name) {
			continue
		}
		methods, declared := connector["methods"].([]any)
		if !declared {
			continue
		}
		for _, rawMethod := range methods {
			method, valid := rawMethod.(map[string]any)
			if !valid || method["enabled"] == false || method["disabled"] == true {
				continue
			}
			label, named := method["hrn"].(string)
			relative, located := method["url_rel"].(string)
			handler, handled := method["handler"].(string)
			if !named || !located || !handled || strings.EqualFold(label, nativeMatroskaOutput) {
				continue
			}
			endpoint := playbackMethodURL(httpBase, relative, handler)
			if strings.TrimSpace(label) == "" || endpoint == "" {
				continue
			}
			if previous, exists := catalog[label]; exists && previous != endpoint {
				return nil, errors.New("mist playback inventory contains conflicting method URLs")
			}
			catalog[label] = endpoint
		}
	}
	return catalog, nil
}

// parsePlaybackInventory reads the enabled connector names (lowercase) and
// the connector capabilities from a Mist {capabilities, config_backup} reply.
func parsePlaybackInventory(inventory map[string]any) (map[string]bool, map[string]any, error) {
	backup, backupOK := inventory["config_backup"].(map[string]any)
	config, configOK := backup["config"].(map[string]any)
	protocols, ok := config["protocols"].([]any)
	capabilities, capabilitiesOK := inventory["capabilities"].(map[string]any)
	connectors, capsOK := capabilities["connectors"].(map[string]any)
	if !backupOK || !configOK || !ok || !capabilitiesOK || !capsOK {
		return nil, nil, errors.New("mist playback inventory lacks configured protocols or connector capabilities")
	}
	enabled := make(map[string]bool, len(protocols))
	for _, raw := range protocols {
		p, valid := raw.(map[string]any)
		if !valid {
			continue
		}
		name, named := p["connector"].(string)
		if named && name != "" && p["enabled"] != false && p["disabled"] != true {
			enabled[strings.ToLower(name)] = true
		}
	}
	return enabled, connectors, nil
}

// playbackHTTPBase returns the listener template of the enabled HTTPS or
// HTTP connector, HTTPS first, when it is an http(s) URL ending in "/$.html",
// and the connector's name.
func playbackHTTPBase(listeners map[string]any, enabled map[string]bool) (*url.URL, string) {
	for _, name := range []string{"HTTPS", "HTTP"} {
		if !enabled[strings.ToLower(name)] {
			continue
		}
		raw := ingestTemplate(listeners, name)
		u := parseIngestTemplate(raw)
		if u == nil || (u.Scheme != "http" && u.Scheme != "https") || u.RawQuery != "" || u.ForceQuery || !strings.HasSuffix(u.EscapedPath(), "/$.html") {
			continue
		}
		return u, name
	}
	return nil, ""
}

func declaresURLMatch(connector map[string]any, pattern string) bool {
	matches, listed := connector["url_match"].([]any)
	if !listed {
		return false
	}
	for _, match := range matches {
		if match == pattern {
			return true
		}
	}
	return false
}

func playbackMethodURL(base *url.URL, relative, handler string) string {
	if handler != "http" && handler != "ws" {
		return ""
	}
	u, err := url.Parse(relative)
	if err != nil || !strings.HasPrefix(relative, "/") || u.IsAbs() || u.Host != "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Opaque != "" || strings.Count(u.Path, "$") != 1 || path.Clean(u.Path) != strings.TrimSuffix(u.Path, "/") {
		return ""
	}
	out := *base
	rawPath := strings.TrimSuffix(base.EscapedPath(), "/$.html") + u.EscapedPath()
	out.Path, err = url.PathUnescape(rawPath)
	if err != nil {
		return ""
	}
	out.RawPath = rawPath
	if handler == "ws" {
		if out.Scheme == "https" {
			out.Scheme = "wss"
		} else {
			out.Scheme = "ws"
		}
	}
	return out.String()
}
