package triggers

import (
	"context"
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/auth"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// An operator probing a protected asset carries an operator viewer grant for
// that asset; the edge admits that viewer, and only for that asset: never for
// another artifact or a live stream, and never once the signing secret changed.
func TestOperatorViewerGrantAdmitsAProtectedAssetToItsOperator(t *testing.T) {
	secret := []byte("platform-secret")
	SetOperatorViewerGrantSecret(secret)
	t.Cleanup(func() { SetOperatorViewerGrantSecret(nil) })
	grant, _, err := auth.GenerateOperatorViewerGrant("chapterhash", "tenant-a", "operator-1", 0, secret)
	if err != nil {
		t.Fatal(err)
	}
	p := testPlaybackAuthProcessor()
	protected := func(hash string) streamContext {
		return streamContext{RequiresAuthKnown: true, RequiresAuth: true, ArtifactHash: hash}
	}
	viewer := func() *ipcpb.ViewerConnectTrigger {
		return &ipcpb.ViewerConnectTrigger{RequestUrl: "https://edge.example/chapterhash/index.m3u8?fwjwt=" + grant, SessionId: "s1"}
	}
	got, err := p.enforcePlaybackPolicy(context.Background(), "chapterhash", protected("chapterhash"), viewer())
	if err != nil || got != "true" {
		t.Fatalf("protected asset with its operator viewer grant: %q, %v", got, err)
	}
	for name, tc := range map[string]struct {
		internal string
		marker   streamContext
	}{
		"another artifact":                   {"otherhash", protected("otherhash")},
		"a live stream":                      {"chapterhash", protected("")},
		"a live stream of the same name":     {"chapterhash", streamContext{RequiresAuthKnown: true, RequiresAuth: true}},
		"a stream whose artifact is another": {"chapterhash", protected("otherhash")},
	} {
		if got, _ = p.enforcePlaybackPolicy(context.Background(), tc.internal, tc.marker, viewer()); got != "false" {
			t.Errorf("%s with the grant: %q, want refused", name, got)
		}
	}
	SetOperatorViewerGrantSecret([]byte("rotated"))
	if got, _ = p.enforcePlaybackPolicy(context.Background(), "chapterhash", protected("chapterhash"), viewer()); got != "false" {
		t.Fatalf("grant signed with another secret: %q, want refused", got)
	}
}
