// Package assetview signs and verifies the operator view grant on Chandler
// asset URLs. Chandler withholds the thumbnails of blocked streams and
// suspended tenants from the public; a URL carrying a valid grant is still
// served, so operators can review the content.
//
// The grant is "<unix expiry>.<hex HMAC-SHA256>" over the asset key and the
// expiry, keyed by a key derived from the shared service token. A token that
// is being rotated in is accepted alongside the current one.
package assetview

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"
	"time"
)

// QueryParam is the URL query parameter carrying the grant.
const QueryParam = "operator_view"

// TTL is how long a minted grant stays valid.
const TTL = 15 * time.Minute

const keyLabel = "frameworks/chandler-operator-view/v1"

func derivedKey(serviceToken string) []byte {
	mac := hmac.New(sha256.New, []byte(serviceToken))
	mac.Write([]byte(keyLabel))
	return mac.Sum(nil)
}

func signature(serviceToken, assetKey string, expiry int64) string {
	return hex.EncodeToString(rawSignature(serviceToken, assetKey, expiry))
}

func rawSignature(serviceToken, assetKey string, expiry int64) []byte {
	mac := hmac.New(sha256.New, derivedKey(serviceToken))
	mac.Write([]byte(assetKey))
	mac.Write([]byte{0})
	mac.Write([]byte(strconv.FormatInt(expiry, 10)))
	return mac.Sum(nil)
}

// Sign returns the grant for assetKey valid until expiresAt. It returns ""
// when no service token is configured.
func Sign(serviceToken, assetKey string, expiresAt time.Time) string {
	if serviceToken == "" || assetKey == "" {
		return ""
	}
	expiry := expiresAt.Unix()
	return strconv.FormatInt(expiry, 10) + "." + signature(serviceToken, assetKey, expiry)
}

// Verify reports whether grant is an unexpired grant for assetKey under any
// of the service tokens. Empty tokens are ignored.
func Verify(serviceTokens []string, assetKey, grant string, now time.Time) bool {
	expiryText, sig, ok := strings.Cut(grant, ".")
	if !ok || assetKey == "" {
		return false
	}
	expiry, err := strconv.ParseInt(expiryText, 10, 64)
	if err != nil || now.Unix() > expiry || time.Unix(expiry, 0).After(now.Add(TTL+time.Minute)) {
		return false
	}
	given, err := hex.DecodeString(sig)
	if err != nil {
		return false
	}
	for _, token := range serviceTokens {
		if token == "" {
			continue
		}
		if hmac.Equal(given, rawSignature(token, assetKey, expiry)) {
			return true
		}
	}
	return false
}

// AppendTo adds the grant to rawURL's query.
func AppendTo(rawURL, grant string) string {
	if rawURL == "" || grant == "" {
		return rawURL
	}
	separator := "?"
	if strings.Contains(rawURL, "?") {
		separator = "&"
	}
	return rawURL + separator + QueryParam + "=" + grant
}
