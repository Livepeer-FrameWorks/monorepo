package state

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	goredis "github.com/redis/go-redis/v9"
)

// viewerAdmissionRetention bounds how long a USER_NEW admission vouches for the
// session's later usage reports. It matches the capacity correlation retention,
// which already outlives any viewer session and Helmsman's durable USER_END retry.
const viewerAdmissionRetention = tenantViewerCorrelationRetention

// RecordViewerAdmission remembers that USER_NEW admitted this Mist session on
// this node for the tenant. The record lets the session's own usage reports be
// attributed to the tenant after the node's cluster loses access mid-session,
// without letting the node vouch for sessions it was never admitted for. Every
// admitted viewer is recorded, capped tenant or not. Redis is authoritative
// under HA so a reconnect to another Foghorn replica keeps the record.
func (m *TenantCapacityManager) RecordViewerAdmission(ctx context.Context, tenantID, nodeID, sessionID string) error {
	tenantID, nodeID, sessionID = strings.TrimSpace(tenantID), strings.TrimSpace(nodeID), strings.TrimSpace(sessionID)
	if tenantID == "" || nodeID == "" || sessionID == "" {
		return nil
	}
	field := viewerSessionField(nodeID, sessionID)
	now := m.now()
	retainTill := now.Add(viewerAdmissionRetention)
	m.mu.Lock()
	if m.admissions == nil {
		m.admissions = make(map[string]map[string]time.Time)
	}
	m.pruneAdmissionsLocked(now)
	set := m.admissions[tenantID]
	if set == nil {
		set = make(map[string]time.Time)
		m.admissions[tenantID] = set
	}
	set[field] = retainTill
	r := m.redis
	m.mu.Unlock()
	if r == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
	defer cancel()
	key := m.key("viewer_admissions", tenantID)
	_, err := r.TxPipelined(ctx, func(pipe goredis.Pipeliner) error {
		pipe.ZRemRangeByScore(ctx, key, "-inf", strconv.FormatInt(now.UnixMilli(), 10))
		pipe.ZAdd(ctx, key, goredis.Z{Score: float64(retainTill.UnixMilli()), Member: field})
		pipe.PExpire(ctx, key, viewerAdmissionRetention+time.Minute)
		return nil
	})
	if err != nil {
		return fmt.Errorf("record viewer admission: %w", err)
	}
	return nil
}

// ViewerAdmitted reports whether USER_NEW admitted this Mist session on this
// node for the tenant within the retention window. An error means the record
// could not be read, which is not an answer.
func (m *TenantCapacityManager) ViewerAdmitted(ctx context.Context, tenantID, nodeID, sessionID string) (bool, error) {
	tenantID, nodeID, sessionID = strings.TrimSpace(tenantID), strings.TrimSpace(nodeID), strings.TrimSpace(sessionID)
	if tenantID == "" || nodeID == "" || sessionID == "" {
		return false, nil
	}
	field := viewerSessionField(nodeID, sessionID)
	now := m.now()
	m.mu.RLock()
	until, local := m.admissions[tenantID][field]
	r := m.redis
	m.mu.RUnlock()
	if local && until.After(now) {
		return true, nil
	}
	if r == nil {
		return false, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
	defer cancel()
	score, err := r.ZScore(ctx, m.key("viewer_admissions", tenantID), field).Result()
	if errors.Is(err, goredis.Nil) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read viewer admission: %w", err)
	}
	return int64(score) > now.UnixMilli(), nil
}

func (m *TenantCapacityManager) pruneAdmissionsLocked(now time.Time) {
	if !m.lastAdmissionPrune.IsZero() && now.Sub(m.lastAdmissionPrune) < tenantViewerLocalPruneInterval {
		return
	}
	m.lastAdmissionPrune = now
	for tenantID, set := range m.admissions {
		for field, until := range set {
			if !until.After(now) {
				delete(set, field)
			}
		}
		if len(set) == 0 {
			delete(m.admissions, tenantID)
		}
	}
}
