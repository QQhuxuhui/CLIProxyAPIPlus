package proxyutil

import (
	"context"
	"net"
	"net/netip"
	"net/url"
	"testing"
)

func TestParseBind6(t *testing.T) {
	valid := []string{
		"bind6://[2001:db8:1:ff00::]/56",
		"bind6://[2001:db8:1:ff00::]/56?percent=10",
		"bind6://[2001:db8::1234]",
	}
	for _, raw := range valid {
		setting, errParse := Parse(raw)
		if errParse != nil || setting.Mode != ModeProxy || setting.URL.Scheme != Bind6Scheme {
			t.Fatalf("Parse(%q) = mode %v, err %v", raw, setting.Mode, errParse)
		}
	}
	invalid := []string{
		"bind6://192.0.2.1/24",
		"bind6://[2001:db8::]/129",
		"bind6://[2001:db8::]:443/56",
		"bind6://[2001:db8::]/56?percent=101",
		"bind6://example.com/56",
	}
	for _, raw := range invalid {
		if setting, errParse := Parse(raw); errParse == nil || setting.Mode != ModeInvalid {
			t.Fatalf("Parse(%q) = mode %v, err %v, want invalid", raw, setting.Mode, errParse)
		}
	}
}

func TestExpandBind6(t *testing.T) {
	const raw = "bind6://[2001:db8:1:ff00::]/56"
	prefix := netip.MustParsePrefix("2001:db8:1:ff00::/56")

	if got := ExpandBind6("http://proxy.example.com:8080", "a"); got != "http://proxy.example.com:8080" {
		t.Fatalf("non-bind6 setting changed: %q", got)
	}
	if got := ExpandBind6(raw, ""); got != raw {
		t.Fatalf("empty sticky key changed the setting: %q", got)
	}

	seen := make(map[string]bool)
	subnets := make(map[netip.Prefix]bool)
	for _, key := range []string{"a", "b", "c", "d", "e", "f", "g", "h"} {
		got := ExpandBind6(raw, key)
		if got != ExpandBind6(raw, key) {
			t.Fatalf("address of %q is not stable", key)
		}
		parsed, errParse := url.Parse(got)
		if errParse != nil {
			t.Fatalf("expanded %q: %v", got, errParse)
		}
		setting, errSetting := parseBind6(parsed)
		if errSetting != nil || setting.prefix.Bits() != 128 || !prefix.Contains(setting.prefix.Addr()) {
			t.Fatalf("expanded %q is not one address inside %s (err %v)", got, prefix, errSetting)
		}
		seen[got] = true
		subnet, _ := setting.prefix.Addr().Prefix(64)
		subnets[subnet] = true
	}
	if len(seen) != 8 {
		t.Fatalf("8 keys mapped to %d addresses", len(seen))
	}
	if len(subnets) < 2 {
		t.Fatalf("keys did not spread across /64 subnets: %v", subnets)
	}

	if got := ExpandBind6("bind6://[2001:db8::1234]", "a"); got != "bind6://[2001:db8::1234]" {
		t.Fatalf("fixed address changed: %q", got)
	}
}

func TestExpandBind6Percent(t *testing.T) {
	if got := ExpandBind6("bind6://[2001:db8:1:ff00::]/56?percent=0", "a"); got != "" {
		t.Fatalf("percent=0 selected a credential: %q", got)
	}
	selected := 0
	for i := range 2000 {
		if ExpandBind6("bind6://[2001:db8:1:ff00::]/56?percent=10", "auth-"+string(rune('a'+i%26))+string(rune('0'+i/26%10))+string(rune('A'+i/260))) != "" {
			selected++
		}
	}
	if selected < 120 || selected > 280 {
		t.Fatalf("percent=10 selected %d of 2000 credentials", selected)
	}
}

func TestBind6AddressKeepsPrefixBits(t *testing.T) {
	fill := make([]byte, 16)
	for i := range fill {
		fill[i] = 0xff
	}
	got := bind6Address(netip.MustParsePrefix("2001:db8:1:ff80::/57"), fill)
	if want := netip.MustParseAddr("2001:db8:1:ffff:ffff:ffff:ffff:ffff"); got != want {
		t.Fatalf("bind6Address = %s, want %s", got, want)
	}
	got = bind6Address(netip.MustParsePrefix("2001:db8:1:ff00::/57"), fill)
	if want := netip.MustParseAddr("2001:db8:1:ff7f:ffff:ffff:ffff:ffff"); got != want {
		t.Fatalf("bind6Address = %s, want %s", got, want)
	}
}

// The loopback prefix is always local, so the bound dial works without host setup.
func TestBind6DialerBindsSourceAddress(t *testing.T) {
	listener, errListen := net.Listen("tcp6", "[::1]:0")
	if errListen != nil {
		t.Skipf("IPv6 loopback unavailable: %v", errListen)
	}
	defer func() { _ = listener.Close() }()
	remote := make(chan string, 1)
	go func() {
		conn, errAccept := listener.Accept()
		if errAccept != nil {
			remote <- ""
			return
		}
		remote <- conn.RemoteAddr().(*net.TCPAddr).IP.String()
		_ = conn.Close()
	}()

	dialer, _, errBuild := BuildDialer("bind6://[::1]")
	if errBuild != nil {
		t.Fatalf("BuildDialer: %v", errBuild)
	}
	conn, errDial := dialer.(*bind6Dialer).DialContext(context.Background(), "tcp", listener.Addr().String())
	if errDial != nil {
		t.Fatalf("dial: %v", errDial)
	}
	_ = conn.Close()
	if got := <-remote; got != "::1" {
		t.Fatalf("server saw source %q, want ::1", got)
	}
}

func TestBind6DialerFallsBackForIPv4OnlyHosts(t *testing.T) {
	listener, errListen := net.Listen("tcp4", "127.0.0.1:0")
	if errListen != nil {
		t.Fatalf("listen: %v", errListen)
	}
	defer func() { _ = listener.Close() }()
	go func() {
		if conn, errAccept := listener.Accept(); errAccept == nil {
			_ = conn.Close()
		}
	}()

	dialer := &bind6Dialer{
		prefix: netip.MustParsePrefix("2001:db8:1:ff00::/56"),
		lookupIP: func(context.Context, string, string) ([]netip.Addr, error) {
			return nil, &net.DNSError{Err: "no AAAA", IsNotFound: true}
		},
	}
	_, port, _ := net.SplitHostPort(listener.Addr().String())
	for _, host := range []string{"127.0.0.1", "localhost"} {
		conn, errDial := dialer.DialContext(context.Background(), "tcp", net.JoinHostPort(host, port))
		if errDial != nil {
			t.Fatalf("dial %s: %v", host, errDial)
		}
		_ = conn.Close()
		go func() {
			if conn, errAccept := listener.Accept(); errAccept == nil {
				_ = conn.Close()
			}
		}()
	}
}
