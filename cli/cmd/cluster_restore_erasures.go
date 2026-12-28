package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"frameworks/cli/internal/ux"
	"frameworks/cli/pkg/backup"
	"frameworks/cli/pkg/provisioner"
	"frameworks/cli/pkg/ssh"
)

// erasureDatabase holds the requests to erase accounts.
const erasureDatabase = "commodore"

// recordedErasure is a request to erase an account as the database stores it.
type recordedErasure struct {
	ID          string    `json:"id"`
	TenantID    string    `json:"tenant_id"`
	Reference   string    `json:"reference"`
	Verified    string    `json:"verification_method"`
	State       string    `json:"state"`
	CompletedAt time.Time `json:"completed_at"`
}

// readRecordedErasures reads every request to erase an account from a copy of
// Commodore's database. A copy from before the table existed has none.
func readRecordedErasures(ctx context.Context, runner ssh.StreamRunner, server provisioner.DatabaseServer, database string) ([]recordedErasure, error) {
	present, err := provisioner.DatabaseQuery(ctx, runner, server, database, "SELECT to_regclass('commodore.account_erasures') IS NOT NULL")
	if err != nil || strings.TrimSpace(present) != "t" {
		return nil, err
	}
	rows, err := provisioner.DatabaseQuery(ctx, runner, server, database, "SELECT row_to_json(request) FROM (SELECT id, tenant_id, reference, verification_method, state, completed_at FROM commodore.account_erasures ORDER BY requested_at, tenant_id) request")
	if err != nil {
		return nil, err
	}
	var found []recordedErasure
	for line := range strings.Lines(rows) {
		if line = strings.TrimSpace(line); line == "" {
			continue
		}
		var request recordedErasure
		if err = json.Unmarshal([]byte(line), &request); err != nil {
			return nil, fmt.Errorf("read the erasure requests of %s: %w", database, err)
		}
		found = append(found, request)
	}
	return found, nil
}

// erasuresAfterBackup reads from the live database, before it is replaced, which
// accounts a backup can bring back: those whose erasure was not complete when the
// backup was made.
func erasuresAfterBackup(ctx context.Context, rc *resolvedCluster, pool *ssh.Pool, made time.Time) ([]recordedErasure, error) {
	plan, err := planRestoreTargets(ctx, rc, pool, backupSelection{databases: []string{erasureDatabase}})
	if err != nil {
		return nil, err
	}
	target, found := plan.database(backup.DatabaseKey("", erasureDatabase))
	if !found {
		return nil, fmt.Errorf("the cluster manifest has no %s database", erasureDatabase)
	}
	runner, err := backupRunnerFn(target.host, pool)
	if err != nil {
		return nil, err
	}
	requests, err := readRecordedErasures(ctx, runner, target.server, erasureDatabase)
	return slices.DeleteFunc(requests, func(r recordedErasure) bool {
		return r.State == "completed" && r.CompletedAt.Before(made.Add(-erasureBackupMargin))
	}), err
}

// erasuresMissingAfterRestore compares the copy that a restore kept with the
// database that replaced it.
func erasuresMissingAfterRestore(ctx context.Context, runner ssh.StreamRunner, server provisioner.DatabaseServer) ([]recordedErasure, error) {
	previous, err := readRecordedErasures(ctx, runner, server, erasureDatabase+provisioner.RestorePreviousSuffix)
	if err != nil {
		return nil, err
	}
	live, err := readRecordedErasures(ctx, runner, server, erasureDatabase)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(previous, func(before recordedErasure) bool {
		return slices.ContainsFunc(live, func(now recordedErasure) bool {
			return now.TenantID == before.TenantID && now.State == "completed"
		})
	}), nil
}

// printErasuresToRepeat names each erasure that has to run again, with its
// command, or says that they could not be read.
func printErasuresToRepeat(out io.Writer, erasures []recordedErasure, readErr error, why string) {
	if readErr != nil {
		ux.Warn(out, fmt.Sprintf("The erasure requests could not be read (%v). Erased accounts can be back: run every erasure of your case records again that was not complete when the backup was made, with `frameworks admin tenants erase <tenant-id> --apply --again`.", readErr))
		return
	}
	if len(erasures) == 0 {
		return
	}
	ux.Warn(out, fmt.Sprintf("%d erasures have to run again. %s", len(erasures), why))
	fmt.Fprintln(out, "Do this before the platform is used again. If a command says that the account is not closed, close it first with `frameworks admin tenants deactivate`.")
	for _, request := range erasures {
		fmt.Fprintf(out, "  frameworks admin tenants erase %s --apply --again --reference %s --verified-by %s\n", request.TenantID, ssh.ShellQuote(request.Reference), ssh.ShellQuote(request.Verified))
	}
}
