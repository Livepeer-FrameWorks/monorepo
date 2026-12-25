package logic

import (
	"context"
	"testing"
	"time"

	"frameworks/api_dns/internal/store"

	logtest "github.com/sirupsen/logrus/hooks/test"
)

// Internal leaves live 72 hours and are replaced once 36 hours or less
// remain, so a node that syncs every few minutes always holds a leaf with
// more than a day and a half to run. Each replacement is logged.
func TestIssueInternalCertRenewsInsideTheFinalThirtySixHours(t *testing.T) {
	for _, tc := range []struct {
		name      string
		remaining time.Duration
		renew     bool
	}{
		{name: "fresh leaf", remaining: 71 * time.Hour, renew: false},
		{name: "just outside the window", remaining: internalLeafRenewWindow + time.Minute, renew: false},
		{name: "just inside the window", remaining: internalLeafRenewWindow - time.Minute, renew: true},
		{name: "about to expire", remaining: 2 * time.Minute, renew: true},
		{name: "expired", remaining: -time.Minute, renew: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manager, leaves, _ := newIdentityCAManager(t)
			logger, hook := logtest.NewNullLogger()
			manager.logger = logger
			certPEM, keyPEM, _, err := manager.signInternalLeaf(context.Background(), "foghorn", "regional-eu-primary", "regional-eu-1")
			if err != nil {
				t.Fatal(err)
			}
			stored := &store.InternalCertificate{
				NodeID: "regional-eu-1", ClusterID: "regional-eu-primary", ServiceType: "foghorn",
				CertPEM: certPEM, KeyPEM: keyPEM, ExpiresAt: time.Now().Add(tc.remaining),
			}
			if saveErr := leaves.SaveInternalCertificate(context.Background(), stored); saveErr != nil {
				t.Fatal(saveErr)
			}

			issued, err := manager.IssueInternalCert(fromMachine(testMachineAddress), "regional-eu-1", "foghorn", "token")
			if err != nil {
				t.Fatal(err)
			}
			renewed := issued.CertPEM != certPEM
			if renewed != tc.renew {
				t.Fatalf("renewed = %v with %v remaining, want %v", renewed, tc.remaining, tc.renew)
			}
			if !renewed {
				if len(hook.AllEntries()) != 0 {
					t.Fatalf("returning the stored leaf logged %q", hook.LastEntry().Message)
				}
				return
			}
			if got := time.Until(issued.ExpiresAt); got < internalLeafValidity-time.Minute {
				t.Fatalf("renewed leaf runs for %v, want %v", got, internalLeafValidity)
			}
			entry := hook.LastEntry()
			if entry == nil || entry.Message != "Issued internal service certificate" || entry.Data["reason"] != "renewal_window" {
				t.Fatalf("renewal log = %+v, want an issuance line with reason renewal_window", entry)
			}
		})
	}
}
