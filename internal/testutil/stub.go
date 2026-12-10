// Package testutil provides helpers shared by tests and the benchmark tool.
package testutil

import (
	"os"
	"path/filepath"
)

// StubSSHScript is a minimal `ssh` replacement that runs the remote command
// locally with `sh -c` (or `sh -s` for batches). ControlMaster management
// flags (-O, -M) fail, so multiplexing is always reported as inactive.
const StubSSHScript = `#!/bin/sh
for a in "$@"; do
  case "$a" in -O|-M) exit 1 ;; esac
done
while [ "$#" -gt 0 ]; do
  if [ "$1" = "--" ]; then shift; break; fi
  shift
done
cmd="$*"
if [ "$cmd" = "sh -s" ]; then exec sh -s; fi
exec sh -c "$cmd"
`

// WriteStubSSH writes the stub into dir and returns its path.
func WriteStubSSH(dir string) (string, error) {
	p := filepath.Join(dir, "ssh")
	if err := os.WriteFile(p, []byte(StubSSHScript), 0o755); err != nil {
		return "", err
	}
	return p, nil
}
