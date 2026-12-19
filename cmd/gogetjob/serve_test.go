package main

import (
	"net"
	"slices"
	"testing"
)

// TestAllowedHosts: the Host headers `serve` answers (internal/web refuses
// every other one, against DNS rebinding). They are the names a browser
// sends when it opens the page through serve.addr or notify.base_url.
func TestAllowedHosts(t *testing.T) {
	tests := []struct {
		name       string
		listenAddr string // the address serve listens on, as the listener reports it
		baseURL    string // notify.base_url
		want       []string
	}{
		// --- serve.addr ---
		{name: "Tailscale address, no base_url", listenAddr: "100.64.0.7:8080", // made up
			want: []string{"100.64.0.7:8080"}},
		{name: "loopback also answers to localhost", listenAddr: "127.0.0.1:8080",
			want: []string{"127.0.0.1:8080", "localhost:8080"}},
		{name: "IPv6 loopback also answers to localhost", listenAddr: "[::1]:8080",
			want: []string{"[::1]:8080", "localhost:8080"}},
		// --- notify.base_url ---
		{name: "name and port of base_url", listenAddr: "100.64.0.7:8080",
			baseURL: "http://gogetjob.example.test:8080", // made up
			want:    []string{"100.64.0.7:8080", "gogetjob.example.test:8080"}},
		{name: "base_url without a port: the browser sends the name alone", listenAddr: "100.64.0.7:8080",
			baseURL: "https://gogetjob.example.test/gogetjob",
			want:    []string{"100.64.0.7:8080", "gogetjob.example.test"}},
		{name: "base_url with the scheme's own port: the browser leaves the port out", listenAddr: "100.64.0.7:80",
			baseURL: "http://gogetjob.example.test:80",
			want:    []string{"100.64.0.7:80", "gogetjob.example.test:80", "gogetjob.example.test"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			listenAddr, err := net.ResolveTCPAddr("tcp", test.listenAddr)
			if err != nil {
				t.Fatal(err)
			}
			got := allowedHosts(listenAddr, test.baseURL)
			if !slices.Equal(got, test.want) {
				t.Errorf("allowedHosts(%s, %q) = %q, want %q", test.listenAddr, test.baseURL, got, test.want)
			}
		})
	}
}
