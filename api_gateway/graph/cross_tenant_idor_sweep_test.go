package graph

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/health"
	"google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/auth"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/globalid"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"github.com/vektah/gqlparser/v2/ast"

	"frameworks/api_gateway/internal/clients"
	"frameworks/api_gateway/internal/middleware"
)

// The cross-tenant sweep calls every Query and Mutation root field that takes a
// resource identifier as tenant B, passing identifiers that belong to tenant A,
// through the production gRPC clients against a backend that refuses every
// call. Tenant isolation for these fields is enforced by the owning service
// against the caller identity Bridge forwards, so the sweep asserts, for every
// downstream call a field makes, that the call carries tenant B's identity and
// nothing of tenant A's, and that the field does not answer with data after
// the owner refused.
const (
	idorTenantA      = "aaaaaaaa-1111-4111-8111-aaaaaaaaaaaa"
	idorTenantB      = "bbbbbbbb-2222-4222-8222-bbbbbbbbbbbb"
	idorUserB        = "bbbbbbbb-3333-4333-8333-bbbbbbbbbbbb"
	idorTokenIDB     = "bbbbbbbb-4444-4444-8444-bbbbbbbbbbbb"
	idorTenantC      = "cccccccc-5555-4555-8555-cccccccccccc"
	idorServiceToken = "idor-sweep-service-token"
)

var idorJWTSecret = []byte("idor-sweep-jwt-secret-0123456789abcdef")

// idorTenantlessMethods lists downstream methods that legitimately run under
// service authentication with no tenant: they read platform-wide or public
// data, or resolve a public identifier whose owner the owning service decides.
// A tenantless call to any other method is a finding.
var idorTenantlessMethods = map[string]idorTenantlessRule{
	"/quartermaster.ClusterService/ListClusters": {
		reason: "public-topology cluster listing: the request asks only for clusters published on the public network map",
		allows: func(body []byte) bool {
			var req quartermasterpb.ListClustersRequest
			return proto.Unmarshal(body, &req) == nil && req.GetPublicTopology()
		},
	},
}

type idorTenantlessRule struct {
	reason string
	allows func(body []byte) bool
}

// idorSuccessExemptions lists ID-taking root fields that answer with data even
// when every owning service refuses, because the answer never comes from the
// identified resource.
var idorSuccessExemptions = map[string]string{
	"validateStreamKey": "a refused check answers status ERROR echoing only the caller's own key",
}

// idorVarOverrides narrows synthesized arguments for inputs that accept
// exactly one target or a scope kind, so the field reaches its owning service.
var idorVarOverrides = map[string]func(vars map[string]any){
	"setPlaybackPolicy": func(vars map[string]any) {
		in := idorInput(vars)
		delete(in, "vodAssetId")
		delete(in, "clipId")
		delete(in, "dvrRecordingId")
	},
	"updateClusterMarketplace": func(vars map[string]any) {
		delete(idorInput(vars), "pricingModel")
	},
	"mediaPlacementPolicy":       idorStreamScope,
	"mediaPlacementOptions":      idorStreamScope,
	"mediaPlacementChange":       idorStreamScope,
	"reviewMediaPlacementChange": func(vars map[string]any) { idorStreamScope(idorInput(vars)) },
	"applyMediaPlacementChange":  func(vars map[string]any) { idorStreamScope(idorInput(vars)) },
	"previewMediaPlacement":      func(vars map[string]any) { idorStreamScope(idorInput(vars)) },
}

func idorInput(vars map[string]any) map[string]any {
	if in, ok := vars["input"].(map[string]any); ok {
		return in
	}
	in := map[string]any{}
	vars["input"] = in
	return in
}

func idorStreamScope(vars map[string]any) {
	vars["scope"] = map[string]any{"kind": "STREAM", "streamId": demoStreamGlobalID}
}

type idorCall struct {
	method        string
	authorization string
	xTenant       string
	md            metadata.MD
	body          []byte
}

type idorRecorder struct {
	mu    sync.Mutex
	code  codes.Code
	calls []idorCall
}

func (r *idorRecorder) reset(code codes.Code) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.code = code
	r.calls = nil
}

func (r *idorRecorder) take() []idorCall {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := r.calls
	r.calls = nil
	return out
}

func (r *idorRecorder) handle(_ any, stream grpc.ServerStream) error {
	method, _ := grpc.MethodFromServerStream(stream)
	msg := &emptypb.Empty{}
	_ = stream.RecvMsg(msg)
	md, _ := metadata.FromIncomingContext(stream.Context())
	call := idorCall{method: method, md: md.Copy(), body: append([]byte(nil), msg.ProtoReflect().GetUnknown()...)}
	if v := md.Get("authorization"); len(v) > 0 {
		call.authorization = strings.TrimPrefix(v[0], "Bearer ")
	}
	if v := md.Get("x-tenant-id"); len(v) > 0 {
		call.xTenant = v[0]
	}
	r.mu.Lock()
	code := r.code
	if !strings.HasPrefix(method, "/decklog.") {
		r.calls = append(r.calls, call)
	}
	r.mu.Unlock()
	if code == codes.OK {
		return stream.SendMsg(&emptypb.Empty{})
	}
	return status.Error(code, "not found")
}

func startIDORBackend(t *testing.T) (string, *idorRecorder) {
	t.Helper()
	rec := &idorRecorder{code: codes.NotFound}
	lis, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srv := grpc.NewServer(grpc.UnknownServiceHandler(rec.handle))
	grpc_health_v1.RegisterHealthServer(srv, health.NewServer())
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	return lis.Addr().String(), rec
}

// idorServiceClients wires every downstream client exactly as Bridge does,
// including the service token and the delegated-assertion secret.
func idorServiceClients(t *testing.T, addr string) *clients.ServiceClients {
	t.Helper()
	ep := clients.Endpoint{Addr: addr}
	sc, err := clients.NewServiceClients(clients.Config{
		ServiceToken:  idorServiceToken,
		JWTSecret:     idorJWTSecret,
		Timeout:       5 * time.Second,
		Logger:        logging.NewLogger(),
		AllowInsecure: true,
		Commodore:     ep, Periscope: ep, Purser: ep, Quartermaster: ep, Signalman: ep, Decklog: ep,
		Navigator: ep, Deckhand: ep, Skipper: ep, Lookout: ep, Bosun: ep,
	})
	if err != nil {
		t.Fatalf("build service clients: %v", err)
	}
	t.Cleanup(func() { _ = sc.Close() })
	return sc
}

type idorAuthMode struct {
	name    string
	context func(t *testing.T, ctx context.Context) context.Context
}

var idorAuthModes = []idorAuthMode{
	{name: "session", context: func(t *testing.T, ctx context.Context) context.Context {
		token, err := auth.GenerateJWT(idorUserB, idorTenantB, "b@example.test", "owner", idorJWTSecret)
		if err != nil {
			t.Fatalf("sign session: %v", err)
		}
		ctx = idorTenantBContext(ctx, "jwt")
		return context.WithValue(ctx, ctxkeys.KeyJWTToken, token)
	}},
	{name: "api_token", context: func(_ *testing.T, ctx context.Context) context.Context {
		ctx = idorTenantBContext(ctx, "api_token")
		return context.WithValue(ctx, ctxkeys.KeyAPITokenID, idorTokenIDB)
	}},
}

func idorTenantBContext(ctx context.Context, authType string) context.Context {
	user := &middleware.UserContext{
		UserID:   idorUserB,
		TenantID: idorTenantB,
		Email:    "b@example.test",
		Role:     "owner",
		Permissions: []string{
			"streams:read", "streams:write", "analytics:read",
			"billing:read", "billing:write",
			"infrastructure:read", "infrastructure:write",
		},
	}
	ctx = context.WithValue(ctx, ctxkeys.KeyAuthType, authType)
	ctx = context.WithValue(ctx, ctxkeys.KeyUser, user)
	ctx = context.WithValue(ctx, ctxkeys.KeyUserID, user.UserID)
	ctx = context.WithValue(ctx, ctxkeys.KeyTenantID, user.TenantID)
	ctx = context.WithValue(ctx, ctxkeys.KeyEmail, user.Email)
	ctx = context.WithValue(ctx, ctxkeys.KeyRole, user.Role)
	ctx = context.WithValue(ctx, ctxkeys.KeyPermissions, user.Permissions)
	return ctx
}

var idorIDName = regexp.MustCompile(`(?i)(^id$|ids?$|hash(es)?$|^playback|^contentId|address$|^orchAddr$|key$|^token$)`)

var idorTenantName = regexp.MustCompile(`(?i)tenant`)

func idorIsIDArg(name string, typ *ast.Type) bool {
	return typeName(typ) == "ID" || (typeName(typ) == "String" && idorIDName.MatchString(name))
}

// idorTakesID reports whether a root field names a resource: an ID-shaped
// argument, directly or inside an input object.
func idorTakesID(schema *ast.Schema, field *ast.FieldDefinition) bool {
	for _, arg := range field.Arguments {
		if idorIsIDArg(arg.Name, arg.Type) || idorInputHasID(schema, typeName(arg.Type), 0, map[string]bool{}) {
			return true
		}
	}
	return false
}

func idorInputHasID(schema *ast.Schema, tn string, depth int, seen map[string]bool) bool {
	def := schema.Types[tn]
	if def == nil || def.Kind != ast.InputObject || depth > 3 || seen[tn] {
		return false
	}
	seen[tn] = true
	for _, f := range def.Fields {
		if idorIsIDArg(f.Name, f.Type) || idorInputHasID(schema, typeName(f.Type), depth+1, seen) {
			return true
		}
	}
	return false
}

func idorValue(nameHint, name string, typ *ast.Type) any {
	if name == "invitedTenantId" {
		return idorTenantC
	}
	if strings.Contains(nameHint, "PushTarget") && name == "id" {
		return globalid.Encode(globalid.TypePushTarget, "push_target_tenant_a")
	}
	if strings.HasSuffix(strings.ToLower(name), "clusterid") {
		return globalid.Encode(globalid.TypeCluster, "cluster_tenant_a")
	}
	if idorTenantName.MatchString(name) && (typeName(typ) == "ID" || typeName(typ) == "String") {
		if typ.Elem != nil {
			return []any{idorTenantA}
		}
		return idorTenantA
	}
	v := defaultVariableValue(nameHint, name, typ)
	if typ.Elem != nil && typeName(typ) == "ID" {
		if list, ok := v.([]any); !ok || len(list) == 0 {
			return []any{defaultIDForOperation(nameHint)}
		}
	}
	return v
}

// idorFillInput overlays tenant A identifiers on every ID-shaped field of an
// input object, including optional ones, so ownership filters are exercised.
func idorFillInput(schema *ast.Schema, nameHint, tn string, base any, depth int) any {
	def := schema.Types[tn]
	if def == nil || def.Kind != ast.InputObject || depth > 3 {
		return base
	}
	obj := map[string]any{}
	if baseObj, ok := base.(map[string]any); ok {
		for _, f := range def.Fields {
			if v, present := baseObj[f.Name]; present {
				obj[f.Name] = v
			}
		}
	}
	for _, f := range def.Fields {
		switch {
		case idorIsIDArg(f.Name, f.Type):
			obj[f.Name] = idorValue(nameHint, f.Name, f.Type)
		case f.Type.Elem == nil && schema.Types[typeName(f.Type)] != nil && schema.Types[typeName(f.Type)].Kind == ast.InputObject:
			if _, present := obj[f.Name]; present || f.Type.NonNull {
				obj[f.Name] = idorFillInput(schema, nameHint, typeName(f.Type), obj[f.Name], depth+1)
			}
		case f.Type.NonNull:
			if _, present := obj[f.Name]; !present && f.DefaultValue == nil {
				if fd := schema.Types[typeName(f.Type)]; fd != nil && fd.Kind == ast.Enum && f.Type.Elem == nil && len(fd.EnumValues) > 0 {
					obj[f.Name] = fd.EnumValues[0].Name
				} else {
					obj[f.Name] = defaultVariableValue(nameHint, f.Name, f.Type)
				}
			}
		}
	}
	return obj
}

func idorFieldQuery(schema *ast.Schema, opType string, field *ast.FieldDefinition) (string, map[string]any) {
	vars := map[string]any{}
	var varDefs, args []string
	nameHint := strings.ToUpper(field.Name[:1]) + field.Name[1:]
	for _, arg := range field.Arguments {
		tn := typeName(arg.Type)
		argDef := schema.Types[tn]
		isInput := argDef != nil && argDef.Kind == ast.InputObject
		namesResource := idorIsIDArg(arg.Name, arg.Type) || (isInput && idorInputHasID(schema, tn, 0, map[string]bool{}))
		if !arg.Type.NonNull && !namesResource {
			continue
		}
		var v any
		switch {
		case isInput && arg.Type.Elem == nil:
			v = idorFillInput(schema, nameHint, tn, defaultVariableValue(nameHint, arg.Name, arg.Type), 0)
		case argDef != nil && argDef.Kind == ast.Enum && arg.Type.Elem == nil && len(argDef.EnumValues) > 0:
			v = argDef.EnumValues[0].Name
		default:
			v = idorValue(nameHint, arg.Name, arg.Type)
		}
		varDefs = append(varDefs, "$"+arg.Name+": "+renderGraphQLType(arg.Type))
		args = append(args, arg.Name+": $"+arg.Name)
		vars[arg.Name] = v
	}
	if override, ok := idorVarOverrides[field.Name]; ok {
		override(vars)
	}
	sel := buildSelectionSet(schema, typeName(field.Type), 0, map[string]bool{})
	var b strings.Builder
	b.WriteString(opType)
	if len(varDefs) > 0 {
		b.WriteString("(" + strings.Join(varDefs, ", ") + ")")
	}
	b.WriteString(" { " + field.Name)
	if len(args) > 0 {
		b.WriteString("(" + strings.Join(args, ", ") + ")")
	}
	if sel != "" {
		b.WriteString(" " + sel)
	}
	b.WriteString(" }")
	return b.String(), vars
}

type idorResponse struct {
	Data   map[string]json.RawMessage `json:"data"`
	Errors []struct {
		Message    string         `json:"message"`
		Extensions map[string]any `json:"extensions"`
	} `json:"errors"`
}

func idorExecute(t *testing.T, srv playgroundTestHarness, mode idorAuthMode, query string, vars map[string]any) (idorResponse, int) {
	t.Helper()
	body, err := json.Marshal(map[string]any{"query": query, "variables": vars})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	ctx := mode.context(t, context.Background())
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/graphql", bytes.NewReader(body))
	req = req.WithContext(context.WithValue(ctx, ctxkeys.KeyHTTPRequest, req))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.handler.ServeHTTP(rec, req)
	var resp idorResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	return resp, rec.Code
}

// idorCallIdentity returns the tenant a downstream service derives for the
// call: the verified JWT's tenant, or x-tenant-id under the service token.
func idorCallIdentity(call idorCall) (tenant string, service bool, ok bool) {
	if call.authorization == idorServiceToken {
		return call.xTenant, true, true
	}
	claims, err := auth.ValidateJWT(call.authorization, idorJWTSecret)
	if err != nil {
		return "", false, false
	}
	return claims.TenantID, false, true
}

func idorCallFindings(call idorCall) []string {
	var out []string
	if bytes.Contains(call.body, []byte(idorTenantA)) {
		out = append(out, call.method+": request carries tenant A's id")
	}
	for key, values := range call.md {
		for _, v := range values {
			if strings.Contains(v, idorTenantA) {
				out = append(out, call.method+": metadata "+key+" carries tenant A's id")
			}
		}
	}
	tenant, service, ok := idorCallIdentity(call)
	switch {
	case !ok:
		out = append(out, call.method+": unauthenticated or unverifiable credential")
	case tenant != "" && tenant != idorTenantB:
		out = append(out, call.method+": runs as tenant "+tenant)
	case tenant == "" && service:
		if bytes.Contains(call.body, []byte(idorTenantB)) {
			break
		}
		if rule, known := idorTenantlessMethods[call.method]; !known || !rule.allows(call.body) {
			out = append(out, call.method+": service-token call carries no tenant")
		}
	case tenant == "":
		out = append(out, call.method+": credential carries no tenant")
	}
	return out
}

func idorAnswered(resp idorResponse, field string) bool {
	if len(resp.Errors) > 0 {
		return false
	}
	raw, ok := resp.Data[field]
	if !ok || len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return false
	}
	// Typed refusals (NotFoundError, ValidationError, ...) are refusals.
	var obj map[string]any
	if json.Unmarshal(raw, &obj) == nil {
		if tn, _ := obj["__typename"].(string); strings.HasSuffix(tn, "Error") {
			return false
		}
	}
	return true
}

func TestCrossTenantIDORSweep(t *testing.T) {
	addr, rec := startIDORBackend(t)
	srv := newRealPathTestServer(idorServiceClients(t, addr))
	type rootSet struct {
		op   string
		root *ast.Definition
	}
	roots := []rootSet{{"query", srv.schema.Query}, {"mutation", srv.schema.Mutation}}

	var findings []string
	covered, exercised := 0, 0
	var unexercised []string
	reached := map[string][]string{}
	for _, rs := range roots {
		for _, field := range rs.root.Fields {
			if strings.HasPrefix(field.Name, "__") || !idorTakesID(srv.schema, field) {
				continue
			}
			covered++
			query, vars := idorFieldQuery(srv.schema, rs.op, field)
			fieldCalls := 0
			for _, mode := range idorAuthModes {
				for _, code := range []codes.Code{codes.NotFound, codes.OK} {
					rec.reset(code)
					resp, httpStatus := idorExecute(t, srv, mode, query, vars)
					calls := rec.take()
					fieldCalls += len(calls)
					for _, call := range calls {
						if !slices.Contains(reached[call.method], field.Name) {
							reached[call.method] = append(reached[call.method], field.Name)
						}
					}
					label := rs.op + " " + field.Name + " [" + mode.name + "/" + code.String() + "]"
					if httpStatus != http.StatusOK && httpStatus != http.StatusUnprocessableEntity {
						findings = append(findings, label+": http status "+http.StatusText(httpStatus))
					}
					for _, call := range calls {
						for _, f := range idorCallFindings(call) {
							findings = append(findings, label+": "+f)
						}
					}
					if code == codes.NotFound && len(calls) > 0 && idorAnswered(resp, field.Name) {
						if _, ok := idorSuccessExemptions[field.Name]; !ok {
							findings = append(findings, label+": answered with data after every owning service refused")
						}
					}
				}
			}
			if fieldCalls > 0 {
				exercised++
			} else {
				resp, _ := idorExecute(t, srv, idorAuthModes[0], query, vars)
				raw, _ := json.Marshal(resp.Data)
				msg := "answered " + string(raw)
				if len(resp.Errors) > 0 {
					msg = resp.Errors[0].Message
				}
				unexercised = append(unexercised, field.Name+": "+truncate(msg, 400))
			}
		}
	}
	// The owning-service methods reached are the downstream handlers whose
	// tenant filter this sweep depends on.
	methods := make([]string, 0, len(reached))
	for m, fields := range reached {
		sort.Strings(fields)
		methods = append(methods, m+" <- "+strings.Join(fields, ","))
	}
	sort.Strings(methods)
	sort.Strings(unexercised)
	t.Logf("cross-tenant sweep: %d ID-taking root fields, %d reached an owning service through %d methods, %d refused in Bridge before any call", covered, exercised, len(methods), len(unexercised))
	for _, m := range methods {
		t.Logf("  reached: %s", m)
	}
	for _, u := range unexercised {
		t.Logf("  refused in Bridge: %s", u)
	}
	for method, rule := range idorTenantlessMethods {
		t.Logf("  tenantless allowed: %s (%s)", method, rule.reason)
	}
	if len(findings) > 0 {
		sort.Strings(findings)
		t.Errorf("cross-tenant findings (%d):\n  %s", len(findings), strings.Join(findings, "\n  "))
	}
}

// TestIDORCallFindingsClassifiesForeignIdentity pins the classifier the sweep
// relies on: each way a call can act outside tenant B is reported.
func TestIDORCallFindingsClassifiesForeignIdentity(t *testing.T) {
	tokenA, err := auth.GenerateJWT("user-a", idorTenantA, "a@example.test", "owner", idorJWTSecret)
	if err != nil {
		t.Fatal(err)
	}
	tokenB, err := auth.GenerateJWT(idorUserB, idorTenantB, "b@example.test", "owner", idorJWTSecret)
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		call idorCall
		want string
	}{
		{"tenant B session", idorCall{method: "/x/Get", authorization: tokenB}, ""},
		{"tenant A session", idorCall{method: "/x/Get", authorization: tokenA}, "runs as tenant"},
		{"service token as tenant B", idorCall{method: "/x/Get", authorization: idorServiceToken, xTenant: idorTenantB}, ""},
		{"service token as tenant A", idorCall{method: "/x/Get", authorization: idorServiceToken, xTenant: idorTenantA}, "runs as tenant"},
		{"service token without tenant", idorCall{method: "/x/Get", authorization: idorServiceToken}, "carries no tenant"},
		{"service token naming tenant B in the request", idorCall{method: "/x/Get", authorization: idorServiceToken, body: []byte(idorTenantB)}, ""},
		{"tenant A in the request", idorCall{method: "/x/Get", authorization: tokenB, body: []byte("\x0a\x24" + idorTenantA)}, "request carries tenant A"},
		{"unknown credential", idorCall{method: "/x/Get", authorization: "nope"}, "unverifiable"},
	}
	for _, tc := range cases {
		got := strings.Join(idorCallFindings(tc.call), "; ")
		if tc.want == "" && got != "" {
			t.Errorf("%s: unexpected finding %q", tc.name, got)
		}
		if tc.want != "" && !strings.Contains(got, tc.want) {
			t.Errorf("%s: findings %q, want one containing %q", tc.name, got, tc.want)
		}
	}
}
