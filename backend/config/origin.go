package config

import (
	"net/url"
	"strings"
)

// SecureCookies reports whether cookies need the Secure attribute, which
// browsers reject on plain HTTP deployments.
func (c *Config) SecureCookies() bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(c.AppURL)), "https://")
}

// AllowsOrigin reports whether browser requests from origin are trusted. A
// loopback APP_URL trusts every loopback origin, so that the frontend dev server
// can run on another port. Requests without an Origin header are allowed.
func (c *Config) AllowsOrigin(origin string) bool {
	if strings.TrimSpace(origin) == "" {
		return true
	}
	requested, ok := parseHTTPURL(origin)
	if !ok {
		return false
	}
	app, ok := parseHTTPURL(c.AppURL)
	if !ok {
		return false
	}
	return requested.Scheme == app.Scheme && strings.EqualFold(requested.Host, app.Host) ||
		isLoopback(requested) && isLoopback(app)
}

func parseHTTPURL(value string) (*url.URL, bool) {
	parsed, err := url.Parse(strings.TrimSpace(value))
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Hostname() == "" {
		return nil, false
	}
	return parsed, true
}

func isLoopback(parsed *url.URL) bool {
	host := strings.ToLower(parsed.Hostname())
	return host == "localhost" || host == "127.0.0.1" || host == "::1"
}
