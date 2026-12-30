package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/google/uuid"
	"google.golang.org/grpc"
)

// helmsmanChildEnv makes the test binary run Helmsman's own main, so a copy of
// it can be started, and updated to another copy, as an edge's Helmsman is.
const helmsmanChildEnv = "HELMSMAN_TEST_MAIN_CHILD"

func init() { childPrograms[helmsmanChildEnv] = main }

// updatingFoghorn registers one Helmsman at a time, answers its blocking
// triggers after answerAfter and records and acknowledges each durable one
// recordAfter after it arrives.
type updatingFoghorn struct {
	ipcpb.UnimplementedHelmsmanControlServer
	answerAfter time.Duration
	recordAfter time.Duration
	registered  chan struct{}

	mu      sync.Mutex
	stream  ipcpb.HelmsmanControl_ConnectServer
	durable map[string]bool
}

func (f *updatingFoghorn) send(msg *ipcpb.ControlMessage) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.stream == nil {
		return errors.New("no Helmsman is connected")
	}
	return f.stream.Send(msg)
}

func (f *updatingFoghorn) durableCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.durable)
}

func (f *updatingFoghorn) Connect(stream ipcpb.HelmsmanControl_ConnectServer) error {
	first, err := stream.Recv()
	if err != nil {
		return err
	}
	if first.GetRegister() == nil {
		return errors.New("first message is not Register")
	}
	f.mu.Lock()
	f.stream = stream
	f.mu.Unlock()
	f.registered <- struct{}{}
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
		if trigger.GetBlocking() {
			reply = &ipcpb.ControlMessage{Payload: &ipcpb.ControlMessage_MistTriggerResponse{MistTriggerResponse: &ipcpb.MistTriggerResponse{
				RequestId: trigger.GetRequestId(), Response: "live+answer", Action: ipcpb.MistTriggerAction_MIST_TRIGGER_ACTION_VALUE,
			}}}
			time.AfterFunc(f.answerAfter, func() { _ = f.send(reply) })
			continue
		}
		if trigger.GetTriggerType() == "STREAM_END" {
			time.AfterFunc(f.recordAfter, func() {
				f.mu.Lock()
				f.durable[trigger.GetRequestId()] = true
				f.mu.Unlock()
				_ = f.send(reply)
			})
			continue
		}
		_ = f.send(reply)
	}
}

// updatedHelmsman is a supervised Helmsman process with the Foghorn and
// MistServer it talks to.
type updatedHelmsman struct {
	exe     string
	dir     string
	port    int
	manage  int
	mist    *configuredMist
	foghorn *updatingFoghorn
	starts  atomic.Int32
	updates int
}

// configuredMist answers MistServer's API and keeps the configuration that
// Helmsman writes.
type configuredMist struct {
	mu     sync.Mutex
	config map[string]any
}

func (m *configuredMist) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	defer m.mu.Unlock()
	answer := map[string]any{"authorize": map[string]any{"status": "OK"}}
	var command map[string]any
	if json.Unmarshal([]byte(r.URL.Query().Get("command")), &command) == nil {
		if update, ok := command["config"].(map[string]any); ok {
			maps.Copy(m.config, update)
			answer["config"] = m.config
		}
		if _, ok := command["config_backup"]; ok {
			answer["config_backup"] = map[string]any{"config": m.config}
		}
	}
	_ = json.NewEncoder(w).Encode(answer)
}

// triggerPath is the path and query of the configured trigger URL that ends in
// handler, or the plain path when none is configured.
func (m *configuredMist) triggerPath(handler string) string {
	plain := "/webhooks/mist/" + handler
	m.mu.Lock()
	defer m.mu.Unlock()
	triggers, _ := m.config["triggers"].(map[string]any)
	for _, entries := range triggers {
		list, _ := entries.([]any)
		for _, entry := range list {
			fields, _ := entry.(map[string]any)
			configured, _ := fields["handler"].(string)
			if parsed, err := url.Parse(configured); err == nil && parsed.Path == plain {
				return parsed.RequestURI()
			}
		}
	}
	return plain
}

// freeLoopbackPort returns a port nothing listens on, below the ranges Linux
// and macOS assign themselves: a port from those could go to one of the test's
// own servers or connections before Helmsman binds it.
func freeLoopbackPort(t *testing.T) int {
	t.Helper()
	for range 100 {
		port := 20000 + rand.IntN(12000)
		lis, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
		if err != nil {
			continue
		}
		_ = lis.Close()
		return port
	}
	t.Fatal("no free loopback port")
	return 0
}

func copyProgram(t *testing.T, from, to string) {
	t.Helper()
	body, err := os.ReadFile(from)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(to, body, 0o755); err != nil {
		t.Fatal(err)
	}
}

// startHelmsman runs program as Helmsman and, like the systemd unit, starts it
// again restartDelay after every exit.
func startHelmsman(t *testing.T, program string, answerAfter, restartDelay time.Duration) *updatedHelmsman {
	t.Helper()
	dir := t.TempDir()
	h := &updatedHelmsman{
		exe:    filepath.Join(dir, "helmsman"),
		dir:    dir,
		port:   freeLoopbackPort(t),
		manage: freeLoopbackPort(t),
		mist:   &configuredMist{config: map[string]any{}},
		foghorn: &updatingFoghorn{
			answerAfter: answerAfter, registered: make(chan struct{}, 16), durable: map[string]bool{},
		},
	}
	copyProgram(t, program, h.exe)
	h.run(t, h.mist, h.foghorn, restartDelay)
	h.awaitRegistration(t)
	return h
}

// run keeps h's program running against the given MistServer API and Foghorn
// until the test ends, starting it again restartDelay after every exit.
func (h *updatedHelmsman) run(t *testing.T, mist http.Handler, foghorn ipcpb.HelmsmanControlServer, restartDelay time.Duration) {
	t.Helper()
	dir := h.dir
	mistAPI := httptest.NewServer(mist)
	t.Cleanup(mistAPI.Close)
	control, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer()
	ipcpb.RegisterHelmsmanControlServer(server, foghorn)
	go func() { _ = server.Serve(control) }()
	t.Cleanup(server.Stop)

	output, err := os.Create(filepath.Join(dir, "output"))
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		for ctx.Err() == nil {
			cmd := exec.CommandContext(ctx, h.exe)
			cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
			cmd.WaitDelay = 5 * time.Second
			cmd.Dir = dir
			cmd.Stdout, cmd.Stderr = output, output
			cmd.Env = []string{
				helmsmanChildEnv + "=1",
				"HOME=" + dir, "TMPDIR=" + dir, "PATH=" + os.Getenv("PATH"),
				"NODE_ID=edge-update-test",
				"PORT=" + strconv.Itoa(h.port), "HELMSMAN_BIND_ADDR=127.0.0.1",
				"HELMSMAN_MANAGEMENT_PORT=" + strconv.Itoa(h.manage),
				"HELMSMAN_WEBHOOK_URL=http://127.0.0.1:" + strconv.Itoa(h.port),
				"FOGHORN_CONTROL_ADDR=" + control.Addr().String(), "GRPC_ALLOW_INSECURE=true",
				"MISTSERVER_URL=" + mistAPI.URL, "EDGE_PUBLIC_URL=https://edge.test/view",
				"HELMSMAN_STATE_DIR=" + filepath.Join(dir, "state"),
				"HELMSMAN_STORAGE_LOCAL_PATH=" + filepath.Join(dir, "storage"),
				"HELMSMAN_SUPERVISOR=systemd",
				"CADDY_CONFIG_PATH=" + filepath.Join(dir, "Caddyfile"),
			}
			if err := cmd.Start(); err == nil {
				h.starts.Add(1)
				_ = cmd.Wait()
			}
			select {
			case <-ctx.Done():
			case <-time.After(restartDelay):
			}
		}
	}()
	t.Cleanup(func() {
		stop()
		<-stopped
		_ = output.Close()
		if t.Failed() || testing.Verbose() {
			body, _ := os.ReadFile(output.Name())
			t.Logf("Helmsman output:\n%s", body[max(0, len(body)-12000):])
		}
	})
}

func (h *updatedHelmsman) awaitRegistration(t *testing.T) {
	t.Helper()
	select {
	case <-h.foghorn.registered:
	case <-time.After(30 * time.Second):
		t.Fatal("Helmsman did not register")
	}
}

// update sends the update that replaces the running program with program.
func (h *updatedHelmsman) update(t *testing.T, program string) {
	t.Helper()
	body, err := os.ReadFile(program)
	if err != nil {
		t.Fatal(err)
	}
	artifact := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(body) }))
	t.Cleanup(artifact.Close)
	sum := sha256.Sum256(body)
	h.updates++
	version := fmt.Sprintf("v9.9.%d", h.updates)
	if err := h.foghorn.send(&ipcpb.ControlMessage{
		RequestId: "attempt-" + version,
		Payload: &ipcpb.ControlMessage_DesiredStateUpdate{DesiredStateUpdate: &ipcpb.DesiredStateUpdate{
			NodeId: "edge-update-test", TargetRelease: version,
			Components: []*ipcpb.DesiredComponent{{Component: "helmsman", Version: version, ArtifactUrl: artifact.URL + "/helmsman", Checksum: "sha256:" + hex.EncodeToString(sum[:])}},
		}},
	}); err != nil {
		t.Fatal(err)
	}
}

// fireTrigger calls a trigger handler as MistServer's Triggers::handleTrigger
// and HTTP::Downloader::post do: a connection per trigger, five attempts, no
// pause after a refused connection and 100 ms after a lost one, five seconds
// for each answer, and no wait for the answer of an asynchronous trigger.
func fireTrigger(port int, path, body string, blocking bool) error {
	return fireTriggerURL(port, "/webhooks/mist/"+path, body, blocking)
}

func fireTriggerURL(port int, target, body string, blocking bool) error {
	var last error
	id := uuid.NewString()
	for attempt := 1; attempt <= 5; attempt++ {
		conn, err := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(context.Background(), "tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
		if err != nil {
			last = err
			continue
		}
		var request bytes.Buffer
		fmt.Fprintf(&request, "POST %s HTTP/1.1\r\nHost: 127.0.0.1\r\nContent-Type: text/plain\r\nX-Trigger-UUID: %s\r\nContent-Length: %d\r\n\r\n%s", target, id, len(body), body)
		_, err = conn.Write(request.Bytes())
		if err != nil {
			last = err
			_ = conn.Close()
			continue
		}
		if !blocking {
			return conn.Close()
		}
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
		if err == nil {
			_ = resp.Body.Close()
			_ = conn.Close()
			if resp.StatusCode != http.StatusOK {
				return fmt.Errorf("HTTP %d", resp.StatusCode)
			}
			return nil
		}
		last = err
		_ = conn.Close()
		time.Sleep(100 * time.Millisecond)
	}
	return last
}

// triggerLoad is the outcome of a steady stream of triggers.
type triggerLoad struct {
	blocking, blockingFailed int
	async, asyncFailed       int
	longest                  time.Duration
	lastError                error
}

// fireTriggers fires a blocking and an asynchronous trigger every 100 ms until
// stop closes, and returns once every one of them has ended.
//
// target gives the path MistServer has configured for a handler at that moment.
func fireTriggers(port int, target func(handler string) string, stop <-chan struct{}) *triggerLoad {
	load := &triggerLoad{}
	var mu sync.Mutex
	var running sync.WaitGroup
	fire := func(path, body string, blocking bool) {
		running.Go(func() {
			started := time.Now()
			err := fireTriggerURL(port, target(path), body, blocking)
			took := time.Since(started)
			mu.Lock()
			defer mu.Unlock()
			load.longest = max(load.longest, took)
			if err != nil {
				load.lastError = err
			}
			switch {
			case blocking:
				load.blocking++
				if err != nil {
					load.blockingFailed++
				}
			default:
				load.async++
				if err != nil {
					load.asyncFailed++
				}
			}
		})
	}
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for i := 0; ; i++ {
		select {
		case <-stop:
			running.Wait()
			return load
		case <-ticker.C:
			fire("play_rewrite", fmt.Sprintf("live+stream-%d\n192.0.2.1\nHTTP\nhttp://edge.test/view/live+stream-%d.html", i, i), true)
			fire("stream_end", fmt.Sprintf("live+stream-%d", i), false)
		}
	}
}

// updateUnderLoad updates h to program while triggers arrive, from a second
// before the update until settle after the new program registered. It returns
// once Foghorn has recorded every asynchronous trigger of this load, or after
// ten seconds.
func (h *updatedHelmsman) updateUnderLoad(t *testing.T, program string, settle time.Duration) *triggerLoad {
	t.Helper()
	before := h.foghorn.durableCount()
	stop, ended := make(chan struct{}), make(chan *triggerLoad, 1)
	go func() { ended <- fireTriggers(h.port, h.mist.triggerPath, stop) }()
	time.Sleep(time.Second)
	h.update(t, program)
	h.awaitRegistration(t)
	time.Sleep(settle)
	close(stop)
	load := <-ended
	received := func() int { return h.foghorn.durableCount() - before }
	deadline := time.Now().Add(10 * time.Second)
	for received() < load.async-load.asyncFailed && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	t.Logf("blocking: %d of %d failed; asynchronous: %d of %d not sent, %d reached Foghorn; longest %s; %d process starts; last error %v",
		load.blockingFailed, load.blocking, load.asyncFailed, load.async, received(), load.longest.Round(time.Millisecond), h.starts.Load(), load.lastError)
	return load
}

// MistServer refuses playback when a blocking trigger finds no Helmsman, and
// never repeats an asynchronous one, so an update loses neither. Each update
// starts from the program the one before it started, and the supervisor sees
// one process throughout.
func TestSelfUpdateLosesNoTrigger(t *testing.T) {
	h := startHelmsman(t, os.Args[0], 20*time.Millisecond, 2*time.Second)
	h.foghorn.recordAfter = 500 * time.Millisecond
	sent := 0
	for range 2 {
		before := h.foghorn.durableCount()
		load := h.updateUnderLoad(t, os.Args[0], time.Second)
		if load.blockingFailed+load.asyncFailed != 0 {
			t.Errorf("%d blocking and %d asynchronous triggers failed during the update: %v", load.blockingFailed, load.asyncFailed, load.lastError)
		}
		sent += load.async
		if got := h.foghorn.durableCount(); got != sent {
			t.Errorf("Foghorn received %d of the %d asynchronous triggers", got-before, load.async)
		}
	}
	if got := h.starts.Load(); got != 1 {
		t.Errorf("the supervisor started Helmsman %d times, want once", got)
	}
}

// An updated program that ends at once is started again by the supervisor, at
// its pace, and not from the process that ended.
func TestSelfUpdateLeavesABrokenProgramToTheSupervisor(t *testing.T) {
	h := startHelmsman(t, os.Args[0], 0, 2*time.Second)
	runs := filepath.Join(t.TempDir(), "runs")
	broken := filepath.Join(t.TempDir(), "helmsman")
	script := "#!/bin/sh\n# " + inheritedListenersEnv + "\necho run >>'" + runs + "'\nexit 1\n"
	if err := os.WriteFile(broken, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	h.update(t, broken)
	count := func() int {
		body, _ := os.ReadFile(runs)
		return bytes.Count(body, []byte("run"))
	}
	deadline := time.Now().Add(20 * time.Second)
	for count() == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(time.Second)
	if got, starts := count(), h.starts.Load(); got != 1 || starts != 1 {
		t.Fatalf("the broken program ran %d times and the supervisor started %d processes before its delay, want 1 and 1", got, starts)
	}
	for h.starts.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if got := h.starts.Load(); got != 2 {
		t.Errorf("the supervisor started %d processes, want a second one after its delay", got)
	}
}
