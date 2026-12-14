package notification

import (
	"net"
	"testing"
)

func TestIsForbiddenWebhookIP(t *testing.T) {
	forbidden := []string{
		"127.0.0.1",       // loopback
		"10.1.2.3",        // RFC1918
		"172.16.0.9",      // RFC1918
		"192.168.1.1",     // RFC1918
		"100.64.0.1",      // CGNAT
		"169.254.169.254", // cloud metadata (link-local)
		"fe80::1",         // IPv6 link-local
		"fd00::1",         // IPv6 unique-local
		"0.0.0.0",         // unspecified
	}
	for _, s := range forbidden {
		if !isForbiddenWebhookIP(net.ParseIP(s)) {
			t.Errorf("expected %s to be forbidden", s)
		}
	}
	allowed := []string{
		"8.8.8.8",
		"1.1.1.1",
		"2606:4700::1111",
	}
	for _, s := range allowed {
		if isForbiddenWebhookIP(net.ParseIP(s)) {
			t.Errorf("expected %s to be allowed", s)
		}
	}
}

func TestValidateWebhookDest(t *testing.T) {
	cases := []struct {
		dest string
		ok   bool
	}{
		{"http://127.0.0.1/hook", false},
		{"http://10.0.0.5/hook", false},
		{"http://169.254.169.254/latest/meta-data", false},
		{"http://192.168.1.10:8080/hook", false},
		{"ftp://example.com/hook", false},
		{"http://[::1]/hook", false},
		{"", false},
	}
	for _, c := range cases {
		err := validateWebhookDest(c.dest)
		if c.ok && err != nil {
			t.Errorf("expected %q to validate, got %v", c.dest, err)
		}
		if !c.ok && err == nil {
			t.Errorf("expected %q to be rejected", c.dest)
		}
	}
}
