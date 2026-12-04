package provisioner

import (
	"sync"
	"time"
)

// databaseReadConcurrency bounds the per-database reads this process runs at
// once, across every caller. They go through one database host, each on SSH
// connections of its own, and sshd starts dropping new connections past ten
// unauthenticated at a time; callers that read for several services at once
// must not multiply the bound.
const databaseReadConcurrency = 4

var databaseReadSlots = make(chan struct{}, databaseReadConcurrency)

// withDatabaseReadSlot runs read while holding one of the process's database
// read slots. read must not take a slot itself.
func withDatabaseReadSlot(read func()) {
	databaseReadSlots <- struct{}{}
	defer func() { <-databaseReadSlots }()
	read()
}

// yugabyteSSHReadTimeout bounds one ledger or marker read through a Yugabyte
// node: uploading the SQL file is three SSH connections and the query a
// fourth, and several such reads share the node at once.
const yugabyteSSHReadTimeout = 15 * time.Second

// readPerDatabase runs read for every name, at most databaseReadConcurrency at
// a time, and returns the results by name. On failure it returns the error of
// the first failing name in the order of names, as a loop over them would. A
// ledger or marker read is a connection and one SELECT; a cluster has a dozen
// service databases and every gate reads all of them.
func readPerDatabase[T any](names []string, read func(name string) (T, error)) (map[string]T, error) {
	results := make([]T, len(names))
	errs := make([]error, len(names))
	var wg sync.WaitGroup
	for i, name := range names {
		wg.Go(func() {
			withDatabaseReadSlot(func() { results[i], errs[i] = read(name) })
		})
	}
	wg.Wait()
	out := make(map[string]T, len(names))
	for i, name := range names {
		if errs[i] != nil {
			return nil, errs[i]
		}
		out[name] = results[i]
	}
	return out, nil
}
