// Package blocks is one user's list of addresses they do not send to.
package blocks

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

// Book stores block lists. A block stops the owner from sending to that address.
type Book struct {
	mu      sync.Mutex
	path    string
	byOwner map[string]map[string]struct{}
}

func Open(path string) (*Book, error) {
	if path == "" {
		return nil, fmt.Errorf("block path required")
	}
	dir := filepath.Dir(path)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, err
		}
	}
	b := &Book{path: path, byOwner: map[string]map[string]struct{}{}}
	if err := b.load(); err != nil {
		return nil, err
	}
	return b, nil
}

// Block adds an address to the owner's list. Blocking yourself is refused.
func (b *Book) Block(owner, other string) error {
	owner, other = strings.TrimSpace(owner), strings.TrimSpace(other)
	if owner == "" || other == "" || owner == other {
		return fmt.Errorf("two distinct addresses required")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	set := b.byOwner[owner]
	if set == nil {
		set = map[string]struct{}{}
		b.byOwner[owner] = set
	}
	set[other] = struct{}{}
	return b.persistLocked()
}

// Unblock removes one address. A missing entry is not an error.
func (b *Book) Unblock(owner, other string) error {
	owner, other = strings.TrimSpace(owner), strings.TrimSpace(other)
	if owner == "" || other == "" {
		return fmt.Errorf("address required")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.byOwner[owner], other)
	if len(b.byOwner[owner]) == 0 {
		delete(b.byOwner, owner)
	}
	return b.persistLocked()
}

// List is the owner's blocked addresses, sorted.
func (b *Book) List(owner string) []string {
	owner = strings.TrimSpace(owner)
	b.mu.Lock()
	defer b.mu.Unlock()
	set := b.byOwner[owner]
	out := make([]string, 0, len(set))
	for addr := range set {
		out = append(out, addr)
	}
	sort.Strings(out)
	return out
}

// OutgoingBlocked reports whether owner has blocked other, so a send must not leave.
func (b *Book) OutgoingBlocked(owner, other string) bool {
	owner, other = strings.TrimSpace(owner), strings.TrimSpace(other)
	b.mu.Lock()
	defer b.mu.Unlock()
	_, ok := b.byOwner[owner][other]
	return ok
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
		Lists map[string][]string `json:"lists"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return err
	}
	for owner, list := range payload.Lists {
		set := map[string]struct{}{}
		for _, addr := range list {
			if addr != "" && addr != owner {
				set[addr] = struct{}{}
			}
		}
		if len(set) > 0 {
			b.byOwner[owner] = set
		}
	}
	return nil
}

func (b *Book) persistLocked() error {
	lists := map[string][]string{}
	for owner, set := range b.byOwner {
		addrs := make([]string, 0, len(set))
		for addr := range set {
			addrs = append(addrs, addr)
		}
		sort.Strings(addrs)
		lists[owner] = addrs
	}
	raw, err := json.MarshalIndent(struct {
		Lists map[string][]string `json:"lists"`
	}{Lists: lists}, "", "  ")
	if err != nil {
		return err
	}
	tmp := b.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, b.path)
}
