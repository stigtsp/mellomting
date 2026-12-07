package topview

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"mellomting/internal/backendmetrics"
	"mellomting/internal/topview/term"
)

// gpuHot is the core temperature drawn as a warning, °C: most data
// centre GPUs start slowing down between 85 and 90.
const gpuHot = 83

// gpuSection is an agent's host's GPUs as a table across the pane,
// the model and driver in its heading when every GPU shares them, then
// a line for each GPU held down or losing data to ECC.
func gpuSection(r *backendmetrics.Reading) section {
	if r == nil || len(r.GPUs) == 0 {
		return section{}
	}
	names, drivers := map[string]bool{}, map[string]bool{}
	for _, g := range r.GPUs {
		names[strings.TrimPrefix(g.Name, "NVIDIA ")] = true
		if g.Driver != "" {
			drivers[g.Driver] = true
		}
	}
	title := "GPU"
	if len(r.GPUs) > 1 {
		title = fmt.Sprintf("GPUS · %d", len(r.GPUs))
	}
	if len(names) == 1 {
		for n := range names {
			title += " · " + n
		}
	}
	if len(drivers) > 0 {
		title += " · driver " + strings.Join(slices.Sorted(maps.Keys(drivers)), ", ")
	}
	head := []seg{{"GPU", dim}}
	if len(names) > 1 {
		head = append(head, seg{"MODEL", dim})
	}
	head = append(head, seg{"BUSY", dim}, seg{"MEM BUSY", dim}, seg{"VRAM", dim}, seg{"TEMP", dim}, seg{"POWER", dim},
		seg{"CLOCK MHZ", dim}, seg{"FAN", dim}, seg{"STATE", dim})
	rows := [][]seg{head}
	var notes []line
	for _, g := range r.GPUs {
		row := []seg{{fmt.Sprint(g.Index), term.Style{}}}
		if len(names) > 1 {
			row = append(row, seg{strings.TrimPrefix(g.Name, "NVIDIA "), term.Style{}})
		}
		row = append(row, pctSeg(g.Util), pctSeg(g.MemUtil))
		vram := seg{"–", dim}
		if g.MemUsed != nil && g.MemTotal != nil && *g.MemTotal > 0 {
			vram = seg{fmt.Sprintf("%s of %s", size(*g.MemUsed), size(*g.MemTotal)), term.Style{}}
		}
		temp := seg{"–", dim}
		if g.TempC != nil {
			temp.text, temp.st = fmt.Sprintf("%.0f°C", *g.TempC), term.Style{}
			if *g.TempC >= gpuHot {
				temp.st = warn
			}
		}
		row = append(row, vram, temp, ofSeg(g.PowerW, g.PowerLimitW, " W"), ofSeg(g.ClockMHz, g.MaxClockMHz, ""), pctSeg(g.FanPercent))
		state := seg{g.PState, dim}
		if why := throttleWhy(g.Throttle); why != "" {
			state = seg{strings.TrimSpace(g.PState + " held"), warn}
			notes = append(notes, line{{fmt.Sprintf("GPU %d clocks held down by %s", g.Index, why), warn}})
		}
		row = append(row, state)
		rows = append(rows, row)
		if g.ECCErrors != nil && *g.ECCErrors > 0 {
			notes = append(notes, line{{fmt.Sprintf("GPU %d: %s uncorrected ECC errors since the driver loaded", g.Index, num(*g.ECCErrors)), bad}})
		}
	}
	return section{title: title, lines: append(tableLines(dropEmptyColumns(rows)), notes...), wide: true}
}

// dropEmptyColumns leaves out a column no row below the heading has a
// figure in: a GB10 has no VRAM of its own, many GPUs no fan.
func dropEmptyColumns(rows [][]seg) [][]seg {
	keep := make([]bool, len(rows[0]))
	for _, r := range rows[1:] {
		for i, c := range r {
			keep[i] = keep[i] || c.text != "–"
		}
	}
	out := make([][]seg, len(rows))
	for j, r := range rows {
		for i, c := range r {
			if keep[i] {
				out[j] = append(out[j], c)
			}
		}
	}
	return out
}

func pctSeg(v *float64) seg {
	if v == nil {
		return seg{"–", dim}
	}
	return seg{fmt.Sprintf("%.0f%%", *v), term.Style{}}
}

// ofSeg is "v of limit unit", or v alone without a limit.
func ofSeg(v, limit *float64, unit string) seg {
	switch {
	case v == nil:
		return seg{"–", dim}
	case limit == nil || *limit <= 0:
		return seg{fmt.Sprintf("%.0f%s", *v, unit), term.Style{}}
	}
	return seg{fmt.Sprintf("%.0f of %.0f%s", *v, *limit, unit), term.Style{}}
}

// throttleWhy names the reasons in a throttle bitmask worth attention.
func throttleWhy(t uint64) string {
	var why []string
	for _, r := range []struct {
		bit  uint64
		name string
	}{{backendmetrics.ThrottlePowerCap, "power cap"}, {backendmetrics.ThrottleSWThermal | backendmetrics.ThrottleHWThermal, "heat"},
		{backendmetrics.ThrottleHWSlowdown, "hardware slowdown"}, {backendmetrics.ThrottlePowerBrake, "power brake"}} {
		if t&r.bit != 0 {
			why = append(why, r.name)
		}
	}
	return strings.Join(why, ", ")
}
