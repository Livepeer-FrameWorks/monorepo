package handlers

import (
	"net/http"
	"path"
	"strings"

	"github.com/gin-gonic/gin"
)

// RegisterMistTriggerRoutes mounts the handlers the local MistServer's
// triggers call (the handler URLs desiredTriggers writes into Mist's config).
func RegisterMistTriggerRoutes(r gin.IRouter) {
	webhooks := r.Group("/webhooks", RequireDirectMistTrigger())

	// MistServer Triggers (for stream routing and validation)
	webhooks.POST("/mist/push_rewrite", HandlePushRewrite)
	webhooks.POST("/mist/play_rewrite", HandlePlayRewrite)
	webhooks.POST("/mist/stream_source", HandleStreamSource)
	webhooks.POST("/mist/stream_process", HandleStreamProcess)

	// MistServer Webhooks (for event forwarding)
	webhooks.POST("/mist/push_end", HandlePushEnd)
	webhooks.POST("/mist/push_input_close", HandlePushInputClose)
	webhooks.POST("/mist/push_out_start", HandlePushOutStart)
	webhooks.POST("/mist/recording_end", HandleRecordingEnd)
	webhooks.POST("/mist/stream_buffer", HandleStreamBuffer)
	webhooks.POST("/mist/stream_end", HandleStreamEnd)
	webhooks.POST("/mist/user_new", HandleUserNew)
	webhooks.POST("/mist/conn_play", HandleConnPlay)
	webhooks.POST("/mist/user_end", HandleUserEnd)
	webhooks.POST("/mist/live_track_list", HandleLiveTrackList)
	webhooks.POST("/mist/recording_segment", HandleRecordingSegment)

	// Processing billing triggers (for tracking transcoding usage)
	webhooks.POST("/mist/livepeer_segment_complete", HandleLivepeerSegmentComplete)
	webhooks.POST("/mist/process_av_segment_complete", HandleProcessAVSegmentComplete)

	// Thumbnail triggers
	webhooks.POST("/mist/thumbnail_updated", HandleThumbnailUpdated)

	// Process exit trigger (from MistServer PROCESS_EXIT)
	webhooks.POST("/mist/process_exit", HandleProcessExit)
	webhooks.POST("/mist/process_replace", HandleProcessReplace)
}

// mistTriggerProxyHeaders are the headers a reverse proxy adds to a request it
// forwards. MistServer calls its trigger handlers directly and never sends
// them.
var mistTriggerProxyHeaders = []string{"Forwarded", "X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto", "X-Real-IP", "Via"}

// RequireDirectMistTrigger refuses a trigger request that crossed a reverse
// proxy. Helmsman forwards every trigger to Foghorn as this node's own, so a
// request relayed from a public listener (the edge's Caddy shares Helmsman's
// loopback) must never reach a handler: it would let anyone forge this node's
// stream, session, recording and billing events.
func RequireDirectMistTrigger() gin.HandlerFunc {
	return func(c *gin.Context) {
		for _, header := range mistTriggerProxyHeaders {
			if c.GetHeader(header) != "" {
				incMistWebhook(strings.ToUpper(path.Base(c.FullPath())), "refused_proxied")
				if logger != nil {
					logger.WithField("path", c.Request.URL.Path).Warn("Refused a Mist trigger request that came through a reverse proxy")
				}
				c.AbortWithStatus(http.StatusForbidden)
				return
			}
		}
		c.Next()
	}
}
