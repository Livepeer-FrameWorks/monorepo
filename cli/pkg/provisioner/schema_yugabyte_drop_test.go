//go:build schema_verify

package provisioner

import (
	"errors"
	"strings"
	"testing"
)

func TestYugabyteDropRetriesRestartRead(t *testing.T) {
	calls := 0
	ybDropDatabaseWithQuery(t, "quartermaster_upgrade_distributed", func(sql string) (string, error) {
		if !strings.HasPrefix(sql, "DROP DATABASE ") {
			t.Fatalf("unexpected query: %s", sql)
		}
		calls++
		if calls == 1 {
			return "ERROR: Restart read required", errors.New("exit status 3")
		}
		return "", nil
	})
	if calls != 2 {
		t.Fatalf("drop attempts = %d, want 2", calls)
	}
}
