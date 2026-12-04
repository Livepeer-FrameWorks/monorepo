package provisioner

import (
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

// Per-database reads run side by side, never more than
// databaseReadConcurrency at once, and every database gets its own result.
func TestReadPerDatabaseReadsSideBySideWithinTheBound(t *testing.T) {
	names := make([]string, 0, 11)
	for i := range 11 {
		names = append(names, fmt.Sprintf("db%02d", i))
	}
	var (
		mu               sync.Mutex
		running, maximum int
	)
	results, err := readPerDatabase(names, func(name string) (string, error) {
		mu.Lock()
		running++
		maximum = max(maximum, running)
		mu.Unlock()
		time.Sleep(5 * time.Millisecond)
		mu.Lock()
		running--
		mu.Unlock()
		return "ledger of " + name, nil
	})
	if err != nil {
		t.Fatalf("readPerDatabase: %v", err)
	}
	if maximum < 2 || maximum > databaseReadConcurrency {
		t.Errorf("%d reads ran at once, want more than one and at most %d", maximum, databaseReadConcurrency)
	}
	for _, name := range names {
		if results[name] != "ledger of "+name {
			t.Errorf("%s = %q, want its own ledger", name, results[name])
		}
	}
}

// A failed read fails the whole read with the error of the first failing
// database in the order asked, whichever read finished first.
func TestReadPerDatabaseReportsTheFirstFailureInOrder(t *testing.T) {
	names := []string{"bosun", "commodore", "foghorn", "purser"}
	results, err := readPerDatabase(names, func(name string) (int, error) {
		switch name {
		case "commodore":
			time.Sleep(20 * time.Millisecond)
			return 0, errors.New("commodore: connection refused")
		case "purser":
			return 0, errors.New("purser: relation _migrations does not exist")
		}
		return 1, nil
	})
	if err == nil || err.Error() != "commodore: connection refused" {
		t.Fatalf("err = %v, want commodore's error", err)
	}
	if results != nil {
		t.Fatalf("results = %v, want none with a failed read", results)
	}
}
