package main

import (
	"strings"

	"frameworks/api_consultant/internal/appconfig"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/erasure/erasureserver"
)

// consultantOutsideErasers names the providers that received conversations. None
// of them can delete the requests of one account.
func consultantOutsideErasers(cfg *appconfig.Skipper) map[string]erasureserver.OutsideEraser {
	return map[string]erasureserver.OutsideEraser{
		"language models": erasureserver.ConfirmedByOperator("requests kept by", func() []string {
			var used []string
			for _, provider := range []string{cfg.LLMProvider, cfg.EmbeddingProvider, cfg.UtilityLLMProvider, cfg.RerankerProvider} {
				// Ollama runs on the platform's own servers and keeps no requests.
				if provider = strings.ToLower(strings.TrimSpace(provider)); provider != "ollama" {
					used = append(used, provider)
				}
			}
			return used
		}),
		"search providers": erasureserver.ConfirmedByOperator("searches kept by", func() []string {
			return []string{strings.ToLower(strings.TrimSpace(cfg.SearchProvider))}
		}),
	}
}
