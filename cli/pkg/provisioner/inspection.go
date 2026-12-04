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

	"frameworks/cli/pkg/ansiblerun"
	"frameworks/cli/pkg/inventory"
)

// RoleRender is one render of a role for one host: the playbook and the role
// variables. Every run made through it uses exactly those variables, and Key
// names them, so a result kept under Key is the result of that render and of
// no other. Two renders with one key run the same playbook with the same
// tags and role variables against the same host, so the answer to a
// read-only run of one is the answer to the other for as long as nothing
// changed that host in between. Commands that survey a whole cluster before
// changing it use the key to reuse a check they already ran. Naming a render
// and running it must be one render: a render reads release artifacts through
// a cache that can change between two.
type RoleRender interface {
	// Key hashes the playbook, the host as Ansible reaches it, tags and the
	// role variables of this render.
	Key(tags []string) (string, error)
	// InspectChanges, CheckDiff and Validate are the provisioner's methods of
	// those names, run with this render.
	InspectChanges(ctx context.Context, tags []string) (ChangeInspection, error)
	CheckDiff(ctx context.Context) error
	Validate(ctx context.Context) error
}

// RoleRenderer is the optional capability a Provisioner implements when a
// caller can render once and both name and run that render.
type RoleRenderer interface {
	Render(ctx context.Context, host inventory.Host, config ServiceConfig) (RoleRender, error)
}

type roleRender struct {
	r           *RolePlaybookProvisioner
	host        inventory.Host
	playbookRel string
	vars        map[string]any
}

// Render builds the role variables for config once.
func (r *RolePlaybookProvisioner) Render(ctx context.Context, host inventory.Host, config ServiceConfig) (RoleRender, error) {
	playbookRel, vars, err := r.render(ctx, host, config)
	if err != nil {
		return nil, err
	}
	return &roleRender{r: r, host: host, playbookRel: playbookRel, vars: vars}, nil
}

func (rr *roleRender) Key(tags []string) (string, error) {
	return rr.r.keyOf(rr.host, rr.playbookRel, rr.vars, tags)
}

func (rr *roleRender) InspectChanges(ctx context.Context, tags []string) (ChangeInspection, error) {
	if len(tags) == 0 {
		tags = []string{"install", "configure", "service"}
	}
	recap := &ansiblerun.RecapOutputer{}
	if err := rr.r.runRendered(ctx, rr.host, rr.playbookRel, rr.vars, roleRunOptions{Tags: tags, Check: true, Outputer: recap}); err != nil {
		return ChangeInspection{Changed: true}, err
	}
	if !recap.HasRecap() {
		return ChangeInspection{Changed: true}, fmt.Errorf("%s: ansible check emitted no PLAY RECAP", rr.r.RoleName)
	}
	return ChangeInspection{Changed: recap.Changed(), Tasks: recap.Tasks()}, nil
}

func (rr *roleRender) CheckDiff(ctx context.Context) error {
	return rr.r.runRendered(ctx, rr.host, rr.playbookRel, rr.vars, roleRunOptions{Tags: []string{"install", "configure", "service"}, Check: true, Diff: true})
}

func (rr *roleRender) Validate(ctx context.Context) error {
	return rr.r.runRendered(ctx, rr.host, rr.playbookRel, rr.vars, roleRunOptions{Tags: []string{"validate"}})
}

func (r *RolePlaybookProvisioner) keyOf(host inventory.Host, playbookRel string, vars map[string]any, tags []string) (string, error) {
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

// mutationLog counts, for the life of the process, the changes this process
// made or may have made to hosts: every playbook run outside check mode
// except a validate-only run, and every change a command makes to a managed
// service without a role run (RecordMutation). A check-mode result is only as
// good as the host state it read; a caller that kept one compares the counts
// it saw before the check started with the counts now.
type mutationLog struct {
	mu     sync.Mutex
	byRole map[string]uint64
	byHost map[string]uint64
	total  uint64
}

var mutations = &mutationLog{byRole: map[string]uint64{}, byHost: map[string]uint64{}}

// MutationMark is the state of the mutation log as one check depends on it.
type MutationMark struct {
	role uint64
	host uint64
}

// RecordMutation notes that this process is about to change, or may change,
// hostName through the role or service named provisionerName. Role runs
// record themselves; a caller that changes a managed service without a role
// run (a failover, a restart or an engine step over SSH, a bootstrap
// playbook) records it here before it does.
func RecordMutation(hostName, provisionerName string) {
	mutations.mu.Lock()
	defer mutations.mu.Unlock()
	mutations.byRole[provisionerName]++
	mutations.byHost[hostName]++
	mutations.total++
}

// CurrentMutationMark returns the mark a check of provisionerName on hostName
// depends on: the changes made under that name on any host, and the changes
// made to that host under any name. Roles on one host share files, packages
// and directories, so any change to the host can change what another role's
// check reports there; a change to one node of a clustered service can change
// what a check of another node reports (replication roles, peer lists), so
// the name's count covers every host. Two equal marks mean none of those
// changes happened in between.
func CurrentMutationMark(hostName, provisionerName string) MutationMark {
	mutations.mu.Lock()
	defer mutations.mu.Unlock()
	return MutationMark{role: mutations.byRole[provisionerName], host: mutations.byHost[hostName]}
}

// MutationCount returns how many changes this process has recorded on any
// host. Facts read through a host that are not tied to one role (a ledger, a
// migration state read through an installed binary) hold while it is equal.
func MutationCount() uint64 {
	mutations.mu.Lock()
	defer mutations.mu.Unlock()
	return mutations.total
}
