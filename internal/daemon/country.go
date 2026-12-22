package daemon

import (
	"context"
	"log"
	"time"

	"neotunnel/internal/config"
	"neotunnel/internal/geo"
)

// countryEvery is how often the daemon asks where this server's public IP
// is; a change of address asks again at the next check of it.
const countryEvery = 24 * time.Hour

// watchCountry keeps State.Country, which peers read from our Status for
// this server's flag. It doesn't touch the revision: it is no change to
// the tunnels.
func watchCountry(ctx context.Context) {
	wait, addr := 20*time.Second, ""
	var last time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		wait = time.Minute
		st, err := config.Load()
		if err != nil || (st.Address == addr && time.Since(last) < countryEvery) {
			continue
		}
		cc, err := geo.Country(ctx)
		if err != nil {
			log.Printf("country of this server: %v", err)
			wait = 30 * time.Minute
			continue
		}
		addr, last = st.Address, time.Now()
		if cc == st.Country {
			continue
		}
		if _, err := config.Update(func(s *config.State) error { s.Country = cc; return nil }); err == nil {
			log.Printf("this server's public IP is in %s", cc)
		}
	}
}
