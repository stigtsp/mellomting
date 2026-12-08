package topview

import (
	"cmp"
	"fmt"
	"math"
	"net"
	"slices"
	"strconv"
	"strings"

	"mellomting/internal/backendmetrics"
	"mellomting/internal/connector"
	"mellomting/internal/topview/term"
)

// A host is one machine: it runs one or more servers, each serving one
// or more models. Only connectors say which machine they are on (their
// host ID, the same for each of their servers); a configured server is
// its own row. The GPUs are the host's, so they are shown once, here.

type host struct {
	id    string // key name and host ID: one key cannot join another's
	label string
	// servers are the host's attachments' names, by name.
	servers []string
	gpus    []backendmetrics.GPU
}

func hostKey(a *connector.Record) string { return a.KeyName + "\x00" + a.Host }

// hosts are the attached connectors grouped by machine, by label.
func hosts(m *Model) []host {
	byID := map[string]*host{}
	var order []string
	for i := range m.St.Connectors {
		a := &m.St.Connectors[i]
		if a.Host == "" {
			continue
		}
		k := hostKey(a)
		h := byID[k]
		if h == nil {
			ip := a.Remote
			if hst, _, err := net.SplitHostPort(a.Remote); err == nil {
				ip = hst
			}
			h = &host{id: k, label: a.KeyName + "@" + ip}
			byID[k] = h
			order = append(order, k)
		}
		h.servers = append(h.servers, a.Name)
		// Every server of a host reports the same GPUs: the most found.
		if a.Metrics != nil && len(a.Metrics.GPUs) > len(h.gpus) {
			h.gpus = a.Metrics.GPUs
		}
	}
	out := make([]host, 0, len(order))
	labels := map[string]int{}
	for _, k := range order {
		labels[byID[k].label]++
	}
	for _, k := range order {
		h := byID[k]
		if labels[h.label] > 1 { // two machines behind one address
			_, id, _ := strings.Cut(h.id, "\x00")
			h.label += "#" + id[:4]
		}
		slices.Sort(h.servers)
		out = append(out, *h)
	}
	slices.SortFunc(out, func(a, b host) int { return cmp.Compare(a.label, b.label) })
	return out
}

func (m *Model) host(id string) *host {
	for _, h := range hosts(m) {
		if h.id == id {
			return &h
		}
	}
	return nil
}

// hostOf is the host a server is on, or nil.
func (m *Model) hostOf(s *server) *host {
	if s == nil || s.connector == nil || s.connector.Host == "" {
		return nil
	}
	return m.host(hostKey(s.connector))
}

// gpuSummary is a host's GPUs in a cell: count, mean busy, hottest, in
// the warning colour when one runs hot or has its clocks held down; the
// detail says which and why.
func gpuSummary(gs []backendmetrics.GPU) (string, term.Style) {
	if len(gs) == 0 {
		return "", dim
	}
	var busy, hottest float64
	nBusy, held := 0, 0
	for _, g := range gs {
		if g.Util != nil {
			busy += *g.Util
			nBusy++
		}
		if g.TempC != nil {
			hottest = math.Max(hottest, *g.TempC)
		}
		if throttleWhy(g.Throttle) != "" {
			held++
		}
	}
	s := fmt.Sprintf("%d GPU", len(gs))
	if nBusy > 0 {
		s += fmt.Sprintf(" %.0f%%", busy/float64(nBusy))
	}
	if hottest > 0 {
		s += fmt.Sprintf(" %.0f°C", hottest)
	}
	st := dim
	if hottest >= gpuHot || held > 0 {
		st = warn
	}
	return s, st
}

// hostRow is a host of several servers in Servers: their slots and
// traffic summed, the worst one's state, and the host's GPUs.
func hostRow(m *Model, h host, members []row) row {
	admitted, max, queued := 0, 0, 0
	var rps, errMin float64
	spark := make([]float64, window)
	sortv := make([]float64, 4)
	for _, name := range h.servers {
		s := m.server(name)
		if s == nil {
			continue
		}
		admitted, max, queued = admitted+s.admitted, max+s.max, queued+s.queued
		sh := m.get("server", name)
		rps += m.rate(sh, attempted)
		errMin += m.perMin(sh, failed)
		for i, v := range m.spark(sh, attempted) {
			spark[i] += v
		}
	}
	state := styled("ok", dim)
	for _, r := range members {
		if r.sortv[0] >= sortv[0] {
			state = r.cells[2]
		}
		for i := range sortv {
			sortv[i] = math.Max(sortv[i], r.sortv[i])
		}
	}
	slots := cell{text: fmt.Sprintf("%d/%d", admitted, max), meter: -1}
	if max > 0 {
		slots.meter = float64(admitted) / float64(max)
	}
	gpu, gst := gpuSummary(h.gpus)
	errCell := styled("0", dim)
	if errMin > 0 {
		errCell = styled(num(errMin), bad)
	}
	n := strconv.Itoa(len(h.servers)) + " backends"
	return row{id: h.id, name: h.label, shown: m.hostT(h.label), kind: "host",
		cells: []cell{styled(m.hostT(h.label), bold), styled("host", dim), state, styled(gpu, gst), slots, styled(strconv.Itoa(queued), dim),
			styled(n, dim), txt(rateNum(rps)), errCell, styled("–", dim), {graph: spark, color: term.Ansi256(114), meter: -1}},
		sortv: sortv}
}

// hostT is a host's label as drawn: its address masked when redacting.
func (m *Model) hostT(label string) string {
	if !m.redact {
		return label
	}
	k, addr, _ := strings.Cut(label, "@")
	return m.nameT(k) + "@" + Addrs(addr)
}

// groupHosts puts each host of several servers above them, indented
// under it,
// in the order sorting gave them, and the host where its first server
// stood. A server whose host row was filtered out stays where it is.
func groupHosts(m *Model, rows []row) []row {
	hs := hosts(m)
	if len(hs) == 0 {
		return rows
	}
	of := map[string]string{}
	for _, h := range hs {
		if len(h.servers) < 2 {
			continue // the common case: the server's row is the host's
		}
		for _, s := range h.servers {
			of[s] = h.id
		}
	}
	members := map[string][]row{}
	for _, r := range rows {
		if hid, ok := of[r.id]; ok && r.kind == "backend" {
			members[hid] = append(members[hid], r)
		}
	}
	done := map[string]bool{}
	var out []row
	for _, r := range rows {
		hid, ok := of[r.id]
		if !ok || r.kind != "backend" {
			out = append(out, r)
			continue
		}
		if done[hid] {
			continue
		}
		done[hid] = true
		h := m.host(hid)
		out = append(out, hostRow(m, *h, members[hid]))
		for i, c := range members[hid] {
			branch := "├ "
			if i == len(members[hid])-1 {
				branch = "└ "
			}
			c.cells[0] = cell{segs: []seg{{branch, dim}, {c.cells[0].text, c.cells[0].st}}, meter: -1}
			out = append(out, c)
		}
	}
	return out
}

// hostDetail is a host: its GPUs and its servers.
func (f *frame) hostDetail(id string) ([]section, []graph) {
	m := f.m
	h := m.host(id)
	if h == nil {
		return []section{{lines: []line{plain("gone")}}}, nil
	}
	rows := [][]seg{{{"BACKEND", dim}, {"SLOTS", dim}, {"ENGINE", dim}, {"REQ/S", dim}, {"DECODE", dim}, {"MODELS", dim}, {"STATE", dim}}}
	req, dec := make([]float64, window), make([]float64, window)
	now := m.now()
	for _, name := range h.servers {
		s := m.server(name)
		if s == nil {
			continue
		}
		sh := m.get("server", name)
		for i, v := range m.spark(sh, attempted) {
			req[i] += v
		}
		for i, v := range m.tokSeries(sh, true) {
			dec[i] += v
		}
		d, _ := m.serverTokCells(name)
		eng, est := engine(s.metrics)
		state, sst, _ := serverState(*s, now)
		rows = append(rows, []seg{{m.serverT(name), term.Style{}}, {slotsCell(*s).text, term.Style{}}, {eng, est},
			{rateNum(m.rate(sh, attempted)), term.Style{}}, {d.text, d.st}, {strings.Join(modelsT(m, s.models), ", "), dim}, {state, sst}})
	}
	secs := []section{{title: "BACKENDS", lines: tableLines(rows), wide: true}}
	if g := gpuSection(&backendmetrics.Reading{GPUs: h.gpus}); g.lines != nil {
		secs = append([]section{g}, secs...)
	}
	return secs, []graph{{label: "req/s", vals: req, color: term.Ansi256(75), end: m.seq, span: "last 5m"},
		{label: "decode tok/s", vals: dec, color: term.Ansi256(141), end: m.seq, span: "last 5m"}}
}

func modelsT(m *Model, models []string) []string {
	out := make([]string, len(models))
	for i, x := range models {
		out[i] = m.modelT(x)
	}
	return out
}

// hostSection is a server's host in its detail: the GPU table when the
// server is the host's only one, else the GPUs on a line and the host's
// other servers, the table being in the host's detail.
func (m *Model) hostSection(s *server) section {
	h := m.hostOf(s)
	if h == nil {
		return gpuSection(s.metrics)
	}
	if len(h.servers) == 1 {
		return gpuSection(&backendmetrics.Reading{GPUs: h.gpus})
	}
	var others []string
	for _, n := range h.servers {
		if n != s.name {
			others = append(others, m.serverT(n))
		}
	}
	l := []line{{{m.hostT(h.label), term.Style{}}, {" · also runs " + strings.Join(others, ", "), dim}}}
	if g, st := gpuSummary(h.gpus); g != "" {
		l = append(l, line{{g, st}, {" · each GPU in the host's detail, on Backends", dim}})
	}
	return section{title: "HOST", lines: l}
}

// serverGPUCell is a server's GPUs in Servers: its host's, unless the
// host runs other servers too and has its own row for them.
func (m *Model) serverGPUCell(s *server) cell {
	gs := []backendmetrics.GPU(nil)
	if s.metrics != nil {
		gs = s.metrics.GPUs
	}
	if h := m.hostOf(s); h != nil {
		if len(h.servers) > 1 {
			return txt("")
		}
		gs = h.gpus
	}
	if g, st := gpuSummary(gs); g != "" {
		return styled(g, st)
	}
	return txt("")
}
