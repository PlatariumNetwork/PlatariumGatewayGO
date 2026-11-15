// Package volunteers is the bonded panel shared by deal disputes and messenger reports.
// A volunteer is paid only after they reveal the verdict the panel adopted.
package volunteers

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Member is one bonded wallet. The lock hash is the bond escrow, not a panel brief.
type Member struct {
	Address    string `json:"address"`
	LockTxHash string `json:"lockTxHash"`
	BondedAt   int64  `json:"bondedAt"`
}

// Roster is the set a panel is drawn from. Dispute open does not invent this set.
type Roster struct {
	mu      sync.Mutex
	path    string
	members map[string]Member
}

func Open(path string) (*Roster, error) {
	if path == "" {
		return nil, fmt.Errorf("roster path required")
	}
	dir := filepath.Dir(path)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, err
		}
	}
	r := &Roster{path: path, members: map[string]Member{}}
	if err := r.load(); err != nil {
		return nil, err
	}
	return r, nil
}

// Bond records a wallet that locked PLP to sit on panels.
// The lock hash is 32 bytes hex. An empty or duplicate address is refused.
func (r *Roster) Bond(address, lockTxHash string, now int64) error {
	address = strings.TrimSpace(address)
	lockTxHash = strings.TrimSpace(lockTxHash)
	if address == "" {
		return fmt.Errorf("address required")
	}
	if !hex64(lockTxHash) {
		return fmt.Errorf("lock hash required")
	}
	if now == 0 {
		now = time.Now().Unix()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.members[address]; exists {
		return fmt.Errorf("already bonded")
	}
	r.members[address] = Member{Address: address, LockTxHash: lockTxHash, BondedAt: now}
	return r.persistLocked()
}

// Addresses is the bonded set, sorted. It is not part of a volunteer brief.
func (r *Roster) Addresses() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, 0, len(r.members))
	for addr := range r.members {
		out = append(out, addr)
	}
	sort.Strings(out)
	return out
}

func (r *Roster) load() error {
	data, err := os.ReadFile(r.path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var payload struct {
		Members []Member `json:"members"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return err
	}
	for _, m := range payload.Members {
		if m.Address == "" {
			continue
		}
		r.members[m.Address] = m
	}
	return nil
}

func (r *Roster) persistLocked() error {
	members := make([]Member, 0, len(r.members))
	for _, m := range r.members {
		members = append(members, m)
	}
	sort.Slice(members, func(i, j int) bool { return members[i].Address < members[j].Address })
	raw, err := json.MarshalIndent(struct {
		Members []Member `json:"members"`
	}{Members: members}, "", "  ")
	if err != nil {
		return err
	}
	tmp := r.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, r.path)
}

func hex64(s string) bool {
	if len(s) != 64 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

// PickFive orders the bonded set by hash(seed || address) after dropping exclude, then takes five.
func PickFive(seed string, bonded, exclude []string) ([]string, error) {
	drop := map[string]struct{}{}
	for _, e := range exclude {
		if e != "" {
			drop[e] = struct{}{}
		}
	}
	eligible := make([]string, 0, len(bonded))
	seen := map[string]struct{}{}
	for _, addr := range bonded {
		if addr == "" {
			continue
		}
		if _, bad := drop[addr]; bad {
			continue
		}
		if _, dup := seen[addr]; dup {
			continue
		}
		seen[addr] = struct{}{}
		eligible = append(eligible, addr)
	}
	if len(eligible) < 5 {
		return nil, fmt.Errorf("fewer than five eligible volunteers")
	}
	sort.Slice(eligible, func(i, j int) bool {
		hi := sha256.Sum256([]byte(seed + "|" + eligible[i]))
		hj := sha256.Sum256([]byte(seed + "|" + eligible[j]))
		cmp := 0
		for k := 0; k < len(hi); k++ {
			if hi[k] != hj[k] {
				if hi[k] < hj[k] {
					cmp = -1
				} else {
					cmp = 1
				}
				break
			}
		}
		if cmp == 0 {
			return eligible[i] < eligible[j]
		}
		return cmp < 0
	})
	return append([]string(nil), eligible[:5]...), nil
}

// Share is one volunteer's integer μPLP from a closed case.
type Share struct {
	Address string `json:"address"`
	Uplp    uint64 `json:"uplp"`
}

// SplitUplp divides total among winners. Remainder μPLP go one at a time in lexicographic order.
// A volunteer who is not in winners receives nothing.
func SplitUplp(total uint64, winners []string) []Share {
	if total == 0 || len(winners) == 0 {
		return nil
	}
	uniq := make([]string, 0, len(winners))
	seen := map[string]struct{}{}
	for _, w := range winners {
		w = strings.TrimSpace(w)
		if w == "" {
			continue
		}
		if _, ok := seen[w]; ok {
			continue
		}
		seen[w] = struct{}{}
		uniq = append(uniq, w)
	}
	if len(uniq) == 0 {
		return nil
	}
	sort.Strings(uniq)
	n := uint64(len(uniq))
	base := total / n
	rem := total % n
	out := make([]Share, 0, len(uniq))
	for i, addr := range uniq {
		share := base
		if uint64(i) < rem {
			share++
		}
		if share == 0 {
			continue
		}
		out = append(out, Share{Address: addr, Uplp: share})
	}
	return out
}
