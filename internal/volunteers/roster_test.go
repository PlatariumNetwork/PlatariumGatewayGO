package volunteers

import (
	"path/filepath"
	"testing"
)

func TestRosterSurvivesRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "volunteers.json")
	r, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	lock := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	if err := r.Bond("PxV1", lock, 10); err != nil {
		t.Fatal(err)
	}
	if err := r.Bond("PxV1", lock, 11); err == nil {
		t.Fatal("duplicate bond")
	}
	if err := r.Bond("PxV2", "short", 12); err == nil {
		t.Fatal("short lock")
	}
	again, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	got := again.Addresses()
	if len(got) != 1 || got[0] != "PxV1" {
		t.Fatalf("%v", got)
	}
}

func TestPickFiveDropsParties(t *testing.T) {
	bonded := []string{"creator", "beneficiary", "node", "v1", "v2", "v3", "v4", "v5"}
	five, err := PickFive("4||escrow-7", bonded, []string{"creator", "beneficiary", "node"})
	if err != nil || len(five) != 5 {
		t.Fatalf("%v %v", five, err)
	}
	for _, banned := range []string{"creator", "beneficiary", "node"} {
		for _, seat := range five {
			if seat == banned {
				t.Fatalf("seated %s", banned)
			}
		}
	}
	if _, err := PickFive("4||escrow-7", []string{"a", "b", "c", "d"}, nil); err == nil {
		t.Fatal("short panel")
	}
}

func TestSplitPaysMajorityOnly(t *testing.T) {
	shares := SplitUplp(10, []string{"c", "a", "b"})
	if len(shares) != 3 || shares[0].Address != "a" || shares[0].Uplp != 4 {
		t.Fatalf("%+v", shares)
	}
	if shares[1].Uplp != 3 || shares[2].Uplp != 3 {
		t.Fatalf("%+v", shares)
	}
	sum := uint64(0)
	for _, s := range shares {
		sum += s.Uplp
	}
	if sum != 10 {
		t.Fatal(sum)
	}
}
