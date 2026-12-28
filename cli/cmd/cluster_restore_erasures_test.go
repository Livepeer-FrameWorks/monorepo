package cmd

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"frameworks/cli/pkg/backup"
	"frameworks/cli/pkg/provisioner"
	"frameworks/cli/pkg/ssh"
)

// erasureRowsRunner answers the reads of the erasure requests by database.
type erasureRowsRunner map[string]string

func (r erasureRowsRunner) RunStream(_ context.Context, command string, _ io.Reader, w io.Writer) (*ssh.CommandResult, error) {
	name := erasureDatabase
	if strings.Contains(command, erasureDatabase+provisioner.RestorePreviousSuffix) {
		name += provisioner.RestorePreviousSuffix
	}
	rows, known := r[name]
	if !known {
		return nil, errors.New("no such database")
	}
	if strings.Contains(command, "to_regclass") {
		rows = "t\n"
	}
	_, err := io.WriteString(w, rows)
	return &ssh.CommandResult{}, err
}

func erasureRow(tenant, state, completed string) string {
	return `{"id":"i","tenant_id":"` + tenant + `","reference":"case 17","verification_method":"owner's letter","state":"` + state + `","completed_at":` + completed + "}\n"
}

// Dropping the previous database also drops the only record of an erasure that
// the restored one does not know.
func TestRestoreNamesTheErasuresThatHaveToRunAgain(t *testing.T) {
	runner := erasureRowsRunner{
		"commodore__prerestore": erasureRow("gone", "completed", `"2027-01-02T00:00:00+00:00"`) + erasureRow("again", "completed", `"2027-01-02T00:00:00+00:00"`) + erasureRow("open", "erasing", "null"),
		"commodore":             erasureRow("again", "completed", `"2027-01-03T00:00:00+00:00"`) + erasureRow("open", "requested", "null"),
	}
	server := provisioner.DatabaseServer{Engine: backup.EnginePostgres, Port: 5432}
	missing, err := erasuresMissingAfterRestore(t.Context(), runner, server)
	if err != nil || len(missing) != 2 || missing[0].TenantID != "gone" || missing[1].TenantID != "open" {
		t.Fatalf("missing = %+v, %v; want the erased account that is back and the one not finished", missing, err)
	}
	var out bytes.Buffer
	printErasuresToRepeat(&out, missing, nil, "why")
	if want := `erase gone --apply --again --reference 'case 17' --verified-by 'owner'"'"'s letter'`; !strings.Contains(out.String(), want) && !strings.Contains(out.String(), `erase gone --apply --again --reference 'case 17' --verified-by 'owner'\''s letter'`) {
		t.Errorf("output lacks a command that can be typed:\n%s", out.String())
	}
	delete(runner, "commodore")
	_, err = erasuresMissingAfterRestore(t.Context(), runner, server)
	out.Reset()
	printErasuresToRepeat(&out, nil, err, "why")
	if err == nil || !strings.Contains(out.String(), "could not be read") || !strings.Contains(out.String(), "--again") {
		t.Errorf("err = %v, output %q; an unread list must not look like an empty one", err, out.String())
	}
}
