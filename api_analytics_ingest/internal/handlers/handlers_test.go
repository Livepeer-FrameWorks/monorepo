package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	dbsql "github.com/Livepeer-FrameWorks/monorepo/pkg/database/sql"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/kafka"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"

	"github.com/ClickHouse/clickhouse-go/v2/lib/column"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

func TestMax64(t *testing.T) {
	cases := []struct {
		name     string
		first    int64
		second   int64
		expected int64
	}{
		{name: "first larger", first: 10, second: 2, expected: 10},
		{name: "second larger", first: -4, second: 8, expected: 8},
		{name: "equal", first: 5, second: 5, expected: 5},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := max64(tc.first, tc.second); got != tc.expected {
				t.Fatalf("max64(%d, %d) = %d, want %d", tc.first, tc.second, got, tc.expected)
			}
		})
	}
}

func TestNilIfZeroFloat32(t *testing.T) {
	cases := []struct {
		name     string
		input    float32
		expected *float32
	}{
		{name: "zero", input: 0, expected: nil},
		{name: "non-zero", input: 1.25, expected: float32Ptr(1.25)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := nilIfZeroFloat32(tc.input)
			assertInterfaceValue(t, got, tc.expected)
		})
	}
}

func TestNilIfZeroBool(t *testing.T) {
	cases := []struct {
		name     string
		input    bool
		expected *bool
	}{
		{name: "false", input: false, expected: nil},
		{name: "true", input: true, expected: boolPtr(true)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := nilIfZeroBool(tc.input)
			assertInterfaceValue(t, got, tc.expected)
		})
	}
}

func TestNilIfZeroUint64(t *testing.T) {
	cases := []struct {
		name     string
		input    uint64
		expected *uint64
	}{
		{name: "zero", input: 0, expected: nil},
		{name: "non-zero", input: 42, expected: uint64Ptr(42)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := nilIfZeroUint64(tc.input)
			assertInterfaceValue(t, got, tc.expected)
		})
	}
}

func TestNilIfZeroUint32(t *testing.T) {
	cases := []struct {
		name     string
		input    uint32
		expected *uint32
	}{
		{name: "zero", input: 0, expected: nil},
		{name: "non-zero", input: 7, expected: uint32Ptr(7)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := nilIfZeroUint32(tc.input)
			assertInterfaceValue(t, got, tc.expected)
		})
	}
}

func TestNilIfEmptyString(t *testing.T) {
	cases := []struct {
		name     string
		input    string
		expected *string
	}{
		{name: "empty", input: "", expected: nil},
		{name: "non-empty", input: "value", expected: stringPtr("value")},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := nilIfEmptyString(tc.input)
			assertInterfaceValue(t, got, tc.expected)
		})
	}
}

func TestParseUUID(t *testing.T) {
	valid := uuid.New()
	cases := []struct {
		name     string
		input    string
		expected uuid.UUID
	}{
		{name: "empty", input: "", expected: uuid.Nil},
		{name: "invalid", input: "not-a-uuid", expected: uuid.Nil},
		{name: "valid", input: valid.String(), expected: valid},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseUUID(tc.input); got != tc.expected {
				t.Fatalf("parseUUID(%q) = %s, want %s", tc.input, got, tc.expected)
			}
		})
	}
}

func TestParseUUIDOrNil(t *testing.T) {
	valid := uuid.New()
	cases := []struct {
		name     string
		input    string
		expected *uuid.UUID
	}{
		{name: "empty", input: "", expected: nil},
		{name: "invalid", input: "nope", expected: nil},
		{name: "nil uuid", input: uuid.Nil.String(), expected: nil},
		{name: "valid", input: valid.String(), expected: uuidPtr(valid)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := parseUUIDOrNil(tc.input)
			assertInterfaceValue(t, got, tc.expected)
		})
	}
}

func TestIsValidUUIDString(t *testing.T) {
	valid := uuid.New().String()
	cases := []struct {
		name     string
		input    string
		expected bool
	}{
		{name: "empty", input: "", expected: false},
		{name: "invalid", input: "invalid", expected: false},
		{name: "nil uuid", input: uuid.Nil.String(), expected: false},
		{name: "valid", input: valid, expected: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isValidUUIDString(tc.input); got != tc.expected {
				t.Fatalf("isValidUUIDString(%q) = %t, want %t", tc.input, got, tc.expected)
			}
		})
	}
}

func TestBoolToUint8(t *testing.T) {
	cases := []struct {
		name     string
		input    bool
		expected uint8
	}{
		{name: "false", input: false, expected: 0},
		{name: "true", input: true, expected: 1},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := boolToUint8(tc.input); got != tc.expected {
				t.Fatalf("boolToUint8(%t) = %d, want %d", tc.input, got, tc.expected)
			}
		})
	}
}

func TestRoutingClusterHourlyMVCoalescesNullableMeasures(t *testing.T) {
	content, err := dbsql.Content.ReadFile("clickhouse/periscope.sql")
	if err != nil {
		t.Fatalf("read ClickHouse schema: %v", err)
	}

	schema := string(content)
	required := []string{
		"toFloat32(sum(if(isNull(latency_ms), 0., assumeNotNull(latency_ms)))) AS sum_latency_ms",
		"toFloat64(sum(if(isNull(routing_distance_km), 0., assumeNotNull(routing_distance_km)))) AS sum_distance_km",
		"toFloat32(max(if(isNull(latency_ms), 0., assumeNotNull(latency_ms)))) AS max_latency_ms",
	}
	for _, expr := range required {
		if !strings.Contains(schema, expr) {
			t.Fatalf("routing_cluster_hourly_mv missing null-safe expression %q", expr)
		}
	}
}

func TestFederationHourlyMVCoalescesNullableMeasures(t *testing.T) {
	content, err := dbsql.Content.ReadFile("clickhouse/periscope.sql")
	if err != nil {
		t.Fatalf("read ClickHouse schema: %v", err)
	}

	schema := string(content)
	required := []string{
		"sum(ifNull(latency_ms, 0)) AS sum_latency_ms",
		"sum(ifNull(time_to_live_ms, 0)) AS sum_time_to_live_ms",
	}
	for _, expr := range required {
		if !strings.Contains(schema, expr) {
			t.Fatalf("federation_hourly_mv missing null-safe expression %q", expr)
		}
	}
}

func TestValueOrNilUint64Ptr(t *testing.T) {
	zero := uint64(0)
	value := uint64(21)
	cases := []struct {
		name     string
		input    *uint64
		expected *uint64
	}{
		{name: "nil", input: nil, expected: nil},
		{name: "zero", input: &zero, expected: uint64Ptr(0)},
		{name: "non-zero", input: &value, expected: uint64Ptr(21)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := valueOrNilUint64Ptr(tc.input)
			assertInterfaceValue(t, got, tc.expected)
		})
	}
}

func TestNilIfZeroFloat64Ptr(t *testing.T) {
	zero := float64(0)
	value := float64(1.75)
	cases := []struct {
		name     string
		input    *float64
		expected *float64
	}{
		{name: "nil", input: nil, expected: nil},
		{name: "zero", input: &zero, expected: nil},
		{name: "non-zero", input: &value, expected: float64Ptr(1.75)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := nilIfZeroFloat64Ptr(tc.input)
			assertInterfaceValue(t, got, tc.expected)
		})
	}
}

func TestNilIfZeroUint8(t *testing.T) {
	cases := []struct {
		name     string
		input    int32
		expected *uint8
	}{
		{name: "zero", input: 0, expected: nil},
		{name: "non-zero", input: 7, expected: uint8Ptr(7)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := nilIfZeroUint8(tc.input)
			assertInterfaceValue(t, got, tc.expected)
		})
	}
}

func TestNilIfZeroUint16(t *testing.T) {
	cases := []struct {
		name     string
		input    int32
		expected *uint16
	}{
		{name: "zero", input: 0, expected: nil},
		{name: "non-zero", input: 42, expected: uint16Ptr(42)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := nilIfZeroUint16(tc.input)
			assertInterfaceValue(t, got, tc.expected)
		})
	}
}

func TestNilIfZeroInt64(t *testing.T) {
	cases := []struct {
		name     string
		input    int64
		expected *int64
	}{
		{name: "zero", input: 0, expected: nil},
		{name: "non-zero", input: 128, expected: int64Ptr(128)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := nilIfZeroInt64(tc.input)
			assertInterfaceValue(t, got, tc.expected)
		})
	}
}

func TestNilIfZeroInt32ToUint32(t *testing.T) {
	cases := []struct {
		name     string
		input    int32
		expected *uint32
	}{
		{name: "zero", input: 0, expected: nil},
		{name: "non-zero", input: 9, expected: uint32Ptr(9)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := nilIfZeroInt32ToUint32(tc.input)
			assertInterfaceValue(t, got, tc.expected)
		})
	}
}

func TestNilIfEmptyStringPtr(t *testing.T) {
	empty := ""
	value := "value"
	cases := []struct {
		name     string
		input    *string
		expected *string
	}{
		{name: "nil", input: nil, expected: nil},
		{name: "empty", input: &empty, expected: nil},
		{name: "non-empty", input: &value, expected: stringPtr("value")},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := nilIfEmptyStringPtr(tc.input)
			assertInterfaceValue(t, got, tc.expected)
		})
	}
}

func TestNilIfZeroInt32Ptr(t *testing.T) {
	zero := int32(0)
	value := int32(11)
	cases := []struct {
		name     string
		input    *int32
		expected *int32
	}{
		{name: "nil", input: nil, expected: nil},
		{name: "zero", input: &zero, expected: nil},
		{name: "non-zero", input: &value, expected: int32Ptr(11)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := nilIfZeroInt32Ptr(tc.input)
			assertInterfaceValue(t, got, tc.expected)
		})
	}
}

func TestNilIfZeroInt64Ptr(t *testing.T) {
	zero := int64(0)
	value := int64(12)
	cases := []struct {
		name     string
		input    *int64
		expected *int64
	}{
		{name: "nil", input: nil, expected: nil},
		{name: "zero", input: &zero, expected: nil},
		{name: "non-zero", input: &value, expected: int64Ptr(12)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := nilIfZeroInt64Ptr(tc.input)
			assertInterfaceValue(t, got, tc.expected)
		})
	}
}

func TestNilIfZeroUint64Ptr(t *testing.T) {
	zero := uint64(0)
	value := uint64(13)
	cases := []struct {
		name     string
		input    *uint64
		expected *uint64
	}{
		{name: "nil", input: nil, expected: nil},
		{name: "zero", input: &zero, expected: nil},
		{name: "non-zero", input: &value, expected: uint64Ptr(13)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := nilIfZeroUint64Ptr(tc.input)
			assertInterfaceValue(t, got, tc.expected)
		})
	}
}

type testStringer struct {
	value string
}

func (t testStringer) String() string {
	return t.value
}

func TestGetStringFromMap(t *testing.T) {
	cases := []struct {
		name     string
		data     map[string]interface{}
		key      string
		expected string
	}{
		{name: "nil map", data: nil, key: "value", expected: ""},
		{name: "missing key", data: map[string]interface{}{}, key: "value", expected: ""},
		{name: "string value", data: map[string]interface{}{"value": "hello"}, key: "value", expected: "hello"},
		{name: "stringer value", data: map[string]interface{}{"value": testStringer{value: "stringer"}}, key: "value", expected: "stringer"},
		{name: "wrong type", data: map[string]interface{}{"value": 123}, key: "value", expected: ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := getStringFromMap(tc.data, tc.key); got != tc.expected {
				t.Fatalf("getStringFromMap(%v, %q) = %q, want %q", tc.data, tc.key, got, tc.expected)
			}
		})
	}
}

func TestGetInt64FromMap(t *testing.T) {
	validNumber := json.Number("42")
	invalidNumber := json.Number("invalid")
	cases := []struct {
		name         string
		data         map[string]interface{}
		key          string
		wantValue    int64
		wantHasValue bool
	}{
		{name: "nil map", data: nil, key: "value", wantValue: 0, wantHasValue: false},
		{name: "missing key", data: map[string]interface{}{}, key: "value", wantValue: 0, wantHasValue: false},
		{name: "int64", data: map[string]interface{}{"value": int64(5)}, key: "value", wantValue: 5, wantHasValue: true},
		{name: "int32", data: map[string]interface{}{"value": int32(6)}, key: "value", wantValue: 6, wantHasValue: true},
		{name: "int", data: map[string]interface{}{"value": int(7)}, key: "value", wantValue: 7, wantHasValue: true},
		{name: "float64", data: map[string]interface{}{"value": float64(8)}, key: "value", wantValue: 8, wantHasValue: true},
		{name: "float32", data: map[string]interface{}{"value": float32(9)}, key: "value", wantValue: 9, wantHasValue: true},
		{name: "json number", data: map[string]interface{}{"value": validNumber}, key: "value", wantValue: 42, wantHasValue: true},
		{name: "json number invalid", data: map[string]interface{}{"value": invalidNumber}, key: "value", wantValue: 0, wantHasValue: false},
		{name: "wrong type", data: map[string]interface{}{"value": "nope"}, key: "value", wantValue: 0, wantHasValue: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotValue, gotOk := getInt64FromMap(tc.data, tc.key)
			if gotValue != tc.wantValue || gotOk != tc.wantHasValue {
				t.Fatalf("getInt64FromMap(%v, %q) = (%d, %t), want (%d, %t)", tc.data, tc.key, gotValue, gotOk, tc.wantValue, tc.wantHasValue)
			}
		})
	}
}

func TestGetUint64FromMap(t *testing.T) {
	validNumber := json.Number("64")
	negativeNumber := json.Number("-10")
	invalidNumber := json.Number("invalid")
	cases := []struct {
		name     string
		data     map[string]interface{}
		key      string
		expected uint64
	}{
		{name: "nil map", data: nil, key: "value", expected: 0},
		{name: "missing key", data: map[string]interface{}{}, key: "value", expected: 0},
		{name: "uint64", data: map[string]interface{}{"value": uint64(10)}, key: "value", expected: 10},
		{name: "uint32", data: map[string]interface{}{"value": uint32(11)}, key: "value", expected: 11},
		{name: "int64", data: map[string]interface{}{"value": int64(12)}, key: "value", expected: 12},
		{name: "int64 negative", data: map[string]interface{}{"value": int64(-12)}, key: "value", expected: 0},
		{name: "int", data: map[string]interface{}{"value": int(13)}, key: "value", expected: 13},
		{name: "int negative", data: map[string]interface{}{"value": int(-13)}, key: "value", expected: 0},
		{name: "float64", data: map[string]interface{}{"value": float64(14)}, key: "value", expected: 14},
		{name: "float64 negative", data: map[string]interface{}{"value": float64(-14)}, key: "value", expected: 0},
		{name: "float32", data: map[string]interface{}{"value": float32(15)}, key: "value", expected: 15},
		{name: "float32 negative", data: map[string]interface{}{"value": float32(-15)}, key: "value", expected: 0},
		{name: "json number", data: map[string]interface{}{"value": validNumber}, key: "value", expected: 64},
		{name: "json number negative", data: map[string]interface{}{"value": negativeNumber}, key: "value", expected: 0},
		{name: "json number invalid", data: map[string]interface{}{"value": invalidNumber}, key: "value", expected: 0},
		{name: "wrong type", data: map[string]interface{}{"value": "nope"}, key: "value", expected: 0},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := getUint64FromMap(tc.data, tc.key); got != tc.expected {
				t.Fatalf("getUint64FromMap(%v, %q) = %d, want %d", tc.data, tc.key, got, tc.expected)
			}
		})
	}
}

func TestGetUint64SliceFromMap(t *testing.T) {
	validNumber := json.Number("4")
	negativeNumber := json.Number("-5")
	cases := []struct {
		name     string
		data     map[string]interface{}
		key      string
		expected []uint64
	}{
		{name: "nil map", data: nil, key: "value", expected: nil},
		{name: "missing key", data: map[string]interface{}{}, key: "value", expected: nil},
		{name: "nil value", data: map[string]interface{}{"value": nil}, key: "value", expected: nil},
		{name: "uint64 slice", data: map[string]interface{}{"value": []uint64{1, 2}}, key: "value", expected: []uint64{1, 2}},
		{
			name: "mixed slice",
			data: map[string]interface{}{
				"value": []interface{}{uint64(1), int64(-1), int(2), float64(3), validNumber, negativeNumber, "skip"},
			},
			key:      "value",
			expected: []uint64{1, 2, 3, 4},
		},
		{name: "wrong type", data: map[string]interface{}{"value": "nope"}, key: "value", expected: nil},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := getUint64SliceFromMap(tc.data, tc.key)
			if !reflect.DeepEqual(got, tc.expected) {
				t.Fatalf("getUint64SliceFromMap(%v, %q) = %#v, want %#v", tc.data, tc.key, got, tc.expected)
			}
		})
	}
}

func TestNormalizeVodStage(t *testing.T) {
	cases := []struct {
		name     string
		status   ipcpb.VodLifecycleData_Status
		expected string
	}{
		{name: "requested", status: ipcpb.VodLifecycleData_STATUS_REQUESTED, expected: "requested"},
		{name: "uploading", status: ipcpb.VodLifecycleData_STATUS_UPLOADING, expected: "uploading"},
		{name: "processing", status: ipcpb.VodLifecycleData_STATUS_PROCESSING, expected: "processing"},
		{name: "completed", status: ipcpb.VodLifecycleData_STATUS_COMPLETED, expected: "completed"},
		{name: "failed", status: ipcpb.VodLifecycleData_STATUS_FAILED, expected: "failed"},
		{name: "deleted", status: ipcpb.VodLifecycleData_STATUS_DELETED, expected: "deleted"},
		{name: "unknown", status: ipcpb.VodLifecycleData_STATUS_UNSPECIFIED, expected: "unknown"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := normalizeVodStage(tc.status); got != tc.expected {
				t.Fatalf("normalizeVodStage(%v) = %q, want %q", tc.status, got, tc.expected)
			}
		})
	}
}

func TestVodProgressPercent(t *testing.T) {
	cases := []struct {
		name     string
		data     *ipcpb.VodLifecycleData
		expected uint8
	}{
		{name: "nil", data: nil, expected: 0},
		{name: "negative", data: &ipcpb.VodLifecycleData{ProgressPct: int32Ptr(-5)}, expected: 0},
		{name: "in range", data: &ipcpb.VodLifecycleData{ProgressPct: int32Ptr(42)}, expected: 42},
		{name: "capped", data: &ipcpb.VodLifecycleData{ProgressPct: int32Ptr(150)}, expected: 100},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := vodProgressPercent(tc.data); got != tc.expected {
				t.Fatalf("vodProgressPercent(%v) = %d, want %d", tc.data, got, tc.expected)
			}
		})
	}
}

func TestNormalizeDVRStage(t *testing.T) {
	cases := []struct {
		name     string
		status   ipcpb.DVRLifecycleData_Status
		expected string
	}{
		{name: "started", status: ipcpb.DVRLifecycleData_STATUS_STARTED, expected: "started"},
		{name: "recording", status: ipcpb.DVRLifecycleData_STATUS_RECORDING, expected: "recording"},
		{name: "stopped", status: ipcpb.DVRLifecycleData_STATUS_STOPPED, expected: "stopped"},
		{name: "failed", status: ipcpb.DVRLifecycleData_STATUS_FAILED, expected: "failed"},
		{name: "deleted", status: ipcpb.DVRLifecycleData_STATUS_DELETED, expected: "deleted"},
		{name: "unknown", status: ipcpb.DVRLifecycleData_STATUS_UNSPECIFIED, expected: "unknown"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := normalizeDVRStage(tc.status); got != tc.expected {
				t.Fatalf("normalizeDVRStage(%v) = %q, want %q", tc.status, got, tc.expected)
			}
		})
	}
}

func TestExtractPrimaryTracks(t *testing.T) {
	videoPrimary := &ipcpb.StreamTrack{TrackType: "video", TrackName: "video-primary"}
	videoSecondary := &ipcpb.StreamTrack{TrackType: "video", TrackName: "video-secondary"}
	audioPrimary := &ipcpb.StreamTrack{TrackType: "audio", TrackName: "audio-primary"}
	// Mist reports tracks as a JSON object, so a thumbnail or rendition can
	// precede the source; the source is still the primary video.
	thumbnail := &ipcpb.StreamTrack{TrackType: "video", Codec: "JPEG", TrackName: "video_JPEG_160x90_0fps_pre_3", Height: proto.Int32(90)}
	rendition := &ipcpb.StreamTrack{TrackType: "video", Codec: "H264", TrackName: "video_H264_854x480_30fps_3", Height: proto.Int32(480), SourceTrack: proto.String("0")}
	source := &ipcpb.StreamTrack{TrackType: "video", Codec: "H264", TrackName: "video_H264_1280x720_30fps_0", Height: proto.Int32(720)}
	// An Opus transcode of the AAC source can precede it; the source is still the primary audio.
	opusTranscode := &ipcpb.StreamTrack{TrackType: "audio", Codec: "opus", TrackName: "audio_opus_2ch_48000hz_4", TrackIndex: proto.Int32(4), SourceTrack: proto.String("1")}
	aacSource := &ipcpb.StreamTrack{TrackType: "audio", Codec: "AAC", TrackName: "audio_AAC_2ch_44100hz_1", TrackIndex: proto.Int32(1)}

	cases := []struct {
		name      string
		tracks    []*ipcpb.StreamTrack
		wantVideo *ipcpb.StreamTrack
		wantAudio *ipcpb.StreamTrack
	}{
		{name: "empty", tracks: nil, wantVideo: nil, wantAudio: nil},
		{name: "audio only", tracks: []*ipcpb.StreamTrack{audioPrimary}, wantVideo: nil, wantAudio: audioPrimary},
		{name: "video then audio", tracks: []*ipcpb.StreamTrack{videoPrimary, audioPrimary}, wantVideo: videoPrimary, wantAudio: audioPrimary},
		{name: "multiple videos", tracks: []*ipcpb.StreamTrack{videoPrimary, videoSecondary, audioPrimary}, wantVideo: videoPrimary, wantAudio: audioPrimary},
		{name: "source after thumbnail and rendition", tracks: []*ipcpb.StreamTrack{thumbnail, rendition, audioPrimary, source}, wantVideo: source, wantAudio: audioPrimary},
		{name: "thumbnail only", tracks: []*ipcpb.StreamTrack{thumbnail, audioPrimary}, wantVideo: nil, wantAudio: audioPrimary},
		{name: "source audio after transcode", tracks: []*ipcpb.StreamTrack{opusTranscode, source, aacSource}, wantVideo: source, wantAudio: aacSource},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotVideo, gotAudio := extractPrimaryTracks(tc.tracks)
			if gotVideo != tc.wantVideo || gotAudio != tc.wantAudio {
				t.Fatalf("extractPrimaryTracks(%v) = (%v, %v), want (%v, %v)", tc.tracks, gotVideo, gotAudio, tc.wantVideo, tc.wantAudio)
			}
		})
	}
}

func TestAllowlistEventData(t *testing.T) {
	data := map[string]interface{}{
		"conversation_id": "c1",
		"message_id":      "m1",
		"sender":          "user",
		"timestamp":       int64(123),
		"extra":           "skip",
	}
	allowed := []string{"conversation_id", "message_id", "sender", "timestamp"}

	got := allowlistEventData(data, allowed)
	expected := map[string]interface{}{
		"conversation_id": "c1",
		"message_id":      "m1",
		"sender":          "user",
		"timestamp":       int64(123),
	}

	if !reflect.DeepEqual(got, expected) {
		t.Fatalf("allowlistEventData(%v, %v) = %#v, want %#v", data, allowed, got, expected)
	}

	if got := allowlistEventData(nil, allowed); got != nil {
		t.Fatalf("allowlistEventData(nil, %v) = %#v, want nil", allowed, got)
	}
}

func TestSanitizeServiceEventData(t *testing.T) {
	baseData := map[string]interface{}{
		"conversation_id": "c1",
		"message_id":      "m1",
		"sender":          "user",
		"status":          "open",
		"subject":         "hello",
		"timestamp":       int64(123),
		"extra":           "skip",
	}
	cases := []struct {
		name     string
		event    kafka.ServiceEvent
		expected map[string]interface{}
	}{
		{
			name:  "message received allowlist",
			event: kafka.ServiceEvent{EventType: "message_received", Data: baseData},
			expected: map[string]interface{}{
				"conversation_id": "c1",
				"message_id":      "m1",
				"sender":          "user",
				"timestamp":       int64(123),
			},
		},
		{
			name:  "conversation created allowlist",
			event: kafka.ServiceEvent{EventType: "conversation_created", Data: baseData},
			expected: map[string]interface{}{
				"conversation_id": "c1",
				"status":          "open",
				"subject":         "hello",
				"timestamp":       int64(123),
			},
		},
		{
			name:     "default passthrough",
			event:    kafka.ServiceEvent{EventType: "other_event", Data: baseData},
			expected: baseData,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := sanitizeServiceEventData(tc.event)
			if !reflect.DeepEqual(got, tc.expected) {
				t.Fatalf("sanitizeServiceEventData(%v) = %#v, want %#v", tc.event, got, tc.expected)
			}
		})
	}
}

func TestGetMap(t *testing.T) {
	nested := map[string]interface{}{"stream_id": "stream-1", "count": float64(2)}
	cases := []struct {
		name     string
		data     map[string]interface{}
		key      string
		expected map[string]interface{}
	}{
		{name: "nil map", data: nil, key: "value", expected: nil},
		{name: "missing key", data: map[string]interface{}{}, key: "value", expected: nil},
		{name: "wrong type", data: map[string]interface{}{"value": "not-a-map"}, key: "value", expected: nil},
		{name: "valid nested map", data: map[string]interface{}{"value": nested}, key: "value", expected: nested},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := getMap(tc.data, tc.key)
			if !reflect.DeepEqual(got, tc.expected) {
				t.Fatalf("getMap(%v, %q) = %#v, want %#v", tc.data, tc.key, got, tc.expected)
			}
		})
	}
}

func TestGetString(t *testing.T) {
	cases := []struct {
		name     string
		data     map[string]interface{}
		key      string
		expected string
	}{
		{name: "nil map", data: nil, key: "value", expected: ""},
		{name: "missing key", data: map[string]interface{}{}, key: "value", expected: ""},
		{name: "wrong type", data: map[string]interface{}{"value": 123}, key: "value", expected: ""},
		{name: "valid string", data: map[string]interface{}{"value": "hello"}, key: "value", expected: "hello"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := getString(tc.data, tc.key); got != tc.expected {
				t.Fatalf("getString(%v, %q) = %q, want %q", tc.data, tc.key, got, tc.expected)
			}
		})
	}
}

func TestGetBool(t *testing.T) {
	cases := []struct {
		name     string
		data     map[string]interface{}
		key      string
		expected bool
	}{
		{name: "nil map", data: nil, key: "value", expected: false},
		{name: "missing key", data: map[string]interface{}{}, key: "value", expected: false},
		{name: "wrong type", data: map[string]interface{}{"value": "true"}, key: "value", expected: false},
		{name: "false value", data: map[string]interface{}{"value": false}, key: "value", expected: false},
		{name: "true value", data: map[string]interface{}{"value": true}, key: "value", expected: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := getBool(tc.data, tc.key); got != tc.expected {
				t.Fatalf("getBool(%v, %q) = %t, want %t", tc.data, tc.key, got, tc.expected)
			}
		})
	}
}

func TestBoolToUInt8(t *testing.T) {
	cases := []struct {
		name     string
		input    bool
		expected uint8
	}{
		{name: "false", input: false, expected: 0},
		{name: "true", input: true, expected: 1},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := boolToUInt8(tc.input); got != tc.expected {
				t.Fatalf("boolToUInt8(%t) = %d, want %d", tc.input, got, tc.expected)
			}
		})
	}
}

func TestBoolToNullableUInt8(t *testing.T) {
	trueValue := true
	falseValue := false
	cases := []struct {
		name     string
		input    *bool
		expected interface{}
	}{
		{name: "nil", input: nil, expected: nil},
		{name: "false", input: &falseValue, expected: uint8(0)},
		{name: "true", input: &trueValue, expected: uint8(1)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := boolToNullableUInt8(tc.input); !reflect.DeepEqual(got, tc.expected) {
				t.Fatalf("boolToNullableUInt8(%v) = %#v, want %#v", tc.input, got, tc.expected)
			}
		})
	}
}

func TestParseProtobufData(t *testing.T) {
	handler := &AnalyticsHandler{}

	t.Run("valid viewer connect data", func(t *testing.T) {
		event := kafka.AnalyticsEvent{
			Data: map[string]interface{}{
				"streamName": "stream-1",
				"host":       "1.2.3.4",
			},
		}
		var payload ipcpb.ViewerConnectTrigger
		if err := handler.parseProtobufData(event, &payload); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if payload.GetStreamName() != "stream-1" {
			t.Fatalf("expected stream name stream-1, got %q", payload.GetStreamName())
		}
		if payload.GetHost() != "1.2.3.4" {
			t.Fatalf("expected host 1.2.3.4, got %q", payload.GetHost())
		}
	})

	t.Run("invalid json payload", func(t *testing.T) {
		event := kafka.AnalyticsEvent{
			Data: map[string]interface{}{
				"streamName": map[string]interface{}{"nested": true},
			},
		}
		var payload ipcpb.ViewerConnectTrigger
		if err := handler.parseProtobufData(event, &payload); err == nil {
			t.Fatal("expected error for invalid payload")
		}
	})

	t.Run("unknown fields are ignored for forward compatibility", func(t *testing.T) {
		event := kafka.AnalyticsEvent{
			Data: map[string]interface{}{
				"streamName":      "stream-1",
				"host":            "1.2.3.4",
				"futureOnlyField": "newer-producer",
			},
		}
		var payload ipcpb.ViewerConnectTrigger
		if err := handler.parseProtobufData(event, &payload); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if payload.GetStreamName() != "stream-1" {
			t.Fatalf("expected stream name stream-1, got %q", payload.GetStreamName())
		}
	})

	t.Run("marshal error", func(t *testing.T) {
		event := kafka.AnalyticsEvent{
			Data: map[string]interface{}{
				"bad": func() {},
			},
		}
		var payload ipcpb.ViewerConnectTrigger
		if err := handler.parseProtobufData(event, &payload); err == nil {
			t.Fatal("expected error for marshal failure")
		}
	})
}

func TestHandleAnalyticsEventMissingTenantIDWritesIngestError(t *testing.T) {
	conn := newFakeClickhouseConn()
	handler := NewAnalyticsHandler(conn, logging.NewLogger(), nil)
	event := kafka.AnalyticsEvent{
		EventID:   uuid.NewString(),
		EventType: "viewer_connect",
		Timestamp: time.Now(),
		Source:    "decklog",
		TenantID:  "",
		Data:      map[string]interface{}{"ignored": true},
	}

	err := handler.HandleAnalyticsEvent(event)
	if !errors.Is(err, errMissingTenantID) {
		t.Fatalf("expected errMissingTenantID, got %v", err)
	}

	batch := conn.batches["ingest_errors"]
	if batch == nil || len(batch.rows) != 1 {
		t.Fatalf("expected 1 ingest_errors row, got %#v", batch)
	}
	row := batch.rows[0]
	if row[2] != event.EventType {
		t.Fatalf("expected event_type %q, got %#v", event.EventType, row[2])
	}
	if row[4] != event.TenantID {
		t.Fatalf("expected tenant_id %q, got %#v", event.TenantID, row[4])
	}
	if reason, ok := row[6].(string); !ok || !strings.Contains(reason, "missing_or_invalid_tenant_id") {
		t.Fatalf("expected missing tenant reason, got %#v", row[6])
	}
}

func TestHandleServiceEventMissingTenantIDWritesIngestError(t *testing.T) {
	conn := newFakeClickhouseConn()
	handler := NewAnalyticsHandler(conn, logging.NewLogger(), nil)
	event := kafka.ServiceEvent{
		EventID:   uuid.NewString(),
		EventType: "tenant_created",
		Timestamp: time.Now(),
		Source:    "bridge",
		TenantID:  "",
		Data:      map[string]interface{}{"tenant_name": "acme"},
	}

	err := handler.HandleServiceEvent(event)
	if err != nil {
		t.Fatalf("expected nil error for dropped service event, got %v", err)
	}

	ingestErrors := conn.batches["ingest_errors"]
	if ingestErrors == nil || len(ingestErrors.rows) != 1 {
		t.Fatalf("expected 1 ingest_errors row, got %#v", ingestErrors)
	}
	if reason, ok := ingestErrors.rows[0][6].(string); !ok || !strings.Contains(reason, "missing_or_invalid_tenant_id_service_event") {
		t.Fatalf("expected service-event missing tenant reason, got %#v", ingestErrors.rows[0][6])
	}

	if apiEvents := conn.batches["api_events"]; apiEvents != nil && len(apiEvents.rows) > 0 {
		t.Fatalf("expected no api_events rows for dropped service event, got %#v", apiEvents.rows)
	}
}

func TestHandleAnalyticsEventMalformedPayloadWritesIngestError(t *testing.T) {
	conn := newFakeClickhouseConn()
	handler := NewAnalyticsHandler(conn, logging.NewLogger(), nil)
	event := kafka.AnalyticsEvent{
		EventID:   uuid.NewString(),
		EventType: "viewer_connect",
		Timestamp: time.Now(),
		Source:    "decklog",
		TenantID:  uuid.NewString(),
		Data: map[string]interface{}{
			"streamId": map[string]interface{}{"nested": true},
		},
	}

	err := handler.HandleAnalyticsEvent(event)
	if err == nil {
		t.Fatal("expected error for malformed payload")
	}

	batch := conn.batches["ingest_errors"]
	if batch == nil || len(batch.rows) != 1 {
		t.Fatalf("expected 1 ingest_errors row, got %#v", batch)
	}
	if reason, ok := batch.rows[0][6].(string); !ok || !strings.Contains(reason, "handler_error") {
		t.Fatalf("expected handler_error reason, got %#v", batch.rows[0][6])
	}
}

func TestViewerConnectionPayloadMismatch(t *testing.T) {
	conn := newFakeClickhouseConn()
	handler := NewAnalyticsHandler(conn, logging.NewLogger(), nil)
	streamID := uuid.NewString()
	data := mustMistTriggerData(t, &ipcpb.MistTrigger{
		StreamId: &streamID,
		TriggerPayload: &ipcpb.MistTrigger_ViewerDisconnect{
			ViewerDisconnect: &ipcpb.ViewerDisconnectTrigger{
				StreamName: "live+demo",
				SessionId:  "sess-1",
				Connector:  "hls",
				Host:       "1.2.3.4",
			},
		},
	})
	event := kafka.AnalyticsEvent{
		EventID:   uuid.NewString(),
		EventType: "viewer_connect",
		Timestamp: time.Now(),
		Source:    "decklog",
		TenantID:  uuid.NewString(),
		Data:      data,
	}

	err := handler.HandleAnalyticsEvent(event)
	if err == nil || !strings.Contains(err.Error(), "payload mismatch") {
		t.Fatalf("expected payload mismatch error, got %v", err)
	}

	batch := conn.batches["ingest_errors"]
	if batch == nil || len(batch.rows) != 1 {
		t.Fatalf("expected ingest_errors row, got %#v", batch)
	}
}

func TestViewerConnectTenantAttribution(t *testing.T) {
	conn := newFakeClickhouseConn()
	handler := NewAnalyticsHandler(conn, logging.NewLogger(), nil)
	tenantID := uuid.NewString()
	streamID := uuid.NewString()
	data := mustMistTriggerData(t, &ipcpb.MistTrigger{
		StreamId: &streamID,
		TriggerPayload: &ipcpb.MistTrigger_ViewerConnect{
			ViewerConnect: &ipcpb.ViewerConnectTrigger{
				StreamName: "live+demo",
				SessionId:  "sess-1",
				Connector:  "hls",
				Host:       "1.2.3.4",
				RequestUrl: "https://example.com/stream",
			},
		},
	})
	event := kafka.AnalyticsEvent{
		EventID:   uuid.NewString(),
		EventType: "viewer_connect",
		Timestamp: time.Now(),
		Source:    "decklog",
		TenantID:  tenantID,
		Data:      data,
	}

	if err := handler.HandleAnalyticsEvent(event); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	batch := conn.batches["viewer_connection_events"]
	if batch == nil || len(batch.rows) != 1 {
		t.Fatalf("expected viewer_connection_events row, got %#v", batch)
	}
	row := batch.rows[0]
	if row[2] != uuid.MustParse(tenantID) {
		t.Fatalf("expected tenant_id %q, got %#v", tenantID, row[2])
	}
	if row[5] != "demo" {
		t.Fatalf("expected internal_name demo, got %#v", row[5])
	}
	if row[23] != "connect" {
		t.Fatalf("expected event_type connect, got %#v", row[23])
	}
}

// The viewer's referrer is stored as host and path only and its user agent as
// given; a query string or fragment never reaches the row.
func TestViewerConnectRecordsReferrerAndUserAgent(t *testing.T) {
	conn := newFakeClickhouseConn()
	handler := NewAnalyticsHandler(conn, logging.NewLogger(), nil)
	streamID := uuid.NewString()
	origin, referer, userAgent := "https://pirate.example", "https://Pirate.Example/watch/ch1?token=secret&sid=9#frag", "IPTVSmarters/3.1 (Linux; Android 11)"
	data := mustMistTriggerData(t, &ipcpb.MistTrigger{
		StreamId: &streamID,
		TriggerPayload: &ipcpb.MistTrigger_ViewerConnect{ViewerConnect: &ipcpb.ViewerConnectTrigger{
			StreamName: "live+demo", SessionId: "mist-session", Connector: "HLS",
			Origin: &origin, Referer: &referer, UserAgent: &userAgent,
		}},
	})
	event := kafka.AnalyticsEvent{
		EventID: uuid.NewString(), EventType: "viewer_connect", Timestamp: time.Now(),
		TenantID: uuid.NewString(), Data: data,
	}
	if err := handler.HandleAnalyticsEvent(event); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	row := conn.batches["viewer_connection_events"].rows[0]
	// The writer appends ingest_id after the listed columns.
	if len(row) != 34 {
		t.Fatalf("row has %d columns, want 34", len(row))
	}
	if row[31] != "pirate.example/watch/ch1" {
		t.Fatalf("referrer = %#v", row[31])
	}
	if row[32] != userAgent {
		t.Fatalf("user_agent = %#v", row[32])
	}
}

func TestViewerConnectExtractsClientSessionAndRedactsCredentials(t *testing.T) {
	conn := newFakeClickhouseConn()
	handler := NewAnalyticsHandler(conn, logging.NewLogger(), nil)
	streamID := uuid.NewString()
	data := mustMistTriggerData(t, &ipcpb.MistTrigger{
		StreamId: &streamID,
		TriggerPayload: &ipcpb.MistTrigger_ViewerConnect{
			ViewerConnect: &ipcpb.ViewerConnectTrigger{
				StreamName: "live+demo", SessionId: "mist-session", Connector: "WHEP",
				RequestUrl: "https://edge.test/whep?JWT=signed&TkN=bundle&sessId=secret&access_TOKEN=also-secret&fwsid=attach_01",
			},
		},
	})
	event := kafka.AnalyticsEvent{
		EventID: uuid.NewString(), EventType: "viewer_connect", Timestamp: time.Now(),
		TenantID: uuid.NewString(), Data: data,
	}

	if err := handler.HandleAnalyticsEvent(event); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	row := conn.batches["viewer_connection_events"].rows[0]
	if row[7] != "attach_01" {
		t.Fatalf("client_session_id = %#v, want attach_01", row[7])
	}
	stored, ok := row[14].(*string)
	if !ok || stored == nil {
		t.Fatalf("request_url = %#v, want sanitized URL", row[14])
	}
	if strings.Contains(strings.ToLower(*stored), "jwt=") ||
		strings.Contains(strings.ToLower(*stored), "tkn=") ||
		strings.Contains(strings.ToLower(*stored), "sessid=") ||
		strings.Contains(strings.ToLower(*stored), "access_token=") {
		t.Fatalf("stored request URL retained credentials: %q", *stored)
	}
	if !strings.Contains(*stored, "fwsid=attach_01") {
		t.Fatalf("stored request URL lost fwsid: %q", *stored)
	}
}

func TestClientSessionIDValidation(t *testing.T) {
	tests := []struct {
		raw, want string
	}{
		{"https://edge.test/view?fwsid=valid-._01", "valid-._01"},
		{"https://edge.test/view?fwsid=contains%20space", ""},
		{"https://edge.test/view?fwsid=" + strings.Repeat("a", 65), ""},
	}
	for _, test := range tests {
		got, _ := clientSessionIDAndSanitizedRequestURL(test.raw)
		if got != test.want {
			t.Errorf("client id from %q = %q, want %q", test.raw, got, test.want)
		}
	}
}

func TestViewerRequestURLRetentionUsesAnExplicitAllowlist(t *testing.T) {
	clientSessionID, sanitized := clientSessionIDAndSanitizedRequestURL(
		"https://viewer:password@edge.test/view?future_signature=secret&quality=high#fragment",
	)
	if clientSessionID != "" {
		t.Fatalf("client_session_id = %q, want empty", clientSessionID)
	}
	if sanitized != "https://edge.test/view" {
		t.Fatalf("sanitized URL = %q", sanitized)
	}
}

func TestViewerRequestURLMalformedQueryRetainsOnlySafePath(t *testing.T) {
	clientSessionID, sanitized := clientSessionIDAndSanitizedRequestURL(
		"https://viewer:password@edge.test/view?signature=%zz#fragment",
	)
	if clientSessionID != "" {
		t.Fatalf("client_session_id = %q, want empty", clientSessionID)
	}
	if sanitized != "https://edge.test/view" {
		t.Fatalf("sanitized malformed URL = %q", sanitized)
	}
	_, unsafePath := clientSessionIDAndSanitizedRequestURL("https://edge.test/%zz?signature=secret")
	if unsafePath != "" {
		t.Fatalf("unparseable path was retained: %q", unsafePath)
	}
}

func TestViewerConnectionPreservesZeroCoordinateWhenPresent(t *testing.T) {
	conn := newFakeClickhouseConn()
	handler := NewAnalyticsHandler(conn, logging.NewLogger(), nil)
	tenantID := uuid.NewString()
	streamID := uuid.NewString()
	lat := float64(0)
	lon := float64(4.9041)
	data := mustMistTriggerData(t, &ipcpb.MistTrigger{
		StreamId: &streamID,
		TriggerPayload: &ipcpb.MistTrigger_ViewerConnect{
			ViewerConnect: &ipcpb.ViewerConnectTrigger{
				StreamName:      "live+demo",
				SessionId:       "sess-zero",
				Connector:       "hls",
				Host:            "1.2.3.4",
				ClientLatitude:  &lat,
				ClientLongitude: &lon,
			},
		},
	})
	event := kafka.AnalyticsEvent{
		EventID:   uuid.NewString(),
		EventType: "viewer_connect",
		Timestamp: time.Now(),
		Source:    "decklog",
		TenantID:  tenantID,
		Data:      data,
	}

	if err := handler.HandleAnalyticsEvent(event); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	batch := conn.batches["viewer_connection_events"]
	if batch == nil || len(batch.rows) != 1 {
		t.Fatalf("expected viewer_connection_events row, got %#v", batch)
	}
	row := batch.rows[0]
	if row[17] != lat {
		t.Fatalf("expected latitude %v, got %#v", lat, row[17])
	}
	if row[18] != lon {
		t.Fatalf("expected longitude %v, got %#v", lon, row[18])
	}
}

func TestViewerDisconnectOutOfOrderStillRecorded(t *testing.T) {
	conn := newFakeClickhouseConn()
	handler := NewAnalyticsHandler(conn, logging.NewLogger(), nil)
	tenantID := uuid.NewString()
	streamID := uuid.NewString()
	secondsConnected := uint64(42)
	data := mustMistTriggerData(t, &ipcpb.MistTrigger{
		StreamId: &streamID,
		TriggerPayload: &ipcpb.MistTrigger_ViewerDisconnect{
			ViewerDisconnect: &ipcpb.ViewerDisconnectTrigger{
				StreamName:       "live+demo",
				SessionId:        "sess-2",
				Connector:        "hls",
				Host:             "1.2.3.4",
				SecondsConnected: &secondsConnected,
			},
		},
	})
	event := kafka.AnalyticsEvent{
		EventID:   uuid.NewString(),
		EventType: "viewer_disconnect",
		Timestamp: time.Now(),
		Source:    "decklog",
		TenantID:  tenantID,
		Data:      data,
	}

	if err := handler.HandleAnalyticsEvent(event); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	batch := conn.batches["viewer_connection_events"]
	if batch == nil || len(batch.rows) != 1 {
		t.Fatalf("expected viewer_connection_events row, got %#v", batch)
	}
	row := batch.rows[0]
	if row[23] != "disconnect" {
		t.Fatalf("expected event_type disconnect, got %#v", row[23])
	}
	if row[24] != uint32(42) {
		t.Fatalf("expected session_duration 42, got %#v", row[24])
	}
}

func TestViewerDisconnectUsesPayloadStreamIDWhenEnvelopeMissing(t *testing.T) {
	conn := newFakeClickhouseConn()
	handler := NewAnalyticsHandler(conn, logging.NewLogger(), nil)
	tenantID := uuid.NewString()
	streamID := uuid.NewString()
	data := mustMistTriggerData(t, &ipcpb.MistTrigger{
		TriggerPayload: &ipcpb.MistTrigger_ViewerDisconnect{
			ViewerDisconnect: &ipcpb.ViewerDisconnectTrigger{
				StreamName: "live+demo",
				StreamId:   &streamID,
				SessionId:  "sess-payload",
				Connector:  "hls",
				Host:       "1.2.3.4",
			},
		},
	})
	event := kafka.AnalyticsEvent{
		EventID:   uuid.NewString(),
		EventType: "viewer_disconnect",
		Timestamp: time.Now(),
		Source:    "decklog",
		TenantID:  tenantID,
		Data:      data,
	}

	if err := handler.HandleAnalyticsEvent(event); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	batch := conn.batches["viewer_connection_events"]
	if batch == nil || len(batch.rows) != 1 {
		t.Fatalf("expected viewer_connection_events row, got %#v", batch)
	}
	if got := batch.rows[0][3]; got != uuid.MustParse(streamID) {
		t.Fatalf("expected payload stream_id %s, got %#v", streamID, got)
	}
}

func TestRawUserEndProjectsFinalSessionWithHeaderTenantFallback(t *testing.T) {
	conn := newFakeClickhouseConn()
	handler := NewAnalyticsHandler(conn, logging.NewLogger(), nil)
	tenantID := uuid.NewString()
	streamID := uuid.NewString()
	servingClusterID := "cluster-us"
	originClusterID := "cluster-eu"
	controlCellID := "control-eu"
	trigger := &ipcpb.MistTrigger{
		NodeId:          "edge-us-1",
		TriggerType:     "USER_END",
		RequestId:       "source-event-1",
		Timestamp:       time.Now().UnixMilli(),
		StreamId:        &streamID,
		ClusterId:       &servingClusterID,
		OriginClusterId: &originClusterID,
		ControlCellId:   &controlCellID,
		TriggerPayload: &ipcpb.MistTrigger_ViewerDisconnect{
			ViewerDisconnect: &ipcpb.ViewerDisconnectTrigger{
				StreamName: "live+demo",
				StreamId:   &streamID,
				SessionId:  "sess-final",
				Connector:  "hls",
				Host:       "1.2.3.4",
				Duration:   65,
				UpBytes:    99,
				DownBytes:  11,
			},
		},
	}
	payload, err := proto.Marshal(trigger)
	if err != nil {
		t.Fatalf("marshal trigger: %v", err)
	}

	err = handler.HandleRawMistTriggerMessage(context.Background(), kafka.Message{
		Value: payload,
		Headers: map[string]string{
			"tenant_id":       tenantID,
			"source_event_id": "source-event-1",
			"trigger_type":    "USER_END",
			"node_id":         "edge-us-1",
		},
		Topic: "analytics.raw_mist_triggers",
	})
	if err != nil {
		t.Fatalf("HandleRawMistTriggerMessage: %v", err)
	}

	rawBatch := conn.batches["periscope.raw_mist_triggers"]
	if rawBatch == nil || len(rawBatch.rows) != 1 {
		t.Fatalf("expected raw_mist_triggers row, got %#v", rawBatch)
	}
	if rawBatch.rows[0][4] != tenantID {
		t.Fatalf("expected raw tenant_id %q, got %#v", tenantID, rawBatch.rows[0][4])
	}
	finalBatch := conn.batches["periscope.viewer_sessions_final"]
	if finalBatch == nil || len(finalBatch.rows) != 1 {
		t.Fatalf("expected viewer_sessions_final row, got %#v", finalBatch)
	}
	if got := finalBatch.rows[0][0].(uuid.UUID).String(); got != tenantID {
		t.Fatalf("expected final tenant_id %q, got %q", tenantID, got)
	}
	if finalBatch.rows[0][2] != "sess-final" {
		t.Fatalf("expected session_id sess-final, got %#v", finalBatch.rows[0][2])
	}
	if finalBatch.rows[0][1] != "edge-us-1" || finalBatch.rows[0][4] != "cluster-us" ||
		finalBatch.rows[0][5] != "cluster-eu" || finalBatch.rows[0][6] != "control-eu" {
		t.Fatalf("expected EU-origin/US-serving placement, got node=%#v cluster=%#v origin=%#v control=%#v",
			finalBatch.rows[0][1], finalBatch.rows[0][4], finalBatch.rows[0][5], finalBatch.rows[0][6])
	}
	if finalBatch.rows[0][18] != uint64(11) || finalBatch.rows[0][19] != uint64(99) {
		t.Fatalf("expected Mist USER_END bytes mapped to uploaded=11 downloaded=99, got uploaded=%#v downloaded=%#v", finalBatch.rows[0][18], finalBatch.rows[0][19])
	}
}

func TestRawRestreamStatusProjectsCredentialFreeDeliveryFact(t *testing.T) {
	conn := newFakeClickhouseConn()
	handler := NewAnalyticsHandler(conn, logging.NewLogger(), nil)
	tenantID := uuid.NewString()
	streamID := uuid.NewString()
	generationID := uuid.NewString()
	targetID := uuid.NewString()
	clusterID := "media-eu"
	report := &ipcpb.PushTargetStatusReport{
		TargetId: targetID, TenantId: tenantID, StreamId: streamID, StreamName: "live+demo",
		SourceGeneration: generationID, TargetRevision: 7, Platform: "youtube",
		State: ipcpb.RestreamState_RESTREAM_STATE_IDLE, Reason: ipcpb.RestreamReason_RESTREAM_REASON_COMPLETED,
		StartedAtMs: 1_000, EndedAtMs: 61_000, DurationMs: 60_000,
		BytesSent: 1_048_576, BytesObserved: true, SourceEventId: "restream-event-1",
	}
	trigger := &ipcpb.MistTrigger{
		NodeId: "edge-eu", TriggerType: "RESTREAM_STATUS_FINAL", RequestId: "restream-event-1",
		Timestamp: report.EndedAtMs, TenantId: &tenantID, StreamId: &streamID, ClusterId: &clusterID,
		TriggerPayload: &ipcpb.MistTrigger_RestreamStatus{RestreamStatus: report},
	}
	payload, err := proto.Marshal(trigger)
	if err != nil {
		t.Fatal(err)
	}
	if err := handler.HandleRawMistTriggerMessage(context.Background(), kafka.Message{
		Value: payload, Topic: "analytics.raw_mist_triggers",
		Headers: map[string]string{"tenant_id": tenantID, "source_event_id": "restream-event-1", "trigger_type": "RESTREAM_STATUS_FINAL", "node_id": "edge-eu"},
	}); err != nil {
		t.Fatalf("HandleRawMistTriggerMessage: %v", err)
	}
	batch := conn.batches["periscope.restream_sessions_final"]
	if batch == nil || len(batch.rows) != 1 {
		t.Fatalf("expected one restream final row, got %#v", batch)
	}
	if batch.rows[0][10] != int64(7) || batch.rows[0][12] != "youtube" || batch.rows[0][14] != "completed" || batch.rows[0][16] != uint64(1_048_576) {
		t.Fatalf("unexpected restream fact: %#v", batch.rows[0])
	}
}

func TestRawRestreamStatusWithoutObservedBytesBillsDurationOnly(t *testing.T) {
	conn := newFakeClickhouseConn()
	handler := NewAnalyticsHandler(conn, logging.NewLogger(), nil)
	tenantID := uuid.NewString()
	streamID := uuid.NewString()
	report := &ipcpb.PushTargetStatusReport{
		TargetId: uuid.NewString(), TenantId: tenantID, StreamId: streamID, StreamName: "live+demo",
		SourceGeneration: uuid.NewString(), State: ipcpb.RestreamState_RESTREAM_STATE_IDLE,
		StartedAtMs: 1_000, EndedAtMs: 2_000, SourceEventId: "restream-event-no-bytes",
	}
	trigger := &ipcpb.MistTrigger{
		NodeId: "edge-eu", TriggerType: "RESTREAM_STATUS_FINAL", RequestId: report.SourceEventId,
		Timestamp: report.EndedAtMs, TenantId: &tenantID, StreamId: &streamID,
		TriggerPayload: &ipcpb.MistTrigger_RestreamStatus{RestreamStatus: report},
	}
	payload, err := proto.Marshal(trigger)
	if err != nil {
		t.Fatal(err)
	}
	if err := handler.HandleRawMistTriggerMessage(context.Background(), kafka.Message{
		Value: payload, Topic: "analytics.raw_mist_triggers",
		Headers: map[string]string{"tenant_id": tenantID, "source_event_id": report.SourceEventId, "trigger_type": "RESTREAM_STATUS_FINAL", "node_id": "edge-eu"},
	}); err != nil {
		t.Fatalf("HandleRawMistTriggerMessage: %v", err)
	}
	finalBatch := conn.batches["periscope.restream_sessions_final"]
	if finalBatch == nil || len(finalBatch.rows) != 1 {
		t.Fatalf("expected duration-only final fact, got %#v", finalBatch)
	}
	if finalBatch.rows[0][15] != uint64(1_000) || finalBatch.rows[0][16] != uint64(0) {
		t.Fatalf("duration-only fact duration=%#v bytes=%#v, want 1000ms and zero bytes", finalBatch.rows[0][15], finalBatch.rows[0][16])
	}
	batch := conn.batches["periscope.restream_sessions_anomalous"]
	if batch == nil || len(batch.rows) != 1 || batch.rows[0][10] != "bytes_unobserved" {
		t.Fatalf("expected bytes_unobserved anomaly, got %#v", batch)
	}
}

func TestRawRestreamFinalWithNonTerminalStateIsQuarantined(t *testing.T) {
	conn := newFakeClickhouseConn()
	handler := NewAnalyticsHandler(conn, logging.NewLogger(), nil)
	tenantID := uuid.NewString()
	streamID := uuid.NewString()
	report := &ipcpb.PushTargetStatusReport{
		TargetId: uuid.NewString(), TenantId: tenantID, StreamId: streamID, StreamName: "live+demo",
		SourceGeneration: uuid.NewString(), State: ipcpb.RestreamState_RESTREAM_STATE_PUSHING,
		StartedAtMs: 1_000, EndedAtMs: 2_000, DurationMs: 1_000,
		BytesSent: 42, BytesObserved: true, SourceEventId: "restream-event-nonterminal",
	}
	trigger := &ipcpb.MistTrigger{
		NodeId: "edge-eu", TriggerType: "RESTREAM_STATUS_FINAL", RequestId: report.SourceEventId,
		Timestamp: report.EndedAtMs, TenantId: &tenantID, StreamId: &streamID,
		TriggerPayload: &ipcpb.MistTrigger_RestreamStatus{RestreamStatus: report},
	}
	payload, err := proto.Marshal(trigger)
	if err != nil {
		t.Fatal(err)
	}
	if err := handler.HandleRawMistTriggerMessage(context.Background(), kafka.Message{
		Value: payload, Headers: map[string]string{"tenant_id": tenantID, "source_event_id": report.SourceEventId},
	}); err != nil {
		t.Fatal(err)
	}
	if batch := conn.batches["periscope.restream_sessions_final"]; batch != nil && len(batch.rows) != 0 {
		t.Fatalf("nonterminal final reached billable facts: %#v", batch.rows)
	}
	batch := conn.batches["periscope.restream_sessions_anomalous"]
	if batch == nil || len(batch.rows) != 1 || batch.rows[0][10] != "non_terminal_state" {
		t.Fatalf("expected non_terminal_state quarantine, got %#v", batch)
	}
}

func TestRawRestreamStatusRejectsEpochFallbackAndBoundsPlatform(t *testing.T) {
	t.Run("zero start and duration are quarantined", func(t *testing.T) {
		conn := newFakeClickhouseConn()
		handler := NewAnalyticsHandler(conn, logging.NewLogger(), nil)
		tenantID := uuid.NewString()
		streamID := uuid.NewString()
		report := &ipcpb.PushTargetStatusReport{
			TargetId: uuid.NewString(), TenantId: tenantID, StreamId: streamID, StreamName: "live+demo",
			SourceGeneration: uuid.NewString(), Platform: "youtube", State: ipcpb.RestreamState_RESTREAM_STATE_IDLE,
			Reason: ipcpb.RestreamReason_RESTREAM_REASON_COMPLETED, EndedAtMs: 1_780_000_000_000,
			BytesSent: 42, BytesObserved: true, SourceEventId: "restream-event-epoch",
		}
		trigger := &ipcpb.MistTrigger{
			NodeId: "edge-eu", TriggerType: "RESTREAM_STATUS_FINAL", RequestId: report.SourceEventId,
			Timestamp: report.EndedAtMs, TenantId: &tenantID, StreamId: &streamID,
			TriggerPayload: &ipcpb.MistTrigger_RestreamStatus{RestreamStatus: report},
		}
		payload, err := proto.Marshal(trigger)
		if err != nil {
			t.Fatal(err)
		}
		if err := handler.HandleRawMistTriggerMessage(context.Background(), kafka.Message{
			Value: payload, Headers: map[string]string{"tenant_id": tenantID, "source_event_id": report.SourceEventId},
		}); err != nil {
			t.Fatal(err)
		}
		if batch := conn.batches["periscope.restream_sessions_final"]; batch != nil && len(batch.rows) != 0 {
			t.Fatalf("epoch-scale restream reached billable facts: %#v", batch.rows)
		}
		batch := conn.batches["periscope.restream_sessions_anomalous"]
		if batch == nil || len(batch.rows) != 1 || batch.rows[0][10] != "invalid_time_range" {
			t.Fatalf("expected invalid_time_range quarantine, got %#v", batch)
		}
	})

	t.Run("unknown platform is projected as custom", func(t *testing.T) {
		conn := newFakeClickhouseConn()
		handler := NewAnalyticsHandler(conn, logging.NewLogger(), nil)
		tenantID := uuid.NewString()
		streamID := uuid.NewString()
		report := &ipcpb.PushTargetStatusReport{
			TargetId: uuid.NewString(), TenantId: tenantID, StreamId: streamID, StreamName: "live+demo",
			SourceGeneration: uuid.NewString(), Platform: strings.Repeat("unbounded-", 100),
			State: ipcpb.RestreamState_RESTREAM_STATE_IDLE, Reason: ipcpb.RestreamReason_RESTREAM_REASON_COMPLETED,
			StartedAtMs: 1_000, EndedAtMs: 2_000, DurationMs: 5_000,
			BytesSent: 42, BytesObserved: true, SourceEventId: "restream-event-platform",
		}
		trigger := &ipcpb.MistTrigger{
			NodeId: "edge-eu", TriggerType: "RESTREAM_STATUS_FINAL", RequestId: report.SourceEventId,
			Timestamp: report.EndedAtMs, TenantId: &tenantID, StreamId: &streamID,
			TriggerPayload: &ipcpb.MistTrigger_RestreamStatus{RestreamStatus: report},
		}
		payload, err := proto.Marshal(trigger)
		if err != nil {
			t.Fatal(err)
		}
		if err := handler.HandleRawMistTriggerMessage(context.Background(), kafka.Message{
			Value: payload, Headers: map[string]string{"tenant_id": tenantID, "source_event_id": report.SourceEventId},
		}); err != nil {
			t.Fatal(err)
		}
		batch := conn.batches["periscope.restream_sessions_final"]
		if batch == nil || len(batch.rows) != 1 || batch.rows[0][12] != "custom" || batch.rows[0][15] != uint64(1_000) {
			t.Fatalf("platform/duration not bounded: %#v", batch)
		}
	})
}

func TestRawStreamEndProjectsFinalSessionWithPayloadStreamID(t *testing.T) {
	conn := newFakeClickhouseConn()
	handler := NewAnalyticsHandler(conn, logging.NewLogger(), nil)
	tenantID := uuid.NewString()
	streamID := uuid.NewString()
	startedAt := time.Unix(1710000000, 0).UTC()
	endedAt := startedAt.Add(10 * time.Minute)
	conn.addQueryRow("periscope.stream_event_log", startedAt.UnixMilli())
	trigger := &ipcpb.MistTrigger{
		NodeId:      "edge-1",
		TriggerType: "STREAM_END",
		RequestId:   "source-event-stream-end",
		Timestamp:   endedAt.UnixMilli(),
		TenantId:    &tenantID,
		TriggerPayload: &ipcpb.MistTrigger_StreamEnd{
			StreamEnd: &ipcpb.StreamEndTrigger{
				StreamName: "live+demo",
				StreamId:   &streamID,
			},
		},
	}
	payload, err := proto.Marshal(trigger)
	if err != nil {
		t.Fatalf("marshal trigger: %v", err)
	}

	err = handler.HandleRawMistTriggerMessage(context.Background(), kafka.Message{
		Value: payload,
		Headers: map[string]string{
			"source_event_id": "source-event-stream-end",
			"trigger_type":    "STREAM_END",
			"node_id":         "edge-1",
		},
		Topic: "analytics.raw_mist_triggers",
	})
	if err != nil {
		t.Fatalf("HandleRawMistTriggerMessage: %v", err)
	}

	finalBatch := conn.batches["periscope.stream_sessions_final"]
	if finalBatch == nil || len(finalBatch.rows) != 1 {
		t.Fatalf("expected stream_sessions_final row, got %#v", finalBatch)
	}
	if got := finalBatch.rows[0][2]; got != uuid.MustParse(streamID) {
		t.Fatalf("expected payload stream_id %s, got %#v", streamID, got)
	}
}

func TestRawStreamEndWithMissingStartWritesAnomalous(t *testing.T) {
	conn := newFakeClickhouseConn()
	handler := NewAnalyticsHandler(conn, logging.NewLogger(), nil)
	tenantID := uuid.NewString()
	streamID := uuid.NewString()
	endedAt := time.Unix(1710000600, 0).UTC()
	trigger := &ipcpb.MistTrigger{
		NodeId:      "edge-1",
		TriggerType: "STREAM_END",
		RequestId:   "source-event-stream-end",
		Timestamp:   endedAt.UnixMilli(),
		TenantId:    &tenantID,
		TriggerPayload: &ipcpb.MistTrigger_StreamEnd{
			StreamEnd: &ipcpb.StreamEndTrigger{
				StreamName: "live+demo",
				StreamId:   &streamID,
			},
		},
	}
	payload, err := proto.Marshal(trigger)
	if err != nil {
		t.Fatalf("marshal trigger: %v", err)
	}

	err = handler.HandleRawMistTriggerMessage(context.Background(), kafka.Message{
		Value: payload,
		Headers: map[string]string{
			"source_event_id": "source-event-stream-end",
			"trigger_type":    "STREAM_END",
			"node_id":         "edge-1",
			"received_at_ms":  endedAt.Format(time.RFC3339),
		},
		Topic: "analytics.raw_mist_triggers",
	})
	if err != nil {
		t.Fatalf("HandleRawMistTriggerMessage: %v", err)
	}

	if finalBatch := conn.batches["periscope.stream_sessions_final"]; finalBatch != nil && len(finalBatch.rows) > 0 {
		t.Fatalf("unexpected stream_sessions_final rows for missing start: %#v", finalBatch.rows)
	}
	anomalousBatch := conn.batches["periscope.stream_sessions_anomalous"]
	if anomalousBatch == nil || len(anomalousBatch.rows) != 1 {
		t.Fatalf("expected stream_sessions_anomalous row, got %#v", anomalousBatch)
	}
	row := anomalousBatch.rows[0]
	if row[8] != endedAt.UnixMilli() {
		t.Fatalf("expected closed_at_ms %d, got %#v", endedAt.UnixMilli(), row[8])
	}
	if row[9] != "missing_start" {
		t.Fatalf("expected closed_reason missing_start, got %#v", row[9])
	}
}

func TestRawStreamEndUsesEventLogStart(t *testing.T) {
	conn := newFakeClickhouseConn()
	handler := NewAnalyticsHandler(conn, logging.NewLogger(), nil)
	tenantID := uuid.NewString()
	streamID := uuid.NewString()
	startedAt := time.Unix(1710000000, 0).UTC()
	endedAt := startedAt.Add(10*time.Minute + 789*time.Millisecond)
	conn.addQueryRow("periscope.stream_event_log", startedAt.UnixMilli())
	trigger := &ipcpb.MistTrigger{
		NodeId:      "edge-1",
		TriggerType: "STREAM_END",
		RequestId:   "source-event-stream-end",
		Timestamp:   endedAt.UnixMilli(),
		TenantId:    &tenantID,
		TriggerPayload: &ipcpb.MistTrigger_StreamEnd{
			StreamEnd: &ipcpb.StreamEndTrigger{
				StreamName: "live+demo",
				StreamId:   &streamID,
			},
		},
	}
	payload, err := proto.Marshal(trigger)
	if err != nil {
		t.Fatalf("marshal trigger: %v", err)
	}

	err = handler.HandleRawMistTriggerMessage(context.Background(), kafka.Message{
		Value: payload,
		Headers: map[string]string{
			"source_event_id": "source-event-stream-end",
			"trigger_type":    "STREAM_END",
			"node_id":         "edge-1",
			"received_at_ms":  endedAt.Format(time.RFC3339),
		},
		Topic: "analytics.raw_mist_triggers",
	})
	if err != nil {
		t.Fatalf("HandleRawMistTriggerMessage: %v", err)
	}

	finalBatch := conn.batches["periscope.stream_sessions_final"]
	if finalBatch == nil || len(finalBatch.rows) != 1 {
		t.Fatalf("expected stream_sessions_final row, got %#v", finalBatch)
	}
	row := finalBatch.rows[0]
	if row[14] != startedAt.UnixMilli() {
		t.Fatalf("expected event-log source_started_at_ms %d, got %#v", startedAt.UnixMilli(), row[14])
	}
	if row[15] != endedAt.UnixMilli() {
		t.Fatalf("expected source_ended_at_ms %d, got %#v", endedAt.UnixMilli(), row[15])
	}
	var eventLogQuery *fakeQuery
	for i := range conn.queries {
		if conn.queries[i].table == "periscope.stream_event_log" {
			eventLogQuery = &conn.queries[i]
			break
		}
	}
	if eventLogQuery == nil || len(eventLogQuery.args) == 0 {
		t.Fatal("expected event-log start lookup")
	}
	if !strings.Contains(eventLogQuery.query, "toUnixTimestamp64Milli") {
		t.Fatalf("event-log lookup must return signed milliseconds for int64 scan, got query %q", eventLogQuery.query)
	}
	gotBoundary, ok := eventLogQuery.args[len(eventLogQuery.args)-1].(time.Time)
	if !ok {
		t.Fatalf("prior-end boundary type = %T, want time.Time", eventLogQuery.args[len(eventLogQuery.args)-1])
	}
	wantBoundary := endedAt.Truncate(time.Second)
	if !gotBoundary.Equal(wantBoundary) {
		t.Fatalf("prior-end boundary = %v, want current end second %v", gotBoundary, wantBoundary)
	}
}

func TestRawStreamEndUsesOfflineCurrentStartedAt(t *testing.T) {
	conn := newFakeClickhouseConn()
	handler := NewAnalyticsHandler(conn, logging.NewLogger(), nil)
	tenantID := uuid.NewString()
	streamID := uuid.NewString()
	clusterID := "cluster-a"
	startedAt := time.Unix(1710000000, 0).UTC()
	endedAt := startedAt.Add(10 * time.Minute)
	conn.addQueryRow("periscope.stream_state_current", startedAt.UnixMilli())
	trigger := &ipcpb.MistTrigger{
		NodeId:      "edge-1",
		ClusterId:   &clusterID,
		TriggerType: "STREAM_END",
		RequestId:   "source-event-stream-end",
		Timestamp:   endedAt.UnixMilli(),
		TenantId:    &tenantID,
		TriggerPayload: &ipcpb.MistTrigger_StreamEnd{
			StreamEnd: &ipcpb.StreamEndTrigger{
				StreamName: "live+demo",
				StreamId:   &streamID,
			},
		},
	}
	payload, err := proto.Marshal(trigger)
	if err != nil {
		t.Fatalf("marshal trigger: %v", err)
	}

	err = handler.HandleRawMistTriggerMessage(context.Background(), kafka.Message{
		Value: payload,
		Headers: map[string]string{
			"source_event_id": "source-event-stream-end",
			"trigger_type":    "STREAM_END",
			"node_id":         "edge-1",
			"received_at_ms":  endedAt.Format(time.RFC3339),
		},
		Topic: "analytics.raw_mist_triggers",
	})
	if err != nil {
		t.Fatalf("HandleRawMistTriggerMessage: %v", err)
	}

	var foundCurrentLookup bool
	for _, q := range conn.queries {
		if q.table != "periscope.stream_state_current" {
			continue
		}
		foundCurrentLookup = true
		if strings.Contains(q.query, "status = 'live'") {
			t.Fatalf("STREAM_END final projection must accept preserved offline started_at, got query %q", q.query)
		}
		if !strings.Contains(q.query, "updated_at <= ?") {
			t.Fatalf("expected STREAM_END lookup to stay within the ended interval, got query %q", q.query)
		}
	}
	if !foundCurrentLookup {
		t.Fatal("expected stream_state_current fallback lookup")
	}

	finalBatch := conn.batches["periscope.stream_sessions_final"]
	if finalBatch == nil || len(finalBatch.rows) != 1 {
		t.Fatalf("expected stream_sessions_final row, got %#v", finalBatch)
	}
	row := finalBatch.rows[0]
	if row[14] != startedAt.UnixMilli() {
		t.Fatalf("expected source_started_at_ms %d, got %#v", startedAt.UnixMilli(), row[14])
	}
	if row[15] != endedAt.UnixMilli() {
		t.Fatalf("expected source_ended_at_ms %d, got %#v", endedAt.UnixMilli(), row[15])
	}
}

func TestRawProcessingFinalUsesPayloadClusterID(t *testing.T) {
	conn := newFakeClickhouseConn()
	handler := NewAnalyticsHandler(conn, logging.NewLogger(), nil)
	tenantID := uuid.NewString()
	streamID := uuid.NewString()
	clusterID := "marketplace-edge-a"
	trigger := &ipcpb.MistTrigger{
		NodeId:      "edge-1",
		TriggerType: "LIVEPEER_SEGMENT_COMPLETE",
		RequestId:   "source-event-processing",
		Timestamp:   time.Now().UnixMilli(),
		TenantId:    &tenantID,
		TriggerPayload: &ipcpb.MistTrigger_ProcessBilling{
			ProcessBilling: &ipcpb.ProcessBillingEvent{
				NodeId:        "edge-1",
				StreamName:    "live+demo",
				ProcessType:   "Livepeer",
				DurationMs:    2000,
				TenantId:      &tenantID,
				StreamId:      &streamID,
				OutputCodec:   stringPtr("h264"),
				ClusterId:     &clusterID,
				SegmentNumber: int32Ptr(42),
			},
		},
	}
	payload, err := proto.Marshal(trigger)
	if err != nil {
		t.Fatalf("marshal trigger: %v", err)
	}

	err = handler.HandleRawMistTriggerMessage(context.Background(), kafka.Message{
		Value: payload,
		Headers: map[string]string{
			"source_event_id": "source-event-processing",
			"trigger_type":    "LIVEPEER_SEGMENT_COMPLETE",
			"node_id":         "edge-1",
		},
		Topic: "analytics.raw_mist_triggers",
	})
	if err != nil {
		t.Fatalf("HandleRawMistTriggerMessage: %v", err)
	}

	finalBatch := conn.batches["periscope.processing_segments_final"]
	if finalBatch == nil || len(finalBatch.rows) != 1 {
		t.Fatalf("expected processing_segments_final row, got %#v", finalBatch)
	}
	if got := finalBatch.rows[0][8]; got != clusterID {
		t.Fatalf("expected payload cluster_id %q, got %#v", clusterID, got)
	}
}

func TestPushRewritePreservesZeroPublisherCoordinateWhenPresent(t *testing.T) {
	conn := newFakeClickhouseConn()
	handler := NewAnalyticsHandler(conn, logging.NewLogger(), nil)
	tenantID := uuid.NewString()
	streamID := uuid.NewString()
	lat := float64(52.3676)
	lon := float64(0)
	data := mustMistTriggerData(t, &ipcpb.MistTrigger{
		StreamId: &streamID,
		NodeId:   "edge-eu-1",
		TriggerPayload: &ipcpb.MistTrigger_PushRewrite{
			PushRewrite: &ipcpb.PushRewriteTrigger{
				StreamName:         "live+demo",
				PushUrl:            "rtmp://edge-ingest.example/live/demo",
				PublisherLatitude:  &lat,
				PublisherLongitude: &lon,
			},
		},
	})
	event := kafka.AnalyticsEvent{
		EventID:   uuid.NewString(),
		EventType: "push_rewrite",
		Timestamp: time.Now(),
		Source:    "decklog",
		TenantID:  tenantID,
		Data:      data,
	}

	if err := handler.HandleAnalyticsEvent(event); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	batch := conn.batches["stream_event_log"]
	if batch == nil || len(batch.rows) != 1 {
		t.Fatalf("expected stream_event_log row, got %#v", batch)
	}
	// Positional: stream_event_log's INSERT column list is
	//   0 timestamp, 1 event_id, 2 tenant_id, 3 stream_id, 4 internal_name,
	//   5 node_id, 6 cluster_id, 7 event_type, 8 status,
	//   9 request_url, 10 protocol, 11 latitude, 12 longitude, ...
	row := batch.rows[0]
	const latIdx, lonIdx = 11, 12
	if got, ok := row[latIdx].(*float64); !ok || got == nil || *got != lat {
		t.Fatalf("expected latitude %v, got %#v", lat, row[latIdx])
	}
	if got, ok := row[lonIdx].(*float64); !ok || got == nil || *got != lon {
		t.Fatalf("expected longitude %v, got %#v", lon, row[lonIdx])
	}
	stateBatch := conn.batches["stream_state_current"]
	if stateBatch == nil || len(stateBatch.rows) != 1 {
		t.Fatalf("expected stream_state_current row, got %#v", stateBatch)
	}
	stateRow := stateBatch.rows[0]
	if stateRow[4] != "live" || stateRow[5] != "UNKNOWN" {
		t.Fatalf("expected live UNKNOWN state, got status=%#v buffer=%#v", stateRow[4], stateRow[5])
	}
	if got, ok := stateRow[23].(*time.Time); !ok || got == nil || !got.Equal(event.Timestamp) {
		t.Fatalf("expected started_at %v, got %#v", event.Timestamp, stateRow[23])
	}
}

func TestPushRewriteStartedAtLookupRequiresLiveState(t *testing.T) {
	conn := newFakeClickhouseConn()
	handler := NewAnalyticsHandler(conn, logging.NewLogger(), nil)
	tenantID := uuid.NewString()
	streamID := uuid.NewString()
	data := mustMistTriggerData(t, &ipcpb.MistTrigger{
		StreamId: &streamID,
		NodeId:   "edge-eu-1",
		TriggerPayload: &ipcpb.MistTrigger_PushRewrite{
			PushRewrite: &ipcpb.PushRewriteTrigger{StreamName: "live+demo"},
		},
	})
	event := kafka.AnalyticsEvent{
		EventID:   uuid.NewString(),
		EventType: "push_rewrite",
		Timestamp: time.Unix(1710000000, 0),
		Source:    "decklog",
		TenantID:  tenantID,
		Data:      data,
	}

	if err := handler.HandleAnalyticsEvent(event); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var found bool
	for _, q := range conn.queries {
		if q.table != "periscope.stream_state_current" {
			continue
		}
		found = true
		if !strings.Contains(q.query, "AND status = ?") {
			t.Fatalf("expected live-only current-state lookup, got query %q", q.query)
		}
		if len(q.args) != 3 || q.args[2] != "live" {
			t.Fatalf("expected live status arg, got %#v", q.args)
		}
	}
	if !found {
		t.Fatal("expected stream_state_current lookup")
	}
}

func TestStreamLifecycleStartedAtLookupRequiresLiveState(t *testing.T) {
	conn := newFakeClickhouseConn()
	handler := NewAnalyticsHandler(conn, logging.NewLogger(), nil)
	tenantID := uuid.NewString()
	streamID := uuid.NewString()
	data := mustMistTriggerData(t, &ipcpb.MistTrigger{
		StreamId: &streamID,
		NodeId:   "edge-eu-1",
		TriggerPayload: &ipcpb.MistTrigger_StreamLifecycleUpdate{
			StreamLifecycleUpdate: &ipcpb.StreamLifecycleUpdate{
				InternalName: "live+demo",
				Status:       "live",
			},
		},
	})
	event := kafka.AnalyticsEvent{
		EventID:   uuid.NewString(),
		EventType: "stream_lifecycle_update",
		Timestamp: time.Unix(1710000000, 0),
		Source:    "decklog",
		TenantID:  tenantID,
		Data:      data,
	}

	if err := handler.HandleAnalyticsEvent(event); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var found bool
	for _, q := range conn.queries {
		if q.table != "periscope.stream_state_current" {
			continue
		}
		found = true
		if !strings.Contains(q.query, "AND status = ?") {
			t.Fatalf("expected live-only current-state lookup, got query %q", q.query)
		}
		if len(q.args) != 3 || q.args[2] != "live" {
			t.Fatalf("expected live status arg, got %#v", q.args)
		}
	}
	if !found {
		t.Fatal("expected stream_state_current lookup")
	}
	if strings.Contains(conn.queries[0].query, "toUnixTimestamp") {
		t.Fatalf("expected DateTime lookup, got query %q", conn.queries[0].query)
	}

	stateBatch := conn.batches["stream_state_current"]
	if stateBatch == nil || len(stateBatch.rows) != 1 {
		t.Fatalf("expected stream_state_current row, got %#v", stateBatch)
	}
	if startedAt, ok := stateBatch.rows[0][23].(*time.Time); !ok || startedAt == nil || !startedAt.Equal(event.Timestamp) {
		t.Fatalf("expected started_at %v, got %#v", event.Timestamp, stateBatch.rows[0][23])
	}
}

func TestStreamLifecyclePreservesExistingLiveStartedAt(t *testing.T) {
	conn := newFakeClickhouseConn()
	handler := NewAnalyticsHandler(conn, logging.NewLogger(), nil)
	tenantID := uuid.NewString()
	streamID := uuid.NewString()
	startedAt := time.Unix(1709990000, 0).UTC()
	conn.addQueryRow("periscope.stream_state_current", startedAt)
	data := mustMistTriggerData(t, &ipcpb.MistTrigger{
		StreamId: &streamID,
		NodeId:   "edge-eu-1",
		TriggerPayload: &ipcpb.MistTrigger_StreamLifecycleUpdate{
			StreamLifecycleUpdate: &ipcpb.StreamLifecycleUpdate{
				InternalName: "live+demo",
				Status:       "live",
			},
		},
	})
	event := kafka.AnalyticsEvent{
		EventID:   uuid.NewString(),
		EventType: "stream_lifecycle_update",
		Timestamp: time.Unix(1710000000, 0),
		Source:    "decklog",
		TenantID:  tenantID,
		Data:      data,
	}

	if err := handler.HandleAnalyticsEvent(event); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	stateBatch := conn.batches["stream_state_current"]
	if stateBatch == nil || len(stateBatch.rows) != 1 {
		t.Fatalf("expected stream_state_current row, got %#v", stateBatch)
	}
	if got, ok := stateBatch.rows[0][23].(*time.Time); !ok || got == nil || !got.Equal(startedAt) {
		t.Fatalf("expected started_at %v, got %#v", startedAt, got)
	}
}

func TestPushRewriteDuplicateStillRefreshesCurrentState(t *testing.T) {
	conn := newFakeClickhouseConn()
	handler := NewAnalyticsHandler(conn, logging.NewLogger(), nil)
	tenantID := uuid.NewString()
	streamID := uuid.NewString()
	eventID := uuid.New()
	conn.addDuplicate("stream_event_log", eventID)
	data := mustMistTriggerData(t, &ipcpb.MistTrigger{
		StreamId: &streamID,
		NodeId:   "edge-eu-1",
		TriggerPayload: &ipcpb.MistTrigger_PushRewrite{
			PushRewrite: &ipcpb.PushRewriteTrigger{StreamName: "live+demo"},
		},
	})
	event := kafka.AnalyticsEvent{
		EventID:   eventID.String(),
		EventType: "push_rewrite",
		Timestamp: time.Unix(1710000000, 0),
		Source:    "decklog",
		TenantID:  tenantID,
		Data:      data,
	}

	if err := handler.HandleAnalyticsEvent(event); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if batch := conn.batches["stream_state_current"]; batch == nil || len(batch.rows) != 1 {
		t.Fatalf("expected duplicate push_rewrite to refresh current state, got %#v", batch)
	}
	if batch := conn.batches["stream_event_log"]; batch != nil {
		t.Fatalf("expected duplicate push_rewrite to skip event log insert, got %#v", batch.rows)
	}
}

func TestStreamEndWritesCurrentStateOffline(t *testing.T) {
	conn := newFakeClickhouseConn()
	handler := NewAnalyticsHandler(conn, logging.NewLogger(), nil)
	tenantID := uuid.NewString()
	streamID := uuid.NewString()
	eventTime := time.Unix(1710000000, 0)
	data := mustMistTriggerData(t, &ipcpb.MistTrigger{
		StreamId:  &streamID,
		NodeId:    "edge-eu-1",
		ClusterId: stringPtr("media-eu-1"),
		TriggerPayload: &ipcpb.MistTrigger_StreamEnd{
			StreamEnd: &ipcpb.StreamEndTrigger{
				StreamName:      "live+demo",
				UploadedBytes:   int64Ptr(1024),
				DownloadedBytes: int64Ptr(2048),
				ViewerSeconds:   int64Ptr(300),
			},
		},
	})
	event := kafka.AnalyticsEvent{
		EventID:   uuid.NewString(),
		EventType: "stream_end",
		Timestamp: eventTime,
		Source:    "decklog",
		TenantID:  tenantID,
		Data:      data,
	}

	if err := handler.HandleAnalyticsEvent(event); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	stateBatch := conn.batches["stream_state_current"]
	if stateBatch == nil || len(stateBatch.rows) != 1 {
		t.Fatalf("expected stream_state_current row, got %#v", stateBatch)
	}
	stateRow := stateBatch.rows[0]
	if stateRow[2] != "demo" {
		t.Fatalf("expected normalized internal name demo, got %#v", stateRow[2])
	}
	if stateRow[3] != "edge-eu-1" {
		t.Fatalf("expected node edge-eu-1, got %#v", stateRow[3])
	}
	if stateRow[4] != "offline" {
		t.Fatalf("expected offline status, got %#v", stateRow[4])
	}
	if stateRow[5] != "EMPTY" {
		t.Fatalf("expected EMPTY buffer state, got %#v", stateRow[5])
	}
	if stateRow[6] != uint32(0) || stateRow[7] != uint16(0) {
		t.Fatalf("expected zero viewers/inputs, got viewers=%#v inputs=%#v", stateRow[6], stateRow[7])
	}
	if stateRow[8] != uint64(1024) || stateRow[9] != uint64(2048) || stateRow[10] != uint64(300) {
		t.Fatalf("expected final byte/viewer counters, got uploaded=%#v downloaded=%#v viewerSeconds=%#v", stateRow[8], stateRow[9], stateRow[10])
	}
	if stateRow[24] != eventTime {
		t.Fatalf("expected updated_at %v, got %#v", eventTime, stateRow[24])
	}

	eventBatch := conn.batches["stream_event_log"]
	if eventBatch == nil || len(eventBatch.rows) != 1 {
		t.Fatalf("expected stream_event_log row, got %#v", eventBatch)
	}
	if eventBatch.rows[0][7] != "stream_end" {
		t.Fatalf("expected stream_end event row, got %#v", eventBatch.rows[0][7])
	}
}

func TestStreamEndDuplicateStillRefreshesCurrentState(t *testing.T) {
	conn := newFakeClickhouseConn()
	handler := NewAnalyticsHandler(conn, logging.NewLogger(), nil)
	tenantID := uuid.NewString()
	streamID := uuid.NewString()
	eventID := uuid.New()
	conn.addDuplicate("stream_event_log", eventID)
	data := mustMistTriggerData(t, &ipcpb.MistTrigger{
		StreamId: &streamID,
		NodeId:   "edge-eu-1",
		TriggerPayload: &ipcpb.MistTrigger_StreamEnd{
			StreamEnd: &ipcpb.StreamEndTrigger{StreamName: "live+demo"},
		},
	})
	event := kafka.AnalyticsEvent{
		EventID:   eventID.String(),
		EventType: "stream_end",
		Timestamp: time.Unix(1710000060, 0),
		Source:    "decklog",
		TenantID:  tenantID,
		Data:      data,
	}

	if err := handler.HandleAnalyticsEvent(event); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if batch := conn.batches["stream_state_current"]; batch == nil || len(batch.rows) != 1 {
		t.Fatalf("expected duplicate stream_end to refresh current state, got %#v", batch)
	}
	if batch := conn.batches["stream_event_log"]; batch != nil {
		t.Fatalf("expected duplicate stream_end to skip event log insert, got %#v", batch.rows)
	}
}

func TestStreamEndUsesPayloadStreamIDWhenEnvelopeMissing(t *testing.T) {
	conn := newFakeClickhouseConn()
	handler := NewAnalyticsHandler(conn, logging.NewLogger(), nil)
	tenantID := uuid.NewString()
	streamID := uuid.NewString()
	data := mustMistTriggerData(t, &ipcpb.MistTrigger{
		NodeId: "edge-eu-1",
		TriggerPayload: &ipcpb.MistTrigger_StreamEnd{
			StreamEnd: &ipcpb.StreamEndTrigger{
				StreamName: "live+demo",
				StreamId:   stringPtr(streamID),
			},
		},
	})
	event := kafka.AnalyticsEvent{
		EventID:   uuid.NewString(),
		EventType: "stream_end",
		Timestamp: time.Unix(1710000120, 0),
		Source:    "decklog",
		TenantID:  tenantID,
		Data:      data,
	}

	if err := handler.HandleAnalyticsEvent(event); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	batch := conn.batches["stream_state_current"]
	if batch == nil || len(batch.rows) != 1 {
		t.Fatalf("expected stream_state_current row, got %#v", batch)
	}
	if got := batch.rows[0][1]; got != uuid.MustParse(streamID) {
		t.Fatalf("expected payload stream_id %s, got %#v", streamID, got)
	}
}

func TestMistTriggerStreamIDFallsBackToLifecyclePayloads(t *testing.T) {
	streamID := uuid.NewString()
	tests := map[string]*ipcpb.MistTrigger{
		"stream_buffer": {
			TriggerPayload: &ipcpb.MistTrigger_StreamBuffer{StreamBuffer: &ipcpb.StreamBufferTrigger{StreamId: &streamID}},
		},
		"track_list": {
			TriggerPayload: &ipcpb.MistTrigger_TrackList{TrackList: &ipcpb.StreamTrackListTrigger{StreamId: &streamID}},
		},
		"clip_lifecycle": {
			TriggerPayload: &ipcpb.MistTrigger_ClipLifecycleData{ClipLifecycleData: &ipcpb.ClipLifecycleData{StreamId: &streamID}},
		},
		"dvr_lifecycle": {
			TriggerPayload: &ipcpb.MistTrigger_DvrLifecycleData{DvrLifecycleData: &ipcpb.DVRLifecycleData{StreamId: &streamID}},
		},
		"load_balancing": {
			TriggerPayload: &ipcpb.MistTrigger_LoadBalancingData{LoadBalancingData: &ipcpb.LoadBalancingData{StreamId: &streamID}},
		},
		"storage_lifecycle": {
			TriggerPayload: &ipcpb.MistTrigger_StorageLifecycleData{StorageLifecycleData: &ipcpb.StorageLifecycleData{StreamId: &streamID}},
		},
	}

	for name, trigger := range tests {
		t.Run(name, func(t *testing.T) {
			if got := mistTriggerStreamID(trigger); got != streamID {
				t.Fatalf("mistTriggerStreamID = %q, want %q", got, streamID)
			}
		})
	}
}

// TestStorageLifecycleIsDiagnosticOnly pins the invariant that the sidecar
// storage_lifecycle stream is diagnostic: every action writes ONLY to
// storage_events and never touches artifact_state_current. In particular
// ACTION_SYNCED — emitted before Foghorn validates the sync attempt — must not
// flip the authoritative sync state, which comes solely from Foghorn's validated
// Clip/DVR/Vod lifecycle events.
func TestStorageLifecycleIsDiagnosticOnly(t *testing.T) {
	actions := []ipcpb.StorageLifecycleData_Action{
		ipcpb.StorageLifecycleData_ACTION_SYNCED,
		ipcpb.StorageLifecycleData_ACTION_SYNC_STARTED,
		ipcpb.StorageLifecycleData_ACTION_EVICTED,
		ipcpb.StorageLifecycleData_ACTION_CACHED,
		ipcpb.StorageLifecycleData_ACTION_DELETED,
		ipcpb.StorageLifecycleData_ACTION_SYNC_FAILED,
		ipcpb.StorageLifecycleData_ACTION_LOCAL_MISSING,
	}
	for _, action := range actions {
		t.Run(action.String(), func(t *testing.T) {
			conn := newFakeClickhouseConn()
			handler := NewAnalyticsHandler(conn, logging.NewLogger(), nil)
			tenantID := uuid.NewString()
			streamID := uuid.NewString()
			localPath := "/srv/cache/asset-hash"
			data := mustMistTriggerData(t, &ipcpb.MistTrigger{
				StreamId: &streamID,
				TriggerPayload: &ipcpb.MistTrigger_StorageLifecycleData{
					StorageLifecycleData: &ipcpb.StorageLifecycleData{
						Action:    action,
						AssetType: "vod",
						AssetHash: "asset-hash",
						StreamId:  &streamID,
						SizeBytes: 512,
						LocalPath: &localPath,
					},
				},
			})
			event := kafka.AnalyticsEvent{
				EventID:   uuid.NewString(),
				EventType: "storage_lifecycle",
				Timestamp: time.Now(),
				Source:    "decklog",
				TenantID:  tenantID,
				Data:      data,
			}

			if err := handler.HandleAnalyticsEvent(event); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			eventBatch := conn.batches["storage_events"]
			if eventBatch == nil || len(eventBatch.rows) != 1 {
				t.Fatalf("expected one storage_events row, got %#v", eventBatch)
			}
			if stateBatch := conn.batches["artifact_state_current"]; stateBatch != nil && len(stateBatch.rows) > 0 {
				t.Fatalf("storage_lifecycle must not write artifact_state_current, got %#v", stateBatch.rows)
			}
		})
	}
}

func TestDVRLifecycleUsesPayloadNodeWhenEnvelopeMissing(t *testing.T) {
	conn := newFakeClickhouseConn()
	handler := NewAnalyticsHandler(conn, logging.NewLogger(), nil)
	tenantID := uuid.NewString()
	streamID := uuid.NewString()
	nodeID := "edge-eu-1"
	data := mustMistTriggerData(t, &ipcpb.MistTrigger{
		StreamId: &streamID,
		TriggerPayload: &ipcpb.MistTrigger_DvrLifecycleData{
			DvrLifecycleData: &ipcpb.DVRLifecycleData{
				Status:             ipcpb.DVRLifecycleData_STATUS_STOPPED,
				DvrHash:            "dvr-hash",
				TenantId:           &tenantID,
				StreamInternalName: stringPtr("demo-stream"),
				NodeId:             &nodeID,
			},
		},
	})
	event := kafka.AnalyticsEvent{
		EventID:   uuid.NewString(),
		EventType: "dvr_lifecycle",
		Timestamp: time.Now(),
		Source:    "decklog",
		TenantID:  tenantID,
		Data:      data,
	}

	if err := handler.HandleAnalyticsEvent(event); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	stateBatch := conn.batches["artifact_state_current"]
	if stateBatch == nil || len(stateBatch.rows) != 1 {
		t.Fatalf("expected artifact_state_current row, got %#v", stateBatch)
	}
	if got, ok := stateBatch.rows[0][16].(*string); !ok || got == nil || *got != nodeID {
		t.Fatalf("processing_node_id = %#v, want %q", got, nodeID)
	}

	eventBatch := conn.batches["artifact_events"]
	if eventBatch == nil || len(eventBatch.rows) != 1 {
		t.Fatalf("expected artifact_events row, got %#v", eventBatch)
	}
	if got, ok := eventBatch.rows[0][12].(*string); !ok || got == nil || *got != nodeID {
		t.Fatalf("ingest_node_id = %#v, want %q", got, nodeID)
	}
}

func TestViewerConnectionDuplicateEventSkipped(t *testing.T) {
	conn := newFakeClickhouseConn()
	handler := NewAnalyticsHandler(conn, logging.NewLogger(), nil)
	streamID := uuid.NewString()
	eventID := uuid.New()
	conn.addDuplicate("viewer_connection_events", eventID)
	data := mustMistTriggerData(t, &ipcpb.MistTrigger{
		StreamId: &streamID,
		TriggerPayload: &ipcpb.MistTrigger_ViewerConnect{
			ViewerConnect: &ipcpb.ViewerConnectTrigger{
				StreamName: "live+demo",
				SessionId:  "sess-3",
				Connector:  "hls",
				Host:       "1.2.3.4",
			},
		},
	})
	event := kafka.AnalyticsEvent{
		EventID:   eventID.String(),
		EventType: "viewer_connect",
		Timestamp: time.Now(),
		Source:    "decklog",
		TenantID:  uuid.NewString(),
		Data:      data,
	}

	if err := handler.HandleAnalyticsEvent(event); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if batch := conn.batches["viewer_connection_events"]; batch != nil {
		t.Fatalf("expected duplicate event to skip insert, got %#v", batch.rows)
	}
}

func TestViewerConnectionClusterContextDoesNotFabricateAttribution(t *testing.T) {
	conn := newFakeClickhouseConn()
	handler := NewAnalyticsHandler(conn, logging.NewLogger(), nil)
	tenantID := uuid.NewString()
	streamID := uuid.NewString()

	t.Run("cluster remains empty when only origin is present", func(t *testing.T) {
		clusterFromOrigin := "origin-cluster-a"
		data := mustMistTriggerData(t, &ipcpb.MistTrigger{
			StreamId:        &streamID,
			OriginClusterId: &clusterFromOrigin,
			TriggerPayload: &ipcpb.MistTrigger_ViewerConnect{
				ViewerConnect: &ipcpb.ViewerConnectTrigger{
					StreamName: "live+demo",
					SessionId:  "sess-origin",
					Connector:  "hls",
					Host:       "1.2.3.4",
				},
			},
		})
		event := kafka.AnalyticsEvent{
			EventID:   uuid.NewString(),
			EventType: "viewer_connect",
			Timestamp: time.Now(),
			Source:    "decklog",
			TenantID:  tenantID,
			Data:      data,
		}

		if err := handler.HandleAnalyticsEvent(event); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		batch := conn.batches["viewer_connection_events"]
		if batch == nil || len(batch.rows) == 0 {
			t.Fatalf("expected viewer_connection_events row, got %#v", batch)
		}
		row := batch.rows[len(batch.rows)-1]
		if row[11] != "" {
			t.Fatalf("expected empty serving cluster without authenticated cluster attribution, got %#v", row[11])
		}
		if row[12] != clusterFromOrigin {
			t.Fatalf("expected origin_cluster_id %q, got %#v", clusterFromOrigin, row[12])
		}
	})

	t.Run("origin remains empty when only serving cluster is present", func(t *testing.T) {
		clusterID := "local-cluster-b"
		data := mustMistTriggerData(t, &ipcpb.MistTrigger{
			StreamId:  &streamID,
			ClusterId: &clusterID,
			TriggerPayload: &ipcpb.MistTrigger_ViewerConnect{
				ViewerConnect: &ipcpb.ViewerConnectTrigger{
					StreamName: "live+demo",
					SessionId:  "sess-cluster",
					Connector:  "webrtc",
					Host:       "4.3.2.1",
				},
			},
		})
		event := kafka.AnalyticsEvent{
			EventID:   uuid.NewString(),
			EventType: "viewer_connect",
			Timestamp: time.Now(),
			Source:    "decklog",
			TenantID:  tenantID,
			Data:      data,
		}

		if err := handler.HandleAnalyticsEvent(event); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		batch := conn.batches["viewer_connection_events"]
		if batch == nil || len(batch.rows) == 0 {
			t.Fatalf("expected viewer_connection_events row, got %#v", batch)
		}
		row := batch.rows[len(batch.rows)-1]
		if row[11] != clusterID {
			t.Fatalf("expected cluster_id %q, got %#v", clusterID, row[11])
		}
		if row[12] != "" {
			t.Fatalf("expected empty origin cluster when no origin attribution was observed, got %#v", row[12])
		}
	})
}

func TestHandleAnalyticsEventUnknownTypeSkipped(t *testing.T) {
	conn := newFakeClickhouseConn()
	handler := NewAnalyticsHandler(conn, logging.NewLogger(), nil)
	event := kafka.AnalyticsEvent{
		EventID:   uuid.NewString(),
		EventType: "totally_unknown",
		Timestamp: time.Now(),
		Source:    "decklog",
		TenantID:  uuid.NewString(),
		Data:      map[string]interface{}{"ignored": true},
	}

	if err := handler.HandleAnalyticsEvent(event); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(conn.batches) != 0 {
		t.Fatalf("expected no batches, got %#v", conn.batches)
	}
}

func TestClipLifecyclePersistsServingAndOriginClusterAttribution(t *testing.T) {
	conn := newFakeClickhouseConn()
	handler := NewAnalyticsHandler(conn, logging.NewLogger(), nil)
	tenantID := uuid.NewString()
	streamID := uuid.NewString()
	clusterID := "cluster-serving"
	originClusterID := "cluster-origin"

	data := mustMistTriggerData(t, &ipcpb.MistTrigger{
		StreamId:        &streamID,
		ClusterId:       &clusterID,
		OriginClusterId: &originClusterID,
		TriggerPayload: &ipcpb.MistTrigger_ClipLifecycleData{
			ClipLifecycleData: &ipcpb.ClipLifecycleData{
				StreamInternalName: stringPtr("live+demo-stream"),
				RequestId:          stringPtr("clip-request"),
				ClipHash:           "clip-hash-1",
				Stage:              ipcpb.ClipLifecycleData_STAGE_DONE,
			},
		},
	})

	event := kafka.AnalyticsEvent{
		EventID:   uuid.NewString(),
		EventType: "clip_lifecycle",
		Timestamp: time.Now(),
		Source:    "decklog",
		TenantID:  tenantID,
		Data:      data,
	}

	if err := handler.HandleAnalyticsEvent(event); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	batch := conn.batches["artifact_events"]
	if batch == nil || len(batch.rows) != 1 {
		t.Fatalf("expected artifact_events row, got %#v", batch)
	}
	row := batch.rows[0]
	if row[4] != clusterID {
		t.Fatalf("expected cluster_id %q, got %#v", clusterID, row[4])
	}
	if row[5] != originClusterID {
		t.Fatalf("expected origin_cluster_id %q, got %#v", originClusterID, row[5])
	}
}

func TestHandleAnalyticsEventMissingStreamIDDropped(t *testing.T) {
	conn := newFakeClickhouseConn()
	handler := NewAnalyticsHandler(conn, logging.NewLogger(), nil)
	data := mustMistTriggerData(t, &ipcpb.MistTrigger{
		TriggerPayload: &ipcpb.MistTrigger_ViewerConnect{
			ViewerConnect: &ipcpb.ViewerConnectTrigger{
				StreamName: "live+demo",
				SessionId:  "sess-4",
				Connector:  "hls",
				Host:       "1.2.3.4",
			},
		},
	})
	event := kafka.AnalyticsEvent{
		EventID:   uuid.NewString(),
		EventType: "viewer_connect",
		Timestamp: time.Now(),
		Source:    "decklog",
		TenantID:  uuid.NewString(),
		Data:      data,
	}

	if err := handler.HandleAnalyticsEvent(event); err != nil {
		t.Fatalf("expected drop without error, got %v", err)
	}

	batch := conn.batches["ingest_errors"]
	if batch == nil || len(batch.rows) != 1 {
		t.Fatalf("expected ingest_errors row, got %#v", batch)
	}
	if reason, ok := batch.rows[0][6].(string); !ok || !strings.Contains(reason, "missing_content_identity") {
		t.Fatalf("expected missing content identity reason, got %#v", batch.rows[0][6])
	}
}

func TestHandleAnalyticsEventFederationEventPreservesOptionalZeroValues(t *testing.T) {
	conn := newFakeClickhouseConn()
	handler := NewAnalyticsHandler(conn, logging.NewLogger(), nil)
	streamID := uuid.NewString()
	streamTenantID := uuid.NewString()
	event := kafka.AnalyticsEvent{
		EventID:   uuid.NewString(),
		EventType: "federation_event",
		Timestamp: time.Now(),
		Source:    "decklog",
		TenantID:  uuid.NewString(),
		Data: mustMistTriggerData(t, &ipcpb.MistTrigger{
			OriginClusterId: stringPtr("origin-eu"),
			TriggerPayload: &ipcpb.MistTrigger_FederationEventData{
				FederationEventData: &ipcpb.FederationEventData{
					EventType:                  ipcpb.FederationEventType_REPLICATION_LOOP_PREVENTED,
					LocalCluster:               "central-primary",
					RemoteCluster:              "us-east-edge",
					StreamName:                 stringPtr("demo_live_stream_001"),
					StreamId:                   stringPtr(streamID),
					LatencyMs:                  float32Ptr(0),
					TimeToLiveMs:               float32Ptr(0),
					QueriedClusters:            uint32Ptr(0),
					RespondingClusters:         uint32Ptr(0),
					TotalCandidates:            uint32Ptr(0),
					BestRemoteScore:            uint64Ptr(0),
					Role:                       stringPtr("leader"),
					BlockedCluster:             stringPtr("apac-edge"),
					ExistingReplicationCluster: stringPtr("us-east-edge"),
					LocalLat:                   float64Ptr(0),
					LocalLon:                   float64Ptr(0),
					RemoteLat:                  float64Ptr(40.7128),
					RemoteLon:                  float64Ptr(-74.0060),
					StreamTenantId:             stringPtr(streamTenantID),
					ControlCellId:              stringPtr("cell-central"),
					OriginClusterId:            stringPtr("origin-eu"),
				},
			},
		}),
	}

	if err := handler.HandleAnalyticsEvent(event); err != nil {
		t.Fatalf("HandleAnalyticsEvent() error = %v", err)
	}

	batch := conn.batches["federation_events"]
	if batch == nil || len(batch.rows) != 1 {
		t.Fatalf("expected federation_events row, got %#v", batch)
	}
	row := batch.rows[0]

	if got, ok := row[11].(*float32); !ok || got == nil || *got != 0 {
		t.Fatalf("expected latency_ms 0.0, got %#v", row[11])
	}
	if got, ok := row[12].(*float32); !ok || got == nil || *got != 0 {
		t.Fatalf("expected time_to_live_ms 0.0, got %#v", row[12])
	}
	if *row[14].(*uint32) != 0 || *row[15].(*uint32) != 0 || *row[16].(*uint32) != 0 {
		t.Fatalf("expected queried/responding/total candidates zeros, got %#v %#v %#v", row[14], row[15], row[16])
	}
	if got, ok := row[17].(*uint64); !ok || got == nil || *got != 0 {
		t.Fatalf("expected best_remote_score 0, got %#v", row[17])
	}
	if got, ok := row[21].(*string); !ok || got == nil || *got != "apac-edge" {
		t.Fatalf("expected blocked_cluster apac-edge, got %#v", row[21])
	}
	if got, ok := row[22].(*string); !ok || got == nil || *got != "us-east-edge" {
		t.Fatalf("expected existing_replication_cluster us-east-edge, got %#v", row[22])
	}
	if *row[23].(*float64) != 0 || *row[24].(*float64) != 0 {
		t.Fatalf("expected local coordinates 0,0, got %#v %#v", row[23], row[24])
	}
	if got, ok := row[2].(*uuid.UUID); !ok || got == nil || got.String() != streamTenantID {
		t.Fatalf("expected stream tenant %q, got %#v", streamTenantID, row[2])
	}
	if row[29] != "origin-eu" || row[30] != "cell-central" {
		t.Fatalf("expected federation placement origin/control, got %#v %#v", row[29], row[30])
	}
}

func TestWriteIngestErrorPayloadMarshalFailure(t *testing.T) {
	conn := newFakeClickhouseConn()
	handler := &AnalyticsHandler{clickhouse: clickhouseNativeConn{conn: conn}, logger: logging.NewLogger()}
	event := kafka.AnalyticsEvent{
		EventID:   uuid.NewString(),
		EventType: "viewer_connect",
		Timestamp: time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC),
		Source:    "decklog",
		TenantID:  uuid.NewString(),
		Data: map[string]interface{}{
			"bad": func() {},
		},
	}

	handler.writeIngestError(context.Background(), event, "stream-1", "handler_error", errors.New("boom"))

	batch := conn.batches["ingest_errors"]
	if batch == nil || len(batch.rows) != 1 {
		t.Fatalf("expected ingest_errors row, got %#v", batch)
	}
	row := batch.rows[0]
	if row[5] != "stream-1" {
		t.Fatalf("expected stream_id stream-1, got %#v", row[5])
	}
	if reason, ok := row[6].(string); !ok || !strings.Contains(reason, "payload_marshal_error") || !strings.Contains(reason, "boom") {
		t.Fatalf("expected marshal error and cause in reason, got %#v", row[6])
	}
	if row[7] != "{}" {
		t.Fatalf("expected payload_json {}, got %#v", row[7])
	}
}

func mustMistTriggerData(t *testing.T, mt *ipcpb.MistTrigger) map[string]interface{} {
	t.Helper()
	bytes, err := protojson.Marshal(mt)
	if err != nil {
		t.Fatalf("failed to marshal MistTrigger: %v", err)
	}
	var data map[string]interface{}
	if err := json.Unmarshal(bytes, &data); err != nil {
		t.Fatalf("failed to unmarshal MistTrigger JSON: %v", err)
	}
	return data
}

type fakeClickhouseConn struct {
	batches    map[string]*fakeBatch
	prepares   map[string]int
	duplicates map[string]map[uuid.UUID]bool
	queries    []fakeQuery
	execs      []fakeQuery
	queryRows  map[string][][]any
}

type fakeQuery struct {
	table string
	query string
	args  []any
}

func newFakeClickhouseConn() *fakeClickhouseConn {
	return &fakeClickhouseConn{
		batches:    make(map[string]*fakeBatch),
		prepares:   make(map[string]int),
		duplicates: make(map[string]map[uuid.UUID]bool),
		queryRows:  make(map[string][][]any),
	}
}

func (f *fakeClickhouseConn) addDuplicate(table string, eventID uuid.UUID) {
	if f.duplicates[table] == nil {
		f.duplicates[table] = make(map[uuid.UUID]bool)
	}
	f.duplicates[table][eventID] = true
}

func (f *fakeClickhouseConn) addQueryRow(table string, values ...any) {
	f.queryRows[table] = append(f.queryRows[table], values)
}

func (f *fakeClickhouseConn) Contributors() []string { return nil }
func (f *fakeClickhouseConn) ServerVersion() (*driver.ServerVersion, error) {
	return nil, nil
}
func (f *fakeClickhouseConn) Select(ctx context.Context, dest any, query string, args ...any) error {
	return nil
}
func (f *fakeClickhouseConn) Query(ctx context.Context, query string, args ...any) (driver.Rows, error) {
	table := tableFromQuery(query, "from")
	if strings.Contains(query, "WITH changed AS") && strings.Contains(query, "FROM periscope.viewer_usage_5m") {
		table = "periscope.viewer_usage_5m"
	}
	if strings.Contains(query, "WITH changed AS") && strings.Contains(query, "FROM periscope.delivery_usage_5m") {
		table = "periscope.delivery_usage_5m"
	}
	for _, alias := range []string{"final_history", "current_session", "session_payload"} {
		if strings.Contains(query, "stream_sessions_final AS "+alias) {
			table = "periscope.stream_sessions_final/" + alias
		}
	}
	f.queries = append(f.queries, fakeQuery{table: table, query: query, args: append([]any(nil), args...)})
	if rows, ok := f.queryRows[table]; ok {
		return &fakeRows{rows: rows}, nil
	}
	var eventID uuid.UUID
	if len(args) > 0 {
		if parsed, ok := args[0].(uuid.UUID); ok {
			eventID = parsed
		}
	}
	dup := f.duplicates[table] != nil && f.duplicates[table][eventID]
	if dup {
		return &fakeRows{rows: [][]any{{}}}, nil
	}
	return &fakeRows{}, nil
}
func (f *fakeClickhouseConn) QueryRow(ctx context.Context, query string, args ...any) driver.Row {
	return &fakeRow{}
}
func (f *fakeClickhouseConn) PrepareBatch(ctx context.Context, query string, opts ...driver.PrepareBatchOption) (driver.Batch, error) {
	table := tableFromQuery(query, "into")
	f.prepares[table]++
	batch := &fakeBatch{table: table}
	f.batches[table] = batch
	return batch, nil
}
func (f *fakeClickhouseConn) Exec(ctx context.Context, query string, args ...any) error {
	f.execs = append(f.execs, fakeQuery{table: tableFromQuery(query, "into"), query: query, args: append([]any(nil), args...)})
	return nil
}
func (f *fakeClickhouseConn) AsyncInsert(ctx context.Context, query string, wait bool, args ...any) error {
	return nil
}
func (f *fakeClickhouseConn) Ping(ctx context.Context) error { return nil }
func (f *fakeClickhouseConn) Stats() driver.Stats            { return driver.Stats{} }
func (f *fakeClickhouseConn) Close() error                   { return nil }

type fakeBatch struct {
	table string
	rows  [][]any
	sent  bool
}

func (f *fakeBatch) Abort() error                  { return nil }
func (f *fakeBatch) Append(v ...any) error         { f.rows = append(f.rows, v); return nil }
func (f *fakeBatch) AppendStruct(v any) error      { return nil }
func (f *fakeBatch) Column(int) driver.BatchColumn { return &fakeBatchColumn{} }
func (f *fakeBatch) Flush() error                  { return nil }
func (f *fakeBatch) Send() error                   { f.sent = true; return nil }
func (f *fakeBatch) IsSent() bool                  { return f.sent }
func (f *fakeBatch) Rows() int                     { return len(f.rows) }
func (f *fakeBatch) Columns() []column.Interface   { return nil }
func (f *fakeBatch) Close() error                  { return nil }

type fakeBatchColumn struct{}

func (f *fakeBatchColumn) Append(any) error    { return nil }
func (f *fakeBatchColumn) AppendRow(any) error { return nil }

type fakeRows struct {
	rows  [][]any
	index int
}

func (f *fakeRows) Next() bool {
	return f.index < len(f.rows)
}
func (f *fakeRows) Scan(dest ...any) error {
	if f.index >= len(f.rows) {
		return nil
	}
	values := f.rows[f.index]
	f.index++
	for i := range dest {
		if i >= len(values) {
			continue
		}
		switch d := dest[i].(type) {
		case *time.Time:
			if v, ok := values[i].(time.Time); ok {
				*d = v
			}
		case *int64:
			if v, ok := values[i].(int64); ok {
				*d = v
			}
		case *uint32:
			if v, ok := values[i].(uint32); ok {
				*d = v
			}
		case *uint64:
			if v, ok := values[i].(uint64); ok {
				*d = v
			}
		case *float64:
			if v, ok := values[i].(float64); ok {
				*d = v
			}
		case *bool:
			if v, ok := values[i].(bool); ok {
				*d = v
			}
		case *string:
			if v, ok := values[i].(string); ok {
				*d = v
			}
		}
	}
	return nil
}
func (f *fakeRows) ScanStruct(dest any) error        { return nil }
func (f *fakeRows) ColumnTypes() []driver.ColumnType { return nil }
func (f *fakeRows) Totals(dest ...any) error         { return nil }
func (f *fakeRows) Columns() []string                { return nil }
func (f *fakeRows) Close() error                     { return nil }
func (f *fakeRows) Err() error                       { return nil }
func (f *fakeRows) HasData() bool                    { return f.index < len(f.rows) }

type fakeRow struct{}

func (f *fakeRow) Err() error                { return nil }
func (f *fakeRow) Scan(dest ...any) error    { return nil }
func (f *fakeRow) ScanStruct(dest any) error { return nil }

func tableFromQuery(query string, keyword string) string {
	fields := strings.Fields(query)
	for i, field := range fields {
		if strings.EqualFold(field, keyword) && i+1 < len(fields) {
			return strings.Trim(fields[i+1], "`")
		}
	}
	return ""
}

func assertInterfaceValue[T comparable](t *testing.T, got interface{}, expected *T) {
	t.Helper()
	if expected == nil {
		if got != nil {
			t.Fatalf("expected nil, got %#v", got)
		}
		return
	}
	if got == nil {
		t.Fatalf("expected %#v, got nil", *expected)
	}
	value, ok := got.(T)
	if !ok {
		t.Fatalf("expected type %T, got %T", *expected, got)
	}
	if value != *expected {
		t.Fatalf("expected %#v, got %#v", *expected, value)
	}
}

func float32Ptr(v float32) *float32 {
	return &v
}

func float64Ptr(v float64) *float64 {
	return &v
}

func boolPtr(v bool) *bool {
	return &v
}

func uint64Ptr(v uint64) *uint64 {
	return &v
}

func uint32Ptr(v uint32) *uint32 {
	return &v
}

func stringPtr(v string) *string {
	return &v
}

func int32Ptr(v int32) *int32 {
	return &v
}

func int64Ptr(v int64) *int64 {
	return &v
}

func uint8Ptr(v uint8) *uint8 {
	return &v
}

func uint16Ptr(v uint16) *uint16 {
	return &v
}

func uuidPtr(v uuid.UUID) *uuid.UUID {
	return &v
}

// Periscope is a durable, replayable consumer, so it enforces the
// credential-free producer contract itself.
func TestPushRewriteDropsCredentialBearingEvent(t *testing.T) {
	conn := newFakeClickhouseConn()
	handler := NewAnalyticsHandler(conn, logging.NewLogger(), nil)
	streamID := uuid.NewString()

	const rawKey = "sk_live_secret_key"
	data := mustMistTriggerData(t, &ipcpb.MistTrigger{
		StreamId: &streamID,
		NodeId:   "edge-eu-1",
		TriggerPayload: &ipcpb.MistTrigger_PushRewrite{
			PushRewrite: &ipcpb.PushRewriteTrigger{
				StreamName: rawKey,
				PushUrl:    "rtmp://edge-ingest.example/live/" + rawKey,
			},
		},
	})

	err := handler.HandleAnalyticsEvent(kafka.AnalyticsEvent{
		EventID:   uuid.NewString(),
		EventType: "push_rewrite",
		Timestamp: time.Now(),
		Source:    "decklog",
		TenantID:  uuid.NewString(),
		Data:      data,
	})
	if err != nil {
		t.Fatalf("dropping a credential-bearing event should not error: %v", err)
	}

	if batch := conn.batches["stream_event_log"]; batch != nil && len(batch.rows) > 0 {
		t.Fatalf("credential-bearing event was persisted: %#v", batch.rows)
	}
	if batch := conn.batches["stream_state_current"]; batch != nil && len(batch.rows) > 0 {
		t.Fatalf("credential-bearing event reached stream_state_current: %#v", batch.rows)
	}
}

func TestPushRewriteUnknownFieldCannotBypassCredentialGuard(t *testing.T) {
	const rawKey = "sk_live_unknown_field_secret"
	var captured bytes.Buffer
	logger := logging.NewLogger()
	logger.SetOutput(&captured)
	conn := newFakeClickhouseConn()
	handler := NewAnalyticsHandler(conn, logger, nil)
	streamID := uuid.NewString()
	data := mustMistTriggerData(t, &ipcpb.MistTrigger{
		StreamId: &streamID,
		NodeId:   "edge-eu-1",
		TriggerPayload: &ipcpb.MistTrigger_PushRewrite{
			PushRewrite: &ipcpb.PushRewriteTrigger{
				StreamName: "live+internal-name",
				PushUrl:    "rtmp://edge-ingest.example/live/sk#redacted",
			},
		},
	})
	data["unknownCredentialCopy"] = rawKey

	if err := handler.HandleAnalyticsEvent(kafka.AnalyticsEvent{
		EventID:   uuid.NewString(),
		EventType: "push_rewrite",
		Timestamp: time.Now(),
		Source:    "decklog",
		TenantID:  "",
		Data:      data,
	}); err != nil {
		t.Fatalf("contract-violating event should be dropped cleanly: %v", err)
	}
	if strings.Contains(captured.String(), rawKey) {
		t.Fatalf("unknown credential field leaked through parse logging: %s", captured.String())
	}
	for name, batch := range conn.batches {
		if batch != nil && len(batch.rows) > 0 {
			t.Fatalf("unknown credential field reached ClickHouse batch %q: %#v", name, batch.rows)
		}
	}
}

func TestPushRewriteCredentialGuardPrecedesTenantErrorDLQ(t *testing.T) {
	conn := newFakeClickhouseConn()
	handler := NewAnalyticsHandler(conn, logging.NewLogger(), nil)
	streamID := uuid.NewString()
	const rawKey = "sk_live_secret_key"
	data := mustMistTriggerData(t, &ipcpb.MistTrigger{
		StreamId: &streamID,
		NodeId:   "edge-eu-1",
		TriggerPayload: &ipcpb.MistTrigger_PushRewrite{
			PushRewrite: &ipcpb.PushRewriteTrigger{
				StreamName: rawKey,
				PushUrl:    "rtmp://edge-ingest.example/live/" + rawKey,
			},
		},
	})

	if err := handler.HandleAnalyticsEvent(kafka.AnalyticsEvent{
		EventID:   uuid.NewString(),
		EventType: "push_rewrite",
		Timestamp: time.Now(),
		Source:    "decklog",
		TenantID:  "",
		Data:      data,
	}); err != nil {
		t.Fatalf("credential-bearing event should be dropped cleanly: %v", err)
	}

	for name, batch := range conn.batches {
		if batch != nil && len(batch.rows) > 0 {
			t.Fatalf("credential-bearing event reached ClickHouse batch %q: %#v", name, batch.rows)
		}
	}
}

func TestPushRewriteMalformedPayloadDoesNotLogCredential(t *testing.T) {
	const rawKey = "sk_live_malformed_secret"
	var captured bytes.Buffer
	logger := logging.NewLogger()
	logger.SetOutput(&captured)
	handler := NewAnalyticsHandler(newFakeClickhouseConn(), logger, nil)

	if err := handler.HandleAnalyticsEvent(kafka.AnalyticsEvent{
		EventID:   uuid.NewString(),
		EventType: "push_rewrite",
		Timestamp: time.Now(),
		Source:    "decklog",
		TenantID:  uuid.NewString(),
		Data: map[string]any{
			// nodeId must be a string. A parser is allowed to quote a rejected
			// value in its error, so put the credential inside that value.
			"nodeId": map[string]any{"value": rawKey},
		},
	}); err != nil {
		t.Fatalf("malformed credential-bearing event should be dropped cleanly: %v", err)
	}
	if strings.Contains(captured.String(), rawKey) {
		t.Fatalf("malformed payload leaked through its parse error: %s", captured.String())
	}
}

func TestPushRewriteDropsPartiallySanitizedPayload(t *testing.T) {
	conn := newFakeClickhouseConn()
	handler := NewAnalyticsHandler(conn, logging.NewLogger(), nil)
	streamID := uuid.NewString()
	data := mustMistTriggerData(t, &ipcpb.MistTrigger{
		StreamId: &streamID,
		NodeId:   "edge-eu-1",
		TriggerPayload: &ipcpb.MistTrigger_PushRewrite{
			PushRewrite: &ipcpb.PushRewriteTrigger{
				StreamName: "live+internal-name",
				PushUrl:    "rtmp://edge-ingest.example/live/sk_secret_still_present",
			},
		},
	})

	if err := handler.HandleAnalyticsEvent(kafka.AnalyticsEvent{
		EventID:   uuid.NewString(),
		EventType: "push_rewrite",
		Timestamp: time.Now(),
		Source:    "decklog",
		TenantID:  uuid.NewString(),
		Data:      data,
	}); err != nil {
		t.Fatalf("partially sanitized event should be dropped cleanly: %v", err)
	}

	for name, batch := range conn.batches {
		if batch != nil && len(batch.rows) > 0 {
			t.Fatalf("partially sanitized event reached ClickHouse batch %q: %#v", name, batch.rows)
		}
	}
}

// The sanitized shape is the normal case and must still be written.
func TestPushRewriteAcceptsSanitizedEvent(t *testing.T) {
	conn := newFakeClickhouseConn()
	handler := NewAnalyticsHandler(conn, logging.NewLogger(), nil)
	streamID := uuid.NewString()

	data := mustMistTriggerData(t, &ipcpb.MistTrigger{
		StreamId: &streamID,
		NodeId:   "edge-eu-1",
		TriggerPayload: &ipcpb.MistTrigger_PushRewrite{
			PushRewrite: &ipcpb.PushRewriteTrigger{
				StreamName: "live+internal-name",
				PushUrl:    "rtmp://edge-ingest.example/live/sk#deadbeef",
			},
		},
	})

	if err := handler.HandleAnalyticsEvent(kafka.AnalyticsEvent{
		EventID:   uuid.NewString(),
		EventType: "push_rewrite",
		Timestamp: time.Now(),
		Source:    "decklog",
		TenantID:  uuid.NewString(),
		Data:      data,
	}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	batch := conn.batches["stream_event_log"]
	if batch == nil || len(batch.rows) != 1 {
		t.Fatalf("expected the sanitized event to be persisted, got %#v", batch)
	}
	// internal_name (index 4) must be the resolved stream, not the wildcard name.
	if got := batch.rows[0][4]; got != "internal-name" {
		t.Fatalf("internal_name = %#v, want %q", got, "internal-name")
	}
}

func TestRecordingStartRefusalIsVisibleWithoutInventingArtifact(t *testing.T) {
	conn := newFakeClickhouseConn()
	handler := NewAnalyticsHandler(conn, logging.NewLogger(), nil)
	tenantID, streamID := uuid.NewString(), uuid.NewString()
	data := mustMistTriggerData(t, &ipcpb.MistTrigger{StreamId: &streamID, TriggerPayload: &ipcpb.MistTrigger_DvrLifecycleData{DvrLifecycleData: &ipcpb.DVRLifecycleData{TenantId: &tenantID, StreamId: &streamID, Status: ipcpb.DVRLifecycleData_STATUS_FAILED, Error: proto.String("rpc error: code = ResourceExhausted desc = storage limit reached")}}})
	event := kafka.AnalyticsEvent{EventID: uuid.NewString(), EventType: "dvr_lifecycle", Timestamp: time.Now(), Source: "decklog", TenantID: tenantID, Data: data}
	if err := handler.HandleAnalyticsEvent(event); err != nil {
		t.Fatal(err)
	}
	batch := conn.batches["stream_event_log"]
	if batch == nil || len(batch.rows) != 1 {
		t.Fatal("pre-artifact recording refusal is missing from the tenant stream event log")
	}
	if got := batch.rows[0][7]; got != "recording_refused" {
		t.Fatalf("event type=%v", got)
	}
	if conn.batches["artifact_state_current"] != nil {
		t.Fatal("refused recording invented an empty-hash artifact")
	}
	if payload := batch.rows[0][23].(string); !strings.Contains(payload, "STORAGE_LIMIT_REACHED") || strings.Contains(payload, "rpc error") {
		t.Fatalf("public refusal payload=%s", payload)
	}
}

func TestRecordingAdmissionUsesHeaderTenantAndSafePayload(t *testing.T) {
	for _, state := range []ipcpb.DVRLifecycleData_Status{ipcpb.DVRLifecycleData_STATUS_FAILED, ipcpb.DVRLifecycleData_STATUS_RECORDING} {
		conn := newFakeClickhouseConn()
		handler := NewAnalyticsHandler(conn, logging.NewLogger(), nil)
		tenantID, foreignTenant, streamID := uuid.NewString(), uuid.NewString(), uuid.NewString()
		data := mustMistTriggerData(t, &ipcpb.MistTrigger{StreamId: &streamID, TriggerPayload: &ipcpb.MistTrigger_DvrLifecycleData{DvrLifecycleData: &ipcpb.DVRLifecycleData{TenantId: &foreignTenant, StreamId: &streamID, DvrHash: "recording-hash", Status: state, Error: proto.String("rpc error: s3://private/key")}}})
		if err := handler.HandleAnalyticsEvent(kafka.AnalyticsEvent{EventID: uuid.NewString(), EventType: "dvr_lifecycle", Timestamp: time.Now(), TenantID: tenantID, Data: data}); err != nil {
			t.Fatal(err)
		}
		row := conn.batches["stream_event_log"].rows[0]
		if row[2] != uuid.MustParse(tenantID) || strings.Contains(row[23].(string), "private") {
			t.Fatalf("unsafe recording history: %#v", row)
		}
		if state == ipcpb.DVRLifecycleData_STATUS_RECORDING && row[7] != "recording_active" {
			t.Fatalf("confirmed recording did not clear admission refusal: %#v", row)
		}
		if conn.batches["artifact_state_current"] == nil {
			t.Fatal("identified recording lost its artifact projection")
		}
	}
}
