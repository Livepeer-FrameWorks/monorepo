package livepeernetwork

import (
	"encoding/json"
	"strconv"
	"time"

	"frameworks/api_gateway/graph/model"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients/networkobserver"
	obs "github.com/Livepeer-FrameWorks/monorepo/pkg/networkobservation"
)

// publicProjection is the anonymous view: observers by anonymous id without
// delivery health, endpoints without checks or prober assignments, and
// observations without their observer or correlation record. The model
// types have no field for any of them.
func publicProjection(r *raw) *model.LivepeerNetwork {
	return &model.LivepeerNetwork{
		Inventory:     inventory(r.inventory),
		History:       history(r.history),
		HistoryStatus: r.historyStatus,
	}
}

func diagnosticsProjection(r *raw) *model.LivepeerNetworkDiagnostics {
	out := &model.LivepeerNetworkDiagnostics{
		Network:      publicProjection(r),
		Endpoints:    make([]*model.LivepeerEndpointDiagnostics, 0, len(r.inventory.Endpoints)),
		Observers:    make([]*model.LivepeerObserverDiagnostics, 0, len(r.inventory.Observers)),
		Observations: make([]*model.LivepeerObservationDiagnostics, 0, len(r.history.Observations)),
	}
	for _, e := range r.inventory.Endpoints {
		d := &model.LivepeerEndpointDiagnostics{ID: e.ID, AssignedObservers: nonNil(e.AssignedObservers), Checks: make([]*model.LivepeerCheck, 0, len(e.Checks))}
		for _, c := range e.Checks {
			d.Checks = append(d.Checks, &model.LivepeerCheck{ObserverID: c.ObserverID, ObservedAt: c.ObservedAt, Success: c.Success, Qualifying: c.Qualifying,
				ActualIP: optional(c.ActualIP), LatencyMs: int(c.LatencyMS), FailureKind: optional(c.FailureKind)})
		}
		out.Endpoints = append(out.Endpoints, d)
	}
	for _, o := range r.inventory.Observers {
		d := &model.LivepeerObserverDiagnostics{ID: o.ID}
		if h := o.Delivery; h != nil {
			d.Delivery = &model.LivepeerObserverDelivery{QuarantinedRecords: float64(h.QuarantinedRecords), CapacityAvailable: h.CapacityAvailable, Sequence: float64(h.Sequence),
				LastUpload: optionalTime(h.LastUpload), OldestPending: optionalTime(h.OldestPending), PendingRecords: h.PendingRecords, DroppedRecords: float64(h.DroppedRecords),
				Assigned: float64(h.Assigned), Completed: float64(h.Completed), ClockSkewSeconds: h.ClockSkewSeconds}
		}
		out.Observers = append(out.Observers, d)
	}
	for i, m := range r.history.Observations {
		d := &model.LivepeerObservationDiagnostics{ObserverID: m.ObserverID}
		if i < len(r.history.Details) {
			var details any
			if json.Unmarshal(r.history.Details[i], &details) == nil {
				if fields, ok := details.(map[string]any); !ok || len(fields) > 0 {
					d.Details = details
				}
			}
		}
		out.Observations = append(out.Observations, d)
	}
	return out
}

func inventory(in *networkobserver.Inventory) *model.LivepeerNetworkInventory {
	out := &model.LivepeerNetworkInventory{GeneratedAt: in.GeneratedAt, Provider: in.Provider, Network: in.Network, Environment: in.Environment,
		Resources: make([]*model.LivepeerResource, 0, len(in.Resources)),
		Endpoints: make([]*model.LivepeerEndpoint, 0, len(in.Endpoints)),
		Observers: make([]*model.LivepeerObserver, 0, len(in.Observers))}
	for _, r := range in.Resources {
		out.Resources = append(out.Resources, resource(r))
	}
	for _, e := range in.Endpoints {
		out.Endpoints = append(out.Endpoints, &model.LivepeerEndpoint{ID: e.ID, Resource: resource(e.Resource), IP: optional(e.IP), Authority: e.Authority,
			Location: location(e.Location), FirstSeen: e.FirstSeen, DNSSeen: e.DNSSeen, LastCheck: optionalTime(e.LastCheck), LastSuccess: optionalTime(e.LastSuccess), NextCheck: optionalTime(e.NextCheck),
			FailureStreak: int(e.FailureStreak), CadenceSeconds: int(e.CadenceSeconds), Status: e.Status, Referenced: e.Referenced, Price: quote(e.Price),
			Capabilities: nonNil(e.Capabilities), Hardware: optional(e.Hardware)})
	}
	for _, o := range in.Observers {
		observer := &model.LivepeerObserver{ID: o.ID, Kind: optional(o.Kind), Region: o.Region, Location: location(o.Location), LastSeen: optionalTime(o.LastSeen),
			CollectionStatus: optional(o.CollectionStatus), LocationUpdatedAt: optionalTime(o.LocationUpdatedAt)}
		out.Observers = append(out.Observers, observer)
	}
	return out
}

func resource(r obs.Resource) *model.LivepeerResource {
	out := &model.LivepeerResource{ID: r.ID, URI: r.URI, Active: r.Active, CatalogSource: optional(r.CatalogSource), CatalogSeen: r.CatalogSeen}
	if e := r.Economics; e != nil {
		out.Economics = &model.LivepeerEconomics{TotalStake: e.TotalStake, RewardCutPpm: int(e.RewardCutPPM), FeeSharePpm: int(e.FeeSharePPM),
			LastRewardRound: float64(e.LastRewardRound), CurrentRound: float64(e.CurrentRound), Block: float64(e.Block)}
	}
	return out
}

func location(l obs.Location) *model.LivepeerLocation {
	return &model.LivepeerLocation{Latitude: l.Latitude, Longitude: l.Longitude, Known: l.Known, Source: l.Source, Country: optional(l.Country), City: optional(l.City)}
}

func quote(q *obs.Quote) *model.LivepeerPriceQuote {
	if q == nil {
		return nil
	}
	return &model.LivepeerPriceQuote{Numerator: q.Numerator, Denominator: q.Denominator, Currency: q.Currency, Unit: q.Unit, Capability: optional(q.Capability), ObservedAt: q.ObservedAt}
}

func amount(a *obs.Amount) *model.LivepeerAmount {
	if a == nil {
		return nil
	}
	return &model.LivepeerAmount{Numerator: a.Numerator, Denominator: a.Denominator, Currency: a.Currency, Unit: a.Unit}
}

func history(h obs.History) *model.LivepeerNetworkHistory {
	out := &model.LivepeerNetworkHistory{GeneratedAt: h.GeneratedAt, Start: h.Start, End: h.End, IntervalSeconds: h.IntervalSeconds, RolledUp: h.RolledUp, Truncated: h.Truncated,
		Cohorts: cohorts(h.Cohorts), Summaries: windowCohorts(h.Summaries, h.Start), ResourceSummaries: windowCohorts(h.ResourceSummaries, h.Start),
		Observations: make([]*model.LivepeerObservation, 0, len(h.Observations))}
	for _, m := range h.Observations {
		o := &model.LivepeerObservation{EventID: m.EventID, Timestamp: m.Timestamp, Region: m.Region, ProducerKind: m.ProducerKind, Kind: m.Kind, ResourceID: m.ResourceID,
			URI: m.URI, IP: m.IP, Workload: m.Workload, ProfileKey: m.ProfileKey, Success: m.Success, Qualifying: m.Qualifying,
			FailureKind: optional(m.FailureKind), Disposition: optional(m.Disposition), LatencyMs: int(m.LatencyMS), SourceDurationMs: int(m.SourceDurationMS),
			ResponseHeadersMs: int(m.ResponseHeadersMS), ResponseBodyMs: int(m.ResponseBodyMS), Attempts: int(m.Attempts), FallbackCount: int(m.FallbackCount),
			DeadlineExceeded: m.DeadlineExceeded, CadenceSeconds: int(m.CadenceSeconds), Price: quote(m.Price)}
		if w := m.Work; w != nil {
			o.Work = &model.LivepeerWorkFact{Version: int(w.Version), RequestDispatched: w.RequestDispatched, ReturnedPixelsKnown: w.ReturnedPixelsKnown,
				ReturnedPixels: decimal(w.ReturnedPixels), AcceptedPixels: decimal(w.AcceptedPixels), AcceptedRenditions: int(w.AcceptedRenditions),
				ServiceCharge: amount(w.ServiceCharge), TicketCreditSent: amount(w.TicketCreditSent), TicketsSent: decimal(w.TicketsSent)}
		}
		out.Observations = append(out.Observations, o)
	}
	if w := h.Work; w != nil {
		out.Work = &model.LivepeerWorkHistory{Scope: w.Scope, Start: w.Start, End: w.End, IntervalSeconds: w.IntervalSeconds, Truncated: w.Truncated,
			TicketCreditTruncated: w.TicketCreditTruncated, Summaries: make([]*model.LivepeerWorkSummary, 0, len(w.Summaries))}
		for _, s := range w.Summaries {
			out.Work.Summaries = append(out.Work.Summaries, &model.LivepeerWorkSummary{ResourceID: s.ResourceID, IP: s.IP, Region: s.Region, ProfileKey: s.ProfileKey,
				AccountedAttempts: float64(s.AccountedAttempts), UnaccountedSamples: float64(s.UnaccountedSamples), DispatchedAttempts: float64(s.DispatchedAttempts),
				DispatchedSourceMs: decimal(s.DispatchedSourceMS), ReturnedAttempts: float64(s.ReturnedAttempts), ReturnedPixels: decimal(s.ReturnedPixels),
				AcceptedSegments: float64(s.AcceptedSegments), AcceptedSourceMs: decimal(s.AcceptedSourceMS), AcceptedPixels: decimal(s.AcceptedPixels),
				AcceptedRenditionMs: decimal(s.AcceptedRenditionMS), ServiceChargeSamples: float64(s.ServiceChargeSamples), ServiceCharge: amount(s.ServiceCharge),
				TicketCreditSamples: float64(s.TicketCreditSamples), TicketCreditSent: amount(s.TicketCreditSent), TicketCreditIncomplete: s.TicketCreditIncomplete,
				TicketsSent: decimal(s.TicketsSent), DispatchedDurationSamples: float64(s.DispatchedDurationSamples), AcceptedDurationSamples: float64(s.AcceptedDurationSamples),
				AcceptedOutputSamples: float64(s.AcceptedOutputSamples)})
		}
	}
	return out
}

func cohorts(in []obs.Cohort) []*model.LivepeerCohort {
	out := make([]*model.LivepeerCohort, 0, len(in))
	for _, c := range in {
		out = append(out, &model.LivepeerCohort{Bucket: c.Bucket, Kind: c.Kind, ResourceID: c.ResourceID, IP: c.IP, Region: c.Region, Workload: c.Workload, ProfileKey: c.ProfileKey,
			Samples: float64(c.Samples), Successes: float64(c.Successes), Failures: float64(c.Failures), QualifiedSamples: float64(c.QualifiedSamples),
			P50Ms: c.P50MS, P95Ms: c.P95MS, P99Ms: c.P99MS, DurationSamples: float64(c.DurationSamples), P95DurationRatio: c.P95DurationRatio,
			Retries: float64(c.Retries), Fallbacks: float64(c.Fallbacks), DeadlineMisses: float64(c.DeadlineMisses), AllProfiles: c.AllProfiles})
	}
	return out
}

// windowCohorts projects whole-window totals, whose bucket is the window they
// cover: Periscope sends them without one, and LivepeerCohort.bucket is
// non-null, which gqlgen answers with an error for the zero time.
func windowCohorts(in []obs.Cohort, start time.Time) []*model.LivepeerCohort {
	out := cohorts(in)
	for _, c := range out {
		c.Bucket = start
	}
	return out
}

func decimal(v uint64) string { return strconv.FormatUint(v, 10) }

func optional(v string) *string {
	if v == "" {
		return nil
	}
	return &v
}

// optionalTime is nil for a fact the observer has not recorded yet; gqlgen
// answers a zero time with null, which a non-null field turns into an error.
func optionalTime(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

func nonNil(v []string) []string {
	if v == nil {
		return []string{}
	}
	return v
}
