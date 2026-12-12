package grpc

import (
	"context"
	"strings"
	"sync"
	"time"

	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	"github.com/prometheus/client_golang/prometheus"
)

const operationsMetricsRefresh = time.Minute

type operationsMetricsCollector struct {
	server   *FoghornGRPCServer
	mu       sync.Mutex
	nextRead time.Time
	snapshot *foghornpb.DiagnoseOperationsResponse
}

func (s *FoghornGRPCServer) NewOperationsMetricsCollector() prometheus.Collector {
	return &operationsMetricsCollector{server: s}
}

// Every emitted signal gets its own metric and shares the same scope label.
// Scope contains a queue, processing kind, pool or reported node ID.
func (*operationsMetricsCollector) Describe(chan<- *prometheus.Desc) {}

func (c *operationsMetricsCollector) Collect(out chan<- prometheus.Metric) {
	for _, signal := range c.read().GetSignals() {
		if signal.Value == nil {
			continue
		}
		name := signal.GetName()
		kind := prometheus.GaugeValue
		if strings.HasSuffix(name, "_total") {
			kind = prometheus.CounterValue
		}
		desc := prometheus.NewDesc("foghorn_operations_"+name, "Operator health signal "+name, []string{"scope"}, nil)
		out <- prometheus.MustNewConstMetric(desc, kind, signal.GetValue(), signal.GetScope())
	}
}

func (c *operationsMetricsCollector) read() *foghornpb.DiagnoseOperationsResponse {
	c.mu.Lock()
	defer c.mu.Unlock()
	if time.Now().Before(c.nextRead) {
		return c.snapshot
	}
	c.nextRead = time.Now().Add(operationsMetricsRefresh)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	snapshot, err := c.server.OperationsSnapshot(ctx, OperationsMetricWindow, nil)
	if err != nil {
		c.server.logger.WithError(err).Warn("Could not sample operational metrics")
	}
	c.snapshot = snapshot
	return c.snapshot
}
