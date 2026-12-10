package federation

import (
	"context"
	"fmt"
	"strings"
	"testing"

	foghornfederationpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_federation"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// callFederationUnary invokes a unary method through the service descriptor's
// own handler, as the gRPC server does, with a request whose caller-cluster
// claim (when the method has one) is set to claimed.
func callFederationUnary(srv *FederationServer, ctx context.Context, method grpc.MethodDesc, claimed string) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("handler panicked: %v", r)
		}
	}()
	dec := func(in any) error {
		msg, ok := in.(proto.Message)
		if !ok {
			return fmt.Errorf("request %T is not a proto message", in)
		}
		if field := federationCallerClaimField(method.MethodName); field != "" {
			setStringField(msg, field, claimed)
		}
		return nil
	}
	_, err = method.Handler(srv, ctx, dec, nil)
	return err
}

func setStringField(msg proto.Message, name, value string) {
	m := msg.ProtoReflect()
	fd := m.Descriptor().Fields().ByName(protoreflect.Name(name))
	if fd == nil {
		panic(fmt.Sprintf("%s has no field %s", m.Descriptor().FullName(), name))
	}
	m.Set(fd, protoreflect.ValueOfString(value))
}

func unaryFederationMethods() []grpc.MethodDesc {
	return foghornfederationpb.FoghornFederation_ServiceDesc.Methods
}

// Every unary method on the federation service must name its caller-cluster
// claim, or state that its request carries none. A method added without an
// entry fails here before it can ship as an unbound label.
func TestEveryFederationUnaryMethodDeclaresItsCallerClaim(t *testing.T) {
	declared := make(map[string]bool, len(federationUnaryCallerClaims))
	for _, method := range unaryFederationMethods() {
		claim, ok := federationUnaryCallerClaims[method.MethodName]
		if !ok {
			t.Errorf("%s has no caller-claim binding", method.MethodName)
			continue
		}
		declared[method.MethodName] = true
		if claim == "" {
			continue
		}
		// The named field must exist on the request and be a string.
		var request proto.Message
		_, _ = method.Handler(&FederationServer{}, context.Background(), func(in any) error {
			request, _ = in.(proto.Message)
			return status.Error(codes.Canceled, "decode only")
		}, nil)
		if request == nil {
			t.Fatalf("%s: could not capture its request type", method.MethodName)
		}
		fd := request.ProtoReflect().Descriptor().Fields().ByName(protoreflect.Name(claim))
		if fd == nil || fd.Kind() != protoreflect.StringKind || fd.IsList() {
			t.Errorf("%s: caller claim %q is not a string field of %s", method.MethodName, claim, request.ProtoReflect().Descriptor().FullName())
		}
	}
	for name := range federationUnaryCallerClaims {
		if !declared[name] {
			t.Errorf("caller-claim binding names %s, which is not a unary federation method", name)
		}
	}
}

// A presented identity that does not verify ends every unary call before the
// handler acts, exactly as it ends a PeerChannel.
func TestEveryFederationUnaryMethodRefusesUnverifiableIdentity(t *testing.T) {
	pki := newPeerTestPKI(t)
	foreign := newPeerTestPKI(t)
	srv, _ := identityServer(t, pki, staticPeerNodes{"node-b": {"cluster-b"}})

	for _, method := range unaryFederationMethods() {
		err := callFederationUnary(srv, peerContext(foreign.leaf(t, "node-b", "foghorn")), method, "cluster-b")
		if status.Code(err) != codes.PermissionDenied || !strings.Contains(status.Convert(err).Message(), "peer service identity does not verify") {
			t.Errorf("%s with a foreign-CA identity: err = %v, want PermissionDenied (identity does not verify)", method.MethodName, err)
		}
	}
}

// A token holder whose authenticated node serves cluster-x cannot claim
// cluster-b on any unary method that names its caller's cluster.
func TestFederationUnaryMethodsRefuseClaimTheAuthenticatedNodeDoesNotServe(t *testing.T) {
	pki := newPeerTestPKI(t)
	srv, _ := identityServer(t, pki, staticPeerNodes{"node-x": {"cluster-x"}, "node-b": {"cluster-b"}})

	claimed := 0
	for _, method := range unaryFederationMethods() {
		if federationCallerClaimField(method.MethodName) == "" {
			continue
		}
		claimed++
		err := callFederationUnary(srv, peerContext(pki.leaf(t, "node-x", "foghorn")), method, "cluster-b")
		if status.Code(err) != codes.PermissionDenied || !strings.Contains(status.Convert(err).Message(), "not served by the authenticated peer") {
			t.Errorf("%s claiming cluster-b from node-x: err = %v, want PermissionDenied (not served)", method.MethodName, err)
		}
		// The node's own cluster passes the binding; whatever the handler then
		// answers for an otherwise empty request is not an identity refusal.
		err = callFederationUnary(srv, peerContext(pki.leaf(t, "node-b", "foghorn")), method, "cluster-b")
		if isPeerIdentityRefusal(err) {
			t.Errorf("%s claiming cluster-b from node-b: refused by identity binding: %v", method.MethodName, err)
		}
	}
	if claimed == 0 {
		t.Fatal("no unary method names its caller's cluster")
	}
}

// During the upgrade window an unauthenticated unary call is accepted for a
// cluster that has not authenticated, and refused once that cluster's
// Foghorns authenticate, as PeerChannel is.
func TestFederationUnaryMethodsUnauthenticatedCallsDuringTheUpgradeWindow(t *testing.T) {
	pki := newPeerTestPKI(t)
	srv, _ := identityServer(t, pki, staticPeerNodes{"node-b": {"cluster-b"}})

	for _, method := range unaryFederationMethods() {
		if err := callFederationUnary(srv, serviceAuthContext(), method, "cluster-b"); isPeerIdentityRefusal(err) {
			t.Errorf("%s from a pre-identity Foghorn refused during the upgrade window: %v", method.MethodName, err)
		}
		if err := callFederationUnary(srv, peerContext(pki.leaf(t, "", "foghorn")), method, "cluster-b"); isPeerIdentityRefusal(err) {
			t.Errorf("%s with a leaf without identity refused during the upgrade window: %v", method.MethodName, err)
		}
	}

	// cluster-b's Foghorn authenticates on one unary call.
	query, ok := methodByName("QueryStream")
	if !ok {
		t.Fatal("QueryStream missing from the service descriptor")
	}
	if err := callFederationUnary(srv, peerContext(pki.leaf(t, "node-b", "foghorn")), query, "cluster-b"); isPeerIdentityRefusal(err) {
		t.Fatalf("authenticated call refused: %v", err)
	}
	for _, method := range unaryFederationMethods() {
		err := callFederationUnary(srv, serviceAuthContext(), method, "cluster-b")
		if federationCallerClaimField(method.MethodName) == "" {
			if isPeerIdentityRefusal(err) {
				t.Errorf("%s names no caller cluster yet was refused: %v", method.MethodName, err)
			}
			continue
		}
		if status.Code(err) != codes.Unauthenticated {
			t.Errorf("%s unauthenticated for an authenticating cluster: err = %v, want Unauthenticated", method.MethodName, err)
		}
		// Other clusters are unaffected by cluster-b's ratchet.
		if err := callFederationUnary(srv, serviceAuthContext(), method, "cluster-x"); isPeerIdentityRefusal(err) {
			t.Errorf("%s unauthenticated for another cluster refused: %v", method.MethodName, err)
		}
	}
}

// The ratchet a PeerChannel sets also covers unary calls claiming that cluster.
func TestFederationUnaryMethodsHonourThePeerChannelRatchet(t *testing.T) {
	pki := newPeerTestPKI(t)
	srv, _ := identityServer(t, pki, staticPeerNodes{"node-b": {"cluster-b"}})
	if err := runPeerChannel(srv, peerContext(pki.leaf(t, "node-b", "foghorn")), lifecycleFrame("cluster-b", "upgraded")); err != nil {
		t.Fatalf("authenticated channel refused: %v", err)
	}
	query, _ := methodByName("QueryStream")
	if err := callFederationUnary(srv, serviceAuthContext(), query, "cluster-b"); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("unauthenticated QueryStream for a cluster whose PeerChannel authenticated: err = %v, want Unauthenticated", err)
	}
}

func methodByName(name string) (grpc.MethodDesc, bool) {
	for _, method := range unaryFederationMethods() {
		if method.MethodName == name {
			return method, true
		}
	}
	return grpc.MethodDesc{}, false
}

func isPeerIdentityRefusal(err error) bool {
	if err == nil {
		return false
	}
	if strings.Contains(err.Error(), "handler panicked") {
		return false
	}
	switch status.Code(err) {
	case codes.Unauthenticated:
		return true
	case codes.PermissionDenied:
		msg := status.Convert(err).Message()
		return strings.Contains(msg, "peer service identity") || strings.Contains(msg, "not served by the authenticated peer") ||
			strings.Contains(msg, "caller is not a Foghorn")
	}
	return false
}
