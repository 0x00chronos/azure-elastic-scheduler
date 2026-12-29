// Package sparkbootstrap contains the guest installation script embedded by the CLI.
package sparkbootstrap

import _ "embed"

//go:embed install.sh
var installScript string

// InstallScript returns the script executed via SSH stdin on an approved guest.
func InstallScript() string { return installScript }
