package grpc

import (
	"context"
	"fmt"
	"math/big"
	"sort"
	"time"

	"frameworks/api_analytics_query/internal/database/periscopequerydb"
	obs "github.com/Livepeer-FrameWorks/monorepo/pkg/networkobservation"
)

func (s *PeriscopeServer) networkWork(ctx context.Context, w networkWindow, rolled bool) (*obs.WorkHistory, error) {
	work := &obs.WorkHistory{Scope: "frameworks-gateways", Start: w.start, End: w.end, Summaries: []obs.WorkSummary{}}
	var source networkSource
	if rolled {
		work.IntervalSeconds = 3600
		// Retained totals use only whole hours contained in the requested range.
		work.Start = ceilTo(w.start, 3600)
		work.End = w.end.Truncate(time.Hour)
		w.start, w.end = work.Start, work.End
		source = workRollupTable.retainedSource(w)
	} else {
		var err error
		if source, err = s.source(ctx, workRollupTable, w, 3600, 300); err != nil {
			return nil, err
		}
	}
	// Denominators remain separate until exact rational addition in Go; no rate or amount is rounded.
	query := fmt.Sprintf(`SELECT resource_id,resolved_ip,gateway_region,profile_key,service_charge_denominator,
 sum(m_accounted_attempts),sum(m_unaccounted_samples),sum(m_dispatched_attempts),sum(m_dispatched_source_ms),
 sum(m_returned_attempts),sum(m_returned_pixels),sum(m_accepted_segments),sum(m_accepted_source_ms),sum(m_accepted_pixels),sum(m_accepted_rendition_ms),
 sum(m_service_charge_samples),toString(sum(m_service_charge_numerator)),sum(m_ticket_credit_samples),sum(m_tickets_sent),
 sum(m_dispatched_duration_samples),sum(m_accepted_duration_samples),sum(m_accepted_output_samples)
 FROM (%s)
 GROUP BY resource_id,resolved_ip,gateway_region,profile_key,service_charge_denominator
 ORDER BY resource_id,resolved_ip,gateway_region,profile_key LIMIT 10001`, source.sql)
	queryArgs := source.args
	rows, err := periscopequerydb.Query(ctx, s.clickhouse, query, queryArgs...)
	if err != nil {
		return nil, wrapClickhouseError(err, "network work unavailable")
	}
	defer rows.Close()
	type key struct{ resource, ip, region, profile string }
	summaries := map[key]*obs.WorkSummary{}
	charges, credits := map[key]*big.Rat{}, map[key]*big.Rat{}
	count := 0
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var c obs.WorkSummary
		var chargeDenominator, chargeNumerator string
		if err := rows.Scan(&c.ResourceID, &c.IP, &c.Region, &c.ProfileKey, &chargeDenominator,
			&c.AccountedAttempts, &c.UnaccountedSamples, &c.DispatchedAttempts, &c.DispatchedSourceMS, &c.ReturnedAttempts, &c.ReturnedPixels,
			&c.AcceptedSegments, &c.AcceptedSourceMS, &c.AcceptedPixels, &c.AcceptedRenditionMS,
			&c.ServiceChargeSamples, &chargeNumerator, &c.TicketCreditSamples, &c.TicketsSent,
			&c.DispatchedDurationSamples, &c.AcceptedDurationSamples, &c.AcceptedOutputSamples); err != nil {
			return nil, wrapClickhouseError(err, "network work scan failed")
		}
		count++
		if count > 10000 {
			work.Truncated = true
			work.Summaries = []obs.WorkSummary{}
			return work, nil
		}
		k := key{c.ResourceID, c.IP, c.Region, c.ProfileKey}
		if summaries[k] == nil {
			summaries[k] = &obs.WorkSummary{ResourceID: c.ResourceID, IP: c.IP, Region: c.Region, ProfileKey: c.ProfileKey}
			charges[k] = new(big.Rat)
			credits[k] = new(big.Rat)
		}
		total := summaries[k]
		total.AccountedAttempts += c.AccountedAttempts
		total.UnaccountedSamples += c.UnaccountedSamples
		total.DispatchedAttempts += c.DispatchedAttempts
		total.DispatchedSourceMS += c.DispatchedSourceMS
		total.ReturnedAttempts += c.ReturnedAttempts
		total.ReturnedPixels += c.ReturnedPixels
		total.AcceptedSegments += c.AcceptedSegments
		total.AcceptedSourceMS += c.AcceptedSourceMS
		total.AcceptedPixels += c.AcceptedPixels
		total.AcceptedRenditionMS += c.AcceptedRenditionMS
		total.ServiceChargeSamples += c.ServiceChargeSamples
		total.TicketCreditSamples += c.TicketCreditSamples
		total.TicketsSent += c.TicketsSent
		total.DispatchedDurationSamples += c.DispatchedDurationSamples
		total.AcceptedDurationSamples += c.AcceptedDurationSamples
		total.AcceptedOutputSamples += c.AcceptedOutputSamples
		value, ok := new(big.Rat).SetString(chargeNumerator + "/" + chargeDenominator)
		if !ok || value.Sign() < 0 {
			return nil, fmt.Errorf("invalid retained accounting amount")
		}
		charges[k].Add(charges[k], value)
	}
	if err := rows.Err(); err != nil {
		return nil, wrapClickhouseError(err, "network work query failed")
	}
	if err := rows.Close(); err != nil {
		return nil, wrapClickhouseError(err, "network work close failed")
	}
	// Ticket values vary independently of work cohorts. Bound their exact projection separately.
	if len(summaries) > 0 {
		creditQuery := fmt.Sprintf(`SELECT resource_id,resolved_ip,gateway_region,profile_key,ticket_credit_denominator,ticket_credit_numerator,sum(m_ticket_credit_samples)
 FROM (%s) WHERE m_ticket_credit_samples>0 AND ticket_credit_numerator!='0'
 GROUP BY resource_id,resolved_ip,gateway_region,profile_key,ticket_credit_denominator,ticket_credit_numerator
 ORDER BY resource_id,resolved_ip,gateway_region,profile_key LIMIT 10001`, source.sql)
		creditRows, err := periscopequerydb.Query(ctx, s.clickhouse, creditQuery, queryArgs...)
		if err != nil {
			return nil, wrapClickhouseError(err, "network ticket credit unavailable")
		}
		defer creditRows.Close()
		count = 0
		for creditRows.Next() {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			var k key
			var numerator, denominator string
			var samples uint64
			if err := creditRows.Scan(&k.resource, &k.ip, &k.region, &k.profile, &denominator, &numerator, &samples); err != nil {
				return nil, wrapClickhouseError(err, "network ticket credit scan failed")
			}
			count++
			if count > 10000 {
				work.TicketCreditTruncated = true
				break
			}
			value, ok := new(big.Rat).SetString(numerator + "/" + denominator)
			if !ok || value.Sign() < 0 {
				return nil, fmt.Errorf("invalid retained ticket credit")
			}
			if credits[k] != nil {
				value.Mul(value, new(big.Rat).SetInt(new(big.Int).SetUint64(samples)))
				credits[k].Add(credits[k], value)
			}
		}
		if err := creditRows.Err(); err != nil {
			return nil, wrapClickhouseError(err, "network ticket credit query failed")
		}
	}
	for k, total := range summaries {
		if total.ServiceChargeSamples > 0 {
			total.ServiceCharge = obs.AmountFromRat(charges[k])
		}
		if total.TicketCreditSamples > 0 {
			total.TicketCreditIncomplete = work.TicketCreditTruncated
			if !total.TicketCreditIncomplete {
				total.TicketCreditSent = obs.AmountFromRat(credits[k])
			}
		}
		work.Summaries = append(work.Summaries, *total)
	}
	sort.Slice(work.Summaries, func(i, j int) bool {
		a, b := work.Summaries[i], work.Summaries[j]
		return a.ResourceID+"|"+a.IP+"|"+a.Region+"|"+a.ProfileKey < b.ResourceID+"|"+b.IP+"|"+b.Region+"|"+b.ProfileKey
	})
	return work, nil
}
