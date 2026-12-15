package seccomp

import (
	"testing"

	"mellomting/internal/sandbox"
)

func TestFromPolicy(t *testing.T) {
	for _, tc := range []struct {
		name string
		p    sandbox.Policy
		pid  int
		want Profile
	}{
		{"edge", sandbox.Policy{Listeners: []sandbox.Listener{{TCPPort: 443}}, ReadPaths: []string{"/users"}}, 0, Profile{Accept: true, Reload: true}},
		{"proxy", sandbox.Policy{Listeners: []sandbox.Listener{{UnixPath: "admin.sock"}}, ConnectTCP: []uint16{8000}, ReadPaths: []string{"/users"}, WriteFiles: []string{"usage"}}, 0, Profile{Accept: true, UnixListener: true, DialTCP: true, Reload: true, Accounting: true}},
		{"acme", sandbox.Policy{Listeners: []sandbox.Listener{{TCPPort: 443}, {TCPPort: 80}}, ConnectTCP: []uint16{443}, Resolve: true, StateDirs: []string{"acme"}}, 0, Profile{Accept: true, DialTCP: true, DNS: true, ACME: true}},
		{"attach", sandbox.Policy{ConnectTCP: []uint16{8000, 443}, Resolve: true}, 123, Profile{DialTCP: true, DNS: true, GPUPID: 123}},
	} {
		if got := FromPolicy(tc.p, tc.pid); got != tc.want {
			t.Errorf("%s: got %+v want %+v", tc.name, got, tc.want)
		}
	}
}
