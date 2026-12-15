package landlock

import (
	"runtime"
	"slices"
	"testing"

	ll "github.com/landlock-lsm/go-landlock/landlock"
	llsys "github.com/landlock-lsm/go-landlock/landlock/syscall"

	"mellomting/internal/sandbox"
)

func TestApplyNonLinuxFailsClosed(t *testing.T) {
	// On every platform Apply must be callable and fail closed when the
	// policy cannot be enforced (PLAN §55, §57). On Linux this only
	// errors for an out-of-range ABI; the full enforcement path is
	// covered by the Linux integration test.
	if runtime.GOOS == "linux" {
		if err := Apply(99, sandbox.Policy{}); err == nil {
			t.Fatal("out-of-range ABI must fail closed")
		}
		return
	}
	if err := Apply(MaxABI, sandbox.Policy{}); err == nil {
		t.Fatal("non-Linux platform must report Landlock as unavailable, not silently succeed")
	}
}

func TestUsableABI(t *testing.T) {
	for _, tc := range []struct{ kernel, errata, want int }{
		{0, 0, 0}, {4, 0, 4}, {5, 0, 5}, {6, 1, 5}, {6, 2, 6}, {9, 3, 9},
		{10, 3, 10}, {11, 3, 11}, {11, 0, 5}, {99, 3, MaxABI},
	} {
		if got := usableABI(tc.kernel, tc.errata); got != tc.want {
			t.Errorf("kernel %d errata %#x: got ABI %d, want %d", tc.kernel, tc.errata, got, tc.want)
		}
	}
}

func TestNetworkRulesByABI(t *testing.T) {
	const udp = llsys.AccessNetBindUDP | llsys.AccessNetConnectSendUDP
	for abi := 1; abi <= MaxABI; abi++ {
		cfg := abiPresets[abi]
		if cfg.HandledAccessFS == 0 {
			t.Fatalf("missing ABI %d preset", abi)
		}
		wantNet := ll.AccessNetSet(0)
		if abi >= 4 {
			wantNet |= llsys.AccessNetBindTCP | llsys.AccessNetConnectTCP
		}
		if abi >= 10 {
			wantNet |= udp
		}
		if cfg.HandledAccessNet != wantNet {
			t.Errorf("ABI %d handles %v, want %v", abi, cfg.HandledAccessNet, wantNet)
		}
		if abi < 4 {
			continue
		}
		for _, resolve := range []bool{false, true} {
			p := sandbox.Policy{ConnectTCP: []uint16{443, 8000}, Resolve: resolve}
			want := []ll.Rule{ll.ConnectTCP(443), ll.ConnectTCP(8000)}
			if abi >= 10 && resolve {
				want = append(want, ll.BindUDP(0), ll.ConnectSendUDP(53))
			}
			if got := networkRules(abi, p); !slices.Equal(got, want) {
				t.Errorf("ABI %d resolve=%v: got %v, want %v", abi, resolve, got, want)
			}
		}
		if got := networkRules(abi, sandbox.Policy{}); len(got) != 0 {
			t.Errorf("ABI %d: connectors-only edge grants %v", abi, got)
		}
	}
}
