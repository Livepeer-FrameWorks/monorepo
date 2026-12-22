package restream

import (
	"context"
	"errors"
	"net"
	"testing"
)

func TestDestinationPolicyJudgesTheNormalizedHost(t *testing.T) {
	policy := PublicDestinationPolicy()
	for _, host := range []string{
		"\uff4cocalhost", "\uff1127.0.0.1", "127\u30020\u30020\u30021", "\uff11\uff10.0.0.8", "metadata\u3002google\uff0einternal",
		"db\u3002internal", "loc\u00adalhost", "printer\uff61local", "2130706433\u3002", "exam\u200dple.example",
	} {
		if err := policy.ValidateHost(host); err == nil {
			t.Errorf("ValidateHost(%+q) accepted the host", host)
		}
		if _, err := ParsePushTargetURI("rtmp://"+host+"/live/key", policy); err == nil {
			t.Errorf("ParsePushTargetURI accepted a target on %+q", host)
		}
	}
	for _, host := range []string{"m\u00fcnchen.example", "xn--mnchen-3ya.example", "live_1.example"} {
		if err := policy.ValidateHost(host); err != nil {
			t.Errorf("ValidateHost(%+q) = %v", host, err)
		}
	}
}

func TestWebhookURLHostIsNormalized(t *testing.T) {
	policy := WebhookDestinationPolicy(true)
	policy.PlatformAddress = nil
	var asked string
	policy.LookupIP = func(_ context.Context, host string) ([]net.IP, error) {
		asked = host
		return []net.IP{net.ParseIP("93.184.216.34")}, nil
	}
	for _, host := range []string{"bosun\u3002internal", "api\uff0eframeworks.network", "\uff4cocalhost", "frame\u00adworks.network", "exam\u200dple.example"} {
		if got, err := ValidateWebhookURL(context.Background(), policy, "https://"+host+"/hook"); !errors.Is(err, ErrInvalidWebhookURL) {
			t.Errorf("ValidateWebhookURL on %+q = %q, %v; want refused", host, got, err)
		}
	}
	got, err := ValidateWebhookURL(context.Background(), policy, "https://m\u00fcnchen\u3002example:8443/hook?a=\u00fc")
	if err != nil || got != "https://xn--mnchen-3ya.example:8443/hook?a=\u00fc" || asked != "xn--mnchen-3ya.example" {
		t.Errorf("ValidateWebhookURL = %q, %v (looked up %q)", got, err, asked)
	}
}
