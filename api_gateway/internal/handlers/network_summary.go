package handlers

import (
	"context"
	"net/http"

	"frameworks/api_gateway/internal/demo"
	"frameworks/api_gateway/internal/middleware"
	"frameworks/api_gateway/internal/publicnetwork"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/gin-gonic/gin"
)

// NetworkSummaryReader assembles the public summary for a window.
type NetworkSummaryReader interface {
	Summary(ctx context.Context, window string) (*publicnetwork.Summary, error)
}

// NetworkSummaryHandler serves GET /v1/network/summary: platform-wide counters
// of the public-topology clusters, aggregated across tenants.
type NetworkSummaryHandler struct {
	Summaries NetworkSummaryReader
	Logger    logging.Logger
}

func (h *NetworkSummaryHandler) Get(c *gin.Context) {
	window := c.DefaultQuery("window", publicnetwork.Windows[0])
	if !publicnetwork.ValidWindow(window) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "window must be one of 24h, 7d, 30d, 90d"})
		return
	}
	// Demo responses vary by header as well as URL, so shared caches must not
	// keep them.
	if middleware.IsDemoMode(c.Request.Context()) {
		c.Header("Cache-Control", "no-store")
		c.JSON(http.StatusOK, demo.GeneratePublicNetworkSummary(window))
		return
	}
	summary, err := h.Summaries.Summary(c.Request.Context(), window)
	if err != nil {
		if h.Logger != nil {
			h.Logger.WithError(err).WithField("window", window).Warn("Public network summary unavailable")
		}
		c.Header("Cache-Control", "no-store")
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "network summary temporarily unavailable"})
		return
	}
	c.Header("Cache-Control", "public, max-age=30, stale-while-revalidate=30")
	c.JSON(http.StatusOK, summary)
}
