// Package systemd provisions the Mellomting daemon as a systemd service
// (PLAN §64) from `mellomting install --systemd`.
//
// The unit and logrotate assets are embedded into the binary so a
// single release artifact can install itself end-to-end. The canonical
// operator-facing copies remain in repo deploy/; a sync test
// (systemd_test.go) proves the embedded copies never drift from them.
package systemd

import (
	"bytes"
	_ "embed"
	"strings"
)

// DefaultServiceUser is the unprivileged system account the daemon runs
// under (PLAN §64) and the owner of its log/state/runtime directories.
const DefaultServiceUser = "mellomting"

// binaryPathPlaceholder is substituted by RenderService. It is never a
// path that could legitimately be installed, so a stale template is
// caught by tests and by a unit validation.
const binaryPathPlaceholder = "@BINARY_PATH@"

//go:embed mellomting.service.tmpl
var serviceTemplate string

//go:embed mellomting.logrotate
var logrotateAsset []byte

//go:embed mellomting-config.yaml.example
var configTemplateAsset []byte

// RenderService renders the hardened systemd unit with the given binary
// path substituted into ExecStart. It matches deploy/mellomting.service
// byte-for-byte when binaryPath is /usr/local/bin/mellomting (asserted in
// systemd_test.go).
func RenderService(binaryPath string) string {
	return strings.ReplaceAll(serviceTemplate, binaryPathPlaceholder, binaryPath)
}

// Logrotate returns the accounting-log rotation policy (PLAN §42).
func Logrotate() []byte {
	return logrotateAsset
}

// ConfigTemplate returns the scaffold written into the config directory
// by install --systemd when no config file exists. It is deliberately
// incomplete — no backends and no models — so it does not pass validation
// and the daemon stays fail-closed until the operator fills those in; the
// commented stubs document every field. It is byte-identical to
// deploy/mellomting-config.yaml.example (asserted by the sync test).
func ConfigTemplate() []byte {
	return configTemplateAsset
}

// IsScaffold reports whether data is a scaffold some release of install
// --systemd wrote and nobody has edited since: the current template, or
// an earlier template.
func IsScaffold(data []byte) bool {
	if bytes.Equal(data, configTemplateAsset) {
		return true
	}
	prior := configTemplateAsset
	for _, r := range scaffoldRevisions {
		prior = bytes.ReplaceAll(prior, []byte(r.now), []byte(r.was))
		if bytes.Equal(data, prior) {
			return true
		}
	}
	return false
}

// scaffoldRevisions records each change to the scaffold, so init
// still recognises one written before it. Apply newest first.
var scaffoldRevisions = []struct{ now, was string }{
	{now: "backends:", was: "servers:"},
	{now: "# Set a server URL below, then run 'mellomting config check'.\n# Models are discovered at runtime. Fill in the models section only\n# to restrict a server to explicit mappings.", was: "# Add your inference server and model below, then run:\n#   mellomting config check\n# The service cannot start until both entries are filled in.\n# Use 'mellomting config show-effective' to inspect defaults."},
	{
		now: "# The socket 'mellomting top' reads, open by default; disabled turns it\n# off. Only the service account and root can read it: it exposes client\n# addresses, user agents and token usage.\n",
		was: "# Enable 'mellomting top'. Only the service account and root can read\n# this socket, which exposes client addresses, user agents and token usage.\n",
	},
}
