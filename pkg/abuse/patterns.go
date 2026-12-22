// Package abuse holds the seed patterns that mark media endpoints and stream
// titles as likely restreaming of rights-protected broadcasts. Foghorn's live
// evaluator and the operator CLI rules both read them, so a pattern added here
// changes live alerting and `frameworks admin signals --check` together.
package abuse

import (
	"net"
	"regexp"
	"slices"
	"strings"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/hostname"
)

// restreamHostPatterns are substrings of a host name that IPTV panels and
// restream relays use. A match is a strong signal on its own: these hosts
// resell broadcast channels, and a tenant pulling from or pushing to them is
// redistributing someone else's feed.
var restreamHostPatterns = []string{
	"xtream",   // Xtream Codes panels and their clones (xtreamcodes, xtream-ui, xtreamcast)
	"iptv",     // IPTV resellers and panels
	"stalker",  // Stalker/Ministra middleware portals
	"ministra", // Ministra middleware portals
	"smarters", // IPTV Smarters panels
	"xui.one",  // XUI.one panels
	"m3u",      // playlist relays (m3u, m3u8 hosts)
}

// MatchRestreamHost reports the seed pattern a host name contains, or "" when
// none does. The port and IPv6 brackets are ignored.
func MatchRestreamHost(host string) string {
	name := strings.ToLower(strings.TrimSpace(host))
	if h, _, err := net.SplitHostPort(name); err == nil {
		name = h
	}
	name = hostname.Comparable(name)
	if name == "" {
		return ""
	}
	for _, pattern := range restreamHostPatterns {
		if strings.Contains(name, pattern) {
			return pattern
		}
	}
	return ""
}

// titleKeyword is one broadcast or betting keyword and the expression that
// finds it as a whole word in a lower-cased title.
type titleKeyword struct {
	name string
	re   *regexp.Regexp
}

// titleKeywords name premium sports channels, events and cockfighting betting
// terms. A match is weak on its own because legitimate sports broadcasters use
// the same words; the evaluator raises severity only when a match coincides
// with a young or unverified account drawing an audience.
var titleKeywords = compileTitleKeywords(map[string]string{
	"bein":             `bein( ?sports?)?`,
	"sky sports":       `sky ?sports?`,
	"dazn":             `dazn`,
	"canal+":           `canal ?(\+|plus)`,
	"espn":             `espn\d?`,
	"ufc":              `ufc`,
	"vs":               `vs\.?`,
	"live tv":          `live ?tv`,
	"sabong":           `e?-?sabong`,
	"meron":            `meron`,
	"sabungan":         `sabungan`,
	"tnt sports":       `tnt ?sports?`,
	"bt sport":         `bt ?sports?`,
	"supersport":       `super ?sports?`,
	"fox sports":       `fox ?sports?`,
	"premier league":   `premier ?league`,
	"champions league": `champions ?league`,
	"la liga":          `la ?liga`,
	"serie a":          `serie ?a`,
	"ppv":              `ppv`,
	"wwe":              `wwe`,
	"nba league pass":  `nba ?league ?pass`,
	"ssc":              `ssc ?sports?`,
	"osn":              `osn( ?sports?)?`,
	"astro":            `astro ?(supersport|arena)`,
	"star sports":      `star ?sports?`,
	"ten sports":       `ten ?sports?`,
	"willow":           `willow ?(tv|cricket)`,
	"eurosport":        `eurosport ?\d?`,
})

func compileTitleKeywords(source map[string]string) []titleKeyword {
	out := make([]titleKeyword, 0, len(source))
	for name, expr := range source {
		out = append(out, titleKeyword{name: name, re: regexp.MustCompile(`(^|[^a-z0-9])` + expr + `($|[^a-z0-9+])`)})
	}
	return out
}

// MatchTitleKeywords returns the broadcast and betting keywords a stream title
// or name contains, sorted, or nil when it contains none.
func MatchTitleKeywords(texts ...string) []string {
	var found []string
	seen := map[string]bool{}
	for _, text := range texts {
		lower := strings.ToLower(text)
		if strings.TrimSpace(lower) == "" {
			continue
		}
		for _, keyword := range titleKeywords {
			if !seen[keyword.name] && keyword.re.MatchString(lower) {
				seen[keyword.name] = true
				found = append(found, keyword.name)
			}
		}
	}
	slices.Sort(found)
	return found
}
