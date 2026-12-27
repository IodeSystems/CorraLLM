//go:build unix && !linux

package host

// sessionMembers has no /proc to read here: a backend is its process group.
func sessionMembers(sid int) []int { return nil }
