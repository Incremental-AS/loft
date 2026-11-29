// A pairing link for a gateway this computer is signed in to (0.2.2 security update). The
// payload is unsigned and the pins are public, so a link from anyone may carry the real home address and pin with
// their own outside address. A link may therefore change a signed-in pairing only to what the gateway itself answers
// on GET /v1/identity over the pinned home route; any other difference is a new pairing, and the old connection is
// signed out (its device token revoked and deleted) before it pairs. Mirrors LoftCore's PairingLinks.swift and the
// Android core's PairingLinks.kt.

package pairing

import (
	"encoding/json"
	"errors"
	"sort"
)

// PlanKind is what a pairing link does on this computer.
type PlanKind int

const (
	// PlanPair: no sign-in to keep, pair with the link.
	PlanPair PlanKind = iota
	// PlanKeep: the link changes nothing, or only what the gateway confirmed over the pinned home route; the
	// sign-in stays.
	PlanKeep
	// PlanReplace: anything else; sign out of Old first (device token revoked and deleted), then pair.
	PlanReplace
)

// Plan is shown to the person, and carried out only after their yes.
type Plan struct {
	Kind    PlanKind
	Pairing *Pairing // what is stored afterwards
	Old     *Pairing // PlanReplace: the pairing signed out of
}

// SameRoutes: the same ways in (home address, the set of pins, outside address and its mode); the name is only shown.
func SameRoutes(a, b *Pairing) bool {
	if a == nil || b == nil || a.LAN != b.LAN || a.Pub != b.Pub || a.Mode != b.Mode {
		return false
	}
	return pinSet(a.Pins) == pinSet(b.Pins)
}

func pinSet(p []string) string {
	s := map[string]bool{}
	for _, x := range p {
		s[x] = true
	}
	out := make([]string, 0, len(s))
	for x := range s {
		out = append(out, x)
	}
	sort.Strings(out)
	b, _ := json.Marshal(out)
	return string(b)
}

// PlanLink decides. stored: the pairing now; signedIn: a device token is stored; confirmed: the gateway's own
// answer over the pinned home route (FromJSON of GET /v1/identity's pairing), nil when there is none.
func PlanLink(stored *Pairing, signedIn bool, link, confirmed *Pairing) Plan {
	switch {
	case stored == nil || !signedIn:
		return Plan{Kind: PlanPair, Pairing: link}
	case SameRoutes(stored, link):
		return Plan{Kind: PlanKeep, Pairing: stored}
	case confirmed != nil && SameRoutes(confirmed, link):
		return Plan{Kind: PlanKeep, Pairing: confirmed}
	}
	return Plan{Kind: PlanReplace, Pairing: link, Old: stored}
}

// FromJSON reads the pairing object of GET /v1/identity, checked as a link's payload is.
func FromJSON(raw []byte) (*Pairing, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, errors.New("the gateway does not say its pairing")
	}
	var p Pairing
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, errors.New("the gateway's pairing is damaged (not JSON)")
	}
	if err := p.Validate(); err != nil {
		return nil, err
	}
	return &p, nil
}

// Fingerprint is the live pin as the confirm question shows it: the form `loft-gateway pair` prints.
func (p *Pairing) Fingerprint() string {
	if len(p.Pins) == 0 {
		return ""
	}
	return p.Pins[0]
}
