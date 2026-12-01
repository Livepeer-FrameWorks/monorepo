package control

import (
	"testing"

	"frameworks/api_balancing/internal/state"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	mediaauthoritypb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/media_authority"
)

type dvrSourceStream struct {
	ipcpb.HelmsmanControl_ConnectServer
	sent []*ipcpb.ControlMessage
}

func (s *dvrSourceStream) Send(message *ipcpb.ControlMessage) error {
	s.sent = append(s.sent, message)
	return nil
}

func TestDVRSourceRequestAnswersOnlyTheWriter(t *testing.T) {
	const runtime, source = "live+show", "dtsc://10.1.2.3:4200/live+show"
	for name, test := range map[string]struct {
		node, runtime, writer, sourceNode, owner, want string
		missing                                        bool
	}{
		"same owner":         {node: "storage", runtime: runtime, writer: "storage", sourceNode: "source", owner: "owner", want: source},
		"previous source":    {node: "storage", runtime: "live+previous", writer: "storage", sourceNode: "source", owner: "owner", want: "dtsc://10.1.2.3:4200/live+previous"},
		"different owner":    {node: "storage", runtime: runtime, writer: "storage", sourceNode: "source", owner: "other"},
		"unknown owner":      {node: "storage", runtime: runtime, writer: "storage", sourceNode: "source"},
		"another node":       {node: "intruder", runtime: runtime, writer: "storage", sourceNode: "source", owner: "owner"},
		"another source":     {node: "storage", runtime: "live+private", writer: "storage", sourceNode: "source", owner: "owner"},
		"no stored source":   {node: "storage", runtime: runtime, writer: "storage", owner: "owner"},
		"ended or not found": {node: "storage", runtime: runtime, owner: "owner", missing: true},
	} {
		t.Run(name, func(t *testing.T) {
			sm := state.ResetDefaultManagerForTests()
			t.Cleanup(sm.Shutdown)
			sm.SetNodeConnectionInfo(t.Context(), "source", "http://10.1.2.3:8080", "", "source-cluster", nil)
			sm.SetNodeInfo("source", "http://10.1.2.3:8080", true, nil, nil, "", "", map[string]any{"DTSC": "dtsc://HOST:4200/$"})
			for _, node := range []string{"storage", "intruder"} {
				sm.SetNodeConnectionInfo(t.Context(), node, "", "", "dest-cluster", nil)
			}
			t.Cleanup(SetupTestRelayAddresses(func(tenantID string) *mediaauthoritypb.TenantAuthority {
				if tenantID != "tenant" {
					return nil
				}
				return &mediaauthoritypb.TenantAuthority{EffectiveClusterGrants: []*mediaauthoritypb.TenantClusterGrant{
					relayTestGrant("source-cluster", test.owner, "tenant_private", ""),
					relayTestGrant("dest-cluster", "owner", "tenant_private", ""),
				}}
			}, nil))
			previous := db
			database, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			db = database
			t.Cleanup(func() { db = previous; database.Close() })
			rows := sqlmock.NewRows([]string{"tenant_id", "node_id", "source_node_id", "source_runtime_name", "previous_source_runtime_name"})
			if !test.missing {
				rows.AddRow("tenant", test.writer, test.sourceNode, runtime, "live+previous")
			}
			mock.ExpectQuery("GetRecordingSource").WithArgs("recording").WillReturnRows(rows)

			stream := &dvrSourceStream{}
			processDVRSourceRequest(&ipcpb.DVRSourceRequest{RequestId: "request", SourceRuntimeName: test.runtime, DvrHash: "recording"},
				test.node, stream, logging.NewLogger())
			if len(stream.sent) != 1 || stream.sent[0].GetDvrSourceResponse().GetRequestId() != "request" {
				t.Fatalf("answers = %v, want one for the request", stream.sent)
			}
			answer := stream.sent[0].GetDvrSourceResponse()
			if answer.GetSourceUrl() != test.want {
				t.Errorf("source = %q, want %q", answer.GetSourceUrl(), test.want)
			}
			if valid := answer.GetValidSeconds(); (valid > 0) != (test.want != "") || valid > int64(relayDecisionLifetime.Seconds()) {
				t.Errorf("answer is valid for %d s", valid)
			}
		})
	}
}
