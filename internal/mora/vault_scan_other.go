//go:build !darwin && !linux

package mora

import "os"

// Without a change time a rewrite can hide, so every call reads the files.
func platformFileStamp(os.FileInfo) (fileStamp, bool) { return fileStamp{}, false }
