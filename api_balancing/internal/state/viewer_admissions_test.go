package state

import (
	"context"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	goredis "github.com/redis/go-redis/v9"
)

// An admission vouches only for its own tenant, node and session, until the
// retention ends. Under HA another replica, which never saw the USER_NEW,
// reads it from Redis; an unreadable Redis is an error, not a "no".
func TestViewerAdmissionBindsTenantNodeAndSession(t *testing.T) {
	ctx := context.Background()
	server := miniredis.RunT(t)
	now := time.Now()
	server.SetTime(now)
	client := goredis.NewClient(&goredis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = client.Close() })

	admitting := NewTenantCapacityManager()
	admitting.EnableRedisSync(client, "cell")
	admitting.now = func() time.Time { return now }
	if err := admitting.RecordViewerAdmission(ctx, "tenant", "node", "session"); err != nil {
		t.Fatal(err)
	}

	other := NewTenantCapacityManager()
	other.EnableRedisSync(client, "cell")
	other.now = func() time.Time { return now }
	for _, c := range []struct {
		tenant, node, session string
		want                  bool
	}{
		{"tenant", "node", "session", true},
		{"other-tenant", "node", "session", false},
		{"tenant", "other-node", "session", false},
		{"tenant", "node", "other-session", false},
	} {
		for name, m := range map[string]*TenantCapacityManager{"admitting": admitting, "other replica": other} {
			got, err := m.ViewerAdmitted(ctx, c.tenant, c.node, c.session)
			if err != nil || got != c.want {
				t.Fatalf("%s: ViewerAdmitted(%s, %s, %s) = %v, %v; want %v", name, c.tenant, c.node, c.session, got, err, c.want)
			}
		}
	}

	later := now.Add(viewerAdmissionRetention + time.Second)
	other.now = func() time.Time { return later }
	if got, err := other.ViewerAdmitted(ctx, "tenant", "node", "session"); err != nil || got {
		t.Fatalf("admission outlived its retention: %v %v", got, err)
	}

	server.Close()
	if _, err := other.ViewerAdmitted(ctx, "tenant", "node", "session"); err == nil {
		t.Fatal("an unreachable Redis answered as if no admission existed")
	}
}
