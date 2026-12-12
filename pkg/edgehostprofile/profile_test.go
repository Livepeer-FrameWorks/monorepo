package edgehostprofile

import (
	"slices"
	"strings"
	"testing"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"google.golang.org/protobuf/proto"
)

func TestDesiredProfileIsValidAndReservesEveryFixedEdgeListener(t *testing.T) {
	p := Desired()
	if err := Validate(p); err != nil {
		t.Fatalf("Desired() is invalid: %v", err)
	}
	if !p.GetDisableMulticastResolution() {
		t.Error("Desired() leaves multicast name resolution on")
	}
	// The listeners the prod doctor found inside the source-port range.
	for _, port := range []uint32{18007, 18017, 18203} {
		if !slices.Contains(p.GetReservedPorts(), port) {
			t.Errorf("Desired() does not reserve %d", port)
		}
	}
	if p.GetLocalPortRangeLow() != 32768 || p.GetLocalPortRangeHigh() != 60999 {
		t.Errorf("source-port range %d-%d, want the kernel default node_tuning writes", p.GetLocalPortRangeLow(), p.GetLocalPortRangeHigh())
	}
}

func TestValidateRefusesProfilesTheHelperMustNotApply(t *testing.T) {
	valid := Desired()
	for name, mutate := range map[string]func(*ipcpb.EdgeHostProfile){
		"revision 0":              func(p *ipcpb.EdgeHostProfile) { p.Revision = 0 },
		"range below 1024":        func(p *ipcpb.EdgeHostProfile) { p.LocalPortRangeLow = 80 },
		"range above 65535":       func(p *ipcpb.EdgeHostProfile) { p.LocalPortRangeHigh = 70000 },
		"empty range":             func(p *ipcpb.EdgeHostProfile) { p.LocalPortRangeHigh = p.LocalPortRangeLow },
		"reserved port 0":         func(p *ipcpb.EdgeHostProfile) { p.ReservedPorts = []uint32{0, 80} },
		"reserved port too large": func(p *ipcpb.EdgeHostProfile) { p.ReservedPorts = []uint32{80, 65536} },
		"unsorted reserved ports": func(p *ipcpb.EdgeHostProfile) { p.ReservedPorts = []uint32{443, 80} },
		"duplicate reserved port": func(p *ipcpb.EdgeHostProfile) { p.ReservedPorts = []uint32{80, 80} },
		"too many reserved ports": func(p *ipcpb.EdgeHostProfile) {
			p.ReservedPorts = nil
			for port := uint32(2000); port < 2000+maxReservedPorts+1; port++ {
				p.ReservedPorts = append(p.ReservedPorts, port)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			p := proto.CloneOf(valid)
			mutate(p)
			if err := Validate(p); err == nil {
				t.Fatal("Validate accepted it")
			}
		})
	}
	if err := Validate(nil); err == nil || !strings.Contains(err.Error(), "no host profile") {
		t.Fatalf("Validate(nil) = %v", err)
	}
}

func TestClassifyNeverTakesAMissingAcknowledgementForSuccess(t *testing.T) {
	status := func(state ipcpb.EdgeHostProfileState, desired, applied uint32) *ipcpb.EdgeHostProfileStatus {
		return &ipcpb.EdgeHostProfileStatus{State: state, DesiredRevision: desired, AppliedRevision: applied}
	}
	const (
		applied     = ipcpb.EdgeHostProfileState_EDGE_HOST_PROFILE_STATE_APPLIED
		pending     = ipcpb.EdgeHostProfileState_EDGE_HOST_PROFILE_STATE_PENDING
		failed      = ipcpb.EdgeHostProfileState_EDGE_HOST_PROFILE_STATE_FAILED
		unsupported = ipcpb.EdgeHostProfileState_EDGE_HOST_PROFILE_STATE_UNSUPPORTED
	)
	for name, tc := range map[string]struct {
		desired uint32
		status  *ipcpb.EdgeHostProfileStatus
		want    State
	}{
		"older Helmsman":                     {desired: 2, status: nil, want: StateNotReported},
		"applied the desired revision":       {desired: 2, status: status(applied, 2, 2), want: StateApplied},
		"applied a newer revision":           {desired: 2, status: status(applied, 3, 3), want: StateApplied},
		"applied an older revision only":     {desired: 2, status: status(applied, 1, 1), want: StatePending},
		"helper still working":               {desired: 2, status: status(pending, 2, 1), want: StatePending},
		"failed the desired revision":        {desired: 2, status: status(failed, 2, 1), want: StateFailed},
		"failed an older revision":           {desired: 2, status: status(failed, 1, 0), want: StatePending},
		"no helper":                          {desired: 2, status: status(unsupported, 2, 0), want: StateUnsupported},
		"unspecified state, nothing applied": {desired: 2, status: &ipcpb.EdgeHostProfileStatus{}, want: StatePending},
		"desired 0 is never applied":         {desired: 0, status: status(applied, 0, 0), want: StatePending},
	} {
		t.Run(name, func(t *testing.T) {
			if got := Classify(tc.desired, tc.status); got != tc.want {
				t.Fatalf("Classify = %s, want %s", got, tc.want)
			}
		})
	}
}
