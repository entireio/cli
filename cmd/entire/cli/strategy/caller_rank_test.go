package strategy

import (
	"testing"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/types"
)

func TestRankCallers(t *testing.T) {
	t.Parallel()
	now := time.Now()
	older := now.Add(-time.Hour)
	claude, codex := agent.AgentTypeClaudeCode, agent.AgentTypeCodex
	claim := func(id string, at types.AgentType) agent.CallerSessionCandidate {
		return agent.CallerSessionCandidate{SessionID: id, AgentType: at}
	}
	cand := func(id string, at types.AgentType, depth int, last time.Time) rankCandidate {
		return rankCandidate{SessionID: id, AgentType: at, Depth: depth, LastInteraction: &last}
	}
	active := func(c rankCandidate) rankCandidate { c.Active = true; return c }

	tests := map[string]struct {
		claims  []agent.CallerSessionCandidate
		cands   []rankCandidate
		want    string // winner's session ID, "" for none
		claimed bool
		verdict rankVerdict
	}{
		"nothing": {nil, nil, "", false, rankNone},
		"one placed claim": {
			[]agent.CallerSessionCandidate{claim("a", claude)},
			[]rankCandidate{cand("a", claude, 2, now)}, "a", true, rankIdentified,
		},
		"nested placed claims pick the innermost": {
			[]agent.CallerSessionCandidate{claim("outer", claude), claim("inner", codex)},
			[]rankCandidate{cand("outer", claude, 3, now), cand("inner", codex, 1, older)}, "inner", true, rankIdentified,
		},
		"a nearer unclaimed owner wins by ancestry": {
			[]agent.CallerSessionCandidate{claim("outer", claude)},
			[]rankCandidate{cand("outer", claude, 3, now), cand("opencode", "", 1, older)}, "opencode", false, rankIdentified,
		},
		// B1: the inner claim names nothing placed, so it may be nearer.
		"an unplaced claim shadows the outer winner": {
			[]agent.CallerSessionCandidate{claim("outer", claude), claim("inner", codex)},
			[]rankCandidate{cand("outer", claude, 2, now)}, "outer", true, rankAmbiguous,
		},
		"a tracked claim without an owner shadows too": {
			[]agent.CallerSessionCandidate{claim("outer", claude), claim("inner", codex)},
			[]rankCandidate{cand("outer", claude, 2, older), cand("inner", codex, -1, now)}, "outer", true, rankAmbiguous,
		},
		"nothing is nearer than depth 0": {
			[]agent.CallerSessionCandidate{claim("outer", claude), claim("inner", codex)},
			[]rankCandidate{cand("outer", claude, 0, now)}, "outer", true, rankIdentified,
		},
		"a placed claim deeper than the winner does not shadow": {
			[]agent.CallerSessionCandidate{claim("outer", claude)},
			[]rankCandidate{cand("outer", claude, 4, now), cand("opencode", "", 2, older)}, "opencode", false, rankIdentified,
		},
		// Row 12: an ID match of another agent's session is no match.
		"a claim of another agent's session is unplaced": {
			[]agent.CallerSessionCandidate{claim("x", codex)},
			[]rankCandidate{cand("x", claude, 2, now)}, "x", false, rankAmbiguous,
		},
		"a claim of another agent's unplaced session is reported, not identified": {
			[]agent.CallerSessionCandidate{claim("x", codex)},
			[]rankCandidate{cand("x", claude, -1, now)}, "x", false, rankAmbiguous,
		},
		"an empty agent type matches any claim": {
			[]agent.CallerSessionCandidate{claim("x", codex)},
			[]rankCandidate{cand("x", "", 2, now)}, "x", true, rankIdentified,
		},
		// B2 and D4: one owner process, several sessions.
		"shared owner: the claim wins when also the newest": {
			[]agent.CallerSessionCandidate{claim("a", codex)},
			[]rankCandidate{cand("b", codex, 1, older), cand("a", codex, 1, now)}, "a", true, rankIdentified,
		},
		"shared owner: a claim against recency is ambiguous": {
			[]agent.CallerSessionCandidate{claim("a", codex)},
			[]rankCandidate{cand("a", codex, 1, older), cand("b", codex, 1, now)}, "a", true, rankAmbiguous,
		},
		"shared owner: no recency recorded lets the claim win": {
			[]agent.CallerSessionCandidate{claim("a", codex)},
			[]rankCandidate{{SessionID: "b", Depth: 1}, {SessionID: "a", Depth: 1}}, "a", true, rankIdentified,
		},
		"shared owner: two claims are ambiguous": {
			[]agent.CallerSessionCandidate{claim("a", claude), claim("b", codex)},
			[]rankCandidate{cand("a", claude, 1, older), cand("b", codex, 1, now)}, "b", true, rankAmbiguous,
		},
		// D2: no claim among the tied.
		"shared owner, no claim: the newest when the rest are idle": {
			nil, []rankCandidate{cand("a", "", 1, older), active(cand("b", "", 1, now))}, "b", false, rankIdentified,
		},
		"shared owner, no claim: another active session is ambiguous": {
			nil, []rankCandidate{active(cand("a", "", 1, older)), cand("b", "", 1, now)}, "b", false, rankAmbiguous,
		},
		"one session's several pointers are not a tie": {
			[]agent.CallerSessionCandidate{claim("a", codex)},
			[]rankCandidate{cand("a", codex, 1, now), cand("a", codex, 1, now)}, "a", true, rankIdentified,
		},
		"a claim is placed by any of its entries": {
			[]agent.CallerSessionCandidate{claim("outer", claude), claim("inner", codex)},
			[]rankCandidate{cand("outer", claude, 3, now), cand("inner", codex, -1, now), cand("inner", codex, 1, now)}, "inner", true, rankIdentified,
		},
		// Nothing placed.
		"one claim names an unplaced session": {
			[]agent.CallerSessionCandidate{claim("a", codex)},
			[]rankCandidate{cand("a", codex, -1, older), cand("other", "", -1, now)}, "a", true, rankIdentified,
		},
		"two claims cannot be ordered": {
			[]agent.CallerSessionCandidate{claim("outer", claude), claim("inner", codex)},
			[]rankCandidate{cand("outer", claude, -1, older), cand("inner", codex, -1, now)}, "inner", true, rankAmbiguous,
		},
		"untracked claims report none": {
			[]agent.CallerSessionCandidate{claim("a", codex)},
			[]rankCandidate{cand("other", "", -1, now)}, "", false, rankNone,
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got := rankCallers(tc.claims, tc.cands)
			gotID := ""
			if got.Winner >= 0 {
				gotID = tc.cands[got.Winner].SessionID
			}
			if gotID != tc.want || got.Claimed != tc.claimed || got.Verdict != tc.verdict {
				t.Fatalf("rankCallers() = winner %q claimed %v verdict %d; want %q claimed %v verdict %d",
					gotID, got.Claimed, got.Verdict, tc.want, tc.claimed, tc.verdict)
			}
		})
	}
}
