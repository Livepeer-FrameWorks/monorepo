package grpc

import (
	"context"
	"errors"
	"slices"
	"testing"

	"frameworks/api_analytics_query/internal/metrics"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/globalid"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/testutil/methodaccess"
	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
	grpclib "google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// Every request that names a stream names it by UUID. Anything else, a Relay
// global ID included, is the caller's mistake; it must be refused before
// ClickHouse turns it into an opaque Internal error.
func TestMalformedStreamIDsStopBeforeTheHandler(t *testing.T) {
	recorder := &methodaccess.Recorder{}
	interceptors := periscopeUnaryInterceptors(GRPCServerConfig{
		ReplayDB: recorder.DB(), Logger: logging.NewLogger(), Metrics: &metrics.Metrics{},
		ServiceToken: methodaccess.ServiceToken(), JWTSecret: methodaccess.JWTSecret(), ValidateSession: methodaccess.ValidateSession,
	})
	server := grpclib.NewServer()
	registerPeriscopeServices(server, &PeriscopeServer{})
	ctx := metadata.NewIncomingContext(t.Context(), metadata.Pairs("authorization", "Bearer "+methodaccess.ServiceToken()))
	reached := func(method string, request proto.Message) (bool, error) {
		handled := false
		var handler grpclib.UnaryHandler = func(context.Context, any) (any, error) {
			handled = true
			return nil, nil
		}
		for _, interceptor := range slices.Backward(interceptors) {
			next := handler
			handler = func(ctx context.Context, req any) (any, error) {
				return interceptor(ctx, req, &grpclib.UnaryServerInfo{FullMethod: method}, next)
			}
		}
		_, err := handler(ctx, request)
		return handled, err
	}

	checked := 0
	for _, method := range methodaccess.Methods(server) {
		request, err := methodaccess.Request(method, methodaccess.TenantA)
		if err != nil {
			t.Fatal(err)
		}
		message := request.ProtoReflect()
		for _, name := range []protoreflect.Name{"stream_id", "stream_ids"} {
			field := message.Descriptor().Fields().ByName(name)
			if field == nil {
				continue
			}
			checked++
			set := func(id string) {
				if field.IsList() {
					message.Clear(field)
					message.Mutable(field).List().Append(protoreflect.ValueOfString(id))
					return
				}
				message.Set(field, protoreflect.ValueOfString(id))
			}
			set(methodaccess.ObjectID)
			if handled, err := reached(method, request); !handled {
				t.Errorf("%s: a well-formed %s did not reach the handler: %v", method, name, err)
			}
			set(globalid.Encode(globalid.TypeStream, methodaccess.ObjectID))
			if handled, err := reached(method, request); handled || status.Code(err) != codes.InvalidArgument {
				t.Errorf("%s: a malformed %s reached the handler = %t, %v", method, name, handled, err)
			}
		}
	}
	if checked == 0 {
		t.Fatal("no method names a stream")
	}
}

// Server-side failures are sanitized for the caller, so the interceptor is the
// only place their cause is recorded; client refusals stay at debug.
func TestUnaryInterceptorLogsServerSideCauseBeforeSanitizing(t *testing.T) {
	logger, hook := logtest.NewNullLogger()
	logger.SetLevel(logrus.InfoLevel)
	intercept := unaryInterceptor(logger)
	info := &grpclib.UnaryServerInfo{FullMethod: "/periscope.TrackAnalyticsService/GetTrackListEvents"}

	cause := status.Error(codes.Internal, "database error: cannot parse UUID")
	_, err := intercept(context.Background(), nil, info, func(context.Context, any) (any, error) { return nil, cause })
	if status.Convert(err).Message() == status.Convert(cause).Message() {
		t.Fatalf("caller must receive the sanitized error, got %q", status.Convert(err).Message())
	}
	entry := hook.LastEntry()
	if entry == nil || entry.Level != logrus.WarnLevel {
		t.Fatalf("server-side failure not logged at warn: %+v", entry)
	}
	if loggedErr, _ := entry.Data["error"].(error); !errors.Is(loggedErr, cause) {
		t.Fatalf("logged error = %v, want the unsanitized cause", entry.Data["error"])
	}

	hook.Reset()
	_, _ = intercept(context.Background(), nil, info, func(context.Context, any) (any, error) {
		return nil, status.Error(codes.InvalidArgument, "stream_id must be a UUID")
	})
	if len(hook.AllEntries()) != 0 {
		t.Fatalf("client refusal logged above debug: %+v", hook.AllEntries())
	}
}
