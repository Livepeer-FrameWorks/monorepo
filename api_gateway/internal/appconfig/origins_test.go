package appconfig

import (
	"slices"
	"testing"
)

func TestSessionOriginsLeaveOutTheMarketingWebsite(t *testing.T) {
	const app, site, docs = "https://app.example.com", "https://example.com", "https://docs.example.com"
	all := []string{app, site, docs}
	for name, tc := range map[string]struct {
		marketing, webapp, docsURL string
		want                       []string
	}{
		"own origin":             {site, app, docs, []string{app, docs}},
		"path and default port":  {"https://Example.com:443/home", app, docs, []string{app, docs}},
		"shared with the webapp": {app + "/marketing", app, docs, all},
		"shared with the docs":   {docs, app, docs + "/guide", all},
		"not configured":         {"", app, docs, all},
		"not a URL":              {"example.com", app, docs, all},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := &Bridge{MarketingPublicURL: tc.marketing, WebappPublicURL: tc.webapp, DocsPublicURL: tc.docsURL}
			cfg.AllowedOrigins = slices.Clone(all)
			if got := cfg.SessionOrigins(); !slices.Equal(got, tc.want) {
				t.Fatalf("SessionOrigins() = %v, want %v", got, tc.want)
			}
			if !slices.Equal(cfg.AllowedOrigins, all) {
				t.Fatalf("AllowedOrigins changed to %v", cfg.AllowedOrigins)
			}
		})
	}
}
