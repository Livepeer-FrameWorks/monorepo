package ingestsession

import "testing"

func TestEndEventIDIsStable(t *testing.T) {
	const session = "88be0ca6-5bcf-44b0-a877-a7ffd9c9156c"
	// The STREAM_END id a deployed Foghorn gave this session.
	const want = "41ab9ce3-2d22-5474-b145-83b01cc043bd"
	if got := EndEventID(session); got != want {
		t.Fatalf("EndEventID(%s) = %s, want %s", session, got, want)
	}
}
