package internalpki

import (
	"bytes"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// LoadCABundle returns the internal CA verify bundle (root then intermediate
// certificate) from the shared deployment env. Verifying a peer needs only the
// certificates, so the intermediate private key is neither required nor read.
func LoadCABundle(env map[string]string, manifestDir string) (string, error) {
	var rootPEM, intermediatePEM string
	rootB64 := strings.TrimSpace(env[rootCertB64Key])
	intermediateB64 := strings.TrimSpace(env[intermediateCertB64Key])
	if rootB64 != "" || intermediateB64 != "" {
		if rootB64 == "" || intermediateB64 == "" {
			return "", fmt.Errorf("internal CA base64 env requires both the root and the intermediate certificate")
		}
		var err error
		if rootPEM, err = decodePEM(rootB64, "root ca cert"); err != nil {
			return "", err
		}
		if intermediatePEM, err = decodePEM(intermediateB64, "intermediate ca cert"); err != nil {
			return "", err
		}
	} else {
		rootFile := strings.TrimSpace(env[rootCertFileKey])
		intermediateFile := strings.TrimSpace(env[intermediateCertFileKey])
		if rootFile == "" && intermediateFile == "" {
			return "", fmt.Errorf("the shared env declares no internal CA certificates")
		}
		if rootFile == "" || intermediateFile == "" {
			return "", fmt.Errorf("internal CA file env requires both the root and the intermediate certificate")
		}
		var err error
		if rootPEM, err = readPEM(resolvePath(rootFile, manifestDir), "root ca cert"); err != nil {
			return "", err
		}
		if intermediatePEM, err = readPEM(resolvePath(intermediateFile, manifestDir), "intermediate ca cert"); err != nil {
			return "", err
		}
	}
	bundle := Material{RootCertPEM: rootPEM, IntermediateCertPEM: intermediatePEM}.CABundlePEM()
	if _, err := ParsePublicCABundle([]byte(bundle)); err != nil {
		return "", fmt.Errorf("internal CA certificates in the shared env: %w", err)
	}
	return bundle, nil
}

// ParsePublicCABundle parses a PEM bundle that is committed in plain text and
// returns its CA certificates. Anything other than CERTIFICATE blocks, private
// key material in particular, is rejected so a key cannot be published through
// this file.
func ParsePublicCABundle(data []byte) ([]*x509.Certificate, error) {
	if bytes.Contains(data, []byte("PRIVATE KEY")) {
		return nil, fmt.Errorf("the CA bundle contains private key material; it must hold only the root and intermediate certificates")
	}
	var certs []*x509.Certificate
	rest := bytes.TrimSpace(data)
	for len(rest) > 0 {
		// pem.Decode skips any text before a block, so text between blocks
		// is caught here.
		if !bytes.HasPrefix(rest, []byte("-----BEGIN ")) {
			return nil, fmt.Errorf("the CA bundle has content outside PEM certificate blocks")
		}
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			return nil, fmt.Errorf("the CA bundle has content outside PEM certificate blocks")
		}
		rest = bytes.TrimSpace(rest)
		if block.Type != "CERTIFICATE" {
			return nil, fmt.Errorf("the CA bundle contains a %q PEM block; only CERTIFICATE blocks are allowed", block.Type)
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("parse CA bundle certificate %d: %w", len(certs)+1, err)
		}
		if !cert.IsCA {
			return nil, fmt.Errorf("CA bundle certificate %q is not a CA certificate", cert.Subject.CommonName)
		}
		certs = append(certs, cert)
	}
	if len(certs) == 0 {
		return nil, fmt.Errorf("the CA bundle holds no certificates")
	}
	return certs, nil
}

// ReadPublicCABundle reads and validates the manifest-declared public CA
// bundle. path is resolved against manifestDir when relative.
func ReadPublicCABundle(path, manifestDir string) (string, error) {
	resolved := resolvePath(strings.TrimSpace(path), manifestDir)
	data, err := os.ReadFile(resolved)
	if err != nil {
		return "", fmt.Errorf("read internal CA bundle %q: %w", resolved, err)
	}
	if _, err := ParsePublicCABundle(data); err != nil {
		return "", fmt.Errorf("internal CA bundle %q: %w", resolved, err)
	}
	return string(data), nil
}

// SameCABundle reports whether two bundles hold the same set of certificates,
// ignoring order, whitespace and PEM headers.
func SameCABundle(a, b []byte) (bool, error) {
	left, err := ParsePublicCABundle(a)
	if err != nil {
		return false, err
	}
	right, err := ParsePublicCABundle(b)
	if err != nil {
		return false, err
	}
	fingerprints := func(certs []*x509.Certificate) []string {
		out := make([]string, 0, len(certs))
		for _, cert := range certs {
			out = append(out, string(cert.Raw))
		}
		slices.Sort(out)
		return slices.Compact(out)
	}
	return slices.Equal(fingerprints(left), fingerprints(right)), nil
}

// WritePublicCABundle writes bundle to path (resolved against manifestDir when
// relative) unless the file already holds the same certificates. It reports
// the resolved path and whether the file changed.
func WritePublicCABundle(path, manifestDir, bundle string) (string, bool, error) {
	if strings.TrimSpace(path) == "" {
		return "", false, fmt.Errorf("internal CA bundle path is empty")
	}
	if _, err := ParsePublicCABundle([]byte(bundle)); err != nil {
		return "", false, err
	}
	resolved := resolvePath(strings.TrimSpace(path), manifestDir)
	if existing, err := os.ReadFile(resolved); err == nil {
		if same, sameErr := SameCABundle(existing, []byte(bundle)); sameErr == nil && same {
			return resolved, false, nil
		}
	} else if !os.IsNotExist(err) {
		return "", false, fmt.Errorf("read internal CA bundle %q: %w", resolved, err)
	}
	if err := os.MkdirAll(filepath.Dir(resolved), 0o755); err != nil {
		return "", false, fmt.Errorf("create internal CA bundle directory: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(resolved), ".internal-ca-*.pem")
	if err != nil {
		return "", false, fmt.Errorf("write internal CA bundle: %w", err)
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.WriteString(bundle); err != nil {
		_ = tmp.Close()
		return "", false, fmt.Errorf("write internal CA bundle: %w", err)
	}
	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close()
		return "", false, fmt.Errorf("write internal CA bundle: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return "", false, fmt.Errorf("write internal CA bundle: %w", err)
	}
	if err := os.Rename(tmp.Name(), resolved); err != nil {
		return "", false, fmt.Errorf("write internal CA bundle: %w", err)
	}
	return resolved, true, nil
}
