//go:build schema_verify

package grpc

import (
	"context"
	"errors"
	"testing"
	"time"

	emailpkg "github.com/Livepeer-FrameWorks/monorepo/pkg/email"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	"github.com/google/uuid"
	"github.com/sirupsen/logrus"
)

// A password reset a person just asked for is sent at once while older mail
// fails or hangs in SMTP, and the answer for an address without an account is
// the same.
func TestAccountEmailOutbox_RequestedMailGoesOutPastFailingMail_RealPG(t *testing.T) {
	db := startCommodoreRealPG(t)
	ctx := t.Context()
	tenant, known := uuid.NewString(), uuid.NewString()
	if _, err := db.ExecContext(ctx, `INSERT INTO commodore.users(id,tenant_id,email,verified) VALUES($1,$2,'known@example.test',true)`, known, tenant); err != nil {
		t.Fatal(err)
	}
	for _, email := range []string{"refused-1@example.test", "refused-2@example.test", "hanging@example.test"} {
		id := uuid.NewString()
		if _, err := db.ExecContext(ctx, `INSERT INTO commodore.users(id,tenant_id,email,verified) VALUES($1,$2,$3,false)`, id, tenant, email); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO commodore.account_email_outbox(user_id,tenant_id,purpose,next_attempt_at) VALUES($1,$2,'verification',NOW()-INTERVAL '1 hour')`, id, tenant); err != nil {
			t.Fatal(err)
		}
	}
	release := make(chan struct{})
	defer close(release)
	resets := make(chan string, 4)
	s := &CommodoreServer{db: db, logger: logrus.New()}
	s.runtimeSettings = func() RuntimeSettings {
		var settings RuntimeSettings
		settings.Branding.WebAppURL = "https://app.example.test"
		return settings
	}
	s.verificationEmailSendFn = func(email, _ string) error {
		if email == "hanging@example.test" {
			<-release
		}
		return errors.New("relay refused the message")
	}
	s.securityEmailSendFn = func(_ context.Context, message emailpkg.Message) error {
		resets <- message.To
		return nil
	}

	unknown, err := s.ForgotPassword(ctx, &commodorepb.ForgotPasswordRequest{Email: "nobody@example.test"})
	if err != nil {
		t.Fatal(err)
	}
	answer, err := s.ForgotPassword(ctx, &commodorepb.ForgotPasswordRequest{Email: "known@example.test"})
	if err != nil {
		t.Fatal(err)
	}
	if answer.GetMessage() != unknown.GetMessage() || answer.GetSuccess() != unknown.GetSuccess() {
		t.Fatalf("answers differ: %v for an account, %v without one", answer, unknown)
	}
	select {
	case to := <-resets:
		if to != "known@example.test" {
			t.Fatalf("reset mailed to %q", to)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the requested password reset waited behind mail that cannot be delivered")
	}
}

// A password reset is worth sending for an hour only: after a failed attempt it
// does not wait behind all the other mail that is due.
func TestAccountEmailOutbox_FailedResetGoesBeforeOtherMail_RealPG(t *testing.T) {
	db := startCommodoreRealPG(t)
	ctx := t.Context()
	tenant := uuid.NewString()
	if _, err := db.ExecContext(ctx, `INSERT INTO commodore.account_email_outbox(user_id,tenant_id,purpose,next_attempt_at)
		SELECT gen_random_uuid(),$1,'verification',NOW()-INTERVAL '1 hour' FROM generate_series(1,20)`, tenant); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO commodore.account_email_outbox(user_id,tenant_id,purpose,status,attempts,next_attempt_at,payload)
		VALUES(gen_random_uuid(),$1,'password_reset','security_pending',2,NOW()-INTERVAL '1 second','{}')`, tenant); err != nil {
		t.Fatal(err)
	}
	s := &CommodoreServer{db: db, logger: logrus.New()}
	claimed, err := s.claimAccountEmailOutboxBatch(ctx)
	if err != nil || len(claimed) != 1 {
		t.Fatalf("claimed %+v %v", claimed, err)
	}
	if claimed[0].purpose != accountEmailPurposePasswordReset {
		t.Fatalf("the worker sends %s before a password reset that failed twice", claimed[0].purpose)
	}
}

// One pass of the polling worker reaches every due mail: a failed mail waits
// out its own backoff and ends neither the pass nor the turn of the others,
// and mail that never failed goes first.
func TestAccountEmailOutbox_FailedMailBacksOffAlone_RealPG(t *testing.T) {
	db := startCommodoreRealPG(t)
	ctx := t.Context()
	tenant := uuid.NewString()
	for _, mail := range []struct {
		email    string
		attempts int
	}{{"refused-1@example.test", 3}, {"refused-2@example.test", 1}, {"fine-1@example.test", 0}, {"fine-2@example.test", 0}} {
		id := uuid.NewString()
		if _, err := db.ExecContext(ctx, `INSERT INTO commodore.users(id,tenant_id,email,verified) VALUES($1,$2,$3,false)`, id, tenant, mail.email); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO commodore.account_email_outbox(user_id,tenant_id,purpose,attempts,next_attempt_at)
			VALUES($1,$2,'verification',$3::int,NOW()-($3::int + 1) * INTERVAL '1 minute')`, id, tenant, mail.attempts); err != nil {
			t.Fatal(err)
		}
	}
	var order []string
	s := &CommodoreServer{db: db, logger: logrus.New()}
	s.verificationEmailSendFn = func(email, _ string) error {
		order = append(order, email)
		if email[:7] == "refused" {
			return errors.New("relay refused the message")
		}
		return nil
	}
	s.accountEmailOutboxWorker().Drain(ctx)

	if len(order) != 4 || order[0][:4] != "fine" || order[1][:4] != "fine" {
		t.Fatalf("one pass tried %v; want all four, the two that never failed first", order)
	}
	var completed, deferred int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FILTER (WHERE status='completed'),
		count(*) FILTER (WHERE status='pending' AND next_attempt_at > NOW()) FROM commodore.account_email_outbox`).Scan(&completed, &deferred); err != nil {
		t.Fatal(err)
	}
	if completed != 2 || deferred != 2 {
		t.Fatalf("after the pass: %d delivered, %d backing off; want 2 and 2", completed, deferred)
	}
}
