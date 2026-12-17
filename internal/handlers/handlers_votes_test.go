package handlers

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"platarium-gateway-go/internal/blockchain"
	"platarium-gateway-go/internal/deals"
	"platarium-gateway-go/internal/escrow"

	"github.com/gorilla/mux"
)

func writeState(t *testing.T, escrows ...map[string]interface{}) string {
	t.Helper()
	rows := make([]string, 0, len(escrows))
	for _, e := range escrows {
		b, _ := json.Marshal(e)
		rows = append(rows, string(b))
	}
	raw, _ := json.Marshal(map[string]interface{}{"escrows_json": rows})
	path := filepath.Join(t.TempDir(), "state.json")
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func signedDeal(extra map[string]interface{}) map[string]interface{} {
	e := map[string]interface{}{
		"escrow_id": "deal-1", "creator": "alice", "beneficiary": "bob", "purpose": "deal",
		"status": "Locked", "asset": "PLP", "amount": 10, "terms_hash": "th",
		"signed_verdicts": true, "complained": true, "phase": "InDispute",
		"first_panel":    []string{"v1", "v2", "v3", "v4", "v5"},
		"panel_deadline": time.Now().Unix() + 3600,
	}
	for k, v := range extra {
		e[k] = v
	}
	return e
}

func getJSON(t *testing.T, fn http.HandlerFunc, url string, vars map[string]string) map[string]interface{} {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, url, nil)
	if vars != nil {
		req = mux.SetURLVars(req, vars)
	}
	w := httptest.NewRecorder()
	fn(w, req)
	var out map[string]interface{}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	out["_status"] = float64(w.Code)
	return out
}

func TestPanelReportsWhatCoreHoldsAndNothingMore(t *testing.T) {
	d := signedDeal(map[string]interface{}{
		"terms": coreBytes("ship it"),
		"casts": []string{
			"vote:first:v2:not-fulfilled:sigb",
			"vote:first:v1:fulfilled:siga",
			"vote:second:w1:fulfilled:old",
		},
	})
	h := &Handler{dealStateFile: writeState(t, d)}
	got := getJSON(t, h.GetDealPanel, "/api/deals/deal-1/panel", map[string]string{"id": "deal-1"})
	if got["stage"] != "first" || got["active"] != true || got["terms"] != "ship it" || got["termsHash"] != "th" {
		t.Fatalf("%v", got)
	}
	casts := got["casts"].([]interface{})
	if len(casts) != 2 {
		t.Fatalf("only the waiting stage's votes: %v", casts)
	}
	first := casts[0].(map[string]interface{})
	if first["volunteer"] != "v1" || first["verdict"] != "fulfilled" {
		t.Fatalf("sorted by volunteer: %v", casts)
	}
	if _, ok := first["signature"]; ok {
		t.Fatal("signatures stay on chain")
	}

	for name, patch := range map[string]map[string]interface{}{
		"legacy deal":     {"signed_verdicts": false},
		"no complaint":    {"complained": false},
		"verdict on file": {"pending_outcome": "dispute-fulfilled"},
		"declared silent": {"panel_no_result": true},
		"closed":          {"status": "Released"},
	} {
		h := &Handler{dealStateFile: writeState(t, signedDeal(patch))}
		got := getJSON(t, h.GetDealPanel, "/", map[string]string{"id": "deal-1"})
		if got["active"] != false {
			t.Fatalf("%s: no panel is waiting: %v", name, got)
		}
	}

	second := &Handler{dealStateFile: writeState(t, signedDeal(map[string]interface{}{"second_panel": []string{"w1", "w2", "w3", "w4", "w5"}}))}
	got = getJSON(t, second.GetDealPanel, "/", map[string]string{"id": "deal-1"})
	if got["stage"] != "second" || got["secondSeated"] != true {
		t.Fatalf("second panel replaces the first: %v", got)
	}

	appeal := &Handler{dealStateFile: writeState(t, signedDeal(map[string]interface{}{
		"pending_outcome": "dispute-fulfilled", "appealed": true,
		"appeal_panel": []string{"a1", "a2", "a3", "a4", "a5"},
	}))}
	got = getJSON(t, appeal.GetDealPanel, "/", map[string]string{"id": "deal-1"})
	if got["stage"] != "appeal" {
		t.Fatalf("appeal: %v", got)
	}
	if got := getJSON(t, h.GetDealPanel, "/", map[string]string{"id": "nope"}); got["_status"] != float64(404) {
		t.Fatalf("unknown deal %v", got)
	}
}

func TestAssignedDealsShowTermsOnlyAndWhatTheVolunteerAlreadyCast(t *testing.T) {
	d := signedDeal(map[string]interface{}{
		"terms": coreBytes("ship it"),
		"casts": []string{"vote:first:v1:fulfilled:siga"},
	})
	h := &Handler{dealStateFile: writeState(t, d)}
	v1 := getJSON(t, h.ListAssignedDeals, "/api/deals/assigned?address=v1", nil)
	v2 := getJSON(t, h.ListAssignedDeals, "/api/deals/assigned?address=v2", nil)
	row := v1["deals"].([]interface{})[0].(map[string]interface{})
	if row["voted"] != "fulfilled" || row["terms"] != "ship it" || row["stage"] != "first" {
		t.Fatalf("%v", row)
	}
	if v2["deals"].([]interface{})[0].(map[string]interface{})["voted"] != "" {
		t.Fatalf("v2 has not voted: %v", v2)
	}
	for _, banned := range []string{"creator", "beneficiary", "node", "amount", "alice", "bob"} {
		if strings.Contains(strings.ToLower(mustJSON(row)), banned) {
			t.Fatalf("a volunteer must not see %q: %v", banned, row)
		}
	}
	if got := getJSON(t, h.ListAssignedDeals, "/api/deals/assigned?address=alice", nil); len(got["deals"].([]interface{})) != 0 {
		t.Fatalf("a party is never assigned: %v", got)
	}
	if got := getJSON(t, h.ListAssignedDeals, "/api/deals/assigned", nil); got["_status"] != float64(400) {
		t.Fatalf("address is required: %v", got)
	}
}

// coreBytes encodes bytes the way Core's serde does: a JSON array of numbers.
func coreBytes(s string) []int {
	out := make([]int, 0, len(s))
	for _, b := range []byte(s) {
		out = append(out, int(b))
	}
	return out
}

func mustJSON(v interface{}) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func TestRosterListsBondsWithMaturityAndWhatIsLeft(t *testing.T) {
	now := uint64(time.Now().Unix())
	bond := func(who string, amount, created uint64, status string) map[string]interface{} {
		return map[string]interface{}{
			"escrow_id": "volunteer-bond:" + who + ":1", "creator": who, "purpose": "volunteer",
			"status": status, "amount": amount, "created_at": created,
		}
	}
	path := writeState(t,
		bond("old", 100_000_000, now-8*86400, "Locked"),
		bond("cut", 90_000_000, now-8*86400, "Locked"),
		bond("tooCut", 40_000_000, now-8*86400, "Locked"),
		bond("fresh", 100_000_000, now-60, "Locked"),
		bond("gone", 100_000_000, now-8*86400, "Released"),
	)
	h := &Handler{dealStateFile: path}
	got := getJSON(t, h.ListBondedVolunteers, "/api/volunteers/roster", nil)
	seated := got["volunteers"].([]interface{})
	if len(seated) != 2 || seated[0] != "cut" || seated[1] != "old" {
		t.Fatalf("only mature bonds above the minimum seat: %v", seated)
	}
	bonds := got["bonds"].([]interface{})
	if len(bonds) != 4 {
		t.Fatalf("every live bond is listed, released ones are not: %v", bonds)
	}
	byAddr := map[string]map[string]interface{}{}
	for _, b := range bonds {
		m := b.(map[string]interface{})
		byAddr[m["address"].(string)] = m
	}
	if byAddr["cut"]["amount"] != float64(90_000_000) || byAddr["cut"]["escrowId"] != "volunteer-bond:cut:1" {
		t.Fatalf("unbond must name what is left: %v", byAddr["cut"])
	}
	if byAddr["fresh"]["seats"] != false || byAddr["fresh"]["seatsAt"] == nil {
		t.Fatalf("a young bond says when it starts to seat: %v", byAddr["fresh"])
	}
	if byAddr["tooCut"]["seats"] != false || byAddr["tooCut"]["seatsAt"] != nil {
		t.Fatalf("a bond below the minimum never seats: %v", byAddr["tooCut"])
	}
	terms := got["terms"].(map[string]interface{})
	if terms["bondUplp"] != float64(100_000_000) || terms["slashUplp"] != float64(10_000_000) {
		t.Fatalf("%v", terms)
	}
}

func TestSignedDealDisputeSettleDoesNotNeedTheGatewayBook(t *testing.T) {
	prev := signedDealAdmit
	admits := 0
	signedDealAdmit = func(h *Handler, tx *blockchain.Transaction) error {
		admits++
		return nil
	}
	t.Cleanup(func() { signedDealAdmit = prev })

	// "escrow-1" is the id dealTxJSON uses.
	state := signedDeal(map[string]interface{}{"escrow_id": "escrow-1"})
	h := &Handler{blockchain: blockchain.NewBlockchain(), dealStateFile: writeState(t, state)}
	raw := dealTxJSON(escrow.TxKindSettle, escrow.PurposeDeal, "PLP", "n", deals.OutcomeFulfilled)
	req := httptest.NewRequest(http.MethodPost, "/api/deals/dispute-settle", bytes.NewBufferString(`{"transaction":`+raw+`}`))
	w := httptest.NewRecorder()
	h.SubmitDealDisputeSettle(w, req)
	if w.Code != http.StatusOK || admits != 1 {
		t.Fatalf("signed deal %d %s", w.Code, w.Body.String())
	}

	legacy := signedDeal(map[string]interface{}{"escrow_id": "escrow-1", "signed_verdicts": false})
	h = &Handler{blockchain: blockchain.NewBlockchain(), dealStateFile: writeState(t, legacy)}
	req = httptest.NewRequest(http.MethodPost, "/api/deals/dispute-settle", bytes.NewBufferString(`{"transaction":`+raw+`}`))
	w = httptest.NewRecorder()
	h.SubmitDealDisputeSettle(w, req)
	if w.Code != http.StatusBadRequest || admits != 1 {
		t.Fatalf("a legacy deal still needs its reveal quorum: %d", w.Code)
	}
}

func TestVolunteerBondTransactionsAreShapedByCoreRules(t *testing.T) {
	prev := signedDealAdmit
	admits := 0
	signedDealAdmit = func(h *Handler, tx *blockchain.Transaction) error { admits++; return nil }
	t.Cleanup(func() { signedDealAdmit = prev })
	h := &Handler{blockchain: blockchain.NewBlockchain()}

	post := func(handler http.HandlerFunc, tx map[string]interface{}) int {
		tx["hash"] = "h"
		tx["from"] = "v1"
		tx["to"] = "v1"
		tx["amount"] = 100
		tx["fee_uplp"] = 1
		tx["nonce"] = 1
		tx["sig_main"] = "sig"
		raw, _ := json.Marshal(tx)
		req := httptest.NewRequest(http.MethodPost, "/", bytes.NewBufferString(`{"transaction":`+string(raw)+`}`))
		w := httptest.NewRecorder()
		handler(w, req)
		return w.Code
	}
	lock := func(id, purpose, asset string) map[string]interface{} {
		return map[string]interface{}{"tx_kind": "escrow_lock", "escrow_id": id, "purpose": purpose, "asset": asset}
	}
	if c := post(h.SubmitVolunteerBond, lock("volunteer-bond:v1:1", "volunteer", "PLP")); c != http.StatusOK {
		t.Fatalf("bond %d", c)
	}
	for name, tx := range map[string]map[string]interface{}{
		"deal purpose": lock("volunteer-bond:v1:1", "deal", "PLP"),
		"foreign id":   lock("deal-9", "volunteer", "PLP"),
		"other asset":  lock("volunteer-bond:v1:1", "volunteer", "Token:USDC"),
	} {
		if c := post(h.SubmitVolunteerBond, tx); c != http.StatusBadRequest {
			t.Fatalf("%s %d", name, c)
		}
	}
	settle := func(outcome string) map[string]interface{} {
		return map[string]interface{}{"tx_kind": "escrow_settle", "escrow_id": "volunteer-bond:v1:1", "purpose": "volunteer", "asset": "PLP", "settle_outcome_key": outcome}
	}
	if c := post(h.SubmitVolunteerUnbond, settle("unbond")); c != http.StatusOK {
		t.Fatalf("unbond %d", c)
	}
	if c := post(h.SubmitVolunteerUnbond, settle("accept")); c != http.StatusBadRequest {
		t.Fatalf("a bond cannot be settled any other way: %d", c)
	}
	if admits != 2 {
		t.Fatalf("admits %d", admits)
	}
}
