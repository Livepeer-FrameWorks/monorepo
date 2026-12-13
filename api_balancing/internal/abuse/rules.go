// Package abuse flags live streams that look like piracy or illegal
// restreaming from Foghorn's live stream state, so an operator is paged while
// the stream is still on air rather than when a rights holder complains.
package abuse

import (
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	pkgabuse "github.com/Livepeer-FrameWorks/monorepo/pkg/abuse"
)

// Rule names, as they appear in the rules label of foghorn_abuse_stream_viewers.
const (
	// RuleYoungAccountAudience: a tenant younger than YoungAccountAge, or one
	// known to be unverified, has more than YoungAccountViewerLimit viewers on
	// one live stream.
	RuleYoungAccountAudience = "young_account_audience"
	// RuleRestreamHost: a pull source or push target host matches an IPTV
	// panel or relay pattern, or a blocklisted host.
	RuleRestreamHost = "restream_host"
	// RuleTitleKeywords: the stream title or name names a pay-TV channel,
	// league or betting term. Weak on its own.
	RuleTitleKeywords = "title_keywords"
	// RuleViewerSpike: a young or unverified tenant's stream gained
	// ViewerSpikeIncrease viewers within ViewerSpikeWindow.
	RuleViewerSpike = "viewer_spike"
)

// Severities exported on the severity label.
const (
	SeverityCritical = "critical"
	SeverityWarning  = "warning"
)

// The thresholds are product policy, not deployment settings.
const (
	YoungAccountAge         = 14 * 24 * time.Hour
	YoungAccountViewerLimit = 25
	ViewerSpikeWindow       = 10 * time.Minute
	ViewerSpikeIncrease     = 50
)

// Verification is a tenant's verification state. Unknown means no
// verification source answered; it never counts as unverified.
type Verification int

const (
	VerificationUnknown Verification = iota
	VerificationVerified
	VerificationUnverified
)

// Endpoint is one pull source, Mist source or push target host of a stream.
type Endpoint struct {
	Kind string
	Host string
}

// StreamInput is everything one evaluation of one stream reads.
type StreamInput struct {
	Viewers         int
	TenantCreatedAt time.Time // zero when unknown
	Verification    Verification
	Title           string
	StreamName      string
	Endpoints       []Endpoint
	// ViewerFloor is the lowest viewer count seen for the stream within
	// ViewerSpikeWindow before this pass, or -1 when the stream has no
	// earlier sample in the window.
	ViewerFloor int
}

// Finding is the result of evaluating one stream. Rules is sorted; an empty
// Rules means nothing matched.
type Finding struct {
	Rules    []string
	Severity string // empty when the matches alone do not alert
	Evidence string
}

// HostBlocked reports whether an operator blocklisted a host. A nil
// HostBlocked blocks nothing.
type HostBlocked func(host string) bool

// young reports whether the tenant is young or known unverified.
func (in StreamInput) young(now time.Time) bool {
	if in.Verification == VerificationUnverified {
		return true
	}
	return !in.TenantCreatedAt.IsZero() && now.Sub(in.TenantCreatedAt) < YoungAccountAge
}

// Evaluate applies every rule to one stream.
//
// Critical: a young account's audience together with a restream host or
// title keywords, or a young account's viewer spike. Warning: a young
// account's audience alone, or a restream host alone. Title keywords alone
// match but do not alert.
func Evaluate(in StreamInput, now time.Time, blocked HostBlocked) Finding {
	var f Finding
	var evidence []string
	young := in.young(now)

	audience := young && in.Viewers > YoungAccountViewerLimit
	if audience {
		f.Rules = append(f.Rules, RuleYoungAccountAudience)
	}

	var hosts []string
	for _, e := range in.Endpoints {
		host := strings.ToLower(strings.TrimSpace(e.Host))
		if host == "" {
			continue
		}
		if pattern := pkgabuse.MatchRestreamHost(host); pattern != "" || (blocked != nil && blocked(host)) {
			if !slices.Contains(hosts, host) {
				hosts = append(hosts, host)
			}
		}
	}
	restream := len(hosts) > 0
	if restream {
		f.Rules = append(f.Rules, RuleRestreamHost)
		slices.Sort(hosts)
		evidence = append(evidence, "hosts="+strings.Join(hosts, ","))
	}

	keywords := pkgabuse.MatchTitleKeywords(in.Title, in.StreamName)
	if len(keywords) > 0 {
		f.Rules = append(f.Rules, RuleTitleKeywords)
		evidence = append(evidence, "keywords="+strings.Join(keywords, ","))
	}

	spike := young && in.ViewerFloor >= 0 && in.Viewers-in.ViewerFloor >= ViewerSpikeIncrease
	if spike {
		f.Rules = append(f.Rules, RuleViewerSpike)
		evidence = append(evidence, "viewer_floor="+strconv.Itoa(in.ViewerFloor))
	}

	slices.Sort(f.Rules)
	switch {
	case spike, audience && (restream || len(keywords) > 0):
		f.Severity = SeverityCritical
	case audience, restream:
		f.Severity = SeverityWarning
	}
	f.Evidence = boundLabel(strings.Join(evidence, " "))
	return f
}

// maxEvidenceLabel bounds the evidence label value.
const maxEvidenceLabel = 160

func boundLabel(s string) string {
	if len(s) <= maxEvidenceLabel {
		return s
	}
	cut := maxEvidenceLabel
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}
