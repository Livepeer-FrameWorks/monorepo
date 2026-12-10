package handlers

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"net/url"
	"strings"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// sidecarReadParam carries Helmsman's read marker on the stream info requests
// it makes of its own Mist. Mist runs PLAY_REWRITE for them like for a viewer,
// and Foghorn applies the stream's playback policy to stream info; the marker
// tells Foghorn the request is Helmsman's own read, which has no viewer
// credential or origin to present.
const sidecarReadParam = "fwsidecar"

// sidecarReadMarker is drawn once per process. It reaches only the local Mist
// and comes back in its trigger, so a viewer cannot learn or present it.
var sidecarReadMarker = newSidecarReadMarker()

func newSidecarReadMarker() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("sidecar read marker: " + err.Error())
	}
	return hex.EncodeToString(b[:])
}

// withSidecarReadMarker returns rawQuery with Helmsman's read marker added.
func withSidecarReadMarker(rawQuery string) string {
	marker := sidecarReadParam + "=" + sidecarReadMarker
	if rawQuery == "" {
		return marker
	}
	return rawQuery + "&" + marker
}

// claimSidecarRead marks a PLAY_REWRITE as Helmsman's own read when its
// request URL carries exactly this process's marker, and removes the marker
// from the URL either way so it is never forwarded or recorded.
func claimSidecarRead(play *ipcpb.ViewerResolveTrigger) {
	if play == nil || !strings.Contains(play.GetRequestUrl(), sidecarReadParam) {
		return
	}
	u, err := url.Parse(play.GetRequestUrl())
	if err != nil {
		return
	}
	values, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return
	}
	markers, ok := values[sidecarReadParam]
	if !ok {
		return
	}
	play.SidecarRead = len(markers) == 1 && subtle.ConstantTimeCompare([]byte(markers[0]), []byte(sidecarReadMarker)) == 1
	values.Del(sidecarReadParam)
	u.RawQuery = values.Encode()
	play.RequestUrl = u.String()
}
