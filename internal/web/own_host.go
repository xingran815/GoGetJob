package web

import (
	"net"
	"net/http"
	"net/netip"
	"strings"
)

// onlyForOwnHosts refuses requests that came through a foreign host name
// (403). A site can make its own name lead to the address of this server
// ("DNS rebinding"); the browser then takes both for one site, and a page of
// that site could read the private profile. ownHostName is the name that
// notify.base_url gives; "" = none.
func onlyForOwnHosts(ownHostName string, handler http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isOwnHost(r.Host, ownHostName) {
			http.Error(w, "this page opens only under the host name of notify.base_url in config.yaml, or under the IP address", http.StatusForbidden)
			return
		}
		handler.ServeHTTP(w, r)
	})
}

// isOwnHost reports whether a request's Host cannot be the name of a foreign
// site: an IP address, a name without a dot (localhost, or a machine of the
// tailnet), or ownHostName.
//
//	"100.64.0.7:8080" → true    "evil.example.test:8080" → false
func isOwnHost(requestHost, ownHostName string) bool {
	hostName, _, err := net.SplitHostPort(requestHost)
	if err != nil {
		hostName = requestHost // without a port
	}
	if _, err := netip.ParseAddr(strings.Trim(hostName, "[]")); err == nil {
		return true
	}
	return hostName != "" && (!strings.Contains(hostName, ".") || strings.EqualFold(hostName, ownHostName))
}
