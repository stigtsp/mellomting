package topview

import (
	"strings"
	"testing"
)

// The simulated daemon's worst models come first: chat-large, whose
// agent fails and preempts, and embed-small, cooling down on gpu2; then
// the healthy ones by traffic.
func TestServingOrder(t *testing.T) {
	m, _ := simModel(t)
	var got []string
	for _, g := range servingGroups(m) {
		got = append(got, g.model)
	}
	if strings.Join(got, " ") != "chat-large embed-small chat-fast local-30b" {
		t.Fatalf("order %v", got)
	}
}

// A model keeps a severity for holdSeconds after it recovers, so a row
// does not jump back and forth with each second's load.
func TestServingHold(t *testing.T) {
	m := NewModel(nil)
	m.seq = 100
	if m.holdSeverity("x", sevBad) != sevBad {
		t.Fatal("bad not taken")
	}
	m.seq = 105
	if m.holdSeverity("x", sevOK) != sevBad {
		t.Fatal("recovered at once")
	}
	m.seq = 110
	if m.holdSeverity("x", sevOK) != sevOK {
		t.Fatal("held past holdSeconds")
	}
	if m.holdSeverity("x", sevWarn) != sevWarn {
		t.Fatal("a worse severity waits")
	}
}

// A model with several replicas that does not fit whole is collapsed to
// its worst replica's line, and what fits nowhere is counted.
func TestServingBudget(t *testing.T) {
	m, _ := simModel(t)
	rows, more := servingRows(m, servingGroups(m), 4, true)
	var ids []string
	for _, r := range rows {
		ids = append(ids, r.id)
	}
	want := "model:chat-large replica:chat-large\x00agent-lab-6 replica:chat-large\x00gpu1 model:embed-small"
	if strings.Join(ids, " ") != want || more != 2 {
		t.Fatalf("rows %q, more %d", ids, more)
	}
	var name string
	for _, sg := range rows[3].cells[0].segs {
		name += sg.text
	}
	if !strings.Contains(name, "embed-small → gpu2") || !strings.Contains(name, "of 2") {
		t.Fatalf("collapsed line %q", name)
	}
	if !strings.Contains(servingTitle(m, servingGroups(m), more), "2 more") {
		t.Fatal("title does not count what did not fit")
	}
}

// Enter on a replica opens its server's detail with the model's share of
// it; Enter on a model shows its routing and how sessions were placed.
func TestServingDetail(t *testing.T) {
	m, _ := simModel(t)
	ui := NewUI(Options{})
	ui.Detail = true
	ui.Sel[Overview] = "replica:chat-large\x00agent-lab-6"
	out := Frame(m, ui, 120, 40).String()
	for _, want := range []string{"server agent-lab-6 · serving chat-large", "for chat-large: req/s", "prefix cache: 58%", "preempted "} {
		if !strings.Contains(out, want) {
			t.Fatalf("replica detail lacks %q:\n%s", want, out)
		}
	}
	ui.Sel[Overview] = "model:chat-large"
	out = Frame(m, ui, 120, 40).String()
	if !strings.Contains(out, "routing least-inflight · sessions at home") {
		t.Fatalf("model detail:\n%s", out)
	}
	ui.Sel[Overview] = "model:chat-fast"
	if out = Frame(m, ui, 120, 40).String(); !strings.Contains(out, "routing single") || strings.Contains(out, "sessions at home") {
		t.Fatalf("single model detail:\n%s", out)
	}
}

// A wide but short terminal keeps the tree's columns (REQ/S, TTFB, the
// full model name); only its rows fold up.
func TestServingShortKeepsTree(t *testing.T) {
	m, _ := simModel(t)
	ui := NewUI(Options{})
	ui.Width, ui.Height = 200, 26
	if p := overviewPanels(m, &ui); !p.tree {
		t.Fatalf("200x26 dropped the tree (budget %d)", p.budget)
	}
}
