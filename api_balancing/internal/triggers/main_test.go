package triggers

import (
	"context"
	"os"
	"testing"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// Handler tests build reports from nodes whose clusters they do not entitle.
// They attribute every report; report_attribution_test.go restores the gate.
func TestMain(m *testing.M) {
	attributeNodeReport = func(*Processor, context.Context, *ipcpb.MistTrigger, string, string, string, reportScope, string) error {
		return nil
	}
	os.Exit(m.Run())
}
