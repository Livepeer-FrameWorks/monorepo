package mist

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
)

// inputConnectorPrefix precedes the connector name of an input session in the
// `clients` API. The processes Mist runs on a stream list as inputs too.
const inputConnectorPrefix = "INPUT:"

// PublisherSession is the Mist session of a connector that pushes media into a
// stream. Its counters only grow while the session lasts.
type PublisherSession struct {
	SessionID string
	// Connector is Mist's connector name, as PUSH_REWRITE reports it.
	Connector string
	// Received is the bytes the connector received. A WebRTC publisher's media
	// is not part of it and counts in Packets.
	Received uint64
	Packets  uint64
}

// PublisherSessions lists the sessions of the connectors that push into exactly
// the named stream, with their counters as of two seconds ago. A session
// younger than that is not listed. Sessions of Mist's own processes and of
// connectors IngestProtocol does not know are left out. A response with an
// unreadable session of the stream is an error.
func (c *Client) PublisherSessions(ctx context.Context, stream string) ([]PublisherSession, error) {
	response, err := c.makeAPIRequestContext(ctx, map[string]interface{}{
		"clients": map[string]interface{}{
			// Allow one tick each for the session and the controller. An older
			// snapshot can report pre-disconnect traffic throughout the first
			// rewrite attempt and delay a reconnect past the input timeout.
			"time": -2, "streams": []string{stream},
			"fields": []string{"stream", "protocol", "down", "sessid", "pktcount"},
		},
	})
	if err != nil {
		return nil, fmt.Errorf("clients query failed: %w", err)
	}
	return parsePublisherSessions(response, stream)
}

func parsePublisherSessions(response map[string]interface{}, stream string) ([]PublisherSession, error) {
	clients, ok := response["clients"].(map[string]interface{})
	if !ok {
		return nil, errors.New("clients response missing")
	}
	fields, ok := clients["fields"].([]interface{})
	if !ok {
		return nil, errors.New("clients response lacks its field list")
	}
	index := map[string]int{}
	for i, field := range fields {
		if name, isName := field.(string); isName {
			index[name] = i
		}
	}
	for _, name := range []string{"stream", "protocol", "down", "sessid", "pktcount"} {
		if _, present := index[name]; !present {
			return nil, fmt.Errorf("clients response lacks field %q", name)
		}
	}
	// Mist sends null data when there are no sessions.
	rows, ok := clients["data"].([]interface{})
	if !ok && clients["data"] != nil {
		return nil, errors.New("clients response has malformed data")
	}
	var sessions []PublisherSession
	for _, raw := range rows {
		row, isRow := raw.([]interface{})
		if !isRow || len(row) < len(fields) {
			return nil, errors.New("clients response has a malformed session")
		}
		name, named := row[index["stream"]].(string)
		id, identified := row[index["sessid"]].(string)
		protocol, typed := row[index["protocol"]].(string)
		if !named || !identified || !typed {
			return nil, errors.New("clients response has a malformed session")
		}
		connector, isInput := strings.CutPrefix(protocol, inputConnectorPrefix)
		if name != stream || !isInput || !strings.HasPrefix(id, "I") {
			continue
		}
		if _, protocolErr := IngestProtocol(connector); protocolErr != nil {
			continue
		}
		received, receivedKnown := sessionCounter(row[index["down"]])
		packets, packetsKnown := sessionCounter(row[index["pktcount"]])
		if !receivedKnown || !packetsKnown {
			return nil, errors.New("clients response has unreadable publisher counters")
		}
		sessions = append(sessions, PublisherSession{SessionID: id, Connector: connector, Received: received, Packets: packets})
	}
	return sessions, nil
}

func sessionCounter(value interface{}) (uint64, bool) {
	number, ok := value.(float64)
	if !ok || math.IsNaN(number) || number < 0 || number > 1<<53-1 || math.Trunc(number) != number {
		return 0, false
	}
	return uint64(number), true
}

// StopSessionID ends one Mist session (`stop_sessid`). The connector of a
// publisher's session closes and fires PUSH_INPUT_CLOSE; the stream, its buffer
// and its other sessions go on.
func (c *Client) StopSessionID(ctx context.Context, sessionID string) error {
	if sessionID == "" {
		return errors.New("no session to stop")
	}
	_, err := c.makeAPIRequestContext(ctx, map[string]interface{}{"stop_sessid": []string{sessionID}})
	return err
}
