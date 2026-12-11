package connections

import (
	"context"
	"errors"
	"net/netip"
	"testing"

	"analytic_mcp/internal/config"
)

func TestGuardCheckIP(t *testing.T) {
	strict := NewGuard(config.NetworkPolicy{})
	dev := NewGuard(config.NetworkPolicy{AllowPrivateNetworks: true, AllowLoopback: true})

	cases := []struct {
		ip           string
		strictAllows bool
		devAllows    bool
	}{
		// Public addresses are always allowed.
		{"8.8.8.8", true, true},
		{"2606:4700:4700::1111", true, true},

		// Loopback and private ranges only with the dev flags.
		{"127.0.0.1", false, true},
		{"127.10.0.5", false, true},
		{"::1", false, true},
		{"::ffff:127.0.0.1", false, true}, // IPv4-mapped loopback
		{"10.0.0.5", false, true},
		{"172.16.3.4", false, true},
		{"192.168.1.10", false, true},
		{"100.64.0.1", false, true}, // CGNAT
		{"fd12:3456::1", false, true},

		// Always blocked, even in dev.
		{"169.254.169.254", false, false}, // AWS/GCP/Azure metadata
		{"::ffff:169.254.169.254", false, false},
		{"64:ff9b::a9fe:a9fe", false, false}, // NAT64 form of 169.254.169.254
		{"2002:a9fe:a9fe::1", false, false},  // 6to4 form of 169.254.169.254
		{"fd00:ec2::254", false, false},      // AWS IMDS IPv6
		{"100.100.100.200", false, false},    // Alibaba metadata
		{"fe80::1", false, false},            // link-local
		{"0.0.0.0", false, false},
		{"0.1.2.3", false, false},
		{"::", false, false},
		{"224.0.0.1", false, false},
		{"ff02::1", false, false},
		{"255.255.255.255", false, false},
		{"64:ff9b::7f00:1", false, true}, // NAT64 form of loopback follows the loopback rule
	}
	for _, tc := range cases {
		t.Run(tc.ip, func(t *testing.T) {
			ip := netip.MustParseAddr(tc.ip)
			if got := strict.CheckIP(ip) == nil; got != tc.strictAllows {
				t.Errorf("strict allows = %v, want %v", got, tc.strictAllows)
			}
			if got := dev.CheckIP(ip) == nil; got != tc.devAllows {
				t.Errorf("dev allows = %v, want %v", got, tc.devAllows)
			}
		})
	}
}

func TestGuardControlBlocksNonTCPAndBlockedAddresses(t *testing.T) {
	g := NewGuard(config.NetworkPolicy{AllowLoopback: true})
	for addr, wantAllowed := range map[string]bool{
		"127.0.0.1:5432":      true,
		"[::1]:5432":          true,
		"169.254.169.254:80":  false,
		"/var/run/postgresql": false, // unix socket path
		"not an address":      false,
	} {
		err := g.Control("tcp", addr, nil)
		if (err == nil) != wantAllowed {
			t.Errorf("Control(%q) error = %v, want allowed=%v", addr, err, wantAllowed)
		}
		if err != nil && !errors.Is(err, ErrBlockedDestination) {
			t.Errorf("Control(%q) error = %v, want ErrBlockedDestination", addr, err)
		}
	}
}

func TestGuardCheckHostLiteralIPs(t *testing.T) {
	g := NewGuard(config.NetworkPolicy{})
	if err := g.CheckHost(context.Background(), "169.254.169.254"); !errors.Is(err, ErrBlockedDestination) {
		t.Errorf("CheckHost(metadata) = %v, want ErrBlockedDestination", err)
	}
	if err := g.CheckHost(context.Background(), "127.0.0.1"); !errors.Is(err, ErrBlockedDestination) {
		t.Errorf("CheckHost(loopback) = %v, want ErrBlockedDestination", err)
	}
	if err := g.CheckHost(context.Background(), "localhost"); !errors.Is(err, ErrBlockedDestination) {
		t.Errorf("CheckHost(localhost) = %v, want ErrBlockedDestination", err)
	}
	if err := g.CheckHost(context.Background(), "1.1.1.1"); err != nil {
		t.Errorf("CheckHost(public) = %v, want nil", err)
	}
}
