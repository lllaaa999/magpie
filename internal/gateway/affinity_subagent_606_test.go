package gateway

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/yetone/magpie/internal/provider"
	"github.com/yetone/magpie/internal/routes"
)

// #606 / #5655 follow-up: a Claude Code session whose lead is on Opus (Account A)
// spawning a Sonnet/Haiku subagent (same x-claude-code-session-id, with
// x-claude-code-agent-id) must stay on Account A under Session, Strict, and
// default Auto modes instead of splitting the session across Account B (burning
// two 5h windows and rebuilding the prompt cache), while still keeping its own
// "|agent:" stick key so small subagent turns never overwrite the lead's warm
// cache stick.
func TestSubagentCrossModelFollowsLeadAccount(t *testing.T) {
	for _, mode := range []string{provider.AffinitySession, provider.AffinityStrict} {
		t.Run("http_"+mode, func(t *testing.T) {
			fresh(t)
			up := &keyed{}
			serveOn(t, "sl", "k1", []string{"opus", "sonnet"}, up, "k2")
			if err := provider.SetAffinity("sl", mode); err != nil {
				t.Fatal(err)
			}
			routes.Forget("sl")
			s := New()
			post := func(session, sub, model, msgs string) string {
				t.Helper()
				n := len(up.tried)
				rec := httptest.NewRecorder()
				req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"sl/`+model+`","messages":[`+msgs+`]}`))
				req.Header.Set("x-claude-code-session-id", session)
				if sub != "" {
					req.Header.Set("x-claude-code-agent-id", sub)
				}
				s.Handler().ServeHTTP(rec, req)
				if rec.Code != 200 || len(up.tried) != n+1 {
					t.Fatalf("%s/%s %s: %d %s, tried %v", session, sub, model, rec.Code, rec.Body.String(), up.tried[n:])
				}
				return up.tried[n]
			}
			// Another session holds k1 on opus so s1's opus lead spreads onto k2,
			// while sonnet still has k1 first in routing order.
			other := post("s0", "", "opus", `{"role":"user","content":"other session"}`)
			lead := post("s1", "", "opus", `{"role":"user","content":"lead opus task"}`)
			if lead == other {
				t.Fatalf("setup: s1 opus lead went to %s, same as s0 %s; expected spread onto second key", lead, other)
			}
			// Cross-model Sonnet subagent of s1 must follow s1's Opus lead onto k2,
			// not land on k1 where sonnet's default order points.
			if got := post("s1", "explore-1", "sonnet", `{"role":"user","content":"subagent explore"}`); got != lead {
				t.Errorf("%s: cross-model sonnet subagent went to %s while opus lead is on %s", mode, got, lead)
			}
			// Subagent kept its own "|agent:" stick key, leaving the lead's stick intact.
			sticks.Lock()
			leadStick, hasLead := sticks.m["sl/opus|s1"]
			subStick, hasSub := sticks.m["sl/sonnet|s1|agent:explore-1"]
			sticks.Unlock()
			if !hasLead || !hasSub || leadStick.who != subStick.who {
				t.Errorf("sticks: hasLead=%v (%s) hasSub=%v (%s)", hasLead, leadStick.who, hasSub, subStick.who)
			}
		})
	}

	t.Run("auto_mode_same_and_cross_model_subagent_follow_warm_lead", func(t *testing.T) {
		key := func(k, model string) candidate {
			return candidate{p: provider.Provider{ID: "sa", Key: k}, model: model, rest: "sa#" + k}
		}
		h := http.Header{}
		h.Set("x-claude-code-session-id", "sess-auto-sub")
		h.Set("x-claude-code-agent-id", "explore-auto")
		turn := []byte(`{"messages":[{"role":"user","content":"search repo"}]}`)

		sticks.Lock()
		sticks.m["sa/opus|sess-auto-sub"] = stick{
			rest:       "sa#k1",
			who:        key("k1", "opus").who(),
			model:      "opus",
			turn:       1,
			at:         time.Now(),
			cacheRead:  20_000,
			cacheWrite: 10_000,
		}
		sticks.Unlock()
		t.Cleanup(func() {
			sticks.Lock()
			delete(sticks.m, "sa/opus|sess-auto-sub")
			delete(sticks.m, "sa/opus|sess-auto-sub|agent:explore-auto")
			delete(sticks.m, "sa/sonnet|sess-auto-sub|agent:explore-auto")
			sticks.Unlock()
		})

		// Routing puts k2 ahead of k1 (e.g. k2 is slightly less used).
		for _, subModel := range []string{"opus", "sonnet"} {
			cs := []candidate{key("k2", subModel), key("k1", subModel)}
			got, _, aff, _ := affine("sa/"+subModel, "", false, false, false, false, h, provider.Chat, turn, turn, cs, planned{order: make([]Weighed, 2)})
			if got[0].rest != "sa#k1" {
				t.Errorf("auto subagent (%s): first=%s (why=%s), want lead's sa#k1", subModel, got[0].rest, aff.Why)
			}
		}

		// Turn 2 of a small subagent (cache < cacheWorth -> Why "no-cache")
		// still follows the warm lead onto k1 instead of splitting onto k2.
		sticks.Lock()
		sticks.m["sa/sonnet|sess-auto-sub|agent:explore-auto"] = stick{
			rest:       "sa#k1",
			who:        key("k1", "sonnet").who(),
			model:      "sonnet",
			turn:       1,
			at:         time.Now(),
			cacheRead:  0,
			cacheWrite: 300,
		}
		sticks.Unlock()
		cs := []candidate{key("k2", "sonnet"), key("k1", "sonnet")}
		got, _, aff, _ := affine("sa/sonnet", "", false, false, false, false, h, provider.Chat, turn, turn, cs, planned{order: make([]Weighed, 2)})
		if got[0].rest != "sa#k1" {
			t.Errorf("auto small subagent turn 2: first=%s (why=%s), want lead's sa#k1", got[0].rest, aff.Why)
		}

		// Negative controls: Off, Turn, rotate, and resting lead do NOT move onto k1.
		for _, tc := range []struct {
			name   string
			mode   string
			rotate bool
			order  []Weighed
		}{
			{"off", provider.AffinityOff, false, make([]Weighed, 2)},
			{"turn", provider.AffinityTurn, false, make([]Weighed, 2)},
			{"rotate", "", true, make([]Weighed, 2)},
			{"lead_resting", "", false, []Weighed{{}, {Rest: &Rest{}}}},
		} {
			cs := []candidate{key("k2", "opus"), key("k1", "opus")}
			got, _, _, _ := affine("sa/opus", tc.mode, tc.rotate, false, false, false, h, provider.Chat, turn, turn, cs, planned{order: tc.order})
			if got[0].rest != "sa#k2" {
				t.Errorf("%s: first=%s, want routing's sa#k2", tc.name, got[0].rest)
			}
		}
	})
}

// Under Stays: Strict, a subagent (same-model at another effort or cross-model)
// must stay strictly on its lead's account even when that account is past
// lowShare (where readyForNew would reject it) and must narrow candidates to
// that account alone so transient errors never spill onto a second account.
func TestStrictSubagentPinsToLeadPastLowShareAndDifferentEffort(t *testing.T) {
	key := func(k, model, effort string) candidate {
		return candidate{p: provider.Provider{ID: "ss", Key: k}, model: model, effort: effort, rest: "ss#" + k}
	}
	h := http.Header{}
	h.Set("x-claude-code-session-id", "sess-strict-sub")
	h.Set("x-claude-code-agent-id", "worker-1")
	turn := []byte(`{"messages":[{"role":"user","content":"subagent task"}]}`)

	sticks.Lock()
	sticks.m["ss/opus|sess-strict-sub"] = stick{
		rest:   "ss#k1",
		who:    key("k1", "opus", "high").who(),
		model:  "opus",
		effort: "high",
		turn:   1,
		at:     time.Now(),
	}
	sticks.Unlock()
	t.Cleanup(func() {
		sticks.Lock()
		delete(sticks.m, "ss/opus|sess-strict-sub")
		sticks.Unlock()
	})

	// Routing ranks k2 (10% used) ahead of k1 (used past lowShare).
	order := []Weighed{
		{Known: true, Used: 10},
		{Known: true, Used: lowShare + 5},
	}

	for _, tc := range []struct {
		name, scope, model, effort string
	}{
		{"same_model_different_effort", "ss/opus", "opus", "low"},
		{"cross_model_sonnet", "ss/sonnet", "sonnet", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cs := []candidate{key("k2", tc.model, tc.effort), key("k1", tc.model, tc.effort)}
			got, _, _, _ := affine(tc.scope, provider.AffinityStrict, false, true, false, false, h, provider.Chat, turn, turn, cs, planned{order: order})
			if len(got) != 1 || got[0].rest != "ss#k1" {
				t.Errorf("%s: got %d candidates (first %s), want strictly [ss#k1]", tc.name, len(got), got[0].rest)
			}
		})
	}
}
