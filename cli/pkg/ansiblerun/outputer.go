package ansiblerun

import (
	"bufio"
	"context"
	"errors"
	"io"
	"strconv"
	"strings"
	"sync"
	"time"

	goansible_result "github.com/apenella/go-ansible/v2/pkg/execute/result"
)

// LineOutputer streams ansible-playbook's combined output line-by-line through
// a caller-supplied writer. The CLI's Tier-U formatter layers on top by
// wrapping an io.Writer that prefixes or colorizes each line.
//
// A Prefix (if set) is emitted before each line, allowing the CLI to tag
// playbook output without consuming context from upstream pipes.
type LineOutputer struct {
	// W is the destination. Required; typically os.Stdout or a Tier-U
	// formatting wrapper.
	W io.Writer

	// Prefix is prepended to each line (no trailing space; set your own if
	// you want spacing). Empty means raw passthrough.
	Prefix string
}

// Print satisfies goansible_result.ResultsOutputer. It reads from reader one
// line at a time and flushes each line to the caller's writer as soon as it
// arrives, preserving the real-time feel of ansible-playbook output.
func (o *LineOutputer) Print(ctx context.Context, reader io.Reader, _ io.Writer, _ ...goansible_result.OptionsFunc) error {
	return streamLines(ctx, reader, o.W, o.Prefix, nil)
}

// passthroughOutputer writes each line unchanged to the writer Execute chose
// for the stream.
type passthroughOutputer struct{}

func (passthroughOutputer) Print(ctx context.Context, reader io.Reader, writer io.Writer, _ ...goansible_result.OptionsFunc) error {
	return streamLines(ctx, reader, writer, "", nil)
}

// outputChunkBytes bounds the memory one line takes: a longer line is copied
// in pieces of this size.
const outputChunkBytes = 64 * 1024

// streamLines copies reader to dst line by line, each line after prefix and
// ended by a newline, and passes each line to onLine first. A line longer than
// outputChunkBytes is copied whole, in pieces, but onLine gets only its first
// piece. A nil dst discards the output; it still reads to the end.
func streamLines(ctx context.Context, reader io.Reader, dst io.Writer, prefix string, onLine func(line string)) error {
	if dst == nil {
		dst = io.Discard
	}
	lines := bufio.NewReaderSize(reader, outputChunkBytes)
	var out []byte
	inLine := false
	for {
		chunk, more, err := lines.ReadLine()
		if errors.Is(err, io.EOF) {
			if inLine {
				_, err = io.WriteString(dst, "\n")
				return err
			}
			return nil
		}
		if err != nil {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		out = out[:0]
		if !inLine {
			if onLine != nil {
				onLine(string(chunk))
			}
			out = append(out, prefix...)
		}
		out = append(out, chunk...)
		if !more {
			out = append(out, '\n')
		}
		if _, err := dst.Write(out); err != nil {
			return err
		}
		inLine = more
	}
}

// cancelledOutputGrace is how long a cancelled playbook's remaining output is
// read. Its children can hold its output open long after it was killed.
const cancelledOutputGrace = 2 * time.Second

// drainingOutputer runs another outputer and then reads whatever that one left
// unread. A playbook whose output nobody reads blocks once the pipe is full,
// and go-ansible waits for both output streams before it waits for the
// process, so an outputer that stops early would hang the run. observer sees
// all output, drained output included; its errors do not stop the reading.
//
// Print always returns nil, so that go-ansible reaps the process and reports
// its exit status. err returns what the outputer failed with.
type drainingOutputer struct {
	delegate goansible_result.ResultsOutputer
	observer io.Writer

	mu     sync.Mutex
	failed []error
}

func (o *drainingOutputer) Print(ctx context.Context, reader io.Reader, writer io.Writer, options ...goansible_result.OptionsFunc) error {
	if pipe, ok := reader.(interface{ SetReadDeadline(time.Time) error }); ok {
		stop := context.AfterFunc(ctx, func() {
			_ = pipe.SetReadDeadline(time.Now().Add(cancelledOutputGrace)) //nolint:errcheck // without deadlines the reading ends when the pipe closes
		})
		defer stop()
	}
	observed := &observedReader{reader: reader, observer: o.observer}
	err := o.delegate.Print(ctx, observed, writer, options...)
	if drainErr := observed.drain(ctx); err == nil {
		err = drainErr
	}
	if err != nil {
		o.mu.Lock()
		o.failed = append(o.failed, err)
		o.mu.Unlock()
	}
	return nil
}

func (o *drainingOutputer) err() error {
	o.mu.Lock()
	defer o.mu.Unlock()
	return errors.Join(o.failed...)
}

// observedReader passes everything read from reader to observer as well.
type observedReader struct {
	reader   io.Reader
	observer io.Writer
}

func (r *observedReader) Read(p []byte) (int, error) {
	n, err := r.reader.Read(p)
	if n > 0 {
		_, _ = r.observer.Write(p[:n]) //nolint:errcheck // a failed observer must not stop the reading
	}
	return n, err
}

// drain reads to the end of the output. It stops when ctx is cancelled, which
// kills the process; when the output cannot be read it closes it, so a process
// still writing fails instead of blocking.
func (r *observedReader) drain(ctx context.Context) error {
	buf := make([]byte, 32*1024)
	for ctx.Err() == nil {
		_, err := r.Read(buf)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			if closer, ok := r.reader.(io.Closer); ok && ctx.Err() == nil {
				_ = closer.Close()
			}
			return err
		}
	}
	return nil
}

// RecapHost is the parsed PLAY RECAP summary for one Ansible host.
type RecapHost struct {
	Changed int
}

// RecapOutputer captures PLAY RECAP counts and the task names associated with
// changed host results. When W is nil it parses silently for preflight checks.
type RecapOutputer struct {
	W            io.Writer
	Prefix       string
	Hosts        map[string]RecapHost
	ChangedTasks map[string][]string
}

func (o *RecapOutputer) Print(ctx context.Context, reader io.Reader, _ io.Writer, _ ...goansible_result.OptionsFunc) error {
	currentTask := ""
	// Banners, changed results and recap lines are recognized by how they
	// start and are far shorter than the piece of a long line passed here.
	return streamLines(ctx, reader, o.W, o.Prefix, func(line string) {
		if task, ok := parseTaskLine(line); ok {
			currentTask = task
		}
		if host, ok := parseChangedHost(line); ok && currentTask != "" {
			if o.ChangedTasks == nil {
				o.ChangedTasks = map[string][]string{}
			}
			if !containsString(o.ChangedTasks[host], currentTask) {
				o.ChangedTasks[host] = append(o.ChangedTasks[host], currentTask)
			}
		}
		if host, recap, ok := parseRecapLine(line); ok {
			if o.Hosts == nil {
				o.Hosts = map[string]RecapHost{}
			}
			o.Hosts[host] = recap
		}
	})
}

func (o *RecapOutputer) Tasks() []string {
	if o == nil {
		return nil
	}
	var tasks []string
	for _, hostTasks := range o.ChangedTasks {
		for _, task := range hostTasks {
			if !containsString(tasks, task) {
				tasks = append(tasks, task)
			}
		}
	}
	return tasks
}

// parseTaskLine returns the task name of a TASK or RUNNING HANDLER banner,
// without its role prefix. Handlers count as tasks so a changed handler
// result is attributed to the handler, not to the task that notified it.
func parseTaskLine(line string) (string, bool) {
	line = strings.TrimSpace(line)
	prefix := ""
	for _, candidate := range []string{"TASK [", "RUNNING HANDLER ["} {
		if strings.HasPrefix(line, candidate) {
			prefix = candidate
			break
		}
	}
	if prefix == "" {
		return "", false
	}
	end := strings.Index(line[len(prefix):], "]")
	if end < 0 {
		return "", false
	}
	task := strings.TrimSpace(line[len(prefix) : len(prefix)+end])
	if roleSep := strings.LastIndex(task, " : "); roleSep >= 0 {
		task = strings.TrimSpace(task[roleSep+3:])
	}
	return task, task != ""
}

func parseChangedHost(line string) (string, bool) {
	line = strings.TrimSpace(line)
	if !strings.HasPrefix(line, "changed: [") {
		return "", false
	}
	rest := line[len("changed: ["):]
	end := strings.Index(rest, "]")
	if end < 0 {
		return "", false
	}
	host := strings.TrimSpace(rest[:end])
	return host, host != ""
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func (o *RecapOutputer) HasRecap() bool {
	return o != nil && len(o.Hosts) > 0
}

func (o *RecapOutputer) Changed() bool {
	if o == nil {
		return false
	}
	for _, host := range o.Hosts {
		if host.Changed > 0 {
			return true
		}
	}
	return false
}

func parseRecapLine(line string) (string, RecapHost, bool) {
	before, after, ok := strings.Cut(strings.TrimSpace(line), ":")
	if !ok {
		return "", RecapHost{}, false
	}
	host := strings.TrimSpace(before)
	if host == "" {
		return "", RecapHost{}, false
	}
	recap := RecapHost{}
	foundChanged := false
	for _, field := range strings.Fields(after) {
		key, value, ok := strings.Cut(field, "=")
		if !ok || key != "changed" {
			continue
		}
		changed, err := strconv.Atoi(value)
		if err != nil {
			return "", RecapHost{}, false
		}
		recap.Changed = changed
		foundChanged = true
	}
	if !foundChanged {
		return "", RecapHost{}, false
	}
	return host, recap, true
}
