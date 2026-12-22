package handlers

import (
	"net/http"

	"frameworks/api_sidecar/internal/localauth"

	"github.com/gin-gonic/gin"
)

// RegisterManagementRoutes adds Helmsman's operator and diagnostic routes to
// its loopback management listener. A route that changes something needs auth's
// management token. A route that only reads does not: it reveals no credential,
// and every frameworks CLI can use it without root.
func RegisterManagementRoutes(r gin.IRouter, auth *localauth.Auth) {
	r.GET("/prometheus/nodes", GetPrometheusNodes)
	// The durable trigger WAL: what awaits Foghorn's ack. See
	// docs/architecture/trigger-durability.md.
	r.GET("/triggers/wal", HandleTriggerWALStatus)
	r.GET("/node/mode", HandleGetNodeMode)
	r.GET("/node/capacity", HandleGetNodeCapacity)
	RegisterManagementMistRoutes(r)

	changes := r.Group("", auth.RequireManagementToken())
	for _, route := range []struct {
		method, path string
		handler      gin.HandlerFunc
	}{
		// Helmsman logs in to MistServer at a node's URL, so whoever sets that
		// URL receives the login.
		{http.MethodPost, "/prometheus/nodes", AddPrometheusNode},
		{http.MethodDelete, "/prometheus/nodes/:node_id", RemovePrometheusNode},
		// Starts the WAL forwarder without waiting for its next tick.
		{http.MethodPost, "/triggers/wal/replay", HandleTriggerWALReplay},
		{http.MethodPost, "/node/mode", HandleSetNodeMode},
	} {
		changes.Handle(route.method, route.path, route.handler)
		localauth.CountRoute(route.path, localauth.ReasonMissing, localauth.ReasonWrong)
	}
}
