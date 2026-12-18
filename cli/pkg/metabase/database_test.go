package metabase

import (
	"bytes"
	"context"
	"net/http"
	"strings"
	"testing"
)

func testClickHouseConnection() ClickHouseConnection {
	return ClickHouseConnection{Host: "clickhouse-eu-1.internal", Port: 8123, User: "frameworks_analytics", DBName: "periscope", Password: "analytics-secret"}
}

func testAccess(client *http.Client) Access {
	return Access{BaseURL: "http://metabase.local", APIKey: "key", HTTPClient: client}
}

func TestEnsureClickHouseDatabaseCreatesMissingDatabase(t *testing.T) {
	var created map[string]any
	client := fakeHTTPClient(func(req *http.Request) (*http.Response, error) {
		switch {
		case req.Method == http.MethodGet && req.URL.Path == "/api/database":
			return jsonResponse(http.StatusOK, map[string]any{"data": []map[string]any{{"id": 1, "name": "Sample Database"}}})
		case req.Method == http.MethodPost && req.URL.Path == "/api/database":
			decodeBody(t, req.Body, &created)
			return jsonResponse(http.StatusOK, map[string]any{"id": 5})
		default:
			return jsonResponse(http.StatusNotFound, map[string]any{})
		}
	})

	id, err := EnsureClickHouseDatabase(context.Background(), testAccess(client), "FrameWorks ClickHouse", 0, testClickHouseConnection(), false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if id != 5 || created["name"] != "FrameWorks ClickHouse" || created["engine"] != "clickhouse" {
		t.Fatalf("id=%d created=%#v", id, created)
	}
	details := created["details"].(map[string]any)
	if details["host"] != "clickhouse-eu-1.internal" || details["port"] != float64(8123) || details["user"] != "frameworks_analytics" || details["dbname"] != "periscope" || details["password"] != "analytics-secret" {
		t.Fatalf("created details = %#v", details)
	}
}

func TestEnsureClickHouseDatabaseDryRunCreatesNothing(t *testing.T) {
	var writes int
	client := fakeHTTPClient(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodGet {
			writes++
		}
		return jsonResponse(http.StatusOK, map[string]any{"data": []map[string]any{}})
	})
	var out bytes.Buffer
	id, err := EnsureClickHouseDatabase(context.Background(), testAccess(client), "FrameWorks ClickHouse", 0, testClickHouseConnection(), true, &out)
	if err != nil || id != 0 || writes != 0 || !strings.Contains(out.String(), `create database "FrameWorks ClickHouse"`) {
		t.Fatalf("id=%d err=%v writes=%d out=%q", id, err, writes, out.String())
	}
}

func TestInspectClickHouseDatabaseComparesStoredDetails(t *testing.T) {
	tests := []struct {
		name      string
		database  map[string]any
		wantDrift string
		wantErr   string
	}{
		{
			name:     "port stored as a string and host in another case match",
			database: map[string]any{"id": 2, "name": "FrameWorks ClickHouse", "engine": "clickhouse", "details": map[string]any{"host": "ClickHouse-EU-1.internal", "port": "8123", "user": "frameworks_analytics", "dbname": "periscope"}},
		},
		{
			name:      "every drifted field is named",
			database:  map[string]any{"id": 2, "name": "FrameWorks ClickHouse", "engine": "clickhouse", "details": map[string]any{"host": "10.88.112.204", "port": 9000, "user": "default"}},
			wantDrift: "host 10.88.112.204 -> clickhouse-eu-1.internal, port 9000 -> 8123, user default -> frameworks_analytics, dbname (unset) -> periscope",
		},
		{
			name:     "another engine under the name is refused",
			database: map[string]any{"id": 2, "name": "FrameWorks ClickHouse", "engine": "postgres", "details": map[string]any{}},
			wantErr:  `uses engine "postgres"`,
		},
		{
			name:     "details hidden from a non-admin key",
			database: map[string]any{"id": 2, "name": "FrameWorks ClickHouse", "engine": "clickhouse"},
			wantErr:  "not in Metabase's Administrators group",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := fakeHTTPClient(func(req *http.Request) (*http.Response, error) {
				switch req.URL.Path {
				case "/api/database":
					return jsonResponse(http.StatusOK, map[string]any{"data": []map[string]any{{"id": 2, "name": "FrameWorks ClickHouse"}}})
				case "/api/database/2":
					return jsonResponse(http.StatusOK, tt.database)
				default:
					return jsonResponse(http.StatusNotFound, map[string]any{})
				}
			})
			state, err := InspectClickHouseDatabase(context.Background(), testAccess(client), "FrameWorks ClickHouse", 0, testClickHouseConnection())
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !state.Found || state.ID != 2 || state.DriftSummary() != tt.wantDrift {
				t.Fatalf("state = %+v drift %q, want %q", state, state.DriftSummary(), tt.wantDrift)
			}
		})
	}
}
