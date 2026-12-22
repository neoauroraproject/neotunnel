package obfs

// CarrierFakeTCP is the config value for the FakeTCP carrier (see
// faketcp_linux.go): datagrams as the payload of TCP segments.
const CarrierFakeTCP = "faketcp"

// FakeTCPOverhead is what the FakeTCP carrier adds in front of each
// datagram: a TCP header with timestamps (32) and a length (2).
const FakeTCPOverhead = fakeHdr + 2
