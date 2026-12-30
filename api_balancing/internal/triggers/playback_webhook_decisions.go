package triggers

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"sync"
	"time"
)

// playbackWebhookDecisionTTL is how long a PLAY_REWRITE request reuses the
// customer webhook's answer for the same viewer request. A player waiting on a
// starting source retries about once a second and polls stream info at a
// similar rate, so 30 seconds turns those into at most two calls a minute per
// viewer while a policy change still reaches waiting viewers within half a
// minute. USER_NEW reuses an answer only for a play whose PLAY_REWRITE applied
// the policy to that same request (mist.PlayRewriteDecidesPlayback); any other
// media session is admitted on a fresh decision.
const playbackWebhookDecisionTTL = 30 * time.Second

// playbackWebhookDecisionMaxEntries bounds the memory a burst of distinct
// viewers can hold; past it the oldest answers are dropped first.
const playbackWebhookDecisionMaxEntries = 10000

type playbackWebhookDecisionReuseKey struct{}

// withPlaybackWebhookDecisionReuse marks an evaluation whose webhook answer
// may be served from, and stored in, the processor's decision cache.
func withPlaybackWebhookDecisionReuse(ctx context.Context) context.Context {
	return context.WithValue(ctx, playbackWebhookDecisionReuseKey{}, true)
}

func playbackWebhookDecisionReuse(ctx context.Context) bool {
	reuse, ok := ctx.Value(playbackWebhookDecisionReuseKey{}).(bool)
	return ok && reuse
}

type playbackWebhookPlayDecisionKey struct{}

// withPlaybackWebhookPlayDecision marks the USER_NEW of a play whose
// PLAY_REWRITE applied the playback policy: the webhook answer that request
// got, stored without a session id, decides the session, so the customer is
// asked once per play.
func withPlaybackWebhookPlayDecision(ctx context.Context) context.Context {
	return context.WithValue(ctx, playbackWebhookPlayDecisionKey{}, true)
}

func playbackWebhookPlayDecision(ctx context.Context) bool {
	reuse, ok := ctx.Value(playbackWebhookPlayDecisionKey{}).(bool)
	return ok && reuse
}

type playbackWebhookDecision struct {
	allowed bool
	status  int
	reason  string
	expires time.Time
}

type playbackWebhookDecisionSlot struct {
	key     string
	expires time.Time
}

// playbackWebhookDecisionCache holds customer webhook answers by request
// identity. Entries share one TTL, so insertion order is expiry order and
// eviction pops from the front.
type playbackWebhookDecisionCache struct {
	mu      sync.Mutex
	now     func() time.Time
	ttl     time.Duration
	max     int
	entries map[string]playbackWebhookDecision
	order   []playbackWebhookDecisionSlot
}

func newPlaybackWebhookDecisionCache() *playbackWebhookDecisionCache {
	return &playbackWebhookDecisionCache{
		now:     time.Now,
		ttl:     playbackWebhookDecisionTTL,
		max:     playbackWebhookDecisionMaxEntries,
		entries: make(map[string]playbackWebhookDecision),
	}
}

func (c *playbackWebhookDecisionCache) get(key string) (playbackWebhookDecision, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	d, ok := c.entries[key]
	if !ok || !c.now().Before(d.expires) {
		return playbackWebhookDecision{}, false
	}
	return d, true
}

func (c *playbackWebhookDecisionCache) put(key string, d playbackWebhookDecision) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	d.expires = now.Add(c.ttl)
	for len(c.order) > 0 && (!now.Before(c.order[0].expires) || len(c.entries) >= c.max || len(c.order) >= c.max) {
		c.dropFront()
	}
	c.entries[key] = d
	c.order = append(c.order, playbackWebhookDecisionSlot{key: key, expires: d.expires})
}

// dropFront removes the oldest slot and its entry, unless the key was stored
// again since and the entry belongs to the newer slot.
func (c *playbackWebhookDecisionCache) dropFront() {
	slot := c.order[0]
	c.order = c.order[1:]
	if d, ok := c.entries[slot.key]; ok && d.expires.Equal(slot.expires) {
		delete(c.entries, slot.key)
	}
}

// playbackWebhookDecisionKey hashes everything that decides the webhook's
// answer: the stream and tenant, the policy's URL, secret and context, and
// every viewer field the request body carries except its timestamp.
func playbackWebhookDecisionKey(fields ...string) string {
	h := sha256.New()
	var n [8]byte
	for _, f := range fields {
		binary.BigEndian.PutUint64(n[:], uint64(len(f)))
		h.Write(n[:])
		h.Write([]byte(f))
	}
	return hex.EncodeToString(h.Sum(nil))
}
