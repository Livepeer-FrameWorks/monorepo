package cmd

import (
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"frameworks/cli/internal/ux"
)

// signalsTextList bounds the rows of one list in the text output; --output
// json carries every row.
const signalsTextList = 15

type signalsMetric struct {
	Name   string
	Value  func(t signalsTenant) float64
	Format func(t signalsTenant) string
}

var signalsMetrics = []signalsMetric{
	{"ingest hours", func(t signalsTenant) float64 { return float64(t.IngestSeconds) }, func(t signalsTenant) string {
		return fmt.Sprintf("%.2f h", float64(t.IngestSeconds)/3600)
	}},
	{"egress", func(t signalsTenant) float64 { return float64(t.EgressBytes) }, func(t signalsTenant) string {
		return fmt.Sprintf("%.3f GB", float64(t.EgressBytes)/(1<<30))
	}},
	{"Livepeer transcoding", func(t signalsTenant) float64 { return t.LivepeerSeconds }, func(t signalsTenant) string {
		return fmt.Sprintf("%.1f media min", t.LivepeerSeconds/60)
	}},
	{"local transcoding", func(t signalsTenant) float64 { return t.LocalTranscodeSeconds }, func(t signalsTenant) string {
		return fmt.Sprintf("%.1f media min", t.LocalTranscodeSeconds/60)
	}},
	{"API requests", func(t signalsTenant) float64 { return float64(t.APIRequests) }, func(t signalsTenant) string {
		return fmt.Sprintf("%d requests, %d errors", t.APIRequests, t.APIErrors)
	}},
	{"API complexity", func(t signalsTenant) float64 { return float64(t.APIComplexity) }, func(t signalsTenant) string {
		return fmt.Sprintf("%d total, %.1f per request", t.APIComplexity, perRequest(t.APIComplexity, t.APIRequests))
	}},
	{"API duration", func(t signalsTenant) float64 { return float64(t.APIDurationMS) }, func(t signalsTenant) string {
		return fmt.Sprintf("%.1f s total, %.0f ms per request", float64(t.APIDurationMS)/1000, perRequest(t.APIDurationMS, t.APIRequests))
	}},
	{"API error ratio (100+ requests)", func(t signalsTenant) float64 {
		if t.APIRequests < signalsErrorRatioMinRequests {
			return 0
		}
		return float64(t.APIErrors) / float64(t.APIRequests)
	}, func(t signalsTenant) string {
		return fmt.Sprintf("%.0f%% of %d", 100*float64(t.APIErrors)/float64(t.APIRequests), t.APIRequests)
	}},
	{"API NotFound and Forbidden errors", func(t signalsTenant) float64 { return float64(t.APINotFound + t.APIForbidden) }, func(t signalsTenant) string {
		return fmt.Sprintf("not_found=%d forbidden=%d invalid_argument=%d unauthenticated=%d over %d requests",
			t.APINotFound, t.APIForbidden, t.APIInvalidArgument, t.APIUnauthenticated, t.APIRequests)
	}},
	{"failed DVR recordings", func(t signalsTenant) float64 { return float64(t.DVRFailures) }, func(t signalsTenant) string {
		return fmt.Sprintf("%d", t.DVRFailures)
	}},
	{"ingest sessions closed without a final end", func(t signalsTenant) float64 { return float64(t.AnomalousIngestSessions) }, func(t signalsTenant) string {
		return fmt.Sprintf("%d", t.AnomalousIngestSessions)
	}},
}

func perRequest(total, requests uint64) float64 {
	if requests == 0 {
		return 0
	}
	return float64(total) / float64(requests)
}

// topSignalsTenants returns up to n tenants with a non-zero value, highest first.
func topSignalsTenants(tenants []signalsTenant, metric signalsMetric, n int) []signalsTenant {
	var out []signalsTenant
	for _, t := range tenants {
		if metric.Value(t) > 0 {
			out = append(out, t)
		}
	}
	slices.SortStableFunc(out, func(a, b signalsTenant) int {
		switch va, vb := metric.Value(a), metric.Value(b); {
		case va > vb:
			return -1
		case va < vb:
			return 1
		}
		return strings.Compare(a.TenantID, b.TenantID)
	})
	if len(out) > n {
		out = out[:n]
	}
	return out
}

func signalsTruncatedNote(w io.Writer, shown, total int) {
	if total > shown {
		_, _ = fmt.Fprintf(w, "  ... %d more (see --output json)\n", total-shown)
	}
}

func signalsTenantLabel(id, name string) string {
	if name == "" {
		return id
	}
	return fmt.Sprintf("%s (%s)", id, name)
}

func writePlatformSignalsText(w io.Writer, r *platformSignalsReport, opts platformSignalsOptions) {
	ux.Heading(w, "Platform signals")
	_, _ = fmt.Fprintf(w, "  window %s to %s\n", r.Since, r.Until)

	s := r.Signups
	_, _ = fmt.Fprintf(w, "\nSignups in window (%d)\n", len(s.Tenants))
	for _, h := range s.PerHour {
		_, _ = fmt.Fprintf(w, "  %s total=%d email=%d wallet=%d unknown=%d\n", h.Hour, h.total(), h.Email, h.Wallet, h.Unknown)
	}
	for i, t := range s.Tenants {
		if i == signalsTextList {
			signalsTruncatedNote(w, i, len(s.Tenants))
			break
		}
		_, _ = fmt.Fprintf(w, "  %s created=%s signup=%s users=%d verified=%t active=%t signup_address=%s first_ingest=%s starts=%d sources=%s countries=%s\n",
			signalsTenantLabel(t.TenantID, t.Name), t.CreatedAt, t.SignupMethod, t.Users, t.Verified, t.Active, dashIfEmpty(t.SignupIPBucket),
			dashIfEmpty(t.FirstIngestAt), t.IngestStarts, dashIfEmpty(strings.Join(t.IngestAddresses, ",")), dashIfEmpty(strings.Join(t.IngestCountries, ",")))
	}
	if s.ActivityTruncated {
		_, _ = fmt.Fprintf(w, "  signup address and ingest read for the first %d new tenants only\n", signalsSignupTenantLimit)
	}
	_, _ = fmt.Fprintf(w, "\nValues new tenants share (%d)\n", len(s.Clusters))
	for i, c := range s.Clusters {
		if i == signalsTextList {
			signalsTruncatedNote(w, i, len(s.Clusters))
			break
		}
		_, _ = fmt.Fprintf(w, "  %s %s tenants=%d: %s\n", c.Kind, c.Value, len(c.Tenants), strings.Join(c.Tenants, ", "))
	}

	top := opts.Top
	if top <= 0 {
		top = 10
	}
	_, _ = fmt.Fprintf(w, "\nTenants with activity in window (%d", len(r.Tenants))
	if r.TenantsTruncated {
		_, _ = fmt.Fprint(w, ", truncated")
	}
	_, _ = fmt.Fprintln(w, ")")
	for _, metric := range signalsMetrics {
		ranked := topSignalsTenants(r.Tenants, metric, top)
		if len(ranked) == 0 {
			continue
		}
		_, _ = fmt.Fprintf(w, "  Top by %s\n", metric.Name)
		for _, t := range ranked {
			created := ""
			if t.CreatedAt != "" {
				created = " created=" + t.CreatedAt
			}
			_, _ = fmt.Fprintf(w, "    %s %s%s\n", signalsTenantLabel(t.TenantID, t.Name), metric.Format(t), created)
		}
	}

	_, _ = fmt.Fprintf(w, "\nPublisher addresses shared by tenants (%d", len(r.SharedPublishers))
	if r.SharedPublishersTruncated {
		_, _ = fmt.Fprint(w, ", truncated")
	}
	_, _ = fmt.Fprintln(w, ")")
	for i, p := range r.SharedPublishers {
		if i == signalsTextList {
			signalsTruncatedNote(w, i, len(r.SharedPublishers))
			break
		}
		_, _ = fmt.Fprintf(w, "  %s tenants=%d starts=%d countries=%s: %s\n", p.SourceAddress, p.TenantCount, p.Starts, dashIfEmpty(strings.Join(p.Countries, ",")), strings.Join(p.Tenants, ", "))
	}

	kinds := map[string]int{}
	for _, e := range r.Endpoints {
		scheme := e.Scheme
		if e.Unreadable != "" {
			scheme = "(" + e.Unreadable + ")"
		}
		kinds[e.Kind+" "+dashIfEmpty(scheme)]++
	}
	_, _ = fmt.Fprintf(w, "\nTenant endpoints, scheme and host only (%d; rules with --check, every endpoint in --output json)\n", len(r.Endpoints))
	for _, k := range inspectSortedKeys(kinds) {
		_, _ = fmt.Fprintf(w, "  %s x%d\n", k, kinds[k])
	}
	if len(r.EndpointsTruncated) > 0 {
		_, _ = fmt.Fprintf(w, "  truncated for tenants: %s\n", strings.Join(r.EndpointsTruncated, ", "))
	}

	since, sinceErr := time.Parse(time.RFC3339, r.Since)
	inWindow := func(at string) bool {
		t, err := time.Parse(time.RFC3339, at)
		return sinceErr == nil && err == nil && !t.Before(since)
	}
	var enrolled []signalsNode
	for _, n := range r.Nodes {
		if inWindow(n.CreatedAt) {
			enrolled = append(enrolled, n)
		}
	}
	_, _ = fmt.Fprintf(w, "\nNodes created in window (%d of %d)\n", len(enrolled), len(r.Nodes))
	for _, n := range enrolled {
		_, _ = fmt.Fprintf(w, "  %s cluster=%s type=%s origin=%s owner=%s address=%s created=%s last_heartbeat=%s\n", n.NodeID, n.ClusterID, n.NodeType,
			dashIfEmpty(n.EnrollmentOrigin), dashIfEmpty(n.OwnerTenantID), dashIfEmpty(n.ExternalIP), n.CreatedAt, dashIfEmpty(n.LastHeartbeat))
	}
	var bound []signalsFingerprint
	for _, f := range r.Fingerprints {
		if inWindow(f.FirstSeen) || f.MachineDuplicates > 1 || f.MacsDuplicates > 1 {
			bound = append(bound, f)
		}
	}
	_, _ = fmt.Fprintf(w, "\nFingerprint bindings first seen in window or shared (%d of %d)\n", len(bound), len(r.Fingerprints))
	for _, f := range bound {
		_, _ = fmt.Fprintf(w, "  node=%s binding=%s tenant=%s cluster=%s machine=%s macs=%s identity_key=%t first_seen=%s last_seen=%s\n",
			f.NodeID, f.FingerprintID, f.TenantID, dashIfEmpty(f.ClusterID), fingerprintHashLabel(f.MachineHash, f.MachineDuplicates),
			fingerprintHashLabel(f.MacsHash, f.MacsDuplicates), f.HasIdentityKey, dashIfEmpty(f.FirstSeen), dashIfEmpty(f.LastSeen))
	}

	_, _ = fmt.Fprintf(w, "\nRejected sign-ins to existing accounts by address prefix (%d", len(r.AuthFailures))
	if r.AuthFailuresTruncated {
		_, _ = fmt.Fprint(w, ", truncated")
	}
	_, _ = fmt.Fprintln(w, ")")
	for i, f := range r.AuthFailures {
		if i == signalsTextList {
			signalsTruncatedNote(w, i, len(r.AuthFailures))
			break
		}
		_, _ = fmt.Fprintf(w, "  %s failures=%d accounts=%d tenants=%d reasons=%s last=%s\n", dashIfEmpty(f.IPBucket), f.Failures, f.Accounts, f.Tenants,
			dashIfEmpty(strings.Join(f.Reasons, ",")), dashIfEmpty(f.LastAt))
	}

	_, _ = fmt.Fprintf(w, "\nAPI calls Bridge rejected by address prefix, route and reason (%d", len(r.APIAuthFailures))
	if r.APIAuthFailuresTruncated {
		_, _ = fmt.Fprint(w, ", truncated")
	}
	_, _ = fmt.Fprintln(w, ")")
	for i, b := range r.APIAuthFailures {
		if i == signalsTextList {
			signalsTruncatedNote(w, i, len(r.APIAuthFailures))
			break
		}
		_, _ = fmt.Fprintf(w, "  %s route=%s reason=%s failures=%d first=%s last=%s\n", dashIfEmpty(b.IPPrefix), dashIfEmpty(b.Surface), dashIfEmpty(b.Reason),
			b.Failures, dashIfEmpty(b.FirstAt), dashIfEmpty(b.LastAt))
	}

	_, _ = fmt.Fprintf(w, "\nPublishes Foghorn refused by address prefix, protocol and reason (%d", len(r.IngestRefusals))
	if r.IngestRefusalsTruncated {
		_, _ = fmt.Fprint(w, ", truncated")
	}
	_, _ = fmt.Fprintln(w, ")")
	for i, b := range r.IngestRefusals {
		if i == signalsTextList {
			signalsTruncatedNote(w, i, len(r.IngestRefusals))
			break
		}
		_, _ = fmt.Fprintf(w, "  %s protocol=%s reason=%s refusals=%d tenants=%s first=%s last=%s\n", dashIfEmpty(b.IPPrefix), dashIfEmpty(b.Protocol),
			dashIfEmpty(b.Reason), b.Refusals, dashIfEmpty(strings.Join(b.Tenants, ",")), dashIfEmpty(b.FirstAt), dashIfEmpty(b.LastAt))
	}

	if d := r.Diff; d != nil {
		_, _ = fmt.Fprintf(w, "\nChanges since %s\n", d.PreviousCollectedAt)
		for _, section := range []struct {
			name string
			keys []string
		}{
			{"new endpoints", d.NewEndpoints}, {"gone endpoints", d.GoneEndpoints}, {"new nodes", d.NewNodes},
			{"gone nodes", d.GoneNodes}, {"new fingerprint bindings", d.NewFingerprints}, {"gone fingerprint bindings", d.GoneFingerprints},
		} {
			_, _ = fmt.Fprintf(w, "  %s: %d\n", section.name, len(section.keys))
			for i, key := range section.keys {
				if i == signalsTextList {
					_, _ = fmt.Fprintf(w, "    ... %d more (see --output json)\n", len(section.keys)-i)
					break
				}
				_, _ = fmt.Fprintf(w, "    %s\n", key)
			}
		}
	}

	if opts.Check {
		_, _ = fmt.Fprintf(w, "\nFindings (%d)\n", len(r.Findings))
		if len(r.Findings) == 0 {
			_, _ = fmt.Fprintln(w, "  none")
		}
		for _, f := range r.Findings {
			_, _ = fmt.Fprintf(w, "  [%s] %s: %s\n", f.Rule, f.Subject, f.Detail)
		}
	}
	if opts.WritePath != "" {
		_, _ = fmt.Fprintf(w, "\nSnapshot written to %s\n", opts.WritePath)
	}
	if len(r.Errors) > 0 {
		_, _ = fmt.Fprintf(w, "\nIncomplete reads (%d)\n", len(r.Errors))
		for _, e := range r.Errors {
			_, _ = fmt.Fprintf(w, "  %s\n", e)
		}
	}
}
