package strategy

import (
	"slices"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/types"
)

// rankCandidate is one session record that might be running us: a session
// state for caller resolution, an owner pointer for cross-repository linking.
// A session may appear more than once (one pointer per owner process); it is
// placed if any of its entries is.
type rankCandidate struct {
	SessionID string
	AgentType types.AgentType
	// Depth is the owner's position in our process ancestry: 0 for our
	// parent, -1 when it could not be placed (no owner recorded, owner not an
	// ancestor, a truncated walk, or no walk at all).
	Depth           int
	Active          bool
	LastInteraction *time.Time
}

type rankVerdict int

const (
	// rankNone: no candidate to report. Claims, if any, name nothing known.
	rankNone rankVerdict = iota
	// rankIdentified: the winner is the session running us.
	rankIdentified
	// rankAmbiguous: we are inside an agent session but cannot say which. The
	// winner is reported as the most plausible guess, never as the caller.
	rankAmbiguous
)

type rankResult struct {
	Winner  int  // index into the candidates; -1 when none
	Claimed bool // a claim names the winner
	Verdict rankVerdict
}

// rankCallers picks the session running us from the caller-session claims in
// our environment and the candidates' owner depths. The rule: the innermost
// placed session wins, and only when the evidence places every competing claim.
//
// A claim reached our environment, so its agent is certainly somewhere in our
// ancestry; what is unknown is where. A claim that cannot be placed (untracked,
// no owner recorded yet, owner outside the walk, or naming a session of a
// different agent) sits at an unmeasured depth, which means possibly nearer
// than the winner, so its presence makes the answer ambiguous. Two exemptions,
// and only two: a claim that names the winner shadows nothing, and a winner at
// depth 0 owns our parent, so nothing can be nearer. The depth-0 exemption
// cannot see an unplaced claim on that same parent process (one process
// hosting two sessions); that residual is accepted. Do not add a count-based
// exemption ("exactly one claim"): a lone claim that cannot enter the ranking
// would let a session found by ancestry alone win while the claim naming
// itself in our environment went unexamined.
//
// Equal depth across distinct sessions means one process hosts several
// (Codex app-server threads, OpenCode serve, a resumed Claude). A claim breaks
// that tie only when its session is also the most recent of the tied: nothing
// has verified that every agent's variable follows the current session of a
// long-lived process, so a claim against recency is ambiguous, not trusted.
// With no claim among the tied, recency picks unless another tied session is
// mid-turn, which could equally be the caller.
//
// A claim names a candidate when the IDs match and the agent types agree;
// either type may be empty (legacy state or pointers). Env order, agent names
// and process names never order anything.
func rankCallers(claims []agent.CallerSessionCandidate, cands []rankCandidate) rankResult {
	names := func(c agent.CallerSessionCandidate, cand rankCandidate) bool {
		return c.SessionID == cand.SessionID &&
			(c.AgentType == "" || cand.AgentType == "" || c.AgentType == cand.AgentType)
	}
	claimed := func(i int) bool {
		return slices.ContainsFunc(claims, func(c agent.CallerSessionCandidate) bool { return names(c, cands[i]) })
	}

	winner := -1
	for i, c := range cands {
		if c.Depth >= 0 && (winner < 0 || c.Depth < cands[winner].Depth) {
			winner = i
		}
	}
	if winner < 0 {
		return rankUnplaced(claims, cands, claimed)
	}

	verdict := rankIdentified
	if tied := tiedSessions(cands, cands[winner].Depth); len(tied) > 1 {
		winner, verdict = breakOwnerTie(cands, tied, claimed)
	}
	if verdict == rankIdentified && cands[winner].Depth > 0 {
		for _, c := range claims {
			if names(c, cands[winner]) {
				continue
			}
			if !slices.ContainsFunc(cands, func(cand rankCandidate) bool { return cand.Depth >= 0 && names(c, cand) }) {
				verdict = rankAmbiguous
				break
			}
		}
	}
	return rankResult{Winner: winner, Claimed: claimed(winner), Verdict: verdict}
}

// tiedSessions returns one placed candidate per distinct session at depth.
func tiedSessions(cands []rankCandidate, depth int) []int {
	var tied []int
	for i, c := range cands {
		if c.Depth == depth && !slices.ContainsFunc(tied, func(j int) bool { return cands[j].SessionID == c.SessionID }) {
			tied = append(tied, i)
		}
	}
	return tied
}

// breakOwnerTie picks among distinct sessions placed at the same depth.
func breakOwnerTie(cands []rankCandidate, tied []int, claimed func(int) bool) (int, rankVerdict) {
	claimedTied := slices.DeleteFunc(slices.Clone(tied), func(i int) bool { return !claimed(i) })
	switch len(claimedTied) {
	case 0:
		pick := mostRecent(cands, tied)
		if slices.ContainsFunc(tied, func(i int) bool { return i != pick && cands[i].Active }) {
			return pick, rankAmbiguous
		}
		return pick, rankIdentified
	case 1:
		pick := claimedTied[0]
		if slices.ContainsFunc(tied, func(i int) bool { return recentAfter(cands[i], cands[pick]) }) {
			return pick, rankAmbiguous
		}
		return pick, rankIdentified
	default:
		return mostRecent(cands, claimedTied), rankAmbiguous
	}
}

// rankUnplaced handles candidates none of which ancestry placed. One claim
// naming a known session identifies it: the environment is the only evidence
// there is, and it is good evidence. Anything else is a guess, reported as the
// most recent session a claim's ID names.
func rankUnplaced(claims []agent.CallerSessionCandidate, cands []rankCandidate, claimed func(int) bool) rankResult {
	var byID []int
	for i, c := range cands {
		if slices.ContainsFunc(claims, func(claim agent.CallerSessionCandidate) bool { return claim.SessionID == c.SessionID }) {
			byID = append(byID, i)
		}
	}
	if len(byID) == 0 {
		return rankResult{Winner: -1, Verdict: rankNone}
	}
	pick := mostRecent(cands, byID)
	if len(claims) == 1 && claimed(pick) {
		return rankResult{Winner: pick, Claimed: true, Verdict: rankIdentified}
	}
	return rankResult{Winner: pick, Claimed: claimed(pick), Verdict: rankAmbiguous}
}

// mostRecent returns the most recently interacting of idx, the first on a tie.
func mostRecent(cands []rankCandidate, idx []int) int {
	pick := idx[0]
	for _, i := range idx[1:] {
		if recentAfter(cands[i], cands[pick]) {
			pick = i
		}
	}
	return pick
}

func recentAfter(a, b rankCandidate) bool {
	if a.LastInteraction == nil {
		return false
	}
	return b.LastInteraction == nil || a.LastInteraction.After(*b.LastInteraction)
}
