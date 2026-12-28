package mora

import (
	"os"
	"syscall"
)

func platformFileStamp(info os.FileInfo) (fileStamp, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fileStamp{}, false
	}
	return fileStamp{
		size: st.Size, mtime: st.Mtimespec.Nano(), ctime: st.Ctimespec.Nano(),
		dev: uint64(st.Dev), ino: st.Ino,
	}, true
}
