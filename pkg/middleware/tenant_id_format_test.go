package middleware

import (
	"context"
	"testing"

	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestTenantIDFormatInterceptor(t *testing.T) {
	const tenant = "550e8400-e29b-41d4-a716-446655440000"
	other := "bogus"
	for name, tt := range map[string]struct {
		request any
		want    string
	}{
		"valid":          {&quartermasterpb.GetTenantRequest{TenantId: tenant}, ""},
		"omitted":        {&quartermasterpb.GetTenantRequest{}, ""},
		"malformed":      {&quartermasterpb.GetTenantRequest{TenantId: other}, "tenant_id must be a UUID"},
		"urn form":       {&quartermasterpb.GetTenantRequest{TenantId: "urn:uuid:" + tenant}, "tenant_id must be a UUID"},
		"list":           {&quartermasterpb.GetTenantsBatchRequest{TenantIds: []string{tenant, other}}, "tenant_ids must be a UUID"},
		"prefixed field": {&quartermasterpb.ListClustersRequest{OwnerTenantId: &other}, "owner_tenant_id must be a UUID"},
		"another field":  {&purserpb.GetBillingTierRequest{TierId: other}, ""},
		"not a message":  {other, ""},
	} {
		t.Run(name, func(t *testing.T) {
			handled := false
			_, err := TenantIDFormatInterceptor()(t.Context(), tt.request, &grpc.UnaryServerInfo{}, func(context.Context, any) (any, error) {
				handled = true
				return nil, nil
			})
			if handled != (tt.want == "") {
				t.Errorf("handler ran = %t", handled)
			}
			if tt.want != "" && (status.Code(err) != codes.InvalidArgument || status.Convert(err).Message() != tt.want) {
				t.Errorf("err = %v, want InvalidArgument %q", err, tt.want)
			}
		})
	}
}
