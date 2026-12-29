package methodaccess

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yugabyte/pgx/v5"
	"github.com/yugabyte/pgx/v5/stdlib"
	"google.golang.org/grpc"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	dbsql "github.com/Livepeer-FrameWorks/monorepo/pkg/database/sql"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/pagination"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/testutil/dockerpg"
)

// malformedIDs are no UUID to PostgreSQL. uuid.Parse accepts the second.
var malformedIDs = []string{"not-a-uuid", "urn:uuid:" + ObjectID}

// malformedValues are what RunMalformedIDs puts in one field at a time: each
// malformed ID as it is, and as the last ID of a page cursor.
func malformedValues() []string {
	values := slices.Clone(malformedIDs)
	for _, id := range malformedIDs {
		values = append(values, pagination.EncodeCursor(time.Unix(1, 0), id), pagination.EncodeCursorWithSortKey(1, id))
	}
	return values
}

const invalidTextRepresentation = "22P02"

// RejectedValues is a PostgreSQL database that keeps the statements PostgreSQL
// refused because a bound value is none of the column's type.
type RejectedValues struct {
	mu         sync.Mutex
	statements []string
}

type tracedStatement struct{}

// TraceQueryStart implements pgx.QueryTracer.
func (r *RejectedValues) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	return context.WithValue(ctx, tracedStatement{}, data)
}

// TraceQueryEnd implements pgx.QueryTracer.
func (r *RejectedValues) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryEndData) {
	started, ok := ctx.Value(tracedStatement{}).(pgx.TraceQueryStartData)
	if !ok || database.SQLState(data.Err) != invalidTextRepresentation {
		return
	}
	name, _, _ := strings.Cut(strings.TrimSpace(started.SQL), "\n")
	if !carriesMalformedID(started.Args) {
		name += ", for want of an ID the request omits"
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.statements = append(r.statements, name)
}

func carriesMalformedID(args []any) bool {
	bound := fmt.Sprint(args...)
	return slices.ContainsFunc(malformedValues(), func(id string) bool { return strings.Contains(bound, id) })
}

func (r *RejectedValues) take() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	taken := r.statements
	r.statements = nil
	return taken
}

// Open opens a fresh database with the complete baseline of a schema, such as
// "commodore", on the suite's PostgreSQL server or else in a container.
func (r *RejectedValues) Open(t *testing.T, schema string) *sql.DB {
	t.Helper()
	baseline, err := dbsql.Content.ReadFile("schema/" + schema + ".sql")
	if err != nil {
		t.Fatal(err)
	}
	config, err := pgx.ParseConfig(openBaseline(t, schema, baseline))
	if err != nil {
		t.Fatal(err)
	}
	// The services run every statement in this mode.
	config.DefaultQueryExecMode = pgx.QueryExecModeExec
	config.Tracer = r
	db := stdlib.OpenDB(*config)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func openBaseline(t *testing.T, schema string, baseline []byte) string {
	t.Helper()
	if _, dsn, ok := dockerpg.OpenNativePostgresBaseline(t, "ids_"+schema, baseline); ok {
		return dsn
	}
	name := fmt.Sprintf("fw-malformed-ids-%s-%d", schema, time.Now().UnixNano())
	t.Cleanup(func() {
		if output, removeErr := dockerpg.CLI("rm", "-fv", name); removeErr != nil {
			t.Logf("remove %s: %v\n%s", name, removeErr, output)
		}
	})
	image, err := dockerpg.PostgresImage()
	if err != nil {
		t.Fatal(err)
	}
	if output, runErr := dockerpg.Run("run", "-d", "--name", name, "-P", "-e", "POSTGRES_PASSWORD=harness", image); runErr != nil {
		t.Fatalf("start PostgreSQL: %v\n%s", runErr, output)
	}
	port, err := dockerpg.DiscoverPublishedHostPort(name, "5432/tcp")
	if err != nil {
		t.Fatal(err)
	}
	dsn := fmt.Sprintf("postgres://postgres:harness@127.0.0.1:%s/postgres?sslmode=disable", port)
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if err := dockerpg.WaitReady(db, name); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), string(baseline), pgx.QueryExecModeSimpleProtocol); err != nil {
		t.Fatalf("apply %s baseline: %v", schema, err)
	}
	return dsn
}

// MalformedIDs describes one server over a real database.
type MalformedIDs struct {
	Server   *grpc.Server
	Rejected *RejectedValues
	// Requests are further requests of methods whose validation the generated
	// one does not pass, or that read a field only next to another one.
	Requests []map[string]proto.Message
}

// RunMalformedIDs calls every unary method the server registers as a customer,
// an operator and a service, with a malformed ID in one string field at a time,
// and fails for each field whose value PostgreSQL had to refuse. Methods and
// fields come from the server's descriptors, so a new one is covered without a
// list. A field a handler reads only after it found a row is reached when the
// database holds that row under ObjectID for TenantA.
func RunMalformedIDs(t *testing.T, check MalformedIDs) {
	t.Helper()
	client := serve(t, check.Server)
	callers := []struct{ name, token string }{
		{"customer", customerSession(t)}, {"operator", operatorSession(t)}, {"service", serviceToken},
	}
	streaming := map[string]bool{}
	for service, info := range check.Server.GetServiceInfo() {
		for _, method := range info.Methods {
			streaming["/"+service+"/"+method.Name] = method.IsClientStream || method.IsServerStream
		}
	}
	for _, method := range Methods(check.Server) {
		if streaming[method] {
			continue
		}
		t.Run(strings.TrimPrefix(method, "/"), func(t *testing.T) {
			generated, err := Request(method, TenantA)
			if err != nil {
				t.Fatal(err)
			}
			bases := []proto.Message{generated}
			for _, requests := range check.Requests {
				if request, ok := requests[method]; ok {
					bases = append(bases, request)
				}
			}
			reported := map[string]bool{}
			for _, base := range bases {
				for _, path := range stringFields(base.ProtoReflect().Descriptor(), 0) {
					for _, id := range malformedValues() {
						for _, message := range malformedRequests(base, path, id) {
							for _, caller := range callers {
								check.Rejected.take()
								err := invoke(client, method, message, caller.token)
								for _, statement := range check.Rejected.take() {
									if key := pathName(path) + id + statement; !reported[key] {
										reported[key] = true
										t.Errorf("%s = %q of a %s reached PostgreSQL (%s): answered %s", pathName(path), id, caller.name, statement, status.Code(err))
									}
								}
							}
						}
					}
				}
			}
		})
	}
}

// malformedRequests are base with id in the field at path, and a request that
// sets nothing else but the tenant.
func malformedRequests(base proto.Message, path []protoreflect.FieldDescriptor, id string) []proto.Message {
	alone := base.ProtoReflect().New().Interface()
	setTenant(alone, TenantA)
	requests := []proto.Message{proto.Clone(base), alone}
	setPath(requests[0].ProtoReflect(), path, id, true)
	setPath(alone.ProtoReflect(), path, id, false)
	return requests
}

// stringFields returns the path of every string field of a request, those of
// oneofs, lists and nested messages included.
func stringFields(message protoreflect.MessageDescriptor, depth int) [][]protoreflect.FieldDescriptor {
	var paths [][]protoreflect.FieldDescriptor
	fields := message.Fields()
	for i := range fields.Len() {
		field := fields.Get(i)
		switch {
		case field.IsMap():
		case field.Kind() == protoreflect.StringKind:
			paths = append(paths, []protoreflect.FieldDescriptor{field})
		case field.Kind() == protoreflect.MessageKind && depth < 3 && !strings.HasPrefix(string(field.Message().FullName()), "google.protobuf."):
			for _, nested := range stringFields(field.Message(), depth+1) {
				paths = append(paths, append([]protoreflect.FieldDescriptor{field}, nested...))
			}
		}
	}
	return paths
}

// setPath sets the field at path to id. With fillSiblings, messages it creates on
// the way get their other fields filled.
func setPath(message protoreflect.Message, path []protoreflect.FieldDescriptor, id string, fillSiblings bool) {
	field, rest := path[0], path[1:]
	switch {
	case len(rest) == 0 && field.IsList():
		message.Clear(field)
		message.Mutable(field).List().Append(protoreflect.ValueOfString(id))
	case len(rest) == 0:
		message.Set(field, protoreflect.ValueOfString(id))
	case field.IsList():
		list := message.Mutable(field).List()
		if list.Len() == 0 {
			if entry := list.AppendMutable().Message(); fillSiblings {
				fill(entry, 1)
			}
		}
		setPath(list.Get(0).Message(), rest, id, fillSiblings)
	default:
		if !message.Has(field) && fillSiblings {
			fill(message.Mutable(field).Message(), 1)
		}
		setPath(message.Mutable(field).Message(), rest, id, fillSiblings)
	}
}

func pathName(path []protoreflect.FieldDescriptor) string {
	names := make([]string, 0, len(path))
	for _, field := range path {
		names = append(names, string(field.Name()))
	}
	return strings.Join(slices.Clip(names), ".")
}
