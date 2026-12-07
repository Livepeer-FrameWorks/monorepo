package control

import (
	"context"
	"errors"
	"testing"

	localauthority "frameworks/api_balancing/internal/mediaauthority"

	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
)

// countingManagedReader records how often the local desired set is read and
// which clusters it is filtered for.
type countingManagedReader struct {
	reads    int
	filtered []string
	set      localauthority.ManagedStreamSet
	err      error
}

func (r *countingManagedReader) ReadManagedStreams(context.Context) (localauthority.ManagedStreamRead, error) {
	r.reads++
	return localauthority.ManagedStreamRead{Marked: r.set.Marked}, r.err
}

func (r *countingManagedReader) ManagedStreamsForCluster(_ localauthority.ManagedStreamRead, clusterID string) localauthority.ManagedStreamSet {
	r.filtered = append(r.filtered, clusterID)
	return r.set
}

func withoutCommodore(t *testing.T) {
	t.Helper()
	saved := CommodoreClient
	CommodoreClient = nil
	t.Cleanup(func() { CommodoreClient = saved })
}

// The local set has no cluster argument: one tick reads it once and filters
// it per served cluster.
func TestManagedStreamReconcileReadsLocalSetOncePerTick(t *testing.T) {
	withoutCommodore(t)
	reader := &countingManagedReader{}
	logger, _ := logtest.NewNullLogger()
	reconcileServedClusters(t.Context(), logger, reader, []string{"cluster-a", "cluster-b", "cluster-c"})
	if reader.reads != 1 {
		t.Fatalf("one tick read the local managed-stream set %d times for three clusters, want 1", reader.reads)
	}
	if len(reader.filtered) != 3 {
		t.Fatalf("filtered the set for %v, want each served cluster", reader.filtered)
	}
}

// Each outcome of the read has its own message, and the message says what
// the tick does next.
func TestManagedStreamReconcileLogsWhatTheReadOutcomeMeans(t *testing.T) {
	withoutCommodore(t)
	for name, tc := range map[string]struct {
		reader  *countingManagedReader
		message string
		level   logrus.Level
		next    string
	}{
		"timeout, marked": {
			reader:  &countingManagedReader{err: context.DeadlineExceeded, set: localauthority.ManagedStreamSet{Marked: true}},
			message: "Local managed-stream set was not read in time", level: logrus.WarnLevel, next: "preserving applied state",
		},
		"timeout, unmarked": {
			reader:  &countingManagedReader{err: context.DeadlineExceeded},
			message: "Local managed-stream set was not read in time", level: logrus.WarnLevel, next: "asking Commodore",
		},
		"read error": {
			reader:  &countingManagedReader{err: errors.New("connection refused"), set: localauthority.ManagedStreamSet{Marked: true}},
			message: "Local managed-stream set could not be read", level: logrus.WarnLevel, next: "preserving applied state",
		},
		"unmarked": {
			reader:  &countingManagedReader{},
			message: "Local managed-stream set is not ready; asking Commodore", level: logrus.DebugLevel,
		},
	} {
		t.Run(name, func(t *testing.T) {
			logger, hook := logtest.NewNullLogger()
			logger.SetLevel(logrus.DebugLevel)
			reconcileServedClusters(t.Context(), logger, tc.reader, []string{"cluster-a"})
			var found *logrus.Entry
			for _, entry := range hook.AllEntries() {
				if entry.Message == tc.message {
					found = entry
				}
				if entry.Message == "Local managed-stream authority is unusable; preserving applied state" {
					t.Fatalf("the old message is still logged: %v", entry.Data)
				}
			}
			if found == nil {
				t.Fatalf("no %q among %d entries", tc.message, len(hook.AllEntries()))
			}
			if found.Level != tc.level {
				t.Fatalf("%q logged at %s, want %s", tc.message, found.Level, tc.level)
			}
			if tc.next != "" && found.Data["next"] != tc.next {
				t.Fatalf("%q says next=%v, want %q", tc.message, found.Data["next"], tc.next)
			}
		})
	}
}
