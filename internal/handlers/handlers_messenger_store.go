package handlers

import (
	"os"
	"strings"

	"platarium-gateway-go/internal/reports"
	"platarium-gateway-go/internal/volunteers"
)

func (h *Handler) volunteers() (*volunteers.Roster, error) {
	if h.volunteerRoster != nil {
		return h.volunteerRoster, nil
	}
	path := strings.TrimSpace(os.Getenv("PLATARIUM_VOLUNTEER_ROSTER_FILE"))
	if path == "" {
		path = "data/volunteers.json"
	}
	roster, err := volunteers.Open(path)
	if err != nil {
		return nil, err
	}
	h.volunteerRoster = roster
	return roster, nil
}

func (h *Handler) reports() (*reports.Book, error) {
	if h.reportBook != nil {
		return h.reportBook, nil
	}
	path := strings.TrimSpace(os.Getenv("PLATARIUM_REPORT_FILE"))
	if path == "" {
		path = "data/messenger-reports.json"
	}
	book, err := reports.Open(path)
	if err != nil {
		return nil, err
	}
	h.reportBook = book
	return book, nil
}
