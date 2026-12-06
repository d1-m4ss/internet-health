//go:build !linux

package privdrop

// Run does nothing outside Linux (development builds).
func Run(string, Plan, []string) (int, bool) { return 0, false }
