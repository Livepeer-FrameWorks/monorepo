package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/google/uuid"
)

// publisherNode is a MistServer and the Foghorn of its cell, for one stream
// key. MistServer lists the connector of every publisher that was admitted and,
// when told to end its session, closes it with PUSH_INPUT_CLOSE. Foghorn admits
// one publisher at a time and refuses the next one as a duplicate until that
// close reaches it.
type publisherNode struct {
	ipcpb.UnimplementedHelmsmanControlServer
	configuredMist

	registered chan struct{}
	port       int

	state      sync.Mutex
	owner      *mistPublisher
	publishers map[string]*mistPublisher // by session id
	refusals   int
	admissions []string // trigger UUIDs, in order
	stopped    []string // session ids MistServer was told to end
}

type mistPublisher struct {
	runtime, session, uuid string
	pid                    int64
	since                  time.Time
	silentAfter            time.Time
}

func (n *publisherNode) Connect(stream ipcpb.HelmsmanControl_ConnectServer) error {
	first, err := stream.Recv()
	if err != nil {
		return err
	}
	if first.GetRegister() == nil {
		return errors.New("first message is not Register")
	}
	n.registered <- struct{}{}
	for {
		msg, err := stream.Recv()
		if err != nil {
			return err
		}
		trigger := msg.GetMistTrigger()
		if trigger == nil {
			continue
		}
		reply := &ipcpb.ControlMessage{Payload: &ipcpb.ControlMessage_MistTriggerAck{MistTriggerAck: &ipcpb.MistTriggerAck{RequestId: trigger.GetRequestId(), Success: true}}}
		if trigger.GetPushRewrite() != nil {
			reply = &ipcpb.ControlMessage{Payload: &ipcpb.ControlMessage_MistTriggerResponse{MistTriggerResponse: n.admit(trigger)}}
		} else if ended := trigger.GetPushInputClose(); ended != nil {
			n.state.Lock()
			if n.owner != nil && n.owner.runtime == ended.GetStreamName() && n.owner.pid == ended.GetPid() {
				n.owner = nil
			}
			n.state.Unlock()
		}
		if err := stream.Send(reply); err != nil {
			return err
		}
	}
}

func (n *publisherNode) admit(trigger *ipcpb.MistTrigger) *ipcpb.MistTriggerResponse {
	n.state.Lock()
	defer n.state.Unlock()
	push := trigger.GetPushRewrite()
	if n.owner != nil && n.owner.uuid != push.GetTriggerUuid() {
		n.refusals++
		return &ipcpb.MistTriggerResponse{
			RequestId: trigger.GetRequestId(), Abort: true,
			ErrorCode: ipcpb.IngestErrorCode_INGEST_ERROR_DUPLICATE_INGEST,
			Action:    ipcpb.MistTriggerAction_MIST_TRIGGER_ACTION_DENY,
		}
	}
	if n.owner == nil {
		generation := uuid.NewString()
		n.owner = &mistPublisher{
			runtime: "live+camera_fw1p_" + strings.ReplaceAll(generation, "-", ""),
			session: "I" + push.GetTriggerUuid(), uuid: push.GetTriggerUuid(), pid: push.GetPid(), since: time.Now(),
		}
		n.publishers[n.owner.session] = n.owner
		n.admissions = append(n.admissions, push.GetTriggerUuid())
	}
	binding := strings.Split(n.owner.runtime, "_fw1p_")
	generation := uuid.MustParse(binding[1]).String()
	return &ipcpb.MistTriggerResponse{
		RequestId: trigger.GetRequestId(), Response: n.owner.runtime, Action: ipcpb.MistTriggerAction_MIST_TRIGGER_ACTION_VALUE,
		IngestGeneration: generation, IngestConnectorPid: n.owner.pid,
	}
}

// received is what the publisher sent until five seconds ago, the age of the
// session statistics MistServer reports, in bytes.
func (p *mistPublisher) received(age time.Duration) int64 {
	end := time.Now().Add(-age)
	if !p.silentAfter.IsZero() && end.After(p.silentAfter) {
		end = p.silentAfter
	}
	return max(end.Sub(p.since).Milliseconds(), 0) * 500
}

func (n *publisherNode) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var command map[string]any
	raw := r.URL.Query().Get("command")
	if raw == "" {
		_ = r.ParseForm()
		raw = r.Form.Get("command")
	}
	_ = json.Unmarshal([]byte(raw), &command)
	n.state.Lock()
	defer n.state.Unlock()
	if ids, ok := command["stop_sessid"].([]any); ok {
		for _, id := range ids {
			session, _ := id.(string)
			n.stopped = append(n.stopped, session)
			if publisher := n.publishers[session]; publisher != nil {
				time.AfterFunc(time.Second, func() { n.end(publisher) })
			}
		}
	}
	answer := map[string]any{"authorize": map[string]any{"status": "OK"}}
	if _, ok := command["active_streams"]; ok {
		streams := map[string]any{}
		for _, publisher := range n.publishers {
			streams[publisher.runtime] = map[string]any{
				"lastms": publisher.received(0) / 500, "sourcepids": []any{publisher.pid}, "status": "Online", "inputs": 1, "tracks": 2,
			}
		}
		answer["active_streams"] = streams
	}
	if _, ok := command["clients"]; ok {
		rows := []any{}
		for _, publisher := range n.publishers {
			if time.Since(publisher.since) > 5*time.Second {
				rows = append(rows, []any{publisher.runtime, "INPUT:RTMP", publisher.received(5 * time.Second), publisher.session, 0})
			}
		}
		answer["clients"] = map[string]any{"fields": []any{"stream", "protocol", "down", "sessid", "pktcount"}, "data": rows}
	}
	if len(answer) > 1 || len(n.stopped) > 0 && command["stop_sessid"] != nil {
		_ = json.NewEncoder(w).Encode(answer)
		return
	}
	n.configuredMist.ServeHTTP(w, r)
}

// end closes a publisher's connector as MistServer does.
func (n *publisherNode) end(publisher *mistPublisher) {
	n.state.Lock()
	delete(n.publishers, publisher.session)
	n.state.Unlock()
	_ = fireTriggerURL(n.port, n.triggerPath("push_input_close"),
		fmt.Sprintf("%s\n192.0.2.1\nRTMP\n%d\nCLEAN_INTENDED_STOP\nsession stopped\n{}", publisher.runtime, publisher.pid), true)
}

// publish calls PUSH_REWRITE for a connector of the stream key.
func (n *publisherNode) publish(pid int64) (accepted bool, err error) {
	id, runtime, err := firePushRewrite(n.port, n.triggerPath("push_rewrite"), pid)
	n.state.Lock()
	defer n.state.Unlock()
	return err == nil && n.owner != nil && n.owner.uuid == id && runtime == n.owner.runtime, err
}

func startPublisherNode(t *testing.T) *publisherNode {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	h := &updatedHelmsman{exe: filepath.Join(dir, "helmsman"), dir: dir, port: freeLoopbackPort(t), manage: freeLoopbackPort(t)}
	copyProgram(t, exe, h.exe)
	n := &publisherNode{
		configuredMist: configuredMist{config: map[string]any{}}, registered: make(chan struct{}, 16),
		port: h.port, publishers: map[string]*mistPublisher{},
	}
	h.run(t, n, n, 100*time.Millisecond)
	select {
	case <-n.registered:
	case <-time.After(30 * time.Second):
		t.Fatal("Helmsman did not register")
	}
	return n
}

// firePushRewrite calls PUSH_REWRITE with MistServer's delivery: five attempts
// of five seconds under one trigger UUID. It returns that UUID and the answer.
func firePushRewrite(port int, target string, pid int64) (id, answer string, err error) {
	id = uuid.NewString()
	fired := time.Now().UnixMilli()
	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	for range 5 {
		var request *http.Request
		request, err = http.NewRequest(http.MethodPost, "http://127.0.0.1:"+strconv.Itoa(port)+target,
			strings.NewReader("rtmp://edge.test/live/sk_test_camera\n192.0.2.1\nsk_test_camera\nRTMP"))
		if err != nil {
			return id, "", err
		}
		request.Header.Set("X-Trigger-UUID", id)
		request.Header.Set("X-Trigger-UnixMillis", strconv.FormatInt(fired, 10))
		request.Header.Set("X-PID", strconv.FormatInt(pid, 10))
		var response *http.Response
		if response, err = client.Do(request); err != nil {
			time.Sleep(100 * time.Millisecond)
			continue
		}
		body := make([]byte, 4096)
		read, _ := response.Body.Read(body)
		_ = response.Body.Close()
		if response.StatusCode != http.StatusOK {
			return id, "", fmt.Errorf("HTTP %d", response.StatusCode)
		}
		return id, strings.TrimSpace(string(body[:read])), nil
	}
	return id, "", err
}

// A publisher whose network connection vanished leaves its connector behind in
// MistServer. The same key published again takes the stream over.
func TestReconnectReplacesAPublisherThatDeliversNothing(t *testing.T) {
	n := startPublisherNode(t)
	if accepted, err := n.publish(4101); !accepted {
		t.Fatalf("the first publisher was not admitted: %v", err)
	}
	time.Sleep(6 * time.Second)
	n.state.Lock()
	first := n.owner
	first.silentAfter = time.Now()
	n.state.Unlock()
	time.Sleep(6 * time.Second)

	started := time.Now()
	accepted, err := n.publish(4102)
	took := time.Since(started)
	n.state.Lock()
	defer n.state.Unlock()
	if !accepted {
		t.Fatalf("the reconnecting publisher was refused after %s (%d duplicate refusals, err %v) while the previous connector delivered nothing", took, n.refusals, err)
	}
	if took > 12*time.Second {
		t.Fatalf("the reconnecting publisher waited %s", took)
	}
	if len(n.stopped) != 1 || n.stopped[0] != first.session {
		t.Fatalf("MistServer was told to end sessions %v, want exactly %s once", n.stopped, first.session)
	}
	if len(n.admissions) != 2 {
		t.Fatalf("Foghorn admitted %d publishers, want 2", len(n.admissions))
	}
}

// A second publisher never interrupts one that is delivering.
func TestSecondPublisherIsRefusedNextToADeliveringOne(t *testing.T) {
	n := startPublisherNode(t)
	if accepted, err := n.publish(4201); !accepted {
		t.Fatalf("the first publisher was not admitted: %v", err)
	}
	time.Sleep(6 * time.Second)
	accepted, err := n.publish(4202)
	if err != nil {
		t.Fatalf("the refusal did not reach MistServer: %v", err)
	}
	n.state.Lock()
	defer n.state.Unlock()
	if accepted || len(n.stopped) != 0 || n.owner == nil || n.owner.pid != 4201 {
		t.Fatalf("accepted=%v stopped=%v owner=%+v; the delivering publisher must keep the stream", accepted, n.stopped, n.owner)
	}
}
