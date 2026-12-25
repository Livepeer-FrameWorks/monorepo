package main

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"frameworks/api_dns/internal/logic"
	"frameworks/api_dns/internal/store"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	dnspb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/dns"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type fakeCertificateAdmin struct {
	calls     int
	err       error
	cancelled bool
}

func (f *fakeCertificateAdmin) List(context.Context) ([]logic.CertificateInfo, error) {
	f.calls++
	return []logic.CertificateInfo{{State: logic.CertificateCurrent, Serial: "3e8"}}, f.err
}

func (f *fakeCertificateAdmin) Replace(ctx context.Context, ref logic.CertificateRef) (logic.CertificateInfo, bool, error) {
	f.calls++
	f.cancelled = ctx.Err() != nil
	return logic.CertificateInfo{Ref: ref}, true, f.err
}

func (f *fakeCertificateAdmin) Serving(context.Context, logic.CertificateRef) (logic.ServingReport, error) {
	f.calls++
	return logic.ServingReport{}, f.err
}

func (f *fakeCertificateAdmin) Revoke(_ context.Context, ref logic.CertificateRef, _ bool) (logic.CertificateInfo, error) {
	f.calls++
	return logic.CertificateInfo{Ref: ref}, f.err
}

func TestCertificateAdministrationNeedsControlPlaneCredentials(t *testing.T) {
	admin := &fakeCertificateAdmin{}
	s := &NavigatorServer{Certificates: admin, Logger: logging.NewLogger()}
	ref := &dnspb.CertificateRef{Kind: store.HeldTLSBundle, Subject: "cluster:media", PublicKeySha256: strings.Repeat("A", 64)}
	calls := map[string]func(context.Context) error{
		"list": func(ctx context.Context) error {
			_, err := s.ListCertificates(ctx, &dnspb.ListCertificatesRequest{})
			return err
		},
		"replace": func(ctx context.Context) error {
			_, err := s.ReplaceCertificate(ctx, &dnspb.ReplaceCertificateRequest{Ref: ref})
			return err
		},
		"serving": func(ctx context.Context) error {
			_, err := s.GetCertificateServing(ctx, &dnspb.GetCertificateServingRequest{Ref: ref})
			return err
		},
		"revoke": func(ctx context.Context) error {
			_, err := s.RevokeCertificate(ctx, &dnspb.RevokeCertificateRequest{Ref: ref, Force: true})
			return err
		},
	}
	service := context.WithValue(t.Context(), ctxkeys.KeyAuthType, "service")
	for name, call := range calls {
		admin.calls = 0
		if err := call(context.WithValue(t.Context(), ctxkeys.KeyAuthType, "jwt")); status.Code(err) != codes.PermissionDenied || admin.calls != 0 {
			t.Errorf("%s with a tenant session: err=%v calls=%d, want PermissionDenied before any work", name, err, admin.calls)
		}
		if err := call(service); err != nil || admin.calls != 1 {
			t.Errorf("%s with a service credential: err=%v calls=%d", name, err, admin.calls)
		}
	}

	cancelled, cancel := context.WithCancel(service)
	cancel()
	resp, err := s.ReplaceCertificate(cancelled, &dnspb.ReplaceCertificateRequest{Ref: ref})
	if err != nil || admin.cancelled {
		t.Fatalf("a disconnected caller must not stop a running order: err=%v cancelled=%v", err, admin.cancelled)
	}
	if got := resp.GetCurrent().GetRef().GetPublicKeySha256(); got != strings.Repeat("a", 64) {
		t.Fatalf("fingerprint %q is not normalized", got)
	}
}

func TestCertificateAdministrationErrorsReachTheOperator(t *testing.T) {
	for _, tc := range []struct {
		err  error
		code codes.Code
	}{
		{store.ErrNotFound, codes.NotFound},
		{store.ErrIssuanceInProgress, codes.Aborted},
		{store.ErrAuthorityLost, codes.FailedPrecondition},
		{logic.ErrCertificateRateLimited, codes.ResourceExhausted},
		{logic.ErrCertificateNotRevocable, codes.FailedPrecondition},
		{context.DeadlineExceeded, codes.Aborted},
	} {
		s := &NavigatorServer{Logger: logging.NewLogger()}
		err := s.certificateAdminError("test", fmt.Errorf("wrapped: %w", tc.err))
		if got := status.Code(err); got != tc.code {
			t.Errorf("%v maps to %v, want %v", tc.err, got, tc.code)
		}
		if grpcutil.SanitizeError(err).Error() != err.Error() {
			t.Errorf("the sanitizer hides the reason %q", err)
		}
	}
}
