package deals

import (
	"encoding/json"
	"os"
	"sort"
	"strings"
)

// What Core fixes on-chain. The Gateway only reads these, to show a wallet what Core will do.
const (
	PurposeVolunteer = "volunteer"
	PanelSize        = 5

	StageFirst  = "first"
	StageSecond = "second"
	StageAppeal = "appeal"

	// Mirrors of Core constants (modules/escrow/deal.rs), in μPLP and seconds.
	VolunteerBondUplp    = 100_000_000
	VolunteerMinBondUplp = 50_000_000
	VolunteerSlashUplp   = 10_000_000
	VolunteerMaturity    = 7 * 86_400
	VoteWindow           = 3 * 86_400
)

// PanelView is the part of a Core escrow record that tells who may vote and when.
// Core seats the panels and records the votes; the Gateway never picks or changes them.
type PanelView struct {
	EscrowID          string   `json:"escrow_id"`
	Creator           string   `json:"creator"`
	Beneficiary       string   `json:"beneficiary"`
	Node              string   `json:"node"`
	Purpose           string   `json:"purpose"`
	Status            string   `json:"status"`
	Phase             string   `json:"phase"`
	Amount            uint64   `json:"amount"`
	CreatedAt         uint64   `json:"created_at"`
	Terms             []byte   `json:"terms"`
	TermsHash         string   `json:"terms_hash"`
	SignedVerdicts    bool     `json:"signed_verdicts"`
	Complained        bool     `json:"complained"`
	Appealed          bool     `json:"appealed"`
	PanelNoResult     bool     `json:"panel_no_result"`
	PendingOutcome    string   `json:"pending_outcome"`
	PendingDeadline   uint64   `json:"pending_deadline"`
	StallDeadline     uint64   `json:"stall_deadline"`
	PanelDeadline     uint64   `json:"panel_deadline"`
	FirstPanel        []string `json:"first_panel"`
	SecondPanel       []string `json:"second_panel"`
	AppealPanel       []string `json:"appeal_panel"`
	VolunteerMajority []string `json:"volunteer_majority"`
	AppealMajority    []string `json:"appeal_majority"`
	Casts             []string `json:"casts"`
}

// ActiveStage returns the stage whose panel is waiting for votes, and that panel.
// It follows the order Core enforces when it checks a cast or a settle.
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

// Cast is one vote already on chain.
type Cast struct {
	Volunteer string `json:"volunteer"`
	Verdict   string `json:"verdict"`
}

// CastsFor lists the votes on chain for one stage, sorted by volunteer.
func (v PanelView) CastsFor(stage string) []Cast {
	out := []Cast{}
	for _, w := range v.Casts {
		parts := strings.Split(strings.TrimPrefix(w, "vote:"), ":")
		if len(parts) != 4 || parts[0] != stage {
			continue
		}
		out = append(out, Cast{Volunteer: parts[1], Verdict: parts[2]})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Volunteer < out[j].Volunteer })
	return out
}

// TermsText is the exact terms bytes as text.
func (v PanelView) TermsText() string { return string(v.Terms) }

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

// Bond is one volunteer's locked deposit as Core holds it.
type Bond struct {
	Address   string `json:"address"`
	EscrowID  string `json:"escrowId"`
	Amount    uint64 `json:"amount"`
	CreatedAt uint64 `json:"createdAt"`
	// Seats is true when Core would draw this volunteer for a panel right now.
	Seats bool `json:"seats"`
	// SeatsAt is when a bond that does not seat yet will start to (0 when it already does
	// or never will, because it was cut below the minimum).
	SeatsAt uint64 `json:"seatsAt,omitempty"`
}

// Bonds lists live volunteer bonds, sorted by address. With now == 0 age is not judged,
// the same as Core without a clock.
func Bonds(rows []PanelView, now uint64) []Bond {
	out := []Bond{}
	for _, row := range rows {
		if row.Purpose != PurposeVolunteer || row.Status != "Locked" {
			continue
		}
		b := Bond{Address: row.Creator, EscrowID: row.EscrowID, Amount: row.Amount, CreatedAt: row.CreatedAt}
		enough := row.Amount >= VolunteerMinBondUplp
		matures := row.CreatedAt + VolunteerMaturity
		aged := now == 0 || now >= matures
		b.Seats = enough && aged
		if enough && !aged {
			b.SeatsAt = matures
		}
		out = append(out, b)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Address < out[j].Address })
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
