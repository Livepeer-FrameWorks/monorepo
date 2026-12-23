package resources

import (
	"context"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// KnowledgeSource represents a curated documentation source.
type KnowledgeSource struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Index       string `json:"index"`
	Sitemap     string `json:"sitemap,omitempty"`
}

// KnowledgeSources represents the list of curated knowledge sources.
type KnowledgeSources struct {
	Sources []KnowledgeSource `json:"sources"`
}

// RegisterKnowledgeResources registers knowledge-related MCP resources. docsURL
// reads the deployment's documentation URL.
func RegisterKnowledgeResources(server *mcp.Server, docsURL func() string) {
	server.AddResource(&mcp.Resource{
		URI:         "knowledge://sources",
		Name:        "Knowledge Sources",
		Description: "Curated list of video streaming documentation sites. Use these sitemaps/indexes to find relevant guides on codecs, encoding, protocols, and troubleshooting.",
		MIMEType:    "application/json",
	}, func(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		var docs string
		if docsURL != nil {
			docs = docsURL()
		}
		return handleKnowledgeSources(docs)
	})
}

// handleKnowledgeSources leaves the FrameWorks docs out when docsURL is empty.
func handleKnowledgeSources(docsURL string) (*mcp.ReadResourceResult, error) {
	sources := KnowledgeSources{
		Sources: []KnowledgeSource{
			{
				Name:        "MistServer Docs",
				Description: "MistServer configuration, protocols, and API reference. Covers stream triggers, push targets, and media container formats.",
				Index:       "https://docs.mistserver.org/",
				Sitemap:     "https://mistserver.org/sitemap.xml",
			},
			{
				Name:        "FFmpeg Wiki",
				Description: "Encoding guides for H.264, HEVC, VP9, AV1. Hardware acceleration, bitrate control, and codec-specific tuning.",
				Index:       "https://trac.ffmpeg.org/wiki/TitleIndex",
			},
			{
				Name:        "OBS Wiki",
				Description: "OBS Studio setup, streaming configuration, encoder settings, and troubleshooting guides.",
				Index:       "https://obsproject.com/wiki/",
			},
			{
				Name:        "SRT Alliance",
				Description: "SRT protocol specification, configuration, and latency tuning.",
				Index:       "https://www.srtalliance.org/",
			},
			{
				Name:        "HLS Specification",
				Description: "HTTP Live Streaming (RFC 8216), playlist formats, and segment encoding.",
				Index:       "https://datatracker.ietf.org/doc/html/rfc8216",
			},
			{
				Name:        "nginx-rtmp",
				Description: "nginx-rtmp-module configuration, directives, and live streaming setup.",
				Index:       "https://github.com/arut/nginx-rtmp-module/wiki",
			},
			{
				Name:        "Ecosystem",
				Description: "Livepeer network, WebRTC standards, DASH specification, and related streaming tools.",
				Index:       "https://docs.livepeer.org/",
			},
		},
	}

	if docsURL = strings.TrimRight(strings.TrimSpace(docsURL), "/"); docsURL != "" {
		sources.Sources = append([]KnowledgeSource{{
			Name:        "FrameWorks Docs",
			Description: "Platform documentation for streamers, operators, and selfhosted setups. Covers ingest protocols, playback, API reference, and cluster deployment.",
			Index:       docsURL + "/",
			Sitemap:     docsURL + "/sitemap-index.xml",
		}}, sources.Sources...)
	}

	return marshalResourceResult("knowledge://sources", sources)
}
