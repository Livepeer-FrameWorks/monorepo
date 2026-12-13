package main

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
)

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// presentedIdentity loads a leaf as a TLS client presents it and verifies it
// the way Foghorn federation verifies a peer: against the issued CA bundle.
func presentedIdentity(t *testing.T, out, name string, now time.Time) grpcutil.ServiceIdentity {
	t.Helper()
	pair, err := tls.LoadX509KeyPair(filepath.Join(out, "services", name, "tls.crt"), filepath.Join(out, "services", name, "tls.key"))
	if err != nil {
		t.Fatal(err)
	}
	var chain []*x509.Certificate
	for _, der := range pair.Certificate {
		cert, parseErr := x509.ParseCertificate(der)
		if parseErr != nil {
			t.Fatal(parseErr)
		}
		chain = append(chain, cert)
	}
	roots, err := grpcutil.LoadInternalCAPool(filepath.Join(out, "ca.crt"))
	if err != nil {
		t.Fatal(err)
	}
	identity, err := grpcutil.VerifyServiceIdentity(chain, roots, now)
	if err != nil {
		t.Fatalf("%s does not verify as a service identity: %v", name, err)
	}
	return identity
}

func TestIssuedLeavesAuthenticateAsTheirNodesFoghorn(t *testing.T) {
	ca, out := t.TempDir(), t.TempDir()
	now := time.Now()
	specs := []leafSpec{
		{Name: "foghorn", NodeID: "central-node-1", ServiceType: "foghorn"},
		{Name: "foghorn-b", NodeID: "us-node-1", ServiceType: "foghorn"},
	}
	if err := run(ca, out, specs, now); err != nil {
		t.Fatal(err)
	}
	for _, spec := range specs {
		got := presentedIdentity(t, out, spec.Name, now)
		if got != (grpcutil.ServiceIdentity{NodeID: spec.NodeID, ServiceType: "foghorn"}) {
			t.Fatalf("%s presents %+v", spec.Name, got)
		}
	}
	cert, err := readCert(filepath.Join(out, "services", "foghorn-b", "tls.crt"))
	if err != nil {
		t.Fatal(err)
	}
	if err := cert.VerifyHostname("foghorn.internal"); err != nil {
		t.Fatalf("a Foghorn leaf must serve the name internal clients verify: %v", err)
	}
}

func TestRerunKeepsTheCAAndCurrentLeaves(t *testing.T) {
	ca, out := t.TempDir(), t.TempDir()
	now := time.Now()
	spec := leafSpec{Name: "quartermaster", NodeID: "central-node-1", ServiceType: "quartermaster"}
	if err := run(ca, out, []leafSpec{spec}, now); err != nil {
		t.Fatal(err)
	}
	bundle := readFile(t, filepath.Join(out, "ca.crt"))
	leaf := readFile(t, filepath.Join(out, "services", spec.Name, "tls.crt"))

	if err := run(ca, out, []leafSpec{spec}, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(bundle, readFile(t, filepath.Join(out, "ca.crt"))) {
		t.Fatal("a rerun replaced the CA that running services trust")
	}
	if !bytes.Equal(leaf, readFile(t, filepath.Join(out, "services", spec.Name, "tls.crt"))) {
		t.Fatal("a rerun reissued a current leaf")
	}

	if err := run(ca, out, []leafSpec{spec}, now.Add(leafValidity-renewBefore+time.Hour)); err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(leaf, readFile(t, filepath.Join(out, "services", spec.Name, "tls.crt"))) {
		t.Fatal("a leaf inside its renewal window was not reissued")
	}
}

func TestChangedNodeReissuesTheLeaf(t *testing.T) {
	ca, out := t.TempDir(), t.TempDir()
	now := time.Now()
	if err := run(ca, out, []leafSpec{{Name: "foghorn-b", NodeID: "us-node-1", ServiceType: "foghorn"}}, now); err != nil {
		t.Fatal(err)
	}
	if err := run(ca, out, []leafSpec{{Name: "foghorn-b", NodeID: "us-node-2", ServiceType: "foghorn"}}, now); err != nil {
		t.Fatal(err)
	}
	if got := presentedIdentity(t, out, "foghorn-b", now); got.NodeID != "us-node-2" {
		t.Fatalf("leaf still names node %s", got.NodeID)
	}
}

func TestParseLeafSpecRefusesMalformedIdentities(t *testing.T) {
	for _, arg := range []string{"foghorn", "foghorn=central-node-1", "=n/foghorn", "a/b=n/foghorn", "foghorn=n/fog/horn"} {
		if _, err := parseLeafSpec(arg); err == nil {
			t.Errorf("parseLeafSpec(%q) accepted a malformed spec", arg)
		}
	}
	got, err := parseLeafSpec("foghorn-b=us-node-1/foghorn")
	if err != nil || got != (leafSpec{Name: "foghorn-b", NodeID: "us-node-1", ServiceType: "foghorn"}) {
		t.Fatalf("parseLeafSpec = %+v, %v", got, err)
	}
}
