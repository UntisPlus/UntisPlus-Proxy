package access

import (
	"net/netip"
	"testing"
)

func TestIPAllowlist(t *testing.T) {
	list, err := ParseIPAllowlist("192.0.2.4, 198.51.100.78/24 2001:db8::10-2001:db8::20 ::ffff:203.0.113.0/120")
	if err != nil {
		t.Fatal(err)
	}
	for _, address := range []string{"192.0.2.4", "::ffff:192.0.2.4", "198.51.100.255", "2001:db8::10", "2001:db8::20", "203.0.113.42"} {
		if !list.Allows(netip.MustParseAddr(address)) {
			t.Errorf("%s was blocked", address)
		}
	}
	for _, address := range []string{"192.0.2.5", "198.51.101.1", "2001:db8::9", "2001:db8::21"} {
		if list.Allows(netip.MustParseAddr(address)) {
			t.Errorf("%s was allowed", address)
		}
	}
	for _, raw := range []string{"", "all,192.0.2.4", "192.0.2.1/99", "localhost", "2001:db8::20-2001:db8::10", "192.0.2.1-::1"} {
		if _, err := ParseIPAllowlist(raw); err == nil {
			t.Errorf("accepted %q", raw)
		}
	}
}
