package blockchain

import (
	"encoding/json"
	"testing"
)

const feeEntry = `cond:{"kind":"fee","bps":1000,"recipient":"PxCompanyWallet"}`

// Deal conditions ride in the signed writes. The Gateway only forwards them: it must
// hand Core the exact strings the payer signed, in the same order, with nothing added.
func TestDealConditionsReachCoreUnchanged(t *testing.T) {
	writes := []string{"order:o1", feeEntry}
	tx := &Transaction{
		Hash:       "h1",
		From:       "PxPayer",
		To:         "PxPublisher",
		Asset:      "PLP",
		AmountUplp: 2_500_000_000,
		FeeUplp:    1,
		Nonce:      3,
		Writes:     writes,
		SigMain:    "sig",
		SigDerived: "sig2",
		Type:       "escrow_lock",
		Purpose:    "deal",
		EscrowID:   "deal-1",
		SettleNode: "PxNode",
	}
	raw, ok := ToCoreJSON(tx)
	if !ok {
		t.Fatal("ToCoreJSON refused a deal lock")
	}
	var out struct {
		Writes []string `json:"writes"`
	}
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Writes) != len(writes) {
		t.Fatalf("writes changed: %v", out.Writes)
	}
	for i := range writes {
		if out.Writes[i] != writes[i] {
			t.Fatalf("write %d changed: %q != %q", i, out.Writes[i], writes[i])
		}
	}
}

func TestDealConditionsSurviveStorageRoundTrip(t *testing.T) {
	raw := `{"hash":"abc","from":"PxA","to":"PxB","asset":"PLP","amount":100000000,"fee_uplp":1,"nonce":1,"tx_kind":"escrow_lock","purpose":"deal","escrow_id":"deal-1","writes":["terms:ship it","` +
		`cond:{\"kind\":\"fee\",\"bps\":1000,\"recipient\":\"PxCompanyWallet\"}"],"settle_node":"PxN"}`
	tx, err := txFromCoreJSON(raw)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, w := range tx.Writes {
		if w == feeEntry {
			found = true
		}
	}
	if !found {
		t.Fatalf("condition lost on read: %v", tx.Writes)
	}
}

func TestLockWithoutConditionsAddsNone(t *testing.T) {
	tx := &Transaction{
		Hash: "h2", From: "PxA", To: "PxB", Asset: "PLP", AmountUplp: 5, FeeUplp: 1,
		Writes: []string{"terms:plain"}, SigMain: "s", SigDerived: "d",
		Type: "escrow_lock", Purpose: "deal", EscrowID: "d2",
	}
	raw, ok := ToCoreJSON(tx)
	if !ok {
		t.Fatal("refused")
	}
	var out struct {
		Writes []string `json:"writes"`
	}
	_ = json.Unmarshal([]byte(raw), &out)
	if len(out.Writes) != 1 || out.Writes[0] != "terms:plain" {
		t.Fatalf("unexpected writes %v", out.Writes)
	}
}
