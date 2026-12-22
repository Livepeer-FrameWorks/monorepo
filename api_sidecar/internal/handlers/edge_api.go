package handlers

import (
	"net/http"
	"strings"
	"time"

	"frameworks/api_sidecar/internal/config"
	"frameworks/api_sidecar/internal/control"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/pullsource"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/version"

	"github.com/gin-gonic/gin"
)

const (
	edgeAPIContextUserID   = "edge_user_id"
	edgeAPIContextTenantID = "edge_tenant_id"
)

var edgeAPIStartTime = time.Now()

// HandleEdgeStatus returns node operational state.
func HandleEdgeStatus(c *gin.Context) {
	mode := config.GetOperationalMode()
	c.JSON(http.StatusOK, gin.H{
		"node_id":          control.GetNodeID(),
		"operational_mode": modeToString(mode),
		"tenant_id":        config.GetTenantID(),
		"uptime_seconds":   int(time.Since(edgeAPIStartTime).Seconds()),
		"version":          version.Version,
		"git_commit":       version.GitCommit,
		"capacity":         localNodeCapacity(),
	})
}

// HandleEdgeHealth returns health status of the local services.
func HandleEdgeHealth(c *gin.Context) {
	pm := prometheusMonitor
	if pm == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "monitor not initialized"})
		return
	}

	pm.mutex.RLock()
	healthy := pm.isHealthy
	lastSeen := pm.lastSeen
	pm.mutex.RUnlock()

	c.JSON(http.StatusOK, gin.H{
		"healthy":        healthy,
		"last_seen":      lastSeen,
		"node_id":        control.GetNodeID(),
		"mist_reachable": healthy,
	})
}

// HandleEdgeStreams returns active streams with viewer counts and bandwidth.
func HandleEdgeStreams(c *gin.Context) {
	listEdgeStreams(c, func(source string) string { return source })
}

func listEdgeStreams(c *gin.Context, showSource func(string) string) {
	pm := prometheusMonitor
	if pm == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "monitor not initialized"})
		return
	}
	runtime := pm.currentNodeRuntime()
	if runtime == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "MistServer node unavailable"})
		return
	}
	ctx, cancel := runtime.requestContext(c.Request.Context())
	defer cancel()
	runtime.clientMu.Lock()
	apiResponse, err := runtime.client.GetActiveStreamsContext(ctx)
	runtime.clientMu.Unlock()
	if !pm.nodeRuntimeCurrent(runtime) {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "MistServer node changed during request"})
		return
	}
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "failed to query MistServer", "detail": err.Error()})
		return
	}

	activeStreams, _ := apiResponse["active_streams"].(map[string]interface{})
	streams := make([]gin.H, 0, len(activeStreams))
	for streamName, data := range activeStreams {
		info, ok := data.(map[string]interface{})
		if !ok {
			continue
		}
		entry := gin.H{
			"name": streamName,
		}
		if v, ok := info["viewers"].(float64); ok {
			entry["viewers"] = int(v)
		}
		if v, ok := info["clients"].(float64); ok {
			entry["clients"] = int(v)
		}
		if v, ok := info["upbytes"].(float64); ok {
			entry["up_bytes"] = uint64(v)
		}
		if v, ok := info["downbytes"].(float64); ok {
			entry["down_bytes"] = uint64(v)
		}
		if v, ok := info["inputs"].(float64); ok {
			entry["inputs"] = int(v)
		}
		if v, ok := info["outputs"].(float64); ok {
			entry["outputs"] = int(v)
		}
		if v, ok := info["source"].(string); ok && v != "" {
			entry["source"] = showSource(v)
		}
		streams = append(streams, entry)
	}

	c.JSON(http.StatusOK, gin.H{
		"node_id": runtime.nodeID,
		"count":   len(streams),
		"streams": streams,
	})
}

// RegisterManagementMistRoutes adds the read-only Mist views to Helmsman's
// loopback management listener. GET /mist/streams is what `frameworks edge
// diagnose` and `edge doctor` list streams with, since Mist's own API needs a
// login the CLI does not hold.
//
// The route needs no token, so it shows a stream's source as scheme and host
// only: the rest can hold the credentials of a pull source or this node's
// source-lookup capability.
func RegisterManagementMistRoutes(router gin.IRoutes) {
	router.GET("/mist/streams", func(c *gin.Context) { listEdgeStreams(c, pullsource.Redact) })
}

// HandleEdgeStreamDetail returns detailed info for a single stream.
func HandleEdgeStreamDetail(c *gin.Context) {
	streamName := c.Param("stream_name")
	if streamName == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "stream_name required"})
		return
	}

	pm := prometheusMonitor
	if pm == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "monitor not initialized"})
		return
	}
	runtime := pm.currentNodeRuntime()
	if runtime == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "MistServer node unavailable"})
		return
	}
	ctx, cancel := runtime.requestContext(c.Request.Context())
	defer cancel()
	runtime.clientMu.Lock()
	info, err := runtime.client.GetStreamInfoContext(ctx, streamName)
	runtime.clientMu.Unlock()
	if !pm.nodeRuntimeCurrent(runtime) {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "MistServer node changed during request"})
		return
	}
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "failed to query stream", "detail": err.Error()})
		return
	}

	c.JSON(http.StatusOK, info)
}

// HandleEdgeClients returns active client connections.
func HandleEdgeClients(c *gin.Context) {
	pm := prometheusMonitor
	if pm == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "monitor not initialized"})
		return
	}
	runtime := pm.currentNodeRuntime()
	if runtime == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "MistServer node unavailable"})
		return
	}
	ctx, cancel := runtime.requestContext(c.Request.Context())
	defer cancel()
	runtime.clientMu.Lock()
	clientData, err := runtime.client.GetClientsContext(ctx)
	runtime.clientMu.Unlock()
	if !pm.nodeRuntimeCurrent(runtime) {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "MistServer node changed during request"})
		return
	}
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "failed to query clients", "detail": err.Error()})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"node_id": runtime.nodeID,
		"clients": clientData,
	})
}

// HandleEdgeMetrics returns a bandwidth and resource snapshot from the last poll.
func HandleEdgeMetrics(c *gin.Context) {
	pm := prometheusMonitor
	if pm == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "monitor not initialized"})
		return
	}
	runtime := pm.currentNodeRuntime()
	if runtime == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "MistServer node unavailable"})
		return
	}

	pm.mutex.RLock()
	jsonData := pm.lastJSONData
	bwUp := pm.lastBwUp
	bwDown := pm.lastBwDown
	lastPoll := pm.lastPollTime
	pm.mutex.RUnlock()
	if !pm.nodeRuntimeCurrent(runtime) {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "MistServer node changed during request"})
		return
	}

	result := gin.H{
		"node_id":        runtime.nodeID,
		"last_poll":      lastPoll,
		"bandwidth_up":   bwUp,
		"bandwidth_down": bwDown,
	}

	if jsonData != nil {
		if totals, ok := jsonData["totals"].(map[string]interface{}); ok {
			if cpu, ok := totals["cpu"].(float64); ok {
				result["cpu_percent"] = cpu
			}
			if mem, ok := totals["mem"].(float64); ok {
				result["mem_bytes"] = uint64(mem)
			}
			if viewers, ok := totals["viewers"].(float64); ok {
				result["total_viewers"] = int(viewers)
			}
		}
	}

	c.JSON(http.StatusOK, result)
}

// EdgeAPIAuthMiddleware validates a bearer token (JWT or API token) for the Edge API.
// Helmsman forwards the token to Foghorn for validation; results are cached with TTL.
func EdgeAPIAuthMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		auth := c.GetHeader("Authorization")
		if auth == "" {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "authorization required"})
			return
		}

		token := strings.TrimPrefix(auth, "Bearer ")
		if token == auth {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "bearer token required"})
			return
		}

		resp, err := control.ValidateEdgeToken(c.Request.Context(), token)
		if err != nil {
			c.AbortWithStatusJSON(http.StatusBadGateway, gin.H{"error": "token validation unavailable"})
			return
		}
		if !resp.Valid {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "invalid token"})
			return
		}

		c.Set(edgeAPIContextUserID, resp.UserId)
		c.Set(edgeAPIContextTenantID, resp.TenantId)
		c.Next()
	}
}

func localNodeCapacity() gin.H {
	budget, applied := config.CurrentCapacityState()
	if budget == nil {
		return nil
	}
	return gin.H{
		"node_id":                      control.GetNodeID(),
		"egress_budget_bytes_per_sec":  budget.GetEgressBudgetBytesPerSec(),
		"ingress_budget_bytes_per_sec": budget.GetIngressBudgetBytesPerSec(),
		"egress_source":                strings.TrimPrefix(budget.GetEgressSource().String(), "BANDWIDTH_BUDGET_SOURCE_"),
		"ingress_source":               strings.TrimPrefix(budget.GetIngressSource().String(), "BANDWIDTH_BUDGET_SOURCE_"),
		"revision":                     budget.GetRevision(),
		"applied_revision":             applied,
	}
}

// HandleGetNodeCapacity exposes the seed/application state on the loopback management listener.
func HandleGetNodeCapacity(c *gin.Context) {
	result := localNodeCapacity()
	if result == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "node capacity has not been seeded"})
		return
	}
	c.JSON(http.StatusOK, result)
}
