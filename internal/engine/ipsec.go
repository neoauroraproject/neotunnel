package engine

import (
	"encoding/binary"
	"fmt"

	"neotunnel/internal/config"
	"neotunnel/internal/forward"
	"neotunnel/internal/instance"
)

// IPsec for kernel tunnels works like MikroTik's ipsec-secret: the tunnel's
// own outer packets (and nothing else) are protected with ESP in transport
// mode. Keys and SPIs are derived from the tunnel secret per direction, so
// there is no key exchange to fail or to block.

// spiBase marks the SPIs NeoTunnel installs.
// (0x4e000000 for the default instance; a named one has its own.)
var spiBase = instance.Current().SPIBase

// espSA is one direction of a tunnel's ESP: from side `from` to the other.
type espSA struct {
	SPI  uint32
	Key  []byte
	Algo string
}

func espFor(s LinkSpec, from int) (espSA, error) {
	c, err := config.LookupCipher(s.Encrypt)
	if err != nil {
		return espSA{}, err
	}
	b, err := config.DeriveKey(s.Secret, s.keyName(), fmt.Sprintf("esp %s %d>%d", c.Name, from, 1-from), 4+c.KeyLen)
	if err != nil {
		return espSA{}, err
	}
	spi := spiBase | binary.BigEndian.Uint32(b[:4])&0x00ffffff
	if spi == spiBase {
		spi++
	}
	return espSA{SPI: spi, Key: b[4:], Algo: c.Algo}, nil
}

// outerProto returns the IP protocol and UDP destination port that a
// tunnel's packets leave this node with.
func outerProto(s LinkSpec) (proto int, port uint16) {
	ki, _ := config.LookupKind(s.Kind)
	if s.Kind == config.KindObfs && s.Carrier == config.CarrierFakeTCP {
		return 6, s.Port
	}
	if s.FOU || ki.UDP || (ki.PortEncap && s.Port != 0) {
		return 17, s.Port
	}
	return ki.OuterProto(s.Remote.Is6()), 0
}

// carriers lists the outer packets of the kernel tunnels, once per far end,
// protocol and port; IPsec's ESP as well for encrypted ones.
func carriers(specs []LinkSpec) []forward.Protect {
	var out []forward.Protect
	seen := map[forward.Protect]bool{}
	add := func(p forward.Protect) {
		if p.Remote.IsValid() && !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	for _, s := range specs {
		p, port := outerProto(s)
		if p == 17 && port == 0 {
			port = map[config.Kind]uint16{config.KindVXLAN: 4789, config.KindGENEVE: 6081}[s.Kind]
		}
		if p == 0 || p == 17 && port == 0 {
			continue // all of the far end's UDP is not ours to skip
		}
		add(forward.Protect{Remote: s.Remote, Proto: p, Port: port, FakeTCP: p == 6 && port != 0})
		if s.Encrypt != "" {
			add(forward.Protect{Remote: s.Remote, Proto: 50})
		}
	}
	return out
}

// protects lists the nftables matches that drop unencrypted packets of
// encrypted tunnels.
func protects(specs []LinkSpec) []forward.Protect {
	var out []forward.Protect
	for _, s := range specs {
		if s.Encrypt == "" || s.Lane > 0 {
			continue
		}
		p, port := outerProto(s)
		out = append(out, forward.Protect{Remote: s.Remote, Proto: p, Port: port})
	}
	return out
}
