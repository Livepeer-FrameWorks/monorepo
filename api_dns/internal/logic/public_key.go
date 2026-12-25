package logic

import (
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
)

// publicKeySHA256 returns the lowercase hex SHA-256 of the leaf's DER
// SubjectPublicKeyInfo, or "" when certPEM holds no certificate.
func publicKeySHA256(certPEM string) string {
	leaf := parseLeaf(certPEM)
	if leaf == nil {
		return ""
	}
	return leafKeySHA256(leaf)
}

func leafKeySHA256(leaf *x509.Certificate) string {
	digest := sha256.Sum256(leaf.RawSubjectPublicKeyInfo)
	return hex.EncodeToString(digest[:])
}

func parseLeaf(certPEM string) *x509.Certificate {
	block, _ := pem.Decode([]byte(certPEM))
	if block == nil {
		return nil
	}
	leaf, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil
	}
	return leaf
}
