package erasure

import (
	"errors"
	"fmt"
	"path"
	"strings"

	dbsql "github.com/Livepeer-FrameWorks/monorepo/pkg/database/sql"
)

// Stores is the registry of everything outside the databases.
type Stores struct {
	// Kafka is keyed by topic, ObjectStorage by key prefix and Redis by key
	// pattern, with {name} for each variable part.
	Kafka         map[string]*Store `yaml:"kafka"`
	ObjectStorage map[string]*Store `yaml:"object_storage"`
	Redis         map[string]*Store `yaml:"redis"`
	Outside       map[string]*Store `yaml:"outside"`
}

// Store is the rule of one store that is not a table.
type Store struct {
	Rule  Rule   `yaml:"rule"`
	Holds string `yaml:"holds"`
	// After is when the data is gone, counted from when it was written.
	After Duration `yaml:"after"`
	// Code lists the files, relative to the repository, that write to the store.
	Code []string `yaml:"code"`
	// Check says where a person looks before confirming that an outside system
	// holds nothing of an account any more.
	Check string `yaml:"check"`
	// Hosts lists the API hosts of an outside system that the code names.
	Hosts []string `yaml:"hosts"`
}

// LoadStores reads and validates the registry of the other stores.
func LoadStores() (*Stores, error) {
	content, err := dbsql.Content.ReadFile(path.Join(registryDir, storesFile))
	if err != nil {
		return nil, err
	}
	return parseStores(content)
}

func parseStores(content []byte) (*Stores, error) {
	var stores Stores
	if err := decodeStrict(content, &stores); err != nil {
		return nil, fmt.Errorf("erasure registry of stores: %w", err)
	}
	var problems []error
	for kind, entries := range map[string]map[string]*Store{
		"kafka": stores.Kafka, "object_storage": stores.ObjectStorage, "redis": stores.Redis, "outside": stores.Outside,
	} {
		for name, store := range entries {
			fail := func(problem string) { problems = append(problems, fmt.Errorf("%s %s: %s", kind, name, problem)) }
			switch {
			case store == nil:
				fail("has no rule")
				continue
			case store.Rule == RuleExpires && store.After <= 0:
				fail("rule expires needs a duration (after)")
			case store.Rule != RuleExpires && store.After != 0:
				fail("only rule expires has a duration")
			case store.Rule != RuleExpires && store.Rule != RuleDelete && store.Rule != RuleNotPersonal:
				fail(fmt.Sprintf("rule %q is not possible for this store", store.Rule))
			}
			if strings.TrimSpace(store.Holds) == "" {
				fail("does not say what it holds")
			}
			if kind == "outside" && len(store.Code) == 0 {
				fail("names no code that writes to it")
			}
			if store.Check != "" && (kind != "outside" || store.Rule != RuleDelete) {
				fail("says where to look, but nobody confirms it")
			}
		}
	}
	return &stores, errors.Join(problems...)
}
