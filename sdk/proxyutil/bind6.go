package proxyutil

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Bind6Scheme is the pseudo proxy scheme that keeps the connection direct but binds its source
// address inside a routed IPv6 prefix:
//
//	bind6://[2001:db8:1:ff00::]/56             every credential gets its own address in the prefix
//	bind6://[2001:db8:1:ff00::]/56?percent=10  only 10% of the credentials (by ID) do, the rest inherit
//	bind6://[2001:db8:1:ff00::1234]            one fixed source address
//
// The host must route the whole prefix to itself (ip -6 route add local <prefix> dev lo) and the
// process must share the host's IPv6 stack.
const Bind6Scheme = "bind6"

const bind6DialTimeout = 30 * time.Second

type bind6Setting struct {
	prefix  netip.Prefix
	percent int
}

// IsBind6 reports whether raw is a bind6 source-address setting.
func IsBind6(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	return len(trimmed) > len(Bind6Scheme)+3 && strings.EqualFold(trimmed[:len(Bind6Scheme)+3], Bind6Scheme+"://")
}

func parseBind6(parsedURL *url.URL) (bind6Setting, error) {
	setting := bind6Setting{percent: 100}
	addr, errAddr := netip.ParseAddr(parsedURL.Hostname())
	if errAddr != nil || !addr.Is6() || addr.Is4In6() {
		return setting, fmt.Errorf("bind6 needs an IPv6 address")
	}
	if parsedURL.Port() != "" || parsedURL.User != nil {
		return setting, fmt.Errorf("bind6 takes no port or credentials")
	}
	bits := 128
	if path := strings.Trim(parsedURL.Path, "/"); path != "" {
		parsedBits, errBits := strconv.Atoi(path)
		if errBits != nil || parsedBits < 1 || parsedBits > 128 {
			return setting, fmt.Errorf("bind6 prefix length must be 1-128")
		}
		bits = parsedBits
	}
	setting.prefix = netip.PrefixFrom(addr.WithZone(""), bits)
	if bits < 128 {
		setting.prefix = setting.prefix.Masked()
	}
	if rawPercent := parsedURL.Query().Get("percent"); rawPercent != "" {
		percent, errPercent := strconv.Atoi(rawPercent)
		if errPercent != nil || percent < 0 || percent > 100 {
			return setting, fmt.Errorf("bind6 percent must be 0-100")
		}
		setting.percent = percent
	}
	return setting, nil
}

// ExpandBind6 turns a bind6 prefix setting into the fixed source address of one credential, so
// the credential always leaves from the same address. It returns "" when the credential falls
// outside the setting's percent, and raw unchanged when raw is not a bind6 prefix or stickyKey
// is empty (the dialer then picks a random address in the prefix for every connection).
func ExpandBind6(raw, stickyKey string) string {
	if stickyKey == "" || !IsBind6(raw) {
		return raw
	}
	parsedURL, errParse := url.Parse(strings.TrimSpace(raw))
	if errParse != nil {
		return raw
	}
	setting, errSetting := parseBind6(parsedURL)
	if errSetting != nil {
		return raw
	}
	if setting.percent < 100 {
		sum := sha256.Sum256([]byte("bind6-percent:" + stickyKey))
		if int(binary.BigEndian.Uint32(sum[:4])%100) >= setting.percent {
			return ""
		}
	}
	if setting.prefix.Bits() == 128 {
		return bind6URL(setting.prefix.Addr())
	}
	sum := sha256.Sum256([]byte("bind6-address:" + stickyKey))
	return bind6URL(bind6Address(setting.prefix, sum[:16]))
}

func bind6URL(addr netip.Addr) string {
	return Bind6Scheme + "://[" + addr.String() + "]"
}

// bind6Address fills the host bits of prefix from fill, which must hold 16 bytes.
func bind6Address(prefix netip.Prefix, fill []byte) netip.Addr {
	out := prefix.Addr().As16()
	bits := prefix.Bits()
	for i := range out {
		switch {
		case bits >= (i+1)*8:
		case bits <= i*8:
			out[i] = fill[i]
		default:
			mask := byte(0xff) >> (bits - i*8)
			out[i] = out[i]&^mask | fill[i]&mask
		}
	}
	return netip.AddrFrom16(out)
}

// bind6Dialer dials directly from a source address inside its prefix. Destinations without an
// IPv6 address are dialed without a source binding, so IPv4-only hosts keep working.
type bind6Dialer struct {
	prefix   netip.Prefix
	lookupIP func(ctx context.Context, network, host string) ([]netip.Addr, error)
}

func newBind6Dialer(parsedURL *url.URL) (*bind6Dialer, error) {
	setting, errSetting := parseBind6(parsedURL)
	if errSetting != nil {
		return nil, errSetting
	}
	return &bind6Dialer{prefix: setting.prefix, lookupIP: net.DefaultResolver.LookupNetIP}, nil
}

func (d *bind6Dialer) source() (netip.Addr, error) {
	if d.prefix.Bits() == 128 {
		return d.prefix.Addr(), nil
	}
	var fill [16]byte
	if _, errRand := rand.Read(fill[:]); errRand != nil {
		return netip.Addr{}, fmt.Errorf("bind6: pick source address: %w", errRand)
	}
	return bind6Address(d.prefix, fill[:]), nil
}

// Dial implements proxy.Dialer.
func (d *bind6Dialer) Dial(network, addr string) (net.Conn, error) {
	return d.DialContext(context.Background(), network, addr)
}

// DialContext implements proxy.ContextDialer.
func (d *bind6Dialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	plain := &net.Dialer{Timeout: bind6DialTimeout, KeepAlive: 30 * time.Second}
	host, port, errSplit := net.SplitHostPort(addr)
	if errSplit != nil || !strings.HasPrefix(network, "tcp") || network == "tcp4" {
		return plain.DialContext(ctx, network, addr)
	}
	var targets []netip.Addr
	if literal, errLiteral := netip.ParseAddr(host); errLiteral == nil {
		if literal.Is6() && !literal.Is4In6() {
			targets = []netip.Addr{literal}
		}
	} else if resolved, errLookup := d.lookupIP(ctx, "ip6", host); errLookup == nil {
		targets = resolved
	}
	if len(targets) == 0 {
		return plain.DialContext(ctx, network, addr)
	}
	source, errSource := d.source()
	if errSource != nil {
		return nil, errSource
	}
	bound := &net.Dialer{
		Timeout:   bind6DialTimeout,
		KeepAlive: 30 * time.Second,
		LocalAddr: &net.TCPAddr{IP: source.AsSlice()},
		Control:   bind6Control,
	}
	var errLast error
	for _, target := range targets {
		conn, errDial := bound.DialContext(ctx, "tcp6", net.JoinHostPort(target.String(), port))
		if errDial == nil {
			return conn, nil
		}
		errLast = errDial
		if ctx.Err() != nil {
			break
		}
	}
	return nil, fmt.Errorf("bind6: dial from %s: %w", source, errLast)
}
