package connections

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"syscall"

	"analytic_mcp/internal/config"
)

// Guard decides which network destinations customer connections may reach (SSRF defence).
//
// It is applied twice: CheckHost gives an early, friendly error when a connection is
// registered, and Control runs inside the dialer on the exact IP being connected to,
// so DNS changes after registration (rebinding) cannot reach a blocked address.
type Guard struct {
	allowPrivate  bool
	allowLoopback bool
	resolver      *net.Resolver
}

// NewGuard builds a Guard from the configured network policy.
func NewGuard(p config.NetworkPolicy) *Guard {
	return &Guard{
		allowPrivate:  p.AllowPrivateNetworks,
		allowLoopback: p.AllowLoopback,
		resolver:      net.DefaultResolver,
	}
}

var (
	// Cloud metadata services that sit inside otherwise-private ranges.
	metadataAddrs = []netip.Addr{
		netip.MustParseAddr("fd00:ec2::254"),   // AWS IMDS over IPv6
		netip.MustParseAddr("100.100.100.200"), // Alibaba Cloud metadata
	}
	thisNetwork = netip.MustParsePrefix("0.0.0.0/8")
	broadcast   = netip.MustParseAddr("255.255.255.255")
	cgnat       = netip.MustParsePrefix("100.64.0.0/10")
	siteLocal   = netip.MustParsePrefix("fec0::/10")
	nat64       = netip.MustParsePrefix("64:ff9b::/96")
	sixToFour   = netip.MustParsePrefix("2002::/16")
)

// CheckIP returns ErrBlockedDestination if ip may not be contacted.
func (g *Guard) CheckIP(ip netip.Addr) error {
	ip = ip.Unmap()

	// IPv6 forms that embed an IPv4 address are judged by the embedded address too.
	if embedded, ok := embeddedIPv4(ip); ok {
		if err := g.CheckIP(embedded); err != nil {
			return err
		}
	}

	switch {
	case !ip.IsValid(),
		ip.IsUnspecified(),
		thisNetwork.Contains(ip),
		ip == broadcast,
		ip.IsLinkLocalUnicast(), // 169.254.0.0/16 (incl. 169.254.169.254), fe80::/10
		ip.IsLinkLocalMulticast(),
		ip.IsInterfaceLocalMulticast(),
		ip.IsMulticast():
		return ErrBlockedDestination
	}
	for _, m := range metadataAddrs {
		if ip == m {
			return ErrBlockedDestination
		}
	}
	if ip.IsLoopback() && !g.allowLoopback {
		return ErrBlockedDestination
	}
	if (ip.IsPrivate() || cgnat.Contains(ip) || siteLocal.Contains(ip)) && !g.allowPrivate {
		return ErrBlockedDestination
	}
	return nil
}

// CheckHost resolves host and rejects it if any of its addresses is blocked, so a
// name cannot mix an allowed and a blocked record.
func (g *Guard) CheckHost(ctx context.Context, host string) error {
	addrs, err := g.resolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return fmt.Errorf("%w: could not resolve host", ErrUnreachable)
	}
	if len(addrs) == 0 {
		return fmt.Errorf("%w: host has no addresses", ErrUnreachable)
	}
	for _, a := range addrs {
		if err := g.CheckIP(a); err != nil {
			return err
		}
	}
	return nil
}

// Control is a net.Dialer Control hook. It sees the resolved address of every
// connection attempt and aborts the dial if the address is blocked. Non-TCP
// addresses (such as unix sockets) fail to parse and are therefore blocked.
func (g *Guard) Control(_ string, address string, _ syscall.RawConn) error {
	ap, err := netip.ParseAddrPort(address)
	if err != nil {
		return ErrBlockedDestination
	}
	return g.CheckIP(ap.Addr())
}

func embeddedIPv4(ip netip.Addr) (netip.Addr, bool) {
	if !ip.Is6() {
		return netip.Addr{}, false
	}
	b := ip.As16()
	switch {
	case nat64.Contains(ip):
		return netip.AddrFrom4([4]byte(b[12:16])), true
	case sixToFour.Contains(ip):
		return netip.AddrFrom4([4]byte(b[2:6])), true
	}
	return netip.Addr{}, false
}
