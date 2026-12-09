package api

import (
	"net"
	"net/http"
	"testing"
	"time"
)

func TestParseDoHAnswer(t *testing.T) {
	body := []byte(`{
		"Status": 0,
		"Answer": [
			{"name": "api.github.com.", "type": 5, "TTL": 30, "data": "github.map.fastly.net."},
			{"name": "github.map.fastly.net.", "type": 1, "TTL": 20, "data": "20.205.243.168"},
			{"name": "github.map.fastly.net.", "type": 1, "TTL": 40, "data": "20.205.243.166"},
			{"name": "github.map.fastly.net.", "type": 1, "TTL": 20, "data": "20.205.243.168"},
			{"name": "api.github.com.", "type": 28, "TTL": 30, "data": "2606:50c0:8000::153"}
		]
	}`)

	ips, ttl, err := parseDoHAnswer(body)
	if err != nil {
		t.Fatalf("parseDoHAnswer failed: %v", err)
	}
	if len(ips) != 2 {
		t.Fatalf("expected 2 unique IPv4 addresses, got %v", ips)
	}
	if !ips[0].Equal(net.ParseIP("20.205.243.168")) || !ips[1].Equal(net.ParseIP("20.205.243.166")) {
		t.Fatalf("unexpected addresses: %v", ips)
	}
	if ttl != 20 {
		t.Fatalf("expected minimum TTL 20, got %d", ttl)
	}
}

func TestParseDoHAnswerErrors(t *testing.T) {
	if _, _, err := parseDoHAnswer([]byte(`{"Status":3}`)); err == nil {
		t.Fatal("expected DNS status error")
	}
	if _, _, err := parseDoHAnswer([]byte(`{"Status":0,"Answer":[]}`)); err == nil {
		t.Fatal("expected empty answer error")
	}
}

func TestUpdateCheckHTTPClientBypassesProxy(t *testing.T) {
	client := newUpdateCheckHTTPClient(time.Second)
	transport, ok := client.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("expected *http.Transport, got %T", client.Transport)
	}
	if transport.Proxy != nil {
		t.Fatal("update check client must not use a proxy")
	}
	if transport.DialContext == nil {
		t.Fatal("update check client must use the DoH direct dialer")
	}
}
