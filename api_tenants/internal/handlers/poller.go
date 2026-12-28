package handlers

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math/rand"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"frameworks/api_tenants/internal/database/quartermasterdb"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/dns"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/electedjob"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	fwserver "github.com/Livepeer-FrameWorks/monorepo/pkg/server"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/servicedefs"

	"github.com/prometheus/client_golang/prometheus"
	"golang.org/x/sync/singleflight"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"
)

var pollerInFlight int32

// healthRefreshAfterSeconds is how old an unchanged verdict's
// last_health_check may grow before it is rewritten. StartHealthPoller sets it
// from the DNS stale bound; until then every verdict is written.
var healthRefreshAfterSeconds atomic.Int32

// HealthPollerConfig configures StartHealthPoller. Every value except TLS is
// read once when the poller starts.
type HealthPollerConfig struct {
	// PollIntervalSeconds must be positive.
	PollIntervalSeconds int
	TimeoutMS           int
	// MaxConcurrency and BatchSize fall back to 8 and 200 when not positive.
	MaxConcurrency int
	BatchSize      int
	// MinAgeSeconds is how old a health result must be before the instance is
	// polled again. Negative uses the poll interval.
	MinAgeSeconds int
	// HealthStaleSeconds is the age after which DNS stops publishing an
	// instance whose last health check has not been refreshed
	// (NAVIGATOR_DNS_HEALTH_STALE_SECONDS). An unchanged verdict is rewritten
	// only as often as this bound requires; non-positive writes every verdict.
	HealthStaleSeconds int

	GRPCWatch bool
	// WatchRefreshSeconds must be positive when GRPCWatch is set.
	WatchRefreshSeconds int
	WatchBackoffSeconds int
	WatchDialTimeoutMS  int

	// Jobs records the poller election and each finished round in the
	// elected-job store. Nil records nothing.
	Jobs *electedjob.Reporter

	// Metrics counts the rounds the poller suppressed. Nil counts nothing.
	Metrics *HealthPollerMetrics

	// TLS returns the TLS settings for a gRPC health probe or watch of the
	// given service type. It is called for every dial, so a configuration
	// reload applies to dials made afterwards. Nil dials with no TLS overrides.
	TLS func(serviceID string) HealthWatchTLS
}

// HealthPollerMetrics counts the poll rounds that looked like the poller was
// cut off from the network. Nil fields count nothing.
type HealthPollerMetrics struct {
	// SuppressedRounds counts rounds that held unhealthy verdicts back.
	SuppressedRounds prometheus.Counter
	// HeldVerdicts counts the instances those rounds kept healthy.
	HeldVerdicts prometheus.Counter
}

func (m *HealthPollerMetrics) recordSuppressed(round pollRound) {
	if m == nil {
		return
	}
	if m.SuppressedRounds != nil {
		m.SuppressedRounds.Inc()
	}
	if m.HeldVerdicts != nil {
		m.HeldVerdicts.Add(float64(round.held))
	}
}

// HealthWatchTLS is the TLS material for one gRPC health probe or watch dial.
type HealthWatchTLS struct {
	CAPath string
	// ServerName overrides the certificate authority name. Empty falls back to
	// <serviceID>.internal when CAPath is set.
	ServerName    string
	AllowInsecure bool
}

// StartHealthPoller runs, in workers, the poller that probes HTTP/gRPC health endpoints for all registered service
// instances and updates their health status in the database.
func StartHealthPoller(workers *fwserver.Workers, cfg HealthPollerConfig) {
	interval := time.Duration(cfg.PollIntervalSeconds) * time.Second
	timeout := time.Duration(cfg.TimeoutMS) * time.Millisecond
	maxConc := cfg.MaxConcurrency
	if maxConc <= 0 {
		maxConc = 8
	}
	batchSize := cfg.BatchSize
	if batchSize <= 0 {
		batchSize = 200
	}
	minAgeSeconds := cfg.MinAgeSeconds
	if minAgeSeconds < 0 {
		minAgeSeconds = int(interval.Seconds())
	}

	client := newHealthProbeClient(timeout)
	sem := make(chan struct{}, maxConc)
	minAge := time.Duration(minAgeSeconds) * time.Second
	// An instance is probed again once minAge has passed and the next round
	// starts, at most interval + 25% jitter later.
	probeGap := minAge + interval + interval/4
	healthRefreshAfterSeconds.Store(quartermasterdb.HealthRefreshAfterSeconds(cfg.HealthStaleSeconds, probeGap))
	schedule := newProbeSchedule()

	tls := cfg.TLS
	if tls == nil {
		tls = func(string) HealthWatchTLS { return HealthWatchTLS{} }
	}
	currentHealthProbe.Store(&healthProbe{client: client, tls: tls})

	// Every Quartermaster replica starts the poller; only the elected one
	// probes and watches. Two probers that see the network differently would
	// overwrite each other's verdicts, and each flip wakes a Navigator DNS sync.
	leader := &pollerLeadership{lock: database.NewSessionLeader(dbFor(backgroundContext()), "quartermaster-health-poller")}

	if cfg.GRPCWatch {
		watchRefresh := time.Duration(cfg.WatchRefreshSeconds) * time.Second
		watchBackoff := time.Duration(cfg.WatchBackoffSeconds) * time.Second
		watchDialTimeout := time.Duration(cfg.WatchDialTimeoutMS) * time.Millisecond
		workers.Go(func(ctx context.Context) {
			runGrpcHealthWatchers(ctx, leader, watchRefresh, watchDialTimeout, watchBackoff, tls)
		})
	}

	workers.Go(func(ctx context.Context) {
		// Add ±25% jitter to prevent thundering herd on restart
		jitterRange := int64(interval / 4)
		for {
			wait := interval
			if atomic.CompareAndSwapInt32(&pollerInFlight, 0, 1) {
				if leader.lead() {
					round, err := runElectedPollRound(ctx, cfg.Jobs, func() (pollRound, error) {
						return pollOnce(client, sem, batchSize, minAge, schedule, tls)
					})
					if err != nil {
						logger.WithError(err).Warn("health poller iteration failed")
					}
					if round.suppressed {
						cfg.Metrics.recordSuppressed(round)
						// One longest jittered round lets every peer's poll loop
						// ask for the election before this replica asks again.
						leader.standDown(interval + interval/4)
					}
				}
				atomic.StoreInt32(&pollerInFlight, 0)
				// Sleep with jitter: interval ± 25%
				wait += time.Duration(rand.Int63n(jitterRange*2) - jitterRange)
			}
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
	})
}

// HealthPollerElectedJob is the poller's name in the elected-job store.
const HealthPollerElectedJob = "quartermaster-health-poller"

// HealthPollerProgressDeadline is the longest the elected poller may go
// without finishing a round while healthy: three rounds at the longest
// jittered interval, plus a minute for the rounds themselves.
func HealthPollerProgressDeadline(interval time.Duration) time.Duration {
	return 3*(interval+interval/4) + time.Minute
}

// runElectedPollRound runs one round on the elected replica, recording the
// hold before it and the progress after a round that finished. A suppressed
// round records no progress: the poller could not judge the instances it held,
// so a poller that keeps being cut off shows as an elected job that stopped
// progressing, from every replica.
func runElectedPollRound(ctx context.Context, jobs *electedjob.Reporter, poll func() (pollRound, error)) (pollRound, error) {
	jobs.Held(ctx, HealthPollerElectedJob)
	round, err := poll()
	if err != nil {
		return round, err
	}
	if !round.suppressed {
		jobs.Progressed(ctx, HealthPollerElectedJob)
	}
	return round, nil
}

type serviceInstance struct {
	id, serviceID, proto, defaultProto, host, path string
	assignedClusterID, assignedBaseURL             string
	port                                           int
	// checkReset is set when the stored health check is empty: the instance
	// was just registered or re-registered after a restart.
	checkReset bool
	// storedStatus is the health status recorded when the round listed the
	// instance.
	storedStatus string
}

type serviceHealthCounts struct {
	Checked   int `json:"checked"`
	Healthy   int `json:"healthy"`
	Unhealthy int `json:"unhealthy"`
	Skipped   int `json:"skipped"`
}

type serviceHealthSummary struct {
	mu       sync.Mutex
	services map[string]*serviceHealthCounts
}

func newServiceHealthSummary() *serviceHealthSummary {
	return &serviceHealthSummary{
		services: map[string]*serviceHealthCounts{},
	}
}

func (s *serviceHealthSummary) recordResult(serviceID, status string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	counts := s.countsFor(serviceID)
	counts.Checked++
	switch status {
	case "healthy":
		counts.Healthy++
	default:
		counts.Unhealthy++
	}
}

func (s *serviceHealthSummary) recordSkipped(serviceID string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.countsFor(serviceID).Skipped++
}

func (s *serviceHealthSummary) countsFor(serviceID string) *serviceHealthCounts {
	serviceID = strings.TrimSpace(serviceID)
	if serviceID == "" {
		serviceID = "unknown"
	}
	counts := s.services[serviceID]
	if counts == nil {
		counts = &serviceHealthCounts{}
		s.services[serviceID] = counts
	}
	return counts
}

func (s *serviceHealthSummary) snapshot() (map[string]serviceHealthCounts, []string, []string, []string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	byService := make(map[string]serviceHealthCounts, len(s.services))
	var healthyServices, unhealthyServices, skippedServices []string
	for serviceID, counts := range s.services {
		copied := *counts
		byService[serviceID] = copied
		if counts.Healthy > 0 {
			healthyServices = append(healthyServices, serviceID)
		}
		if counts.Unhealthy > 0 {
			unhealthyServices = append(unhealthyServices, serviceID)
		}
		if counts.Skipped > 0 {
			skippedServices = append(skippedServices, serviceID)
		}
	}
	sort.Strings(healthyServices)
	sort.Strings(unhealthyServices)
	sort.Strings(skippedServices)
	return byService, healthyServices, unhealthyServices, skippedServices
}

// probeSchedule remembers when this replica last probed each instance. An
// unchanged verdict does not move last_health_check, so the stored check time
// cannot say which instances are due; the schedule does.
type probeSchedule struct {
	mu     sync.Mutex
	probed map[string]time.Time
}

func newProbeSchedule() *probeSchedule {
	return &probeSchedule{probed: make(map[string]time.Time)}
}

// due returns up to batchSize of the candidates not probed within minAge,
// longest-unprobed first, and records them as probed now. A candidate whose
// stored check was reset by a (re-)registration is due at once and ahead of
// the rest, so a restarted instance is not held out of discovery for minAge.
// Instances no longer listed are forgotten.
func (p *probeSchedule) due(candidates []serviceInstance, minAge time.Duration, batchSize int, now time.Time) []serviceInstance {
	p.mu.Lock()
	defer p.mu.Unlock()
	listed := make(map[string]struct{}, len(candidates))
	due := make([]serviceInstance, 0, len(candidates))
	for _, inst := range candidates {
		listed[inst.id] = struct{}{}
		if last, ok := p.probed[inst.id]; ok && !inst.checkReset && now.Sub(last) < minAge {
			continue
		}
		due = append(due, inst)
	}
	for id := range p.probed {
		if _, ok := listed[id]; !ok {
			delete(p.probed, id)
		}
	}
	// Candidates arrive oldest stored check first; the stable sort keeps that
	// order among instances this replica has not probed yet.
	sort.SliceStable(due, func(i, j int) bool {
		if due[i].checkReset != due[j].checkReset {
			return due[i].checkReset
		}
		return p.probed[due[i].id].Before(p.probed[due[j].id])
	})
	if len(due) > batchSize {
		due = due[:batchSize]
	}
	for _, inst := range due {
		p.probed[inst.id] = now
	}
	return due
}

func pollOnce(client *http.Client, sem chan struct{}, batchSize int, minAge time.Duration, schedule *probeSchedule, tls func(serviceID string) HealthWatchTLS) (pollRound, error) {
	ctx, cancel := context.WithTimeout(backgroundContext(), 10*time.Second)
	defer cancel()
	var list []serviceInstance
	if err := database.RetryPostgres(ctx, database.DefaultRetryAttempts, 25*time.Millisecond, func() error {
		rows, err := quartermasterdb.New(dbFor(ctx)).ListHealthPollCandidates(ctx)
		if err != nil {
			return err
		}

		nextList := make([]serviceInstance, 0, len(rows))
		for _, row := range rows {
			port := 0
			if row.Port.Valid {
				port = int(row.Port.Int32)
			}
			nextList = append(nextList, serviceInstance{
				id: row.InstanceID, serviceID: row.ServiceID, proto: row.Protocol,
				host: row.AdvertiseHost, port: port, path: row.Path, defaultProto: row.DefaultProtocol,
				assignedClusterID: row.AssignedClusterID, assignedBaseURL: row.AssignedBaseUrl,
				checkReset: !row.LastHealthCheck.Valid, storedStatus: row.HealthStatus,
			})
		}
		list = nextList
		return nil
	}); err != nil {
		return pollRound{}, err
	}
	list = schedule.due(list, minAge, batchSize, time.Now())

	logger.WithField("count", len(list)).Debug("Health poller checking instances")

	var wg sync.WaitGroup
	var skipped int32
	serviceSummary := newServiceHealthSummary()
	probe := healthProbe{client: client, tls: tls}
	results := make([]probeResult, 0, len(list))
	var resultsMu sync.Mutex
	for _, it := range list {
		applyServiceDefinitionFallback(&it)
		proto, skipReason := healthProbeProtocol(it)
		if skipReason != "" {
			logger.WithField("instance_id", it.id).WithField("service", it.serviceID).WithField("protocol", proto).Warn("Skipping health check: " + skipReason)
			atomic.AddInt32(&skipped, 1)
			serviceSummary.recordSkipped(it.serviceID)
			recordSkippedHealthCheck(it.id)
			continue
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(ii serviceInstance) {
			defer wg.Done()
			defer func() { <-sem }()
			res := probeResult{inst: ii, proto: proto, err: probe.check(ii, proto)}
			resultsMu.Lock()
			results = append(results, res)
			resultsMu.Unlock()
		}(it)
	}
	wg.Wait()

	round := pollRound{held: holdUnhealthyVerdicts(results)}
	round.suppressed = round.held > 0
	if round.suppressed {
		logger.WithFields(logging.Fields{
			"held":            round.held,
			"held_instances":  heldInstanceIDs(results),
			"reachable_hosts": reachableHosts(results),
		}).Warn("Health poller kept instances on several unreachable hosts healthy: no host other than one answered this round, so the poller is treated as cut off")
	}

	var healthy, unhealthy int32
	for _, res := range results {
		wg.Add(1)
		sem <- struct{}{}
		go func(r probeResult) {
			defer wg.Done()
			defer func() { <-sem }()
			status := r.verdict()
			if r.held {
				persistHeldVerdict(r)
			} else {
				probe.persist(backgroundContext(), r.inst, r.proto, status, r.err)
			}
			if r.err == nil {
				atomic.AddInt32(&healthy, 1)
			} else {
				atomic.AddInt32(&unhealthy, 1)
			}
			serviceSummary.recordResult(r.inst.serviceID, status)
		}(res)
	}
	wg.Wait()
	serviceHealth, healthyServices, unhealthyServices, skippedServices := serviceSummary.snapshot()
	summary := logger.
		WithField("queued", len(list)).
		WithField("checked", len(results)).
		WithField("healthy", atomic.LoadInt32(&healthy)).
		WithField("unhealthy", atomic.LoadInt32(&unhealthy)).
		WithField("held", round.held).
		WithField("skipped", atomic.LoadInt32(&skipped)).
		WithField("service_health", serviceHealth).
		WithField("healthy_services", healthyServices).
		WithField("unhealthy_services", unhealthyServices).
		WithField("skipped_services", skippedServices)
	if atomic.LoadInt32(&unhealthy) > 0 || atomic.LoadInt32(&skipped) > 0 {
		summary.Warn("Health poller completed with unhealthy or skipped instances")
	} else {
		summary.Debug("Health poller completed")
	}
	return round, nil
}

// pollRound is what one poll round did.
type pollRound struct {
	// suppressed is set when the round looked like the poller was cut off and
	// held verdicts back.
	suppressed bool
	// held counts the instances whose healthy status the round kept although
	// their probe failed.
	held int
}

// probeResult is one instance's probe in a round.
type probeResult struct {
	inst  serviceInstance
	proto string
	err   error
	// held is set when the failed probe is not recorded as unhealthy.
	held bool
}

func (r probeResult) verdict() string {
	if r.err != nil {
		return "unhealthy"
	}
	return "healthy"
}

// host is the host the probe dialed: the URL host of an absolute HTTP health
// endpoint, the advertise host otherwise.
func (r probeResult) host() string {
	if r.proto == "http" {
		if probeURL, err := httpHealthURL(r.inst); err == nil {
			if parsed, err := url.Parse(probeURL); err == nil && parsed.Hostname() != "" {
				return parsed.Hostname()
			}
		}
	}
	return r.inst.host
}

// holdUnhealthyVerdicts marks, and counts, the failed probes of a round that
// are kept healthy because the round is what a poller cut off from the network
// sees rather than evidence about the instances.
//
// A replica that reaches its database but nothing else (a half partition)
// still holds the poller election. Its probes of every other host fail, and
// recording them would take healthy instances out of DNS everywhere. The
// round's own results tell the cases apart: a poller that got a healthy
// answer from two or more hosts has a working path off its host, so failures
// are real, including a whole region failing. When at most one host answered
// and instances on two or more other hosts would turn from healthy to
// unhealthy, the failures say more about the poller than about them, and
// those transitions are held. Failures on the one host that answered, and
// instances not stored as healthy, are recorded as usual; a failure confined
// to a single other host is always recorded, so one dead server is marked
// even in a two-server deployment.
func holdUnhealthyVerdicts(results []probeResult) int {
	reachable := map[string]struct{}{}
	for _, r := range results {
		if r.err == nil {
			reachable[r.host()] = struct{}{}
		}
	}
	if len(reachable) > 1 {
		return 0
	}
	flipping := map[string][]int{}
	for i, r := range results {
		if r.err == nil || r.inst.storedStatus != "healthy" {
			continue
		}
		if _, ok := reachable[r.host()]; ok {
			continue
		}
		flipping[r.host()] = append(flipping[r.host()], i)
	}
	if len(flipping) < 2 {
		return 0
	}
	held := 0
	for _, idx := range flipping {
		for _, i := range idx {
			results[i].held = true
			held++
		}
	}
	return held
}

func heldInstanceIDs(results []probeResult) []string {
	var ids []string
	for _, r := range results {
		if r.held {
			ids = append(ids, r.inst.id)
		}
	}
	sort.Strings(ids)
	return ids
}

func reachableHosts(results []probeResult) []string {
	seen := map[string]struct{}{}
	var hosts []string
	for _, r := range results {
		if _, ok := seen[r.host()]; r.err == nil && !ok {
			seen[r.host()] = struct{}{}
			hosts = append(hosts, r.host())
		}
	}
	sort.Strings(hosts)
	return hosts
}

// persistHeldVerdict rewrites a held instance's stored healthy status, which
// refreshes its last check once the DNS freshness gate needs it, so DNS keeps
// serving the instance while the poller cannot judge it.
func persistHeldVerdict(r probeResult) {
	if _, err := persistHealthTransition(backgroundContext(), r.inst.id, r.inst.storedStatus); err != nil {
		logger.WithError(err).WithField("service", r.inst.serviceID).WithField("instance_id", r.inst.id).Warn("Failed to persist held health status")
	}
	logger.WithError(r.err).WithField("service", r.inst.serviceID).WithField("instance_id", r.inst.id).
		WithField("probe", healthProbeTarget(r.inst, r.proto)).Debug("Health check failed; status held")
}

// healthProbeTimeout bounds one health check of one instance.
const healthProbeTimeout = 2 * time.Second

// newHealthProbeClient returns the HTTP client of health probes. Each probe
// resolves the instance's host and dials it anew: a kept-alive connection
// would carry every later verdict to whichever address an earlier probe
// reached, so an instance whose host also names another instance stays
// healthy for as long as that other one answers.
func newHealthProbeClient(timeout time.Duration) *http.Client {
	transport := &http.Transport{Proxy: http.ProxyFromEnvironment}
	if base, ok := http.DefaultTransport.(*http.Transport); ok {
		transport = base.Clone()
	}
	transport.DisableKeepAlives = true
	return &http.Client{Timeout: timeout, Transport: transport}
}

// healthProbe checks one service instance over its health protocol.
type healthProbe struct {
	client *http.Client
	tls    func(serviceID string) HealthWatchTLS
}

// healthProbeProtocol resolves the protocol an instance is checked over, or
// the reason it cannot be checked.
func healthProbeProtocol(inst serviceInstance) (proto, skipReason string) {
	proto = strings.ToLower(strings.TrimSpace(inst.proto))
	if proto == "" {
		proto = strings.ToLower(strings.TrimSpace(inst.defaultProto))
	}
	if proto == "" {
		proto = "http"
	}
	switch {
	case inst.host == "" || inst.port == 0:
		return proto, "missing host or port"
	case proto == "http" && inst.path == "":
		return proto, "no HTTP health path configured"
	case proto != "http" && proto != "grpc" && proto != "tcp" && proto != "kafka":
		return proto, "unsupported protocol"
	}
	return proto, ""
}

// check returns nil when the instance answers healthy, else why it did not.
func (p healthProbe) check(inst serviceInstance, proto string) error {
	ctx, cancel := context.WithTimeout(context.Background(), healthProbeTimeout)
	defer cancel()
	addr := fmt.Sprintf("%s:%d", inst.host, inst.port)
	switch proto {
	case "http":
		probeURL, err := httpHealthURL(inst)
		if err != nil {
			return fmt.Errorf("health endpoint %q: %w", inst.path, err)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, probeURL, nil)
		if err != nil {
			return fmt.Errorf("build request for %s: %w", probeURL, err)
		}
		resp, err := p.client.Do(req)
		if err != nil {
			return fmt.Errorf("GET %s: %w", probeURL, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("GET %s returned %d", probeURL, resp.StatusCode)
		}
		return nil
	case "grpc":
		tls := HealthWatchTLS{}
		if p.tls != nil {
			tls = p.tls(inst.serviceID)
		}
		transport, err := grpcHealthDialOption(inst, tls)
		if err != nil {
			return fmt.Errorf("gRPC TLS config for %s: %w", addr, err)
		}
		conn, err := grpc.NewClient(addr, transport, grpcutil.WithConnectParams(healthProbeTimeout), grpcutil.ReplicaClientKeepalive())
		if err != nil {
			return fmt.Errorf("gRPC dial %s: %w", addr, err)
		}
		defer func() { _ = conn.Close() }()
		if _, err := healthpb.NewHealthClient(conn).Check(ctx, &healthpb.HealthCheckRequest{}); err != nil {
			return fmt.Errorf("gRPC health %s: %w", addr, err)
		}
		return nil
	case "tcp":
		var d net.Dialer
		conn, err := d.DialContext(ctx, "tcp", addr)
		if err != nil {
			return fmt.Errorf("TCP dial %s: %w", addr, err)
		}
		_ = conn.Close()
		return nil
	case "kafka":
		return checkKafkaAPIVersions(ctx, addr)
	}
	return fmt.Errorf("unsupported protocol %q", proto)
}

// checkAndPersist checks the instance and records the result.
func (p healthProbe) checkAndPersist(inst serviceInstance, proto string) string {
	status := "healthy"
	checkErr := p.check(inst, proto)
	if checkErr != nil {
		status = "unhealthy"
	}
	p.persist(context.Background(), inst, proto, status, checkErr)
	return status
}

// persist records the verdict of a check and logs the transition it makes.
func (p healthProbe) persist(ctx context.Context, inst serviceInstance, proto, status string, checkErr error) {
	if checkErr != nil {
		logger.WithError(checkErr).WithField("service", inst.serviceID).WithField("instance_id", inst.id).Debug("Health check failed")
	}
	previous, err := persistHealthTransition(ctx, inst.id, status)
	if err != nil {
		logger.WithError(err).WithField("service", inst.serviceID).WithField("instance_id", inst.id).Warn("Failed to persist health status")
		return
	}
	logHealthTransition(inst, healthProbeTarget(inst, proto), previous, status, checkErr)
}

// healthProbeTarget is what a probe of the instance dials: the URL for HTTP,
// host:port otherwise.
func healthProbeTarget(inst serviceInstance, proto string) string {
	if proto == "http" {
		if probeURL, err := httpHealthURL(inst); err == nil {
			return probeURL
		}
		return inst.path
	}
	return fmt.Sprintf("%s:%d", inst.host, inst.port)
}

// logHealthTransition logs a healthy instance turning unhealthy at Warn, with
// the probed target and why the probe failed, and its recovery at Info. The
// previous status comes from the row the verdict replaced, so each transition
// logs once however often the instance is polled.
func logHealthTransition(inst serviceInstance, target, previous, current string, cause error) {
	entry := logger.WithField("service", inst.serviceID).WithField("instance_id", inst.id).WithField("probe", target)
	switch {
	case previous == "healthy" && current == "unhealthy":
		if cause != nil {
			entry = entry.WithError(cause)
		}
		entry.Warn("Service instance became unhealthy")
	case previous == "unhealthy" && current == "healthy":
		entry.Info("Service instance recovered")
	}
}

var (
	// currentHealthProbe carries the running poller's HTTP client and TLS
	// settings to on-demand checks.
	currentHealthProbe atomic.Pointer[healthProbe]
	// onDemandProbes lets concurrent on-demand checks of one instance share a
	// single probe.
	onDemandProbes singleflight.Group
)

// ProbeDiscoveredInstances checks the given instances now, the way the poller
// does, and persists each result. A discovery that finds a running instance
// marked unhealthy calls it, so an instance that came back is usable without
// waiting for the next poll. It returns the new status per instance ID;
// instances that cannot be checked are left out.
func ProbeDiscoveredInstances(ctx context.Context, rows []quartermasterdb.ServiceDiscoveryRow) map[string]string {
	probe := healthProbe{client: newHealthProbeClient(healthProbeTimeout)}
	if current := currentHealthProbe.Load(); current != nil {
		probe = *current
	}
	var (
		mu      sync.Mutex
		wg      sync.WaitGroup
		results = make(map[string]string, len(rows))
	)
	for _, row := range rows {
		inst := serviceInstance{
			id: row.InstanceID, serviceID: row.ServiceID, proto: row.Protocol,
			host: row.AdvertiseHost.String, port: int(row.Port.Int32), path: row.HealthEndpoint.String,
		}
		applyServiceDefinitionFallback(&inst)
		proto, skipReason := healthProbeProtocol(inst)
		if skipReason != "" {
			logger.WithField("instance_id", inst.id).WithField("service", inst.serviceID).Debug("On-demand health check skipped: " + skipReason)
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			ch := onDemandProbes.DoChan(inst.id, func() (interface{}, error) {
				return probe.checkAndPersist(inst, proto), nil
			})
			select {
			case res := <-ch:
				if status, ok := res.Val.(string); ok {
					mu.Lock()
					results[inst.id] = status
					mu.Unlock()
				}
			case <-ctx.Done():
			}
		}()
	}
	wg.Wait()
	return results
}

func httpHealthURL(inst serviceInstance) (string, error) {
	endpoint := strings.TrimSpace(inst.path)
	parsed, err := url.Parse(endpoint)
	if err != nil {
		return "", err
	}
	if parsed.IsAbs() {
		if parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
			return "", fmt.Errorf("absolute health endpoint must use http or https")
		}
		return parsed.String(), nil
	}
	if !strings.HasPrefix(endpoint, "/") {
		return "", fmt.Errorf("relative health endpoint must begin with /")
	}
	return fmt.Sprintf("http://%s:%d%s", inst.host, inst.port, endpoint), nil
}

func applyServiceDefinitionFallback(i *serviceInstance) {
	def, ok := servicedefs.Lookup(i.serviceID)
	if !ok {
		return
	}
	if strings.TrimSpace(i.defaultProto) == "" {
		i.defaultProto = def.HealthProtocol
	}
	if strings.TrimSpace(i.proto) == "" && strings.TrimSpace(i.defaultProto) == "" {
		i.proto = def.HealthProtocol
	}
	// An instance registered without a health path is probed on the fleet-wide readiness path. The poller cannot see
	// which release the instance runs, so this stays on liveness while servicedefs.ReadySince is set.
	if strings.TrimSpace(i.path) == "" {
		i.path = def.ReadinessPath()
	}
	if i.port == 0 {
		i.port = def.DefaultPort
	}
}

// poolDNSWake, when set before StartHealthPoller, is invoked whenever a
// pool-assigned/physical service instance crosses its health state, so Navigator
// refreshes that instance's DNS — the pooled record of every media cluster it
// serves (livepeer.<cluster>, …) and its node-keyed infra record — immediately
// instead of waiting for the periodic reconcile. It is passed the INSTANCE name so
// the wake can resolve served clusters (pooled DNS is keyed by the served cluster,
// not the physical host cluster). Set once at startup before the poll goroutines
// launch, so the plain package var is race-free.
var poolDNSWake func(instanceID, serviceType string)

// SetPoolDNSWake registers the Navigator wake hook. Must be called before
// StartHealthPoller.
func SetPoolDNSWake(fn func(instanceID, serviceType string)) {
	poolDNSWake = fn
}

func persistHealthStatus(ctx context.Context, instanceID, status string) error {
	_, err := persistHealthTransition(ctx, instanceID, status)
	return err
}

// persistHealthTransition records the status and returns the one it replaced.
func persistHealthTransition(ctx context.Context, instanceID, status string) (string, error) {
	var oldStatus, serviceType string
	var scanErr error
	err := database.RetryPostgres(ctx, database.DefaultRetryAttempts, 25*time.Millisecond, func() error {
		// One statement: write a changed status, or refresh last_health_check
		// (the freshness gate ListServiceInstancesByType depends on) once it
		// nears the stale bound, AND return the prior status, so a health
		// transition can wake DNS without an extra read.
		row, queryErr := quartermasterdb.New(dbFor(ctx)).PersistServiceHealthStatus(ctx, quartermasterdb.PersistServiceHealthStatusParams{
			Status: status, InstanceID: instanceID, RefreshAfterSeconds: healthRefreshAfterSeconds.Load(),
		})
		scanErr = queryErr
		if queryErr == nil {
			oldStatus, serviceType = row.OldStatus, row.ServiceID
		}
		if errors.Is(scanErr, sql.ErrNoRows) {
			// Instance vanished between poll and write; nothing to persist or wake.
			return nil
		}
		return scanErr
	})
	if err != nil {
		return "", err
	}
	if errors.Is(scanErr, sql.ErrNoRows) {
		return "", nil
	}
	// service_id is the service type (ensureServiceExists sets them equal). Wake only
	// on an actual transition so an unchanged poll doesn't spam Navigator.
	if oldStatus != status && poolDNSWake != nil &&
		(dns.IsPhysicalEndpointServiceType(serviceType) || dns.IsPoolAssignedServiceType(serviceType)) {
		// logHealthTransition covers only healthy<->unhealthy; this logs every
		// change that reaches DNS, including unknown and skipped statuses.
		logger.WithFields(logging.Fields{
			"instance_id":     instanceID,
			"service_type":    serviceType,
			"previous_status": oldStatus,
			"status":          status,
		}).Info("Service health transition woke Navigator DNS")
		poolDNSWake(instanceID, serviceType)
	}
	return oldStatus, nil
}

func recordSkippedHealthCheck(instanceID string) {
	if instanceID == "" {
		return
	}
	if err := persistHealthStatus(backgroundContext(), instanceID, "skipped"); err != nil {
		logger.WithError(err).WithField("instance_id", instanceID).Warn("Failed to persist skipped health status")
	}
}

// grpcWatchManager keeps one health watch per listed gRPC instance. A watch is
// an idle stream held for as long as its instance is listed, so watches are
// not limited by the probe concurrency: the number of watches is the number of
// listed candidates, and the refresh never waits for one to end.
type grpcWatchManager struct {
	mu      sync.Mutex
	active  map[string]context.CancelFunc
	backoff map[string]time.Time
	tls     func(serviceID string) HealthWatchTLS
	running sync.WaitGroup
}

// runGrpcHealthWatchers refreshes the watches every refreshInterval until ctx ends, then ends every watch and waits
// for them, so no watch records a verdict after it returns.
func runGrpcHealthWatchers(ctx context.Context, leader healthLeader, refreshInterval, dialTimeout, backoff time.Duration, tls func(serviceID string) HealthWatchTLS) {
	manager := &grpcWatchManager{
		active:  make(map[string]context.CancelFunc),
		backoff: make(map[string]time.Time),
		tls:     tls,
	}
	defer func() {
		manager.stopAll()
		manager.running.Wait()
	}()

	ticker := time.NewTicker(refreshInterval)
	defer ticker.Stop()

	for {
		if err := manager.refreshIfLeader(leader, dialTimeout, backoff); err != nil {
			logger.WithError(err).Warn("grpc health watcher refresh failed")
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// refreshIfLeader keeps one watch per gRPC instance while this replica leads
// and ends every watch once it does not, so a replica that lost the election
// stops writing health verdicts.
func (m *grpcWatchManager) refreshIfLeader(leader healthLeader, dialTimeout, backoff time.Duration) error {
	if !leader.lead() {
		m.stopAll()
		return nil
	}
	return m.refreshGrpcWatches(dialTimeout, backoff)
}

func (m *grpcWatchManager) stopAll() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, cancel := range m.active {
		cancel()
		delete(m.active, id)
	}
}

// healthLeader reports whether this replica runs the health probes now.
type healthLeader interface {
	lead() bool
}

// pollerLeadership wraps the election with the transition and refusal logs.
// The poll loop and the gRPC watcher both ask it every tick, so a check that
// keeps failing warns once for the run and then logs at debug level.
type pollerLeadership struct {
	lock interface {
		Lead(ctx context.Context) (bool, error)
		Release()
	}
	// now is time.Now when nil.
	now     func() time.Time
	mu      sync.Mutex
	leading bool
	failing bool
	// standingDownUntil is when this replica asks for the election again
	// after it stood down.
	standingDownUntil time.Time
}

func (p *pollerLeadership) clock() time.Time {
	if p.now != nil {
		return p.now()
	}
	return time.Now()
}

// standDown gives the election up and keeps this replica from asking for it
// for d, so a replica with a different view of the network can take it. A
// poller that looks cut off stands down; when no peer takes the election in
// time, as with a single replica, this replica takes it back.
func (p *pollerLeadership) standDown(d time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.lock.Release()
	p.leading = false
	p.standingDownUntil = p.clock().Add(d)
	logger.WithField("for", d.String()).Warn("Health poller stood down on this replica: its last round looked cut off from the network")
}

func (p *pollerLeadership) lead() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.clock().Before(p.standingDownUntil) {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	leading, err := p.lock.Lead(ctx)
	lost := errors.Is(err, database.ErrLostLeadership)
	switch {
	case lost:
		logger.WithError(err).Warn("Health poller stopped on this replica: it lost the election lock")
	case err != nil && !p.failing:
		logger.WithError(err).Warn("Health poller paused on this replica: could not check the poller election")
	case err != nil:
		logger.WithError(err).Debug("Health poller election check still failing")
	case p.failing:
		logger.Info("Health poller election check recovered")
	}
	p.failing = err != nil && !lost
	if leading != p.leading {
		p.leading = leading
		switch {
		case leading:
			logger.Info("Health poller elected on this replica")
		case err == nil:
			logger.Info("Health poller stopped on this replica: another replica leads")
		}
	}
	return leading
}

func (m *grpcWatchManager) refreshGrpcWatches(dialTimeout, backoff time.Duration) error {
	ctx, cancel := context.WithTimeout(backgroundContext(), 10*time.Second)
	defer cancel()

	rows, err := quartermasterdb.New(dbFor(ctx)).ListGRPCHealthWatchCandidates(ctx)
	if err != nil {
		return err
	}

	desired := make(map[string]serviceInstance)
	now := time.Now()

	for _, row := range rows {
		port := 0
		if row.Port.Valid {
			port = int(row.Port.Int32)
		}
		i := serviceInstance{
			id: row.InstanceID, serviceID: row.ServiceID, host: row.AdvertiseHost,
			port: port, proto: row.Protocol, defaultProto: row.DefaultProtocol,
			assignedClusterID: row.AssignedClusterID, assignedBaseURL: row.AssignedBaseUrl,
		}
		finalProto := strings.ToLower(strings.TrimSpace(i.proto))
		if finalProto == "" {
			finalProto = strings.ToLower(strings.TrimSpace(i.defaultProto))
		}
		if finalProto != "grpc" || i.host == "" || i.port == 0 {
			continue
		}
		desired[i.id] = i
	}

	m.mu.Lock()
	for id, cancel := range m.active {
		if _, ok := desired[id]; !ok {
			cancel()
			delete(m.active, id)
		}
	}
	m.mu.Unlock()

	for id, inst := range desired {
		m.mu.Lock()
		if _, ok := m.active[id]; ok {
			m.mu.Unlock()
			continue
		}
		if until, ok := m.backoff[id]; ok && until.After(now) {
			m.mu.Unlock()
			continue
		}
		// mark active to prevent duplicate starts
		ctxWatch, cancel := context.WithCancel(context.Background())
		m.active[id] = cancel
		m.mu.Unlock()

		m.running.Add(1)
		go func(ii serviceInstance, instID string, watchCtx context.Context) {
			defer m.running.Done()
			defer m.clearWatch(instID)
			m.keepWatching(watchCtx, ii, dialTimeout, backoff)
		}(inst, id, ctxWatch)
	}

	return nil
}

func (m *grpcWatchManager) clearWatch(instanceID string) {
	m.mu.Lock()
	if cancel, ok := m.active[instanceID]; ok {
		cancel()
		delete(m.active, instanceID)
	}
	m.mu.Unlock()
}

// A watch that ends while its instance is still watched (a restart, a drain, a
// refused connection) is opened again after watchReopenMin, doubling up to
// watchReopenMax while the instance stays unreachable. A restarted instance's
// SERVING is then recorded within seconds of it listening, and an instance
// that never returns costs one dial per watchReopenMax until the watch
// refresh drops it.
const (
	watchReopenMin = time.Second
	watchReopenMax = 4 * time.Second
)

// watchOutcome says how one watch attempt ended.
type watchOutcome int

const (
	// watchEnded: the stream failed or closed; the instance may come back.
	watchEnded watchOutcome = iota
	// watchDelivered: the stream reported at least one status before it ended.
	watchDelivered
	// watchGaveUp: the instance cannot be watched; it is in backoff until a
	// later refresh.
	watchGaveUp
)

// keepWatching runs watches of one instance until ctx ends or the instance
// cannot be watched. ctx ends when the refresh no longer lists the instance or
// this replica stops leading.
func (m *grpcWatchManager) keepWatching(ctx context.Context, inst serviceInstance, dialTimeout, backoff time.Duration) {
	delay := watchReopenMin
	for {
		outcome := m.watchGrpcInstance(ctx, inst, dialTimeout, backoff)
		if outcome == watchGaveUp || ctx.Err() != nil {
			return
		}
		if outcome == watchDelivered {
			delay = watchReopenMin
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		delay = min(delay*2, watchReopenMax)
	}
}

func (m *grpcWatchManager) watchGrpcInstance(ctx context.Context, inst serviceInstance, dialTimeout, backoff time.Duration) watchOutcome {
	addr := fmt.Sprintf("%s:%d", inst.host, inst.port)
	transport, err := grpcHealthDialOption(inst, m.tls(inst.serviceID))
	if err != nil {
		logger.WithError(err).WithField("service", inst.serviceID).WithField("addr", addr).Debug("gRPC watch TLS config failed")
		m.setBackoff(inst.id, backoff)
		return watchGaveUp
	}
	conn, err := grpc.NewClient(
		addr,
		transport,
		grpcutil.WithConnectParams(dialTimeout),
		grpcutil.ReplicaClientKeepalive(),
	)
	if err != nil {
		logger.WithError(err).WithField("service", inst.serviceID).WithField("addr", addr).Debug("gRPC watch dial failed")
		m.setBackoff(inst.id, backoff)
		return watchGaveUp
	}
	defer func() { _ = conn.Close() }()

	client := healthpb.NewHealthClient(conn)
	stream, err := client.Watch(ctx, &healthpb.HealthCheckRequest{})
	if err != nil {
		if status.Code(err) == codes.Unimplemented {
			m.setBackoff(inst.id, backoff)
			return watchGaveUp
		}
		logger.WithError(err).WithField("service", inst.serviceID).WithField("addr", addr).Debug("gRPC watch start failed")
		return watchEnded
	}

	outcome := watchEnded
	for {
		resp, err := stream.Recv()
		if err != nil {
			if status.Code(err) == codes.Unimplemented {
				m.setBackoff(inst.id, backoff)
				return watchGaveUp
			}
			logger.WithError(err).WithField("service", inst.serviceID).WithField("addr", addr).Debug("gRPC watch ended")
			return outcome
		}
		outcome = watchDelivered
		statusStr := mapGrpcHealthStatus(resp.GetStatus())
		// Route through persistHealthTransition so a gRPC-watch health transition
		// also wakes physical-endpoint DNS and logs, same as the HTTP poll path.
		previous, dbErr := persistHealthTransition(backgroundContext(), inst.id, statusStr)
		if dbErr != nil {
			logger.WithError(dbErr).WithField("instance_id", inst.id).Warn("Failed to persist health status")
			continue
		}
		logHealthTransition(inst, addr, previous, statusStr, fmt.Errorf("gRPC health watch reports %s", resp.GetStatus()))
	}
}

func grpcHealthDialOption(inst serviceInstance, tls HealthWatchTLS) (grpc.DialOption, error) {
	serverName, caPath := grpcHealthTLSConfig(inst, strings.TrimSpace(tls.CAPath), tls.ServerName)
	return grpcutil.ClientTLS(grpcutil.ClientTLSConfig{
		CACertFile:    caPath,
		ServerName:    serverName,
		AllowInsecure: tls.AllowInsecure,
	}, logger)
}

func grpcHealthTLSConfig(inst serviceInstance, caPath, configured string) (serverName, caFile string) {
	configuredName := strings.TrimSpace(configured)
	if configuredName != "" {
		return configuredName, caPath
	}
	if strings.TrimSpace(caPath) == "" {
		return "", ""
	}
	serviceID := strings.TrimSpace(inst.serviceID)
	if serviceID == "" {
		return "", caPath
	}
	return serviceID + ".internal", caPath
}

func grpcHealthServerName(inst serviceInstance, caPath, configured string) string {
	serverName, _ := grpcHealthTLSConfig(inst, caPath, configured)
	return serverName
}

func (m *grpcWatchManager) setBackoff(instanceID string, backoff time.Duration) {
	m.mu.Lock()
	m.backoff[instanceID] = time.Now().Add(backoff)
	m.mu.Unlock()
}

func mapGrpcHealthStatus(status healthpb.HealthCheckResponse_ServingStatus) string {
	switch status {
	case healthpb.HealthCheckResponse_SERVING:
		return "healthy"
	case healthpb.HealthCheckResponse_NOT_SERVING:
		return "unhealthy"
	default:
		return "unknown"
	}
}
