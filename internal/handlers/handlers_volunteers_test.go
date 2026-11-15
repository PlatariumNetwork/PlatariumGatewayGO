package handlers

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"platarium-gateway-go/internal/volunteers"
)

func TestBondVolunteerRejectsSecretsAndUnsignedJoins(t *testing.T) {
	h := &Handler{volunteerRoster: seedRoster(t, nil)}
	lock := "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	post := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/volunteers/bond", bytes.NewBufferString(body))
		w := httptest.NewRecorder()
		h.BondVolunteer(w, req)
		return w
	}
	if w := post(`{"address":"PxV","lockTxHash":"` + lock + `","mnemonic":"abandon abandon"}`); w.Code != http.StatusBadRequest {
		t.Fatalf("mnemonic %d %s", w.Code, w.Body.String())
	}
	if w := post(`{"address":"PxV","lockTxHash":"short","signature":"sig-core:aa"}`); w.Code != http.StatusBadRequest {
		t.Fatalf("hash %d", w.Code)
	}
	if w := post(`{"address":"PxV","lockTxHash":"` + lock + `"}`); w.Code != http.StatusBadRequest {
		t.Fatalf("unsigned %d", w.Code)
	}
	if w := post(`{"address":"PxV","lockTxHash":"` + lock + `","signature":"sig-core:aa"}`); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("core %d %s", w.Code, w.Body.String())
	}
	roster, err := h.volunteers()
	if err != nil {
		t.Fatal(err)
	}
	if len(roster.Addresses()) != 0 {
		t.Fatal("unsigned bond was stored")
	}
}

func seedRoster(t *testing.T, addresses []string) *volunteers.Roster {
	t.Helper()
	roster, err := volunteers.Open(filepath.Join(t.TempDir(), "volunteers.json"))
	if err != nil {
		t.Fatal(err)
	}
	lock := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	for _, addr := range addresses {
		if err := roster.Bond(addr, lock, 1); err != nil {
			t.Fatal(err)
		}
	}
	return roster
}

func TestHex64(t *testing.T) {
	if hex64("abcd") || !hex64("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa") {
		t.Fatal("hex64")
	}
}
