package httpapi_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/dodgymike/agent-bus/internal/httpapi"
	"github.com/dodgymike/agent-bus/internal/hub"
)

// TestLivenessSubscriptionAuthorizationAndPrivacy is LIVE-7's proof: the
// authorization and privacy rule for the liveness route (LIVE-6), pinned
// before the route exists. See internal/httpapi/liveness_authz.go.
func TestLivenessSubscriptionAuthorizationAndPrivacy(t *testing.T) {
	const bus = "bus-live7"
	local := func(n string) string { return bus + "." + n }
	alpha, beta, gamma := local("alpha-1"), local("beta-1"), local("gamma-1")
	foreign := "bus-other.delta-1"

	roster := []hub.Agent{
		{AgentID: gamma, Name: "gamma"},
		{AgentID: alpha, Name: "alpha"},
		{AgentID: beta, Name: "beta"},
	}
	idsOf := func(es []httpapi.LivenessEntry) []string {
		out := make([]string, 0, len(es))
		for _, e := range es {
			out = append(out, e.AgentID)
		}
		return out
	}

	t.Run("refusals are one indistinguishable error with no data", func(t *testing.T) {
		cases := []struct {
			name   string
			bus    string
			caller string
			roster []hub.Agent
		}{
			{"unauthenticated (no principal)", bus, "", roster},
			{"caller left or was revoked (absent from roster)", bus, local("left-1"), roster},
			{"caller left and roster is empty", bus, alpha, nil},
			{"foreign caller", bus, foreign, append(append([]hub.Agent{}, roster...), hub.Agent{AgentID: foreign})},
			{"unqualified caller id (invariant 2)", bus, "alpha-1", append(append([]hub.Agent{}, roster...), hub.Agent{AgentID: "alpha-1"})},
			{"whitespace-padded caller id", bus, " " + alpha, roster},
			{"caller differs only in bus-id case", bus, "BUS-LIVE7.alpha-1", append(append([]hub.Agent{}, roster...), hub.Agent{AgentID: "BUS-LIVE7.alpha-1"})},
			{"no local bus id", "", alpha, roster},
		}
		for _, c := range cases {
			c := c
			t.Run(c.name, func(t *testing.T) {
				got, err := httpapi.LivenessView(c.bus, c.caller, c.roster, func(string) (httpapi.LivenessObservation, bool) {
					return httpapi.LivenessObservation{State: httpapi.LivenessStateAlive, Age: time.Second}, true
				})
				// Compared by identity, not errors.Is: a wrapped error could carry a reason.
				if err != httpapi.ErrLivenessRefused {
					t.Fatalf("err = %v, want exactly httpapi.ErrLivenessRefused (one value for every refusal, so the reason is not disclosed)", err)
				}
				if got != nil {
					t.Fatalf("a refused caller got %d entries; a refusal must carry no data, not even the roster size", len(got))
				}
			})
		}
	})

	t.Run("output id set equals the local roster id set exactly", func(t *testing.T) {
		got, err := httpapi.LivenessView(bus, alpha, roster, nil)
		if err != nil {
			t.Fatalf("enrolled caller refused: %v", err)
		}
		want := []string{alpha, beta, gamma}
		if g := idsOf(got); strings.Join(g, ",") != strings.Join(want, ",") {
			t.Fatalf("ids = %v, want exactly the roster %v, sorted", g, want)
		}
		// Every caller on the roster sees the same set (not a per-caller view).
		for _, c := range []string{beta, gamma} {
			g, err := httpapi.LivenessView(bus, c, roster, nil)
			if err != nil || strings.Join(idsOf(g), ",") != strings.Join(want, ",") {
				t.Fatalf("caller %s saw %v (err %v), want %v", c, idsOf(g), err, want)
			}
		}
	})

	t.Run("foreign relayed agents are absent, not refused", func(t *testing.T) {
		mixed := append(append([]hub.Agent{}, roster...),
			hub.Agent{AgentID: foreign},
			hub.Agent{AgentID: "not-qualified"},
			hub.Agent{AgentID: "BUS-LIVE7.alpha-1"},
			hub.Agent{AgentID: alpha}, // duplicate
		)
		got, err := httpapi.LivenessView(bus, alpha, mixed, nil)
		if err != nil {
			t.Fatalf("enrolled caller refused because the roster held a foreign entry: %v", err)
		}
		if g := idsOf(got); strings.Join(g, ",") != strings.Join([]string{alpha, beta, gamma}, ",") {
			t.Fatalf("ids = %v, want only local well-formed agents, each once", g)
		}
	})

	t.Run("lookup is consulted only for roster ids", func(t *testing.T) {
		var asked []string
		_, err := httpapi.LivenessView(bus, alpha, roster, func(id string) (httpapi.LivenessObservation, bool) {
			asked = append(asked, id)
			return httpapi.LivenessObservation{}, false
		})
		if err != nil {
			t.Fatal(err)
		}
		sort.Strings(asked)
		if strings.Join(asked, ",") != strings.Join([]string{alpha, beta, gamma}, ",") {
			t.Fatalf("lookup asked about %v; it must be asked only about roster ids", asked)
		}
	})

	t.Run("state and age mapping", func(t *testing.T) {
		obs := map[string]httpapi.LivenessObservation{
			alpha: {State: httpapi.LivenessStateAlive, Age: 1999 * time.Millisecond},
			beta:  {State: httpapi.LivenessStateStale, Age: 95 * time.Second},
			gamma: {State: "left", Age: 5 * time.Second}, // a reason must never reach the wire
		}
		got, err := httpapi.LivenessView(bus, alpha, roster, func(id string) (httpapi.LivenessObservation, bool) {
			o, ok := obs[id]
			return o, ok
		})
		if err != nil {
			t.Fatal(err)
		}
		byID := map[string]httpapi.LivenessEntry{}
		for _, e := range got {
			byID[e.AgentID] = e
		}
		if e := byID[alpha]; e.State != httpapi.LivenessStateAlive || e.AgeS == nil || *e.AgeS != 1 {
			t.Errorf("alpha = %+v, want alive with age_s 1 (floored)", e)
		}
		if e := byID[beta]; e.State != httpapi.LivenessStateStale || e.AgeS == nil || *e.AgeS != 95 {
			t.Errorf("beta = %+v, want stale with age_s 95", e)
		}
		if e := byID[gamma]; e.State != httpapi.LivenessStateUnknown || e.AgeS != nil {
			t.Errorf("gamma = %+v, want unknown with no age: an unrecognised state must not pass through", e)
		}

		neg, _ := httpapi.LivenessView(bus, alpha, roster[:2], func(string) (httpapi.LivenessObservation, bool) {
			return httpapi.LivenessObservation{State: httpapi.LivenessStateAlive, Age: -3 * time.Second}, true
		})
		for _, e := range neg {
			if e.AgeS == nil || *e.AgeS != 0 {
				t.Errorf("negative age produced %+v, want age_s 0", e)
			}
		}
	})

	t.Run("wire field set is exactly agent_id state age_s", func(t *testing.T) {
		typ := reflect.TypeOf(httpapi.LivenessEntry{})
		var tags []string
		for i := 0; i < typ.NumField(); i++ {
			tags = append(tags, strings.Split(typ.Field(i).Tag.Get("json"), ",")[0])
		}
		sort.Strings(tags)
		if strings.Join(tags, ",") != "age_s,agent_id,state" {
			t.Fatalf("LivenessEntry json fields = %v, want exactly [age_s agent_id state].\n"+
				"Adding a field (a reason, a name, a timestamp) is a privacy decision under LIVE-1 §D8; record it in DECISIONS.md before changing this test.", tags)
		}

		age := int64(7)
		for _, c := range []struct {
			e    httpapi.LivenessEntry
			want []string
		}{
			{httpapi.LivenessEntry{AgentID: alpha, State: httpapi.LivenessStateUnknown}, []string{"agent_id", "state"}},
			{httpapi.LivenessEntry{AgentID: alpha, State: httpapi.LivenessStateAlive, AgeS: &age}, []string{"age_s", "agent_id", "state"}},
		} {
			raw, err := json.Marshal(c.e)
			if err != nil {
				t.Fatal(err)
			}
			var m map[string]interface{}
			if err := json.Unmarshal(raw, &m); err != nil {
				t.Fatal(err)
			}
			wantKeys(t, m, c.want...)
		}
	})

	t.Run("audience and id set match GET /v1/agents on a real server", func(t *testing.T) {
		srv, _ := newMessagingServer(t)
		a := enrolAndAuthenticate(t, srv, "alpha")
		_ = enrolAndAuthenticate(t, srv, "beta")
		g := enrolAndAuthenticate(t, srv, "gamma")

		if rec := authed(t, srv, g, http.MethodPost, httpapi.RouteLeave, `{}`); rec.Code != http.StatusOK {
			t.Fatalf("gamma leave = %d, want 200; body %s", rec.Code, rec.Body.String())
		}

		rec := authed(t, srv, a, http.MethodGet, httpapi.RouteAgents, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("/v1/agents = %d, want 200; body %s", rec.Code, rec.Body.String())
		}
		var body httpapi.AgentsResponseBody
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		var rosterIDs []string
		for _, ai := range body.Agents {
			rosterIDs = append(rosterIDs, ai.AgentID)
		}
		sort.Strings(rosterIDs)
		if len(rosterIDs) != 2 {
			t.Fatalf("/v1/agents listed %v; the fixture expects alpha and beta only after gamma left", rosterIDs)
		}

		got, err := httpapi.LivenessView(msgTestBusID, a.id, srv.Hub().Agents(), nil)
		if err != nil {
			t.Fatalf("alpha refused: %v", err)
		}
		if strings.Join(idsOf(got), ",") != strings.Join(rosterIDs, ",") {
			t.Fatalf("liveness ids %v != /v1/agents ids %v for the same caller", idsOf(got), rosterIDs)
		}
		for _, e := range got {
			if e.AgentID == g.id {
				t.Fatalf("departed agent %s is enumerable through liveness", g.id)
			}
		}

		// The departed agent is outside both audiences.
		if rec := authed(t, srv, g, http.MethodGet, httpapi.RouteAgents, ""); rec.Code != http.StatusUnauthorized {
			t.Fatalf("departed agent's /v1/agents = %d, want 401", rec.Code)
		}
		if _, err := httpapi.LivenessView(msgTestBusID, g.id, srv.Hub().Agents(), nil); !errors.Is(err, httpapi.ErrLivenessRefused) {
			t.Fatalf("departed agent's liveness view err = %v, want ErrLivenessRefused", err)
		}
	})
}
