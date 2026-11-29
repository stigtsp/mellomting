package topview

import (
	"io"
	"strconv"
	"time"

	"mellomting/internal/topview/term"
	"mellomting/internal/usagehist"
)

// View is one screen of top.
type View int

// Views, in tab order; the number key selects each (1 is Overview).
const (
	Overview View = iota
	Keys
	Models
	Servers
	Requests
	Usage
	Logs
	numViews
)

// pageKeys are the number keys that select a page.
var pageKeys = "1-" + strconv.Itoa(int(numViews))

var viewNames = [numViews]string{"Overview", "Keys", "Models", "Servers", "Requests", "Usage", "Logs"}

func (v View) String() string {
	if v >= 0 && v < numViews {
		return viewNames[v]
	}
	return "?"
}

// Options configure Run and Plain.
type Options struct {
	Redact bool
	// Simulated marks every frame as made up, for --simulate.
	Simulated bool
	NoColor   bool
	// Color lets Plain mark headings and attention lines, for --once on
	// a terminal; never set for a pipe.
	Color    bool
	Interval time.Duration
	// Rows bounds the requests Plain prints; 0 prints all.
	Rows int
	// Usage is the accounting history, or nil with UsageErr saying why.
	Usage    *usagehist.History
	UsageErr string
	// In is the terminal's input.
	In  io.Reader
	Loc *time.Location
}

// sortModes are each view's sort orders; s cycles them. "name" sorts
// ascending, everything else largest first.
var sortModes = [numViews][]string{
	Keys:     {"refused", "inflight", "req/s", "tokens", "name"},
	Models:   {"req/s", "tokens", "failed", "name"},
	Servers:  {"load", "req/s", "failed", "name"},
	Requests: {"age", "phase", "key", "bytes"},
	Usage:    {"tokens 7d", "tokens 24h", "tokens 1h", "name"},
}

func sortIndex(v View, name string) int {
	for i, n := range sortModes[v] {
		if n == name {
			return i
		}
	}
	return 0
}

var usageDims = [...]string{"keys", "models", "servers"}

// usageHeads name the first Usage column by dimension.
var usageHeads = [...]string{"KEY", "MODEL", "SERVER"}

// UIState is what the operator has chosen: view, selection, sort,
// filter. It holds no data; Frame draws a Model through it.
type UIState struct {
	View View
	// Sel is each view's selected item, by ID, so it follows the item
	// as rows reorder.
	Sel       [numViews]string
	Detail    bool
	Sort      [numViews]int
	Filter    string
	Filtering bool
	Redact    bool
	Paused    bool
	Help      int // the help page shown, from 1; 0 is none
	Simulated bool
	NoColor   bool
	UsageDim  int
	UsageDays bool // Usage lists days rather than names
	Finished  bool // Requests lists the last to finish rather than those in flight
	LogLevel  int  // which records Logs shows; see logLevels
	LogFollow bool // Logs keeps the newest record selected
	AttnAll   bool // Overview shows every Attention line that fits
	// Height is the terminal height of the last frame; it sets page
	// size and how many items Overview lists.
	Height int
	Quit   bool
}

// NewUI opens on the Overview dashboard.
func NewUI(opt Options) UIState {
	return UIState{View: Overview, Redact: opt.Redact, Simulated: opt.Simulated, NoColor: opt.NoColor, Height: 40, LogFollow: true, LogLevel: defaultLogLevel}
}

const maxFilter = 40

// handle applies one key press.
func (ui *UIState) handle(k term.Key, m *Model) {
	if k.Code == term.CtrlC {
		ui.Quit = true
		return
	}
	if ui.Help > 0 {
		if k.Code == term.Enter && ui.Help < len(helpPages(ui.Height)) {
			ui.Help++
		} else {
			ui.Help = 0
		}
		return
	}
	if ui.Filtering {
		switch k.Code {
		case term.Rune:
			if len([]rune(ui.Filter)) < maxFilter {
				ui.Filter += string(k.Rune)
			}
		case term.Backspace:
			if r := []rune(ui.Filter); len(r) > 0 {
				ui.Filter = string(r[:len(r)-1])
			}
		case term.Enter:
			ui.Filtering = false
		case term.Esc:
			ui.Filtering, ui.Filter = false, ""
		// The selection moves while typing, so the match can be picked
		// without first ending the filter.
		case term.Up:
			ui.move(m, -1)
		case term.Down:
			ui.move(m, 1)
		case term.PgUp:
			ui.move(m, -ui.page())
		case term.PgDn:
			ui.move(m, ui.page())
		}
		return
	}
	switch k.Code {
	case term.Up:
		ui.move(m, -1)
	case term.Down:
		ui.move(m, 1)
	case term.PgUp:
		ui.move(m, -ui.page())
	case term.PgDn:
		ui.move(m, ui.page())
	case term.Home:
		ui.move(m, -1<<30)
	case term.End:
		ui.move(m, 1<<30)
	case term.Enter:
		// Pin the detail to the row shown selected, which may only be
		// the first by default, so it does not follow whatever is first.
		if rows := viewRows(m, ui); len(rows) > 0 {
			// An Attention line about the log opens the log there.
			if r := rows[ui.selected(rows)]; r.ref == "logs:error" || r.ref == "logs:warn" {
				ui.setView(Logs)
				ui.LogLevel, ui.LogFollow = 3, true
				if r.ref == "logs:warn" {
					ui.LogLevel = 2
				}
				return
			}
			ui.Sel[ui.View] = rows[ui.selected(rows)].id
			ui.Detail = true
			if ui.View == Logs {
				ui.LogFollow = false // the detail stays on this record
			}
		}
	case term.Esc:
		if ui.Filter != "" {
			ui.Filter = ""
		} else {
			ui.Detail = false
		}
	case term.Left:
		ui.setView((ui.View + numViews - 1) % numViews)
	case term.Right, term.Tab:
		ui.setView((ui.View + 1) % numViews)
	case term.Rune:
		switch r := k.Rune; {
		case r >= '1' && r < '1'+rune(numViews):
			ui.setView(View(r - '1'))
		case r == 'k':
			ui.move(m, -1)
		case r == 'j':
			ui.move(m, 1)
		case r == 'h':
			ui.setView((ui.View + numViews - 1) % numViews)
		case r == 'l':
			ui.setView((ui.View + 1) % numViews)
		case r == 'q':
			ui.Quit = true
		case r == 's':
			if n := len(sortModes[ui.View]); n > 0 {
				ui.Sort[ui.View] = (ui.Sort[ui.View] + 1) % n
			}
		case r == 'd' && ui.View == Usage:
			ui.UsageDim = (ui.UsageDim + 1) % len(usageDims)
			if !ui.UsageDays {
				ui.Detail = false // the rows are other names; a day stays the day
			}
		case r == 'f' && ui.View == Requests:
			ui.Finished = !ui.Finished
			ui.Detail = false
		case r == 'v' && ui.View == Logs:
			ui.LogLevel = (ui.LogLevel + 1) % len(logLevels)
		case r == 'F' && ui.View == Logs:
			ui.LogFollow, ui.Detail = true, false
		case r == '=' && ui.View == Logs:
			ui.filterToRequest(m)
		case r == 'w' && ui.View == Usage:
			ui.UsageDays = !ui.UsageDays
			ui.Detail = false
		case r == '/':
			ui.Filtering, ui.Filter = true, ""
		case r == 'r':
			ui.Redact = !ui.Redact
		case r == 'p':
			ui.Paused = !ui.Paused
		case r == 'a' && ui.View == Overview:
			ui.AttnAll = !ui.AttnAll
		case r == '?':
			ui.Help = 1
		}
	}
}

func (ui *UIState) setView(v View) {
	if v != ui.View {
		ui.View, ui.Detail, ui.Filter = v, false, ""
	}
}

func (ui *UIState) page() int { return max(ui.Height-14, 5) }

func (ui *UIState) move(m *Model, by int) {
	rows := viewRows(m, ui)
	if len(rows) == 0 {
		return
	}
	i := min(max(ui.selected(rows)+by, 0), len(rows)-1)
	ui.Sel[ui.View] = rows[i].id
	if ui.View == Logs {
		// Reaching the newest record follows again, as in less +F.
		ui.LogFollow = i == len(rows)-1
	}
}

// selected is the index of the row shown selected: the newest while
// Logs follows, else the chosen row, else the first.
func (ui *UIState) selected(rows []row) int {
	if ui.View == Logs && ui.LogFollow && len(rows) > 0 {
		return len(rows) - 1
	}
	if ui.View == Logs {
		return logSelIndex(rows, ui.Sel[Logs])
	}
	return selIndex(rows, ui.Sel[ui.View])
}

// logSelIndex is the selected log line's index or, when it is hidden by
// the level or trimmed, the nearest line before it, so a paused reader
// stays where they were rather than jumping to the oldest.
func logSelIndex(rows []row, id string) int {
	seq, err := strconv.ParseUint(id, 10, 64)
	if err != nil {
		return selIndex(rows, id)
	}
	at := 0
	for i, r := range rows {
		s, _ := strconv.ParseUint(r.id, 10, 64)
		if s > seq {
			break
		}
		at = i
	}
	return at
}

// selIndex is the selected row's index, or 0 when the item is gone.
func selIndex(rows []row, id string) int {
	for i, r := range rows {
		if r.id == id {
			return i
		}
	}
	return 0
}
