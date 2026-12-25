package cmd

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"slices"
	"strings"
	"testing"

	dnspb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/dns"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type fakeCertificates struct {
	records  []*dnspb.CertificateRecord
	blockers map[string]string // by subject
	fail     map[string]error  // by subject
	replaced []string
	revoked  []string
	listErr  error
}

func certKey(char string) string { return strings.Repeat(char, 64) }

func certRecord(subject, state, char string, domains ...string) *dnspb.CertificateRecord {
	return &dnspb.CertificateRecord{Ref: &dnspb.CertificateRef{Kind: "tls_bundle", Subject: subject, PublicKeySha256: certKey(char)}, State: state, Domains: domains, Serial: char}
}

func (f *fakeCertificates) ListCertificates(context.Context, *dnspb.ListCertificatesRequest) (*dnspb.ListCertificatesResponse, error) {
	return &dnspb.ListCertificatesResponse{Certificates: f.records}, f.listErr
}

func (f *fakeCertificates) ReplaceCertificate(_ context.Context, req *dnspb.ReplaceCertificateRequest) (*dnspb.ReplaceCertificateResponse, error) {
	subject := req.GetRef().GetSubject()
	if err := f.fail[subject]; err != nil {
		return nil, err
	}
	f.replaced = append(f.replaced, subject)
	return &dnspb.ReplaceCertificateResponse{Current: certRecord(subject, "current", "f"), Replaced: true}, nil
}

func (f *fakeCertificates) GetCertificateServing(_ context.Context, req *dnspb.GetCertificateServingRequest) (*dnspb.GetCertificateServingResponse, error) {
	return &dnspb.GetCertificateServingResponse{
		Blocker:   f.blockers[req.GetRef().GetSubject()],
		Endpoints: []*dnspb.CertificateEndpoint{{Name: "edge-1", Role: "edge", Address: "192.0.2.1:443", ServerName: "edge.example.com", State: "current", Expected: true}},
	}, nil
}

func (f *fakeCertificates) RevokeCertificate(_ context.Context, req *dnspb.RevokeCertificateRequest) (*dnspb.RevokeCertificateResponse, error) {
	f.revoked = append(f.revoked, req.GetRef().GetSubject())
	return &dnspb.RevokeCertificateResponse{}, nil
}

func certOpts(apply bool, answer string, selection certificateSelection) certificateRunOptions {
	return certificateRunOptions{Selection: selection, Apply: apply, In: strings.NewReader(answer), ErrOut: &bytes.Buffer{}}
}

func TestCertificatesReplacePreviewsThenContinuesPastFailures(t *testing.T) {
	fake := &fakeCertificates{
		records: []*dnspb.CertificateRecord{
			certRecord("cluster:a", "current", "a"), certRecord("cluster:b", "current", "b"),
			certRecord("cluster:c", "current", "9"), certRecord("cluster:c", "superseded", "c"), certRecord("cluster:d", "current", "d"),
		},
		fail: map[string]error{"cluster:a": status.Error(codes.ResourceExhausted, "certificate authority rate limit reached")},
	}
	selection := certificateSelection{Keys: []string{certKey("a"), certKey("b"), certKey("c"), certKey("e")}}

	var out bytes.Buffer
	if err := runCertificatesReplace(t.Context(), &out, fake, certOpts(false, "", selection)); err != nil {
		t.Fatal(err)
	}
	if len(fake.replaced) != 0 || !strings.Contains(out.String(), "Nothing was changed") || strings.Contains(out.String(), "cluster:d") {
		t.Fatalf("preview replaced %v:\n%s", fake.replaced, out.String())
	}
	if !strings.Contains(out.String(), "has these public keys (1):\n  "+certKey("e")) {
		t.Fatalf("an unknown public key is not reported:\n%s", out.String())
	}

	if err := runCertificatesReplace(t.Context(), &out, fake, certOpts(true, "yes\n", selection)); err == nil || len(fake.replaced) != 0 {
		t.Fatalf("err=%v replaced=%v, want a refusal without the typed count", err, fake.replaced)
	}

	out.Reset()
	opts := certOpts(true, "replace 2\n", selection)
	opts.JSON = true
	err := runCertificatesReplace(t.Context(), &out, fake, opts)
	if err == nil || !strings.Contains(err.Error(), "1 of 3 certificates not finished") {
		t.Fatalf("err = %v, want one unfinished certificate", err)
	}
	if !slices.Equal(fake.replaced, []string{"cluster:b"}) {
		t.Fatalf("replaced %v, want only cluster:b", fake.replaced)
	}
	var report certificateRunReport
	if err = json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("stdout is not one JSON document: %v\n%s", err, out.String())
	}
	var results []string
	for _, result := range report.Certificates {
		results = append(results, result.Result)
	}
	if !slices.Equal(results, []string{certificateFailed, certificateReplaced, certificateAlreadyNew}) || report.Certificates[1].NewKeySHA256 != certKey("f") {
		t.Fatalf("results = %v", results)
	}
}

func TestCertificatesRevokeRefusesUnlessServedOrForced(t *testing.T) {
	fake := &fakeCertificates{
		records: []*dnspb.CertificateRecord{
			certRecord("cluster:a", "current", "1"), certRecord("cluster:a", "superseded", "a"),
			certRecord("cluster:b", "superseded", "b"), certRecord("cluster:c", "revoked", "c"), certRecord("cluster:d", "current", "d"),
		},
		blockers: map[string]string{"cluster:b": "edge-2 (edge, 192.0.2.2:443) still serves it"},
	}
	selection := certificateSelection{Keys: []string{certKey("a"), certKey("b"), certKey("c")}}
	var out bytes.Buffer
	err := runCertificatesRevoke(t.Context(), &out, fake, certOpts(true, "revoke 1\n", selection))
	if err == nil || !slices.Equal(fake.revoked, []string{"cluster:a"}) || !strings.Contains(out.String(), "still serves it") {
		t.Fatalf("err=%v revoked=%v\n%s", err, fake.revoked, out.String())
	}

	fake.revoked = nil
	opts := certOpts(true, "revoke 2\n", selection)
	opts.Force = true
	if err = runCertificatesRevoke(t.Context(), &out, fake, opts); err != nil || !slices.Equal(fake.revoked, []string{"cluster:a", "cluster:b"}) {
		t.Fatalf("forced: err=%v revoked=%v", err, fake.revoked)
	}

	fake.revoked = nil
	opts = certOpts(true, "", certificateSelection{Keys: []string{certKey("d")}})
	opts.Yes, opts.Force = true, true
	if err = runCertificatesRevoke(t.Context(), &out, fake, opts); err == nil || len(fake.revoked) != 0 {
		t.Fatalf("a current certificate was not refused: err=%v revoked=%v", err, fake.revoked)
	}
}

func TestCertificatesSelectionByNameAndOldNavigator(t *testing.T) {
	fake := &fakeCertificates{records: []*dnspb.CertificateRecord{
		certRecord("tenant:1", "current", "a", "*.acme.cdn.example.com", "media.example.net"), certRecord("cluster:b", "current", "b"),
	}}
	var out bytes.Buffer
	if err := runCertificatesStatus(t.Context(), &out, fake, certOpts(false, "", certificateSelection{Domains: []string{"media.example.net"}})); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "tenant:1") || !strings.Contains(out.String(), "current     edge edge-1") || strings.Contains(out.String(), "cluster:b") {
		t.Fatalf("output:\n%s", out.String())
	}
	if err := runCertificatesStatus(t.Context(), &out, fake, certOpts(false, "", certificateSelection{Bundles: []string{"cluster:x"}})); err == nil {
		t.Fatal("a selection without a match succeeded")
	}
	fake.listErr = status.Error(codes.Unimplemented, "unknown method")
	if err := runCertificatesList(t.Context(), &out, fake, certOpts(false, "", certificateSelection{All: true})); err == nil || !strings.Contains(err.Error(), "upgrade the platform") {
		t.Fatalf("err = %v", err)
	}
}

func TestReadPublicKeyFingerprints(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	public, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	private, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(public)
	want := hex.EncodeToString(digest[:])
	colons := strings.ToUpper(want[:2]) + ":" + strings.ToUpper(want[2:])
	for name, input := range map[string]string{
		"public key":  string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: public})),
		"fingerprint": "# reviewed\n\nsha256:" + colons + " # edge\n" + want + "\n",
	} {
		if got, readErr := readPublicKeyFingerprints(strings.NewReader(input)); readErr != nil || !slices.Equal(got, []string{want}) {
			t.Errorf("%s: got %v, %v", name, got, readErr)
		}
	}
	for name, input := range map[string]string{
		"private key": string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: private})),
		"short":       "abcd\n",
		"empty":       "# nothing\n",
	} {
		if _, readErr := readPublicKeyFingerprints(strings.NewReader(input)); readErr == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}
