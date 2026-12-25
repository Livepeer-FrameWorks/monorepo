package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"frameworks/cli/internal/ux"
	"frameworks/cli/pkg/inventory"
	"frameworks/cli/pkg/provisioner"
	"frameworks/cli/pkg/ssh"

	commonpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/common"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"github.com/spf13/cobra"
)

// newMeshWgRecordCmd stores a machine's changed mesh identity in
// Quartermaster. A machine with a new address or an unknown key cannot do that
// itself: Quartermaster takes a change only from the recorded address, and the
// mesh carries packets only for keys its machines already accept.
func newMeshWgRecordCmd() *cobra.Command {
	var sshKey string
	var dryRun bool
	cmd := &cobra.Command{
		Use:   "record <host>",
		Short: "Record a host's changed mesh identity in Quartermaster",
		Long: `Stores the manifest's mesh address, public key, port, and external address of
<host> in Quartermaster, using your platform-operator login.

This is the last step of a deliberate identity change:

  1. 'frameworks mesh wg rotate <host>' writes the new key, or edit the
     host's external address in the manifest.
  2. 'frameworks cluster provision' gives <host> its new identity and gives
     every other machine the matching seed file.
  3. 'frameworks mesh wg record <host>' stores it in Quartermaster.

Before it writes, the command checks over SSH that <host> runs the new
identity and that every machine that peers with it has it in
/etc/privateer/static-peers.json. If one does not, it names the machine and
changes nothing. A key change that keeps the address usually needs no step 3:
the machine records its new key itself, and this command then has nothing to
do.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			rc, err := resolveClusterManifest(cmd)
			if err != nil {
				return err
			}
			defer rc.Cleanup()
			client, ctxCfg, cleanup, err := qmGRPCClientFromContext(cmd.Context())
			if err != nil {
				return fmt.Errorf("connect to Quartermaster: %w", err)
			}
			defer cleanup()
			defer func() { _ = client.Close() }()

			pool := ssh.NewPool(30*time.Second, sshKey)
			defer func() { _ = pool.Close() }()
			base := provisioner.NewBaseProvisioner("mesh-record", pool)
			read := func(ctx context.Context, hostName string) (string, error) {
				result, runErr := base.RunCommand(ctx, rc.Manifest.Hosts[hostName], meshIdentityScript)
				if runErr != nil {
					return "", runErr
				}
				return result.Stdout, nil
			}
			return recordMeshIdentity(cmd.Context(), cmd.OutOrStdout(), rc.Manifest, strings.TrimSpace(args[0]), client, ctxCfg.Auth.JWT, read, dryRun)
		},
	}
	cmd.Flags().StringVar(&sshKey, "ssh-key", "", "SSH private key path")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "run the checks and print the change without storing it")
	return cmd
}

// meshIdentityScript prints what a machine runs on wg0 and its seed file.
const meshIdentityScript = `run() { if [ "$(id -u)" = 0 ]; then "$@"; else sudo -n "$@"; fi; }
printf 'key\t%s\n' "$(run wg show wg0 public-key)"
printf 'port\t%s\n' "$(run wg show wg0 listen-port)"
printf 'address\t%s\n' "$(ip -4 -o addr show dev wg0 | awk '{print $4}' | head -n1)"
printf 'seed\n'
run cat /etc/privateer/static-peers.json`

type meshIdentityReader func(ctx context.Context, hostName string) (string, error)

type meshRecordClient interface {
	ListNodes(ctx context.Context, clusterID, nodeType, region string, pagination *commonpb.CursorPaginationRequest) (*quartermasterpb.ListNodesResponse, error)
	CreateNode(ctx context.Context, req *quartermasterpb.CreateNodeRequest) (*quartermasterpb.NodeResponse, error)
}

func recordMeshIdentity(ctx context.Context, out io.Writer, manifest *inventory.Manifest, hostName string, client meshRecordClient, jwt string, read meshIdentityReader, dryRun bool) error {
	host, ok := manifest.Hosts[hostName]
	if !ok {
		return fmt.Errorf("host %q not found in manifest", hostName)
	}
	port, _ := manifest.WireguardListenPort(hostName)
	if host.WireguardIP == "" || host.WireguardPublicKey == "" || port == 0 {
		return fmt.Errorf("host %q has no complete mesh identity in the manifest — run `frameworks mesh wg generate` first", hostName)
	}
	if err := requireOperatorSession(jwt); err != nil {
		return err
	}
	listCtx, cancel := adminRPCContext(ctx, jwt)
	node, err := findQMNode(listCtx, client, hostName, manifest.HostCluster(hostName))
	cancel()
	if err != nil {
		return err
	}

	var changes []string
	change := func(name, recorded, wanted string) {
		if wanted != "" && recorded != wanted {
			changes = append(changes, fmt.Sprintf("%s: %s -> %s", name, valueOrNone(recorded), wanted))
		}
	}
	change("mesh address", node.GetWireguardIp(), host.WireguardIP)
	change("public key", node.GetWireguardPublicKey(), host.WireguardPublicKey)
	change("port", strconv.Itoa(int(node.GetWireguardPort())), strconv.Itoa(port))
	change("external address", node.GetExternalIp(), host.ExternalIP)
	if len(changes) == 0 {
		ux.Success(out, fmt.Sprintf("mesh wg record: Quartermaster already has the manifest's identity of %s", hostName))
		return nil
	}

	if problems := machinesWithoutMeshIdentity(ctx, manifest, hostName, read); len(problems) > 0 {
		return fmt.Errorf("%d machine(s) do not have the manifest's identity of %s yet:\n  %s\n\nNothing was changed. Run `frameworks cluster provision`, then try again",
			len(problems), hostName, strings.Join(problems, "\n  "))
	}
	fmt.Fprintf(out, "Identity of %s in Quartermaster:\n  %s\n", hostName, strings.Join(changes, "\n  "))
	if dryRun {
		fmt.Fprintln(out, "Dry run: nothing was changed.")
		return nil
	}

	req := &quartermasterpb.CreateNodeRequest{
		NodeId: node.GetNodeId(), ClusterId: node.GetClusterId(), NodeName: node.GetNodeName(), NodeType: node.GetNodeType(),
		WireguardIp: &host.WireguardIP, WireguardPublicKey: &host.WireguardPublicKey, WireguardPort: new(int32),
	}
	*req.WireguardPort = int32(port)
	if host.ExternalIP != "" {
		req.ExternalIp = &host.ExternalIP
	}
	writeCtx, cancel := adminRPCContext(ctx, jwt)
	defer cancel()
	if _, err := client.CreateNode(writeCtx, req); err != nil {
		return fmt.Errorf("record the identity of %s: %w", hostName, err)
	}
	ux.Success(out, fmt.Sprintf("mesh wg record: Quartermaster has the manifest's identity of %s", hostName))
	return nil
}

func valueOrNone(value string) string {
	if value == "" {
		return "none"
	}
	return value
}

// machinesWithoutMeshIdentity names the machines that would lose the mesh
// connection to hostName if Quartermaster returned its manifest identity now:
// hostName itself when it does not run that identity, and every machine whose
// seed file lacks it.
func machinesWithoutMeshIdentity(ctx context.Context, manifest *inventory.Manifest, hostName string, read meshIdentityReader) []string {
	var (
		mu       sync.Mutex
		problems []string
		wg       sync.WaitGroup
		slots    = make(chan struct{}, meshProbeConcurrency)
	)
	check := func(name string, judge func(answer string) string) {
		wg.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			answer, err := read(ctx, name)
			problem := ""
			if err != nil {
				problem = fmt.Sprintf("SSH failed: %v", err)
			} else {
				problem = judge(answer)
			}
			if problem != "" {
				mu.Lock()
				defer mu.Unlock()
				problems = append(problems, name+": "+problem)
			}
		})
	}
	check(hostName, func(answer string) string { return ownMeshIdentityProblem(manifest, hostName, answer) })
	for name := range manifest.Hosts {
		for _, peer := range buildPrivateerStaticPeers(manifest, name) {
			if peer["name"] == hostName {
				check(name, func(answer string) string { return seedMeshIdentityProblem(peer, answer) })
			}
		}
	}
	wg.Wait()
	slices.Sort(problems)
	return problems
}

func ownMeshIdentityProblem(manifest *inventory.Manifest, hostName, answer string) string {
	running := map[string]string{}
	for line := range strings.Lines(answer) {
		if name, value, ok := strings.Cut(strings.TrimSpace(line), "\t"); ok {
			running[name] = value
		}
	}
	host := manifest.Hosts[hostName]
	port, _ := manifest.WireguardListenPort(hostName)
	switch {
	case running["key"] != host.WireguardPublicKey:
		return "wg0 does not run the manifest's key"
	case strings.TrimSuffix(running["address"], "/32") != host.WireguardIP:
		return fmt.Sprintf("wg0 has address %s, not %s", valueOrNone(running["address"]), host.WireguardIP)
	case running["port"] != strconv.Itoa(port):
		return fmt.Sprintf("wg0 listens on port %s, not %d", valueOrNone(running["port"]), port)
	}
	return ""
}

func seedMeshIdentityProblem(want map[string]any, answer string) string {
	_, body, _ := strings.Cut(answer, "seed\n")
	var seed struct {
		Peers []struct {
			PublicKey  string   `json:"public_key"`
			AllowedIPs []string `json:"allowed_ips"`
			Endpoint   string   `json:"endpoint"`
		} `json:"peers"`
	}
	if err := json.Unmarshal([]byte(body), &seed); err != nil {
		return "its seed file could not be read"
	}
	allowed, ok := want["allowed_ips"].([]string)
	if !ok {
		return "the manifest gives it no complete seed entry"
	}
	endpoint := ""
	if value, hasEndpoint := want["endpoint"].(string); hasEndpoint {
		endpoint = value
	}
	for _, peer := range seed.Peers {
		if peer.PublicKey == want["public_key"] && slices.Equal(peer.AllowedIPs, allowed) && peer.Endpoint == endpoint {
			return ""
		}
	}
	return "its seed file does not have it"
}
