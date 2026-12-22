package pullsource

import "testing"

func TestClassifyJudgesTheNormalizedHost(t *testing.T) {
	for _, uri := range []string{
		"rtsp://db\u3002internal/cam", "rtsp://\uff4cocalhost/cam", "rtsp://\uff1127.0.0.1/cam", "rtsp://169.254\uff0e169.254/cam",
		"srt://node\uff61frameworks.network:9000", "rtsp://loc\u00adalhost/cam", "rtsp://exam\u200dple.example/cam",
	} {
		if class, _ := Classify(uri); class != ClassBlocked {
			t.Errorf("Classify(%+q) = %s, want blocked", uri, class)
		}
	}
	if class, _ := Classify("rtsp://10.0.0\uff0e8/cam"); class != ClassPrivate {
		t.Errorf("full-width private address = %s, want private", class)
	}
	if class, err := Classify("rtsp://m\u00fcnchen.example/cam"); class != ClassPublic || err != nil {
		t.Errorf("internationalized host = %s, %v; want public", class, err)
	}
}
