// Package localauth decides which programs on this node may command Helmsman
// or speak for MistServer. Reaching a loopback listener proves nothing: any
// program on the node that can be made to send a request reaches it too. So a
// caller has to know a secret that Helmsman created and keeps in its state
// directory.
//
// There are two tokens. The management token is the content of the secret file
// and goes in an Authorization header. The trigger token is derived from it and
// is part of the trigger URLs in MistServer's configuration. MistServer writes
// those URLs to its own log, so whoever reads that log learns the trigger token
// but not the management token.
package localauth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

const (
	// SecretFile holds the management token, in Helmsman's state directory.
	// The CLI reads it there (cli/internal/helmsmanlocal).
	SecretFile = "local-auth"
	// confirmedFile says that MistServer used the trigger URLs with the token
	// of this secret and that no call without it was left.
	confirmedFile = "local-auth.mist-confirmed"

	secretBytes       = 32
	triggerTokenBytes = 16
	// triggerQueryKey names the URL query argument. A Helmsman that does not
	// know it ignores it, so MistServer's configuration stays valid for it.
	triggerQueryKey = "k"
	redacted        = "redacted"

	// oldURLGrace is how long a trigger that started with a URL without the
	// token can still arrive after MistServer's configuration changed:
	// MistServer sends one up to five times and waits five seconds for each
	// answer, and publishes a changed configuration to its processes within
	// seconds.
	oldURLGrace = time.Minute
)

// Auth holds the tokens and whether trigger calls without one are accepted.
type Auth struct {
	managementToken string
	triggerToken    string
	confirmedPath   string
	logger          logging.Logger
	grace           time.Duration
	refusals        refusalLog

	mu sync.Mutex
	// open accepts trigger calls without the token. It starts open, because
	// MistServer may still have URLs without it.
	open bool
	// observed is set once MistServer's configuration was read.
	observed bool
	// closing ends the grace period; nil when none runs.
	closing *time.Timer
	recheck func()
	checked time.Time
}

// Load reads the secret in stateDir, or creates it. When the file can be
// neither read nor written, Helmsman still has to serve MistServer: Load then
// returns an Auth with a secret of this process alone, and the error. Nobody
// can use the management routes that need the secret until that is repaired.
func Load(stateDir string, logger logging.Logger) (*Auth, error) {
	secret, err := loadSecret(filepath.Join(stateDir, SecretFile))
	if err != nil {
		var createErr error
		if secret, createErr = newSecret(); createErr != nil {
			return nil, createErr
		}
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte("mist-trigger"))
	auth := &Auth{
		managementToken: secret,
		triggerToken:    base64.RawURLEncoding.EncodeToString(mac.Sum(nil)[:triggerTokenBytes]),
		confirmedPath:   filepath.Join(stateDir, confirmedFile),
		logger:          logger,
		grace:           oldURLGrace,
		open:            true,
	}
	triggerWindowOpen.Set(1)
	return auth, err
}

func newSecret() (string, error) {
	raw := make([]byte, secretBytes)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("create the local secret: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

func loadSecret(path string) (string, error) {
	content, err := os.ReadFile(path)
	switch {
	case err == nil:
		secret := strings.TrimSpace(string(content))
		if raw, decodeErr := base64.RawURLEncoding.DecodeString(secret); decodeErr == nil && len(raw) == secretBytes {
			if chmodErr := os.Chmod(path, 0o600); chmodErr != nil {
				return "", fmt.Errorf("restrict the local secret: %w", chmodErr)
			}
			return secret, nil
		}
	case !errors.Is(err, os.ErrNotExist):
		return "", fmt.Errorf("read the local secret: %w", err)
	}
	secret, err := newSecret()
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", fmt.Errorf("create the state directory: %w", err)
	}
	if err := writeFile(path, secret+"\n"); err != nil {
		return "", fmt.Errorf("write the local secret: %w", err)
	}
	return secret, nil
}

// writeFile replaces path in one step, with owner-only permission.
func writeFile(path, content string) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"-*")
	if err != nil {
		return err
	}
	_, err = tmp.WriteString(content)
	if err == nil {
		err = tmp.Sync()
	}
	err = errors.Join(err, tmp.Close())
	if err == nil {
		err = os.Rename(tmp.Name(), path)
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
		return err
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}

// TriggerURL returns handler with the trigger token. A nil Auth adds none.
func (a *Auth) TriggerURL(handler string) string {
	if a == nil {
		return handler
	}
	return handler + "?" + triggerQueryKey + "=" + a.triggerToken
}

func (a *Auth) managementTokenValid(token string) bool {
	return subtle.ConstantTimeCompare([]byte(token), []byte(a.managementToken)) == 1
}

func (a *Auth) triggerTokenValid(token string) bool {
	return subtle.ConstantTimeCompare([]byte(token), []byte(a.triggerToken)) == 1
}

// OnUnknownTrigger sets what runs when a trigger call without the token was
// refused: a check of MistServer's configuration, which may have been replaced
// by one without it.
func (a *Auth) OnUnknownTrigger(recheck func()) {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.recheck = recheck
}

const recheckEvery = 5 * time.Second

// requestRecheck starts at most one check every recheckEvery, so that refused
// calls cannot keep MistServer's API busy.
func (a *Auth) requestRecheck() {
	a.mu.Lock()
	recheck := a.recheck
	if recheck == nil || time.Since(a.checked) < recheckEvery {
		a.mu.Unlock()
		return
	}
	a.checked = time.Now()
	a.mu.Unlock()
	go recheck()
}

// acceptsOldTriggers reports whether a trigger call without the token passes.
func (a *Auth) acceptsOldTriggers() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.open
}

// ObserveMistTriggers takes what MistServer's configuration says now: whether
// every managed trigger URL has the token. Only this opens and closes the
// acceptance of calls without it.
//
// URLs without the token open it at once. When all have it, it closes after
// oldURLGrace, and confirmedFile records that. The file only lets a restarted
// Helmsman skip the grace period, and only once MistServer's configuration was
// read and has the token; so neither a crash nor an older Helmsman that wrote
// its own URLs in between can leave it wrongly closed. Nothing records that it
// is open.
func (a *Auth) ObserveMistTriggers(current bool) {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	first := !a.observed
	a.observed = true
	if !current {
		if a.closing != nil {
			a.closing.Stop()
			a.closing = nil
		}
		if err := os.Remove(a.confirmedPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			a.logger.WithError(err).Warn("Could not remove the record that MistServer uses the trigger token")
		}
		const message = "MistServer has trigger URLs without the local token; accepting trigger calls without it until they are replaced"
		if first {
			a.logger.Info(message)
		} else if !a.open {
			a.logger.Warn(message)
		}
		a.open = true
		triggerWindowOpen.Set(1)
		return
	}
	if !a.open || a.closing != nil {
		return
	}
	if first && a.confirmed() {
		a.closeLocked()
		return
	}
	var timer *time.Timer
	timer = time.AfterFunc(a.grace, func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		if a.closing != timer {
			return
		}
		a.closing = nil
		if err := writeFile(a.confirmedPath, a.confirmation()); err != nil {
			a.logger.WithError(err).Warn("Could not record that MistServer uses the trigger token; the next start waits again before it refuses calls without it")
		}
		a.closeLocked()
	})
	a.closing = timer
}

func (a *Auth) closeLocked() {
	a.open = false
	triggerWindowOpen.Set(0)
	a.logger.Info("MistServer uses the local token on every trigger; refusing trigger calls without it")
}

// confirmation names the trigger token without revealing it.
func (a *Auth) confirmation() string {
	sum := sha256.Sum256([]byte(a.triggerToken))
	return hex.EncodeToString(sum[:]) + "\n"
}

func (a *Auth) confirmed() bool {
	content, err := os.ReadFile(a.confirmedPath)
	return err == nil && string(content) == a.confirmation()
}
