package control

import (
	"context"
	"testing"
	"time"

	"frameworks/api_sidecar/internal/updater"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"google.golang.org/grpc"
)

// stubMistProof makes the package check answer with state for the request it
// is asked for, and records each request.
func stubMistProof(t *testing.T, state string) chan string {
	t.Helper()
	asked := make(chan string, 8)
	previous := proveInstalledMist
	proveInstalledMist = func(_ context.Context, requestID string) *ipcpb.MistPackageProof {
		asked <- requestID
		return &ipcpb.MistPackageProof{State: state, RequestId: requestID, FilesChecked: 3}
	}
	t.Cleanup(func() { proveInstalledMist = previous })
	return asked
}

// A Mist component that installed carries the check of the installed package
// with its attempt ID; another component, or a Mist failure, carries none.
func TestMistUpdateResultCarriesThePackageProofOfItsAttempt(t *testing.T) {
	resetUpdateAttempts(t)
	asked := stubMistProof(t, updater.MistProofVerified)
	previousApply := applyUpdateComponent
	t.Cleanup(func() { applyUpdateComponent = previousApply })
	for name, mistSucceeds := range map[string]bool{"installed": true, "failed": false} {
		t.Run(name, func(t *testing.T) {
			applyUpdateComponent = func(_ context.Context, component *ipcpb.DesiredComponent) updater.Result {
				if component.GetComponent() == "mist" {
					return updater.Result{Success: mistSucceeds, Detail: "mist"}
				}
				return updater.Result{Success: true}
			}
			attempt := "attempt-" + name
			var sent []*ipcpb.ControlMessage
			handleDesiredStateUpdate(t.Context(), logging.NewLogger(), attempt, &ipcpb.DesiredStateUpdate{
				NodeId: "node-1", TargetRelease: "v9.9.9",
				Components: []*ipcpb.DesiredComponent{
					{Component: "caddy", Version: "v3"},
					{Component: "mist", Version: "v9.9.9"},
				},
			}, func(msg *ipcpb.ControlMessage) error {
				sent = append(sent, msg)
				return nil
			})
			if len(sent) != 1 {
				t.Fatalf("sent %d messages, want one result", len(sent))
			}
			for _, component := range sent[0].GetUpdateApplyResult().GetComponents() {
				proof := component.GetMistPackageProof()
				switch {
				case component.GetComponent() == "mist" && mistSucceeds:
					if proof.GetState() != updater.MistProofVerified || proof.GetRequestId() != attempt {
						t.Errorf("Mist result proof %+v, want the check of %s", proof, attempt)
					}
				case proof != nil:
					t.Errorf("%s result carries proof %+v, want none", component.GetComponent(), proof)
				}
			}
			select {
			case got := <-asked:
				if !mistSucceeds || got != attempt {
					t.Errorf("checked for %q, Mist succeeded %t", got, mistSucceeds)
				}
			default:
				if mistSucceeds {
					t.Error("the installed Mist was not checked")
				}
			}
		})
	}
}

// Foghorn's request is answered with a check that names it.
func TestMistPackageProofRequestChecksTheInstalledMist(t *testing.T) {
	asked := stubMistProof(t, updater.MistProofVerified)
	handleMistPackageProofRequest(logging.NewLogger(), "request-1")
	select {
	case got := <-asked:
		if got != "request-1" {
			t.Errorf("checked for %q, want request-1", got)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no check after the request")
	}
}

func TestEveryRegistrationReportsTheUpdateChecks(t *testing.T) {
	lis := listenLoopback(t)
	foghorn := &registeringFoghorn{registered: make(chan *ipcpb.Register, 4)}
	server := grpc.NewServer()
	ipcpb.RegisterHelmsmanControlServer(server, foghorn)
	go func() { _ = server.Serve(lis) }()
	runControlDialer(t, []string{lis.Addr().String()}, lis.Addr().String())
	t.Cleanup(server.Stop)

	for _, connection := range []string{"first connection", "reconnect"} {
		select {
		case register := <-foghorn.registered:
			if !register.GetMistPackageProof() {
				t.Errorf("%s: Register does not report mist_package_proof", connection)
			}
			if !register.GetLocalWarmupCheck() {
				t.Errorf("%s: Register does not report local_warmup_check", connection)
			}
		case <-time.After(30 * time.Second):
			t.Fatalf("%s: no Register", connection)
		}
	}
}
