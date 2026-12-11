package control

import (
	"testing"
	"time"

	"frameworks/api_sidecar/internal/appconfig/appconfigtest"
)

func TestMain(m *testing.M) {
	// A stopped recording's segment sync outlives the test that stopped it, and many tests stop recordings without
	// ending their manager's goroutines. Its passes would then offer segments on a later test's control stream, so
	// it runs only in the tests that set an interval.
	stoppedRecordingSyncEvery = 24 * time.Hour
	appconfigtest.Main(m)
}
