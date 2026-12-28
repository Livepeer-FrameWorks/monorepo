package grpc

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/testutil/methodaccess"
	grpcpkg "google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

// TestCountQueriesEndWithTheirHandler calls every Periscope method with a
// database that refuses each statement at once, except the COUNT a handler
// starts with countAsync: that one holds until its context ends. The context
// stays open while the check runs, so a count goroutine still alive when the
// handler returns is a query that outlives its RPC.
func TestCountQueriesEndWithTheirHandler(t *testing.T) {
	countFrame := countAsyncFrame()
	services := &capturedServices{}
	registerPeriscopeServices(services, &PeriscopeServer{
		clickhouse: sql.OpenDB(heldCountConnector{countFrame}),
		logger:     logging.NewLogger(),
	})

	// Every call shares one context that ends with the test, so a count left
	// behind by one method stays held and never hides a later method's. The
	// timeout only frees a handler that waits on its own held count.
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)
	ctx = context.WithValue(ctx, ctxkeys.KeyTenantID, methodaccess.TenantA)

	for _, service := range services.services {
		for _, method := range service.desc.Methods {
			fullMethod := "/" + service.desc.ServiceName + "/" + method.MethodName
			t.Run(strings.TrimPrefix(fullMethod, "/"), func(t *testing.T) {
				request, err := methodaccess.Request(fullMethod, methodaccess.TenantA)
				if err != nil {
					t.Fatal(err)
				}

				before := goroutinesIn(countFrame)
				callHandler(ctx, service.impl, method, request)
				// A count signals its end just before its goroutine exits. One the
				// handler left behind is held until the test ends.
				alive := goroutinesIn(countFrame) - before
				for deadline := time.Now().Add(2 * time.Second); alive > 0 && time.Now().Before(deadline); {
					time.Sleep(time.Millisecond)
					alive = goroutinesIn(countFrame) - before
				}
				if alive > 0 {
					t.Errorf("%d count queries still run after %s returned", alive, method.MethodName)
				}
			})
		}
	}
}

// countAsyncFrame names the goroutine countAsync starts in a stack dump.
func countAsyncFrame() string {
	return runtime.FuncForPC(reflect.ValueOf((*PeriscopeServer).countAsync).Pointer()).Name() + ".func"
}

type capturedService struct {
	desc *grpcpkg.ServiceDesc
	impl any
}

type capturedServices struct{ services []capturedService }

func (c *capturedServices) RegisterService(desc *grpcpkg.ServiceDesc, impl any) {
	c.services = append(c.services, capturedService{desc, impl})
}

// callHandler runs one unary handler. Handlers reach clients this test leaves
// nil, so a panic counts as the handler returning.
func callHandler(ctx context.Context, impl any, method grpcpkg.MethodDesc, request proto.Message) {
	defer func() { _ = recover() }()
	_, _ = method.Handler(impl, ctx, func(into any) error {
		proto.Merge(into.(proto.Message), request)
		return nil
	}, nil)
}

func goroutinesIn(frame string) int {
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			buf = buf[:n]
			break
		}
		buf = make([]byte, 2*len(buf))
	}
	count := 0
	for _, stack := range strings.Split(string(buf), "\n\n") {
		if strings.Contains(stack, frame) {
			count++
		}
	}
	return count
}

var errStatementRefused = errors.New("statement refused")

// heldCountConnector opens connections that refuse every statement at once,
// except one issued from a goroutine whose stack holds countFrame: that one
// blocks until its context ends.
type heldCountConnector struct{ countFrame string }

func (c heldCountConnector) Connect(context.Context) (driver.Conn, error) {
	return heldCountConn(c), nil
}
func (heldCountConnector) Driver() driver.Driver { return heldCountDriver{} }

type heldCountDriver struct{}

func (heldCountDriver) Open(string) (driver.Conn, error) {
	return nil, errors.New("open through heldCountConnector")
}

type heldCountConn struct{ countFrame string }

func (heldCountConn) Prepare(string) (driver.Stmt, error) { return nil, errStatementRefused }
func (heldCountConn) Close() error                        { return nil }
func (heldCountConn) Begin() (driver.Tx, error)           { return nil, errStatementRefused }
func (c heldCountConn) QueryContext(ctx context.Context, _ string, _ []driver.NamedValue) (driver.Rows, error) {
	if strings.Contains(currentStack(), c.countFrame) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return nil, errStatementRefused
}
func (heldCountConn) ExecContext(context.Context, string, []driver.NamedValue) (driver.Result, error) {
	return nil, errStatementRefused
}

// CheckNamedValue accepts every argument type, as the ClickHouse driver does
// for slices and times.
func (heldCountConn) CheckNamedValue(*driver.NamedValue) error { return nil }

func currentStack() string {
	buf := make([]byte, 64<<10)
	return string(buf[:runtime.Stack(buf, false)])
}
