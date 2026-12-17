package obfs

import "encoding/binary"

// The DNS carrier: on paths that cut every UDP and TCP flow after a few
// packets but let DNS through, each datagram travels as a DNS query to the
// far end's port 53, from a port of its own. The query is well formed: a
// header, one question for a random name, and an EDNS0 OPT record whose
// one option (padding) holds the datagram. Both ends send queries; neither
// answers. The datagram itself is the usual NeoObfs one, so nothing in the
// query but its shape is fixed.
//
//	header(12) | question: name(14) type(2) class(2) | OPT: 0 41 4096 0 rdlen(11) | option 12, len(4) | datagram

const (
	dnsNameLen = 14 // \x08 eight letters \x03 three letters \x00
	// DNSOverhead is what the carrier adds to each datagram.
	DNSOverhead   = 12 + dnsNameLen + 4 + 11 + 4
	dnsOptPadding = 12

	// CarrierDNS is the config value for this carrier ("" is plain UDP).
	CarrierDNS = "dns"
)

var (
	dnsTLDs  = [...]string{"com", "net", "org", "xyz", "app", "dev", "top", "biz", "pro", "icu", "dns", "one", "fun", "vip", "art", "bet"}
	dnsTypes = [...]uint16{1, 28, 65, 16} // A, AAAA, HTTPS, TXT
)

// dnsFrame writes the query around a datagram of n bytes that starts at
// b[DNSOverhead:] and returns the whole query.
func (c *codec) dnsFrame(b []byte, n int) []byte {
	var r [12]byte // id(2), name(8), tld and type(1), spare
	c.random(r[:])
	h := b[:DNSOverhead]
	h[0], h[1] = r[0], r[1]
	h[2], h[3] = 0x01, 0x00               // a standard query, recursion desired
	binary.BigEndian.PutUint16(h[4:], 1)  // one question
	binary.BigEndian.PutUint16(h[6:], 0)  // no answers
	binary.BigEndian.PutUint16(h[8:], 0)  // no authority records
	binary.BigEndian.PutUint16(h[10:], 1) // one additional: OPT
	q := h[12:]
	q[0] = 8
	for i := range 8 {
		q[1+i] = 'a' + r[2+i]%26
	}
	tld := dnsTLDs[r[10]%byte(len(dnsTLDs))]
	q[9] = 3
	copy(q[10:13], tld)
	q[13] = 0
	binary.BigEndian.PutUint16(q[14:], dnsTypes[(r[10]>>4)%byte(len(dnsTypes))])
	binary.BigEndian.PutUint16(q[16:], 1) // class IN
	o := q[18:]
	o[0] = 0                                // root name
	binary.BigEndian.PutUint16(o[1:], 41)   // OPT
	binary.BigEndian.PutUint16(o[3:], 4096) // UDP payload size
	binary.BigEndian.PutUint32(o[5:], 0)    // extended rcode, version, flags
	binary.BigEndian.PutUint16(o[9:], uint16(4+n))
	binary.BigEndian.PutUint16(o[11:], dnsOptPadding)
	binary.BigEndian.PutUint16(o[13:], uint16(n))
	return b[:DNSOverhead+n]
}

// dnsPayload returns the datagram a query carries, or false when d is not
// a query of this shape.
func dnsPayload(d []byte) ([]byte, bool) {
	if len(d) < DNSOverhead || d[2]&0x80 != 0 ||
		binary.BigEndian.Uint16(d[4:]) != 1 || binary.BigEndian.Uint16(d[10:]) != 1 {
		return nil, false
	}
	i := 12
	for labels := 0; ; labels++ {
		if i >= len(d) || labels > 8 {
			return nil, false
		}
		l := int(d[i])
		i++
		if l == 0 {
			break
		}
		if l > 63 {
			return nil, false
		}
		i += l
	}
	i += 4 // type, class
	if i+15 > len(d) || d[i] != 0 || binary.BigEndian.Uint16(d[i+1:]) != 41 {
		return nil, false
	}
	rdlen := int(binary.BigEndian.Uint16(d[i+9:]))
	i += 11
	if i+rdlen != len(d) || rdlen < 4 || int(binary.BigEndian.Uint16(d[i+2:])) != rdlen-4 {
		return nil, false
	}
	return d[i+4:], true
}
