package cmd

import (
	"fmt"
	"strings"
	"time"
)

const (
	// signalsBurstSignups is the signups in one hour that count as a burst.
	signalsBurstSignups = 5
	// signalsCountryCluster is how many new tenants ingesting from one
	// country count as a cluster; countries are coarse, addresses are not.
	signalsCountryCluster = 5
	// signalsQuickIngest is how soon after signup a first ingest is flagged.
	signalsQuickIngest = 10 * time.Minute
	// New tenants above any of these in the window count as heavy.
	signalsHeavyIngestSeconds    = 10 * 3600
	signalsHeavyTranscodeSeconds = 3600
	signalsHeavyEgressBytes      = 50 << 30
	// signalsErrorRatioMinRequests and signalsErrorRatio flag tenants whose
	// API requests mostly fail.
	signalsErrorRatioMinRequests = 100
	signalsErrorRatio            = 0.5
	// signalsMediaFailures is the failed DVR recordings or anomalous ingest
	// sessions of one tenant that are flagged.
	signalsMediaFailures = 5
	// signalsLoginFailures and signalsLoginAccounts flag a sign-in address
	// prefix by its failures or by how many accounts it tried.
	signalsLoginFailures = 20
	signalsLoginAccounts = 5
	// signalsAPIAuthFailures flags an address prefix whose calls Bridge
	// rejected this often on one route for one reason.
	signalsAPIAuthFailures = 100
	// signalsEnumerationMinErrors and signalsEnumerationRatio flag a tenant
	// whose NotFound or Forbidden answers run high against its requests, the
	// shape of probing for other tenants' IDs.
	signalsEnumerationMinErrors = 50
	signalsEnumerationRatio     = 0.2
	// signalsKeyGuessRefusals flags an address prefix whose publishes Foghorn
	// refused this often for an invalid stream key; signalsIngestRefusals
	// flags any other refusal reason at this count.
	signalsKeyGuessRefusals = 20
	signalsIngestRefusals   = 100
)

type signalsRule struct {
	ID   string
	Eval func(r *platformSignalsReport, since time.Time) []inspectFinding
}

var signalsRules = []signalsRule{
	{ID: "signup-burst", Eval: ruleSignalsSignupBurst},
	{ID: "signup-shared-address", Eval: ruleSignalsSignupSharedAddress},
	{ID: "signup-shared-country", Eval: ruleSignalsSignupSharedCountry},
	{ID: "quick-ingest", Eval: ruleSignalsQuickIngest},
	{ID: "shared-publisher", Eval: ruleSignalsSharedPublisher},
	{ID: "endpoints", Eval: ruleSignalsEndpoints},
	{ID: "heavy-new-tenant", Eval: ruleSignalsHeavyNewTenant},
	{ID: "api-error-ratio", Eval: ruleSignalsAPIErrorRatio},
	{ID: "api-enumeration", Eval: ruleSignalsAPIEnumeration},
	{ID: "media-failures", Eval: ruleSignalsMediaFailures},
	{ID: "login-failures", Eval: ruleSignalsLoginFailures},
	{ID: "api-auth-failures", Eval: ruleSignalsAPIAuthFailures},
	{ID: "ingest-refusals", Eval: ruleSignalsIngestRefusals},
	{ID: "node-enrolled", Eval: ruleSignalsNodeEnrolled},
	{ID: "shared-fingerprint", Eval: ruleSignalsSharedFingerprint},
}

func evaluateSignalsRules(r *platformSignalsReport, since time.Time) []inspectFinding {
	findings := []inspectFinding{}
	for _, rule := range signalsRules {
		findings = append(findings, rule.Eval(r, since)...)
	}
	return findings
}

func ruleSignalsSignupBurst(r *platformSignalsReport, _ time.Time) []inspectFinding {
	var out []inspectFinding
	for _, h := range r.Signups.PerHour {
		if h.total() >= signalsBurstSignups {
			out = append(out, inspectFinding{Rule: "signup-burst", Subject: "hour " + h.Hour,
				Detail: fmt.Sprintf("%d signups (email=%d wallet=%d unknown=%d)", h.total(), h.Email, h.Wallet, h.Unknown)})
		}
	}
	return out
}

func ruleSignalsSignupSharedAddress(r *platformSignalsReport, _ time.Time) []inspectFinding {
	var out []inspectFinding
	for _, c := range r.Signups.Clusters {
		if c.Kind != "signup_ip_bucket" && c.Kind != "ingest_address" {
			continue
		}
		what := "signed up from"
		if c.Kind == "ingest_address" {
			what = "ingested from"
		}
		out = append(out, inspectFinding{Rule: "signup-shared-address", Subject: c.Kind + " " + c.Value,
			Detail: fmt.Sprintf("%d new tenants %s it: %s", len(c.Tenants), what, strings.Join(c.Tenants, ", "))})
	}
	return out
}

func ruleSignalsSignupSharedCountry(r *platformSignalsReport, _ time.Time) []inspectFinding {
	var out []inspectFinding
	for _, c := range r.Signups.Clusters {
		if c.Kind == "ingest_country" && len(c.Tenants) >= signalsCountryCluster {
			out = append(out, inspectFinding{Rule: "signup-shared-country", Subject: "ingest_country " + c.Value,
				Detail: fmt.Sprintf("%d new tenants ingested from it", len(c.Tenants))})
		}
	}
	return out
}

func ruleSignalsQuickIngest(r *platformSignalsReport, _ time.Time) []inspectFinding {
	var out []inspectFinding
	for _, s := range r.Signups.Tenants {
		created, err := time.Parse(time.RFC3339, s.CreatedAt)
		if err != nil {
			continue
		}
		first, err := time.Parse(time.RFC3339, s.FirstIngestAt)
		if err != nil || first.Before(created) || first.Sub(created) > signalsQuickIngest {
			continue
		}
		out = append(out, inspectFinding{Rule: "quick-ingest", Subject: "tenant " + s.TenantID,
			Detail: fmt.Sprintf("first ingest %s after signup (signup=%s)", first.Sub(created).Round(time.Second), s.SignupMethod)})
	}
	return out
}

func ruleSignalsSharedPublisher(r *platformSignalsReport, _ time.Time) []inspectFinding {
	var out []inspectFinding
	for _, p := range r.SharedPublishers {
		out = append(out, inspectFinding{Rule: "shared-publisher", Subject: "publisher " + p.SourceAddress,
			Detail: fmt.Sprintf("ingested for %d tenants (%d starts): %s", p.TenantCount, p.Starts, strings.Join(p.Tenants, ", "))})
	}
	return out
}

// ruleSignalsEndpoints runs the `admin tenants inspect` endpoint rules per
// tenant and names the tenant in each finding.
func ruleSignalsEndpoints(r *platformSignalsReport, _ time.Time) []inspectFinding {
	var out []inspectFinding
	var tenant string
	var batch []inspectEndpoint
	flush := func() {
		for _, f := range inspectEndpointFindings(batch) {
			f.Subject = "tenant " + tenant + " " + f.Subject
			out = append(out, f)
		}
		batch = batch[:0]
	}
	for _, e := range r.Endpoints {
		if e.TenantID != tenant {
			flush()
			tenant = e.TenantID
		}
		batch = append(batch, e.inspectEndpoint)
	}
	flush()
	return out
}

func ruleSignalsHeavyNewTenant(r *platformSignalsReport, since time.Time) []inspectFinding {
	var out []inspectFinding
	for _, t := range r.Tenants {
		created, err := time.Parse(time.RFC3339, t.CreatedAt)
		if err != nil || created.Before(since) {
			continue
		}
		var heavy []string
		if t.IngestSeconds >= signalsHeavyIngestSeconds {
			heavy = append(heavy, fmt.Sprintf("ingest %.1fh", float64(t.IngestSeconds)/3600))
		}
		if transcode := t.LivepeerSeconds + t.LocalTranscodeSeconds; transcode >= signalsHeavyTranscodeSeconds {
			heavy = append(heavy, fmt.Sprintf("transcoding %.1fh (Livepeer %.1fh)", transcode/3600, t.LivepeerSeconds/3600))
		}
		if t.EgressBytes >= signalsHeavyEgressBytes {
			heavy = append(heavy, fmt.Sprintf("egress %.1f GB", float64(t.EgressBytes)/(1<<30)))
		}
		if len(heavy) > 0 {
			out = append(out, inspectFinding{Rule: "heavy-new-tenant", Subject: "tenant " + t.TenantID,
				Detail: fmt.Sprintf("created %s in the window; %s", t.CreatedAt, strings.Join(heavy, ", "))})
		}
	}
	return out
}

func ruleSignalsAPIErrorRatio(r *platformSignalsReport, _ time.Time) []inspectFinding {
	var out []inspectFinding
	for _, t := range r.Tenants {
		if t.APIRequests < signalsErrorRatioMinRequests {
			continue
		}
		if ratio := float64(t.APIErrors) / float64(t.APIRequests); ratio >= signalsErrorRatio {
			out = append(out, inspectFinding{Rule: "api-error-ratio", Subject: "tenant " + t.TenantID,
				Detail: fmt.Sprintf("%d of %d API requests failed (%.0f%%)", t.APIErrors, t.APIRequests, ratio*100)})
		}
	}
	return out
}

func ruleSignalsMediaFailures(r *platformSignalsReport, _ time.Time) []inspectFinding {
	var out []inspectFinding
	for _, t := range r.Tenants {
		if t.DVRFailures >= signalsMediaFailures || t.AnomalousIngestSessions >= signalsMediaFailures {
			out = append(out, inspectFinding{Rule: "media-failures", Subject: "tenant " + t.TenantID,
				Detail: fmt.Sprintf("%d failed DVR recordings, %d ingest sessions closed without a final end", t.DVRFailures, t.AnomalousIngestSessions)})
		}
	}
	return out
}

func ruleSignalsLoginFailures(r *platformSignalsReport, _ time.Time) []inspectFinding {
	var out []inspectFinding
	for _, f := range r.AuthFailures {
		if f.Failures >= signalsLoginFailures || f.Accounts >= signalsLoginAccounts {
			out = append(out, inspectFinding{Rule: "login-failures", Subject: "address " + dashIfEmpty(f.IPBucket),
				Detail: fmt.Sprintf("%d rejected sign-ins to %d accounts in %d tenants (%s)", f.Failures, f.Accounts, f.Tenants, strings.Join(f.Reasons, ", "))})
		}
	}
	return out
}

// ruleSignalsAPIEnumeration flags a tenant whose NotFound or Forbidden
// answers are both numerous and a large share of its requests. A class
// counts GraphQL errors, so one request probing many IDs adds one per probe.
func ruleSignalsAPIEnumeration(r *platformSignalsReport, _ time.Time) []inspectFinding {
	var out []inspectFinding
	for _, t := range r.Tenants {
		if t.APIRequests == 0 {
			continue
		}
		var high []string
		for _, class := range []struct {
			name  string
			count uint64
		}{{"NotFound", t.APINotFound}, {"Forbidden", t.APIForbidden}} {
			if ratio := float64(class.count) / float64(t.APIRequests); class.count >= signalsEnumerationMinErrors && ratio >= signalsEnumerationRatio {
				high = append(high, fmt.Sprintf("%d %s (%.0f%% of requests)", class.count, class.name, ratio*100))
			}
		}
		if len(high) > 0 {
			out = append(out, inspectFinding{Rule: "api-enumeration", Subject: "tenant " + t.TenantID,
				Detail: fmt.Sprintf("%s over %d API requests", strings.Join(high, ", "), t.APIRequests)})
		}
	}
	return out
}

func ruleSignalsAPIAuthFailures(r *platformSignalsReport, _ time.Time) []inspectFinding {
	var out []inspectFinding
	for _, b := range r.APIAuthFailures {
		if b.Failures >= signalsAPIAuthFailures {
			out = append(out, inspectFinding{Rule: "api-auth-failures", Subject: "address " + dashIfEmpty(b.IPPrefix),
				Detail: fmt.Sprintf("%d API calls rejected on %s (%s)", b.Failures, dashIfEmpty(b.Surface), dashIfEmpty(b.Reason))})
		}
	}
	return out
}

func ruleSignalsIngestRefusals(r *platformSignalsReport, _ time.Time) []inspectFinding {
	var out []inspectFinding
	for _, b := range r.IngestRefusals {
		threshold := uint64(signalsIngestRefusals)
		if b.Reason == "invalid_stream_key" {
			threshold = signalsKeyGuessRefusals
		}
		if b.Refusals < threshold {
			continue
		}
		detail := fmt.Sprintf("%d %s publishes refused (%s)", b.Refusals, dashIfEmpty(b.Protocol), dashIfEmpty(b.Reason))
		if len(b.Tenants) > 0 {
			detail += " for tenants " + strings.Join(b.Tenants, ", ")
		}
		out = append(out, inspectFinding{Rule: "ingest-refusals", Subject: "address " + dashIfEmpty(b.IPPrefix), Detail: detail})
	}
	return out
}

func ruleSignalsNodeEnrolled(r *platformSignalsReport, since time.Time) []inspectFinding {
	var out []inspectFinding
	for _, n := range r.Nodes {
		created, err := time.Parse(time.RFC3339, n.CreatedAt)
		if err != nil || created.Before(since) {
			continue
		}
		out = append(out, inspectFinding{Rule: "node-enrolled", Subject: "node " + n.NodeID,
			Detail: fmt.Sprintf("created %s in cluster %s (type=%s origin=%s owner=%s)", n.CreatedAt, n.ClusterID, n.NodeType, dashIfEmpty(n.EnrollmentOrigin), dashIfEmpty(n.OwnerTenantID))})
	}
	for _, f := range r.Fingerprints {
		first, err := time.Parse(time.RFC3339, f.FirstSeen)
		if err != nil || first.Before(since) {
			continue
		}
		out = append(out, inspectFinding{Rule: "node-enrolled", Subject: "node " + f.NodeID,
			Detail: fmt.Sprintf("fingerprint %s bound %s for tenant %s", f.FingerprintID, f.FirstSeen, f.TenantID)})
	}
	return out
}

func ruleSignalsSharedFingerprint(r *platformSignalsReport, _ time.Time) []inspectFinding {
	var out []inspectFinding
	for _, f := range r.Fingerprints {
		if f.MachineDuplicates > 1 || f.MacsDuplicates > 1 {
			out = append(out, inspectFinding{Rule: "shared-fingerprint", Subject: "node " + f.NodeID,
				Detail: fmt.Sprintf("binding %s shares its machine hash with %d and its MAC hash with %d bindings (this one included)", f.FingerprintID, f.MachineDuplicates, f.MacsDuplicates)})
		}
	}
	return out
}
