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

func vote(h *Handler, id, who, stage, verdict, sig string) *httptest.ResponseRecorder {
	body, _ := json.Marshal(map[string]string{"stage": stage, "verdict": verdict, "volunteer": who, "signature": sig})
	req := httptest.NewRequest(http.MethodPost, "/api/deals/"+id+"/votes", bytes.NewReader(body))
	req = mux.SetURLVars(req, map[string]string{"id": id})
	w := httptest.NewRecorder()
	h.SubmitDealVote(w, req)
	return w
}

func listVotes(h *Handler, id string) map[string]interface{} {
	req := httptest.NewRequest(http.MethodGet, "/api/deals/"+id+"/votes", nil)
	req = mux.SetURLVars(req, map[string]string{"id": id})
	w := httptest.NewRecorder()
	h.ListDealVotes(w, req)
	var out map[string]interface{}
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return out
}

func stubVerifier(t *testing.T, accept func(msg map[string]interface{}, sig, pub string) bool) {
	prev := verifyVoteSignature
	verifyVoteSignature = func(h *Handler, msg map[string]interface{}, sig, pub string) (bool, error) {
		return accept(msg, sig, pub), nil
	}
	t.Cleanup(func() { verifyVoteSignature = prev })
}

func TestVoteIsCheckedAgainstTheSeatedPanelAndSignature(t *testing.T) {
	var seen map[string]interface{}
	stubVerifier(t, func(msg map[string]interface{}, sig, pub string) bool {
		seen = msg
		return sig == "good" && pub == "v1"
	})
	h := &Handler{dealStateFile: writeState(t, signedDeal(nil))}

	if w := vote(h, "deal-1", "v1", "first", "fulfilled", "good"); w.Code != http.StatusOK {
		t.Fatalf("seated volunteer %d %s", w.Code, w.Body.String())
	}
	if seen["domain"] != "platarium-deal-vote-v1" || seen["escrow_id"] != "deal-1" ||
		seen["stage"] != "first" || seen["terms_hash"] != "th" || seen["verdict"] != "fulfilled" {
		t.Fatalf("signed message %v", seen)
	}
	cases := []struct{ name, who, stage, verdict, sig string }{
		{"outsider", "mallory", "first", "fulfilled", "good"},
		{"wrong stage", "v2", "appeal", "fulfilled", "good"},
		{"bad signature", "v2", "first", "fulfilled", "forged"},
		{"unknown verdict", "v2", "first", "maybe", "good"},
		{"changed mind", "v1", "first", "not-fulfilled", "good"},
	}
	for _, c := range cases {
		if w := vote(h, "deal-1", c.who, c.stage, c.verdict, c.sig); w.Code != http.StatusBadRequest {
			t.Fatalf("%s: %d %s", c.name, w.Code, w.Body.String())
		}
	}
	if w := vote(h, "deal-1", "v1", "first", "fulfilled", "good"); w.Code != http.StatusOK {
		t.Fatalf("the same vote again is harmless: %d", w.Code)
	}
	if w := vote(h, "nope", "v1", "first", "fulfilled", "good"); w.Code != http.StatusNotFound {
		t.Fatalf("unknown deal %d", w.Code)
	}
}

func TestVotesStayPrivateUntilReleased(t *testing.T) {
	stubVerifier(t, func(map[string]interface{}, string, string) bool { return true })
	path := writeState(t, signedDeal(nil))
	h := &Handler{dealStateFile: path}

	for _, who := range []string{"v1", "v2", "v3"} {
		if w := vote(h, "deal-1", who, "first", "fulfilled", "sig-"+who); w.Code != http.StatusOK {
			t.Fatalf("%s %d %s", who, w.Code, w.Body.String())
		}
	}
	got := listVotes(h, "deal-1")
	if got["released"] != false || len(got["writes"].([]interface{})) != 0 || got["count"].(float64) != 3 {
		t.Fatalf("three of five inside the window must stay hidden: %v", got)
	}

	for _, who := range []string{"v4", "v5"} {
		if w := vote(h, "deal-1", who, "first", "not-fulfilled", "sig-"+who); w.Code != http.StatusOK {
			t.Fatalf("%s %d", who, w.Code)
		}
	}
	got = listVotes(h, "deal-1")
	writes := got["writes"].([]interface{})
	if got["released"] != true || len(writes) != 5 {
		t.Fatalf("a full panel is released: %v", got)
	}
	if writes[0] != "vote:first:v1:fulfilled:sig-v1" || writes[4] != "vote:first:v5:not-fulfilled:sig-v5" {
		t.Fatalf("write format %v", writes)
	}

	// An ended window releases a partial set too.
	late := &Handler{dealStateFile: writeState(t, signedDeal(map[string]interface{}{"panel_deadline": 1}))}
	if w := vote(late, "deal-1", "v1", "first", "fulfilled", "s"); w.Code != http.StatusOK {
		t.Fatalf("%d", w.Code)
	}
	got = listVotes(late, "deal-1")
	if got["released"] != true || len(got["writes"].([]interface{})) != 1 {
		t.Fatalf("window over: %v", got)
	}
}

func TestOnlyTheWaitingPanelCanVote(t *testing.T) {
	stubVerifier(t, func(map[string]interface{}, string, string) bool { return true })
	cases := map[string]map[string]interface{}{
		"legacy deal":     {"signed_verdicts": false},
		"no complaint":    {"complained": false},
		"verdict on file": {"pending_outcome": "dispute-fulfilled"},
		"declared silent": {"panel_no_result": true},
		"closed":          {"status": "Released"},
	}
	for name, patch := range cases {
		h := &Handler{dealStateFile: writeState(t, signedDeal(patch))}
		if w := vote(h, "deal-1", "v1", "first", "fulfilled", "s"); w.Code != http.StatusBadRequest {
			t.Fatalf("%s: %d", name, w.Code)
		}
	}

	second := map[string]interface{}{"second_panel": []string{"w1", "w2", "w3", "w4", "w5"}}
	h := &Handler{dealStateFile: writeState(t, signedDeal(second))}
	if w := vote(h, "deal-1", "v1", "first", "fulfilled", "s"); w.Code != http.StatusBadRequest {
		t.Fatalf("first panel after the second was seated: %d", w.Code)
	}
	if w := vote(h, "deal-1", "w1", "second", "fulfilled", "s"); w.Code != http.StatusOK {
		t.Fatalf("second panel: %d %s", w.Code, w.Body.String())
	}

	appeal := map[string]interface{}{
		"pending_outcome": "dispute-fulfilled", "appealed": true,
		"appeal_panel": []string{"a1", "a2", "a3", "a4", "a5"},
	}
	h = &Handler{dealStateFile: writeState(t, signedDeal(appeal))}
	if w := vote(h, "deal-1", "a1", "appeal", "not-fulfilled", "s"); w.Code != http.StatusOK {
		t.Fatalf("appeal panel: %d %s", w.Code, w.Body.String())
	}
	if w := vote(h, "deal-1", "v1", "first", "fulfilled", "s"); w.Code != http.StatusBadRequest {
		t.Fatalf("first panel during appeal: %d", w.Code)
	}
}

func TestVoteRefusesSecretMaterialAndVotesSurviveRestart(t *testing.T) {
	stubVerifier(t, func(map[string]interface{}, string, string) bool { return true })
	path := writeState(t, signedDeal(nil))
	h := &Handler{dealStateFile: path}
	body := `{"stage":"first","verdict":"fulfilled","volunteer":"v1","signature":"s","mnemonic":"x"}`
	req := httptest.NewRequest(http.MethodPost, "/", bytes.NewBufferString(body))
	req = mux.SetURLVars(req, map[string]string{"id": "deal-1"})
	w := httptest.NewRecorder()
	h.SubmitDealVote(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("mnemonic %d", w.Code)
	}

	if w := vote(h, "deal-1", "v1", "first", "fulfilled", "sig-core:abc"); w.Code != http.StatusOK {
		t.Fatalf("%d", w.Code)
	}
	reopened := &Handler{dealStateFile: path}
	got := reopened.deals().VotesFor("deal-1", "first", []string{"v1"})
	if len(got) != 1 || got[0].Signature != "abc" {
		t.Fatalf("restart lost the vote or kept the transport prefix: %+v", got)
	}
}

func TestPanelAssignmentAndRosterFromCoreState(t *testing.T) {
	path := writeState(t,
		signedDeal(nil),
		map[string]interface{}{"escrow_id": "volunteer-bond:v1:1", "creator": "v1", "purpose": "volunteer", "status": "Locked"},
		map[string]interface{}{"escrow_id": "volunteer-bond:v9:1", "creator": "v9", "purpose": "volunteer", "status": "Released"},
	)
	h := &Handler{dealStateFile: path}

	req := httptest.NewRequest(http.MethodGet, "/api/deals/assigned?address=v3", nil)
	w := httptest.NewRecorder()
	h.ListAssignedDeals(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"escrowId":"deal-1"`) {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	req = httptest.NewRequest(http.MethodGet, "/api/deals/assigned?address=alice", nil)
	w = httptest.NewRecorder()
	h.ListAssignedDeals(w, req)
	if strings.Contains(w.Body.String(), "deal-1") {
		t.Fatalf("a party is never assigned: %s", w.Body.String())
	}

	req = httptest.NewRequest(http.MethodGet, "/api/volunteers/roster", nil)
	w = httptest.NewRecorder()
	h.ListBondedVolunteers(w, req)
	if !strings.Contains(w.Body.String(), `["v1"]`) {
		t.Fatalf("only live bonds count: %s", w.Body.String())
	}

	req = httptest.NewRequest(http.MethodGet, "/api/deals/deal-1/panel", nil)
	req = mux.SetURLVars(req, map[string]string{"id": "deal-1"})
	w = httptest.NewRecorder()
	h.GetDealPanel(w, req)
	if !strings.Contains(w.Body.String(), `"stage":"first"`) || !strings.Contains(w.Body.String(), `"termsHash":"th"`) {
		t.Fatalf("%s", w.Body.String())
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
