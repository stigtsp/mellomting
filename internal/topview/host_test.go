package topview

import (
	"strings"
	"testing"

	"mellomting/internal/backendmetrics"
	"mellomting/internal/connector"
)

// One host, two servers: a host row with its servers under it in
// Servers, its GPUs once in its detail, and only a line in each
// server's. Another key claiming the same host ID is a host of its own,
// and with one server, no host row.
func TestHosts(t *testing.T) {
	m, _ := simModel(t)
	const hid = "00112233445566778899aabbccddeeff"
	util := 50.0
	gpus := []backendmetrics.GPU{{Index: 0, Name: "NVIDIA GB10", Util: &util}}
	lab := m.St.Connectors[0]
	lab.Host = hid
	lab.Metrics = &backendmetrics.Reading{Engine: "vllm", HasQueue: true, GPUs: gpus}
	second := lab
	second.Name, second.Remote = "connector-lab-9", "203.0.113.50:40000"
	other := lab
	other.Name, other.KeyName = "connector-mallory-1", "mallory"
	m.St.Connectors = []connector.Record{lab, second, other}

	ui := NewUI(Options{})
	ui.View = Servers
	rows := viewRows(m, &ui)
	var seq []string
	for _, r := range rows {
		seq = append(seq, r.kind+":"+r.name)
	}
	got := strings.Join(seq, " ")
	if !strings.Contains(got, "host:lab@203.0.113.50 backend:connector-lab-6 backend:connector-lab-9") {
		t.Fatalf("lab's host not grouped:\n%s", got)
	}
	// The common case, one server on its host, is one row carrying the
	// host's GPUs.
	if strings.Contains(got, "host:mallory") {
		t.Fatalf("a host row for one server:\n%s", got)
	}
	for _, r := range rows {
		if r.name == "connector-mallory-1" && r.cells[3].text != "1 GPU 50%" {
			t.Fatalf("lone server's GPU cell %q", r.cells[3].text)
		}
		if r.name == "connector-lab-6" && r.cells[3].text != "" {
			t.Fatalf("grouped server repeats its host's GPUs: %q", r.cells[3].text)
		}
	}

	ui.Detail = true
	ui.Sel[Servers] = "lab\x00" + hid
	frame := Frame(m, ui, 130, 60).String()
	if !strings.Contains(frame, "GPU · GB10") || !strings.Contains(frame, "connector-lab-9") {
		t.Fatalf("host detail:\n%s", frame)
	}
	sec := m.hostSection(m.server("connector-lab-6"))
	text := ""
	for _, l := range sec.lines {
		for _, s := range l {
			text += s.text
		}
	}
	if sec.title != "HOST" || !strings.Contains(text, "also runs connector-lab-9") || !strings.Contains(text, "1 GPU 50%") {
		t.Fatalf("server's host section %q: %s", sec.title, text)
	}
}
