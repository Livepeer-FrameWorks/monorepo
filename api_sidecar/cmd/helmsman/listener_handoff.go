package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/server"

	"golang.org/x/sys/unix"
)

// inheritedListenersEnv names the listening sockets a Helmsman takes over from
// the one it replaced, as "name=fd" pairs separated by commas. A program that
// contains this name takes them over; any other program would fail to bind the
// ports it inherited, so it is never started this way (see takesListeners).
const inheritedListenersEnv = "HELMSMAN_INHERITED_LISTENERS"

// listenerHandoff keeps Helmsman's listening sockets open while a self-update
// replaces the program. MistServer refuses playback and publishing when it
// cannot reach Helmsman and never repeats an asynchronous trigger, so its
// connections wait in the kernel's queue of the open socket until the new
// program accepts them.
type listenerHandoff struct {
	inherited map[string]net.Listener
	bound     []boundListener
	held      []heldListener
	// envFile is the file the supervisor sets the environment from, and
	// startEnv its content when this process started.
	envFile  string
	startEnv []byte
}

type boundListener struct {
	name string
	lis  net.Listener
}

type heldListener struct {
	name string
	file *os.File
}

// takeInheritedListeners adopts the sockets named in the environment and
// removes them from it. It runs before anything can start a child process,
// which would otherwise inherit them too.
func takeInheritedListeners(logger logging.Logger) *listenerHandoff {
	handoff := &listenerHandoff{inherited: map[string]net.Listener{}, envFile: server.EnvFilePathFor("helmsman")}
	handoff.startEnv = envFileContent(handoff.envFile)
	value := os.Getenv(inheritedListenersEnv)
	_ = os.Unsetenv(inheritedListenersEnv)
	for entry := range strings.SplitSeq(value, ",") {
		name, number, ok := strings.Cut(entry, "=")
		fd, err := strconv.Atoi(number)
		if !ok || err != nil || fd <= 2 {
			continue
		}
		syscall.CloseOnExec(fd)
		file := os.NewFile(uintptr(fd), name)
		lis, err := net.FileListener(file)
		_ = file.Close()
		if err != nil {
			logger.WithError(err).WithField("listener", name).Warn("Could not take over a listening socket; binding it again")
			continue
		}
		handoff.inherited[name] = lis
	}
	return handoff
}

// envFileContent is empty for a file that does not exist, as in a container.
func envFileContent(path string) []byte {
	body, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	return body
}

// listen returns the inherited socket called name if it is bound to
// bindAddr:port, and binds a new one otherwise.
func (h *listenerHandoff) listen(name, bindAddr, port string) (net.Listener, error) {
	lis := h.inherited[name]
	delete(h.inherited, name)
	if lis != nil && !boundTo(lis.Addr(), bindAddr, port) {
		_ = lis.Close()
		lis = nil
	}
	if lis == nil {
		var err error
		if lis, err = server.ListenTCP(bindAddr, port, false); err != nil {
			return nil, fmt.Errorf("listener %s: %w", name, err)
		}
	}
	h.bound = append(h.bound, boundListener{name, lis})
	return lis, nil
}

// boundTo reports whether addr is what a listener on bindAddr:port binds.
func boundTo(addr net.Addr, bindAddr, port string) bool {
	tcp, ok := addr.(*net.TCPAddr)
	if !ok {
		return false
	}
	want, err := net.ResolveTCPAddr("tcp", net.JoinHostPort(bindAddr, port))
	if err != nil || want.Port != tcp.Port {
		return false
	}
	if want.IP == nil || want.IP.IsUnspecified() {
		return tcp.IP.IsUnspecified()
	}
	return want.IP.Equal(tcp.IP)
}

// hold keeps every bound socket open after its server closes it.
func (h *listenerHandoff) hold() error {
	for _, bound := range h.bound {
		tcp, ok := bound.lis.(*net.TCPListener)
		if !ok {
			return fmt.Errorf("listener %s is not a TCP socket", bound.name)
		}
		file, err := tcp.File()
		if err != nil {
			return fmt.Errorf("listener %s: %w", bound.name, err)
		}
		h.held = append(h.held, heldListener{bound.name, file})
	}
	return nil
}

// replaceProcess runs the program at path in this process, with the held
// sockets. The process keeps its ID, so the supervisor sees no exit; if the new
// program ends, the supervisor starts it again without them. It returns only
// when the program was not started.
//
// stop is the channel that receives the supervisor's stop signals. A stop that
// arrived is left to the caller, because the new program would not learn of it.
func (h *listenerHandoff) replaceProcess(path string, stop chan os.Signal) error {
	if len(h.held) == 0 {
		return errors.New("no listening socket is held")
	}
	takes, err := takesListeners(path)
	if err != nil {
		return err
	}
	if !takes {
		return errors.New("the installed program does not take over listening sockets")
	}
	// The new program gets this process's environment. Only the supervisor
	// reads a changed file the way it did at the start.
	if !bytes.Equal(envFileContent(h.envFile), h.startEnv) {
		return fmt.Errorf("%s changed since this process started", h.envFile)
	}
	entries := make([]string, 0, len(h.held))
	for _, held := range h.held {
		raw, err := held.file.SyscallConn()
		if err != nil {
			return err
		}
		var fd int
		var flagErr error
		if err := raw.Control(func(descriptor uintptr) {
			fd = int(descriptor)
			_, flagErr = unix.FcntlInt(descriptor, unix.F_SETFD, 0)
		}); err != nil {
			return err
		}
		if flagErr != nil {
			return fmt.Errorf("listener %s: %w", held.name, flagErr)
		}
		entries = append(entries, held.name+"="+strconv.Itoa(fd))
	}
	env := append(os.Environ(), inheritedListenersEnv+"="+strings.Join(entries, ","))

	// From here on a stop signal ends the process, as it does before a new
	// program handles signals.
	signal.Reset(syscall.SIGINT, syscall.SIGTERM)
	select {
	case sig := <-stop:
		return fmt.Errorf("stopped by %s", sig)
	default:
	}
	return fmt.Errorf("start %s: %w", path, syscall.Exec(path, os.Args, env))
}

// takesListeners reports whether the program at path knows
// inheritedListenersEnv. An update can also install an older version.
func takesListeners(path string) (bool, error) {
	file, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer file.Close()
	name := []byte(inheritedListenersEnv)
	buf := make([]byte, 1<<20)
	kept := 0
	for {
		n, err := file.Read(buf[kept:])
		if bytes.Contains(buf[:kept+n], name) {
			return true, nil
		}
		if errors.Is(err, io.EOF) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		// The end of this part can be the start of the name.
		tail := min(kept+n, len(name)-1)
		copy(buf, buf[kept+n-tail:kept+n])
		kept = tail
	}
}
