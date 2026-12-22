package config

import "testing"

func TestMovePeer(t *testing.T) {
	s := State{Self: "ir", Tunnels: []Tunnel{
		{Name: "a", Sides: [2]Side{{Node: "ir", Endpoint: "192.0.2.1"}, {Node: "de", Endpoint: "198.51.100.2", Local: "198.51.100.2"}}},
		{Name: "v6", Sides: [2]Side{{Node: "ir", Endpoint: "2001:db8::1"}, {Node: "de", Endpoint: "2001:db8::2"}}},
		{Name: "other", Sides: [2]Side{{Node: "ir", Endpoint: "192.0.2.1"}, {Node: "nl", Endpoint: "198.51.100.2"}}},
	}}
	moved := s.MovePeer("de", "198.51.100.2", "203.0.113.7")
	if len(moved) != 1 || moved[0] != "a" {
		t.Fatalf("moved %v", moved)
	}
	if sd := s.Tunnels[0].Sides[1]; sd.Endpoint != "203.0.113.7" || sd.Local != "203.0.113.7" {
		t.Errorf("side %+v", sd)
	}
	if s.Tunnels[1].Sides[1].Endpoint != "2001:db8::2" || s.Tunnels[2].Sides[1].Endpoint != "198.51.100.2" || s.Tunnels[0].Sides[0].Endpoint != "192.0.2.1" {
		t.Errorf("moved what it shouldn't: %+v", s.Tunnels)
	}
}
