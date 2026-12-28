//go:build schema_verify

package grpc

import (
	"database/sql"
	"fmt"
	"slices"
	"testing"

	"github.com/sirupsen/logrus"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"frameworks/api_tenants/internal/database/quartermasterdb"

	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/testutil/dockerpg"
)

func TestMachineIdentity_RealPG(t *testing.T) {
	verifyMachineIdentity(t, openQuartermasterRealPG(t, "fw-machine-identity"))
}

func TestMachineIdentity_RealYugabyte(t *testing.T) {
	db, ok := dockerpg.OpenSharedYugabyteBaseline(t, "quartermaster_machine_identity", "quartermaster")
	if !ok {
		t.Skip("requires shared Yugabyte contract fixture")
	}
	verifyMachineIdentity(t, db)
}

func verifyMachineIdentity(t *testing.T, db *sql.DB) {
	t.Helper()
	server := NewQuartermasterServer(db, logrus.New(), nil, nil, nil, nil, nil)
	if _, err := db.Exec(`INSERT INTO quartermaster.infrastructure_clusters (cluster_id, cluster_name, cluster_type, base_url)
		VALUES ('machines', 'machines', 'central', 'machines.example')`); err != nil {
		t.Fatal(err)
	}
	type identity struct{ address, key, external string }
	stored := func(t *testing.T, node string) (out identity) {
		t.Helper()
		if err := db.QueryRow(`SELECT COALESCE(host(wireguard_ip), ''), COALESCE(wireguard_public_key, ''), COALESCE(host(external_ip), '')
			FROM quartermaster.infrastructure_nodes WHERE node_id = $1`, node).Scan(&out.address, &out.key, &out.external); err != nil {
			t.Fatal(err)
		}
		return out
	}
	register := func(caller, node string, want identity) error {
		_, err := server.CreateNode(fromAddress(serviceCtx(), caller), &quartermasterpb.CreateNodeRequest{
			NodeId: node, ClusterId: "machines", NodeName: node, NodeType: "core",
			WireguardIp: &want.address, WireguardPublicKey: &want.key, WireguardPort: ptr(int32(51820)), ExternalIp: &want.external,
		})
		return err
	}

	t.Run("a recorded machine changes only from its own address", func(t *testing.T) {
		first := identity{"10.88.1.1", "key-a", "203.0.113.1"}
		if err := register("10.88.1.1", "core-a", first); err != nil {
			t.Fatal(err)
		}
		if err := register("10.88.1.2", "core-a", identity{"10.88.1.1", "key-other", "203.0.113.1"}); status.Code(err) != codes.FailedPrecondition {
			t.Errorf("another machine changed the key: %v", err)
		}
		if err := register("10.88.1.9", "core-a", identity{"10.88.1.9", "key-a", "203.0.113.1"}); status.Code(err) != codes.FailedPrecondition {
			t.Errorf("another machine moved the address: %v", err)
		}
		if got := stored(t, "core-a"); got != first {
			t.Fatalf("a refused registration changed the row to %+v", got)
		}
		if err := register("10.88.1.2", "core-a", first); err != nil {
			t.Errorf("unchanged registration: %v", err)
		}
		next := identity{"10.88.1.1", "key-b", "203.0.113.2"}
		if err := register("10.88.1.1", "core-a", next); err != nil {
			t.Errorf("the machine's own change: %v", err)
		}
		if got := stored(t, "core-a"); got != next {
			t.Errorf("row is %+v, want %+v", got, next)
		}
	})

	t.Run("an operator changes any machine", func(t *testing.T) {
		moved := identity{"10.88.1.3", "key-c", "203.0.113.3"}
		_, err := server.CreateNode(fromAddress(fingerprintOperatorCtx(), "127.0.0.1"), &quartermasterpb.CreateNodeRequest{
			NodeId: "core-a", ClusterId: "machines", NodeName: "core-a", NodeType: "core",
			WireguardIp: &moved.address, WireguardPublicKey: &moved.key, ExternalIp: &moved.external,
		})
		if err != nil || stored(t, "core-a") != moved {
			t.Fatalf("operator's change: %v, row %+v", err, stored(t, "core-a"))
		}
	})

	t.Run("simultaneous first registrations record the machine that is at the address", func(t *testing.T) {
		for i := range 10 {
			node := fmt.Sprintf("raced-%d", i)
			addresses := []string{fmt.Sprintf("10.88.2.%d", i+1), fmt.Sprintf("10.88.3.%d", i+1)}
			start, results := make(chan struct{}), make(chan error, 2)
			for _, address := range addresses {
				go func() {
					<-start
					results <- register(address, node, identity{address, "key-" + address, "203.0.113.4"})
				}()
			}
			close(start)
			registered := 0
			for range addresses {
				switch err := <-results; status.Code(err) {
				case codes.OK:
					registered++
				case codes.FailedPrecondition:
				default:
					t.Fatalf("registration: %v", err)
				}
			}
			if got := stored(t, node); registered != 1 || got.key != "key-"+got.address {
				t.Fatalf("%d registrations succeeded and the row is %+v, want one", registered, got)
			}
		}
	})

	t.Run("a machine registers only the services on its list", func(t *testing.T) {
		if err := register("10.88.4.1", "core-l", identity{"10.88.4.1", "key-l", "203.0.113.5"}); err != nil {
			t.Fatal(err)
		}
		registerService := func(caller, service string) error {
			cluster, node := "machines", "core-l"
			_, err := server.BootstrapService(fromAddress(serviceCtx(), caller), &quartermasterpb.BootstrapServiceRequest{
				Type: service, ClusterId: &cluster, NodeId: &node, Port: 18001, Protocol: "http", Version: "v1",
			})
			return err
		}
		if err := registerService("10.88.4.9", "commodore"); err != nil {
			t.Fatalf("a machine without a list: %v", err)
		}
		if _, err := quartermasterdb.New(db).SetNodesPlatformServices(t.Context(), quartermasterdb.SetNodesPlatformServicesParams{
			NodeIds: []string{"core-l"}, Services: []string{`["commodore","privateer"]`},
		}); err != nil {
			t.Fatal(err)
		}
		// The machine's own registration leaves the list as it is.
		if err := register("10.88.4.1", "core-l", identity{"10.88.4.1", "key-l2", "203.0.113.5"}); err != nil {
			t.Fatal(err)
		}
		if err := registerService("10.88.4.1", "commodore"); err != nil {
			t.Errorf("a listed service from its machine: %v", err)
		}
		if err := registerService("10.88.4.9", "commodore"); status.Code(err) != codes.FailedPrecondition {
			t.Errorf("a listed service from another machine: %v", err)
		}
		if err := registerService("10.88.4.1", "purser"); status.Code(err) != codes.FailedPrecondition {
			t.Errorf("a service that is not on the list: %v", err)
		}
		if err := registerService("10.88.4.9", "edge-egress"); err != nil {
			t.Errorf("a capability Foghorn reports: %v", err)
		}
		node, err := server.GetNode(serviceCtx(), &quartermasterpb.GetNodeRequest{NodeId: "core-l"})
		if err != nil || !slices.Equal(node.GetNode().GetPlatformServices(), []string{"commodore", "privateer"}) {
			t.Errorf("node = %+v, %v", node.GetNode().GetPlatformServices(), err)
		}
	})

	t.Run("a certificate token is made only for the calling machine", func(t *testing.T) {
		first := identity{"10.88.5.1", "key-t", "203.0.113.6"}
		if err := register("10.88.5.1", "core-t", first); err != nil {
			t.Fatal(err)
		}
		mint := func(caller string) (*quartermasterpb.CreateBootstrapTokenResponse, error) {
			return server.CreateBootstrapToken(fromAddress(serviceCtx(), caller), &quartermasterpb.CreateBootstrapTokenRequest{
				Name: "certificates", Kind: "infrastructure_node", ClusterId: ptr("machines"), Ttl: "9000h",
				Metadata: certificateTokenRequest(t, map[string]any{"purpose": "cert_sync", "node_id": "core-t"}, "").GetMetadata(),
			})
		}
		if _, err := mint("10.88.5.2"); status.Code(err) != codes.FailedPrecondition {
			t.Errorf("another machine made the token: %v", err)
		}
		made, err := mint("10.88.5.1")
		if err != nil {
			t.Fatal(err)
		}
		// Navigator releases that do not send the caller's address still accept it.
		for clientIP, valid := range map[string]bool{"": true, "10.88.5.1": true, "10.88.5.2": false} {
			answer, err := server.ValidateBootstrapToken(serviceCtx(), &quartermasterpb.ValidateBootstrapTokenRequest{Token: made.GetToken().GetToken(), ClientIp: clientIP})
			if err != nil || answer.GetValid() != valid {
				t.Errorf("token from %q: %+v, %v", clientIP, answer, err)
			}
		}
	})
}
