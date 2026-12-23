package handlers

import (
	"net/http"
	"path"
	"strings"

	"frameworks/api_sidecar/internal/localauth"

	"github.com/gin-gonic/gin"
)

// mistTriggerRoutes are the handlers the local MistServer's triggers call (the
// handler URLs desiredTriggers writes into Mist's config).
var mistTriggerRoutes = []struct {
	path    string
	handler gin.HandlerFunc
}{
	// Stream routing and validation.
	{"/mist/push_rewrite", HandlePushRewrite},
	{"/mist/play_rewrite", HandlePlayRewrite},
	{"/mist/stream_source", HandleStreamSource},
	{"/mist/stream_process", HandleStreamProcess},

	// Event forwarding.
	{"/mist/push_end", HandlePushEnd},
	{"/mist/push_input_close", HandlePushInputClose},
	{"/mist/push_out_start", HandlePushOutStart},
	{"/mist/recording_end", HandleRecordingEnd},
	{"/mist/stream_buffer", HandleStreamBuffer},
	{"/mist/stream_end", HandleStreamEnd},
	{"/mist/user_new", HandleUserNew},
	{"/mist/user_end", HandleUserEnd},
	{"/mist/live_track_list", HandleLiveTrackList},
	{"/mist/recording_segment", HandleRecordingSegment},

	// Processing billing (transcoding usage).
	{"/mist/livepeer_segment_complete", HandleLivepeerSegmentComplete},
	{"/mist/process_av_segment_complete", HandleProcessAVSegmentComplete},

	{"/mist/thumbnail_updated", HandleThumbnailUpdated},

	{"/mist/process_exit", HandleProcessExit},
	{"/mist/process_replace", HandleProcessReplace},
}

// MistTriggerPath is the path prefix of every route MistServer sends triggers to.
const MistTriggerPath = "/webhooks/mist/"

// RegisterMistTriggerRoutes mounts mistTriggerRoutes for calls that come
// straight from MistServer and know auth's trigger token.
func RegisterMistTriggerRoutes(r gin.IRouter, auth *localauth.Auth) {
	webhooks := r.Group("/webhooks", RequireDirectMistTrigger(auth), auth.RequireTriggerToken())
	for _, route := range mistTriggerRoutes {
		webhooks.POST(route.path, route.handler)
		localauth.CountRoute("/webhooks"+route.path, localauth.ReasonMissing, localauth.ReasonWrong, localauth.ReasonProxied)
	}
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
func RequireDirectMistTrigger(auth *localauth.Auth) gin.HandlerFunc {
	return func(c *gin.Context) {
		for _, header := range mistTriggerProxyHeaders {
			if c.GetHeader(header) != "" {
				incMistWebhook(strings.ToUpper(path.Base(c.FullPath())), "refused_proxied")
				auth.Refuse(c, http.StatusForbidden, localauth.ReasonProxied, "the trigger call came through a reverse proxy")
				return
			}
		}
		c.Next()
	}
}
