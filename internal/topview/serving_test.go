package topview

import (
	"strings"
	"testing"
)

// Models are listed by name whatever their load, so rows hold still as
// traffic moves.
func TestServingOrder(t *testing.T) {
	m, _ := simModel(t)
	var got []string
	for _, g := range servingGroups(m) {
		got = append(got, g.model)
	}
	if strings.Join(got, " ") != "chat-fast chat-large embed-small local-30b" {
		t.Fatalf("order %v", got)
	}
}

// Leftover lines open models in order: chat-large fits whole, then
// embed-small does not and stays folded, naming its cooling server.
func TestServingBudget(t *testing.T) {
	m, _ := simModel(t)
	rows, more := servingRows(m, servingGroups(m), 6)
	var ids []string
	for _, r := range rows {
		ids = append(ids, r.id)
	}
	want := "model:chat-fast model:chat-large replica:chat-large\x00connector-lab-6 replica:chat-large\x00gpu1 model:embed-small"
	want += " model:local-30b"
	if strings.Join(ids, " ") != want || more != 0 {
		t.Fatalf("rows %q, more %d", ids, more)
	}
	var name string
	for _, sg := range rows[4].cells[0].segs {
		name += sg.text
	}
	if name != "embed-small ×2" {
		t.Fatalf("collapsed line %q", name)
	}
	if st := rows[4].cells[len(rows[4].cells)-1].text; st != "33 fail/m · 1 cooling" {
		t.Fatalf("collapsed state %q", st)
	}
	if _, more := servingRows(m, servingGroups(m), 3); more != 1 || !strings.Contains(servingTitle(m, servingGroups(m), more), "1 more") {
		t.Fatal("title does not count what did not fit")
	}
}

// Enter on a replica opens its server's detail with the model's share of
// it; Enter on a model shows its routing and how sessions were placed.
func TestServingDetail(t *testing.T) {
	m, _ := simModel(t)
	ui := NewUI(Options{})
	ui.Detail = true
	// A server that serves only this model shows its own detail; a shared
	// one leads with the model's share of it.
	ui.Sel[Overview] = "replica:chat-large\x00connector-lab-6"
	out := Frame(m, ui, 120, 40).String()
	for _, want := range []string{"backend connector-lab-6 · serving chat-large", "LOAD", "prefix cache 58%", "preempted "} {
		if !strings.Contains(out, want) {
			t.Fatalf("replica detail lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "FOR chat-large") {
		t.Fatalf("sole model's share repeated:\n%s", out)
	}
	ui.Sel[Overview] = "replica:chat-large\x00gpu1"
	if out = Frame(m, ui, 120, 40).String(); !strings.Contains(out, "FOR chat-large") {
		t.Fatalf("shared server lacks the model's share:\n%s", out)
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

// A short panel gives every model its line before opening any into its
// servers, so the last model is not hidden behind the first one's tree.
func TestServingFoldsFirst(t *testing.T) {
	m, _ := simModel(t)
	rows, more := servingRows(m, servingGroups(m), 4)
	var ids []string
	for _, r := range rows {
		ids = append(ids, r.id)
	}
	if strings.Join(ids, " ") != "model:chat-fast model:chat-large model:embed-small model:local-30b" || more != 0 {
		t.Fatalf("rows %q, more %d", ids, more)
	}
}
