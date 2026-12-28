package handlers

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	prometheusp "github.com/prometheus/client_model/go"
)

var cryptoRPCDisagreements = promauto.NewCounter(prometheus.CounterOpts{
	Name: "purser_crypto_rpc_disagreements_total", Help: "Crypto RPC reads with distinct answers from endpoints on the same chain",
})

func CryptoDiagnosticCounters() (conflicts, underpayments, overpayments, disagreements uint64) {
	return operatorCounterValue(x402AuthorizationConflicts), operatorCounterValue(x402Underpayments),
		operatorCounterValue(x402Overpayments), operatorCounterValue(cryptoRPCDisagreements)
}

func operatorCounterValue(counter prometheus.Counter) uint64 {
	var sample prometheusp.Metric
	if err := counter.Write(&sample); err != nil {
		return 0
	}
	return uint64(sample.GetCounter().GetValue())
}
