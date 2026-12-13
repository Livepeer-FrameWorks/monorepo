package electedjob

import (
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// The metric names are written as literals in their options so the alert-rule
// checker can find them; each must still match the name it is registered under.
func TestExporterCollectorsAreKeyedByTheirMetricName(t *testing.T) {
	e := NewExporter(nil, "replica-a", map[string]time.Duration{}, nil)
	for name, c := range e.Collectors() {
		descs := make(chan *prometheus.Desc, 4)
		c.Describe(descs)
		close(descs)
		for d := range descs {
			if !strings.Contains(d.String(), `fqName: "`+name+`"`) {
				t.Errorf("collector keyed %q describes %s", name, d)
			}
		}
	}
}
