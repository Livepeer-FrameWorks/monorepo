package bunny

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestClientUsesCallerContext(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer server.Close()

	client := NewClient("test-key")
	client.baseURL = server.URL

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()

	_, err := client.ListZones(ctx)
	if err == nil {
		t.Fatal("expected context deadline error")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context deadline exceeded, got %v", err)
	}
}

func TestRecordIdentityIgnoresGeolocationConfig(t *testing.T) {
	oldLat, oldLon := 52.3676, 4.9041
	newLat, newLon := 40.7128, -74.0060
	current := Record{
		Type:                 RecordTypeA,
		Name:                 "edge-ingest",
		Value:                "198.51.100.10",
		TTL:                  60,
		Weight:               100,
		MonitorType:          MonitorTypeNone,
		SmartRoutingType:     SmartRoutingGeolocation,
		GeolocationLatitude:  &oldLat,
		GeolocationLongitude: &oldLon,
	}
	desired := current
	desired.GeolocationLatitude = &newLat
	desired.GeolocationLongitude = &newLon

	if !sameRecordIdentity(current, desired) {
		t.Fatal("record identity should not include geolocation coordinates")
	}
	if sameRecordConfig(current, desired) {
		t.Fatal("record config should detect geolocation coordinate changes")
	}
}

func TestReconcileRecordSetRetriesStaleBunnyRecordID(t *testing.T) {
	var getCount atomic.Int32
	var postCount atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/dnszone/123":
			recordID := int64(10)
			if getCount.Add(1) > 1 {
				recordID = 11
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"Id":123,"Domain":"edge.frameworks.network","Records":[{"Id":%d,"Type":0,"Name":"","Value":"203.0.113.10","Ttl":30}]}`, recordID)
		case r.Method == http.MethodPost && r.URL.Path == "/dnszone/123/records/10":
			postCount.Add(1)
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"ErrorKey":"dnszone.record_not_found","Field":"RecordId","Message":"The requested DNS zone record was not found"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/dnszone/123/records/11":
			postCount.Add(1)
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
	}))
	defer server.Close()

	client := NewClient("test-key")
	client.baseURL = server.URL

	err := client.ReconcileRecordSet(context.Background(), 123, "", RecordTypeA, []Record{{
		Value:  "203.0.113.10",
		TTL:    60,
		Weight: 100,
	}})
	if err != nil {
		t.Fatalf("ReconcileRecordSet returned error: %v", err)
	}
	if got := getCount.Load(); got != 2 {
		t.Fatalf("GET count = %d, want 2", got)
	}
	if got := postCount.Load(); got != 2 {
		t.Fatalf("POST count = %d, want 2", got)
	}
}

func TestReconcileRecordSetPromotesExistingRecordToGeographicRouting(t *testing.T) {
	var updates atomic.Int32
	latitude, longitude := 39.0, -77.0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/dnszone/123":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"Id":123,"Domain":"cdn.example.test","Records":[{"Id":10,"Type":0,"Name":"foghorn.acme","Value":"192.0.2.10","Ttl":60,"Weight":100,"SmartRoutingType":0}]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/dnszone/123/records/10":
			var record Record
			if callErr := json.NewDecoder(r.Body).Decode(&record); callErr != nil {
				t.Error(callErr)
			}
			if record.SmartRoutingType != SmartRoutingGeolocation || record.GeolocationLatitude == nil || record.GeolocationLongitude == nil || *record.GeolocationLatitude != latitude || *record.GeolocationLongitude != longitude {
				t.Errorf("existing alias was not promoted to GeoDNS: %+v", record)
			}
			updates.Add(1)
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("alias repair recreated or removed a record: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()
	client := NewClient("test-key")
	client.baseURL = server.URL
	if callErr := client.ReconcileRecordSet(t.Context(), 123, "foghorn.acme", RecordTypeA, []Record{{Name: "foghorn.acme", Value: "192.0.2.10", TTL: 60, Weight: 100, SmartRoutingType: SmartRoutingGeolocation, GeolocationLatitude: &latitude, GeolocationLongitude: &longitude}}); callErr != nil {
		t.Fatal(callErr)
	}
	if updates.Load() != 1 {
		t.Fatalf("existing provider record updates = %d, want 1", updates.Load())
	}
}

// Clearing a name succeeds only when Bunny no longer lists its records.
func TestReconcileRecordSetClearsARecordSet(t *testing.T) {
	for name, tc := range map[string]struct {
		status  int // answer of the first deletion
		gone    bool
		wantErr bool
	}{
		"deleted":                  {status: http.StatusNoContent, gone: true},
		"deleted by somebody else": {status: http.StatusNotFound, gone: true},
		"rate limit":               {status: http.StatusTooManyRequests, wantErr: true},
		"the server fails":         {status: http.StatusInternalServerError, wantErr: true},
		"the key was taken back":   {status: http.StatusUnauthorized, wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			var deleted atomic.Bool
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodDelete && r.URL.Path == "/dnszone/7/records/10" {
					deleted.Store(tc.gone)
					w.WriteHeader(tc.status)
					if tc.status == http.StatusNotFound {
						_, _ = w.Write([]byte(`{"ErrorKey":"dnszone.record_not_found","Field":"RecordId","Message":"not found"}`))
					}
					return
				}
				w.Header().Set("Content-Type", "application/json")
				if deleted.Load() {
					_, _ = w.Write([]byte(`{"Id":7,"Domain":"cdn.example.com","Records":[]}`))
					return
				}
				_, _ = w.Write([]byte(`{"Id":7,"Domain":"cdn.example.com","Records":[{"Id":10,"Type":0,"Name":"acme","Value":"203.0.113.10","Ttl":30}]}`))
			}))
			defer server.Close()
			client := NewClient("test-key")
			client.baseURL = server.URL
			if err := client.ReconcileRecordSet(t.Context(), 7, "acme", RecordTypeA, nil); (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, want failure %v", err, tc.wantErr)
			}
			if err := client.ReconcileRecordSet(t.Context(), 7, "acme", RecordTypeA, nil); (err != nil) != tc.wantErr {
				t.Fatalf("repeat: err = %v, want failure %v", err, tc.wantErr)
			}
		})
	}
}
