// Package bridge only holds the tests of the Unraid notification bridge (src/netprobe-unraid-notify.sh): the real Bash script
// runs against a fixture HTTP server, a fake `notify`, a fake clock and (where the host has none) a fake `flock`.
package bridge
