package control

import (
	"errors"
	"testing"
	"time"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"

	"google.golang.org/grpc"
)

// registeringFoghorn passes on every Register it gets and ends the first
// connection after it.
type registeringFoghorn struct {
	ipcpb.UnimplementedHelmsmanControlServer
	registered chan *ipcpb.Register
	ended      bool
}

func (f *registeringFoghorn) Connect(stream ipcpb.HelmsmanControl_ConnectServer) error {
	msg, err := stream.Recv()
	if err != nil {
		return err
	}
	f.registered <- msg.GetRegister()
	if !f.ended {
		f.ended = true
		return errors.New("first connection ends")
	}
	<-stream.Context().Done()
	return nil
}

func TestEveryRegistrationReportsMistRequestLogin(t *testing.T) {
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
			if !register.GetMistRequestLogin() {
				t.Errorf("%s: Register does not report mist_request_login", connection)
			}
		case <-time.After(30 * time.Second):
			t.Fatalf("%s: no Register", connection)
		}
	}
}
