package templates

import (
	"strings"
	"testing"
)

// The Mist trigger handlers on Helmsman's 18007 trust their caller to be the
// local MistServer: a forged STREAM_END, RECORDING_SEGMENT or USER_NEW would be
// forwarded to Foghorn as this node's own. No public edge Caddyfile may route a
// path to them, before activation (these bootstrap files) or after it.
func TestEdgeBootstrapCaddyfilesDoNotExposeHelmsmanWebhooks(t *testing.T) {
	t.Parallel()
	for _, path := range []string{
		"cli/internal/templates/edge/Caddyfile.tmpl",
		"edge/rootfs/etc/frameworks/templates/Caddyfile.bootstrap",
		"ansible/collections/ansible_collections/frameworks/infra/roles/edge/templates/Caddyfile.native.j2",
	} {
		content := readFile(t, repositoryPath(t, path))
		if strings.Contains(content, "/webhooks") {
			t.Errorf("%s routes /webhooks to Helmsman's Mist trigger handlers from the public listener", path)
		}
	}
}
