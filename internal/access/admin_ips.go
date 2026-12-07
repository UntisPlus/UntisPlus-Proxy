package access

import (
	"fmt"
	"net/netip"
	"strings"
	"unicode"
)

type IPAllowlist struct {
	all      bool
	prefixes []netip.Prefix
	ranges   []ipRange
	text     string
}

type ipRange struct{ first, last netip.Addr }

// ParseIPAllowlist accepts exact addresses, CIDRs, and inclusive address
// ranges. "all" is only valid on its own so a typo cannot widen a list.
func ParseIPAllowlist(raw string) (IPAllowlist, error) {
	raw = strings.TrimSpace(raw)
	if strings.EqualFold(raw, "all") {
		return IPAllowlist{all: true, text: "all"}, nil
	}
	parts := strings.FieldsFunc(raw, func(r rune) bool { return r == ',' || unicode.IsSpace(r) })
	if len(parts) == 0 {
		return IPAllowlist{}, fmt.Errorf("enter at least one address or use all")
	}
	var list IPAllowlist
	for i, part := range parts {
		if first, last, ok := strings.Cut(part, "-"); ok {
			lo, firstErr := netip.ParseAddr(first)
			hi, lastErr := netip.ParseAddr(last)
			lo, hi = lo.Unmap(), hi.Unmap()
			if firstErr != nil || lastErr != nil || lo.Zone() != "" || hi.Zone() != "" ||
				lo.BitLen() != hi.BitLen() || lo.Compare(hi) > 0 {
				return IPAllowlist{}, fmt.Errorf("invalid IP range %q", part)
			}
			list.ranges = append(list.ranges, ipRange{lo, hi})
			parts[i] = lo.String() + "-" + hi.String()
		} else if strings.Contains(part, "/") {
			prefix, err := netip.ParsePrefix(part)
			if err != nil {
				return IPAllowlist{}, fmt.Errorf("invalid CIDR %q", part)
			}
			if prefix.Addr().Is4In6() && prefix.Bits() >= 96 {
				prefix = netip.PrefixFrom(prefix.Addr().Unmap(), prefix.Bits()-96)
			}
			prefix = prefix.Masked()
			list.prefixes = append(list.prefixes, prefix)
			parts[i] = prefix.String()
		} else {
			ip, err := netip.ParseAddr(part)
			if err != nil || ip.Zone() != "" {
				return IPAllowlist{}, fmt.Errorf("invalid IP address %q", part)
			}
			ip = ip.Unmap()
			list.prefixes = append(list.prefixes, netip.PrefixFrom(ip, ip.BitLen()))
			parts[i] = ip.String()
		}
	}
	list.text = strings.Join(parts, ",")
	return list, nil
}

func (l IPAllowlist) String() string { return l.text }

func (l IPAllowlist) Allows(ip netip.Addr) bool {
	if l.all {
		return true
	}
	if !ip.IsValid() {
		return false
	}
	ip = ip.Unmap()
	for _, prefix := range l.prefixes {
		if prefix.Contains(ip) {
			return true
		}
	}
	for _, r := range l.ranges {
		if ip.BitLen() == r.first.BitLen() && r.first.Compare(ip) <= 0 && ip.Compare(r.last) <= 0 {
			return true
		}
	}
	return false
}
