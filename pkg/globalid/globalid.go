package globalid

import (
	"encoding/base64"
	"fmt"
	"strings"

	"github.com/google/uuid"
)

// Type names should match GraphQL object type names implementing Node.
const (
	TypeStream             = "Stream"
	TypeClip               = "Clip"
	TypeVodAsset           = "VodAsset"
	TypePushTarget         = "PushTarget"
	TypeCluster            = "Cluster"
	TypeInfrastructureNode = "InfrastructureNode"

	// Messaging nodes
	TypeConversation = "Conversation"
	TypeMessage      = "Message"

	// Analytics nodes
	TypeStreamEvent            = "StreamEvent"
	TypeBufferEvent            = "BufferEvent"
	TypeTrackListEvent         = "TrackListEvent"
	TypeStreamHealthMetric     = "StreamHealthMetric"
	TypeViewerSession          = "ViewerSession"
	TypeStreamHealth5m         = "StreamHealth5m"
	TypeNodePerformance5m      = "NodePerformance5m"
	TypeViewerHoursHourly      = "ViewerHoursHourly"
	TypeViewerGeoHourly        = "ViewerGeoHourly"
	TypeTenantDailyStat        = "TenantDailyStat"
	TypeStreamConnectionHourly = "StreamConnectionHourly"
	TypeClientMetrics5m        = "ClientMetrics5m"
	TypeQualityTierDaily       = "QualityTierDaily"
	TypeStorageUsageRecord     = "StorageUsageRecord"
	TypeStorageEvent           = "StorageEvent"
	TypeProcessingUsageRecord  = "ProcessingUsageRecord"
	TypeStreamAnalyticsDaily   = "StreamAnalyticsDaily"
	TypeConnectionEvent        = "ConnectionEvent"
	TypeArtifactEvent          = "ArtifactEvent"
	TypeNodeMetric             = "NodeMetric"
	TypeNodeMetricHourly       = "NodeMetricHourly"
	TypeAPIUsageRecord         = "APIUsageRecord"
)

const compositeDelimiter = "|"

var knownTypes = map[string]struct{}{
	TypeStream:                 {},
	TypeClip:                   {},
	TypeVodAsset:               {},
	TypePushTarget:             {},
	TypeCluster:                {},
	TypeInfrastructureNode:     {},
	TypeConversation:           {},
	TypeMessage:                {},
	TypeStreamEvent:            {},
	TypeBufferEvent:            {},
	TypeTrackListEvent:         {},
	TypeStreamHealthMetric:     {},
	TypeViewerSession:          {},
	TypeStreamHealth5m:         {},
	TypeNodePerformance5m:      {},
	TypeViewerHoursHourly:      {},
	TypeViewerGeoHourly:        {},
	TypeTenantDailyStat:        {},
	TypeStreamConnectionHourly: {},
	TypeClientMetrics5m:        {},
	TypeQualityTierDaily:       {},
	TypeStorageUsageRecord:     {},
	TypeStorageEvent:           {},
	TypeProcessingUsageRecord:  {},
	TypeStreamAnalyticsDaily:   {},
	TypeConnectionEvent:        {},
	TypeArtifactEvent:          {},
	TypeNodeMetric:             {},
	TypeNodeMetricHourly:       {},
	TypeAPIUsageRecord:         {},
}

// IsKnownType reports whether typ is one of the Node type names declared in
// this package. Raw identifiers made of base64-alphabet characters (hex hashes)
// can decode into an arbitrary "prefix:rest" pair, so callers that accept both
// raw IDs and global IDs use this to tell a real global ID from a raw one.
func IsKnownType(typ string) bool {
	_, ok := knownTypes[typ]
	return ok
}

// IsUUID reports whether PostgreSQL reads id as a uuid. uuid.Parse alone does
// not tell: it also accepts the urn:uuid: form, which PostgreSQL refuses, and
// does not check the braces of the {…} form.
//
// A handler asks before it hands a caller's ID to a uuid column, and answers a
// malformed ID the way it answers one that names nothing.
func IsUUID(id string) bool {
	return uuid.Validate(id) == nil && !strings.HasPrefix(strings.ToLower(id), "urn:")
}

// Encode builds a Relay-style global ID (base64("Type:ID")).
func Encode(typ, id string) string {
	return base64.StdEncoding.EncodeToString([]byte(typ + ":" + id))
}

// EncodeComposite builds a global ID from multiple parts joined with a delimiter.
func EncodeComposite(typ string, parts ...string) string {
	return Encode(typ, strings.Join(parts, compositeDelimiter))
}

// Decode parses a Relay-style global ID. ok=false means it was not a valid global ID.
func Decode(globalID string) (typ, id string, ok bool) {
	raw, err := base64.StdEncoding.DecodeString(globalID)
	if err != nil {
		return "", "", false
	}
	parts := strings.SplitN(string(raw), ":", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", false
	}
	return parts[0], parts[1], true
}

// DecodeExpected returns the raw ID if the global ID matches the expected type.
// If the value is not a global ID, it is returned as-is.
func DecodeExpected(globalID, expectedType string) (string, error) {
	typ, id, ok := Decode(globalID)
	if !ok {
		return globalID, nil
	}
	if typ != expectedType {
		return "", fmt.Errorf("global id type mismatch: expected %s, got %s", expectedType, typ)
	}
	return id, nil
}

// DecodeCompositeExpected decodes a composite global ID into parts.
func DecodeCompositeExpected(globalID, expectedType string, parts int) ([]string, error) {
	raw, err := DecodeExpected(globalID, expectedType)
	if err != nil {
		return nil, err
	}
	split := strings.Split(raw, compositeDelimiter)
	if len(split) != parts {
		return nil, fmt.Errorf("global id parts mismatch: expected %d, got %d", parts, len(split))
	}
	return split, nil
}
