// Package methodaccess checks, over a running gRPC server, that every method of
// a service keeps one customer's credentials away from another customer's data.
//
// Methods come from the server's own service descriptors, so a new method fails
// the check until it is proven or listed.
package methodaccess

import (
	"context"
	"fmt"
	"net"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/auth"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
)

const (
	// TenantA is the customer whose credentials call the server.
	TenantA = "aaaaaaaa-0000-4000-8000-00000000000a"
	// TenantB owns the data the calls ask for.
	TenantB = "bbbbbbbb-0000-4000-8000-00000000000b"
	// ObjectID fills every other identifier of a generated request.
	ObjectID = "cccccccc-0000-4000-8000-00000000000c"

	userID       = "dddddddd-0000-4000-8000-00000000000d"
	sessionID    = "eeeeeeee-0000-4000-8000-00000000000e"
	serviceToken = "methodaccess-service-token"
	jwtSecret    = "methodaccess-jwt-secret"
)

// permissions are every scope an API token can hold, so that a refusal is about
// the tenant and not about a missing scope.
var permissions = []string{
	"account:read", "account:write", "analytics:read", "billing:read", "billing:write",
	"infrastructure:read", "infrastructure:write", "streams:read", "streams:write",
}

// ServiceToken and JWTSecret are the credentials the server under test accepts.
func ServiceToken() string { return serviceToken }

// JWTSecret is the key the server under test validates user tokens with.
func JWTSecret() []byte { return []byte(jwtSecret) }

// ValidateSession accepts every session of the generated tokens.
func ValidateSession(context.Context, string) error { return nil }

// Kind says why a method needs no two-customer proof.
type Kind string

const (
	// ServiceOnly methods must refuse a customer's and an operator's session.
	ServiceOnly Kind = "service-only"
	// OperatorOnly methods must refuse a customer's session.
	OperatorOnly Kind = "operator-only"
	// Public methods return the same data to every caller, or act only on the
	// credential or secret the request itself carries.
	Public Kind = "public"
)

// Listed is a group of methods without a two-customer proof, and why.
type Listed struct {
	Kind    Kind
	Reason  string
	Methods []string
}

// Check describes one server.
type Check struct {
	Server *grpc.Server
	// Audience is the server's name in delegated API-token and wallet assertions.
	Audience string
	// Recorder is the database behind the server's handlers.
	Recorder *Recorder
	Listed   []Listed
	// MaxListed is the number of listed methods. Lower it when a method leaves
	// the list; a new method gets a proof instead of a higher number.
	MaxListed int
	// Requests replaces the generated request of a method whose validation the
	// generated one does not pass.
	Requests map[string]proto.Message
	// Proofs are the dedicated two-customer tests of methods whose ownership
	// check is not a tenant_id in the request or in the first statement.
	Proofs map[string]func(t *testing.T)
}

// Recover turns a handler panic into an error. Handlers under test run without
// their clients, so passing the access check may reach a nil one. It goes last
// in the server's interceptor chain.
func Recover(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (resp any, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = status.Errorf(codes.Internal, "handler panic: %v", recovered)
		}
	}()
	return handler(ctx, req)
}

// Run checks every unary and streaming method the server registers, except gRPC
// health and reflection.
func Run(t *testing.T, check Check) {
	t.Helper()
	listed := map[string]Listed{}
	for _, group := range check.Listed {
		if strings.TrimSpace(group.Reason) == "" {
			t.Errorf("%s group %v has no reason", group.Kind, group.Methods)
		}
		for _, method := range group.Methods {
			if _, dup := listed[method]; dup {
				t.Errorf("%s is listed twice", method)
			}
			listed[method] = group
		}
	}
	if len(listed) != check.MaxListed {
		t.Errorf("%d methods are listed without a two-customer proof, MaxListed is %d: lower it when the list shrinks, prove a new method instead of listing it", len(listed), check.MaxListed)
	}

	client := serve(t, check.Server)
	methods := Methods(check.Server)
	for _, method := range methods {
		group, isListed := listed[method]
		proof := check.Proofs[method]
		if isListed && proof != nil {
			t.Errorf("%s has a proof and is still listed as %s", method, group.Kind)
		}
		t.Run(strings.TrimPrefix(method, "/"), func(t *testing.T) {
			switch {
			case proof != nil:
				proof(t)
			case isListed:
				checkListed(t, client, check, method, group)
			default:
				checkTwoCustomers(t, client, check, method)
			}
		})
	}
	for method := range listed {
		if !slices.Contains(methods, method) {
			t.Errorf("listed method %s does not exist", method)
		}
	}
	for method := range check.Proofs {
		if !slices.Contains(methods, method) {
			t.Errorf("proof for %s, which does not exist", method)
		}
	}
	for method := range check.Requests {
		if !slices.Contains(methods, method) {
			t.Errorf("request for %s, which does not exist", method)
		}
	}
}

// Methods returns the full names of the server's methods.
func Methods(server *grpc.Server) []string {
	var methods []string
	for service, info := range server.GetServiceInfo() {
		if strings.HasPrefix(service, "grpc.") {
			continue
		}
		for _, method := range info.Methods {
			methods = append(methods, "/"+service+"/"+method.Name)
		}
	}
	sort.Strings(methods)
	return methods
}

func checkListed(t *testing.T, client *grpc.ClientConn, check Check, method string, group Listed) {
	t.Helper()
	credentials := map[string]string{}
	switch group.Kind {
	case ServiceOnly:
		credentials["customer session"] = customerSession(t)
		credentials["operator session"] = operatorSession(t)
	case OperatorOnly:
		credentials["customer session"] = customerSession(t)
	case Public:
		// The data is the same for every caller, but a request that names a
		// tenant is still held to the caller's own.
		if foreign := request(t, check, method, TenantB); setTenant(foreign, TenantB) {
			if err := invoke(client, method, foreign, customerSession(t)); status.Code(err) != codes.PermissionDenied {
				t.Errorf("%s method took the tenant_id of customer B from customer A: %v", group.Kind, err)
			}
		}
		return
	default:
		t.Fatalf("unknown kind %q", group.Kind)
	}
	for name, token := range credentials {
		check.Recorder.reset()
		err := invoke(client, method, request(t, check, method, TenantA), token)
		if code := status.Code(err); code != codes.PermissionDenied && code != codes.Unauthenticated {
			t.Errorf("%s method let a %s through: %v", group.Kind, name, err)
		}
		if ran := check.Recorder.recorded(); len(ran) > 0 {
			t.Errorf("%s method read the database for a %s: %s", group.Kind, name, ran[0])
		}
	}
}

// checkTwoCustomers proves a method for customer A's credentials. A request
// that names customer B is refused before the database is read, while the same
// credentials may call the method for A. A request that names no customer
// reaches the database with A's tenant in its first statement, or not at all.
func checkTwoCustomers(t *testing.T, client *grpc.ClientConn, check Check, method string) {
	t.Helper()
	session := customerSession(t)
	foreign := request(t, check, method, TenantB)
	named := setTenant(foreign, TenantB)
	if named {
		credentials := map[string]string{"customer session": session}
		if check.Audience != "" {
			credentials["API token"] = apiToken(t, check.Audience)
			credentials["wallet"] = wallet(t, check.Audience)
		}
		for name, token := range credentials {
			check.Recorder.reset()
			err := invoke(client, method, foreign, token)
			if status.Code(err) != codes.PermissionDenied {
				t.Errorf("%s of customer A, tenant_id of customer B: %v, want PermissionDenied", name, err)
			}
			if ran := check.Recorder.recorded(); len(ran) > 0 {
				t.Errorf("%s of customer A reached the database with the tenant_id of customer B: %s", name, ran[0])
			}
		}
		if err := invoke(client, method, foreign, serviceToken); status.Code(err) == codes.PermissionDenied {
			t.Errorf("service call for customer B: %v", err)
		}
	}

	if err := invoke(client, method, request(t, check, method, TenantA), session); status.Code(err) == codes.PermissionDenied {
		t.Fatalf("customer A is refused for its own tenant (%v): list the method as service-only or operator-only", err)
	}

	check.Recorder.reset()
	err := invoke(client, method, request(t, check, method, ""), session)
	ran := check.Recorder.recorded()
	if len(ran) == 0 {
		if err == nil {
			t.Errorf("customer A got an answer without naming a tenant, and no statement shows whose data it is: add a proof or list the method")
		} else if !named {
			t.Errorf("no statement ran, so nothing shows whose object the method reads (%v): add a request that passes validation, a proof, or list the method", err)
		}
		return
	}
	if !ran[0].carries(TenantA) {
		t.Errorf("first statement for customer A is not bound to its tenant: %s", ran[0])
	}
}

func request(t *testing.T, check Check, method, tenantID string) proto.Message {
	t.Helper()
	if sample, ok := check.Requests[method]; ok {
		message := proto.Clone(sample)
		setTenant(message, tenantID)
		return message
	}
	message, err := Request(method, tenantID)
	if err != nil {
		t.Fatal(err)
	}
	return message
}

// Request is the generated request Run sends to method, naming tenantID, or no
// tenant when tenantID is empty.
func Request(method, tenantID string) (proto.Message, error) {
	message, err := newMessage(method, protoreflect.MethodDescriptor.Input)
	if err != nil {
		return nil, err
	}
	fill(message.ProtoReflect(), 0)
	setTenant(message, tenantID)
	return message, nil
}

func newMessage(method string, side func(protoreflect.MethodDescriptor) protoreflect.MessageDescriptor) (proto.Message, error) {
	service, name, _ := strings.Cut(strings.TrimPrefix(method, "/"), "/")
	descriptor, err := protoregistry.GlobalFiles.FindDescriptorByName(protoreflect.FullName(service + "." + name))
	if err != nil {
		return nil, fmt.Errorf("descriptor of %s: %w", method, err)
	}
	methodDescriptor, ok := descriptor.(protoreflect.MethodDescriptor)
	if !ok {
		return nil, fmt.Errorf("%s is no method", method)
	}
	messageType, err := protoregistry.GlobalTypes.FindMessageByName(side(methodDescriptor).FullName())
	if err != nil {
		return nil, fmt.Errorf("message of %s: %w", method, err)
	}
	return messageType.New().Interface(), nil
}

// fill sets required-looking scalar fields. Optional fields and oneofs stay
// unset: they select variants of a request, and a filled one rarely validates.
func fill(message protoreflect.Message, depth int) {
	fields := message.Descriptor().Fields()
	for i := range fields.Len() {
		field := fields.Get(i)
		if field.ContainingOneof() != nil {
			continue
		}
		if field.IsList() {
			if field.Kind() == protoreflect.StringKind {
				message.Mutable(field).List().Append(protoreflect.ValueOfString(ObjectID))
			}
			continue
		}
		if field.IsMap() {
			continue
		}
		switch field.Kind() {
		case protoreflect.StringKind:
			message.Set(field, protoreflect.ValueOfString(ObjectID))
		case protoreflect.Int32Kind:
			message.Set(field, protoreflect.ValueOfInt32(1))
		case protoreflect.Int64Kind:
			message.Set(field, protoreflect.ValueOfInt64(1))
		case protoreflect.EnumKind:
			if field.Enum().Values().Len() > 1 {
				message.Set(field, protoreflect.ValueOfEnum(field.Enum().Values().Get(1).Number()))
			}
		case protoreflect.MessageKind:
			if depth < 2 && !strings.HasPrefix(string(field.Message().FullName()), "google.protobuf.") && !strings.HasSuffix(string(field.Message().Name()), "PaginationRequest") && field.Message().Name() != "TimeRange" {
				fill(message.Mutable(field).Message(), depth+1)
			}
		default:
		}
	}
}

func setTenant(message proto.Message, tenantID string) bool {
	reflected := message.ProtoReflect()
	field := reflected.Descriptor().Fields().ByName("tenant_id")
	if field == nil || field.Kind() != protoreflect.StringKind || field.IsList() {
		return false
	}
	if tenantID == "" {
		reflected.Clear(field)
		return true
	}
	reflected.Set(field, protoreflect.ValueOfString(tenantID))
	return true
}

func serve(t *testing.T, server *grpc.Server) *grpc.ClientConn {
	t.Helper()
	listener := bufconn.Listen(1 << 20)
	served := make(chan error, 1)
	go func() { served <- server.Serve(listener) }()
	client, err := grpc.NewClient("passthrough:///methodaccess",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpcutil.ReplicaClientKeepalive(),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return listener.DialContext(ctx) }))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := client.Close(); err != nil {
			t.Errorf("close client: %v", err)
		}
		server.Stop()
		if err := <-served; err != nil {
			t.Errorf("serve: %v", err)
		}
	})
	return client
}

func invoke(client *grpc.ClientConn, method string, message proto.Message, token string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ctx = metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+token)
	response, err := newMessage(method, protoreflect.MethodDescriptor.Output)
	if err != nil {
		return err
	}
	return client.Invoke(ctx, method, message, response)
}

func customerSession(t *testing.T) string {
	t.Helper()
	return sessionToken(t, nil)
}

func operatorSession(t *testing.T) string {
	t.Helper()
	return sessionToken(t, []string{auth.RolePlatformOperator})
}

func sessionToken(t *testing.T, roles []string) string {
	t.Helper()
	token, err := auth.GenerateNamedSessionJWT(userID, TenantA, "owner@example.com", "owner", roles, sessionID, time.Now(), time.Now().Add(time.Hour), JWTSecret())
	if err != nil {
		t.Fatal(err)
	}
	return token
}

func apiToken(t *testing.T, audience string) string {
	t.Helper()
	token, err := auth.GenerateDelegatedAPITokenJWT(userID, TenantA, "owner@example.com", "owner", "token-a", permissions, audience, JWTSecret())
	if err != nil {
		t.Fatal(err)
	}
	return token
}

func wallet(t *testing.T, audience string) string {
	t.Helper()
	token, err := auth.GenerateDelegatedWalletJWT(userID, TenantA, "owner@example.com", "owner", "0x00000000000000000000000000000000000000aa", audience, time.Now().Add(time.Hour), JWTSecret())
	if err != nil {
		t.Fatal(err)
	}
	return token
}
