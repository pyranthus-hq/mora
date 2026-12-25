//go:build !windows

package companion

// transientSharingViolation is always false off Windows: POSIX rename never
// makes a concurrent open fail, so every error is an answer.
func transientSharingViolation(error) bool { return false }
