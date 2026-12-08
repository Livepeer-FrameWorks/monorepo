package updater

import (
	"os"
	"testing"

	"frameworks/api_sidecar/internal/appconfig/appconfigtest"
)

func TestMain(m *testing.M) {
	procRoot, err := os.MkdirTemp("", "helmsman-test-proc-")
	if err != nil {
		panic("updater tests: " + err.Error())
	}
	mistProcRoot = procRoot
	appconfigtest.Main(m, func() { _ = os.RemoveAll(procRoot) })
}
