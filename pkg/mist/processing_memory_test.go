package mist

import (
	"encoding/json"
	"fmt"
	"testing"
)

func memoryTestLadder(t *testing.T) string {
	t.Helper()
	var processes []map[string]any
	for _, height := range []int{2160, 1440, 1080, 720, 480, 360} {
		processes = append(processes, map[string]any{"process": "AV", "codec": "H264", "resolution": fmt.Sprintf("0x%d", height)})
	}
	processes = append(processes, map[string]any{"process": "Thumbs"}, map[string]any{"process": "AV", "codec": "AAC"}, map[string]any{"process": "AV", "codec": "opus"})
	encoded, err := json.Marshal(processes)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

func TestMemoryPlanKeepsQualityAndParallelismOnAmpleNode(t *testing.T) {
	plan, err := PlanProcessingMemory(memoryTestLadder(t), SourceMediaInfo{Width: 3840, Height: 2160}, 24*1024*processingMiB, 16)
	if err != nil || !plan.Fits {
		t.Fatalf("ample-node plan: %+v %v", plan, err)
	}
	var processes []map[string]any
	if err = json.Unmarshal([]byte(plan.ProcessesJSON), &processes); err != nil {
		t.Fatal(err)
	}
	if processOptionInt(processes[0], "encode_threads", 0) < 8 {
		t.Fatalf("largest rung lost parallelism: %s", plan.ProcessesJSON)
	}
	for _, process := range processes {
		if _, overridden := process["lookahead"]; overridden {
			t.Fatalf("ample memory unnecessarily changed preset quality: %s", plan.ProcessesJSON)
		}
	}
}

func TestMemoryPlanFitsConstrainedNodeWithoutBlanketLookaheadRemoval(t *testing.T) {
	const budget = 2560 * processingMiB
	plan, err := PlanProcessingMemory(memoryTestLadder(t), SourceMediaInfo{Width: 3840, Height: 2160}, budget, 2)
	if err != nil || !plan.Fits || plan.Bytes > budget {
		t.Fatalf("3 GiB local plan: %+v %v", plan, err)
	}
	var processes []map[string]any
	if err = json.Unmarshal([]byte(plan.ProcessesJSON), &processes); err != nil {
		t.Fatal(err)
	}
	if processLookahead(processes[5]) == 0 {
		t.Fatalf("smallest rung lost lookahead despite fitting: %s", plan.ProcessesJSON)
	}
}

func TestMemoryPlanRejectsLocalLadderThatNodeCannotFit(t *testing.T) {
	plan, err := PlanProcessingMemory(memoryTestLadder(t), SourceMediaInfo{Width: 3840, Height: 2160}, 512*processingMiB, 2)
	if err != nil || plan.Fits {
		t.Fatalf("oversized local work admitted: %+v %v", plan, err)
	}
}

func TestDecodeConcurrencyFollowsSourceAcrossAllRungs(t *testing.T) {
	plan, err := PlanProcessingMemory(memoryTestLadder(t), SourceMediaInfo{Width: 3840, Height: 2160}, 24*1024*processingMiB, 16)
	if err != nil || !plan.Fits {
		t.Fatalf("plan: %+v %v", plan, err)
	}
	var processes []map[string]any
	if err = json.Unmarshal([]byte(plan.ProcessesJSON), &processes); err != nil {
		t.Fatal(err)
	}
	for _, p := range processes {
		if p["codec"] == "H264" && processOptionInt(p, "decode_threads", 0) <= 1 {
			t.Fatalf("4K decoder throttled by output rung %v: %s", p["resolution"], plan.ProcessesJSON)
		}
	}
}

// An unconfigured node runs half its CPUs' worth of processing jobs, no more
// than its processing memory budget holds, and always at least one.
func TestDefaultProcessingSlots(t *testing.T) {
	const gib = uint64(1024 * 1024 * 1024)
	for _, tc := range []struct {
		cpus   int
		memory uint64
		want   int
	}{
		{cpus: 8, memory: 32 * gib, want: 4},
		{cpus: 32, memory: 8 * gib, want: 6},
		{cpus: 1, memory: 32 * gib, want: 1},
		{cpus: 16, memory: 512 * 1024 * 1024, want: 1},
		{cpus: 12, memory: 0, want: 6},
	} {
		if got := DefaultProcessingSlots(tc.cpus, tc.memory); got != tc.want {
			t.Errorf("DefaultProcessingSlots(%d, %d) = %d, want %d", tc.cpus, tc.memory, got, tc.want)
		}
	}
}
