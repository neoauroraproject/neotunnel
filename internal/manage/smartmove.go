package manage

import (
	"fmt"
	"slices"

	"neotunnel/internal/config"
)

// ForwardRef names one of this server's forwards. Proto may be empty when
// only one forward has the tunnel and ports.
type ForwardRef struct {
	Tunnel string `json:"tunnel"`
	Ports  string `json:"ports"`
	Proto  string `json:"proto,omitempty"`
}

// forwardAt is the index in s.Forwards of the forward r names, or -1.
func forwardAt(s *config.State, r ForwardRef) int {
	return slices.IndexFunc(s.Forwards, func(f config.Forward) bool {
		return f.Node == s.Self && !f.Fetch && f.Tunnel == r.Tunnel && f.Ports == r.Ports && (r.Proto == "" || f.Proto == r.Proto)
	})
}

// SmartMovable reports why forward f can't move to smart tunnel g as it
// is (nil = it can). Its backups don't count: the group has its reserves.
func SmartMovable(s *config.State, g config.Smart, f config.Forward) error {
	far := ""
	if t, ok := s.Tunnel(f.Tunnel); ok {
		far = farOf(s, *t)
	} else if o, ok := s.SmartGroup(f.Tunnel); ok {
		far = o.Nodes[1]
	}
	switch {
	case f.Tunnel == g.Name:
		return fmt.Errorf("port %s is already on %s", f.Ports, g.Name)
	case far != g.Nodes[1]:
		return fmt.Errorf("port %s goes to %s, not to %s", f.Ports, far, g.Nodes[1])
	}
	r := ForwardRequest{Tunnel: g.Name, Ports: f.Ports, Proto: f.Proto, To: f.To, Mode: f.ModeOf(), ProxyVersion: f.ProxyVersion, Public: f.Public}
	if err := checkSmartForward(s, &r, g); err != nil {
		return fmt.Errorf("port %s: %w", f.Ports, err)
	}
	return nil
}

// smartMoves finds the forwards refs name and checks each can move to g.
func smartMoves(s *config.State, g config.Smart, refs []ForwardRef) ([]int, error) {
	var out []int
	for _, r := range refs {
		i := forwardAt(s, r)
		if i < 0 {
			return nil, fmt.Errorf("no forward of %s on %s", r.Ports, r.Tunnel)
		}
		if slices.Contains(out, i) {
			continue
		}
		if err := SmartMovable(s, g, s.Forwards[i]); err != nil {
			return nil, err
		}
		out = append(out, i)
	}
	return out, nil
}

// moveForwards puts the forwards refs name on g, all or none. Everything
// else about them stays: ports, target, mode, their sale and their traffic,
// which is counted by port.
func moveForwards(s *config.State, g config.Smart, refs []ForwardRef) error {
	at, err := smartMoves(s, g, refs)
	if err != nil {
		return err
	}
	for _, i := range at {
		f := &s.Forwards[i]
		f.Tunnel, f.Best = g.Name, false
		f.SetBackups(nil)
	}
	return nil
}

// SmartTakeForwards moves forwards of other tunnels to the same server onto
// the smart tunnel named name, in one change.
func SmartTakeForwards(name string, refs []ForwardRef) (Change, error) {
	if len(refs) == 0 {
		return Change{}, fmt.Errorf("choose at least one port to move")
	}
	st, err := Node()
	if err != nil {
		return Change{}, err
	}
	g, ok := st.SmartGroup(name)
	if !ok {
		if st.IsSmart(name) {
			return Change{}, fmt.Errorf("smart tunnel %q is managed by its main server; change it there", name)
		}
		return Change{}, fmt.Errorf("unknown smart tunnel %q", name)
	}
	// The far end drops what it kept for them on their old tunnels.
	_, ch, err := Commit([]string{g.Nodes[1]}, func(s *config.State) error {
		g, ok := s.SmartGroup(name)
		if !ok {
			return fmt.Errorf("unknown smart tunnel %q", name)
		}
		return moveForwards(s, *g, refs)
	})
	if err == nil {
		afterForward(&ch)
	}
	return ch, err
}
