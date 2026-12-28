package logic

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// acmeTestServer is an in-process ACME server for the unmodified lego client.
// Every authorization is already valid, so no DNS record is needed.
type acmeTestServer struct {
	t       *testing.T
	url     string
	client  *http.Client
	caKey   *ecdsa.PrivateKey
	caCert  *x509.Certificate
	mu      sync.Mutex
	domains []map[string]string
	issued  map[string][]byte // serial to DER
	last    []byte
	revoked map[string]int // serial to reason
	orders  int
	// rateLimited refuses every new order.
	rateLimited bool
	// silent holds every new order until it closes.
	silent chan struct{}
	// deactivated is set by an account that ended itself; accountStatus answers
	// the attempt with a failure instead.
	deactivated   bool
	accountStatus int
}

func newACMETestServer(t *testing.T) *acmeTestServer {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "ACME test CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(365 * 24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &caKey.PublicKey, caKey)
	require.NoError(t, err)
	caCert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	s := &acmeTestServer{t: t, caKey: caKey, caCert: caCert, issued: map[string][]byte{}, revoked: map[string]int{}}
	srv := httptest.NewTLSServer(s)
	t.Cleanup(srv.Close)
	s.url, s.client = srv.URL, srv.Client()
	return s
}

type acmeJWS struct {
	Protected string `json:"protected"`
	Payload   string `json:"payload"`
	Signature string `json:"signature"`
}

func (s *acmeTestServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if s.silent != nil && r.URL.Path == "/new-order" {
		<-s.silent
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	nonce := make([]byte, 8)
	_, _ = rand.Read(nonce)
	w.Header().Set("Replay-Nonce", base64.RawURLEncoding.EncodeToString(nonce))
	reply := func(code int, location string, body any) {
		if location != "" {
			w.Header().Set("Location", s.url+location)
		}
		w.Header().Set("Content-Type", "application/json")
		if code >= 400 {
			w.Header().Set("Content-Type", "application/problem+json")
		}
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(body)
	}
	var jws acmeJWS
	var payload []byte
	if r.Method == http.MethodPost {
		_ = json.NewDecoder(r.Body).Decode(&jws)
		payload, _ = base64.RawURLEncoding.DecodeString(jws.Payload)
	}
	order := func(status string) map[string]any {
		return map[string]any{
			"status": status, "identifiers": s.domains, "authorizations": []string{s.url + "/authz"},
			"finalize": s.url + "/finalize", "certificate": s.url + "/cert",
		}
	}
	switch r.URL.Path {
	case "/directory":
		reply(http.StatusOK, "", map[string]string{
			"newNonce": s.url + "/nonce", "newAccount": s.url + "/account", "newOrder": s.url + "/new-order",
			"revokeCert": s.url + "/revoke", "keyChange": s.url + "/key-change",
		})
	case "/nonce":
		w.WriteHeader(http.StatusOK)
	case "/account":
		reply(http.StatusCreated, "/account/1", map[string]string{"status": "valid"})
	case "/account/1":
		var request struct {
			Status string `json:"status"`
		}
		_ = json.Unmarshal(payload, &request)
		switch {
		case s.accountStatus != 0:
			reply(s.accountStatus, "", map[string]any{"type": "urn:ietf:params:acme:error:rateLimited", "status": s.accountStatus})
		case s.deactivated:
			reply(http.StatusUnauthorized, "", map[string]any{"type": "urn:ietf:params:acme:error:unauthorized", "detail": "account is deactivated", "status": 401})
		case request.Status != "deactivated":
			reply(http.StatusBadRequest, "", map[string]any{"type": "urn:ietf:params:acme:error:malformed", "status": 400})
		default:
			s.deactivated = true
			reply(http.StatusOK, "", map[string]string{"status": "deactivated"})
		}
	case "/new-order":
		if s.rateLimited {
			reply(http.StatusTooManyRequests, "", map[string]any{"type": "urn:ietf:params:acme:error:rateLimited", "detail": "too many certificates already issued", "status": 429})
			return
		}
		s.orders++
		var request struct {
			Identifiers []map[string]string `json:"identifiers"`
		}
		_ = json.Unmarshal(payload, &request)
		s.domains = request.Identifiers
		reply(http.StatusCreated, "/order", order("ready"))
	case "/authz":
		reply(http.StatusOK, "", map[string]any{"status": "valid", "identifier": s.domains[0], "challenges": []any{}})
	case "/finalize":
		s.issue(payload)
		reply(http.StatusOK, "/order", order("valid"))
	case "/order":
		reply(http.StatusOK, "", order("valid"))
	case "/cert":
		w.Header().Set("Content-Type", "application/pem-certificate-chain")
		_ = pem.Encode(w, &pem.Block{Type: "CERTIFICATE", Bytes: s.last})
		_ = pem.Encode(w, &pem.Block{Type: "CERTIFICATE", Bytes: s.caCert.Raw})
	case "/revoke":
		s.revoke(reply, jws, payload)
	default:
		s.t.Errorf("unexpected ACME request %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	}
}

func (s *acmeTestServer) issue(payload []byte) {
	var request struct {
		CSR string `json:"csr"`
	}
	_ = json.Unmarshal(payload, &request)
	der, _ := base64.RawURLEncoding.DecodeString(request.CSR)
	csr, err := x509.ParseCertificateRequest(der)
	if err != nil {
		s.t.Errorf("parse CSR: %v", err)
		return
	}
	serial := big.NewInt(int64(1000 + len(s.issued)))
	s.last, err = x509.CreateCertificate(rand.Reader, &x509.Certificate{
		SerialNumber: serial, DNSNames: csr.DNSNames,
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(90 * 24 * time.Hour),
	}, s.caCert, csr.PublicKey, s.caKey)
	if err != nil {
		s.t.Errorf("sign certificate: %v", err)
		return
	}
	s.issued[serial.Text(16)] = s.last
}

// revoke accepts only a request signed by the certificate's own key.
func (s *acmeTestServer) revoke(reply func(int, string, any), jws acmeJWS, payload []byte) {
	var request struct {
		Certificate string `json:"certificate"`
		Reason      int    `json:"reason"`
	}
	_ = json.Unmarshal(payload, &request)
	der, _ := base64.RawURLEncoding.DecodeString(request.Certificate)
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		reply(http.StatusBadRequest, "", map[string]any{"type": "urn:ietf:params:acme:error:malformed", "status": 400})
		return
	}
	digest := sha256.Sum256([]byte(jws.Protected + "." + jws.Payload))
	signature, _ := base64.RawURLEncoding.DecodeString(jws.Signature)
	key, ok := cert.PublicKey.(*ecdsa.PublicKey)
	if !ok || len(signature) != 64 || !ecdsa.Verify(key, digest[:], new(big.Int).SetBytes(signature[:32]), new(big.Int).SetBytes(signature[32:])) {
		reply(http.StatusForbidden, "", map[string]any{"type": "urn:ietf:params:acme:error:unauthorized", "detail": "not signed by the certificate key", "status": 403})
		return
	}
	serial := cert.SerialNumber.Text(16)
	if _, done := s.revoked[serial]; done {
		reply(http.StatusBadRequest, "", map[string]any{"type": "urn:ietf:params:acme:error:alreadyRevoked", "detail": "already revoked", "status": 400})
		return
	}
	s.revoked[serial] = request.Reason
	reply(http.StatusOK, "", map[string]string{})
}
