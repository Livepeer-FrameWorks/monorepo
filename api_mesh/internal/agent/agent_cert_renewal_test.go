package agent

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	dnspb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/dns"

	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
)

// Navigator answers every sync with the node's current leaf and replaces it
// only inside its renewal window. Privateer installs a leaf it does not hold
// yet and logs that, and leaves the files alone when Navigator returns the
// leaf already on disk: services reload their leaf when its files change, and
// their client connections reconnect when the leaf they presented is reloaded.
func TestSyncInternalCertificatesInstallsOnlyChangedLeavesAndLogsRenewal(t *testing.T) {
	dir := t.TempDir()
	navigator := &fakeCertificateClient{
		caResponse:    &dnspb.GetCABundleResponse{Found: true, CaPem: "ca-pem"},
		issueResponse: &dnspb.IssueInternalCertResponse{Success: true, CertPem: "leaf-1", KeyPem: "key-1"},
	}
	logger, hook := logtest.NewNullLogger()
	agent := &Agent{
		logger:           logger,
		nodeID:           "regional-us-1",
		navigatorClient:  navigator,
		certIssueToken:   "token",
		pkiBasePath:      dir,
		syncTimeout:      time.Second,
		certSyncInterval: 5 * time.Minute,
		expectedServices: []string{"foghorn"},
	}
	certFile := filepath.Join(dir, "services", "foghorn", "tls.crt")
	keyFile := filepath.Join(dir, "services", "foghorn", "tls.key")

	sync := func() {
		t.Helper()
		agent.lastCertSyncUnix.Store(0)
		if err := agent.syncInternalCertificates(); err != nil {
			t.Fatalf("syncInternalCertificates: %v", err)
		}
	}
	installLogs := func() int {
		n := 0
		for _, entry := range hook.AllEntries() {
			if entry.Message == "Installed internal service certificate" && entry.Level == logrus.InfoLevel && entry.Data["service_type"] == "foghorn" {
				n++
			}
		}
		return n
	}

	sync()
	if got := installLogs(); got != 1 {
		t.Fatalf("install log lines after first issuance = %d, want 1", got)
	}

	past := time.Now().Add(-time.Hour).Truncate(time.Second)
	for _, f := range []string{certFile, keyFile} {
		if err := os.Chtimes(f, past, past); err != nil {
			t.Fatal(err)
		}
	}
	sync()
	for _, f := range []string{certFile, keyFile} {
		info, err := os.Stat(f)
		if err != nil {
			t.Fatal(err)
		}
		if !info.ModTime().Equal(past) {
			t.Fatalf("%s rewritten although Navigator returned the leaf already installed (mtime %v, want %v)", filepath.Base(f), info.ModTime(), past)
		}
	}
	if got := installLogs(); got != 1 {
		t.Fatalf("install log lines after an unchanged leaf = %d, want 1", got)
	}

	navigator.issueResponse = &dnspb.IssueInternalCertResponse{Success: true, CertPem: "leaf-2", KeyPem: "key-2"}
	sync()
	if got, err := os.ReadFile(certFile); err != nil || string(got) != "leaf-2" {
		t.Fatalf("renewed leaf not installed: %q, %v", got, err)
	}
	if got, err := os.ReadFile(keyFile); err != nil || string(got) != "key-2" {
		t.Fatalf("renewed key not installed: %q, %v", got, err)
	}
	if got := installLogs(); got != 2 {
		t.Fatalf("install log lines after renewal = %d, want 2", got)
	}
}
