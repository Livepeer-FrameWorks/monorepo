package provisioner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"sort"
	"strings"
	"sync"

	"frameworks/cli/pkg/inventory"
)

// InspectionKeyer is the optional capability a Provisioner implements when it
// can name the question a check-mode run asks. Two calls that return one key
// run the same playbook with the same tags and role variables against the
// same host, so the answer to one is the answer to the other for as long as
// nothing changed that host in between. Commands that survey a whole cluster
// before changing it use the key to reuse a check they already ran.
type InspectionKeyer interface {
	InspectionKey(ctx context.Context, host inventory.Host, config ServiceConfig, tags []string) (string, error)
}

// InspectionKey hashes the playbook, the host as Ansible reaches it, the tags
// and the role variables the Builder renders for config.
func (r *RolePlaybookProvisioner) InspectionKey(ctx context.Context, host inventory.Host, config ServiceConfig, tags []string) (string, error) {
	vars, err := r.Builder(ctx, host, config, r.helpers())
	if err != nil {
		return "", fmt.Errorf("%s: build role vars: %w", r.RoleName, err)
	}
	playbookRel := r.PlaybookRel
	if r.PlaybookSelector != nil {
		playbookRel = r.PlaybookSelector(config)
	}
	if playbookRel == "" {
		return "", fmt.Errorf("%s: no playbook selected for mode %q", r.RoleName, config.Mode)
	}
	if r.InspectionVars != nil {
		vars = r.InspectionVars(vars)
	}
	// encoding/json writes map keys in sorted order, so equal variables hash
	// equally whatever order the builder set them in.
	rendered, err := json.Marshal(vars)
	if err != nil {
		return "", fmt.Errorf("%s: encode role vars: %w", r.RoleName, err)
	}
	sortedTags := append([]string(nil), tags...)
	sort.Strings(sortedTags)
	sum := sha256.New()
	for _, part := range []string{r.GetName(), playbookRel, host.Name, hostAddressFor(host), host.User, strings.Join(sortedTags, ",")} {
		fmt.Fprintf(sum, "%d:%s\n", len(part), part)
	}
	sum.Write(rendered)
	return hex.EncodeToString(sum.Sum(nil)), nil
}

// RoleInspectionVars returns role variables as a check of the role depends on
// them. It must return a copy when it changes anything: the variables it is
// given are the ones the role runs with.
type RoleInspectionVars func(vars map[string]any) map[string]any

// issuedLeafPlaceholder stands in for the bytes of a bootstrap gRPC leaf.
const issuedLeafPlaceholder = "<bootstrap leaf issued per render>"

// serviceInspectionVars is the generic service roles' view of their variables.
// Every render issues a new bootstrap gRPC leaf certificate and key, and both
// roles (go_service and compose_stack tasks/pki.yml) write the rendered pair
// only when the pair installed on the host does not verify against the CA
// bundle. A check therefore depends on whether a leaf is rendered, on the CA
// bundle and on the paths, never on the leaf's bytes.
func serviceInspectionVars(vars map[string]any) map[string]any {
	view := maps.Clone(vars)
	for _, key := range []string{"go_service_internal_tls_cert_pem", "go_service_internal_tls_key_pem"} {
		if pem, ok := view[key].(string); ok && pem != "" {
			view[key] = issuedLeafPlaceholder
		}
	}
	if pki, ok := view["compose_stack_pki"].(map[string]any); ok {
		pki = maps.Clone(pki)
		for _, key := range []string{"cert_pem", "key_pem"} {
			if pem, isString := pki[key].(string); isString && pem != "" {
				pki[key] = issuedLeafPlaceholder
			}
		}
		view["compose_stack_pki"] = pki
	}
	return view
}

// mutationLog counts, for the life of the process, the role runs that may
// have changed a host. A check-mode result is only as good as the host state
// it read; a caller that kept one compares the counts it saw when the check
// ran with the counts now.
type mutationLog struct {
	mu         sync.Mutex
	byRole     map[string]uint64
	byHostRole map[hostRole]uint64
}

type hostRole struct {
	host string
	role string
}

var mutations = &mutationLog{byRole: map[string]uint64{}, byHostRole: map[hostRole]uint64{}}

// MutationMark is the state of the mutation log as one check depends on it.
type MutationMark struct {
	role uint64
	host uint64
}

// RecordMutation notes that the role run by provisionerName is about to
// change, or may change, hostName. Every role run outside check mode records
// one. Callers that change a managed service without a role run (a failover,
// a restart over SSH) record it too.
func RecordMutation(hostName, provisionerName string) {
	mutations.mu.Lock()
	defer mutations.mu.Unlock()
	mutations.byRole[provisionerName]++
	mutations.byHostRole[hostRole{host: hostName, role: provisionerName}]++
}

// CurrentMutationMark returns the mark a check of provisionerName on hostName
// depends on: the runs of provisionerName on any host, and the runs of the
// host-level roles in substrate on hostName. A role run on one node of a
// clustered service can change what a check of another node reports
// (replication roles, peer lists), so the role count covers every host. Two
// equal marks mean none of those runs happened in between.
func CurrentMutationMark(hostName, provisionerName string, substrate []string) MutationMark {
	mutations.mu.Lock()
	defer mutations.mu.Unlock()
	mark := MutationMark{role: mutations.byRole[provisionerName]}
	for _, role := range substrate {
		mark.host += mutations.byHostRole[hostRole{host: hostName, role: role}]
	}
	return mark
}
