package main

import (
	"context"
	"errors"
	"strings"
	"time"

	"frameworks/api_dns/internal/logic"
	"frameworks/api_dns/internal/store"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	dnspb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/dns"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// certificateReplaceTimeout stays inside the issuance lease, so a second
// request can never start while a first one may still publish.
const certificateReplaceTimeout = 15 * time.Minute

type certificateAdmin interface {
	List(ctx context.Context) ([]logic.CertificateInfo, error)
	Replace(ctx context.Context, ref logic.CertificateRef) (logic.CertificateInfo, bool, error)
	Serving(ctx context.Context, ref logic.CertificateRef) (logic.ServingReport, error)
	Revoke(ctx context.Context, ref logic.CertificateRef, force bool) (logic.CertificateInfo, error)
}

func requireCertificateOperator(ctx context.Context) error {
	if ctxkeys.GetAuthType(ctx) == "service" || ctxkeys.IsPlatformOperator(ctx) {
		return nil
	}
	return status.Error(codes.PermissionDenied, "certificate administration requires control-plane authorization")
}

func certificateRefFromProto(ref *dnspb.CertificateRef) (logic.CertificateRef, error) {
	out := logic.CertificateRef{
		Kind: ref.GetKind(), Subject: strings.TrimSpace(ref.GetSubject()), TenantID: strings.TrimSpace(ref.GetTenantId()),
		PublicKeySHA256: strings.ToLower(strings.TrimSpace(ref.GetPublicKeySha256())),
	}
	if (out.Kind != store.HeldTLSBundle && out.Kind != store.HeldSingleCertificate) || out.Subject == "" || len(out.PublicKeySHA256) != 64 {
		return out, status.Error(codes.InvalidArgument, "kind, subject and public_key_sha256 are required")
	}
	return out, nil
}

func certificateRecord(info logic.CertificateInfo) *dnspb.CertificateRecord {
	unix := func(at time.Time) int64 {
		if at.IsZero() {
			return 0
		}
		return at.Unix()
	}
	return &dnspb.CertificateRecord{
		Ref: &dnspb.CertificateRef{
			Kind: info.Ref.Kind, Subject: info.Ref.Subject, TenantId: info.Ref.TenantID, PublicKeySha256: info.Ref.PublicKeySHA256,
		},
		State: info.State, Domains: info.Domains, Serial: info.Serial, IssuerCa: info.IssuerCA, Issuer: info.Issuer,
		NotBefore: unix(info.NotBefore), ExpiresAt: unix(info.ExpiresAt),
		SupersededAt: unix(info.SupersededAt), RevokedAt: unix(info.RevokedAt),
	}
}

// certificateAdminError uses only codes whose message the error sanitizer
// keeps: the caller is an operator who needs the reason, such as the
// certificate authority's answer.
func (s *NavigatorServer) certificateAdminError(operation string, err error) error {
	s.Logger.WithError(err).WithField("operation", operation).Warn("Certificate administration request failed")
	switch {
	case errors.Is(err, store.ErrNotFound):
		return status.Error(codes.NotFound, err.Error())
	case errors.Is(err, logic.ErrCertificateNotRevocable), errors.Is(err, store.ErrAuthorityLost):
		return status.Error(codes.FailedPrecondition, err.Error())
	case errors.Is(err, logic.ErrCertificateRateLimited):
		return status.Error(codes.ResourceExhausted, err.Error())
	case errors.Is(err, store.ErrIssuanceInProgress):
		return status.Error(codes.Aborted, "another certificate order for this subject is in progress; run the command again when it has finished, at most 20 minutes from now")
	}
	return status.Error(codes.Aborted, err.Error())
}

// ListCertificates implements the gRPC ListCertificates method.
func (s *NavigatorServer) ListCertificates(ctx context.Context, _ *dnspb.ListCertificatesRequest) (*dnspb.ListCertificatesResponse, error) {
	if err := requireCertificateOperator(ctx); err != nil {
		return nil, err
	}
	infos, err := s.Certificates.List(ctx)
	if err != nil {
		return nil, s.certificateAdminError("list", err)
	}
	resp := &dnspb.ListCertificatesResponse{Certificates: make([]*dnspb.CertificateRecord, 0, len(infos))}
	for _, info := range infos {
		resp.Certificates = append(resp.Certificates, certificateRecord(info))
	}
	return resp, nil
}

// ReplaceCertificate implements the gRPC ReplaceCertificate method. The order
// continues when the caller disconnects, so an issued certificate is stored.
func (s *NavigatorServer) ReplaceCertificate(ctx context.Context, req *dnspb.ReplaceCertificateRequest) (*dnspb.ReplaceCertificateResponse, error) {
	if err := requireCertificateOperator(ctx); err != nil {
		return nil, err
	}
	ref, err := certificateRefFromProto(req.GetRef())
	if err != nil {
		return nil, err
	}
	orderCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), certificateReplaceTimeout)
	defer cancel()
	current, replaced, err := s.Certificates.Replace(orderCtx, ref)
	if err != nil {
		return nil, s.certificateAdminError("replace", err)
	}
	if replaced {
		s.Logger.WithFields(map[string]any{
			"kind": ref.Kind, "subject": ref.Subject, "tenant_id": ref.TenantID,
			"replaced_key_sha256": ref.PublicKeySHA256, "public_key_sha256": current.Ref.PublicKeySHA256, "serial": current.Serial,
		}).Info("Certificate replaced on a new key")
	}
	return &dnspb.ReplaceCertificateResponse{Current: certificateRecord(current), Replaced: replaced}, nil
}

// GetCertificateServing implements the gRPC GetCertificateServing method.
func (s *NavigatorServer) GetCertificateServing(ctx context.Context, req *dnspb.GetCertificateServingRequest) (*dnspb.GetCertificateServingResponse, error) {
	if err := requireCertificateOperator(ctx); err != nil {
		return nil, err
	}
	ref, err := certificateRefFromProto(req.GetRef())
	if err != nil {
		return nil, err
	}
	report, err := s.Certificates.Serving(ctx, ref)
	if err != nil {
		return nil, s.certificateAdminError("serving", err)
	}
	resp := &dnspb.GetCertificateServingResponse{Blocker: report.Blocker}
	for _, endpoint := range report.Endpoints {
		resp.Endpoints = append(resp.Endpoints, &dnspb.CertificateEndpoint{
			Name: endpoint.Name, Role: endpoint.Role, Address: endpoint.Address, ServerName: endpoint.ServerName,
			State: endpoint.State, PublicKeySha256: endpoint.PublicKeySHA256, Expected: endpoint.Expected, Detail: endpoint.Detail,
		})
	}
	return resp, nil
}

// RevokeCertificate implements the gRPC RevokeCertificate method.
func (s *NavigatorServer) RevokeCertificate(ctx context.Context, req *dnspb.RevokeCertificateRequest) (*dnspb.RevokeCertificateResponse, error) {
	if err := requireCertificateOperator(ctx); err != nil {
		return nil, err
	}
	ref, err := certificateRefFromProto(req.GetRef())
	if err != nil {
		return nil, err
	}
	info, err := s.Certificates.Revoke(ctx, ref, req.GetForce())
	if err != nil {
		return nil, s.certificateAdminError("revoke", err)
	}
	s.Logger.WithFields(map[string]any{
		"kind": ref.Kind, "subject": ref.Subject, "tenant_id": ref.TenantID,
		"public_key_sha256": ref.PublicKeySHA256, "serial": info.Serial, "forced": req.GetForce(),
	}).Info("Certificate revoked for key compromise")
	return &dnspb.RevokeCertificateResponse{Certificate: certificateRecord(info)}, nil
}
