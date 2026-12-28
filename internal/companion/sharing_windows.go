//go:build windows

package companion

import (
	"errors"
	"syscall"
)

// transientSharingViolation reports whether a failed open, read or chmod is the
// contention Windows reports while another handle is renaming the same path:
// ERROR_ACCESS_DENIED or ERROR_SHARING_VIOLATION, the same two errnos the
// registry lock treats as "held" (registry_lock_windows.go). A caller treats it
// as "not an answer yet", never as success.
func transientSharingViolation(err error) bool {
	return errors.Is(err, syscall.ERROR_ACCESS_DENIED) || errors.Is(err, errSharingViolation)
}
