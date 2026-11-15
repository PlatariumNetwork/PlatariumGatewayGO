// Package reports stores messenger complaints for the shared volunteer panel.
// A volunteer reads the excerpt. The reporter and the reported address stay off that brief.
package reports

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

	"platarium-gateway-go/internal/volunteers"
)

const (
	VerdictUpheld   = "upheld"
	VerdictRejected = "rejected"
	// ReviewXP is credited to each volunteer who revealed the adopted verdict.
	// Filing a report does not move PLP.
	ReviewXP uint64 = 25
)

var categories = map[string]struct{}{
	"spam":       {},
	"scam":       {},
	"harassment": {},
	"illegal":    {},
	"sexual":     {},
	"other":      {},
}

// Brief is the only record served to a volunteer.
// SortHash is the unique case hash. Lists are ordered by it.
// Names and addresses of the people involved are not fields of a brief.
type Brief struct {
	CaseID      string `json:"caseId"`
	SortHash    string `json:"sortHash"`
	Category    string `json:"category"`
	Excerpt     string `json:"excerpt"`
	ContentHash string `json:"contentHash"`
}

type cse struct {
	Brief    Brief             `json:"brief"`
	Reporter string            `json:"reporter"`
	Reported string            `json:"reported"`
	Panel    []string          `json:"panel"`
	Commits  map[string]string `json:"commits"`
	Reveals  map[string]string `json:"reveals"`
	Quorum   string            `json:"quorum,omitempty"`
	XPPaid   map[string]uint64 `json:"xpPaid,omitempty"`
}

// Book is the messenger complaint panel.
type Book struct {
	mu    sync.Mutex
	path  string
	cases map[string]*cse
	byKey map[string]string
	xp    map[string]uint64
}

func Open(path string) (*Book, error) {
	if path == "" {
		return nil, fmt.Errorf("report path required")
	}
	dir := filepath.Dir(path)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, err
		}
	}
	b := &Book{path: path, cases: map[string]*cse{}, byKey: map[string]string{}, xp: map[string]uint64{}}
	if err := b.load(); err != nil {
		return nil, err
	}
	return b, nil
}

// OpenCase files a free report and seats five volunteers from the bonded roster.
// The reporter and the reported address are excluded. Fewer than five stores nothing.
// The same reporter and content hash return the existing brief.
func (b *Book) OpenCase(category, excerpt, contentHash, reporter, reported, openBlock string, bonded []string) (Brief, error) {
	category = strings.TrimSpace(category)
	excerpt = strings.TrimSpace(excerpt)
	contentHash = strings.TrimSpace(contentHash)
	reporter = strings.TrimSpace(reporter)
	reported = strings.TrimSpace(reported)
	if _, ok := categories[category]; !ok {
		return Brief{}, fmt.Errorf("unknown category")
	}
	if excerpt == "" || len(excerpt) > 4000 {
		return Brief{}, fmt.Errorf("excerpt required")
	}
	if contentHash == "" || reporter == "" || reported == "" || reporter == reported {
		return Brief{}, fmt.Errorf("reporter, reported address, and content hash required")
	}
	key := reporter + "|" + contentHash
	b.mu.Lock()
	if id, ok := b.byKey[key]; ok {
		brief := b.cases[id].Brief
		b.mu.Unlock()
		return brief, nil
	}
	b.mu.Unlock()

	panel, err := volunteers.PickFive(openBlock+"||"+contentHash, bonded, []string{reporter, reported})
	if err != nil {
		return Brief{}, err
	}
	sum := sha256.Sum256([]byte(excerpt))
	excerptHash := hex.EncodeToString(sum[:])
	idSum := sha256.Sum256([]byte("report|" + key + "|" + excerptHash))
	caseID := hex.EncodeToString(idSum[:])
	brief := Brief{CaseID: caseID, SortHash: caseID, Category: category, Excerpt: excerpt, ContentHash: contentHash}

	b.mu.Lock()
	defer b.mu.Unlock()
	if id, ok := b.byKey[key]; ok {
		return b.cases[id].Brief, nil
	}
	b.cases[caseID] = &cse{
		Brief:    brief,
		Reporter: reporter,
		Reported: reported,
		Panel:    panel,
		Commits:  map[string]string{},
		Reveals:  map[string]string{},
	}
	b.byKey[key] = caseID
	if err := b.persistLocked(); err != nil {
		delete(b.cases, caseID)
		delete(b.byKey, key)
		return Brief{}, err
	}
	return brief, nil
}

func (b *Book) Brief(caseID string) (Brief, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	c, ok := b.cases[caseID]
	if !ok {
		return Brief{}, false
	}
	return c.Brief, true
}

// List is the briefs one panel address sits on.
func (b *Book) List(address string) []Brief {
	address = strings.TrimSpace(address)
	b.mu.Lock()
	defer b.mu.Unlock()
	out := []Brief{}
	for _, c := range b.cases {
		if seated(c, address) {
			out = append(out, c.Brief)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].SortHash < out[j].SortHash })
	return out
}

func (b *Book) Commit(caseID, key, verdictHash string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	c, ok := b.cases[caseID]
	if !ok {
		return fmt.Errorf("unknown case")
	}
	if !seated(c, key) {
		return fmt.Errorf("not on the panel")
	}
	if _, exists := c.Commits[key]; exists {
		return fmt.Errorf("already committed")
	}
	if verdictHash == "" {
		return fmt.Errorf("verdict hash required")
	}
	c.Commits[key] = verdictHash
	return b.persistLocked()
}

func (b *Book) Reveal(caseID, key, verdict string) error {
	if verdict != VerdictUpheld && verdict != VerdictRejected {
		return fmt.Errorf("verdict must be upheld or rejected")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	c, ok := b.cases[caseID]
	if !ok {
		return fmt.Errorf("unknown case")
	}
	if !seated(c, key) {
		return fmt.Errorf("not on the panel")
	}
	want, committed := c.Commits[key]
	if !committed || want != hashVerdict(verdict) {
		return fmt.Errorf("reveal does not match commit")
	}
	c.Reveals[key] = verdict
	if c.Quorum == "" {
		if outcome, ok := quorumOf(c.Reveals); ok {
			c.Quorum = outcome
		}
	}
	b.grantLocked(c)
	return b.persistLocked()
}

// XP is the review experience credited to one volunteer account.
func (b *Book) XP(address string) uint64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.xp[strings.TrimSpace(address)]
}

// CaseXP is the experience this case has already credited to one volunteer.
func (b *Book) CaseXP(caseID, address string) uint64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	c, ok := b.cases[caseID]
	if !ok || c.XPPaid == nil {
		return 0
	}
	return c.XPPaid[strings.TrimSpace(address)]
}

// Quorum is the first outcome that three reveals agreed on.
func (b *Book) Quorum(caseID string) (string, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	c, ok := b.cases[caseID]
	if !ok || c.Quorum == "" {
		return "", false
	}
	return c.Quorum, true
}

func (b *Book) grantLocked(c *cse) {
	if c.Quorum == "" {
		return
	}
	if c.XPPaid == nil {
		c.XPPaid = map[string]uint64{}
	}
	if b.xp == nil {
		b.xp = map[string]uint64{}
	}
	for addr, verdict := range c.Reveals {
		if verdict != c.Quorum {
			continue
		}
		if _, paid := c.XPPaid[addr]; paid {
			continue
		}
		c.XPPaid[addr] = ReviewXP
		b.xp[addr] += ReviewXP
	}
}

// Limited is true when an upheld quorum names this address.
func (b *Book) Limited(address string) bool {
	address = strings.TrimSpace(address)
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, c := range b.cases {
		if c.Quorum == VerdictUpheld && c.Reported == address {
			return true
		}
	}
	return false
}

func (b *Book) Count() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.cases)
}

func seated(c *cse, address string) bool {
	for _, p := range c.Panel {
		if p == address {
			return true
		}
	}
	return false
}

func hashVerdict(verdict string) string {
	sum := sha256.Sum256([]byte(verdict))
	return hex.EncodeToString(sum[:])
}

// HashVerdict is the commit value for a verdict string.
func HashVerdict(verdict string) string { return hashVerdict(verdict) }

func quorumOf(reveals map[string]string) (string, bool) {
	counts := map[string]int{}
	for _, v := range reveals {
		counts[v]++
		if counts[v] >= 3 {
			return v, true
		}
	}
	return "", false
}

func (b *Book) load() error {
	data, err := os.ReadFile(b.path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var payload struct {
		Cases []*cse `json:"cases"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return err
	}
	for _, c := range payload.Cases {
		if c == nil || c.Brief.CaseID == "" {
			continue
		}
		if c.Commits == nil {
			c.Commits = map[string]string{}
		}
		if c.Reveals == nil {
			c.Reveals = map[string]string{}
		}
		if c.Brief.SortHash == "" {
			c.Brief.SortHash = c.Brief.CaseID
		}
		if c.XPPaid == nil {
			c.XPPaid = map[string]uint64{}
		}
		for addr, n := range c.XPPaid {
			b.xp[addr] += n
		}
		b.cases[c.Brief.CaseID] = c
		b.byKey[c.Reporter+"|"+c.Brief.ContentHash] = c.Brief.CaseID
	}
	return nil
}

func (b *Book) persistLocked() error {
	cases := make([]*cse, 0, len(b.cases))
	for _, c := range b.cases {
		cases = append(cases, c)
	}
	raw, err := json.MarshalIndent(struct {
		Cases []*cse `json:"cases"`
	}{Cases: cases}, "", "  ")
	if err != nil {
		return err
	}
	tmp := b.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, b.path)
}
