package labels

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/m4rt0s/flareducto/internal/store"
)

type Route struct {
	ContainerName string
	Hostname      string
	Port          int
	Service       string
	Access        string
	OriginRequest map[string]any
}

// Parse describes the desired route for a running, opted-in container.
// On a configuration error, the returned hostname still identifies the route to preserve.
func Parse(container store.Container, domain string) (Route, bool, error) {
	if container.State != "running" || !strings.EqualFold(container.Labels["flareducto.enable"], "true") {
		return Route{}, false, nil
	}
	if len(container.Names) == 0 || strings.TrimPrefix(container.Names[0], "/") == "" {
		return Route{}, false, fmt.Errorf("container %q has no name", container.ID)
	}
	name := strings.TrimPrefix(container.Names[0], "/")
	hostname := container.Labels["flareducto.host"]
	if hostname == "" {
		hostname = name + "." + domain
	} else if !strings.HasSuffix(hostname, domain) {
		hostname += "." + domain
	}

	port := 0
	if raw, ok := container.Labels["flareducto.port"]; ok {
		var err error
		port, err = parseInt(raw)
		if err != nil {
			return Route{Hostname: hostname}, false, fmt.Errorf("invalid flareducto.port")
		}
	}
	if port == 0 {
		port = defaultPort(container.Ports)
	}
	protocol := container.Labels["flareducto.protocol"]
	if protocol == "" {
		protocol = "http"
	}
	path := container.Labels["flareducto.path"]
	if path != "" && !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	origin, err := parseOrigin(container.Labels)
	if err != nil {
		return Route{Hostname: hostname}, false, err
	}
	return Route{
		ContainerName: name,
		Hostname:      hostname,
		Port:          port,
		Service:       fmt.Sprintf("%s://%s:%d%s", protocol, name, port, path),
		Access:        container.Labels["flareducto.access"],
		OriginRequest: origin,
	}, true, nil
}

func defaultPort(ports []store.Port) int {
	lowest := 0
	for _, port := range ports {
		if port.Type == "tcp" && port.PublicPort != nil && *port.PublicPort > 0 && port.PrivatePort > 0 &&
			(lowest == 0 || port.PrivatePort < lowest) {
			lowest = port.PrivatePort
		}
	}
	if lowest == 0 {
		return 80
	}
	return lowest
}

func parseOrigin(labels map[string]string) (map[string]any, error) {
	origin := make(map[string]any)
	for key, raw := range labels {
		prefix := "flareducto.origin."
		if !strings.HasPrefix(key, prefix) {
			continue
		}
		field := strings.TrimPrefix(key, prefix)
		switch field {
		case "http2Origin", "noTLSVerify", "disableChunkedEncoding", "noHappyEyeballs":
			origin[field] = strings.EqualFold(raw, "true")
		case "connectTimeout", "keepAliveConnections", "keepAliveTimeout", "tcpKeepAlive", "tlsTimeout":
			value, err := parseInt(raw)
			if err != nil {
				return nil, fmt.Errorf("invalid %s", key)
			}
			origin[field] = value
		case "httpHostHeader", "originServerName", "proxyType":
			origin[field] = raw
		}
	}
	return origin, nil
}

var decimalPrefix = regexp.MustCompile(`^[+-]?[0-9]+`)
var hexPrefix = regexp.MustCompile(`^([+-]?)0[xX]([0-9a-fA-F]+)`)

// The TypeScript parser accepts integer prefixes, including hexadecimal.
func parseInt(raw string) (int, error) {
	raw = strings.TrimSpace(strings.Trim(raw, "\uFEFF"))
	unsigned := strings.TrimLeft(raw, "+-")
	if strings.HasPrefix(unsigned, "0x") || strings.HasPrefix(unsigned, "0X") {
		match := hexPrefix.FindStringSubmatch(raw)
		if match == nil {
			return 0, strconv.ErrSyntax
		}
		value, err := strconv.ParseInt(match[1]+match[2], 16, 0)
		return int(value), err
	}
	return strconv.Atoi(decimalPrefix.FindString(raw))
}
