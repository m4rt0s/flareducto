package labels

import (
	"reflect"
	"testing"

	"github.com/m4rt0s/flareducto/internal/store"
)

func TestPortPrecedence(t *testing.T) {
	public := 8081
	port := func(private int, protocol string) store.Port {
		return store.Port{PrivatePort: private, PublicPort: &public, Type: protocol}
	}
	multiple := []store.Port{port(8081, "tcp"), port(80, "tcp"), port(80, "tcp"), port(53, "udp")}
	for _, test := range []struct {
		name, explicit string
		ports          []store.Port
		want           int
	}{
		{"explicit", "9000", multiple, 9000},
		{"asymmetric", "", []store.Port{port(80, "tcp")}, 80},
		{"symmetric", "", []store.Port{port(8081, "tcp")}, 8081},
		{"multiple", "", multiple, 80},
		{"reverse order", "", []store.Port{multiple[1], multiple[0]}, 80},
		{"UDP and exposed only", "", []store.Port{port(53, "udp"), {PrivatePort: 9000, Type: "tcp"}}, 80},
	} {
		t.Run(test.name, func(t *testing.T) {
			container := store.Container{Names: []string{"/app"}, State: "running", Ports: test.ports,
				Labels: map[string]string{"flareducto.enable": "TRUE"}}
			if test.explicit != "" {
				container.Labels["flareducto.port"] = test.explicit
			}
			route, enabled, err := Parse(container, "example.com")
			if err != nil || !enabled || route.Port != test.want || route.Hostname != "app.example.com" {
				t.Fatalf("Parse = %+v, %v, %v", route, enabled, err)
			}
		})
	}
}

func TestRouteLabels(t *testing.T) {
	fields := map[string]string{
		"connectTimeout": "15ms", "disableChunkedEncoding": "FALSE", "http2Origin": "TRUE",
		"httpHostHeader": "backend", "keepAliveConnections": "0x10", "keepAliveTimeout": "42",
		"noHappyEyeballs": "true", "noTLSVerify": "false", "originServerName": "origin",
		"proxyType": "socks", "tcpKeepAlive": "30", "tlsTimeout": "9",
	}
	labels := map[string]string{
		"flareducto.enable": "true", "flareducto.host": "a.b",
		"flareducto.protocol": "https", "flareducto.path": "health",
		"flareducto.access": "Staff",
	}
	for key, value := range fields {
		labels["flareducto.origin."+key] = value
	}
	container := store.Container{State: "running", Names: []string{"/app"}, Labels: labels}
	route, enabled, err := Parse(container, "example.com")
	want := map[string]any{
		"connectTimeout": 15, "disableChunkedEncoding": false, "http2Origin": true,
		"httpHostHeader": "backend", "keepAliveConnections": 16, "keepAliveTimeout": 42,
		"noHappyEyeballs": true, "noTLSVerify": false, "originServerName": "origin",
		"proxyType": "socks", "tcpKeepAlive": 30, "tlsTimeout": 9,
	}
	if err != nil || !enabled || route.Hostname != "a.b.example.com" || route.Access != "Staff" ||
		route.Service != "https://app:80/health" || !reflect.DeepEqual(route.OriginRequest, want) {
		t.Fatalf("Parse = %+v, %v, %v", route, enabled, err)
	}
	labels["flareducto.origin.connectTimeout"] = "invalid"
	if _, _, err := Parse(container, "example.com"); err == nil {
		t.Fatal("invalid numeric label accepted")
	}
	container.State = "exited"
	if _, enabled, err := Parse(container, "example.com"); enabled || err != nil {
		t.Fatalf("stopped container: enabled=%v, err=%v", enabled, err)
	}
}
