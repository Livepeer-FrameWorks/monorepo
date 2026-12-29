package middleware

import (
	"context"
	"strings"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/globalid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// TenantIDFormatInterceptor refuses a request with a tenant ID that is no UUID,
// for every method of the server, before a handler binds it to a uuid column.
// It runs last, after the interceptors that decide whether the caller may name
// another tenant at all.
func TenantIDFormatInterceptor() grpc.UnaryServerInterceptor {
	return IDFormatInterceptor("tenant_id")
}

// IDFormatInterceptor refuses a request in which a field named name, its plural,
// or a name that ends in either holds something other than a UUID. It is for an
// ID that is a UUID in every method of the server. It covers the request's own
// fields; the handler of a batch checks the ID of each entry. An omitted ID is
// left to the handler.
func IDFormatInterceptor(name string) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		if message, ok := req.(proto.Message); ok {
			if field := malformedID(message.ProtoReflect(), name); field != "" {
				return nil, status.Errorf(codes.InvalidArgument, "%s must be a UUID", field)
			}
		}
		return handler(ctx, req)
	}
}

func malformedID(message protoreflect.Message, idName string) string {
	fields := message.Descriptor().Fields()
	for i := range fields.Len() {
		field := fields.Get(i)
		name := string(field.Name())
		if field.Kind() != protoreflect.StringKind || field.IsMap() ||
			(!strings.HasSuffix(name, idName) && !strings.HasSuffix(name, idName+"s")) || !message.Has(field) {
			continue
		}
		if !field.IsList() {
			if value := message.Get(field).String(); value != "" && !globalid.IsUUID(value) {
				return name
			}
			continue
		}
		values := message.Get(field).List()
		for j := range values.Len() {
			if value := values.Get(j).String(); value != "" && !globalid.IsUUID(value) {
				return name
			}
		}
	}
	return ""
}
