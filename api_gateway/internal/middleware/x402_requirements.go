package middleware

import (
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// x402UnavailableMessage is the public 402 message when Purser withholds
// payment requirements without a public reason code. Purser's own text names
// configuration and wallet state, so it stays in logs and metrics.
const x402UnavailableMessage = "x402 payments are temporarily unavailable"

var x402RequirementsWithheld = promauto.NewCounterVec(prometheus.CounterOpts{
	Namespace: "bridge",
	Subsystem: "x402",
	Name:      "requirements_withheld_total",
	Help:      "402 responses sent without x402 payment requirements because Purser withheld them, by surface.",
}, []string{"surface"})

// applyX402RequirementsRefusal fills a 402 response for requirements Purser
// refused. A refusal with an error code is a public reason, such as
// BILLING_PROFILE_REQUIRED with the fields to complete, and is passed through.
// Any other refusal is presented as x402UnavailableMessage, and its detail is
// logged and counted.
func applyX402RequirementsRefusal(response map[string]any, requirements *purserpb.PaymentRequirements, surface, tenantID string, logger logging.Logger) {
	if requirements.GetErrorCode() != "" {
		response["message"] = requirements.GetError()
		response["code"] = requirements.GetErrorCode()
		if len(requirements.GetRequiredFields()) > 0 {
			response["required_fields"] = requirements.GetRequiredFields()
		}
		return
	}
	response["message"] = x402UnavailableMessage
	x402RequirementsWithheld.WithLabelValues(surface).Inc()
	if logger == nil {
		logger = logging.NewLoggerWithService("bridge")
	}
	logger.WithFields(logging.Fields{
		"tenant_id": tenantID,
		"surface":   surface,
		"reason":    requirements.GetError(),
	}).Warn("x402 payment requirements withheld")
}
