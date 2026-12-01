package cloudflare

import (
	"context"
	"errors"
	"net/url"
	"slices"
	"strings"
	"sync"

	"github.com/cloudflare/cloudflare-go/v6/option"
)

type Rule struct {
	Hostname string `json:"hostname"`
	Service  string `json:"service"`
}
type Protection struct {
	AppName  string   `json:"appName"`
	Policies []string `json:"policies"`
}
type Policy struct {
	ID              string `json:"id"`
	Name            string `json:"name"`
	Decision        string `json:"decision"`
	SessionDuration string `json:"sessionDuration"`
	AppCount        int    `json:"appCount"`
	Summary         string `json:"summary"`
}
type Record struct {
	Type    string `json:"type"`
	Name    string `json:"name"`
	Content string `json:"content"`
	Proxied bool   `json:"proxied"`
	TTL     int    `json:"ttl"`
}

func (c *Client) Rules(ctx context.Context) ([]Rule, error) {
	_, raw, err := c.ingress(ctx)
	rules := []Rule{}
	for _, rule := range raw {
		if hostname := field(rule, "hostname"); hostname != "" {
			rules = append(rules, Rule{hostname, field(rule, "service")})
		}
	}
	return rules, err
}

// Cloudflare calls that fan out (one request per Access app or per tunnel)
// run a few at a time: sequentially they overrun the dashboard's timeout on
// accounts with many apps, and unbounded they eat the shared API rate limit.
const fanOut = 8

func eachLimited(n int, fn func(i int)) {
	var wg sync.WaitGroup
	slots := make(chan struct{}, fanOut)
	for i := range n {
		slots <- struct{}{}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-slots }()
			fn(i)
		}()
	}
	wg.Wait()
}

func (c *Client) Protection(ctx context.Context) (map[string]Protection, error) {
	result := map[string]Protection{}
	apps, err := c.list(ctx, c.apps())
	if err != nil {
		return result, err
	}
	var mu sync.Mutex
	var firstErr error
	eachLimited(len(apps), func(i int) {
		app := apps[i]
		domain, id := field(app, "domain"), field(app, "id")
		if domain == "" || id == "" {
			return
		}
		policies, err := c.list(ctx, c.apps()+"/"+url.PathEscape(id)+"/policies")
		mu.Lock()
		defer mu.Unlock()
		if err != nil {
			firstErr = errors.Join(firstErr, err)
			return
		}
		names := []string{}
		for _, policy := range policies {
			if name := field(policy, "name"); name != "" {
				names = append(names, name)
			}
		}
		result[strings.SplitN(domain, "/", 2)[0]] = Protection{fallback(field(app, "name"), "Access"), names}
	})
	if firstErr != nil {
		return map[string]Protection{}, firstErr
	}
	return result, nil
}

func (c *Client) Policies(ctx context.Context) ([]Policy, error) {
	result := []Policy{}
	items, err := c.list(ctx, c.policies())
	for _, item := range items {
		count, _ := item["app_count"].(float64)
		rules, _ := item["include"].([]any)
		result = append(result, Policy{
			field(item, "id"), fallback(field(item, "name"), "(sin nombre)"),
			fallback(field(item, "decision"), "allow"), fallback(field(item, "session_duration"), "-"),
			int(count), summarize(rules),
		})
	}
	return result, err
}

func summarize(rules []any) string {
	var emails, domains, parts []string
	kinds := make(map[string]bool)
	for _, rule := range rules {
		criteria, _ := rule.(object)
		for kind := range criteria {
			kinds[kind] = true
		}
		if email := field(criteria["email"], "email"); email != "" {
			emails = append(emails, email)
		}
		if domain := field(criteria["email_domain"], "domain"); domain != "" {
			domains = append(domains, domain)
		}
	}
	if len(emails) > 0 {
		parts = append(parts, strings.Join(emails, ", "))
	}
	if len(domains) > 0 {
		parts = append(parts, "dominio: "+strings.Join(domains, ", "))
	}
	if kinds["service_token"] || kinds["any_valid_service_token"] {
		parts = append(parts, "Service Token")
	}
	if kinds["everyone"] {
		parts = append(parts, "Cualquiera")
	}
	if kinds["group"] || kinds["okta_group"] || kinds["saml_group"] || kinds["azure_group"] || kinds["gsuite_group"] {
		parts = append(parts, "Grupo del proveedor de identidad")
	}
	if kinds["ip"] || kinds["ip_list"] {
		parts = append(parts, "IP concreta")
	}
	return fallback(strings.Join(parts, " · "), "Sin reglas de inclusión configuradas")
}

func (c *Client) Records(ctx context.Context) ([]Record, error) {
	result := []Record{}
	items, err := c.list(ctx, c.records())
	for _, item := range items {
		proxied, _ := item["proxied"].(bool)
		ttl, ok := item["ttl"].(float64)
		if !ok {
			ttl = 1
		}
		result = append(result, Record{field(item, "type"), field(item, "name"), field(item, "content"), proxied, int(ttl)})
	}
	return result, err
}

func fallback(value, defaultValue string) string {
	if value == "" {
		return defaultValue
	}
	return value
}

// Tunnel is one Cloudflare Tunnel of the account with the hostnames of its
// ingress rules. Err is set when its configuration could not be read.
type Tunnel struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Status    string `json:"status"`
	ConfigSrc string `json:"configSrc"`
	Current   bool   `json:"current"`
	Rules     []Rule `json:"rules"`
	Err       string `json:"error,omitempty"`
}

// Tunnels lists every tunnel of the account, the one Flareducto manages first,
// then the rest by name. It is read-only.
func (c *Client) Tunnels(ctx context.Context) ([]Tunnel, error) {
	items, err := c.list(ctx, c.account()+"/cfd_tunnel", option.WithQuery("is_deleted", "false"))
	if err != nil {
		return nil, err
	}
	tunnels := make([]Tunnel, len(items))
	eachLimited(len(items), func(i int) {
		item := items[i]
		t := Tunnel{
			ID: field(item, "id"), Name: field(item, "name"), Status: field(item, "status"),
			ConfigSrc: field(item, "config_src"), Rules: []Rule{},
		}
		t.Current = t.ID == c.cfg.TunnelID
		tunnels[i] = t
		if t.ConfigSrc == "local" {
			return // its rules live in a local file, Cloudflare has none to show
		}
		_, raw, err := c.ingressOf(ctx, t.ID)
		if err != nil {
			tunnels[i].Err = "No se pudo leer su configuración"
			return
		}
		for _, rule := range raw {
			if hostname := field(rule, "hostname"); hostname != "" {
				tunnels[i].Rules = append(tunnels[i].Rules, Rule{hostname, field(rule, "service")})
			}
		}
	})
	slices.SortStableFunc(tunnels, func(a, b Tunnel) int {
		if a.Current != b.Current {
			if a.Current {
				return -1
			}
			return 1
		}
		return strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name))
	})
	return tunnels, nil
}
