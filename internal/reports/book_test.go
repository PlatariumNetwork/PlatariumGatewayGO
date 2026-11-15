package reports

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"platarium-gateway-go/internal/volunteers"
)

func bonded() []string {
	return []string{"reporter", "reported", "v1", "v2", "v3", "v4", "v5", "v6"}
}

func TestReportBriefHidesPartiesAndPaysMajority(t *testing.T) {
	path := filepath.Join(t.TempDir(), "reports.json")
	book, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	brief, err := book.OpenCase("harassment", "stop this", "hash-1", "reporter", "reported", "9", bonded())
	if err != nil {
		t.Fatal(err)
	}
	again, err := book.OpenCase("harassment", "stop this", "hash-1", "reporter", "reported", "9", bonded())
	if err != nil || again.CaseID != brief.CaseID || book.Count() != 1 {
		t.Fatalf("repeat %+v count %d err %v", again, book.Count(), err)
	}
	if _, err := book.OpenCase("spam", "x", "hash-2", "reporter", "reported", "9", []string{"v1", "v2"}); err == nil || book.Count() != 1 {
		t.Fatal("short panel stored a case")
	}
	five, err := volunteers.PickFive("9||hash-1", bonded(), []string{"reporter", "reported"})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if err := book.Commit(brief.CaseID, five[i], HashVerdict(VerdictUpheld)); err != nil {
			t.Fatal(err)
		}
		if err := book.Reveal(brief.CaseID, five[i], VerdictUpheld); err != nil {
			t.Fatal(err)
		}
	}
	if err := book.Commit(brief.CaseID, five[3], HashVerdict(VerdictRejected)); err != nil {
		t.Fatal(err)
	}
	if err := book.Reveal(brief.CaseID, five[3], VerdictRejected); err != nil {
		t.Fatal(err)
	}
	outcome, ok := book.Quorum(brief.CaseID)
	if !ok || outcome != VerdictUpheld {
		t.Fatalf("quorum %s %v", outcome, ok)
	}
	if book.CaseXP(brief.CaseID, five[3]) != 0 || book.XP(five[3]) != 0 {
		t.Fatal("losing reveal earned xp")
	}
	sum := uint64(0)
	for i := 0; i < 3; i++ {
		if book.CaseXP(brief.CaseID, five[i]) != ReviewXP {
			t.Fatalf("xp %s %d", five[i], book.CaseXP(brief.CaseID, five[i]))
		}
		sum += book.XP(five[i])
	}
	if sum != 3*ReviewXP {
		t.Fatal(sum)
	}
	raw, err := json.Marshal(brief)
	if err != nil {
		t.Fatal(err)
	}
	var keys map[string]interface{}
	if err := json.Unmarshal(raw, &keys); err != nil {
		t.Fatal(err)
	}
	for _, banned := range []string{"reporter", "reported", "name", "from", "to", "uplp"} {
		if _, ok := keys[banned]; ok {
			t.Fatalf("brief names %s", banned)
		}
	}
	if brief.SortHash == "" || brief.SortHash != brief.CaseID {
		t.Fatal(brief.SortHash)
	}
	if !book.Limited("reported") || book.Limited("reporter") {
		t.Fatal("limit")
	}
	loaded, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Count() != 1 || !loaded.Limited("reported") {
		t.Fatal("restart")
	}
	for _, item := range loaded.List(five[0]) {
		if item.CaseID == "" || item.Excerpt == "" {
			t.Fatal(item)
		}
	}
	if len(loaded.List("reporter")) != 0 {
		t.Fatal("reporter is not on the panel")
	}
	if loaded.XP(five[0]) != ReviewXP {
		t.Fatal("xp did not survive restart")
	}
	second, err := loaded.OpenCase("spam", "other text", "hash-9", "reporter", "reported", "9", bonded())
	if err != nil || second.SortHash == brief.SortHash {
		t.Fatalf("second %+v %v", second, err)
	}
	sorted := false
	for _, addr := range []string{"v1", "v2", "v3", "v4", "v5", "v6"} {
		items := loaded.List(addr)
		if len(items) < 2 {
			continue
		}
		sorted = true
		if items[0].SortHash > items[1].SortHash {
			t.Fatalf("unsorted %s %s", items[0].SortHash, items[1].SortHash)
		}
	}
	if !sorted {
		t.Fatal("no overlapping panel")
	}
}
