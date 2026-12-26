package app

import (
	"testing"

	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

func TestWindowsProxyURLParsing(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"", ""},
		{"127.0.0.1:7890", "http://127.0.0.1:7890"},
		{"http://127.0.0.1:7890", "http://127.0.0.1:7890"},
		{"socks5://127.0.0.1:1080", "socks5://127.0.0.1:1080"},
		{"http=127.0.0.1:7890;https=127.0.0.1:7891", "http://127.0.0.1:7891"},
		{"http=http://127.0.0.1:7890;https=http://127.0.0.1:7891", "http://127.0.0.1:7891"},
		{"http=http://127.0.0.1:7890", "http://127.0.0.1:7890"},
		{"socks=127.0.0.1:1080", "socks5://127.0.0.1:1080"},
		{"socks=socks5://127.0.0.1:1080", "socks5://127.0.0.1:1080"},
		{"socks=socks5h://127.0.0.1:1080", "socks5h://127.0.0.1:1080"},
		{"http://user:pass@127.0.0.1:7890?mode=direct", "http://user:pass@127.0.0.1:7890?mode=direct"},
	}
	for _, tc := range cases {
		if got := windowsProxyURL(tc.in); got != tc.want {
			t.Errorf("windowsProxyURL(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestExplicitOrOSProxyDoesNotPreemptEnvProxy(t *testing.T) {
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:9999")
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:9998")

	// When explicit config Proxy is empty, explicitOrOSProxy returns osProxy() (empty on darwin/linux)
	// rather than preempting HTTPS_PROXY/NO_PROXY via systemProxy().
	empty := ""
	mgr := &runtimeManager{
		activeManagement: config.Config{Proxy: ""},
		overrides:        dataConfigOverrides{proxy: &empty},
	}
	if got := mgr.explicitOrOSProxy(); got != osProxy() {
		t.Fatalf("expected explicitOrOSProxy() = %q when config proxy is empty, got %q", osProxy(), got)
	}

	explicit := "socks5h://127.0.0.1:1080, http://127.0.0.1:7890"
	mgr.overrides.proxy = &explicit
	if got := mgr.explicitOrOSProxy(); got != "socks5h://127.0.0.1:1080" {
		t.Fatalf("expected first explicit proxy socks5h://127.0.0.1:1080, got %q", got)
	}
}
