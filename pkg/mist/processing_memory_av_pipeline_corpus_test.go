package mist

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// Admission must cost every process at or above what the MistProcAV of the FFmpeg
// node pipeline (gop_unit "ms") was measured to hold, one process per rendition
// as this platform runs them (testdata/processing_memory_20261222.json).
// The corpus ran libx264 sliced for zerolatency, or with frame threads and a
// 10-frame lookahead (the la10 cases); an H264 process that reaches that
// MistProcAV through AdaptAVOptions runs frame threads without a lookahead,
// which the la10 cases bound.
func TestProcessingMemoryEstimateCoversNodePipelineMistCorpus(t *testing.T) {
	encoded, err := os.ReadFile(filepath.Join("testdata", "processing_memory_20261222.json"))
	if err != nil {
		t.Fatal(err)
	}
	var corpus struct {
		AllRecordingsValidated bool `json:"all_recordings_validated"`
		Cases                  []struct {
			Name               string          `json:"case"`
			Source             SourceMediaInfo `json:"source"`
			Tracks             []TrackInfo     `json:"tracks"`
			Processes          json.RawMessage `json:"processes"`
			ObservedBytes      uint64          `json:"observed_process_bytes"`
			RecordingValidated bool            `json:"recording_validated"`
		} `json:"cases"`
	}
	if err = json.Unmarshal(encoded, &corpus); err != nil {
		t.Fatal(err)
	}
	if !corpus.AllRecordingsValidated || len(corpus.Cases) != 36 {
		t.Fatal("node pipeline calibration needs all 36 completed recordings")
	}
	for _, sample := range corpus.Cases {
		t.Run(sample.Name, func(t *testing.T) {
			if !sample.RecordingValidated || sample.ObservedBytes == 0 {
				t.Fatal("measurement lacks a validated recording")
			}
			estimate, err := EstimateProcessingMemory(string(sample.Processes), sample.Source, sample.Tracks...)
			if err != nil {
				t.Fatal(err)
			}
			if ratio := float64(estimate) / float64(sample.ObservedBytes); ratio < 1 {
				t.Fatalf("admission estimate %d is below the node pipeline MistProcAV's measured peak %d (%.3f)", estimate, sample.ObservedBytes, ratio)
			} else {
				t.Logf("admission estimate / node pipeline measured peak = %.3f", ratio)
			}
		})
	}
}
