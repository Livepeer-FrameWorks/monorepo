//go:build schema_verify

package platformissues

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"frameworks/api_incidents/internal/lookouttest"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	pb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/lookout"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestPlatformIssuePublication_RealPG(t *testing.T) {
	testPlatformIssuePublication(t, lookouttest.StartPostgres(t))
}

func TestPlatformIssuePublication_RealYugabyte(t *testing.T) {
	testPlatformIssuePublication(t, lookouttest.StartYugabyte(t))
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func testPlatformIssuePublication(t *testing.T, db *sql.DB) {
	t.Helper()
	ctx := context.Background()
	serviceCtx := context.WithValue(ctx, ctxkeys.KeyAuthType, "service")
	actor, tenant := uuid.NewString(), uuid.NewString()
	jwtCtx := context.WithValue(ctx, ctxkeys.KeyAuthType, "jwt")
	jwtCtx = context.WithValue(jwtCtx, ctxkeys.KeyUserID, actor)
	jwtCtx = context.WithValue(jwtCtx, ctxkeys.KeyTenantID, uuid.NewString())
	operator := context.WithValue(jwtCtx, ctxkeys.KeyPlatformOperator, true)
	cfg := Settings{MarketingURL: "https://frameworks.test"}
	svc := &Service{DB: db, TenantID: tenant, Settings: func() Settings { return cfg }}

	draft := &pb.SavePlatformIssueRequest{
		RequestId: uuid.NewString(),
		Content: &pb.PlatformIssueContent{
			Kind: "known_issue", Status: "identified", Title: "Missing recordings",
			ImpactSummary: "Public impact", Message: "We are recovering affected recordings.",
			Scope:        []*pb.PlatformIssueScope{{Component: "dvr", Region: "global", Impact: "degraded"}},
			AffectedFrom: timestamppb.New(time.Now().Add(-time.Hour)),
		},
		InternalReference: "private incident notes",
	}
	requireCode := func(err error, code codes.Code) {
		t.Helper()
		if status.Code(err) != code {
			t.Fatalf("got %v, want %s", err, code)
		}
	}
	for _, caller := range []context.Context{ctx, serviceCtx, jwtCtx} {
		_, err := svc.SavePlatformIssue(caller, draft)
		requireCode(err, codes.PermissionDenied)
	}
	first, err := svc.SavePlatformIssue(operator, draft)
	if err != nil {
		t.Fatalf("platform operator with no feature settings cannot save a draft: %v", err)
	}
	_, err = svc.SavePlatformIssue(context.WithValue(operator, ctxkeys.KeyUserID, "invalid-user-id"), draft)
	requireCode(err, codes.PermissionDenied)
	replayed, err := svc.SavePlatformIssue(operator, draft)
	if err != nil || replayed.GetId() != first.GetId() || first.GetId() == first.GetPublicId() {
		t.Fatalf("idempotent draft = %v, %v", replayed, err)
	}
	read := func() *pb.PublishedPlatformIssues {
		t.Helper()
		data, readErr := svc.ReadPublishedPlatformIssues(serviceCtx, &pb.ReadPublishedPlatformIssuesRequest{})
		if readErr != nil {
			t.Fatal(readErr)
		}
		return data
	}
	if data := read(); len(data.GetOpen())+len(data.GetRecent()) != 0 {
		t.Fatal("draft leaked into public feed")
	}

	cfg.DiscordURL = "https://discord.com/api/webhooks/123456789012345678/secret"
	draft.Id, draft.ExpectedVersion, draft.RequestId, draft.Publish = first.GetId(), first.GetVersion(), uuid.NewString(), true
	newIssue, err := svc.SavePlatformIssue(operator, draft)
	if err != nil || newIssue.GetPublishedRevision() != 1 {
		t.Fatalf("publish = %v, %v", newIssue, err)
	}
	if repeated, repeatErr := svc.SavePlatformIssue(operator, draft); repeatErr != nil || repeated.GetPublishedRevision() != 1 {
		t.Fatalf("repeat publish = %v, %v", repeated, repeatErr)
	}
	draft.RequestId = uuid.NewString()
	_, err = svc.SavePlatformIssue(operator, draft)
	requireCode(err, codes.Aborted)
	data := read()
	raw, err := protojson.Marshal(data)
	if err != nil || len(data.GetOpen()) != 1 || data.GetOpen()[0].GetScope()[0].GetRegion() != "global" ||
		strings.Contains(string(raw), "private incident notes") || strings.Contains(string(raw), actor) ||
		strings.Contains(string(raw), tenant) || strings.Contains(string(raw), first.GetId()) {
		t.Fatalf("unexpected public feed %s, %v", raw, err)
	}
	other := &Service{DB: db, TenantID: uuid.NewString(), Settings: svc.Settings}
	isolated, err := other.ReadPublishedPlatformIssues(serviceCtx, &pb.ReadPublishedPlatformIssuesRequest{})
	if err != nil || len(isolated.GetOpen()) != 0 {
		t.Fatalf("foreign system tenant saw publications: %v, %v", isolated, err)
	}

	draft.ExpectedVersion, draft.RequestId, draft.Publish = newIssue.GetVersion(), uuid.NewString(), false
	draft.Content.Message = "Unpublished edit"
	edited, err := svc.SavePlatformIssue(operator, draft)
	if err != nil || read().GetOpen()[0].GetUpdates()[0].GetMessage() == "Unpublished edit" {
		t.Fatalf("private edit became public: %v", err)
	}
	draft.ExpectedVersion, draft.RequestId, draft.Publish = edited.GetVersion(), uuid.NewString(), true
	draft.Content.Status, draft.Content.Message = "resolved", "New recordings are working. Recovery of earlier recordings is complete."
	finished, err := svc.SavePlatformIssue(operator, draft)
	if err != nil || finished.GetPublishedRevision() != 2 {
		t.Fatalf("resolve = %v, %v", finished, err)
	}
	data = read()
	if len(data.GetOpen()) != 0 || len(data.GetRecent()) != 1 || len(data.GetRecent()[0].GetUpdates()) != 2 {
		t.Fatalf("history after resolution: %v", data)
	}

	var methods []string
	worker := &DiscordWorker{Service: svc, Logger: logging.NewLoggerWithService("lookout-test"), HTTP: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		methods = append(methods, req.Method)
		if len(methods) > 3 {
			t.Fatal("an older queued update went to Discord after a manual resolution")
		}
		var message discordBody
		if decodeErr := json.NewDecoder(req.Body).Decode(&message); decodeErr != nil || message.AllowedMentions.Parse == nil ||
			len(message.AllowedMentions.Parse) != 0 || strings.Contains(message.Embeds[0].Description, "private incident") {
			t.Fatalf("unexpected Discord payload: %+v, %v", message, decodeErr)
		}
		if len(methods) == 1 {
			if req.URL.Query().Get("wait") != "true" || !strings.Contains(message.Embeds[0].URL, finished.GetPublicId()) {
				t.Fatal("first announcement lacks confirmation or permalink")
			}
			return nil, errors.New("response lost after send")
		}
		if !strings.HasSuffix(req.URL.Path, "/messages/223456789012345678") {
			t.Fatal("update did not edit the adopted Discord message")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("{}"))}, nil
	})}}
	process := func(want bool) {
		t.Helper()
		if more, processErr := worker.process(ctx); more != want || processErr != nil {
			t.Fatalf("worker advanced = %t, %v; want %t", more, processErr, want)
		}
	}
	process(true)
	process(false)
	adopted, err := svc.ActOnPlatformIssue(operator, &pb.ActOnPlatformIssueRequest{
		Id: first.GetId(), ExpectedVersion: finished.GetVersion(), RequestId: uuid.NewString(), Action: "adopt",
		Revision: 1, DiscordMessageId: "223456789012345678",
	})
	if err != nil {
		t.Fatal(err)
	}
	process(true)
	if len(methods) != 2 || methods[0] != "POST" || methods[1] != "PATCH" {
		t.Fatalf("unexpected create/edit sequence: %v", methods)
	}
	_, err = svc.ActOnPlatformIssue(operator, &pb.ActOnPlatformIssueRequest{
		Id: first.GetId(), ExpectedVersion: adopted.GetVersion(), RequestId: uuid.NewString(), Action: "withdraw",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(read().GetRecent()) != 0 {
		t.Fatal("withdrawn content remained public")
	}
	process(true)

	draft.Id, draft.ExpectedVersion, draft.RequestId = "", 0, uuid.NewString()
	draft.Content.Status, draft.Content.Message = "identified", "An earlier announcement was queued."
	queued, err := svc.SavePlatformIssue(operator, draft)
	if err != nil {
		t.Fatal(err)
	}
	draft.Id, draft.ExpectedVersion, draft.RequestId = queued.GetId(), queued.GetVersion(), uuid.NewString()
	draft.Content.Status, draft.Content.Message = "resolved", "Resolution already announced manually."
	draft.AlreadyAnnounced = true
	if _, err = svc.SavePlatformIssue(operator, draft); err != nil {
		t.Fatal(err)
	}
	process(false)

	cfg.DiscordURL = ""
	draft.Id, draft.ExpectedVersion, draft.RequestId = "", 0, uuid.NewString()
	draft.Content.Status, draft.Content.Message = "identified", "The public site is the only destination."
	draft.AlreadyAnnounced = false
	statusOnly, err := svc.SavePlatformIssue(operator, draft)
	if err != nil || len(statusOnly.GetDeliveries()) != 1 || statusOnly.GetDeliveries()[0].GetState() != "disabled" {
		t.Fatalf("publication without Discord = %v, %v", statusOnly, err)
	}
	if open := read().GetOpen(); len(open) != 1 || open[0].GetPublicId() != statusOnly.GetPublicId() {
		t.Fatalf("publication without Discord missing from public feed: %v", open)
	}
}
