package cmd

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type fakeEnrollmentPause struct {
	pause   *quartermasterpb.EnrollmentPause
	paused  *quartermasterpb.AdminPauseEnrollmentRequest
	changed bool
}

func (f *fakeEnrollmentPause) AdminPauseEnrollment(_ context.Context, req *quartermasterpb.AdminPauseEnrollmentRequest) (*quartermasterpb.AdminEnrollmentPauseResponse, error) {
	f.paused = req
	f.pause = &quartermasterpb.EnrollmentPause{Reason: req.GetReason(), PausedBy: "op-1", PausedAt: timestamppb.New(time.Unix(1_700_000_000, 0)), ExpiresAt: req.GetExpiresAt()}
	return &quartermasterpb.AdminEnrollmentPauseResponse{Pause: f.pause, Changed: true}, nil
}

func (f *fakeEnrollmentPause) AdminGetEnrollmentPause(context.Context, *quartermasterpb.AdminGetEnrollmentPauseRequest) (*quartermasterpb.AdminEnrollmentPauseResponse, error) {
	return &quartermasterpb.AdminEnrollmentPauseResponse{Pause: f.pause}, nil
}

func (f *fakeEnrollmentPause) AdminResumeEnrollment(context.Context, *quartermasterpb.AdminResumeEnrollmentRequest) (*quartermasterpb.AdminEnrollmentPauseResponse, error) {
	changed := f.pause != nil
	f.pause = nil
	return &quartermasterpb.AdminEnrollmentPauseResponse{Changed: changed}, nil
}

func TestAdminEnrollmentPauseStatusAndResume(t *testing.T) {
	f := &fakeEnrollmentPause{}
	jwt := "operator-jwt"
	run := func(step func(*bytes.Buffer) error) string {
		t.Helper()
		var out bytes.Buffer
		if err := step(&out); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	status := func(out *bytes.Buffer) error { return runEnrollmentStatus(t.Context(), out, f, jwt, false) }
	if got := run(status); !strings.Contains(got, "not paused") {
		t.Fatalf("default status = %q", got)
	}
	request, err := enrollmentPauseRequest("wave", "", time.Now())
	if err != nil || request.GetExpiresAt() != nil {
		t.Fatalf("request without an expiry = %v, %v", request, err)
	}
	if got := run(func(out *bytes.Buffer) error { return runEnrollmentPause(t.Context(), out, f, jwt, request, false) }); !strings.Contains(got, "until it is resumed") {
		t.Fatalf("pause output = %q", got)
	}
	if got := run(status); !strings.Contains(got, "PAUSED") || !strings.Contains(got, "wave") || !strings.Contains(got, "Enterprise") {
		t.Fatalf("status = %q", got)
	}
	resume := func(out *bytes.Buffer) error {
		return runEnrollmentResume(t.Context(), out, f, jwt, &quartermasterpb.AdminResumeEnrollmentRequest{Reason: "over"}, false)
	}
	if got := run(resume); !strings.Contains(got, "accepted again") {
		t.Fatalf("resume output = %q", got)
	}
	if got := run(resume); !strings.Contains(got, "Nothing to resume") {
		t.Fatalf("second resume output = %q", got)
	}
}

func TestEnrollmentPauseRequestRefusesBadInput(t *testing.T) {
	now := time.Now()
	for name, in := range map[string][2]string{"no reason": {" ", ""}, "zero expiry": {"r", "0h"}, "no duration": {"r", "soon"}} {
		if _, err := enrollmentPauseRequest(in[0], in[1], now); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	request, err := enrollmentPauseRequest("r", "2d", now)
	if err != nil || !request.GetExpiresAt().AsTime().Equal(now.Add(48*time.Hour).UTC()) {
		t.Errorf("two days = %v, %v", request.GetExpiresAt().AsTime(), err)
	}
}
