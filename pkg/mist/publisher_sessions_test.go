package mist

import "testing"

func publisherClients(rows ...[]interface{}) map[string]interface{} {
	data := make([]interface{}, 0, len(rows))
	for _, row := range rows {
		data = append(data, row)
	}
	return map[string]interface{}{"clients": map[string]interface{}{
		"fields": []interface{}{"stream", "protocol", "down", "sessid", "pktcount"},
		"data":   data,
	}}
}

func TestParsePublisherSessionsKeepsTheStreamsPublishersOnly(t *testing.T) {
	sessions, err := parsePublisherSessions(publisherClients(
		[]interface{}{"live+s1", "INPUT:RTMP", 1200.0, "Ipublisher", 7.0},
		[]interface{}{"live+s1", "INPUT:AV", 900.0, "Iprocess", 0.0},
		[]interface{}{"live+s1", "INPUT:Livepeer", nil, "Iprocess2", 0.0},
		[]interface{}{"live+s1", "HLS", 10.0, "viewer", 0.0},
		[]interface{}{"live+s1", "OUTPUT:DTSC", 10.0, "Ooutput", 0.0},
		[]interface{}{"live+s1+wild", "INPUT:RTMP", 5.0, "Iother", 0.0},
	), "live+s1")
	if err != nil {
		t.Fatal(err)
	}
	want := PublisherSession{SessionID: "Ipublisher", Connector: "RTMP", Received: 1200, Packets: 7}
	if len(sessions) != 1 || sessions[0] != want {
		t.Fatalf("sessions = %+v, want %+v", sessions, want)
	}
}

func TestParsePublisherSessionsRefusesWhatItCannotRead(t *testing.T) {
	for name, response := range map[string]map[string]interface{}{
		"no clients":        {},
		"no field list":     {"clients": map[string]interface{}{"data": []interface{}{}}},
		"field missing":     {"clients": map[string]interface{}{"fields": []interface{}{"stream", "sessid"}}},
		"data not a list":   {"clients": map[string]interface{}{"fields": []interface{}{"stream", "protocol", "down", "sessid", "pktcount"}, "data": "x"}},
		"short row":         publisherClients([]interface{}{"live+s1", "INPUT:RTMP"}),
		"no received bytes": publisherClients([]interface{}{"live+s1", "INPUT:RTMP", nil, "I1", 0.0}),
		"negative packets":  publisherClients([]interface{}{"live+s1", "INPUT:WebRTC", 1.0, "I1", -1.0}),
	} {
		if sessions, err := parsePublisherSessions(response, "live+s1"); err == nil {
			t.Errorf("%s: read as %+v", name, sessions)
		}
	}
	empty := map[string]interface{}{"clients": map[string]interface{}{"fields": []interface{}{"stream", "protocol", "down", "sessid", "pktcount"}, "data": nil}}
	if sessions, err := parsePublisherSessions(empty, "live+s1"); err != nil || len(sessions) != 0 {
		t.Errorf("no sessions = %+v, %v", sessions, err)
	}
}
