package mora

import (
	"errors"
	"io/fs"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/pyranthus-hq/mora/internal/disposition"
	"github.com/pyranthus-hq/mora/internal/genericutil"
)

// vaultScanChunk and vaultScanBytes bound how many parsed memories wait in
// memory at once, by number and by the size of their files. A file above the
// size limit is parsed alone.
const (
	vaultScanChunk = 512
	vaultScanBytes = 8 << 20
)

// eachVaultMemory parses files in parallel and hands each result to fn on the
// calling goroutine, in the order of files.
func eachVaultMemory(cfg Config, files []string, fn func(m Memory, err error)) {
	type parsed struct {
		m    Memory
		head correctionHead
		err  error
	}
	heads := make(map[string]correctionHead, len(files))
	slots := make([]parsed, min(len(files), vaultScanChunk))
	sizes := make([]int64, len(slots))
	for start := 0; start < len(files); {
		chunk := files[start:min(start+vaultScanChunk, len(files))]
		genericutil.ParallelEach(len(chunk), func(i int) {
			sizes[i] = 0
			if info, err := os.Stat(chunk[i]); err == nil {
				sizes[i] = info.Size()
			}
		})
		held := int64(0)
		for i := range chunk {
			held += sizes[i]
			if i > 0 && held > vaultScanBytes {
				chunk = chunk[:i]
				break
			}
		}
		start += len(chunk)
		genericutil.ParallelEach(len(chunk), func(i int) {
			stamp := stampFile(chunk[i])
			m, err := parseVaultMemory(cfg, chunk[i])
			slots[i] = parsed{m: m, head: newCorrectionHead(m, err, stamp), err: err}
		})
		for i := range chunk {
			fn(slots[i].m, slots[i].err)
			heads[chunk[i]] = slots[i].head
			slots[i] = parsed{}
		}
	}
	correctionHeads.Store(&heads)
}

// correctionHead is the little that a correction lookup needs from a file that
// is neither a correction nor the target of one.
type correctionHead struct {
	stamp fileStamp
	key   disposition.Key
	// target is the memory a correction names; "" on every other record.
	target     string
	correction bool
	// skip marks a file that does not parse, or a tombstone.
	skip bool
}

// correctionHeads keeps the heads from the last vault pass of this process. A
// head is used again only while its file's stamp still matches, so an edit by
// any program is seen on the next call. It is memory only, never written out.
var correctionHeads atomic.Pointer[map[string]correctionHead]

func newCorrectionHead(m Memory, err error, stamp fileStamp) correctionHead {
	// A failed read says nothing about the file, so the next call tries again.
	// Only a file that was read and does not parse is remembered as skipped.
	if pathErr := (*fs.PathError)(nil); errors.As(err, &pathErr) {
		stamp = fileStamp{}
	}
	if err != nil || m.DeletedAt != "" {
		return correctionHead{stamp: stamp, skip: true}
	}
	h := correctionHead{
		stamp:      stamp,
		key:        disposition.Key{Scope: strings.Clone(m.Scope), ID: strings.Clone(m.ID)},
		correction: m.Type == "correction",
	}
	if h.correction && m.Meta != nil {
		target, _ := m.Meta["target"].(string)
		h.target = strings.Clone(target)
	}
	return h
}

// correctionRecords returns, in vault order, every live correction and every
// live memory that a correction in the same scope names. No other record can
// change a disposition or a correction link, so callers get the same answer as
// from the whole vault without holding or re-reading it.
func correctionRecords(cfg Config) ([]Memory, error) {
	files, err := allMemoryFiles(cfg)
	if err != nil {
		return nil, err
	}
	var known map[string]correctionHead
	if p := correctionHeads.Load(); p != nil {
		known = *p
	}
	heads := make([]correctionHead, len(files))
	genericutil.ParallelEach(len(files), func(i int) {
		stamp := stampFile(files[i])
		if h, ok := known[files[i]]; ok && stamp.valid && h.stamp == stamp {
			heads[i] = h
			return
		}
		m, err := parseVaultMemory(cfg, files[i])
		heads[i] = newCorrectionHead(m, err, stamp)
	})
	if testHookCorrectionScan != nil {
		testHookCorrectionScan()
	}
	// The scan kept no text, so the records are read again here, and a file may
	// have changed since. Only this second read counts: when it differs from the
	// head, the head is replaced and the targets are chosen again. Each file is
	// loaded at most once, so the loop ends.
	loaded := make(map[int]Memory)
	var targets map[disposition.Key]bool
	for changed := true; changed; {
		changed = false
		targets = map[disposition.Key]bool{}
		for _, h := range heads {
			if h.target != "" {
				targets[disposition.Key{Scope: h.key.Scope, ID: h.target}] = true
			}
		}
		for i, h := range heads {
			if _, done := loaded[i]; done || h.skip || (!h.correction && !targets[h.key]) {
				continue
			}
			m, err := parseVaultMemory(cfg, files[i])
			loaded[i] = m
			if now := newCorrectionHead(m, err, h.stamp); now != h {
				heads[i], changed = now, true
			}
		}
	}
	next := make(map[string]correctionHead, len(files))
	var out []Memory
	for i, h := range heads {
		next[files[i]] = h
		if m, ok := loaded[i]; ok && !h.skip && (h.correction || targets[h.key]) {
			out = append(out, m)
		}
	}
	correctionHeads.Store(&next)
	return out, nil
}

// testHookCorrectionScan fires (tests only) between the scan and the reads.
var testHookCorrectionScan func()

// fileStamp says which version of a file was read. The change time cannot be
// set by a program, so a rewrite that restores size and modification time still
// gives a new stamp.
type fileStamp struct {
	valid        bool
	size         int64
	mtime, ctime int64
	dev, ino     uint64
}

// fileStampSettle is how old a file's last change must be before its stamp is
// trusted. Two writes inside one clock tick of the file system can share a
// stamp; a file that has settled for this long cannot be in that state.
const fileStampSettle = 2 * time.Second

// stampFile must run before the read it describes, so that a write during the
// read leaves a stamp that no longer matches.
func stampFile(path string) fileStamp {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return fileStamp{}
	}
	s, ok := platformFileStamp(info)
	if !ok {
		return fileStamp{}
	}
	settled := time.Now().Add(-fileStampSettle).UnixNano()
	s.valid = s.mtime < settled && s.ctime < settled
	return s
}
