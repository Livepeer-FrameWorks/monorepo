package control

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	sidecarcfg "frameworks/api_sidecar/internal/config"
	"frameworks/api_sidecar/internal/storage"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/google/uuid"
)

const (
	heldKey        = "key-held"
	heldPID        = int64(5100)
	heldGeneration = "0b8f6a52-3c1d-4e7a-9f20-6d5c4b3a2f10"
	boundRuntime   = "live+held_fw1p_0b8f6a523c1d4e7a9f206d5c4b3a2f10"
	sharedRuntime  = "live+held-shared"
)

// heldNode is one node with a publisher of heldKey: the Mist API that lists it
// and the Foghorn that refuses every other publisher until its close arrives.
type heldNode struct {
	mu      sync.Mutex
	runtime string
	// Mist: what the API reports. step runs before every reading.
	step       func(n *heldNode)
	lastMs     any
	received   any
	receivedAt func(int) int
	packets    any
	sourcePIDs any
	sessions   []string
	unlisted   bool
	down       bool
	ignoreStop bool
	readings   int
	stopped    []string
	otherStops int
	// Foghorn.
	refuseWith ipcpb.IngestErrorCode
	owner      string // trigger UUID of the publisher that holds the stream
	events     []string
}

func newHeldNode(t *testing.T, runtime string) *heldNode {
	t.Helper()
	n := &heldNode{
		runtime: runtime, lastMs: 9000, received: 4096, packets: 0, sourcePIDs: []int64{heldPID, 77},
		sessions: []string{"Iheld"}, refuseWith: ipcpb.IngestErrorCode_INGEST_ERROR_DUPLICATE_INGEST, owner: "previous",
	}
	resetControlState(t)
	withTestTriggerWAL(t)
	resetPendingAcks(t)
	stream := connectFake(t)
	runForwarder(t)

	api := httptest.NewServer(http.HandlerFunc(n.serveMist))
	t.Cleanup(api.Close)
	withConfig(t, &sidecarcfg.HelmsmanConfig{MistServerURL: api.URL})

	previous := []time.Duration{silentPublisherWatch, silentPublisherInterval, silentPublisherCloseWait, silentPublisherRejoinWait, silentPublisherLimit}
	silentPublisherLimit = 600 * time.Millisecond
	silentPublisherWatch, silentPublisherInterval = 150*time.Millisecond, 50*time.Millisecond
	silentPublisherCloseWait, silentPublisherRejoinWait = 400*time.Millisecond, 200*time.Millisecond

	stop, ended := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(ended)
		for {
			select {
			case <-stop:
				return
			case msg := <-stream.sendCh:
				n.serveFoghorn(msg.GetMistTrigger())
			}
		}
	}()
	t.Cleanup(func() {
		waitFor(t, func() bool {
			publisherHolds.Lock()
			defer publisherHolds.Unlock()
			return len(publisherHolds.running) == 0
		}, "running holds to end")
		silentPublisherWatch, silentPublisherInterval = previous[0], previous[1]
		silentPublisherCloseWait, silentPublisherRejoinWait, silentPublisherLimit = previous[2], previous[3], previous[4]
		close(stop)
		<-ended
		publisherHolds.Lock()
		clear(publisherHolds.pushes)
		publisherHolds.Unlock()
		pushKeyRuntimes.Lock()
		delete(pushKeyRuntimes.byKey, pushAdmissionKey(heldKey))
		pushKeyRuntimes.Unlock()
	})
	if err := recordAdmittedIngestGeneration(runtime, heldGeneration, heldPID, pushAdmissionKey(heldKey)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		admittedIngestGenerations.Lock()
		delete(admittedIngestGenerations.byRuntime, runtime)
		admittedIngestGenerations.Unlock()
	})
	return n
}

func (n *heldNode) serveMist(w http.ResponseWriter, r *http.Request) {
	var command map[string]any
	_ = json.Unmarshal([]byte(r.URL.Query().Get("command")), &command)
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.down {
		http.Error(w, "down", http.StatusInternalServerError)
		return
	}
	answer := map[string]any{"authorize": map[string]any{"status": "OK"}}
	if _, ok := command["active_streams"]; ok {
		n.readings++
		if n.step != nil {
			n.step(n)
		}
		streams := map[string]any{}
		if !n.unlisted {
			streams[n.runtime] = map[string]any{"lastms": n.lastMs, "sourcepids": n.sourcePIDs}
		}
		answer["active_streams"] = streams
	}
	if query, ok := command["clients"].(map[string]any); ok {
		if n.receivedAt != nil {
			offset, _ := query["time"].(float64)
			n.received = n.receivedAt(n.readings - 1 + int(offset))
		}
		rows := []any{[]any{n.runtime, "INPUT:AV", 10 * n.readings, "Iprocess", n.readings}}
		for _, session := range n.sessions {
			rows = append(rows, []any{n.runtime, "INPUT:RTMP", n.received, session, n.packets})
		}
		answer["clients"] = map[string]any{"fields": []string{"stream", "protocol", "down", "sessid", "pktcount"}, "data": rows}
	}
	for name := range command {
		if strings.HasPrefix(name, "stop_") && name != "stop_sessid" {
			n.otherStops++
		}
	}
	if ids, ok := command["stop_sessid"].([]any); ok {
		for _, id := range ids {
			session, _ := id.(string)
			n.stopped = append(n.stopped, session)
		}
		if !n.ignoreStop {
			go closeHeldPublisher(n.runtime)
		}
	}
	_ = json.NewEncoder(w).Encode(answer)
}

// closeHeldPublisher records the publisher's close as HandlePushInputClose does.
func closeHeldPublisher(runtime string) {
	_ = SendDurableMistTrigger(&ipcpb.MistTrigger{
		RequestId: uuid.NewString(), TriggerType: "PUSH_INPUT_CLOSE", Timestamp: time.Now().UnixMilli(),
		TriggerPayload: &ipcpb.MistTrigger_PushInputClose{PushInputClose: &ipcpb.PushInputCloseTrigger{StreamName: runtime, Pid: heldPID}},
	})
	_ = MarkAdmittedIngestGenerationEnded(runtime, heldPID)
}

func (n *heldNode) serveFoghorn(trigger *ipcpb.MistTrigger) {
	if trigger.GetPushInputClose() != nil {
		n.mu.Lock()
		n.owner = ""
		n.events = append(n.events, "close")
		n.mu.Unlock()
		handleMistTriggerAck(&ipcpb.MistTriggerAck{RequestId: trigger.GetRequestId(), Success: true})
		return
	}
	if trigger.GetPushRewrite() == nil {
		return
	}
	n.mu.Lock()
	id := trigger.GetTriggerUuid()
	response := &ipcpb.MistTriggerResponse{RequestId: trigger.GetRequestId(), Abort: true, ErrorCode: n.refuseWith}
	if n.owner == "" || n.owner == id {
		n.owner = id
		generation := uuid.NewSHA1(uuid.NameSpaceURL, []byte(id)).String()
		response = &ipcpb.MistTriggerResponse{
			RequestId: trigger.GetRequestId(), Response: "live+held_fw1p_" + strings.ReplaceAll(generation, "-", ""),
			IngestGeneration: generation, IngestConnectorPid: 6200,
		}
		n.events = append(n.events, "accept "+id)
	} else {
		n.events = append(n.events, "refuse "+id)
	}
	n.mu.Unlock()
	handleMistTriggerResponse(response)
}

func (n *heldNode) count(prefix string) int {
	n.mu.Lock()
	defer n.mu.Unlock()
	total := 0
	for _, event := range n.events {
		if strings.HasPrefix(event, prefix) {
			total++
		}
	}
	return total
}

func (n *heldNode) stops() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return slices.Clone(n.stopped)
}

// attempt is one Mist delivery of the execution id.
func attempt(ctx context.Context, id string) (*MistTriggerResult, error) {
	trigger := pushRewrite(uuid.NewString(), heldKey)
	trigger.TriggerUuid = id
	return AdmitPublisherContext(ctx, trigger, testLogger())
}

func requireKept(t *testing.T, n *heldNode, result *MistTriggerResult, err error) {
	t.Helper()
	if err != nil || !result.Abort || result.ErrorCode != ipcpb.IngestErrorCode_INGEST_ERROR_DUPLICATE_INGEST {
		t.Fatalf("result = %+v, err = %v; want the duplicate refusal", result, err)
	}
	if stops := n.stops(); len(stops) != 0 {
		t.Fatalf("Mist was told to end %v; the publisher must stay", stops)
	}
}

func TestSilentPublisherGivesWay(t *testing.T) {
	for name, runtime := range map[string]string{"bound runtime": boundRuntime, "shared runtime": sharedRuntime} {
		t.Run(name, func(t *testing.T) {
			n := newHeldNode(t, runtime)
			result, err := attempt(t.Context(), "newcomer")
			if err != nil || result.Abort {
				t.Fatalf("result = %+v, err = %v; want the newcomer admitted", result, err)
			}
			if stops := n.stops(); !slices.Equal(stops, []string{"Iheld"}) || n.otherStops != 0 {
				t.Fatalf("sessions ended = %v (other stop commands: %d), want exactly the publisher's", stops, n.otherStops)
			}
			if want := []string{"refuse newcomer", "close", "accept newcomer"}; !slices.Equal(n.events, want) {
				t.Fatalf("Foghorn saw %v, want %v", n.events, want)
			}
		})
	}
}

// A runtime bound to the publisher needs no track, which Mist drops while the
// silent connector lives on.
func TestSilentPublisherGivesWayAfterItsTracksAreGone(t *testing.T) {
	n := newHeldNode(t, boundRuntime)
	n.lastMs, n.sourcePIDs = 0, []int64{}
	if result, err := attempt(t.Context(), "newcomer"); err != nil || result.Abort {
		t.Fatalf("result = %+v, err = %v; want the newcomer admitted", result, err)
	}
}

// Mist's session counters lag by seconds: those of a publisher that just vanished
// still move when its encoder is back, and a track made of its last media can
// still end a little later.
func TestVanishedPublisherGivesWayOnceItsCountersCaughtUp(t *testing.T) {
	n := newHeldNode(t, boundRuntime)
	n.step = func(n *heldNode) {
		n.received, n.packets = 4096+min(n.readings, 5), min(n.readings, 4)
		n.lastMs = 9000 + min(n.readings, 2)
	}
	result, err := attempt(t.Context(), "newcomer")
	if err != nil || result.Abort {
		t.Fatalf("result = %+v, err = %v; want the newcomer admitted", result, err)
	}
	if stops := n.stops(); !slices.Equal(stops, []string{"Iheld"}) {
		t.Fatalf("sessions ended = %v, want exactly the publisher's", stops)
	}
}

// The returning encoder arrives five seconds after the last packet. The last
// bytes reached the session counters two seconds after that packet. Waiting
// through another trigger delivery can outlast the recording buffer.
func TestSilentPublisherRejoinsBeforeTriggerRetry(t *testing.T) {
	n := newHeldNode(t, boundRuntime)
	n.receivedAt = func(second int) int {
		if second < -3 {
			return 4096
		}
		return 8192
	}
	result, err := attempt(t.Context(), "returning")
	if err != nil || result.Abort {
		t.Fatalf("result = %+v, err = %v; want the returning encoder admitted", result, err)
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	// One reading each second, including the initial observation at zero.
	if elapsed := n.readings - 1; elapsed >= 5 {
		t.Fatalf("took %d polling intervals to release a silent publisher; want admission within the first five-second trigger attempt", elapsed)
	}
}

func TestDeliveringPublisherStays(t *testing.T) {
	for name, step := range map[string]func(*heldNode){
		"received bytes": func(n *heldNode) { n.received = 4096 + n.readings },
		"packets":        func(n *heldNode) { n.packets = n.readings },
		"media position": func(n *heldNode) { n.lastMs = 9000 + n.readings },
		"slow bytes":     func(n *heldNode) { n.received = 4096 + n.readings/2 },
	} {
		t.Run(name, func(t *testing.T) {
			n := newHeldNode(t, boundRuntime)
			n.step = step
			result, err := attempt(t.Context(), "newcomer")
			requireKept(t, n, result, err)
			if asked := n.count("refuse"); asked != 1 {
				t.Fatalf("Foghorn was asked %d times, want once", asked)
			}
		})
	}
}

func TestPublisherWithUnreadableProgressStays(t *testing.T) {
	for name, change := range map[string]func(*heldNode){
		"no API":            func(n *heldNode) { n.down = true },
		"stream not listed": func(n *heldNode) { n.unlisted = true },
		"no media position": func(n *heldNode) { n.lastMs = nil },
		"no session":        func(n *heldNode) { n.sessions = nil },
		"two sessions":      func(n *heldNode) { n.sessions = []string{"Iheld", "Isecond"} },
		"no received bytes": func(n *heldNode) { n.received = nil },
		"unreadable later":  func(n *heldNode) { n.step = func(n *heldNode) { n.unlisted = n.readings > 2 } },
		"another session at end": func(n *heldNode) {
			n.step = func(n *heldNode) { n.sessions = []string{[]string{"Iheld", "Iother"}[n.readings/4]} }
		},
	} {
		t.Run(name, func(t *testing.T) {
			n := newHeldNode(t, boundRuntime)
			change(n)
			result, err := attempt(t.Context(), "newcomer")
			requireKept(t, n, result, err)
		})
	}
}

// In a runtime publishers share, only the admitted PID proves whose connector
// the session is.
func TestSharedRuntimeWithoutTheAdmittedPIDStays(t *testing.T) {
	for name, pids := range map[string]any{"another PID": []int64{heldPID + 1}, "no source list": nil} {
		t.Run(name, func(t *testing.T) {
			n := newHeldNode(t, sharedRuntime)
			n.sourcePIDs = pids
			result, err := attempt(t.Context(), "newcomer")
			requireKept(t, n, result, err)
		})
	}
}

// The publisher closes during the watch and its PID returns as the connector of
// another generation of the same runtime.
func TestReusedPIDIsNotTheWatchedPublisher(t *testing.T) {
	n := newHeldNode(t, sharedRuntime)
	n.step = func(n *heldNode) {
		if n.readings == 2 {
			if err := recordAdmittedIngestGeneration(sharedRuntime, "generation-after-reuse", heldPID, pushAdmissionKey(heldKey)); err != nil {
				t.Error(err)
			}
		}
	}
	result, err := attempt(t.Context(), "newcomer")
	requireKept(t, n, result, err)
	if asked := n.count("refuse"); asked != 2 {
		t.Fatalf("Foghorn was asked %d times, want again after the watched publisher ended", asked)
	}
}

// Mist gives up an attempt during the hold and delivers the same trigger again.
func TestRetriedTriggerJoinsItsHold(t *testing.T) {
	n := newHeldNode(t, boundRuntime)
	short, cancel := context.WithTimeout(t.Context(), 60*time.Millisecond)
	defer cancel()
	if result, err := attempt(short, "newcomer"); !errors.Is(err, ErrPublisherHeld) || !result.Abort || !result.Forwarded {
		t.Fatalf("attempt that ended during the hold = %+v, %v; want it undecided", result, err)
	}
	result, err := attempt(t.Context(), "newcomer")
	if err != nil || result.Abort {
		t.Fatalf("second attempt = %+v, %v; want the newcomer admitted", result, err)
	}
	again, err := attempt(t.Context(), "newcomer")
	if err != nil || again.Response != result.Response {
		t.Fatalf("a repeat after the accept = %+v, %v; want the same runtime %s", again, err, result.Response)
	}
	if stops, refused := n.stops(), n.count("refuse"); len(stops) != 1 || refused != 1 {
		t.Fatalf("sessions ended = %v, refusals = %d; want one of each", stops, refused)
	}
}

func TestRetriedTriggerOfAKeptPublisherGetsTheRefusal(t *testing.T) {
	n := newHeldNode(t, boundRuntime)
	n.step = func(n *heldNode) { n.lastMs = 9000 + n.readings }
	for range 2 {
		result, err := attempt(t.Context(), "newcomer")
		requireKept(t, n, result, err)
	}
	if n.readings > 3 {
		t.Fatalf("the publisher was read %d times, want one watch for one trigger", n.readings)
	}
}

func TestTwoNewcomersEndThePublisherOnce(t *testing.T) {
	n := newHeldNode(t, boundRuntime)
	results := make(chan *MistTriggerResult, 2)
	for _, id := range []string{"newcomer-a", "newcomer-b"} {
		go func() {
			result, err := attempt(t.Context(), id)
			if err != nil {
				t.Errorf("%s: %v", id, err)
			}
			results <- result
		}()
	}
	accepted, refused := 0, 0
	for range 2 {
		result := <-results
		if !result.Abort {
			accepted++
		} else if result.ErrorCode == ipcpb.IngestErrorCode_INGEST_ERROR_DUPLICATE_INGEST {
			refused++
		}
	}
	if stops := n.stops(); accepted != 1 || refused != 1 || len(stops) != 1 {
		t.Fatalf("accepted = %d, refused = %d, ended = %v; want one of each", accepted, refused, stops)
	}
}

// Nobody waits on the hold anymore: the publisher is not ended for nobody.
func TestHoldEndsWithItsRequests(t *testing.T) {
	n := newHeldNode(t, boundRuntime)
	short, cancel := context.WithTimeout(t.Context(), 60*time.Millisecond)
	defer cancel()
	started := time.Now()
	if _, err := attempt(short, "newcomer"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want the request's end", err)
	}
	if waited := time.Since(started); waited > 140*time.Millisecond {
		t.Fatalf("the request was held %s after it ended", waited)
	}
	time.Sleep(silentPublisherWatch + silentPublisherRejoinWait + 200*time.Millisecond)
	if stops := n.stops(); len(stops) != 0 {
		t.Fatalf("sessions ended = %v, want none", stops)
	}
	if _, active := admittedPublisherForKey(pushAdmissionKey(heldKey)); !active {
		t.Fatal("the publisher is no longer recorded as active")
	}
}

func TestPublisherThatDoesNotCloseKeepsTheRefusal(t *testing.T) {
	n := newHeldNode(t, boundRuntime)
	n.ignoreStop = true
	result, err := attempt(t.Context(), "newcomer")
	if err != nil || !result.Abort || result.ErrorCode != ipcpb.IngestErrorCode_INGEST_ERROR_DUPLICATE_INGEST {
		t.Fatalf("result = %+v, err = %v; want the duplicate refusal", result, err)
	}
	if asked := n.count("refuse"); asked != 1 {
		t.Fatalf("Foghorn was asked %d times without a close, want once", asked)
	}
}

// Only a duplicate of a publisher on this node is held.
func TestOtherRefusalsAreAnsweredAtOnce(t *testing.T) {
	t.Run("another refusal", func(t *testing.T) {
		n := newHeldNode(t, boundRuntime)
		n.refuseWith = ipcpb.IngestErrorCode_INGEST_ERROR_PAYMENT_REQUIRED
		if result, err := attempt(t.Context(), "newcomer"); err != nil || result.ErrorCode != n.refuseWith || n.readings != 0 {
			t.Fatalf("result = %+v, err = %v, readings = %d", result, err, n.readings)
		}
	})
	t.Run("publisher on another node", func(t *testing.T) {
		n := newHeldNode(t, boundRuntime)
		if err := MarkAdmittedIngestGenerationEnded(boundRuntime, heldPID); err != nil {
			t.Fatal(err)
		}
		result, err := attempt(t.Context(), "newcomer")
		requireKept(t, n, result, err)
		if n.readings != 0 || n.count("refuse") != 1 {
			t.Fatalf("readings = %d, asks = %d; want one ask and no watch", n.readings, n.count("refuse"))
		}
	})
}

// The admission a Helmsman recorded before its restart still names the publisher.
func TestSilentPublisherAdmittedBeforeARestartGivesWay(t *testing.T) {
	n := newHeldNode(t, boundRuntime)
	dir := t.TempDir()
	store, err := storage.NewIngestGenerationStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if putErr := store.PutAdmission(boundRuntime, heldGeneration, heldPID, pushAdmissionKey(heldKey)); putErr != nil {
		t.Fatal(putErr)
	}
	admittedIngestGenerations.Lock()
	delete(admittedIngestGenerations.byRuntime, boundRuntime)
	admittedIngestGenerations.Unlock()
	forgetAdmittedRuntimes([]string{boundRuntime})
	reopened, err := storage.NewIngestGenerationStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	records, err := reopened.Load()
	if err != nil {
		t.Fatal(err)
	}
	rehydrateIngestGenerationFences(records)

	if result, admitErr := attempt(t.Context(), "newcomer"); admitErr != nil || result.Abort {
		t.Fatalf("result = %+v, err = %v; want the newcomer admitted", result, admitErr)
	}
	if stops := n.stops(); len(stops) != 1 {
		t.Fatalf("sessions ended = %v, want the publisher's", stops)
	}
}
