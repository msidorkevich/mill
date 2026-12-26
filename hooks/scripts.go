// Package hooks holds the hook scripts mill ships, embedded for tests only: the hooks tests run
// and read these copies, so that a change to a script's content makes Go run them again.
// Nothing outside tests imports it.
package hooks

import "embed"

// Scripts holds the shipped hook scripts under their paths relative to this directory. It is
// for tests only. The embedded files carry no execute bit.
//
//go:embed github/pr.sh bitbucket/pr.sh forgejo/pr.sh examples/notify.sh
var Scripts embed.FS
