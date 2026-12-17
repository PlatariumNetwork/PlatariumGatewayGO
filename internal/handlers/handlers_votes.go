package handlers

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"platarium-gateway-go/internal/blockchain"
	"platarium-gateway-go/internal/deals"
	"platarium-gateway-go/internal/escrow"

	"github.com/gorilla/mux"
)

const volunteerBondPrefix = "volunteer-bond:"

// verifyVoteSignature checks a volunteer's signature with their own key. Tests replace it.
var verifyVoteSignature = func(h *Handler, msg map[string]interface{}, sig, pub string) (bool, error) {
	if h.rustCore == nil {
		return false, errCoreUnavailable
	}
	return h.rustCore.VerifySignature(msg, sig, pub)
}

type coreUnavailable struct{}

func (coreUnavailable) Error() string { return "core unavailable" }

var errCoreUnavailable error = coreUnavailable{}

func (h *Handler) panelRows() ([]deals.PanelView, int, string) {
	path := h.coreStatePath()
	if path == "" {
		return nil, http.StatusServiceUnavailable, "core state unavailable"
	}
	rows, err := deals.LoadPanelViews(path)
	if err != nil {
		return nil, http.StatusBadRequest, err.Error()
	}
	return rows, 0, ""
}

// dealUsesSignedVerdicts reports whether Core checks this deal's verdicts itself.
func (h *Handler) dealUsesSignedVerdicts(escrowID string) bool {
	rows, code, _ := h.panelRows()
	if code != 0 {
		return false
	}
	row, ok := deals.PanelByID(rows, escrowID)
	return ok && row.SignedVerdicts
}

// GetDealPanel GET /api/deals/{id}/panel: who is seated, for which stage, until when.
func (h *Handler) GetDealPanel(w http.ResponseWriter, r *http.Request) {
	rows, code, msg := h.panelRows()
	if code != 0 {
		jsonResponse(w, code, map[string]string{"error": msg})
		return
	}
	row, ok := deals.PanelByID(rows, mux.Vars(r)["id"])
	if !ok {
		jsonResponse(w, http.StatusNotFound, map[string]string{"error": "deal not found"})
		return
	}
	stage, panel, active := row.ActiveStage()
	jsonResponse(w, http.StatusOK, map[string]interface{}{
		"escrowId":       row.EscrowID,
		"signedVerdicts": row.SignedVerdicts,
		"active":         active,
		"stage":          stage,
		"panel":          panel,
		"deadline":       row.PanelDeadline,
		"termsHash":      row.TermsHash,
		"phase":          row.Phase,
	})
}

// SubmitDealVote POST /api/deals/{id}/votes stores one volunteer's signed verdict.
// The volunteer signs with their own key; the Gateway cannot make or change a vote.
func (h *Handler) SubmitDealVote(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Stage        string `json:"stage"`
		Verdict      string `json:"verdict"`
		Volunteer    string `json:"volunteer"`
		Signature    string `json:"signature"`
		Mnemonic     string `json:"mnemonic"`
		Alphanumeric string `json:"alphanumeric"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		jsonResponse(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON"})
		return
	}
	if strings.TrimSpace(body.Mnemonic) != "" || strings.TrimSpace(body.Alphanumeric) != "" {
		jsonResponse(w, http.StatusBadRequest, map[string]string{"error": "mnemonic is not accepted"})
		return
	}
	body.Volunteer = strings.TrimSpace(body.Volunteer)
	body.Signature = strings.TrimPrefix(strings.TrimSpace(body.Signature), "sig-core:")
	if !deals.ValidVerdict(body.Verdict) || body.Volunteer == "" || body.Signature == "" {
		jsonResponse(w, http.StatusBadRequest, map[string]string{"error": "verdict, volunteer and signature required"})
		return
	}
	rows, code, msg := h.panelRows()
	if code != 0 {
		jsonResponse(w, code, map[string]string{"error": msg})
		return
	}
	id := mux.Vars(r)["id"]
	row, ok := deals.PanelByID(rows, id)
	if !ok {
		jsonResponse(w, http.StatusNotFound, map[string]string{"error": "deal not found"})
		return
	}
	stage, panel, active := row.ActiveStage()
	if !active {
		jsonResponse(w, http.StatusBadRequest, map[string]string{"error": "no panel is waiting for votes"})
		return
	}
	if body.Stage != stage {
		jsonResponse(w, http.StatusBadRequest, map[string]string{"error": "this vote is for another stage"})
		return
	}
	seated := false
	for _, p := range panel {
		if p == body.Volunteer {
			seated = true
			break
		}
	}
	if !seated {
		jsonResponse(w, http.StatusBadRequest, map[string]string{"error": "volunteer is not on this panel"})
		return
	}
	good, err := verifyVoteSignature(h, deals.VoteMessage(id, stage, row.TermsHash, body.Verdict), body.Signature, body.Volunteer)
	if err != nil || !good {
		jsonResponse(w, http.StatusBadRequest, map[string]string{"error": "invalid vote signature"})
		return
	}
	vote := deals.SignedVote{EscrowID: id, Stage: stage, Volunteer: body.Volunteer, Verdict: body.Verdict, Signature: body.Signature}
	if err := h.deals().AddVote(vote); err != nil {
		jsonResponse(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	jsonResponse(w, http.StatusOK, map[string]interface{}{"ok": true, "stage": stage})
}

// ListDealVotes GET /api/deals/{id}/votes returns the `writes` entries a party puts into a
// settle transaction. Nothing is shown before the whole panel has voted or the window ended.
func (h *Handler) ListDealVotes(w http.ResponseWriter, r *http.Request) {
	rows, code, msg := h.panelRows()
	if code != 0 {
		jsonResponse(w, code, map[string]string{"error": msg})
		return
	}
	id := mux.Vars(r)["id"]
	row, ok := deals.PanelByID(rows, id)
	if !ok {
		jsonResponse(w, http.StatusNotFound, map[string]string{"error": "deal not found"})
		return
	}
	stage, panel, active := row.ActiveStage()
	if !active {
		jsonResponse(w, http.StatusOK, map[string]interface{}{"active": false, "released": false, "writes": []string{}})
		return
	}
	votes := h.deals().VotesFor(id, stage, panel)
	released := deals.VotesReleased(len(votes), len(panel), row.PanelDeadline, uint64(time.Now().Unix()))
	writes := []string{}
	if released {
		for _, v := range votes {
			writes = append(writes, v.Write())
		}
	}
	jsonResponse(w, http.StatusOK, map[string]interface{}{
		"active":   true,
		"stage":    stage,
		"count":    len(votes),
		"panel":    len(panel),
		"deadline": row.PanelDeadline,
		"released": released,
		"writes":   writes,
	})
}

// ListAssignedDeals GET /api/deals/assigned?address= lists deals where this wallet must vote.
func (h *Handler) ListAssignedDeals(w http.ResponseWriter, r *http.Request) {
	address := strings.TrimSpace(r.URL.Query().Get("address"))
	if address == "" {
		jsonResponse(w, http.StatusBadRequest, map[string]string{"error": "address required"})
		return
	}
	rows, code, msg := h.panelRows()
	if code != 0 {
		jsonResponse(w, code, map[string]string{"error": msg})
		return
	}
	out := []map[string]interface{}{}
	for _, row := range deals.AssignedTo(rows, address) {
		stage, _, _ := row.ActiveStage()
		out = append(out, map[string]interface{}{
			"escrowId":  row.EscrowID,
			"stage":     stage,
			"deadline":  row.PanelDeadline,
			"termsHash": row.TermsHash,
		})
	}
	jsonResponse(w, http.StatusOK, map[string]interface{}{"deals": out})
}

// ListBondedVolunteers GET /api/volunteers/roster reads the on-chain roster from Core state.
func (h *Handler) ListBondedVolunteers(w http.ResponseWriter, r *http.Request) {
	rows, code, msg := h.panelRows()
	if code != 0 {
		jsonResponse(w, code, map[string]string{"error": msg})
		return
	}
	jsonResponse(w, http.StatusOK, map[string]interface{}{"volunteers": deals.VolunteerRoster(rows)})
}

// SubmitVolunteerBond POST /api/volunteers/lock admits a Core-signed bond lock.
// Core checks the amount, the id and that the address holds one live bond.
func (h *Handler) SubmitVolunteerBond(w http.ResponseWriter, r *http.Request) {
	h.admitVolunteerTx(w, r, escrow.TxKindLock)
}

// SubmitVolunteerUnbond POST /api/volunteers/unbond admits a Core-signed bond release.
func (h *Handler) SubmitVolunteerUnbond(w http.ResponseWriter, r *http.Request) {
	h.admitVolunteerTx(w, r, escrow.TxKindSettle)
}

func (h *Handler) admitVolunteerTx(w http.ResponseWriter, r *http.Request, kind string) {
	var body signedDealBody
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		jsonResponse(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON"})
		return
	}
	if msg := rejectSecretMaterial(body); msg != "" {
		jsonResponse(w, http.StatusBadRequest, map[string]string{"error": msg})
		return
	}
	tx, err := parseSignedEscrowTx(string(body.Transaction), kind)
	if err != nil {
		jsonResponse(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if err := checkVolunteerTx(tx, kind); err != "" {
		jsonResponse(w, http.StatusBadRequest, map[string]string{"error": err})
		return
	}
	if err := signedDealAdmit(h, tx); err != nil {
		jsonResponse(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	jsonResponse(w, http.StatusOK, map[string]interface{}{"success": true, "escrowId": tx.EscrowID, "hash": tx.Hash})
}

func checkVolunteerTx(tx *blockchain.Transaction, kind string) string {
	if tx.Type != kind || tx.Purpose != deals.PurposeVolunteer {
		return "signed tx must use purpose volunteer"
	}
	if !strings.HasPrefix(tx.EscrowID, volunteerBondPrefix) {
		return "bond id must start with " + volunteerBondPrefix
	}
	if tx.Asset != "PLP" {
		return "bond asset must be PLP"
	}
	if kind == escrow.TxKindSettle && tx.SettleOutcomeKey != "unbond" {
		return "only unbond is allowed on a bond"
	}
	return ""
}
