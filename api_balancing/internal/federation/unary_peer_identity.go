package federation

import (
	"context"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// federationUnaryCallerClaims names, per unary FoghornFederation method, the
// request field in which the caller states its own cluster. An empty value
// means the request names no caller cluster: the cluster ids it carries name
// the cells or media clusters the call is about, not the caller.
// authorizeFederationUnary refuses a method missing from this table, and
// TestEveryFederationUnaryMethodDeclaresItsCallerClaim fails for one.
var federationUnaryCallerClaims = map[string]string{
	"QueryPlacementCandidates": "",
	"PreparePlacement":         "",
	"QueryStream":              "requesting_cluster",
	"NotifyOriginPull":         "dest_cluster_id",
	"PrepareArtifact":          "requesting_cluster",
	"CreateRemoteClip":         "requesting_cluster",
	"CreateRemoteDVR":          "requesting_cluster",
	"ListTenantArtifacts":      "requesting_cluster",
	"MigrateArtifactMetadata":  "",
	"ForwardArtifactCommand":   "",
	"MintStorageURLs":          "requesting_cluster",
	"DeleteStorageObjects":     "requesting_cluster",
}

func federationCallerClaimField(method string) string {
	return federationUnaryCallerClaims[method]
}

// authorizeFederationUnary is the entry check of every unary federation
// method: the shared service credential, then the binding of the caller
// cluster the request claims to the caller's transport identity, with the
// same rules and upgrade window as PeerChannel (authenticatePeerCaller).
func (s *FederationServer) authorizeFederationUnary(ctx context.Context, method string, req proto.Message) error {
	if err := requireFederationServiceAuth(ctx); err != nil {
		return err
	}
	field, ok := federationUnaryCallerClaims[method]
	if !ok {
		s.logger.WithField("rpc", method).Error("Refusing federation call: the method declares no caller-claim binding")
		return status.Error(codes.Internal, "federation method has no caller binding")
	}
	claimed := ""
	if field != "" && req != nil {
		m := req.ProtoReflect()
		if fd := m.Descriptor().Fields().ByName(protoreflect.Name(field)); fd != nil {
			claimed = m.Get(fd).String()
		}
	}
	_, err := s.authenticatePeerCaller(ctx, method, claimed)
	if code := status.Code(err); code == codes.PermissionDenied || code == codes.Unauthenticated {
		peerUnaryRefusals.Inc()
	}
	return err
}
