package transport

import (
	"strings"
	"testing"
)

func TestValidateProxyURLRestrictsSchemesWithoutEchoingCredentials(t *testing.T) {
	for _, raw := range []string{"", "direct", "http://proxy.local:8080", "https://u:p@proxy.local:8443", "socks5://proxy.local:1080", "socks5h://u:p@proxy.local:1080"} {
		if err := ValidateProxyURL(raw); err != nil {
			t.Errorf("ValidateProxyURL(%q): %v", raw, err)
		}
	}
	for _, raw := range []string{"ftp://proxy.local", "http://proxy.local/path", "http://user:secret@"} {
		err := ValidateProxyURL(raw)
		if err == nil {
			t.Errorf("ValidateProxyURL(%q) accepted", raw)
		}
		if err != nil && strings.Contains(err.Error(), "secret") {
			t.Errorf("proxy credentials leaked in error: %v", err)
		}
	}
}
