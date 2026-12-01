package cloudflare

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cloudflare/cloudflare-go/v6/option"
	"github.com/m4rt0s/flareducto/internal/config"
	"github.com/m4rt0s/flareducto/internal/labels"
	"github.com/m4rt0s/flareducto/internal/store"
)

func TestUpgradeAndDelete(t *testing.T) {
	const host = "app.example.com"
	const ingress = "/accounts/account/cfd_tunnel/tunnel/configurations"
	const dns = "/zones/zone/dns_records"
	const apps = "/accounts/account/access/apps"
	const policies = "/accounts/account/access/policies"
	var mu sync.Mutex
	var writes []string
	var failDNS bool
	var configBody object
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer test" {
			t.Error("wrong token auth")
		}
		w.Header().Set("Content-Type", "application/json")
		path := r.URL.Path
		if r.Method != "GET" {
			writes = append(writes, r.Method+" "+path)
		}
		switch r.Method + " " + path {
		case "GET " + ingress:
			fmt.Fprintln(w, `{"success":true,"result":{"config":{"warp-routing":{"enabled":true},"ingress":[{"hostname":"manual.example.com","service":"http://manual","path":"/keep","extra":true},{"hostname":"app.example.com","service":"http://special","path":"/special"},{"hostname":"app.example.com","service":"http://app:8081"},{"service":"http_status:404"}]}}}`)
		case "PUT " + ingress:
			if err := json.NewDecoder(r.Body).Decode(&configBody); err != nil {
				t.Error(err)
			}
			fmt.Fprintln(w, `{"success":true,"result":{}}`)
		case "GET " + dns:
			if r.URL.Query().Get("name.exact") != host || r.URL.Query().Get("type") != "CNAME" {
				t.Errorf("incorrect DNS lookup: %s", r.URL.RawQuery)
			}
			fmt.Fprintln(w, `{"success":true,"result":[{"id":"dns-id","content":"tunnel.cfargotunnel.com"}]}`)
		case "GET " + policies:
			fmt.Fprintln(w, `{"success":true,"result":[{"id":"policy-id","name":"Family"}]}`)
		case "GET " + apps:
			fmt.Fprintln(w, `{"success":true,"result":[{"id":"app-id","name":"Original Name","domain":"app.example.com"}]}`)
		case "PUT " + apps + "/app-id":
			var body struct {
				Name     string
				Policies []string
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Name != "Original Name" || !reflect.DeepEqual(body.Policies, []string{"policy-id"}) {
				t.Errorf("Access body: %+v %v", body, err)
			}
			fmt.Fprintln(w, `{"success":true,"result":{}}`)
		case "DELETE " + apps + "/app-id":
			w.WriteHeader(404)
			fmt.Fprintln(w, `{"success":false,"errors":[{"code":1000,"message":"already gone"}]}`)
		case "DELETE " + dns + "/dns-id":
			if failDNS {
				w.WriteHeader(500)
				fmt.Fprintln(w, `{"success":false,"errors":[{"code":1000,"message":"temporary"}]}`)
			} else {
				fmt.Fprintln(w, `{"success":true,"result":{}}`)
			}
		default:
			t.Error("unexpected request", r.Method, path)
			w.WriteHeader(400)
		}
	}))
	defer api.Close()
	c := New(config.Config{AccountID: "account", ZoneID: "zone", TunnelID: "tunnel", APIToken: "test"}, option.WithBaseURL(api.URL))
	route := labels.Route{Hostname: host, Service: "http://app:80", Access: "family", OriginRequest: map[string]any{"noTLSVerify": true}}
	record, deferred, err := c.Sync(t.Context(), route, store.Tunnel{}, true)
	if err != nil || deferred || record.AccessAppID == nil || *record.AccessAppID != "app-id" {
		t.Fatalf("sync: %+v %v %v", record, deferred, err)
	}
	mu.Lock()
	cfg, _ := configBody["config"].(object)
	rules, _ := cfg["ingress"].([]any)
	if len(rules) != 4 || field(rules[0], "path") != "/keep" || field(rules[1], "path") != "/special" || field(rules[1], "service") != "http://special" || field(rules[2], "service") != "http://app:80" || field(rules[3], "hostname") != "" || cfg["warp-routing"] == nil {
		t.Errorf("unexpected config: %v", cfg)
	}
	first := append([]string{}, writes...)
	writes = nil
	failDNS = true
	mu.Unlock()
	if !reflect.DeepEqual(first, []string{"PUT " + ingress, "PUT " + apps + "/app-id"}) {
		t.Fatalf("upgrade writes: %v", first)
	}
	if err := c.Delete(t.Context(), host, record.AccessAppID); err == nil {
		t.Fatal("DNS failure was ignored")
	}
	mu.Lock()
	failDNS = false
	mu.Unlock()
	if err := c.Delete(t.Context(), host, record.AccessAppID); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	want := []string{"DELETE " + apps + "/app-id", "DELETE " + dns + "/dns-id", "DELETE " + apps + "/app-id", "DELETE " + dns + "/dns-id", "PUT " + ingress}
	if !reflect.DeepEqual(writes, want) {
		t.Fatalf("delete writes: %v", writes)
	}
}

func TestMissingManagedResourcesDeferred(t *testing.T) {
	const host = "a.b.example.com"
	const ingress = "/accounts/account/cfd_tunnel/tunnel/configurations"
	const dns = "/zones/zone/dns_records"
	var mu sync.Mutex
	var writes []string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Header.Get("Authorization") != "" || r.Header.Get("X-Auth-Key") != "key" || r.Header.Get("X-Auth-Email") != "email" {
			t.Error("legacy authentication headers do not match")
		}
		w.Header().Set("Content-Type", "application/json")
		if r.Method != "GET" {
			writes = append(writes, r.Method+" "+r.URL.Path)
		}
		switch r.Method + " " + r.URL.Path {
		case "GET " + ingress:
			fmt.Fprintln(w, `{"success":true,"result":{"config":{"ingress":[{"service":"http_status:404"}]}}}`)
		case "GET " + dns:
			fmt.Fprintln(w, `{"success":true,"result":[]}`)
		case "POST " + dns:
			var body struct {
				Name, Content string
				Proxied       bool
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Name != host || body.Content != "tunnel.cfargotunnel.com" || !body.Proxied {
				t.Errorf("DNS create body: %+v %v", body, err)
			}
			fmt.Fprintln(w, `{"success":true,"result":{}}`)
		case "PUT " + ingress:
			fmt.Fprintln(w, `{"success":true,"result":{}}`)
		default:
			t.Error("unexpected request", r.Method, r.URL.Path)
			w.WriteHeader(400)
		}
	}))
	defer api.Close()
	t.Setenv("CLOUDFLARE_API_TOKEN", "wrong-mode")
	client := New(config.Config{AccountID: "account", ZoneID: "zone", TunnelID: "tunnel", APIKey: "key", APIEmail: "email"}, option.WithBaseURL(api.URL))
	route := labels.Route{Hostname: host, Service: "http://app:80"}
	tracked := store.Tunnel{Hostname: host}
	if _, deferred, err := client.Sync(t.Context(), route, tracked, true); err != nil || !deferred {
		t.Fatalf("first pass: deferred=%t err=%v", deferred, err)
	}
	mu.Lock()
	if len(writes) != 0 {
		t.Errorf("first pass wrote resources: %v", writes)
	}
	mu.Unlock()
	if _, deferred, err := client.Sync(t.Context(), route, tracked, false); err != nil || deferred {
		t.Fatalf("next pass: deferred=%t err=%v", deferred, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if want := []string{"PUT " + ingress, "POST " + dns}; !reflect.DeepEqual(writes, want) {
		t.Fatalf("later writes %v, want %v", writes, want)
	}
}

func TestSyncDoesNotWriteMatchingRoute(t *testing.T) {
	const host = "example.test"
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodGet {
			t.Errorf("unexpected write: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(500)
			return
		}
		switch r.URL.Path {
		case "/accounts/account/cfd_tunnel/tunnel/configurations":
			fmt.Fprintln(w, `{"success":true,"result":{"config":{"ingress":[{"hostname":"example.test","service":"http://app:80","originRequest":{"connectTimeout":0,"tcpKeepAlive":30}},{"service":"http_status:404"}]}}}`)
		case "/zones/zone/dns_records":
			fmt.Fprintln(w, `{"success":true,"result":[{"content":"tunnel.cfargotunnel.com"}]}`)
		case "/accounts/account/access/policies":
			fmt.Fprintln(w, `{"success":true,"result":[{"id":"policy-id","name":"Family"}]}`)
		case "/accounts/account/access/apps":
			fmt.Fprintln(w, `{"success":true,"result":[{"id":"app-id","domain":"example.test","name":"Keep this name","type":"self_hosted","policies":[{"id":"policy-id"}]}]}`)
		default:
			t.Errorf("unexpected path: %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer api.Close()
	c := New(config.Config{AccountID: "account", ZoneID: "zone", TunnelID: "tunnel", APIToken: "token"}, option.WithBaseURL(api.URL))
	record, _, err := c.Sync(t.Context(), labels.Route{Hostname: host, Service: "http://app:80", Access: "Family"}, store.Tunnel{}, false)
	if err != nil || record.ConfigStatus != "unchanged" || record.AccessAppID == nil || *record.AccessAppID != "app-id" {
		t.Fatalf("matching sync status=%q err=%v", record.ConfigStatus, err)
	}
}

func TestTunnelsListsEveryTunnelReadOnly(t *testing.T) {
	const list = "/accounts/account/cfd_tunnel"
	var mu sync.Mutex
	var requests []string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests = append(requests, r.Method+" "+r.URL.Path)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case list:
			if r.URL.Query().Get("is_deleted") != "false" {
				t.Errorf("deleted tunnels must be excluded: %s", r.URL.RawQuery)
			}
			fmt.Fprintln(w, `{"success":true,"result":[
				{"id":"zeta","name":"Zeta","status":"healthy","config_src":"cloudflare"},
				{"id":"tunnel","name":"casa","status":"healthy","config_src":"cloudflare"},
				{"id":"local","name":"Portatil","status":"inactive","config_src":"local"},
				{"id":"broken","name":"Alfa","status":"down","config_src":"cloudflare"}],
				"result_info":{"total_pages":1}}`)
		case list + "/zeta/configurations":
			fmt.Fprintln(w, `{"success":true,"result":{"config":{"ingress":[{"hostname":"z.example.com","service":"http://z:80"},{"service":"http_status:404"}]}}}`)
		case list + "/tunnel/configurations":
			fmt.Fprintln(w, `{"success":true,"result":{"config":{"ingress":[{"hostname":"a.example.com","service":"http://a:80"},{"service":"http_status:404"}]}}}`)
		case list + "/broken/configurations":
			w.WriteHeader(500)
			fmt.Fprintln(w, `{"success":false,"errors":[{"code":1000,"message":"boom"}]}`)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
	}))
	defer api.Close()
	c := New(config.Config{AccountID: "account", ZoneID: "zone", TunnelID: "tunnel", APIToken: "test"}, option.WithBaseURL(api.URL))
	tunnels, err := c.Tunnels(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tunnel := range tunnels {
		names = append(names, tunnel.Name)
	}
	if want := []string{"casa", "Alfa", "Portatil", "Zeta"}; !reflect.DeepEqual(names, want) {
		t.Fatalf("order = %v, want the current tunnel first, then by name: %v", names, want)
	}
	if !tunnels[0].Current || tunnels[1].Current || len(tunnels[0].Rules) != 1 || tunnels[0].Rules[0].Hostname != "a.example.com" {
		t.Fatalf("current tunnel: %+v", tunnels[0])
	}
	if tunnels[1].Err == "" || len(tunnels[1].Rules) != 0 {
		t.Fatalf("a configuration error must be reported on its tunnel only: %+v", tunnels[1])
	}
	if tunnels[2].ConfigSrc != "local" || tunnels[2].Err != "" || len(tunnels[2].Rules) != 0 {
		t.Fatalf("local tunnel: %+v", tunnels[2])
	}
	if len(tunnels[3].Rules) != 1 || tunnels[3].Rules[0].Hostname != "z.example.com" {
		t.Fatalf("other tunnel rules: %+v", tunnels[3])
	}
	mu.Lock()
	defer mu.Unlock()
	for _, request := range requests {
		if !strings.HasPrefix(request, "GET ") {
			t.Fatalf("Tunnels must be read-only, got %s", request)
		}
		if strings.Contains(request, "/local/") {
			t.Fatalf("a locally managed tunnel has no remote configuration: %s", request)
		}
	}
}

func TestProtectionDoesNotReadAppsOneByOne(t *testing.T) {
	const apps = 24
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/accounts/account/access/apps" {
			items := make([]string, apps)
			for i := range items {
				items[i] = fmt.Sprintf(`{"id":"app%d","name":"App %d","domain":"h%d.example.com/admin"}`, i, i, i)
			}
			fmt.Fprintf(w, `{"success":true,"result":[%s]}`, strings.Join(items, ","))
			return
		}
		time.Sleep(150 * time.Millisecond) // one policies request per app
		fmt.Fprintln(w, `{"success":true,"result":[{"id":"p","name":"Family"}]}`)
	}))
	defer api.Close()
	c := New(config.Config{AccountID: "account", ZoneID: "zone", TunnelID: "tunnel", APIToken: "test"}, option.WithBaseURL(api.URL))
	started := time.Now()
	got, err := c.Protection(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != apps || got["h7.example.com"].AppName != "App 7" || !reflect.DeepEqual(got["h7.example.com"].Policies, []string{"Family"}) {
		t.Fatalf("protection = %+v", got)
	}
	// Sequentially this takes 24 × 150 ms = 3.6 s; a few at a time, well under half of that.
	if elapsed := time.Since(started); elapsed > 1800*time.Millisecond {
		t.Fatalf("policies are read one app at a time: %v", elapsed)
	}
}
