package workbench

import (
	"net"
	"net/http"
	"net/url"
	"strings"
)

func isLoopbackHost(host string) bool {
	return strings.EqualFold(host, "localhost") || net.ParseIP(host).IsLoopback()
}

// Mail and OIDC share a connection pool. Consult the usual host proxy only
// for remote services. Managed account traffic has its own egress transport.
var serviceHTTPTransport = func() *http.Transport {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = bypassLoopbackProxy(transport.Proxy)
	return transport
}()

func bypassLoopbackProxy(remote func(*http.Request) (*url.URL, error)) func(*http.Request) (*url.URL, error) {
	return func(r *http.Request) (*url.URL, error) {
		if isLoopbackHost(r.URL.Hostname()) || remote == nil {
			return nil, nil
		}
		return remote(r)
	}
}
