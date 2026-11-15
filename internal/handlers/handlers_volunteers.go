package handlers

import (
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"
	"time"
)

// BondVolunteer records a wallet on the shared panel after a core signature.
// The recovery phrase is refused. The lock hash is the bond escrow.
func (h *Handler) BondVolunteer(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Address      string `json:"address"`
		LockTxHash   string `json:"lockTxHash"`
		Signature    string `json:"signature"`
		PublicKey    string `json:"publicKey"`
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
	body.Address = strings.TrimSpace(body.Address)
	body.LockTxHash = strings.TrimSpace(body.LockTxHash)
	if body.Address == "" || !hex64(body.LockTxHash) {
		jsonResponse(w, http.StatusBadRequest, map[string]string{"error": "address and lock hash required"})
		return
	}
	if !strings.HasPrefix(body.Signature, "sig-core:") {
		jsonResponse(w, http.StatusBadRequest, map[string]string{"error": "signature required"})
		return
	}
	if h.rustCore == nil {
		jsonResponse(w, http.StatusServiceUnavailable, map[string]string{"error": "core unavailable"})
		return
	}
	pub := strings.TrimSpace(body.PublicKey)
	if pub == "" {
		pub = body.Address
	}
	ok, err := h.rustCore.VerifySignature(map[string]interface{}{
		"type":       "volunteer_bond",
		"address":    body.Address,
		"lockTxHash": body.LockTxHash,
	}, strings.TrimPrefix(body.Signature, "sig-core:"), pub)
	if err != nil || !ok {
		jsonResponse(w, http.StatusBadRequest, map[string]string{"error": "invalid bond signature"})
		return
	}
	roster, err := h.volunteers()
	if err != nil {
		jsonResponse(w, http.StatusServiceUnavailable, map[string]string{"error": "volunteer roster unavailable"})
		return
	}
	if err := roster.Bond(body.Address, body.LockTxHash, time.Now().Unix()); err != nil {
		jsonResponse(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	jsonResponse(w, http.StatusOK, map[string]bool{"ok": true})
}

func hex64(s string) bool {
	if len(s) != 64 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}
