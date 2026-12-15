package handlers

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"

	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kmsg"
)

const (
	kafkaProbeClientID      = "quartermaster-health"
	kafkaProbeCorrelationID = 1
	// kafkaProbeMaxResponse bounds the ApiVersions answer read from a peer; a
	// broker's lists every API it serves in well under this.
	kafkaProbeMaxResponse = 1 << 20
)

// checkKafkaAPIVersions sends one ApiVersions request to the Kafka listener at
// addr and requires a Kafka answer to it. A SASL listener answers ApiVersions
// before authentication, so this proves without credentials that the broker
// reads, processes and answers requests, which a TCP connect does not.
// UNSUPPORTED_VERSION also counts: it is the broker's own v0-encoded answer
// listing the versions it serves.
func checkKafkaAPIVersions(ctx context.Context, addr string) error {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return fmt.Errorf("TCP dial %s: %w", addr, err)
	}
	defer func() { _ = conn.Close() }()
	if deadline, ok := ctx.Deadline(); ok {
		if err := conn.SetDeadline(deadline); err != nil {
			return fmt.Errorf("kafka %s: set deadline: %w", addr, err)
		}
	}

	req := kmsg.NewPtrApiVersionsRequest()
	req.Version = 0
	// Request header v1: api_key, api_version, correlation_id, client_id.
	frame := make([]byte, 4, 64)
	frame = binary.BigEndian.AppendUint16(frame, uint16(req.Key()))
	frame = binary.BigEndian.AppendUint16(frame, uint16(req.Version))
	frame = binary.BigEndian.AppendUint32(frame, kafkaProbeCorrelationID)
	frame = binary.BigEndian.AppendUint16(frame, uint16(len(kafkaProbeClientID)))
	frame = append(frame, kafkaProbeClientID...)
	frame = req.AppendTo(frame)
	binary.BigEndian.PutUint32(frame[:4], uint32(len(frame)-4))
	if _, err := conn.Write(frame); err != nil {
		return fmt.Errorf("kafka %s: send ApiVersions: %w", addr, err)
	}

	var size [4]byte
	if _, err := io.ReadFull(conn, size[:]); err != nil {
		return fmt.Errorf("kafka %s: read ApiVersions response: %w", addr, err)
	}
	n := binary.BigEndian.Uint32(size[:])
	if n < 4 || n > kafkaProbeMaxResponse {
		return fmt.Errorf("kafka %s: ApiVersions response of %d bytes is not a Kafka answer", addr, n)
	}
	payload := make([]byte, n)
	if _, err := io.ReadFull(conn, payload); err != nil {
		return fmt.Errorf("kafka %s: read ApiVersions response: %w", addr, err)
	}
	if got := binary.BigEndian.Uint32(payload[:4]); got != kafkaProbeCorrelationID {
		return fmt.Errorf("kafka %s: ApiVersions response carries correlation id %d, want %d", addr, got, kafkaProbeCorrelationID)
	}
	resp := kmsg.NewPtrApiVersionsResponse()
	resp.Version = 0
	if err := resp.ReadFrom(payload[4:]); err != nil {
		return fmt.Errorf("kafka %s: decode ApiVersions response: %w", addr, err)
	}
	if err := kerr.ErrorForCode(resp.ErrorCode); err != nil && !errors.Is(err, kerr.UnsupportedVersion) {
		return fmt.Errorf("kafka %s: ApiVersions: %w", addr, err)
	}
	if len(resp.ApiKeys) == 0 {
		return fmt.Errorf("kafka %s: ApiVersions response lists no APIs", addr)
	}
	return nil
}
