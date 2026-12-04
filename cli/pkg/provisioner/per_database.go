package provisioner

import "sync"

// databaseReadConcurrency bounds the per-database reads run at once. They all
// go through one host, each on a connection of its own.
const databaseReadConcurrency = 4

// readPerDatabase runs read for every name, at most databaseReadConcurrency at
// a time, and returns the results by name. On failure it returns the error of
// the first failing name in the order of names, as a loop over them would. A
// ledger or marker read is a connection and one SELECT; a cluster has a dozen
// service databases and every gate reads all of them.
func readPerDatabase[T any](names []string, read func(name string) (T, error)) (map[string]T, error) {
	results := make([]T, len(names))
	errs := make([]error, len(names))
	slots := make(chan struct{}, databaseReadConcurrency)
	var wg sync.WaitGroup
	for i, name := range names {
		wg.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			results[i], errs[i] = read(name)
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
