// Package deploy holds the deployment files; in Go, only the pinned release key.
package deploy

import _ "embed"

// PublicKey is minisign.pub, the maintainer's release signing key, as built into the bot so it
// can tell whether it is running a signed release (see PULL-DEPLOY.md).
//
//go:embed minisign.pub
var PublicKey string
