package whitelist

import (
	"strings"

	"furkvpn/internal/remote"
	"furkvpn/internal/subs"
)

// Settings → «Проксировать сервера»: which servers may be reached through a bypass server when the
// network doesn't let them through. Same rules as the Android app's ChainServers.

// ChainChoice is what the user set: Chosen is the switch, nil while they haven't touched it (then
// it stands as the API says, and goes off when the API turns it off); On and Off are their own
// choices on top of ChainDefaults: servers turned on that aren't on by themselves, and the other
// way round.
type ChainChoice struct {
	Chosen  *bool
	On, Off []string
}

// Enabled is the user's own choice; until they make one, what the API says (on unless it turns
// the feature off, which it can do for everyone without an update).
func (c ChainChoice) Enabled(config remote.WhitelistConfig) bool {
	if c.Chosen != nil {
		return *c.Chosen
	}
	return config.ChainOn()
}

// ChainCandidates are the servers that could go through a bypass, under their section headers (a
// header stays when something under it does): not the white-list servers themselves and not what
// goes over UDP, which can't be sent through another server. Empty when the subscription has
// nothing to go through.
func ChainCandidates(servers []subs.Entry, c remote.WhitelistConfig) []subs.Entry {
	selectable := make([]subs.Entry, 0, len(servers))
	for _, s := range servers {
		if s.Kind != subs.KindSeparator {
			selectable = append(selectable, s)
		}
	}
	var out []subs.Entry
	var header *subs.Entry
	for i, s := range servers {
		if s.Kind == subs.KindSeparator {
			header = &servers[i]
			continue
		}
		if overUDP(s) || len(ChainVias(s, selectable, c)) == 0 {
			continue
		}
		if header != nil {
			out = append(out, *header)
			header = nil
		}
		out = append(out, s)
	}
	return out
}

// ChainDefaults are the servers that are on unless the user says otherwise, by key in the order of
// the list: the ones the API names (chainServers), and without that list the main server of each
// country, the first with its flag in its section. The others of the country ("#2", "#3", "(МТС)")
// are other ways into the same place, and the bypass servers often don't let those through. The
// auto-selects over all the home servers (above the sections, or with the dice) would send the
// checks of dozens of servers through a bypass.
func ChainDefaults(servers []subs.Entry, c remote.WhitelistConfig) []string {
	out := []string{}
	candidates := ChainCandidates(servers, c)
	if c.ChainServers != nil {
		for _, s := range candidates {
			for _, name := range *c.ChainServers {
				if Named(s, name) {
					out = append(out, s.Key)
					break
				}
			}
		}
		return out
	}
	seen := map[string]bool{}
	section := ""
	for _, s := range candidates {
		if s.Kind == subs.KindSeparator {
			section = s.Key
			continue
		}
		if section == "" || Matches(s, c.WifiServer) {
			continue
		}
		// Without a flag there is no telling the countries apart: each is its own.
		country := s.Flag
		if country == "" {
			country = s.Title
		}
		if id := section + "|" + country; !seen[id] {
			seen[id] = true
			out = append(out, s.Key)
		}
	}
	return out
}

// ChainChosen are the servers ticked in the list of the setting: the defaults with the user's own
// choices on top, whatever the switch says.
func ChainChosen(servers []subs.Entry, c remote.WhitelistConfig, choice ChainChoice) map[string]bool {
	chosen := map[string]bool{}
	for _, key := range ChainDefaults(servers, c) {
		chosen[key] = true
	}
	for _, key := range choice.Off {
		delete(chosen, key)
	}
	for _, key := range choice.On {
		chosen[key] = true
	}
	out := map[string]bool{}
	for _, s := range ChainCandidates(servers, c) {
		if s.Kind != subs.KindSeparator && chosen[s.Key] {
			out[s.Key] = true
		}
	}
	return out
}

// ChainEnabled are the keys of the servers that go through a bypass when they don't answer by
// themselves.
func ChainEnabled(servers []subs.Entry, c remote.WhitelistConfig, choice ChainChoice) map[string]bool {
	if !choice.Enabled(c) {
		return map[string]bool{}
	}
	return ChainChosen(servers, c, choice)
}

var udpSummaries = []string{"HYSTERIA", "WIREGUARD", "MKCP", "QUIC"}

// overUDP: Hysteria, WireGuard and mKCP, by what the list shows under the server's name.
func overUDP(e subs.Entry) bool {
	summary := strings.ToUpper(e.Summary)
	for _, word := range udpSummaries {
		if strings.Contains(summary, word) {
			return true
		}
	}
	return false
}
