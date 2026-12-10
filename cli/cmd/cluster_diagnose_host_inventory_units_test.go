package cmd

import (
	"strings"
	"testing"
)

// A unit that failed without ever becoming active has no
// ActiveEnterTimestamp; its failure time is the state change.
func TestParseInventoryUnitsDatesAFailedUnitByItsStateChange(t *testing.T) {
	units := parseInventoryUnits(strings.Split(`Id=systemd-networkd-wait-online.service
ActiveState=failed
SubState=failed
ActiveEnterTimestamp=
StateChangeTimestamp=Mon 2026-10-05 08:00:12 UTC
NRestarts=0

Id=frameworks-helmsman.service
ActiveState=active
SubState=running
ActiveEnterTimestamp=Thu 2026-12-03 21:54:04 UTC
StateChangeTimestamp=Thu 2026-12-03 21:54:04 UTC
NRestarts=5
`, "\n"))
	if len(units) != 2 {
		t.Fatalf("units = %+v", units)
	}
	if got := units[1].Since; got != "Mon 2026-10-05 08:00:12 UTC" {
		t.Errorf("failed unit since = %q, want its state change time", got)
	}
	if got := units[0].Since; got != "Thu 2026-12-03 21:54:04 UTC" {
		t.Errorf("active unit since = %q", got)
	}
}

// An object store's XML error body keeps its Code element, the useful and
// non-secret signal; the rest (StringToSign, access key id, request ids) is
// dropped.
func TestClassifyLogLineKeepsTheObjectStoreErrorCode(t *testing.T) {
	for code, line := range map[string]string{
		"RequestTimeTooSkewed":  `{"level":"warning","msg":"Presigned upload attempt failed; retrying","error":"upload failed with status 403: <?xml version=\"1.0\" encoding=\"UTF-8\"?>\n<Error><Code>RequestTimeTooSkewed</Code><Message>The difference between the request time and the current time is too large.</Message><RequestTime>20261209T020632Z</RequestTime></Error>"}`,
		"SignatureDoesNotMatch": `{"level":"warning","msg":"Presigned upload attempt failed; retrying","error":"upload failed with status 403: <?xml version=\"1.0\" encoding=\"UTF-8\"?><Error><Code>SignatureDoesNotMatch</Code><AWSAccessKeyId>AKIAEXAMPLEKEY</AWSAccessKeyId><StringToSign>AWS4-HMAC-SHA256 x</StringToSign>"}`,
	} {
		_, normalized, ok := classifyLogLine(line, 6)
		if !ok {
			t.Fatalf("%s line not classified", code)
		}
		want := "Presigned upload attempt failed; retrying | upload failed with status #: <Error><Code>" + code + "</Code></Error>"
		if normalized != want {
			t.Errorf("normalized = %q, want %q", normalized, want)
		}
		if strings.Contains(normalized, "AKIA") || strings.Contains(normalized, "StringToSign") {
			t.Errorf("normalized keeps request details: %q", normalized)
		}
	}
}

// A unit whose systemd reports no timestamp at all is not printed with a
// dangling "since".
func TestFailedUnitFindingWithoutTimestamp(t *testing.T) {
	host := hostInventory{Name: "h", Units: []hostInventoryUnit{{Name: "x.service", Active: "failed", Sub: "failed"}}}
	_, _, findings := ruleFailedUnits(host, hostRuleEnv{})
	if len(findings) != 1 || findings[0] != "x.service failed (time unknown)" {
		t.Fatalf("findings = %q", findings)
	}
}
