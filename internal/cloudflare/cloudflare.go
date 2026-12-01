package cloudflare

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"

	sdk "github.com/cloudflare/cloudflare-go/v6"
	"github.com/cloudflare/cloudflare-go/v6/option"
	"github.com/m4rt0s/flareducto/internal/config"
	"github.com/m4rt0s/flareducto/internal/labels"
	"github.com/m4rt0s/flareducto/internal/store"
)

type Client struct {
	api    *sdk.Client
	cfg    config.Config
	Status Status
}

type Status struct {
	AccountName string `json:"accountName"`
	ZoneName    string `json:"zoneName"`
	TunnelName  string `json:"tunnelName"`
	TunnelID    string `json:"tunnelId"`
	AuthMode    string `json:"authMode"`
}

type object = map[string]any

type response[T any] struct {
	Result T `json:"result"`
	Info   struct {
		TotalPages int `json:"total_pages"`
	} `json:"result_info"`
}

func New(cfg config.Config, opts ...option.RequestOption) *Client {
	auth := "token"
	opts = append(opts, option.WithHeaderDel("X-Auth-User-Service-Key"))
	if cfg.APIToken != "" {
		opts = append(opts, option.WithHeaderDel("X-Auth-Key"), option.WithHeaderDel("X-Auth-Email"), option.WithAPIToken(cfg.APIToken))
	} else {
		auth = "legacy-key"
		opts = append(opts, option.WithHeaderDel("Authorization"), option.WithAPIKey(cfg.APIKey), option.WithAPIEmail(cfg.APIEmail))
	}
	api := sdk.NewClient(append(opts, option.WithMaxRetries(0))...)
	return &Client{api: api, cfg: cfg, Status: Status{TunnelID: cfg.TunnelID, AuthMode: auth}}
}

func (c *Client) Init(ctx context.Context) error {
	for _, resource := range []struct {
		path string
		name *string
	}{
		{c.account(), &c.Status.AccountName},
		{"/zones/" + url.PathEscape(c.cfg.ZoneID), &c.Status.ZoneName},
		{c.tunnel(), &c.Status.TunnelName},
	} {
		var out response[struct{ Name string }]
		if err := c.api.Get(ctx, resource.path, nil, &out); err != nil {
			return err
		}
		*resource.name = out.Result.Name
	}
	if c.Status.ZoneName == "" {
		return errors.New("Cloudflare zone has no name")
	}
	return nil
}

func (c *Client) account() string { return "/accounts/" + url.PathEscape(c.cfg.AccountID) }
func (c *Client) tunnel() string {
	return c.account() + "/cfd_tunnel/" + url.PathEscape(c.cfg.TunnelID)
}
func (c *Client) records() string  { return "/zones/" + url.PathEscape(c.cfg.ZoneID) + "/dns_records" }
func (c *Client) apps() string     { return c.account() + "/access/apps" }
func (c *Client) policies() string { return c.account() + "/access/policies" }

func (c *Client) ingress(ctx context.Context) (object, []any, error) {
	return c.ingressOf(ctx, c.cfg.TunnelID)
}

func (c *Client) ingressOf(ctx context.Context, tunnelID string) (object, []any, error) {
	var out response[struct{ Config object }]
	err := c.api.Get(ctx, c.account()+"/cfd_tunnel/"+url.PathEscape(tunnelID)+"/configurations", nil, &out)
	cfg := out.Result.Config
	if cfg == nil {
		cfg = object{}
	}
	rules, ok := cfg["ingress"].([]any)
	if value := cfg["ingress"]; err == nil && value != nil && !ok {
		err = errors.New("Cloudflare returned an invalid ingress list")
	}
	return cfg, rules, err
}

func field(value any, key string) string {
	obj, _ := value.(object)
	text, _ := obj[key].(string)
	return text
}

func (c *Client) writeIngress(ctx context.Context, cfg object, rules []any, hostname string, replacement object) error {
	next := make([]any, 0, len(rules)+2)
	var catchAll any = object{"service": "http_status:404"}
	found := false
	for _, rule := range rules {
		ruleHost := field(rule, "hostname")
		switch {
		case ruleHost == "" && field(rule, "path") == "":
			catchAll = rule
			if record, ok := rule.(object); ok {
				delete(record, "hostname")
			}
		case ruleHost == hostname && replacement == nil:
			// Explicit deletion keeps its hostname-wide behavior.
		case ruleHost == hostname && field(rule, "path") == "" && !found:
			next = append(next, replacement)
			found = true
		default:
			next = append(next, rule)
		}
	}
	if !found && replacement != nil {
		next = append(next, replacement)
	}
	cfg["ingress"] = append(next, catchAll)
	return c.api.Put(ctx, c.tunnel()+"/configurations", object{"config": cfg}, nil)
}

func (c *Client) list(ctx context.Context, path string, opts ...option.RequestOption) ([]object, error) {
	items := []object{}
	for page := 1; ; page++ {
		var out response[[]object]
		if err := c.api.Get(ctx, path, nil, &out, append(opts, option.WithQuery("page", fmt.Sprint(page)))...); err != nil {
			return nil, err
		}
		items = append(items, out.Result...)
		if page >= out.Info.TotalPages {
			return items, nil
		}
	}
}

func (c *Client) cname(ctx context.Context, hostname string) ([]object, error) {
	return c.list(ctx, c.records(), option.WithQuery("name.exact", hostname), option.WithQuery("type", "CNAME"))
}

func (c *Client) Sync(ctx context.Context, route labels.Route, old store.Tunnel, protect bool) (store.Tunnel, bool, error) {
	cfg, rules, err := c.ingress(ctx)
	if err != nil {
		return old, false, err
	}
	var existing object
	for _, rule := range rules {
		if field(rule, "hostname") == route.Hostname && field(rule, "path") == "" {
			existing, _ = rule.(object)
			break
		}
	}
	if protect && existing == nil {
		return old, true, nil
	}
	origin := originDefaults()
	for name, value := range route.OriginRequest {
		origin[name] = value
	}
	status := "unchanged"
	if !ingressMatches(existing, route.Service, origin) {
		rule := object{"hostname": route.Hostname, "service": route.Service, "originRequest": origin}
		if err := c.writeIngress(ctx, cfg, rules, route.Hostname, rule); err != nil {
			return old, false, err
		}
		status = "updated"
	}
	old.Hostname, old.Service, old.TunnelID, old.ConfigStatus = route.Hostname, route.Service, c.cfg.TunnelID, status
	records, err := c.cname(ctx, route.Hostname)
	if err != nil {
		return old, false, err
	}
	target := c.cfg.TunnelID + ".cfargotunnel.com"
	payload := object{"type": "CNAME", "name": route.Hostname, "content": target, "proxied": true}
	dns := "unchanged"
	if len(records) == 0 {
		if protect {
			return old, true, nil
		}
		dns = "created"
		err = c.api.Post(ctx, c.records(), payload, nil)
	} else if field(records[0], "content") != target {
		dns = "updated"
		err = c.api.Put(ctx, c.records()+"/"+url.PathEscape(field(records[0], "id")), payload, nil)
	}
	if err != nil {
		return old, false, err
	}
	old.DNSStatus = &dns
	if route.Access == "" {
		if old.AccessAppID == nil {
			return old, false, nil
		}
		if protect {
			return old, true, nil
		}
		err := c.remove(ctx, c.apps()+"/"+url.PathEscape(*old.AccessAppID))
		if err == nil {
			old.AccessAppID = nil
		}
		return old, false, err
	}
	id, deferred, err := c.ensureAccess(ctx, route, old.AccessAppID, protect)
	if id != "" {
		old.AccessAppID = &id
	}
	return old, deferred, err
}

func originDefaults() object {
	return object{"connectTimeout": 0, "disableChunkedEncoding": false, "http2Origin": false, "noTLSVerify": false, "tcpKeepAlive": 30}
}

func ingressMatches(existing object, service string, desired object) bool {
	if field(existing, "service") != service {
		return false
	}
	// Cloudflare can omit disabled flags. Require explicit matches for timeout settings.
	actual := object{"disableChunkedEncoding": false, "http2Origin": false, "noTLSVerify": false}
	if value := existing["originRequest"]; value != nil {
		fields, ok := value.(object)
		if !ok {
			return false
		}
		for name, value := range fields {
			actual[name] = value
		}
	}
	// Compare JSON to normalize the numeric types from Docker labels and Cloudflare.
	actualJSON, actualErr := json.Marshal(actual)
	desiredJSON, desiredErr := json.Marshal(desired)
	return actualErr == nil && desiredErr == nil && bytes.Equal(actualJSON, desiredJSON)
}

func accessMatches(app object, hostname, policyID string) bool {
	policies, _ := app["policies"].([]any)
	if field(app, "domain") != hostname || field(app, "type") != "self_hosted" || len(policies) != 1 {
		return false
	}
	if id, ok := policies[0].(string); ok {
		return id == policyID
	}
	return field(policies[0], "id") == policyID
}

func (c *Client) ensureAccess(ctx context.Context, route labels.Route, tracked *string, protect bool) (string, bool, error) {
	policies, err := c.list(ctx, c.policies())
	if err != nil {
		return "", false, err
	}
	policyID := ""
	for _, policy := range policies {
		if strings.EqualFold(field(policy, "name"), route.Access) {
			policyID = field(policy, "id")
			break
		}
	}
	if policyID == "" {
		slog.Error("No reusable Access policy matches the label", "hostname", route.Hostname, "policy", route.Access)
		return "", false, nil
	}
	apps, err := c.list(ctx, c.apps())
	if err != nil {
		return "", false, err
	}
	name := strings.TrimSuffix(route.Hostname, "."+c.Status.ZoneName)
	id := ""
	var existing object
	for _, app := range apps {
		appID := field(app, "id")
		if tracked != nil && appID == *tracked {
			id, name, existing = appID, field(app, "name"), app
			break
		}
		if id == "" && strings.SplitN(field(app, "domain"), "/", 2)[0] == route.Hostname {
			id, name, existing = appID, field(app, "name"), app
		}
	}
	payload := object{"domain": route.Hostname, "type": "self_hosted", "name": name, "policies": []string{policyID}}
	if id != "" {
		if accessMatches(existing, route.Hostname, policyID) {
			return id, false, nil
		}
		err := c.api.Put(ctx, c.apps()+"/"+url.PathEscape(id), payload, nil)
		if err != nil {
			return "", false, err
		}
		return id, false, nil
	}
	if protect {
		return "", true, nil
	}
	var out response[object]
	err = c.api.Post(ctx, c.apps(), payload, &out)
	return field(out.Result, "id"), false, err
}

func (c *Client) remove(ctx context.Context, path string) error {
	err := c.api.Delete(ctx, path, nil, nil)
	var apiError *sdk.Error
	if errors.As(err, &apiError) && apiError.StatusCode == http.StatusNotFound {
		return nil
	}
	return err
}

func (c *Client) Delete(ctx context.Context, hostname string, appID *string) error {
	if appID != nil {
		if err := c.remove(ctx, c.apps()+"/"+url.PathEscape(*appID)); err != nil {
			return err
		}
	}
	records, err := c.cname(ctx, hostname)
	if err != nil {
		return err
	}
	if len(records) > 0 {
		if err := c.remove(ctx, c.records()+"/"+url.PathEscape(field(records[0], "id"))); err != nil {
			return err
		}
	}
	cfg, rules, err := c.ingress(ctx)
	if err != nil {
		return err
	}
	return c.writeIngress(ctx, cfg, rules, hostname, nil)
}
