package handlers

import (
	"encoding/json"
	"log"
	"net/http"
	"os"
	"strings"

	"platarium-gateway-go/internal/blocks"
)

func ensureBlocks(h *Handler) {
	if _, err := h.blocks(); err != nil {
		log.Printf("[WARN] block list: %v", err)
	}
}

func (h *Handler) blocks() (*blocks.Book, error) {
	if h.blockBook != nil {
		return h.blockBook, nil
	}
	path := strings.TrimSpace(os.Getenv("PLATARIUM_BLOCK_FILE"))
	if path == "" {
		path = "data/blocks.json"
	}
	book, err := blocks.Open(path)
	if err != nil {
		return nil, err
	}
	h.blockBook = book
	if h.wsServer != nil {
		h.wsServer.SetBlocks(book)
	}
	return book, nil
}

func (h *Handler) BlockAddress(w http.ResponseWriter, r *http.Request) {
	h.mutateBlock(w, r, true)
}

func (h *Handler) UnblockAddress(w http.ResponseWriter, r *http.Request) {
	h.mutateBlock(w, r, false)
}

func (h *Handler) mutateBlock(w http.ResponseWriter, r *http.Request, block bool) {
	var body struct {
		Address string `json:"address"`
		Blocked string `json:"blocked"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		jsonResponse(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON"})
		return
	}
	book, err := h.blocks()
	if err != nil {
		jsonResponse(w, http.StatusServiceUnavailable, map[string]string{"error": "block list unavailable"})
		return
	}
	var opErr error
	if block {
		opErr = book.Block(body.Address, body.Blocked)
	} else {
		opErr = book.Unblock(body.Address, body.Blocked)
	}
	if opErr != nil {
		jsonResponse(w, http.StatusBadRequest, map[string]string{"error": opErr.Error()})
		return
	}
	jsonResponse(w, http.StatusOK, map[string]interface{}{"blocked": book.List(body.Address)})
}

func (h *Handler) ListBlocks(w http.ResponseWriter, r *http.Request) {
	address := strings.TrimSpace(r.URL.Query().Get("address"))
	if address == "" {
		jsonResponse(w, http.StatusBadRequest, map[string]string{"error": "address required"})
		return
	}
	book, err := h.blocks()
	if err != nil {
		jsonResponse(w, http.StatusServiceUnavailable, map[string]string{"error": "block list unavailable"})
		return
	}
	jsonResponse(w, http.StatusOK, map[string]interface{}{"blocked": book.List(address)})
}
