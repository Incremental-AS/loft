package pairing_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Incremental-AS/loft/linux/internal/gateway"
	"github.com/Incremental-AS/loft/linux/internal/pairing"
)

type memTokens struct {
	mu sync.Mutex
	t  *gateway.Token
}

func (m *memTokens) Load() (*gateway.Token, error) { m.mu.Lock(); defer m.mu.Unlock(); return m.t, nil }
func (m *memTokens) Save(t *gateway.Token) error   { m.mu.Lock(); m.t = t; m.mu.Unlock(); return nil }
func (m *memTokens) Clear()                        { m.mu.Lock(); m.t = nil; m.mu.Unlock() }

// world: the user's home gateway (pinned TLS), its real tunnel, and an attacker's tunnel; every request recorded.
type world struct {
	home, real, evil *httptest.Server
	mu               sync.Mutex
	seen             []string // "<server> <method> <path> <authorization>"
	identityPairing  *pairing.Pairing
}

func (w *world) handler(name string) http.HandlerFunc {
	return func(rw http.ResponseWriter, r *http.Request) {
		w.mu.Lock()
		w.seen = append(w.seen, name+" "+r.Method+" "+r.URL.Path+" "+r.Header.Get("Authorization"))
		ip := w.identityPairing
		w.mu.Unlock()
		switch {
		case r.URL.Path == "/healthz":
			route := "public"
			if name == "home" {
				route = "direct"
			}
			json.NewEncoder(rw).Encode(gateway.Health{OK: true, Service: "loft", Route: route})
		case r.URL.Path == "/v1/identity" && name == "home":
			out := map[string]any{"direct_spki_sha256": []string{pinOf(w.home)}}
			if ip != nil {
				out["pairing"] = ip
			}
			json.NewEncoder(rw).Encode(out)
		case r.Method == "DELETE" && r.URL.Path == "/v1/auth/device/d1":
			rw.Write([]byte(`{"ok":true}`))
		case r.URL.Path == "/v1/me":
			rw.Write([]byte(`{"nas_user":"u","device_id":"d1","device_name":"pc","route":"direct"}`))
		default:
			rw.WriteHeader(404)
			rw.Write([]byte(`{"error":"not_found"}`))
		}
	}
}

func pinOf(s *httptest.Server) string {
	return gateway.SPKIPin(s.Certificate().RawSubjectPublicKeyInfo)
}

// otherPin is a key nobody here holds (every httptest TLS server shares one certificate, so pins of other servers
// would be the home pin again).
var otherPin = base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32))

func newWorld(t *testing.T) *world {
	w := &world{}
	w.home = httptest.NewTLSServer(w.handler("home"))
	w.real = httptest.NewTLSServer(w.handler("real"))
	w.evil = httptest.NewTLSServer(w.handler("evil"))
	t.Cleanup(func() { w.home.Close(); w.real.Close(); w.evil.Close() })
	return w
}

func (w *world) stored() *pairing.Pairing {
	return &pairing.Pairing{V: 1, Name: "Home", LAN: w.home.URL, Pins: []string{pinOf(w.home)},
		Pub: w.real.URL, Mode: pairing.ModeTunnel}
}

func (w *world) requests(name string) []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	var out []string
	for _, s := range w.seen {
		if strings.HasPrefix(s, name+" ") {
			out = append(out, s)
		}
	}
	return out
}

func endpoints(p *pairing.Pairing) gateway.Endpoints {
	return gateway.Endpoints{LAN: p.LAN, Public: p.Pub, PublicMode: p.Mode, Pins: p.Pins}
}

// confirmed is what loft pair does: ask the signed-in gateway over its pinned home address.
func confirmed(t *testing.T, c *gateway.Client) *pairing.Pairing {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	id, err := c.HomeIdentity(ctx)
	if err != nil {
		return nil
	}
	p, err := pairing.FromJSON(id.Pairing)
	if err != nil {
		return nil
	}
	return p
}

// The attack: the real home address and pin, the attacker's own tunnel.
func TestALinkWithAnotherTunnelSignsOutFirstAndTheTokenNeverReachesIt(t *testing.T) {
	w := newWorld(t)
	stored := w.stored()
	w.identityPairing = stored
	tokens := &memTokens{t: &gateway.Token{Token: "nst_d1.secret", DeviceID: "d1", IssuedAt: time.Now()}}
	c := gateway.New(endpoints(stored), tokens)
	link := *stored
	link.Pub = w.evil.URL

	plan := pairing.PlanLink(stored, true, &link, confirmed(t, c))
	if plan.Kind != pairing.PlanReplace || plan.Pairing.Pub != w.evil.URL || plan.Old != stored {
		t.Fatalf("plan %+v", plan)
	}
	if got := w.requests("home"); len(got) != 1 || got[0] != "home GET /v1/identity " {
		t.Fatalf("the gateway is asked over the home address, without the token: %q", got)
	}

	// carried out as loft pair does: revoke at the old gateway, delete the token, then pair
	ctx := context.Background()
	c.Reprobe(ctx)
	if err := c.Revoke(ctx, "d1"); err != nil {
		t.Fatal(err)
	}
	tokens.Clear()
	if got := w.requests("home"); got[len(got)-1] != "home DELETE /v1/auth/device/d1 Bearer nst_d1.secret" {
		t.Fatalf("revoke at the user's own gateway: %q", got)
	}

	// the next sync away from home goes to the link's tunnel: there is no token to send
	w.home.Close()
	after := gateway.New(endpoints(plan.Pairing), tokens)
	after.Reprobe(ctx)
	if _, err := after.Me(ctx); !errors.Is(err, gateway.ErrNotSignedIn) {
		t.Fatalf("want not signed in, got %v", err)
	}
	for _, s := range w.requests("evil") {
		if strings.Contains(s, "Bearer") {
			t.Fatalf("the device token reached the link's tunnel: %q", s)
		}
	}
}

func TestTheGatewayConfirmsANewPinAndTheSignInStays(t *testing.T) {
	w := newWorld(t)
	stored := w.stored()
	rotated := *stored
	rotated.Pins = []string{stored.Pins[0], otherPin}
	gw := rotated
	gw.Name = "Home NAS"
	w.identityPairing = &gw
	c := gateway.New(endpoints(stored), &memTokens{t: &gateway.Token{Token: "nst_d1.secret", DeviceID: "d1"}})
	plan := pairing.PlanLink(stored, true, &rotated, confirmed(t, c))
	if plan.Kind != pairing.PlanKeep || plan.Pairing.Name != "Home NAS" || len(plan.Pairing.Pins) != 2 {
		t.Fatalf("plan %+v", plan)
	}
}

func TestOffHomeAnyChangeIsANewPairing(t *testing.T) {
	w := newWorld(t)
	stored := w.stored()
	w.identityPairing = stored
	link := *stored
	link.Pins = []string{stored.Pins[0], otherPin}
	w.identityPairing = &link
	w.home.Close()
	c := gateway.New(endpoints(stored), &memTokens{t: &gateway.Token{Token: "nst_d1.secret", DeviceID: "d1"}})
	if plan := pairing.PlanLink(stored, true, &link, confirmed(t, c)); plan.Kind != pairing.PlanReplace {
		t.Fatalf("plan %+v", plan)
	}
	if len(w.requests("real")) != 0 {
		t.Fatalf("never asked over the outside address: %q", w.requests("real"))
	}
}

func TestALookAlikeAtTheHomeAddressIsNotBelieved(t *testing.T) {
	w := newWorld(t)
	stored := w.stored()
	evilPub := *stored
	evilPub.Pub = w.evil.URL
	w.identityPairing = &evilPub
	wrong := *stored
	wrong.Pins = []string{otherPin} // the home address answers with a key the stored pins don't hold
	c := gateway.New(endpoints(&wrong), &memTokens{})
	if p := confirmed(t, c); p != nil {
		t.Fatalf("believed a look-alike: %+v", p)
	}
	if len(w.requests("home")) != 0 {
		t.Fatalf("a request went past a failed pin: %q", w.requests("home"))
	}
}

func TestPlanRules(t *testing.T) {
	w := newWorld(t)
	stored := w.stored()
	again := *stored
	again.Name = "Renamed by the link"
	again.Pins = []string{stored.Pins[0], stored.Pins[0]}
	if plan := pairing.PlanLink(stored, true, &again, nil); plan.Kind != pairing.PlanKeep || plan.Pairing != stored {
		t.Fatalf("the same link changes nothing: %+v", plan)
	}
	other := *stored
	other.Pub = w.evil.URL
	if plan := pairing.PlanLink(stored, false, &other, nil); plan.Kind != pairing.PlanPair {
		t.Fatalf("not signed in: %+v", plan)
	}
	if plan := pairing.PlanLink(nil, false, &other, nil); plan.Kind != pairing.PlanPair {
		t.Fatalf("not paired: %+v", plan)
	}
	if plan := pairing.PlanLink(stored, true, &other, nil); plan.Kind != pairing.PlanReplace {
		t.Fatalf("an older gateway that does not say: %+v", plan)
	}
	if _, err := pairing.FromJSON([]byte(`{"v":1,"name":"x","lan":"http://10.0.0.20","pins":["` + stored.Pins[0] + `"]}`)); err == nil {
		t.Fatal("the gateway's pairing is checked like a link")
	}
	if _, err := pairing.FromJSON(nil); err == nil {
		t.Fatal("no pairing")
	}
	if stored.Fingerprint() != stored.Pins[0] {
		t.Fatal("fingerprint")
	}
}
