package control

// DVRStopDispatchHint wakes the existing recovery worker after a committed stop.
// The database remains authoritative when hints are dropped or the process exits.
type DVRStopDispatchHint struct {
	Claims     []DVRStopClaim
	TenantID   string
	Generation string
}

// The buffer holds one hint for each publisher that can end at once when an edge is lost.
var dvrStopDispatchHints = make(chan DVRStopDispatchHint, 4096)

func DVRStopDispatchHints() <-chan DVRStopDispatchHint { return dvrStopDispatchHints }

func QueueDVRStopClaims(tenantID string, claims []DVRStopClaim) {
	if len(claims) == 0 {
		return
	}
	queueDVRStopDispatch(DVRStopDispatchHint{TenantID: tenantID, Claims: append([]DVRStopClaim(nil), claims...)})
}

func QueueDVRStopsForGeneration(tenantID, generation string) {
	if tenantID == "" || generation == "" {
		return
	}
	queueDVRStopDispatch(DVRStopDispatchHint{TenantID: tenantID, Generation: generation})
}

func queueDVRStopDispatch(hint DVRStopDispatchHint) {
	select {
	case dvrStopDispatchHints <- hint:
	default:
	}
}
