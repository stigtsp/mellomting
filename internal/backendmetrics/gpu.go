package backendmetrics

import (
	"errors"
	"strconv"
	"strings"
)

// GPU is one GPU of a connector's host as nvidia-smi reports it. A figure
// the GPU does not report is nil: a GB10 shares memory with its CPU and
// has no VRAM figures, and many GPUs have no fan.
type GPU struct {
	Index int    `json:"index"`
	Name  string `json:"name,omitempty"`
	// TempC is the core temperature, °C.
	TempC *float64 `json:"temp_c,omitempty"`
	// Util is the share of the last sample period a kernel ran, %.
	Util *float64 `json:"util,omitempty"`
	// MemUtil is the share of it memory was read or written, %.
	MemUtil  *float64 `json:"mem_util,omitempty"`
	MemUsed  *float64 `json:"mem_used_bytes,omitempty"`
	MemTotal *float64 `json:"mem_total_bytes,omitempty"`
	PowerW   *float64 `json:"power_w,omitempty"`
	// PowerLimitW is the power cap the driver holds the GPU to.
	PowerLimitW *float64 `json:"power_limit_w,omitempty"`
	FanPercent  *float64 `json:"fan_percent,omitempty"`
	ClockMHz    *float64 `json:"clock_mhz,omitempty"`
	MaxClockMHz *float64 `json:"max_clock_mhz,omitempty"`
	// PState is the performance state, P0 (fastest) to P15.
	PState string `json:"pstate,omitempty"`
	// Throttle is the driver's bitmask of why clocks are held down
	// (NVML's clocks event reasons); see the Throttle* bits.
	Throttle uint64 `json:"throttle,omitempty"`
	// ECCErrors are uncorrected ECC errors since the driver loaded.
	ECCErrors *float64 `json:"ecc_errors,omitempty"`
	// Driver is the NVIDIA driver's version, such as 580.95.05.
	Driver string `json:"driver,omitempty"`
}

// The throttle bits worth an operator's attention. Idle and the
// application clock setting hold clocks down by design.
const (
	ThrottlePowerCap   = 0x4
	ThrottleHWSlowdown = 0x8
	ThrottleSWThermal  = 0x20
	ThrottleHWThermal  = 0x40
	ThrottlePowerBrake = 0x80
)

// MaxGPUs bounds the GPUs one report carries.
const MaxGPUs = 16

// NvidiaSMIFields is the --query-gpu list ParseNvidiaSMI reads, in its
// order, with throttle the throttle field's name for this driver.
func NvidiaSMIFields(throttle string) string {
	return "index,name,temperature.gpu,utilization.gpu,utilization.memory,memory.used,memory.total," +
		"power.draw,power.limit,fan.speed,clocks.sm,clocks.max.sm,pstate," + throttle + ",ecc.errors.uncorrected.volatile.total,driver_version"
}

// The throttle field's names: drivers from 535 on, and before.
const (
	NvidiaSMIThrottleField    = "clocks_event_reasons.active"
	NvidiaSMIThrottleFieldOld = "clocks_throttle_reasons.active"
)

// ParseNvidiaSMI reads one line of `nvidia-smi --query-gpu=<NvidiaSMIFields>
// --format=csv,noheader,nounits`.
func ParseNvidiaSMI(line string) (GPU, error) {
	f := strings.Split(line, ",")
	if len(f) != 16 {
		return GPU{}, errors.New("nvidia-smi: unexpected field count")
	}
	for i := range f {
		f[i] = strings.TrimSpace(f[i])
	}
	idx, err := strconv.Atoi(f[0])
	if err != nil || idx < 0 || idx >= 1024 {
		return GPU{}, errors.New("nvidia-smi: bad index")
	}
	num := func(s string, scale float64) *float64 {
		v, err := strconv.ParseFloat(s, 64)
		if err != nil { // [N/A], [Not Supported], and anything else
			return nil
		}
		v *= scale
		return &v
	}
	const mib = 1 << 20
	g := GPU{Index: idx, Name: f[1], TempC: num(f[2], 1), Util: num(f[3], 1), MemUtil: num(f[4], 1),
		MemUsed: num(f[5], mib), MemTotal: num(f[6], mib), PowerW: num(f[7], 1), PowerLimitW: num(f[8], 1),
		FanPercent: num(f[9], 1), ClockMHz: num(f[10], 1), MaxClockMHz: num(f[11], 1), ECCErrors: num(f[14], 1)}
	if v := f[15]; v != "" && v[0] != '[' {
		g.Driver = v
	}
	if validPState(f[12]) {
		g.PState = f[12]
	}
	if t, err := strconv.ParseUint(f[13], 0, 64); err == nil {
		g.Throttle = t
	}
	return g, nil
}

func validPState(p string) bool {
	if len(p) < 2 || len(p) > 3 || p[0] != 'P' {
		return false
	}
	n, err := strconv.Atoi(p[1:])
	return err == nil && n >= 0 && n <= 15
}

// sanitizeGPUs bounds a connector's GPU figures like the rest of its report.
func sanitizeGPUs(gs []GPU) []GPU {
	if len(gs) > MaxGPUs {
		gs = gs[:MaxGPUs]
	}
	for i := range gs {
		g := &gs[i]
		g.Index = min(max(g.Index, 0), 1023)
		g.Name = cleanShort(g.Name)
		g.Driver = cleanShort(g.Driver)
		for _, p := range []**float64{&g.TempC, &g.Util, &g.MemUtil, &g.MemUsed, &g.MemTotal, &g.PowerW,
			&g.PowerLimitW, &g.FanPercent, &g.ClockMHz, &g.MaxClockMHz, &g.ECCErrors} {
			if *p != nil {
				v := **p
				clamp(&v)
				*p = &v
			}
		}
		for _, p := range []*float64{g.Util, g.MemUtil, g.FanPercent} {
			if p != nil {
				*p = min(*p, 100)
			}
		}
		if !validPState(g.PState) {
			g.PState = ""
		}
	}
	return gs
}
