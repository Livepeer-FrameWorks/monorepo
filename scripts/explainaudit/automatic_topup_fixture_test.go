package main

import (
	"strings"
	"testing"
	"time"
)

// The fixture marks the audit transaction with Purser's own MarkAutomaticTopupWriter statement, and only for the
// statements Purser runs after that mark; the fence stays closed to everything else.
func TestAutomaticTopupWriterFixtureUsesPursersMark(t *testing.T) {
	b, err := newCatalogBuilder("../..")
	if err != nil {
		t.Fatal(err)
	}
	queries, err := b.sqlcQueries(service{database: "purser", module: "api_billing", sqlcDir: "internal/database/purserdb"})
	if err != nil {
		t.Fatal(err)
	}
	var mark string
	for _, q := range queries {
		if q.Name == "MarkAutomaticTopupWriter" {
			mark = q.SQL
		}
	}
	if _, body, _ := strings.Cut(mark, "\n"); strings.TrimSpace(body) != automaticTopupWriterMark {
		t.Fatalf("fixture mark %q differs from Purser's MarkAutomaticTopupWriter %q", automaticTopupWriterMark, mark)
	}
	for _, id := range []string{"purser:SetAutomaticTopupSettings", "purser:InsertAutomaticTopupAttempt", "purser:UpdateAutomaticTopupAttempt"} {
		if _, ok := executionFixtureFor(id, time.Now()).(*automaticTopupWriterFixture); !ok {
			t.Errorf("%s runs after Purser's writer mark but the audit does not mark it", id)
		}
	}
	for _, id := range []string{"purser:DisableAutomaticTopup", "purser:TouchAutomaticTopup"} {
		if executionFixtureFor(id, time.Now()) != nil {
			t.Errorf("%s must meet the fence unmarked", id)
		}
	}
}
