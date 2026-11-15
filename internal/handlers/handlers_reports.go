package handlers

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/gorilla/mux"
)

func (h *Handler) OpenMessengerReport(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Category    string `json:"category"`
		Excerpt     string `json:"excerpt"`
		ContentHash string `json:"contentHash"`
		Reporter    string `json:"reporter"`
		Reported    string `json:"reported"`
		OpenBlock   string `json:"openBlock"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		jsonResponse(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON"})
		return
	}
	roster, err := h.volunteers()
	if err != nil {
		jsonResponse(w, http.StatusServiceUnavailable, map[string]string{"error": "volunteer roster unavailable"})
		return
	}
	book, err := h.reports()
	if err != nil {
		jsonResponse(w, http.StatusServiceUnavailable, map[string]string{"error": "report book unavailable"})
		return
	}
	brief, err := book.OpenCase(body.Category, body.Excerpt, body.ContentHash, body.Reporter, body.Reported, body.OpenBlock, roster.Addresses())
	if err != nil {
		jsonResponse(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	jsonResponse(w, http.StatusOK, brief)
}

func (h *Handler) GetMessengerReport(w http.ResponseWriter, r *http.Request) {
	book, err := h.reports()
	if err != nil {
		jsonResponse(w, http.StatusServiceUnavailable, map[string]string{"error": "report book unavailable"})
		return
	}
	brief, ok := book.Brief(mux.Vars(r)["caseId"])
	if !ok {
		jsonResponse(w, http.StatusNotFound, map[string]string{"error": "case not found"})
		return
	}
	jsonResponse(w, http.StatusOK, brief)
}

func (h *Handler) ListMessengerReports(w http.ResponseWriter, r *http.Request) {
	address := strings.TrimSpace(r.URL.Query().Get("address"))
	if address == "" {
		jsonResponse(w, http.StatusBadRequest, map[string]string{"error": "address required"})
		return
	}
	book, err := h.reports()
	if err != nil {
		jsonResponse(w, http.StatusServiceUnavailable, map[string]string{"error": "report book unavailable"})
		return
	}
	jsonResponse(w, http.StatusOK, map[string]interface{}{"cases": book.List(address)})
}

func (h *Handler) CommitMessengerReport(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Key         string `json:"key"`
		VerdictHash string `json:"verdictHash"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		jsonResponse(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON"})
		return
	}
	book, err := h.reports()
	if err != nil {
		jsonResponse(w, http.StatusServiceUnavailable, map[string]string{"error": "report book unavailable"})
		return
	}
	if err := book.Commit(mux.Vars(r)["caseId"], body.Key, body.VerdictHash); err != nil {
		jsonResponse(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	jsonResponse(w, http.StatusOK, map[string]bool{"ok": true})
}

func (h *Handler) RevealMessengerReport(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Key     string `json:"key"`
		Verdict string `json:"verdict"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		jsonResponse(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON"})
		return
	}
	book, err := h.reports()
	if err != nil {
		jsonResponse(w, http.StatusServiceUnavailable, map[string]string{"error": "report book unavailable"})
		return
	}
	caseID := mux.Vars(r)["caseId"]
	before := book.CaseXP(caseID, body.Key)
	if err := book.Reveal(caseID, body.Key, body.Verdict); err != nil {
		jsonResponse(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	gained := book.CaseXP(caseID, body.Key) - before
	if gained > 0 && h.contactEconomy != nil {
		h.contactEconomy.AddXP(body.Key, gained)
	}
	jsonResponse(w, http.StatusOK, map[string]interface{}{"ok": true, "xp": book.CaseXP(caseID, body.Key)})
}

func (h *Handler) MessengerReportRewards(w http.ResponseWriter, r *http.Request) {
	book, err := h.reports()
	if err != nil {
		jsonResponse(w, http.StatusServiceUnavailable, map[string]string{"error": "report book unavailable"})
		return
	}
	address := strings.TrimSpace(r.URL.Query().Get("address"))
	if address == "" {
		jsonResponse(w, http.StatusBadRequest, map[string]string{"error": "address required"})
		return
	}
	jsonResponse(w, http.StatusOK, map[string]interface{}{
		"xp": book.CaseXP(mux.Vars(r)["caseId"], address),
	})
}

func (h *Handler) MessengerReportLimited(w http.ResponseWriter, r *http.Request) {
	address := strings.TrimSpace(r.URL.Query().Get("address"))
	if address == "" {
		jsonResponse(w, http.StatusBadRequest, map[string]string{"error": "address required"})
		return
	}
	book, err := h.reports()
	if err != nil {
		jsonResponse(w, http.StatusServiceUnavailable, map[string]string{"error": "report book unavailable"})
		return
	}
	jsonResponse(w, http.StatusOK, map[string]bool{"limited": book.Limited(address)})
}
