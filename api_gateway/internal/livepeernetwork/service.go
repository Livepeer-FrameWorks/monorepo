// Package livepeernetwork serves the Livepeer network observations behind the
// public livepeerNetwork GraphQL field and the operator-only
// livepeerNetworkDiagnostics field: the network observer's inventory joined
// with Periscope's observation and work history, scoped to the published
// gateway tenants and projected without private identities.
package livepeernetwork

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"frameworks/api_gateway/graph/model"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/cache"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients/networkobserver"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	obs "github.com/Livepeer-FrameWorks/monorepo/pkg/networkobservation"
	common "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/common"
	pb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/periscope"
	"github.com/google/uuid"
	"github.com/vektah/gqlparser/v2/gqlerror"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Machine-readable codes of the unavailable states. Clients show a
// not-configured state for the first and a retry for the second.
const (
	CodeNotConfigured = "NETWORK_OBSERVATIONS_NOT_CONFIGURED"
	CodeUnavailable   = "NETWORK_OBSERVATIONS_UNAVAILABLE"
)

const (
	// publicTTL is how long one public answer is shared by every caller.
	publicTTL = 15 * time.Second
	// maxLoads bounds the uncached observer and Periscope reads in flight.
	maxLoads = 8
	// maxPublicEntries bounds the windows held at once, oldest evicted first.
	// An entry carries up to observationLimit observations and as many
	// cohorts, several MB, and only serves callers asking for the same window
	// within publicTTL; the network dashboard asks for one window per view.
	maxPublicEntries = 2 * maxLoads
	loadTimeout      = 12 * time.Second
	maxWindow        = 730 * 24 * time.Hour
	// observationLimit caps the history rows one response carries.
	observationLimit = 5000
)

// Reader is the Periscope surface the history comes from.
type Reader interface {
	GetNetworkObservations(context.Context, *pb.NetworkObservationsRequest) (*pb.NetworkObservationsResponse, error)
}

// Inventory is the network observer surface the inventory comes from.
type Inventory interface {
	Inventory(ctx context.Context, includeInactive bool) (*networkobserver.Inventory, error)
}

type Config struct {
	// Observer and Analytics are nil when network observations are not
	// configured; every read then fails with CodeNotConfigured.
	Observer  Inventory
	Analytics Reader
	// TenantIDs are the gateway tenants whose observations are published.
	TenantIDs   []string
	Token       string
	Network     string
	Environment string
	Logger      logging.Logger
	Now         func() time.Time
}

type Service struct {
	cfg    Config
	now    func() time.Time
	public *cache.Cache
	mu     sync.Mutex
	active int
}

func New(cfg Config) *Service {
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	return &Service{
		cfg:    cfg,
		now:    now,
		public: cache.New(cache.Options{TTL: publicTTL, MaxEntries: maxPublicEntries}, cache.MetricsHooks{}),
	}
}

// Query selects the history window and filters. Start and End default to
// the 24 hours before now; Interval is one of 1m, 5m and 1h.
type Query struct {
	Region          string
	Start, End      *time.Time
	IncludeInactive bool
	Interval        string
	Resource        string
	IP              string
}

// Interval is the Periscope interval of a GraphQL interval.
func Interval(interval *model.LivepeerNetworkInterval) string {
	if interval == nil {
		return "5m"
	}
	switch *interval {
	case model.LivepeerNetworkIntervalOneMinute:
		return "1m"
	case model.LivepeerNetworkIntervalOneHour:
		return "1h"
	default:
		return "5m"
	}
}

// resolved is a Query with its window fixed.
type resolved struct {
	Query
	start, end time.Time
}

func (s *Service) resolve(q Query, floor bool) (resolved, error) {
	end := s.now().UTC()
	if q.End != nil {
		end = q.End.UTC()
	}
	start := end.Add(-24 * time.Hour)
	if q.Start != nil {
		start = q.Start.UTC()
	}
	if floor {
		// Public windows, given or defaulted, start and end on 15-second
		// boundaries, so every caller inside one boundary shares one cache
		// entry and one load, whatever times it sends.
		start, end = start.Truncate(publicTTL), end.Truncate(publicTTL)
	}
	if !end.After(start) || end.Sub(start) > maxWindow {
		return resolved{}, invalid("time window must end after it starts and span at most 730 days")
	}
	q.Resource = strings.ToLower(q.Resource)
	return resolved{Query: q, start: start, end: end}, nil
}

func (r resolved) key() string {
	return strings.Join([]string{r.Region, r.start.Format(time.RFC3339), r.end.Format(time.RFC3339), fmt.Sprint(r.IncludeInactive), r.Interval, r.Resource, r.IP}, "|")
}

// Public returns the public projection, shared for 15 seconds by every caller
// asking for the same window and filters.
func (s *Service) Public(ctx context.Context, q Query) (*model.LivepeerNetwork, error) {
	if err := s.configured(); err != nil {
		return nil, err
	}
	r, err := s.resolve(q, true)
	if err != nil {
		return nil, err
	}
	value, _, err := s.public.Get(ctx, r.key(), func(context.Context, string) (any, bool, error) {
		raw, loadErr := s.load(r, false)
		if loadErr != nil {
			return nil, false, loadErr
		}
		return publicProjection(raw), true, nil
	})
	if err != nil {
		return nil, err
	}
	network, ok := value.(*model.LivepeerNetwork)
	if !ok {
		return nil, fmt.Errorf("livepeer network cache holds %T", value)
	}
	return network, nil
}

// Diagnostics returns the operator view, never cached or shared. The caller
// has already checked the platform_operator grant.
func (s *Service) Diagnostics(_ context.Context, q Query) (*model.LivepeerNetworkDiagnostics, error) {
	if err := s.configured(); err != nil {
		return nil, err
	}
	r, err := s.resolve(q, false)
	if err != nil {
		return nil, err
	}
	raw, err := s.load(r, true)
	if err != nil {
		return nil, err
	}
	return diagnosticsProjection(raw), nil
}

func (s *Service) configured() error {
	if s == nil || s.cfg.Observer == nil || s.cfg.Analytics == nil || len(s.cfg.TenantIDs) == 0 {
		return coded("network observations are not configured", CodeNotConfigured)
	}
	for _, id := range s.cfg.TenantIDs {
		if _, err := uuid.Parse(id); err != nil {
			return coded("network scope is not configured", CodeNotConfigured)
		}
	}
	return nil
}

// raw is one load before projection: the inventory with anonymous observer
// ids, and the history with every private field still present.
type raw struct {
	inventory     *networkobserver.Inventory
	history       obs.History
	historyStatus model.LivepeerHistoryStatus
}

// load reads the inventory and history with the service identity on a
// context detached from the caller, since a public result is shared.
func (s *Service) load(r resolved, details bool) (*raw, error) {
	s.mu.Lock()
	if s.active >= maxLoads {
		s.mu.Unlock()
		return nil, status.Error(codes.ResourceExhausted, "network query capacity reached")
	}
	s.active++
	s.mu.Unlock()
	defer func() { s.mu.Lock(); s.active--; s.mu.Unlock() }()

	ctx, cancel := context.WithTimeout(context.Background(), loadTimeout)
	defer cancel()
	ctx = metadata.NewOutgoingContext(ctx, metadata.Pairs("authorization", "Bearer "+s.cfg.Token))
	inventory, err := s.cfg.Observer.Inventory(ctx, r.IncludeInactive)
	if err != nil {
		s.warn(err, "Network inventory unavailable")
		return nil, coded("network inventory temporarily unavailable", CodeUnavailable)
	}
	// Never expose a namespace from a misconfigured coordinator deployment.
	if inventory.Network != s.cfg.Network || inventory.Environment != s.cfg.Environment {
		return nil, coded("network inventory namespace mismatch", CodeUnavailable)
	}
	// Stable map identities do not reveal internal gateway or prober names.
	for i := range inventory.Observers {
		o := &inventory.Observers[i]
		o.ID = obs.Key("observation-site", inventory.Network, inventory.Environment, o.ID)
		o.SourceIP = ""
		if !o.Location.Valid() {
			o.Location = obs.Location{Source: "unknown"}
		}
	}
	out := &raw{inventory: inventory, historyStatus: model.LivepeerHistoryStatusAvailable,
		history: obs.History{GeneratedAt: s.now().UTC(), Start: r.start, End: r.end, Cohorts: []obs.Cohort{}, Summaries: []obs.Cohort{}, Observations: []obs.Metric{}}}
	req := &pb.NetworkObservationsRequest{TenantIds: s.cfg.TenantIDs, Provider: "livepeer", NetworkId: s.cfg.Network, Environment: s.cfg.Environment,
		ResourceId: r.Resource, ResolvedIp: r.IP, GatewayRegion: r.Region, Interval: r.Interval, Limit: observationLimit, IncludeDetails: details,
		TimeRange: &common.TimeRange{Start: timestamppb.New(r.start), End: timestamppb.New(r.end)}}
	history, err := s.cfg.Analytics.GetNetworkObservations(ctx, req)
	if err == nil && history != nil {
		err = json.Unmarshal(history.Json, &out.history)
	} else if err == nil {
		err = errors.New("empty network history")
	}
	if err != nil {
		out.historyStatus = model.LivepeerHistoryStatusUnavailable
		s.warn(err, "Network history unavailable; inventory remains visible")
	}
	return out, nil
}

func (s *Service) warn(err error, message string) {
	if s.cfg.Logger != nil {
		s.cfg.Logger.WithError(err).Warn(message)
	}
}

func coded(message, code string) error {
	return &gqlerror.Error{Message: message, Extensions: map[string]any{"code": code}}
}

func invalid(message string) error {
	return status.Error(codes.InvalidArgument, message)
}
