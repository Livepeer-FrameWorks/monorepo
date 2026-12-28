package main

import (
	"testing"

	"frameworks/api_consultant/internal/appconfig"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/erasure/erasureserver"
)

func TestOnlyConfiguredProvidersNeedAnOperator(t *testing.T) {
	cfg := &appconfig.Skipper{LLMProvider: "ollama"}
	for _, system := range []string{"language models", "search providers"} {
		got, err := consultantOutsideErasers(cfg)[system](t.Context(), erasureserver.OutsideRequest{})
		if err != nil || !got.NotApplicable || got.NeedsConfirmation {
			t.Errorf("%s without a provider = %+v, %v; want not applicable", system, got, err)
		}
	}
	cfg.LLMProvider, cfg.UtilityLLMProvider, cfg.RerankerProvider, cfg.SearchProvider = "Anthropic", "anthropic", "cohere", "tavily"
	for system, want := range map[string]string{"language models": "requests kept by: anthropic, cohere", "search providers": "searches kept by: tavily"} {
		got, err := consultantOutsideErasers(cfg)[system](t.Context(), erasureserver.OutsideRequest{})
		if err != nil || got.NotApplicable || !got.NeedsConfirmation || len(got.Unconfirmed) != 1 || got.Unconfirmed[0] != want {
			t.Errorf("%s = %+v, %v; want %q for an operator to confirm", system, got, err, want)
		}
	}
}
