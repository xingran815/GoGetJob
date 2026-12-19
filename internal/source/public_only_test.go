package source

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
)

func TestIsPublicAddress(t *testing.T) {
	tests := []struct {
		name string
		ip   string
		want bool
	}{
		{"public IPv4", "1.1.1.1", true},
		{"public IPv6", "2606:4700::1111", true},
		{"just below the shared addresses", "100.63.255.255", true},
		// --- this machine ---
		{"loopback", "127.0.0.1", false},
		{"loopback IPv6", "::1", false},
		{"loopback as IPv4 inside IPv6", "::ffff:127.0.0.1", false},
		{"unspecified reaches this machine too", "0.0.0.0", false},
		// --- the networks around it ---
		{"private", "10.0.0.7", false},
		{"private, home router", "192.168.1.1", false},
		{"private IPv6", "fd00::1", false},
		{"link-local, cloud metadata", "169.254.169.254", false},
		{"shared, Tailscale", "100.100.100.100", false},
		{"multicast", "224.0.0.1", false},
	}
	for _, tt := range tests {
		if got := isPublicAddress(netip.MustParseAddr(tt.ip)); got != tt.want {
			t.Errorf("%s: isPublicAddress(%s) = %t, want %t", tt.name, tt.ip, got, tt.want)
		}
	}
}

// The default client of JSON-LD asks no machine of the own network, also
// when a host name leads there. The other clients have fixed hosts.
func TestJSONLD_DefaultClientRefusesAPrivateAddress(t *testing.T) {
	var requests atomic.Int64
	site := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { requests.Add(1) }))
	defer site.Close()
	client := NewJSONLD(nil, 0, JSONLDConfig{})
	port := site.URL[strings.LastIndex(site.URL, ":"):]

	for _, host := range []string{"127.0.0.1", "localhost"} {
		_, err := client.ListJobURLs(context.Background(), "https://"+host+port+"/sitemap.xml")
		if err == nil || !strings.Contains(err.Error(), "is not a public address") {
			t.Errorf("%s: err = %v, want the address refused", host, err)
		}
	}
	if requests.Load() != 0 {
		t.Errorf("the site got %d requests, want 0", requests.Load())
	}
}
