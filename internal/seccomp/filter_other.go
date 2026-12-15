//go:build !linux || cgo || (!amd64 && !arm64)

package seccomp

import "errors"

const Supported = false

func (Profile) Apply() error {
	return errors.New("seccomp requires a CGO_ENABLED=0 Linux amd64 or arm64 build")
}
