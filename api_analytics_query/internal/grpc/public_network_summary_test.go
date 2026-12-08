package grpc

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	periscopepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/periscope"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestResolvePublicNetworkWindow(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 34, 56, 0, time.UTC)
	for _, tc := range []struct {
		name, want, interval string
		start                time.Time
		points               int
	}{
		{"", "24h", "1h", time.Date(2026, 12, 7, 13, 0, 0, 0, time.UTC), 24},
		{"24h", "24h", "1h", time.Date(2026, 12, 7, 13, 0, 0, 0, time.UTC), 24},
		{"7d", "7d", "1h", time.Date(2026, 12, 1, 13, 0, 0, 0, time.UTC), 168},
		{"30d", "30d", "1h", time.Date(2026, 11, 8, 13, 0, 0, 0, time.UTC), 720},
		{"90d", "90d", "1d", time.Date(2026, 9, 10, 0, 0, 0, 0, time.UTC), 90},
	} {
		w, err := resolvePublicNetworkWindow(tc.name, now)
		if err != nil {
			t.Fatalf("%q: %v", tc.name, err)
		}
		buckets := map[time.Time]*publicNetworkBucket{}
		for ts := w.start; !ts.After(w.end); ts = ts.Add(w.interval) {
			buckets[ts] = &publicNetworkBucket{}
		}
		points := publicNetworkSeries(w, buckets)
		if w.name != tc.want || w.intervalName() != tc.interval || !w.start.Equal(tc.start) || !w.end.Equal(now) || len(points) != tc.points {
			t.Fatalf("%q: got %s %s %v..%v with %d points", tc.name, w.name, w.intervalName(), w.start, w.end, len(points))
		}
	}
	if _, err := resolvePublicNetworkWindow("1y", now); err == nil {
		t.Fatal("unsupported window accepted")
	}
}

func TestPublicNetworkSeriesAveragesStorageOverElapsedTime(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 15, 0, 0, time.UTC)
	w, err := resolvePublicNetworkWindow("24h", now)
	if err != nil {
		t.Fatal(err)
	}
	current := now.Truncate(time.Hour)
	full := current.Add(-time.Hour)
	buckets := map[time.Time]*publicNetworkBucket{
		full:    {hotGiBSeconds: 3600, coldGiBSeconds: 7200, hotPresent: true, coldPresent: true},
		current: {hotGiBSeconds: 900, coldGiBSeconds: 1800, hotPresent: true, coldPresent: true},
	}
	series := publicNetworkSeries(w, buckets)
	for _, p := range series {
		if p.GetStorageHotBytes() != 1<<30 || p.GetStorageColdBytes() != 2*(1<<30) {
			t.Fatalf("series = %v, want 1 GiB hot and 2 GiB cold in both the full and the 15-minute current bucket", series)
		}
	}
	if len(series) != 2 {
		t.Fatalf("series = %v, want two buckets", series)
	}
	if series[0].PeakViewers != nil {
		t.Fatal("peak reported for a bucket without five-minute coverage")
	}
}

func TestTopPublicCountriesFoldsTailAndUnknownIntoZZ(t *testing.T) {
	var countries []*periscopepb.PublicNetworkCountry
	for i := 0; i < 32; i++ {
		countries = append(countries, &periscopepb.PublicNetworkCountry{CountryCode: fmt.Sprintf("%c%c", 'A'+i/26, 'A'+i%26), ViewerHours: float64(100 - i), EgressBytes: 1})
	}
	countries = append(countries, &periscopepb.PublicNetworkCountry{CountryCode: publicCountryCode("\x00\x00"), ViewerHours: 5, EgressBytes: 10})
	got := topPublicCountries(countries)
	if len(got) != 31 || got[0].GetCountryCode() != "AA" || got[30].GetCountryCode() != "ZZ" {
		t.Fatalf("got %d countries, first %s last %s", len(got), got[0].GetCountryCode(), got[len(got)-1].GetCountryCode())
	}
	if zz := got[30]; zz.GetViewerHours() != 5+70+69 || zz.GetEgressBytes() != 12 {
		t.Fatalf("ZZ = %+v, want unknown plus the two smallest countries", zz)
	}
}

func TestGetPublicNetworkSummaryRequiresServiceCredentials(t *testing.T) {
	server := &PeriscopeServer{logger: logging.NewLoggerWithService("test")}
	_, err := server.GetPublicNetworkSummary(context.Background(), &periscopepb.GetPublicNetworkSummaryRequest{ClusterIds: []string{"c"}})
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("err = %v, want PermissionDenied", err)
	}
	resp, err := server.GetPublicNetworkSummary(serviceTestContext(), &periscopepb.GetPublicNetworkSummaryRequest{Window: "7d"})
	if err != nil || len(resp.GetSeries()) != 168 || len(resp.GetClusters()) != 0 {
		t.Fatalf("empty cluster list: resp=%v err=%v", resp, err)
	}
	if _, err := server.GetPublicNetworkSummary(serviceTestContext(), &periscopepb.GetPublicNetworkSummaryRequest{Window: "1y"}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("err = %v, want InvalidArgument", err)
	}
}
