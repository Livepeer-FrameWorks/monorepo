package control

import (
	"context"
	"net/netip"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/noderelay"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// Address decisions in these tests do not use a real resolver.
func init() {
	dvrSourceDTSC = noderelay.NewDTSCWithLookup(func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("10.9.9.9"), netip.MustParseAddr("9.9.9.9")}, nil
	})
}

// dvrSourceFoghorn answers requests like Foghorn, or not at all without answer.
type dvrSourceFoghorn struct {
	ipcpb.HelmsmanControl_ConnectClient
	answer   func(*ipcpb.DVRSourceRequest) *ipcpb.DVRSourceResponse
	requests chan *ipcpb.DVRSourceRequest
}

func (f *dvrSourceFoghorn) Send(message *ipcpb.ControlMessage) error {
	request := message.GetDvrSourceRequest()
	f.requests <- request
	if f.answer != nil {
		response := f.answer(request)
		response.RequestId = request.GetRequestId()
		go handleDVRSourceResponse(response)
	}
	return nil
}

func useDVRSourceFoghorn(t *testing.T) *dvrSourceFoghorn {
	t.Helper()
	foghorn := &dvrSourceFoghorn{requests: make(chan *ipcpb.DVRSourceRequest, 10)}
	previous, previousWait := activeConn.Load(), dvrSourceWait
	activeConn.Store(newStreamConn(foghorn, "storage"))
	dvrSourceWait = 100 * time.Millisecond
	t.Cleanup(func() {
		activeConn.Store(previous)
		dvrSourceWait = previousWait
	})
	return foghorn
}

func expectDVRSource(t *testing.T, stream, want string) {
	t.Helper()
	got, found, err := ResolveDVRSource(t.Context(), stream)
	if !found || got != want || (err == nil) != (want != "") {
		t.Fatalf("source = %q, %v, %v; want %q", got, found, err, want)
	}
}

func TestDVRSourceAsksFoghornEachTime(t *testing.T) {
	const stream, stored, private = "live+asks", "dtsc://10.1.2.3:4200/live+asks", "dtsc://10.1.2.4:4200/live+asks"
	foghorn := useDVRSourceFoghorn(t)
	RegisterDVRSourceOverride(stream, stored, "recording")
	t.Cleanup(func() { ClearDVRSourceOverride(stream) })

	allow := func(seconds int64) func(*ipcpb.DVRSourceRequest) *ipcpb.DVRSourceResponse {
		return func(*ipcpb.DVRSourceRequest) *ipcpb.DVRSourceResponse {
			return &ipcpb.DVRSourceResponse{SourceUrl: private, ValidSeconds: seconds}
		}
	}
	foghorn.answer = allow(60)
	expectDVRSource(t, stream, private)
	if request := <-foghorn.requests; request.GetDvrHash() != "recording" || request.GetSourceRuntimeName() != stream {
		t.Fatalf("request = %v", request)
	}

	// Foghorn does not answer, and then there is no connection: its last
	// decision still counts.
	foghorn.answer = nil
	expectDVRSource(t, stream, private)
	connection := activeConn.Swap(nil)
	expectDVRSource(t, stream, private)
	activeConn.Store(connection)

	// A refusal, as after an owner change, ends it at once and for good.
	foghorn.answer = func(*ipcpb.DVRSourceRequest) *ipcpb.DVRSourceResponse { return &ipcpb.DVRSourceResponse{} }
	expectDVRSource(t, stream, "")
	foghorn.answer = nil
	expectDVRSource(t, stream, "")

	// An answer without a lifetime is for one use.
	foghorn.answer = allow(0)
	expectDVRSource(t, stream, private)
	foghorn.answer = nil
	expectDVRSource(t, stream, "")
}

func TestDVRSourceDecisionEnds(t *testing.T) {
	const stream, stored, private = "live+ends", "dtsc://10.1.2.3:4200/live+ends", "dtsc://10.1.2.4:4200/live+ends"
	for name, end := range map[string]func(){
		"when it expires": func() {
			answer := dvrSourceOverrides.answers[stream]
			answer.until = time.Now().Add(-time.Second)
			dvrSourceOverrides.answers[stream] = answer
		},
		"with another stored source": func() { RegisterDVRSourceOverride(stream, "dtsc://10.1.2.5:4200/live+ends", "recording") },
		"with another recording":     func() { RegisterDVRSourceOverride(stream, stored, "next") },
		"with the recording": func() {
			ClearDVRSourceOverride(stream)
			RegisterDVRSourceOverride(stream, stored, "recording")
		},
	} {
		t.Run(name, func(t *testing.T) {
			foghorn := useDVRSourceFoghorn(t)
			RegisterDVRSourceOverride(stream, stored, "recording")
			t.Cleanup(func() { ClearDVRSourceOverride(stream) })
			foghorn.answer = func(*ipcpb.DVRSourceRequest) *ipcpb.DVRSourceResponse {
				return &ipcpb.DVRSourceResponse{SourceUrl: private, ValidSeconds: 60}
			}
			expectDVRSource(t, stream, private)
			foghorn.answer = nil
			expectDVRSource(t, stream, private)
			end()
			expectDVRSource(t, stream, "")
		})
	}
}

// Without any decision, as with an older Foghorn, a stored name is replaced
// with one of its public addresses.
func TestDVRSourceWithoutDecisionIsPublic(t *testing.T) {
	const stream = "live+public"
	useDVRSourceFoghorn(t)
	RegisterDVRSourceOverride(stream, "dtsc://origin:4200/live+public", "recording")
	t.Cleanup(func() { ClearDVRSourceOverride(stream) })
	expectDVRSource(t, stream, "dtsc://9.9.9.9:4200/live+public")
	if _, found, err := ResolveDVRSource(t.Context(), "live+unknown"); found || err != nil {
		t.Fatalf("unknown stream: %v, %v", found, err)
	}
}
