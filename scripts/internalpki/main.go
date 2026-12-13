// Command internalpki issues the internal CA and the service leaves of the
// docker compose environments (docker-compose.yml and docker-compose.stack.yml),
// in the layout Privateer writes on a production host: <out>/ca.crt and
// <out>/services/<name>/tls.{crt,key}. Each leaf names its node and service in
// the identity URI SAN production leaves carry (grpcutil.ServiceIdentityURI)
// and may authenticate as a client, so Foghorn federation binds a peer's
// claimed cluster to its node exactly as in production.
//
// Usage:
//
//	internalpki -ca <dir> -out <dir> <name>=<node id>/<service type> ...
//
// The CA, a root and the intermediate that signs leaves, stays in -ca across
// runs, so services that already loaded the bundle keep verifying. A leaf is
// reissued when it is missing, expires within renewBefore, or no longer matches
// its spec or the CA.
package main

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"log"
	"math/big"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
)

const (
	leafValidity = 30 * 24 * time.Hour
	renewBefore  = 15 * 24 * time.Hour
)

// leafSpec is one leaf: the directory name under services/, and the node and
// service its identity names.
type leafSpec struct {
	Name        string
	NodeID      string
	ServiceType string
}

func parseLeafSpec(arg string) (leafSpec, error) {
	name, identity, ok := strings.Cut(arg, "=")
	nodeID, serviceType, ok2 := strings.Cut(identity, "/")
	if !ok || !ok2 || name == "" || strings.ContainsAny(name, "/.") {
		return leafSpec{}, fmt.Errorf("leaf %q: want <name>=<node id>/<service type>", arg)
	}
	if _, err := grpcutil.ServiceIdentityURI(nodeID, serviceType); err != nil {
		return leafSpec{}, fmt.Errorf("leaf %q: %w", arg, err)
	}
	return leafSpec{Name: name, NodeID: nodeID, ServiceType: serviceType}, nil
}

// dnsNames are the names a leaf serves: its service's canonical internal name,
// which internal clients verify by default, the bare service and compose host
// names, and localhost for in-container probes.
func (s leafSpec) dnsNames() []string {
	names := []string{s.ServiceType + ".internal", s.ServiceType, s.Name, "localhost"}
	slices.Sort(names)
	return slices.Compact(names)
}

type authority struct {
	root, intermediate *x509.Certificate
	key                *ecdsa.PrivateKey
}

func (a *authority) bundlePEM() []byte {
	return append(certPEM(a.root.Raw), certPEM(a.intermediate.Raw)...)
}

func main() {
	caDir := flag.String("ca", "", "directory that keeps the CA's certificates and intermediate key")
	outDir := flag.String("out", "", "directory services mount: ca.crt and services/<name>/tls.{crt,key}")
	flag.Parse()
	if *caDir == "" || *outDir == "" || flag.NArg() == 0 {
		log.Fatal("usage: internalpki -ca <dir> -out <dir> <name>=<node id>/<service type> ...")
	}
	var specs []leafSpec
	for _, arg := range flag.Args() {
		spec, err := parseLeafSpec(arg)
		if err != nil {
			log.Fatal(err)
		}
		specs = append(specs, spec)
	}
	if err := run(*caDir, *outDir, specs, time.Now()); err != nil {
		log.Fatal(err)
	}
}

func run(caDir, outDir string, specs []leafSpec, now time.Time) error {
	ca, err := loadOrCreateAuthority(caDir, now)
	if err != nil {
		return err
	}
	if err := writeFile(filepath.Join(outDir, "ca.crt"), ca.bundlePEM()); err != nil {
		return err
	}
	roots := x509.NewCertPool()
	roots.AddCert(ca.root)
	for _, spec := range specs {
		dir := filepath.Join(outDir, "services", spec.Name)
		if leafCurrent(dir, spec, ca, roots, now) {
			continue
		}
		if err := issueLeaf(dir, spec, ca, now); err != nil {
			return fmt.Errorf("issue %s: %w", spec.Name, err)
		}
		if !leafCurrent(dir, spec, ca, roots, now) {
			return fmt.Errorf("issued leaf %s does not verify", spec.Name)
		}
		log.Printf("issued %s: node %s, service %s", spec.Name, spec.NodeID, spec.ServiceType)
	}
	return nil
}

func loadOrCreateAuthority(dir string, now time.Time) (*authority, error) {
	if ca, err := loadAuthority(dir, now); err == nil {
		return ca, nil
	}
	rootKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	root, err := sign(&x509.Certificate{
		Subject:               pkix.Name{CommonName: "FrameWorks Compose Internal Root CA", Organization: []string{"FrameWorks"}},
		NotBefore:             now.Add(-5 * time.Minute),
		NotAfter:              now.AddDate(10, 0, 0),
		IsCA:                  true,
		BasicConstraintsValid: true,
		MaxPathLen:            1,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}, nil, &rootKey.PublicKey, rootKey)
	if err != nil {
		return nil, fmt.Errorf("create root CA: %w", err)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	intermediate, err := sign(&x509.Certificate{
		Subject:               pkix.Name{CommonName: "FrameWorks Compose Internal Intermediate CA", Organization: []string{"FrameWorks"}},
		NotBefore:             now.Add(-5 * time.Minute),
		NotAfter:              now.AddDate(5, 0, 0),
		IsCA:                  true,
		BasicConstraintsValid: true,
		MaxPathLenZero:        true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}, root, &key.PublicKey, rootKey)
	if err != nil {
		return nil, fmt.Errorf("create intermediate CA: %w", err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, err
	}
	// The root key is discarded, as production's bootstrap material discards
	// it: only the intermediate signs leaves.
	for name, content := range map[string][]byte{
		"root.crt":         certPEM(root.Raw),
		"intermediate.crt": certPEM(intermediate.Raw),
		"intermediate.key": pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}),
	} {
		if err := writeFile(filepath.Join(dir, name), content); err != nil {
			return nil, err
		}
	}
	log.Printf("created internal CA in %s", dir)
	return &authority{root: root, intermediate: intermediate, key: key}, nil
}

func loadAuthority(dir string, now time.Time) (*authority, error) {
	root, err := readCert(filepath.Join(dir, "root.crt"))
	if err != nil {
		return nil, err
	}
	intermediate, err := readCert(filepath.Join(dir, "intermediate.crt"))
	if err != nil {
		return nil, err
	}
	keyPEM, err := os.ReadFile(filepath.Join(dir, "intermediate.key"))
	if err != nil {
		return nil, err
	}
	block, _ := pem.Decode(keyPEM)
	if block == nil {
		return nil, errors.New("intermediate key is not PEM")
	}
	key, err := x509.ParseECPrivateKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	if !key.PublicKey.Equal(intermediate.PublicKey) {
		return nil, errors.New("intermediate key does not match its certificate")
	}
	if err := intermediate.CheckSignatureFrom(root); err != nil {
		return nil, err
	}
	if now.Add(leafValidity).After(intermediate.NotAfter) || now.Before(intermediate.NotBefore) {
		return nil, errors.New("intermediate CA is not valid for a new leaf")
	}
	return &authority{root: root, intermediate: intermediate, key: key}, nil
}

func issueLeaf(dir string, spec leafSpec, ca *authority, now time.Time) error {
	identity, err := grpcutil.ServiceIdentityURI(spec.NodeID, spec.ServiceType)
	if err != nil {
		return err
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	leaf, err := sign(&x509.Certificate{
		Subject:               pkix.Name{CommonName: spec.ServiceType, Organization: []string{"FrameWorks Internal"}},
		NotBefore:             now.Add(-5 * time.Minute),
		NotAfter:              now.Add(leafValidity),
		DNSNames:              spec.dnsNames(),
		URIs:                  []*url.URL{identity},
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
	}, ca.intermediate, &key.PublicKey, ca.key)
	if err != nil {
		return err
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return err
	}
	// The key is written before the certificate: a running service reloads
	// when both changed and keeps its previous pair while they disagree.
	if err := writeFile(filepath.Join(dir, "tls.key"), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})); err != nil {
		return err
	}
	return writeFile(filepath.Join(dir, "tls.crt"), append(certPEM(leaf.Raw), certPEM(ca.intermediate.Raw)...))
}

// leafCurrent reports whether dir holds a key pair for spec that the CA
// signed, that verifies as spec's service identity, and that stays valid
// beyond renewBefore.
func leafCurrent(dir string, spec leafSpec, ca *authority, roots *x509.CertPool, now time.Time) bool {
	chainPEM, err := os.ReadFile(filepath.Join(dir, "tls.crt"))
	if err != nil {
		return false
	}
	keyPEM, err := os.ReadFile(filepath.Join(dir, "tls.key"))
	if err != nil {
		return false
	}
	var chain []*x509.Certificate
	for rest := chainPEM; ; {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		cert, parseErr := x509.ParseCertificate(block.Bytes)
		if parseErr != nil {
			return false
		}
		chain = append(chain, cert)
	}
	if len(chain) == 0 || now.Add(renewBefore).After(chain[0].NotAfter) || !slices.Equal(chain[0].DNSNames, spec.dnsNames()) {
		return false
	}
	if !bytes.Equal(chain[0].RawIssuer, ca.intermediate.RawSubject) || chain[0].CheckSignatureFrom(ca.intermediate) != nil {
		return false
	}
	block, _ := pem.Decode(keyPEM)
	if block == nil {
		return false
	}
	key, err := x509.ParseECPrivateKey(block.Bytes)
	if err != nil || !key.PublicKey.Equal(chain[0].PublicKey) {
		return false
	}
	identity, err := grpcutil.VerifyServiceIdentity(chain, roots, now)
	return err == nil && identity == grpcutil.ServiceIdentity{NodeID: spec.NodeID, ServiceType: spec.ServiceType}
}

func sign(template, parent *x509.Certificate, pub *ecdsa.PublicKey, signer *ecdsa.PrivateKey) (*x509.Certificate, error) {
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, err
	}
	template.SerialNumber = serial.Add(serial, big.NewInt(1))
	if parent == nil {
		parent = template
	}
	der, err := x509.CreateCertificate(rand.Reader, template, parent, pub, signer)
	if err != nil {
		return nil, err
	}
	return x509.ParseCertificate(der)
}

func readCert(path string) (*x509.Certificate, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	block, _ := pem.Decode(data)
	if block == nil {
		return nil, fmt.Errorf("%s is not PEM", path)
	}
	return x509.ParseCertificate(block.Bytes)
}

func certPEM(der []byte) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

// writeFile replaces path atomically. Every file is world-readable: the
// compose services that mount the volume run as different users, and the
// volume holds only these disposable development identities.
func writeFile(path string, content []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(content); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o644); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
