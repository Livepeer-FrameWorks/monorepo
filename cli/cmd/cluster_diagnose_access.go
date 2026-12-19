package cmd

import (
	"context"
	"errors"
	"fmt"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var errDiagnosticAuditUnsupported = errors.New("commodore does not support diagnostic access records")

func diagnosticAccessError(kind string, err error) error {
	if kind == "dvr" && status.Code(err) == codes.Unimplemented {
		return errDiagnosticAuditUnsupported
	}
	return fmt.Errorf("record diagnostic access: %w", err)
}

func recordDiagnosticRead(ctx context.Context, kind, target, service string) error {
	if err := recordDiagnosticAccess(ctx, &commodorepb.AdminRecordDiagnosticReadRequest{Kind: kind, TargetId: target, Service: service}); err != nil {
		return diagnosticAccessError(kind, err)
	}
	return nil
}

// recordDiagnosticAccess writes one operator audit record through a fresh
// operator session to Commodore.
func recordDiagnosticAccess(ctx context.Context, req *commodorepb.AdminRecordDiagnosticReadRequest) error {
	c, cfg, cleanup, err := operatorJWTCommodoreClient(ctx)
	if err != nil {
		return err
	}
	defer cleanup()
	defer c.Close()
	ctx, cancel := adminRPCContext(ctx, cfg.Auth.JWT)
	defer cancel()
	return c.AdminRecordDiagnosticRead(ctx, req)
}
