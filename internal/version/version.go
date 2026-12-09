// Package version carries build metadata, stamped with -ldflags at release time.
package version

import "fmt"

// Set by -ldflags "-X github.com/jymchng/remote-subagent-plugin/internal/version.Version=...".
var (
	Version = "0.0.0-dev"
	Commit  = "unknown"
)

// ProtoMin and ProtoMax bound the peer protocol this build speaks (PRD-06 P06-R9).
const (
	ProtoMin = 2
	ProtoMax = 2
)

func String() string {
	return fmt.Sprintf("rsap %s (%s) proto %d-%d", Version, Commit, ProtoMin, ProtoMax)
}
