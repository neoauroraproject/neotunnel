// Package agent is the control channel between a master and its peers:
// HTTPS with both sides pinning each other's Ed25519 key.
package agent

import (
	"neotunnel/internal/config"
	"neotunnel/internal/engine"
	"neotunnel/internal/instance"
	"neotunnel/internal/neoexit"
	"neotunnel/internal/traffic"
)

// DefaultPort is the agent port of nodes from before each had its own
// (7710 for the default instance).
var DefaultPort = instance.Current().LegacyAgentPort

type RegisterRequest struct {
	Token     string `json:"token"`
	Name      string `json:"name"`
	Version   string `json:"version"`
	Arch      string `json:"arch"`
	AgentPort int    `json:"agent_port"`
	Revision  uint64 `json:"revision"` // configuration the peer already runs
	// What the peer's version can do, as its Status says (older versions
	// leave these out): known from pairing on, not a minute later.
	ObfsAES       bool `json:"obfs_aes,omitempty"`
	ObfsCarrier   bool `json:"obfs_carrier,omitempty"`
	StreamTunnels bool `json:"stream_tunnels,omitempty"`
	// Country is where the peer's public IP is (see package geo).
	Country        string `json:"country,omitempty"`
	StreamTests    bool   `json:"stream_tests,omitempty"`
	StreamFallback bool   `json:"stream_fallback,omitempty"`
	SmartTunnels   bool   `json:"smart_tunnels,omitempty"`
	ObfsFakeTCP    bool   `json:"obfs_faketcp,omitempty"`
}

type ApplyRequest struct {
	Revision uint64           `json:"revision"`
	Tunnels  []config.Tunnel  `json:"tunnels"`
	Forwards []config.Forward `json:"forwards"`
	// Smart are the smart tunnels the peer is in (older masters leave
	// it out).
	Smart []config.Smart `json:"smart,omitempty"`
	// Hold is set while the change is a safe one waiting for confirmation:
	// unless the master confirms it (SafeConfirm) within HoldSeconds, the
	// peer puts back what it ran before. Older peers ignore it.
	Hold        string `json:"hold,omitempty"`
	HoldSeconds int    `json:"hold_s,omitempty"`
	// Master is the master's agent as "ip:port", for when its public IP
	// changed: the peer trusts that address in its firewall and registers
	// there. Older peers ignore it.
	Master string `json:"master,omitempty"`
}

// SafeConfirmRequest keeps the safe change ID on the peer.
type SafeConfirmRequest struct {
	ID string `json:"id"`
}

type ApplyResponse struct {
	Revision uint64   `json:"revision"`
	Errors   []string `json:"errors,omitempty"`
	// What the asking master must leave to others (see Status).
	Busy      []string `json:"busy_nets,omitempty"`
	BusyPorts []string `json:"busy_ports,omitempty"`
}

type TunnelStatus struct {
	Name    string `json:"name"`
	Iface   string `json:"iface"`
	Kind    string `json:"kind"`
	Up      bool   `json:"up"`
	MTU     int    `json:"mtu"`
	RxBytes uint64 `json:"rx_bytes"`
	TxBytes uint64 `json:"tx_bytes"`
	Error   string `json:"error,omitempty"`

	master, keyName string // whose tunnel, and its name there
}

type Status struct {
	Name     string `json:"name"`
	Address6 string `json:"address6,omitempty"`
	// AESNI: the CPU has AES instructions (nil from peers too old to say).
	AESNI *bool `json:"aes_ni,omitempty"`
	// ObfsAES: this version can run NeoObfs on AES-128-GCM.
	ObfsAES bool `json:"obfs_aes,omitempty"`
	// ObfsCarrier: this version runs NeoObfs as DNS queries and rebuilds
	// lost packets from FEC parities.
	ObfsCarrier bool `json:"obfs_carrier,omitempty"`
	// Country is where this server's public IP is, as it sees it.
	Country string `json:"country,omitempty"`
	// StreamTunnels: this version runs connection tunnels and relay ports.
	StreamTunnels bool `json:"stream_tunnels,omitempty"`
	// StreamTests: this version takes speed tests over connection tunnels
	// and runs temporary ones for the checks and comparisons.
	StreamTests bool `json:"stream_tests,omitempty"`
	// StreamFallback: this version relays nat, transparent and proxy
	// forwards over a connection tunnel they moved to as their backup.
	StreamFallback bool `json:"stream_fallback,omitempty"`
	// SmartTunnels: this version runs smart tunnels (config.Smart).
	SmartTunnels bool `json:"smart_tunnels,omitempty"`
	// ObfsFakeTCP: this version runs NeoObfs inside TCP segments.
	ObfsFakeTCP bool `json:"obfs_faketcp,omitempty"`
	// RolledBack is the last version an upgrade went back from, because
	// it didn't answer its main server in time (see package upgrade).
	RolledBack string `json:"rolled_back,omitempty"`
	Version    string `json:"version"`
	Arch       string `json:"arch"`
	Revision   uint64 `json:"revision"`
	Uptime     int64  `json:"uptime_s"`
	// AgentPort is where this node's agent listens (older nodes: 7710, and
	// they don't say); the master dials it from then on.
	AgentPort int            `json:"agent_port,omitempty"`
	Tunnels   []TunnelStatus `json:"tunnels"`
	// Busy4 and BusyPorts are the inner subnets and ports ("udp/51820")
	// this node uses for tunnels other than the asking master's (its own,
	// or another master's): that master gives its tunnels others.
	Busy      []string `json:"busy_nets,omitempty"`
	BusyPorts []string `json:"busy_ports,omitempty"`
	// NeoExit is the NeoExit program on this node, if it runs there.
	NeoExit *neoexit.Status `json:"neoexit,omitempty"`
	// Dropped are the asking master's tunnels (its names) removed on this
	// node by hand; they stay off until it restores or deletes them.
	Dropped []string `json:"dropped,omitempty"`
	// Leave: this version forgets a master that asks it to (/v1/leave)
	// and takes back tunnels removed by hand (/v1/restore).
	Leave bool `json:"leave,omitempty"`
	// NeoExitState is NeoExit here: none, installed or running ("" from
	// versions that can't install and manage it for their master).
	NeoExitState string `json:"neoexit_state,omitempty"`
}

// NeoExitCall is a request the master passes to NeoExit on the node.
type NeoExitCall struct {
	Method string `json:"method"`
	Path   string `json:"path"`
	Body   []byte `json:"body,omitempty"`
}

// NeoExitReply is NeoExit's answer to a NeoExitCall.
type NeoExitReply struct {
	Status int    `json:"status"`
	Body   []byte `json:"body,omitempty"`
}

// NeoExitFetch has the node download a NeoExit release into its cache,
// for itself or (Arch) for another server that can't reach GitHub.
type NeoExitFetch struct {
	Version string `json:"version"` // "latest" or vX.Y.Z
	Arch    string `json:"arch,omitempty"`
}

// NeoExitFetched is the release the node now has in its cache.
type NeoExitFetched struct {
	Version string `json:"version"`
}

// LeaveResponse is what a node dropped when its master let it go.
type LeaveResponse struct {
	Tunnels int `json:"tunnels"`
}

// RestoreRequest names the master's tunnels removed by hand on the node
// that may run again (none = all).
// PeerAddressRequest is a peer telling its master its public IP changed.
type PeerAddressRequest struct {
	Address string `json:"address"`
}

type RestoreRequest struct {
	Names []string `json:"names,omitempty"`
}

type ProbeRequest struct {
	Token   string `json:"token"`
	Seconds int    `json:"seconds"`
}

type BenchUpRequest struct {
	Self    string          `json:"self"`
	Tunnels []config.Tunnel `json:"tunnels"`
	TTL     int             `json:"ttl_s"`
}

type BenchUpResponse struct {
	Specs []engine.LinkSpec `json:"specs"`
	// Streams are the connection tunnels started (versions before
	// connection tunnel tests leave them out and start none).
	Streams []string `json:"streams,omitempty"`
}

type BenchDownRequest struct {
	Names []string `json:"names"`
}

// ExcludeRequest moves a speed test's bytes out of a tunnel's traffic
// totals on the peer.
type ExcludeRequest struct {
	Tunnel string       `json:"tunnel"`
	Bytes  traffic.Pair `json:"bytes"`
}

// MTRRequest asks a peer to trace the path to Target (see package mtr).
type MTRRequest struct {
	Target string `json:"target"`
	Rounds int    `json:"rounds"`
}

// RestartRequest names the tunnels a peer takes down and up again.
type RestartRequest struct {
	Tunnels []string `json:"tunnels"`
}
