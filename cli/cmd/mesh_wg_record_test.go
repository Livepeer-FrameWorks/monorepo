package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"frameworks/cli/pkg/inventory"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
)

type fakeRecordClient struct {
	fakeAdminNodesClient
	jwt any
}

func (f *fakeRecordClient) CreateNode(ctx context.Context, req *quartermasterpb.CreateNodeRequest) (*quartermasterpb.NodeResponse, error) {
	f.jwt = ctx.Value(ctxkeys.KeyJWTToken)
	return f.fakeAdminNodesClient.CreateNode(ctx, req)
}

// recordFixture is a manifest in which core-2 got a new key, a registry that
// still has the old one, and the answers of machines that all have the
// manifest's seed files.
type recordFixture struct {
	manifest *inventory.Manifest
	client   *fakeRecordClient
	answers  map[string]string
}

func seedAnswer(t *testing.T, manifest *inventory.Manifest, host string) string {
	t.Helper()
	h := manifest.Hosts[host]
	peers, err := json.Marshal(map[string]any{"version": "v", "peers": buildPrivateerStaticPeers(manifest, host)})
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("key\t%s\nport\t%d\naddress\t%s/32\nseed\n%s\n", h.WireguardPublicKey, h.WireguardPort, h.WireguardIP, peers)
}

func newRecordFixture(t *testing.T) *recordFixture {
	t.Helper()
	host := func(ip, external, key string) inventory.Host {
		return inventory.Host{WireguardIP: ip, ExternalIP: external, WireguardPublicKey: key, WireguardPort: 51820}
	}
	f := &recordFixture{answers: map[string]string{}, manifest: &inventory.Manifest{Type: "cluster", Profile: "test", Hosts: map[string]inventory.Host{
		"core-1": host("10.88.0.2", "203.0.113.2", "key-1"),
		"core-2": host("10.88.0.3", "203.0.113.3", "key-2-new"),
		"core-3": host("10.88.0.4", "203.0.113.4", "key-3"),
	}}}
	for name := range f.manifest.Hosts {
		f.answers[name] = seedAnswer(t, f.manifest, name)
	}
	node := &quartermasterpb.InfrastructureNode{NodeId: "core-2", NodeName: "core-2", NodeType: "core", ClusterId: "test-cluster",
		ExternalIp: strPtr("203.0.113.3"), WireguardIp: strPtr("10.88.0.3"), WireguardPublicKey: strPtr("key-2-old"), WireguardPort: i32Ptr(51820)}
	f.client = &fakeRecordClient{fakeAdminNodesClient: fakeAdminNodesClient{
		listResp:   &quartermasterpb.ListNodesResponse{Nodes: []*quartermasterpb.InfrastructureNode{node}},
		createResp: &quartermasterpb.NodeResponse{Node: node},
	}}
	return f
}

func (f *recordFixture) run(jwt string, dryRun bool) (string, error) {
	var out bytes.Buffer
	err := recordMeshIdentity(context.Background(), &out, f.manifest, "core-2", f.client, jwt,
		func(_ context.Context, host string) (string, error) {
			answer, ok := f.answers[host]
			if !ok {
				return "", fmt.Errorf("unreachable")
			}
			return answer, nil
		}, dryRun)
	return out.String(), err
}

func TestRecordMeshIdentityStoresTheManifestsIdentityAsTheOperator(t *testing.T) {
	f := newRecordFixture(t)
	if out, err := f.run("operator-login", false); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	req := f.client.createReq
	if req == nil || req.GetNodeId() != "core-2" || req.GetClusterId() != "test-cluster" || req.GetNodeName() != "core-2" || req.GetNodeType() != "core" ||
		req.GetWireguardPublicKey() != "key-2-new" || req.GetWireguardIp() != "10.88.0.3" || req.GetWireguardPort() != 51820 || req.GetExternalIp() != "203.0.113.3" {
		t.Fatalf("recorded %+v", req)
	}
	if f.client.jwt != "operator-login" {
		t.Fatalf("called with login %v", f.client.jwt)
	}
}

// Peers accept the new key only once their seed file has it, so the registry
// changes last.
func TestRecordMeshIdentityWaitsForEveryMachine(t *testing.T) {
	oldSeed := func(t *testing.T, f *recordFixture, host string) string {
		before := *f.manifest
		before.Hosts = map[string]inventory.Host{}
		for name, h := range f.manifest.Hosts {
			if name == "core-2" {
				h.WireguardPublicKey = "key-2-old"
			}
			before.Hosts[name] = h
		}
		return seedAnswer(t, &before, host)
	}
	for _, tc := range []struct {
		name string
		edit func(*testing.T, *recordFixture)
		want string
	}{
		{"a peer has the old key", func(t *testing.T, f *recordFixture) { f.answers["core-3"] = oldSeed(t, f, "core-3") }, "core-3"},
		{"a peer does not know the machine", func(_ *testing.T, f *recordFixture) {
			f.answers["core-3"] = "key\tkey-3\nport\t51820\naddress\t10.88.0.4/32\nseed\n{\"peers\":[]}\n"
		}, "core-3"},
		{"a peer has no seed file", func(_ *testing.T, f *recordFixture) { f.answers["core-3"] = "key\tkey-3\nseed\n" }, "core-3"},
		{"a peer cannot be reached", func(_ *testing.T, f *recordFixture) { delete(f.answers, "core-1") }, "core-1"},
		{"the machine still runs the old key", func(t *testing.T, f *recordFixture) { f.answers["core-2"] = oldSeed(t, f, "core-2") }, "core-2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRecordFixture(t)
			tc.edit(t, f)
			_, err := f.run("operator-login", false)
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "cluster provision") {
				t.Fatalf("error = %v, want one naming %s and `cluster provision`", err, tc.want)
			}
			if f.client.createReq != nil {
				t.Fatal("the registry was changed")
			}
		})
	}
}

func TestRecordMeshIdentityChangesNothingWithoutNeedOrLogin(t *testing.T) {
	f := newRecordFixture(t)
	if _, err := f.run("", false); err == nil || !strings.Contains(err.Error(), "frameworks login") {
		t.Fatalf("without a login: %v", err)
	}
	if out, err := f.run("operator-login", true); err != nil || !strings.Contains(out, "public key") {
		t.Fatalf("dry run: %v\n%s", err, out)
	}
	h := f.manifest.Hosts["core-2"]
	h.WireguardPublicKey = "key-2-old"
	f.manifest.Hosts["core-2"] = h
	f.answers = nil
	if out, err := f.run("operator-login", false); err != nil || !strings.Contains(out, "already") {
		t.Fatalf("nothing to change: %v\n%s", err, out)
	}
	if f.client.createReq != nil {
		t.Fatal("the registry was changed")
	}
}

// The seed file has no endpoint for a machine without an external address.
func TestRecordMeshIdentityOfAMachineWithoutExternalAddress(t *testing.T) {
	f := newRecordFixture(t)
	h := f.manifest.Hosts["core-2"]
	h.ExternalIP = ""
	f.manifest.Hosts["core-2"] = h
	for name := range f.manifest.Hosts {
		f.answers[name] = seedAnswer(t, f.manifest, name)
	}
	if _, err := f.run("operator-login", false); err != nil || f.client.createReq == nil {
		t.Fatalf("error = %v, recorded %+v", err, f.client.createReq)
	}
}
