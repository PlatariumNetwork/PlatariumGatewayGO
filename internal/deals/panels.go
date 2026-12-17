package deals

import (
	"encoding/json"
	"os"
	"strings"
)

// Escrow purpose and sizes that Core fixes on-chain. The Gateway only reads them.
const (
	PurposeVolunteer = "volunteer"
	PanelSize        = 5

	StageFirst  = "first"
	StageSecond = "second"
	StageAppeal = "appeal"
)

// PanelView is the part of a Core escrow record that tells who may vote and when.
// Core seats the panels; the Gateway never picks or changes them.
type PanelView struct {
	EscrowID          string   `json:"escrow_id"`
	Creator           string   `json:"creator"`
	Beneficiary       string   `json:"beneficiary"`
	Purpose           string   `json:"purpose"`
	Status            string   `json:"status"`
	Phase             string   `json:"phase"`
	TermsHash         string   `json:"terms_hash"`
	SignedVerdicts    bool     `json:"signed_verdicts"`
	Complained        bool     `json:"complained"`
	Appealed          bool     `json:"appealed"`
	PanelNoResult     bool     `json:"panel_no_result"`
	PendingOutcome    string   `json:"pending_outcome"`
	PanelDeadline     uint64   `json:"panel_deadline"`
	FirstPanel        []string `json:"first_panel"`
	SecondPanel       []string `json:"second_panel"`
	AppealPanel       []string `json:"appeal_panel"`
	VolunteerMajority []string `json:"volunteer_majority"`
	AppealMajority    []string `json:"appeal_majority"`
}

// ActiveStage returns the stage whose panel is waiting for votes, and that panel.
// It follows the order Core enforces when it checks a settle.
func (v PanelView) ActiveStage() (string, []string, bool) {
	if !v.SignedVerdicts || v.Purpose != "deal" || v.Status != "Locked" {
		return "", nil, false
	}
	if v.Appealed {
		if len(v.AppealPanel) > 0 && len(v.AppealMajority) == 0 {
			return StageAppeal, v.AppealPanel, true
		}
		return "", nil, false
	}
	if !v.Complained || v.PendingOutcome != "" || v.PanelNoResult {
		return "", nil, false
	}
	if len(v.SecondPanel) > 0 {
		return StageSecond, v.SecondPanel, true
	}
	if len(v.FirstPanel) > 0 {
		return StageFirst, v.FirstPanel, true
	}
	return "", nil, false
}

// LoadPanelViews reads every escrow in a Core state file.
func LoadPanelViews(path string) ([]PanelView, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var file struct {
		EscrowsJSON []string `json:"escrows_json"`
	}
	if err := json.Unmarshal(raw, &file); err != nil {
		return nil, err
	}
	out := make([]PanelView, 0, len(file.EscrowsJSON))
	for _, js := range file.EscrowsJSON {
		var row PanelView
		if err := json.Unmarshal([]byte(js), &row); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, nil
}

// PanelByID finds one deal.
func PanelByID(rows []PanelView, id string) (PanelView, bool) {
	id = strings.TrimSpace(id)
	for _, row := range rows {
		if row.EscrowID == id && row.Purpose == "deal" {
			return row, true
		}
	}
	return PanelView{}, false
}

// VolunteerRoster lists addresses holding a live bond, sorted.
func VolunteerRoster(rows []PanelView) []string {
	seen := map[string]struct{}{}
	out := []string{}
	for _, row := range rows {
		if row.Purpose != PurposeVolunteer || row.Status != "Locked" {
			continue
		}
		if _, ok := seen[row.Creator]; ok {
			continue
		}
		seen[row.Creator] = struct{}{}
		out = append(out, row.Creator)
	}
	sortStrings(out)
	return out
}

// AssignedTo lists open deals where address sits on the panel that is waiting for votes.
func AssignedTo(rows []PanelView, address string) []PanelView {
	address = strings.TrimSpace(address)
	out := []PanelView{}
	for _, row := range rows {
		_, panel, ok := row.ActiveStage()
		if !ok {
			continue
		}
		for _, p := range panel {
			if p == address {
				out = append(out, row)
				break
			}
		}
	}
	return out
}
