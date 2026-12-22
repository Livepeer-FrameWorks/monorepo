package localauth

import (
	"bytes"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// Bounded reason labels of helmsman_local_auth_refusals_total.
const (
	ReasonMissing = "missing"
	ReasonWrong   = "wrong"
	ReasonProxied = "proxied"
)

var (
	refusalsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: "helmsman",
		Name:      "local_auth_refusals_total",
		Help:      "Requests to a loopback listener refused because the caller did not prove to be a local program that may make them, by route and reason.",
	}, []string{"endpoint", "reason"})
	oldTriggersTotal = promauto.NewCounter(prometheus.CounterOpts{
		Namespace: "helmsman",
		Name:      "local_auth_old_triggers_accepted_total",
		Help:      "Trigger calls accepted without the local token while MistServer was moving to URLs that have it.",
	})
	triggerWindowOpen = promauto.NewGauge(prometheus.GaugeOpts{
		Namespace: "helmsman",
		Name:      "local_auth_old_triggers_accepted",
		Help:      "1 while trigger calls without the local token are accepted, 0 while they are refused.",
	})
)

// CountRoute makes the refusal series of a route exist before its first
// refusal, so that an increase over it includes that one.
func CountRoute(endpoint string, reasons ...string) {
	for _, reason := range reasons {
		refusalsTotal.WithLabelValues(endpoint, reason).Add(0)
	}
}

const refusalLogEvery = time.Minute

// refusalLog allows one line per route and reason every refusalLogEvery.
type refusalLog struct {
	mu   sync.Mutex
	last map[string]time.Time
	// skipped counts the refusals since the last line.
	skipped map[string]int
}

func (l *refusalLog) allow(key string) (skipped int, ok bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.last == nil {
		l.last, l.skipped = map[string]time.Time{}, map[string]int{}
	}
	if last, seen := l.last[key]; seen && time.Since(last) < refusalLogEvery {
		l.skipped[key]++
		return 0, false
	}
	skipped = l.skipped[key]
	l.last[key], l.skipped[key] = time.Now(), 0
	return skipped, true
}

// Refuse ends the request with status. The log line and the metric name the
// registered route and the reason, never anything the caller wrote, and the
// request gets no access log line, which would carry its user agent.
func (a *Auth) Refuse(c *gin.Context, status int, reason, message string) {
	endpoint := c.FullPath()
	refusalsTotal.WithLabelValues(endpoint, reason).Inc()
	middleware.SkipAccessLog(c)
	if skipped, ok := a.refusals.allow(endpoint + " " + reason); ok {
		a.logger.WithFields(logging.Fields{
			"endpoint": endpoint,
			"method":   c.Request.Method,
			"reason":   reason,
			"unlogged": skipped,
		}).Warn("Refused a local request: " + message)
	}
	c.AbortWithStatusJSON(status, gin.H{"error": message})
}

const managementMessage = "this request needs the edge's local secret; a frameworks CLI older than the edge does not send it, so update the CLI and run it as root"

// RequireManagementToken passes a request that carries the management token as
// an Authorization bearer token.
func (a *Auth) RequireManagementToken() gin.HandlerFunc {
	return func(c *gin.Context) {
		token, _ := strings.CutPrefix(c.GetHeader("Authorization"), "Bearer ")
		if a.managementTokenValid(token) {
			c.Next()
			return
		}
		a.Refuse(c, http.StatusUnauthorized, refusalReason(token), managementMessage)
	}
}

// RequireTriggerToken passes a trigger call whose URL has the trigger token,
// and one without it while MistServer may still have URLs without it.
func (a *Auth) RequireTriggerToken() gin.HandlerFunc {
	return func(c *gin.Context) {
		token := c.Query(triggerQueryKey)
		if !a.triggerTokenValid(token) {
			if !a.acceptsOldTriggers() {
				a.Refuse(c, http.StatusForbidden, refusalReason(token), "the trigger call does not have the local token that MistServer's trigger URLs have")
				a.requestRecheck()
				return
			}
			oldTriggersTotal.Inc()
		}
		c.Request.URL.RawQuery = ""
		if c.Request.Body != nil {
			c.Request.Body = &redactedBody{source: c.Request.Body, token: []byte(a.triggerToken)}
		}
		c.Next()
	}
}

func refusalReason(token string) string {
	if token == "" {
		return ReasonMissing
	}
	return ReasonWrong
}

// redactedBody is a trigger payload without the trigger token. A PUSH_END
// payload has the last log lines of the push, and MistServer logs the URL of
// each trigger it calls; Helmsman forwards payloads to Foghorn.
type redactedBody struct {
	source io.ReadCloser
	token  []byte
	body   *bytes.Reader
	err    error
}

func (b *redactedBody) Read(p []byte) (int, error) {
	if b.body == nil {
		var content []byte
		content, b.err = io.ReadAll(b.source)
		b.body = bytes.NewReader(bytes.ReplaceAll(content, b.token, []byte(redacted)))
	}
	n, err := b.body.Read(p)
	if err != nil && b.err != nil {
		err = b.err
	}
	return n, err
}

func (b *redactedBody) Close() error { return b.source.Close() }
