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

// GetDealPanel GET /api/deals/{id}/panel tells a wallet where a deal's dispute stands:
// who is seated, for which stage, until when, and which votes Core already holds.
// Votes are cast with a signed tx straight to Core; the Gateway only reports them.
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
	casts := []deals.Cast{}
	if active {
		casts = row.CastsFor(stage)
	}
	jsonResponse(w, http.StatusOK, map[string]interface{}{
		"escrowId":        row.EscrowID,
		"signedVerdicts":  row.SignedVerdicts,
		"status":          row.Status,
		"phase":           row.Phase,
		"active":          active,
		"stage":           stage,
		"panel":           panel,
		"casts":           casts,
		"deadline":        row.PanelDeadline,
		"termsHash":       row.TermsHash,
		"terms":           row.TermsText(),
		"amount":          row.Amount,
		"creator":         row.Creator,
		"beneficiary":     row.Beneficiary,
		"node":            row.Node,
		"complained":      row.Complained,
		"appealed":        row.Appealed,
		"panelNoResult":   row.PanelNoResult,
		"secondSeated":    len(row.SecondPanel) > 0,
		"pendingOutcome":  row.PendingOutcome,
		"pendingDeadline": row.PendingDeadline,
		"stallDeadline":   row.StallDeadline,
		"serverTime":      time.Now().Unix(),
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
		voted := ""
		for _, c := range row.CastsFor(stage) {
			if c.Volunteer == address {
				voted = c.Verdict
			}
		}
		// A volunteer sees the terms only: no parties, no amount.
		out = append(out, map[string]interface{}{
			"escrowId":  row.EscrowID,
			"stage":     stage,
			"deadline":  row.PanelDeadline,
			"termsHash": row.TermsHash,
			"terms":     row.TermsText(),
			"voted":     voted,
		})
	}
	jsonResponse(w, http.StatusOK, map[string]interface{}{"deals": out, "serverTime": time.Now().Unix()})
}

// ListBondedVolunteers GET /api/volunteers/roster reads volunteer bonds from Core state.
// `volunteers` are the addresses Core would seat now. `bonds` is every live bond, with the
// id and what is left in it, which is what an unbond has to name.
func (h *Handler) ListBondedVolunteers(w http.ResponseWriter, r *http.Request) {
	rows, code, msg := h.panelRows()
	if code != 0 {
		jsonResponse(w, code, map[string]string{"error": msg})
		return
	}
	now := uint64(time.Now().Unix())
	bonds := deals.Bonds(rows, now)
	seated := []string{}
	for _, b := range bonds {
		if b.Seats {
			seated = append(seated, b.Address)
		}
	}
	jsonResponse(w, http.StatusOK, map[string]interface{}{
		"volunteers": seated,
		"bonds":      bonds,
		"terms": map[string]interface{}{
			"bondUplp":     deals.VolunteerBondUplp,
			"minBondUplp":  deals.VolunteerMinBondUplp,
			"slashUplp":    deals.VolunteerSlashUplp,
			"maturitySecs": deals.VolunteerMaturity,
			"voteWindow":   deals.VoteWindow,
		},
		"serverTime": now,
	})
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
	if msg := checkVolunteerTx(tx, kind); msg != "" {
		jsonResponse(w, http.StatusBadRequest, map[string]string{"error": msg})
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
