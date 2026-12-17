package deals

import (
	"fmt"
	"sort"
	"strings"
)

func sortStrings(s []string) { sort.Strings(s) }

// SignedVote is one volunteer's signed verdict, kept until a party carries it to Core.
// The signature is checked before storage, and checked again by Core when it is used.
type SignedVote struct {
	EscrowID  string `json:"escrowId"`
	Stage     string `json:"stage"`
	Volunteer string `json:"volunteer"`
	Verdict   string `json:"verdict"`
	Signature string `json:"signature"`
}

// Write is the `writes` entry Core reads from a settle transaction.
func (v SignedVote) Write() string {
	return fmt.Sprintf("vote:%s:%s:%s:%s", v.Stage, v.Volunteer, v.Verdict, v.Signature)
}

func voteKey(escrowID, stage string) string { return escrowID + "\x00" + stage }

// VoteMessage is the object a volunteer signs. Keys match what Core hashes.
func VoteMessage(escrowID, stage, termsHash, verdict string) map[string]interface{} {
	return map[string]interface{}{
		"domain":     "platarium-deal-vote-v1",
		"escrow_id":  escrowID,
		"stage":      stage,
		"terms_hash": termsHash,
		"verdict":    verdict,
	}
}

func ValidVerdict(v string) bool { return v == VerdictFulfilled || v == VerdictNotFulfilled }

func (b *Book) putVote(v SignedVote) {
	k := voteKey(v.EscrowID, v.Stage)
	if b.votes[k] == nil {
		b.votes[k] = map[string]SignedVote{}
	}
	b.votes[k][v.Volunteer] = v
}

func (b *Book) allVotesLocked() []SignedVote {
	out := []SignedVote{}
	for _, m := range b.votes {
		for _, v := range m {
			out = append(out, v)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].EscrowID != out[j].EscrowID {
			return out[i].EscrowID < out[j].EscrowID
		}
		if out[i].Stage != out[j].Stage {
			return out[i].Stage < out[j].Stage
		}
		return out[i].Volunteer < out[j].Volunteer
	})
	return out
}

// AddVote stores a vote that already passed signature and panel checks.
// A volunteer's first vote for a stage stands: it cannot be swapped for another one.
func (b *Book) AddVote(v SignedVote) error {
	v.Volunteer = strings.TrimSpace(v.Volunteer)
	if v.EscrowID == "" || v.Volunteer == "" || v.Signature == "" {
		return fmt.Errorf("incomplete vote")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if prev, ok := b.votes[voteKey(v.EscrowID, v.Stage)][v.Volunteer]; ok {
		if prev.Verdict == v.Verdict && prev.Signature == v.Signature {
			return nil
		}
		return fmt.Errorf("this volunteer already voted")
	}
	b.putVote(v)
	b.flushLocked()
	return nil
}

// VotesFor returns the stored votes for one stage, only from members of the given panel.
func (b *Book) VotesFor(escrowID, stage string, panel []string) []SignedVote {
	b.mu.Lock()
	defer b.mu.Unlock()
	in := map[string]struct{}{}
	for _, p := range panel {
		in[p] = struct{}{}
	}
	out := []SignedVote{}
	for who, v := range b.votes[voteKey(escrowID, stage)] {
		if _, ok := in[who]; ok {
			out = append(out, v)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Volunteer < out[j].Volunteer })
	return out
}

// VotesReleased tells whether stored votes may be shown. Votes stay private until the whole
// panel has voted or its window has ended, so nobody follows an early majority.
func VotesReleased(count, panelSize int, deadline, now uint64) bool {
	if panelSize > 0 && count >= panelSize {
		return true
	}
	return deadline > 0 && now >= deadline
}
