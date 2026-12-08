package main

import (
	"context"
	"database/sql"
	"fmt"
)

// automaticTopupWriterFixture marks the audit transaction the way Purser marks every transaction that starts,
// submits or enables an automatic top-up (MarkAutomaticTopupWriter), so the fence triggers let the statement run
// and the audit measures its plan instead of the fence's refusal.
type automaticTopupWriterFixture struct{}

func automaticTopupWriterFixtureFor(id string) *automaticTopupWriterFixture {
	switch id {
	case "purser:SetAutomaticTopupSettings", "purser:InsertAutomaticTopupAttempt", "purser:UpdateAutomaticTopupAttempt":
		return &automaticTopupWriterFixture{}
	default:
		return nil
	}
}

// automaticTopupWriterMark is the statement of the purser MarkAutomaticTopupWriter query.
const automaticTopupWriterMark = `SELECT set_config('purser.automatic_topup_writer','fenced',true)`

func (f *automaticTopupWriterFixture) setup(ctx context.Context, conn *sql.Conn) error {
	if _, err := conn.ExecContext(ctx, automaticTopupWriterMark); err != nil {
		return fmt.Errorf("automatic top-up writer mark: %w", err)
	}
	return nil
}

func (f *automaticTopupWriterFixture) verify(context.Context, *sql.Conn) error { return nil }

var _ executionFixture = (*automaticTopupWriterFixture)(nil)
