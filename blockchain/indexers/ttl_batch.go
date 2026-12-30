// Copyright (c) 2026 The utreexo developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package indexers

import (
	"bufio"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/utreexo/utreexo"
)

const (
	// ttlPartShift / ttlPartSize partition ttls.dat into 16 MiB stripes.
	// Every FlatFileState header is 8 bytes and every TTL entry is 8 bytes, so
	// every TTL entry is 8-byte aligned and never crosses a 16 MiB boundary.
	ttlPartShift = 24
	ttlPartSize  = 1 << ttlPartShift // 16 MiB
	ttlPartMask  = ttlPartSize - 1

	ttlSpoolFileName     = "ttl_patches.spool"
	ttlSpoolChunkHdrSize = 16 // magic(4) + partID(4) + count(4) + crc32c(4)
	ttlSpoolRecSize      = 12 // relOff(4) + deathHeight(4) + deathBlkIdx(4)
	ttlStageFlushCount   = 16_384

	ttlDefaultMaxSpoolDisk = int64(2) << 30 // 2 GiB
	ttlDirectAppendBufSize = 1 << 20        // 1 MiB sequential append buffer when tailMaxParts == 0
)

var (
	ttlSpoolMagic = [4]byte{'U', 'T', 'T', 'L'}
	ttlCRC32CTab  = crc32.MakeTable(crc32.Castagnoli)
)

type ttlPatch struct {
	relOff      uint32
	deathHeight uint32
	deathBlkIdx uint32
}

type ttlSpoolExtent struct {
	fileOff int64
	count   uint32
}

type ttlTailPart struct {
	buf        []byte
	validLen   int
	writeStart int // minimum relative offset allowed to be written to ttls.dat (>= committedFloorOff)
	dirty      bool
}

// ttlBudget derives bounded RAM and concurrency parameters for ttlBatchWriter
// from MaxMemoryUsage.
type ttlBudget struct {
	tailMaxParts     int
	spoolStageBudget int64
	applyWorkers     int
	maxSpoolDisk     int64
}

func computeTTLBudget(maxMem int64) ttlBudget {
	var tailParts int
	switch {
	case maxMem >= 1<<30:
		tailParts = 4
	case maxMem >= 512<<20:
		tailParts = 2
	case maxMem >= 128<<20:
		tailParts = 1
	default:
		tailParts = 0
	}

	stageBudget := maxMem / 16
	if stageBudget < 4<<20 {
		stageBudget = 4 << 20
	}
	if stageBudget > 64<<20 {
		stageBudget = 64 << 20
	}

	workers := runtime.GOMAXPROCS(0)
	if workers > 8 {
		workers = 8
	}
	memWorkers := int(maxMem / (32 << 20))
	if memWorkers < 1 {
		memWorkers = 1
	}
	if workers > memWorkers {
		workers = memWorkers
	}
	if workers < 1 {
		workers = 1
	}

	return ttlBudget{
		tailMaxParts:     tailParts,
		spoolStageBudget: stageBudget,
		applyWorkers:     workers,
		maxSpoolDisk:     ttlDefaultMaxSpoolDisk,
	}
}

// ttlBatchWriter implements a 2-tier partitioned TTL writer for bulk catch-up:
//   - Tier 1 (hot-tail ring): up to tailMaxParts 16 MiB in-RAM stripe buffers
//     covering freshly appended uncommitted records (>= committedFloorOff).
//     Short-lived UTXO spends hit RAM directly with zero syscalls.
//   - Tier 2 (partitioned CRC32C spool): historical spends (< committedFloorOff
//     or targeting evicted stripes) are staged per 16 MiB partition and spilled
//     sequentially to ttl_patches.spool, then bulk-painted across disjoint
//     16 MiB stripes in parallel via MaterializeAll.
//
// Pre-checkpoint bytes (< committedFloorOff) in ttls.dat are never mutated in
// place before LevelDB advances, guaranteeing crash and reorg safety.
type ttlBatchWriter struct {
	ff        *FlatFileState
	spoolPath string
	budget    ttlBudget

	// committedFloorOff is the byte offset in ttls.dat of the last durable
	// checkpoint. Bytes < committedFloorOff are never overwritten via tailParts.
	committedFloorOff int64

	// Pending offset.dat range [pendingOffStartHeight .. ff.currentHeight].
	pendingOffStartHeight int32

	// Tier 1: hot-tail 16 MiB partition ring.
	tailParts   map[uint32]*ttlTailPart
	tailOrder   []uint32 // ascending partIDs currently resident in tailParts
	tailCurPart uint32

	// Direct sequential append buffer used when budget.tailMaxParts == 0.
	directBuf     []byte
	directBaseOff int64

	// Tier 2: per-partition patch staging + CRC32C spool file.
	partStage     map[uint32][]ttlPatch
	partExtents   map[uint32][]ttlSpoolExtent
	stagedPatches int64
	spoolFile     *os.File
	spoolBytes    int64
}

func ttlSpoolFilePath(dataDir string) string {
	return filepath.Join(flatFilePath(dataDir, flatTTLsName), ttlSpoolFileName)
}

func newTTLBatchWriter(ff *FlatFileState, dataDir string, budget ttlBudget) *ttlBatchWriter {
	if budget.applyWorkers < 1 {
		budget.applyWorkers = 1
	}
	if budget.spoolStageBudget <= 0 {
		budget.spoolStageBudget = 4 << 20
	}
	if budget.maxSpoolDisk <= 0 {
		budget.maxSpoolDisk = ttlDefaultMaxSpoolDisk
	}

	ff.mtx.RLock()
	curOff := ff.currentOffset
	curHeight := ff.currentHeight
	ff.mtx.RUnlock()

	w := &ttlBatchWriter{
		ff:                    ff,
		spoolPath:             ttlSpoolFilePath(dataDir),
		budget:                budget,
		committedFloorOff:     curOff,
		pendingOffStartHeight: curHeight + 1,
		tailParts:             make(map[uint32]*ttlTailPart, budget.tailMaxParts+1),
		tailCurPart:           uint32(curOff >> ttlPartShift),
		directBaseOff:         curOff,
		partStage:             make(map[uint32][]ttlPatch),
		partExtents:           make(map[uint32][]ttlSpoolExtent),
	}

	if budget.tailMaxParts > 0 {
		offInPart := int(curOff & ttlPartMask)
		if offInPart > 0 {
			w.ensureTailPart(w.tailCurPart, offInPart, offInPart)
		}
	}
	return w
}

func (w *ttlBatchWriter) ensureTailPart(partID uint32, initValid, initWriteStart int) *ttlTailPart {
	if p, ok := w.tailParts[partID]; ok {
		return p
	}
	p := &ttlTailPart{
		buf:        make([]byte, ttlPartSize),
		validLen:   initValid,
		writeStart: initWriteStart,
	}
	w.tailParts[partID] = p
	w.tailOrder = append(w.tailOrder, partID)
	w.tailCurPart = partID
	return p
}

func (w *ttlBatchWriter) flushTailPart(partID uint32, p *ttlTailPart) error {
	if !p.dirty || p.validLen <= p.writeStart {
		p.dirty = false
		return nil
	}
	fileOff := int64(partID)<<ttlPartShift + int64(p.writeStart)
	if _, err := w.ff.dataFile.WriteAt(p.buf[p.writeStart:p.validLen], fileOff); err != nil {
		return err
	}
	p.dirty = false
	return nil
}

func (w *ttlBatchWriter) evictOldestTailPart() error {
	if len(w.tailOrder) == 0 {
		return nil
	}
	oldest := w.tailOrder[0]
	w.tailOrder = w.tailOrder[1:]
	p := w.tailParts[oldest]
	delete(w.tailParts, oldest)
	return w.flushTailPart(oldest, p)
}

func (w *ttlBatchWriter) flushDirectBuf() error {
	if len(w.directBuf) == 0 {
		return nil
	}
	if _, err := w.ff.dataFile.WriteAt(w.directBuf, w.directBaseOff); err != nil {
		return err
	}
	w.directBaseOff += int64(len(w.directBuf))
	w.directBuf = w.directBuf[:0]
	return nil
}

func (w *ttlBatchWriter) appendDirectBytes(b []byte) error {
	if len(b) == 0 {
		return nil
	}
	if len(w.directBuf) > 0 && len(w.directBuf)+len(b) > ttlDirectAppendBufSize {
		if err := w.flushDirectBuf(); err != nil {
			return err
		}
	}
	if len(b) >= ttlDirectAppendBufSize {
		if _, err := w.ff.dataFile.WriteAt(b, w.directBaseOff); err != nil {
			return err
		}
		w.directBaseOff += int64(len(b))
		return nil
	}
	if w.directBuf == nil {
		w.directBuf = make([]byte, 0, ttlDirectAppendBufSize)
	}
	w.directBuf = append(w.directBuf, b...)
	return nil
}

func (w *ttlBatchWriter) appendDirectZeros(n int) error {
	var zeroPage [32 << 10]byte
	for n > 0 {
		chunk := n
		if chunk > len(zeroPage) {
			chunk = len(zeroPage)
		}
		if err := w.appendDirectBytes(zeroPage[:chunk]); err != nil {
			return err
		}
		n -= chunk
	}
	return nil
}

// AppendEmptyBlocks appends framed zero-initialized TTL records for contiguous
// heights [startHeight .. startHeight+len(numAdds)-1] directly into the hot
// tail ring (or sequential append buffer when tailMaxParts == 0).
func (w *ttlBatchWriter) AppendEmptyBlocks(startHeight int32, numAdds []int32) error {
	if len(numAdds) == 0 {
		return nil
	}

	w.ff.mtx.Lock()
	defer w.ff.mtx.Unlock()

	if startHeight != w.ff.currentHeight+1 || startHeight <= 0 {
		return fmt.Errorf("ttlBatchWriter: expected height %d, got %d",
			w.ff.currentHeight+1, startHeight)
	}

	curOff := w.ff.currentOffset
	var hdr [8]byte
	copy(hdr[:4], magicBytes[:])

	for _, nAdds := range numAdds {
		if nAdds < 0 {
			return fmt.Errorf("ttlBatchWriter: negative numAdds %d", nAdds)
		}
		payloadLen := int(nAdds) * ttlSize
		binary.BigEndian.PutUint32(hdr[4:8], uint32(payloadLen))
		recOff := curOff

		if w.budget.tailMaxParts == 0 {
			if err := w.appendDirectBytes(hdr[:]); err != nil {
				return err
			}
			if payloadLen > 0 {
				if err := w.appendDirectZeros(payloadLen); err != nil {
					return err
				}
			}
			curOff += 8 + int64(payloadLen)
		} else {
			// Write 8-byte header (always 8-byte aligned, never straddles 16 MiB).
			partID := uint32(curOff >> ttlPartShift)
			offInPart := int(curOff & ttlPartMask)
			p, ok := w.tailParts[partID]
			if !ok {
				for len(w.tailOrder) >= w.budget.tailMaxParts {
					if err := w.evictOldestTailPart(); err != nil {
						return err
					}
				}
				p = w.ensureTailPart(partID, offInPart, offInPart)
			}
			copy(p.buf[offInPart:offInPart+8], hdr[:])
			p.validLen = offInPart + 8
			p.dirty = true
			curOff += 8

			// Write zero-initialized payload (may straddle 16 MiB boundaries).
			rem := payloadLen
			for rem > 0 {
				partID = uint32(curOff >> ttlPartShift)
				offInPart = int(curOff & ttlPartMask)
				p, ok = w.tailParts[partID]
				if !ok {
					for len(w.tailOrder) >= w.budget.tailMaxParts {
						if err := w.evictOldestTailPart(); err != nil {
							return err
						}
					}
					p = w.ensureTailPart(partID, offInPart, offInPart)
				}
				space := ttlPartSize - offInPart
				take := rem
				if take > space {
					take = space
				}
				// Freshly allocated buffers are already zeroed; zero explicitly in case
				// a buffer is ever reused or extended past prior bytes.
				clear(p.buf[offInPart : offInPart+take])
				p.validLen = offInPart + take
				p.dirty = true
				curOff += int64(take)
				rem -= take
			}
		}

		w.ff.offsets = append(w.ff.offsets, recOff)
		w.ff.currentOffset = curOff
		w.ff.currentHeight++
	}

	return nil
}

// RecordSpends records TTL death entries (deathHeight, deathBlkIdx=i) for each
// spent output created at (createHeights[i], createIndexes[i]).
func (w *ttlBatchWriter) RecordSpends(deathHeight int32, createHeights []int32,
	createIndexes []int32) error {

	if len(createHeights) == 0 {
		return nil
	}
	if len(createHeights) != len(createIndexes) {
		return fmt.Errorf("ttlBatchWriter: mismatched createHeights (%d) vs createIndexes (%d)",
			len(createHeights), len(createIndexes))
	}

	w.ff.mtx.RLock()
	curHeight := w.ff.currentHeight
	curOffset := w.ff.currentOffset
	offsets := w.ff.offsets
	w.ff.mtx.RUnlock()

	dh := uint32(deathHeight)
	for i, ch := range createHeights {
		ci := createIndexes[i]
		if ch > curHeight || ch <= 0 {
			return fmt.Errorf("Best height is %v, can't overwrite at height %v",
				curHeight, ch)
		}
		fOffset := offsets[ch]
		if fOffset < 0 || (ch > 1 && fOffset == 0) {
			return fmt.Errorf("cannot overwrite height %d: invalid record offset %d",
				ch, fOffset)
		}
		var nextOffset int64
		if ch < curHeight {
			nextOffset = offsets[ch+1]
		} else {
			nextOffset = curOffset
		}
		recordSize := nextOffset - fOffset - 8
		if recordSize < 0 {
			return fmt.Errorf("cannot overwrite height %d: invalid record span [%d, %d)",
				ch, fOffset, nextOffset)
		}
		byteOff := int64(ci) * ttlSize
		if ci < 0 || byteOff+ttlSize > recordSize {
			return fmt.Errorf("overwrite outside height %d record: offset %d, size %d, record size %d",
				ch, byteOff, ttlSize, recordSize)
		}

		absOff := fOffset + 8 + byteOff
		partID := uint32(absOff >> ttlPartShift)
		relOff := uint32(absOff & ttlPartMask)

		// Tier 1 fast path: uncommitted tail slot resident in RAM.
		if absOff >= w.committedFloorOff {
			if p, ok := w.tailParts[partID]; ok {
				byteOrder.PutUint32(p.buf[relOff:relOff+uint32Size], dh)
				byteOrder.PutUint32(p.buf[relOff+uint32Size:relOff+ttlSize], uint32(i))
				p.dirty = true
				continue
			}
		}

		// Tier 2: stage patch for this 16 MiB partition.
		st := append(w.partStage[partID], ttlPatch{
			relOff:      relOff,
			deathHeight: dh,
			deathBlkIdx: uint32(i),
		})
		w.partStage[partID] = st
		w.stagedPatches++

		if len(st) >= ttlStageFlushCount {
			if err := w.spillPartition(partID); err != nil {
				return err
			}
		} else if w.stagedPatches*ttlSpoolRecSize >= w.budget.spoolStageBudget {
			if err := w.spillLargestPartition(); err != nil {
				return err
			}
		}
	}

	return nil
}

func (w *ttlBatchWriter) ensureSpoolFile() error {
	if w.spoolFile != nil {
		return nil
	}
	f, err := os.OpenFile(w.spoolPath, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	w.spoolFile = f
	w.spoolBytes = 0
	return nil
}

func (w *ttlBatchWriter) spillPartition(partID uint32) error {
	patches := w.partStage[partID]
	if len(patches) == 0 {
		return nil
	}
	if err := w.ensureSpoolFile(); err != nil {
		return err
	}

	count := uint32(len(patches))
	chunkBytes := ttlSpoolChunkHdrSize + int(count)*ttlSpoolRecSize
	buf := make([]byte, chunkBytes)
	copy(buf[0:4], ttlSpoolMagic[:])
	binary.LittleEndian.PutUint32(buf[4:8], partID)
	binary.LittleEndian.PutUint32(buf[8:12], count)

	off := ttlSpoolChunkHdrSize
	for _, p := range patches {
		binary.LittleEndian.PutUint32(buf[off:off+4], p.relOff)
		binary.LittleEndian.PutUint32(buf[off+4:off+8], p.deathHeight)
		binary.LittleEndian.PutUint32(buf[off+8:off+12], p.deathBlkIdx)
		off += ttlSpoolRecSize
	}
	crc := crc32.Update(0, ttlCRC32CTab, buf[4:12])
	crc = crc32.Update(crc, ttlCRC32CTab, buf[ttlSpoolChunkHdrSize:])
	binary.LittleEndian.PutUint32(buf[12:16], crc)

	fileOff := w.spoolBytes
	if _, err := w.spoolFile.WriteAt(buf, fileOff); err != nil {
		return err
	}
	w.spoolBytes += int64(chunkBytes)
	w.partExtents[partID] = append(w.partExtents[partID], ttlSpoolExtent{
		fileOff: fileOff + ttlSpoolChunkHdrSize,
		count:   count,
	})
	w.stagedPatches -= int64(len(patches))
	delete(w.partStage, partID)
	return nil
}

func (w *ttlBatchWriter) spillLargestPartition() error {
	var bestPart uint32
	bestLen := 0
	for pid, patches := range w.partStage {
		if len(patches) > bestLen {
			bestLen = len(patches)
			bestPart = pid
		}
	}
	if bestLen == 0 {
		return nil
	}
	return w.spillPartition(bestPart)
}

func (w *ttlBatchWriter) flushAllTailAndOffsets() error {
	w.ff.mtx.Lock()
	defer w.ff.mtx.Unlock()

	if err := w.flushDirectBuf(); err != nil {
		return err
	}
	for _, pid := range w.tailOrder {
		p := w.tailParts[pid]
		if err := w.flushTailPart(pid, p); err != nil {
			return err
		}
	}

	// Publish pending offsets in one WriteAt syscall after dataFile writes complete.
	if w.pendingOffStartHeight <= w.ff.currentHeight {
		count := int(w.ff.currentHeight - w.pendingOffStartHeight + 1)
		offsetBuf := make([]byte, count*8)
		for i := 0; i < count; i++ {
			h := w.pendingOffStartHeight + int32(i)
			binary.BigEndian.PutUint64(offsetBuf[i*8:(i+1)*8], uint64(w.ff.offsets[h]))
		}
		if _, err := w.ff.offsetFile.WriteAt(offsetBuf, int64(w.pendingOffStartHeight)*8); err != nil {
			return err
		}
		w.pendingOffStartHeight = w.ff.currentHeight + 1
	}

	return nil
}

func (w *ttlBatchWriter) spillAllStaged() error {
	if len(w.partStage) == 0 {
		return nil
	}
	partIDs := make([]uint32, 0, len(w.partStage))
	for pid := range w.partStage {
		partIDs = append(partIDs, pid)
	}
	slices.Sort(partIDs)
	for _, pid := range partIDs {
		if err := w.spillPartition(pid); err != nil {
			return err
		}
	}
	return nil
}

// CheckpointSync flushes all tail partitions and pending offsets to ttls.dat /
// offset.dat, flushes staged historical patches to ttl_patches.spool, freezes
// committedFloorOff at the current offset so post-checkpoint spends cannot
// mutate pre-checkpoint bytes in place, and fsyncs all three files.
func (w *ttlBatchWriter) CheckpointSync() error {
	if err := w.flushAllTailAndOffsets(); err != nil {
		return err
	}
	if err := w.spillAllStaged(); err != nil {
		return err
	}

	w.ff.mtx.Lock()
	curOff := w.ff.currentOffset
	// Freeze all resident tail partitions up to curOff so subsequent windows
	// cannot overwrite bytes belonging to this committed checkpoint.
	w.committedFloorOff = curOff
	for _, pid := range w.tailOrder {
		p := w.tailParts[pid]
		p.writeStart = p.validLen
	}
	// Evict completed frozen partitions that can no longer accept tail writes.
	kept := w.tailOrder[:0]
	for _, pid := range w.tailOrder {
		p := w.tailParts[pid]
		if p.validLen >= ttlPartSize {
			delete(w.tailParts, pid)
		} else {
			kept = append(kept, pid)
		}
	}
	w.tailOrder = kept
	w.ff.mtx.Unlock()

	if err := w.ff.Sync(); err != nil {
		return err
	}
	if w.spoolFile != nil {
		if err := w.spoolFile.Sync(); err != nil {
			return err
		}
	}
	return nil
}

// NeedsCompaction reports whether the on-disk TTL spool has reached its disk
// budget and should be materialized after the current checkpoint's LevelDB tip
// is committed.
func (w *ttlBatchWriter) NeedsCompaction() bool {
	return w.spoolBytes >= w.budget.maxSpoolDisk
}

// MaterializeAll flushes all tail partitions, applies every staged and spooled
// historical TTL patch across disjoint 16 MiB stripes of ttls.dat in parallel,
// fsyncs ttls.dat and offset.dat, and removes ttl_patches.spool.
//
// Callers must ensure LevelDB's indexer tip already covers all patches in the
// spool (or call CheckpointSync + commitTip + FlushMainDB first) so an unclean
// crash during materialization cannot expose uncommitted TTLs across a reorg.
func (w *ttlBatchWriter) MaterializeAll() error {
	if err := w.flushAllTailAndOffsets(); err != nil {
		return err
	}

	// Collect union of all dirty partition IDs from in-RAM staging and spool.
	dirtySet := make(map[uint32]struct{}, len(w.partStage)+len(w.partExtents))
	for pid, patches := range w.partStage {
		if len(patches) > 0 {
			dirtySet[pid] = struct{}{}
		}
	}
	for pid, exts := range w.partExtents {
		if len(exts) > 0 {
			dirtySet[pid] = struct{}{}
		}
	}

	if len(dirtySet) > 0 {
		dirtyParts := make([]uint32, 0, len(dirtySet))
		for pid := range dirtySet {
			dirtyParts = append(dirtyParts, pid)
		}
		slices.Sort(dirtyParts)

		w.ff.mtx.RLock()
		dataFile := w.ff.dataFile
		dataEnd := w.ff.currentOffset
		w.ff.mtx.RUnlock()

		if err := applyTTLPartitions(
			dataFile,
			dataEnd,
			w.spoolFile,
			dirtyParts,
			w.partExtents,
			w.partStage,
			0, // no height filter needed; caller already committed all patches
			w.budget.applyWorkers,
		); err != nil {
			return err
		}
	}

	// Sync ttls.dat and offset.dat before unlinking the spool so recovery stays
	// idempotent if a crash occurs before Remove completes.
	if err := w.ff.Sync(); err != nil {
		return err
	}

	if w.spoolFile != nil {
		if err := w.spoolFile.Close(); err != nil {
			return err
		}
		w.spoolFile = nil
		w.spoolBytes = 0
		if err := os.Remove(w.spoolPath); err != nil && !os.IsNotExist(err) {
			return err
		}
	}

	clear(w.partStage)
	clear(w.partExtents)
	w.stagedPatches = 0

	// Advance committedFloorOff and drop frozen full tail parts cleanly.
	w.ff.mtx.Lock()
	w.committedFloorOff = w.ff.currentOffset
	kept := w.tailOrder[:0]
	for _, pid := range w.tailOrder {
		p := w.tailParts[pid]
		p.writeStart = p.validLen
		if p.validLen >= ttlPartSize {
			delete(w.tailParts, pid)
		} else {
			kept = append(kept, pid)
		}
	}
	w.tailOrder = kept
	w.ff.mtx.Unlock()
	return nil
}

// Close releases any open spool file handle without deleting the spool.
func (w *ttlBatchWriter) Close() error {
	if w.spoolFile != nil {
		err := w.spoolFile.Close()
		w.spoolFile = nil
		return err
	}
	return nil
}

// applyTTLPartitions paints disjoint 16 MiB stripes of dataFile in parallel
// using up to workers goroutines, each reusing one 16 MiB buffer.
// When maxDeathHeight > 0, patches with deathHeight > maxDeathHeight are skipped.
func applyTTLPartitions(
	dataFile *os.File,
	dataEnd int64,
	spoolFile *os.File,
	partIDs []uint32,
	extents map[uint32][]ttlSpoolExtent,
	inRAM map[uint32][]ttlPatch,
	maxDeathHeight uint32,
	workers int,
) error {
	if len(partIDs) == 0 {
		return nil
	}
	if workers < 1 {
		workers = 1
	}
	if workers > len(partIDs) {
		workers = len(partIDs)
	}

	var nextIdx atomic.Int64
	var firstErr atomic.Value
	var wg sync.WaitGroup
	wg.Add(workers)

	for w := 0; w < workers; w++ {
		go func() {
			defer wg.Done()
			stripeBuf := make([]byte, ttlPartSize)
			var extentBuf []byte

			for {
				if firstErr.Load() != nil {
					return
				}
				idx := int(nextIdx.Add(1) - 1)
				if idx >= len(partIDs) {
					return
				}
				partID := partIDs[idx]
				partStart := int64(partID) << ttlPartShift
				if partStart >= dataEnd {
					continue
				}
				stripeLen := dataEnd - partStart
				if stripeLen > ttlPartSize {
					stripeLen = ttlPartSize
				}

				buf := stripeBuf[:stripeLen]
				if _, err := dataFile.ReadAt(buf, partStart); err != nil {
					firstErr.CompareAndSwap(nil, fmt.Errorf("ttl paint read stripe %d: %w", partID, err))
					return
				}

				modified := false
				if spoolFile != nil {
					for _, ext := range extents[partID] {
						need := int(ext.count) * ttlSpoolRecSize
						if cap(extentBuf) < need {
							extentBuf = make([]byte, need)
						} else {
							extentBuf = extentBuf[:need]
						}
						if _, err := spoolFile.ReadAt(extentBuf, ext.fileOff); err != nil {
							firstErr.CompareAndSwap(nil, fmt.Errorf("ttl paint read spool stripe %d: %w", partID, err))
							return
						}
						for off := 0; off < need; off += ttlSpoolRecSize {
							relOff := binary.LittleEndian.Uint32(extentBuf[off : off+4])
							dh := binary.LittleEndian.Uint32(extentBuf[off+4 : off+8])
							dbi := binary.LittleEndian.Uint32(extentBuf[off+8 : off+12])
							if maxDeathHeight > 0 && dh > maxDeathHeight {
								continue
							}
							if int64(relOff)+ttlSize > stripeLen {
								continue
							}
							byteOrder.PutUint32(buf[relOff:relOff+uint32Size], dh)
							byteOrder.PutUint32(buf[relOff+uint32Size:relOff+ttlSize], dbi)
							modified = true
						}
					}
				}

				for _, p := range inRAM[partID] {
					if maxDeathHeight > 0 && p.deathHeight > maxDeathHeight {
						continue
					}
					if int64(p.relOff)+ttlSize > stripeLen {
						continue
					}
					byteOrder.PutUint32(buf[p.relOff:p.relOff+uint32Size], p.deathHeight)
					byteOrder.PutUint32(buf[p.relOff+uint32Size:p.relOff+ttlSize], p.deathBlkIdx)
					modified = true
				}

				if modified {
					if _, err := dataFile.WriteAt(buf, partStart); err != nil {
						firstErr.CompareAndSwap(nil, fmt.Errorf("ttl paint write stripe %d: %w", partID, err))
						return
					}
				}
			}
		}()
	}

	wg.Wait()
	if v := firstErr.Load(); v != nil {
		return v.(error)
	}
	return nil
}

// RecoverPendingTTLSpool idempotently recovers any uncommitted or partially
// materialized ttl_patches.spool file on startup. It verifies CRC32C per chunk
// (stopping cleanly at EOF or a torn/corrupt tail), applies only patches with
// deathHeight <= tipHeight within the committed data bounds of tipHeight,
// fsyncs ttls.dat, and removes the spool file.
func RecoverPendingTTLSpool(ff *FlatFileState, dataDir string, tipHeight int32,
	workers int) error {

	spoolPath := ttlSpoolFilePath(dataDir)
	sf, err := os.Open(spoolPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}

	if tipHeight <= 0 || ff == nil || ff.mtx == nil {
		_ = sf.Close()
		return os.Remove(spoolPath)
	}

	info, err := sf.Stat()
	if err != nil {
		_ = sf.Close()
		return err
	}
	fileSize := info.Size()

	partExtents := make(map[uint32][]ttlSpoolExtent)
	var hdr [ttlSpoolChunkHdrSize]byte
	var payloadBuf []byte
	var off int64

	for off+ttlSpoolChunkHdrSize <= fileSize {
		if _, err := sf.ReadAt(hdr[:], off); err != nil {
			break
		}
		if hdr[0] != ttlSpoolMagic[0] || hdr[1] != ttlSpoolMagic[1] ||
			hdr[2] != ttlSpoolMagic[2] || hdr[3] != ttlSpoolMagic[3] {
			break
		}
		partID := binary.LittleEndian.Uint32(hdr[4:8])
		count := binary.LittleEndian.Uint32(hdr[8:12])
		wantCRC := binary.LittleEndian.Uint32(hdr[12:16])

		payloadLen := int64(count) * ttlSpoolRecSize
		if payloadLen < 0 || off+ttlSpoolChunkHdrSize+payloadLen > fileSize {
			break
		}
		if count > 0 {
			if cap(payloadBuf) < int(payloadLen) {
				payloadBuf = make([]byte, payloadLen)
			} else {
				payloadBuf = payloadBuf[:payloadLen]
			}
			if _, err := sf.ReadAt(payloadBuf, off+ttlSpoolChunkHdrSize); err != nil {
				break
			}
			gotCRC := crc32.Update(0, ttlCRC32CTab, hdr[4:12])
			gotCRC = crc32.Update(gotCRC, ttlCRC32CTab, payloadBuf)
			if gotCRC != wantCRC {
				break
			}
			partExtents[partID] = append(partExtents[partID], ttlSpoolExtent{
				fileOff: off + ttlSpoolChunkHdrSize,
				count:   count,
			})
		} else {
			gotCRC := crc32.Update(0, ttlCRC32CTab, hdr[4:12])
			if gotCRC != wantCRC {
				break
			}
		}

		off += ttlSpoolChunkHdrSize + payloadLen
	}

	if len(partExtents) > 0 {
		ff.mtx.RLock()
		var committedDataEnd int64
		if ff.currentHeight > tipHeight {
			committedDataEnd = ff.offsets[tipHeight+1]
		} else {
			committedDataEnd = ff.currentOffset
		}
		dataFile := ff.dataFile
		ff.mtx.RUnlock()

		partIDs := make([]uint32, 0, len(partExtents))
		for pid := range partExtents {
			partIDs = append(partIDs, pid)
		}
		slices.Sort(partIDs)

		if err := applyTTLPartitions(
			dataFile,
			committedDataEnd,
			sf,
			partIDs,
			partExtents,
			nil,
			uint32(tipHeight),
			workers,
		); err != nil {
			_ = sf.Close()
			return err
		}
		if err := ff.Sync(); err != nil {
			_ = sf.Close()
			return err
		}
	}

	if err := sf.Close(); err != nil {
		return err
	}
	return os.Remove(spoolPath)
}

// initTTLStateParallel streams ttls.dat sequentially via a 4 MiB buffered
// reader, masks DeathHeight > height and computes SHA-256 leaf commitments in
// parallel across GOMAXPROCS workers, and appends ordered leaf hashes to
// utreexo.Pollard in chunks.
func (idx *FlatUtreexoProofIndex) initTTLStateParallel(height int32) (*utreexo.Pollard, error) {
	p := utreexo.NewAccumulator()

	// Add ttl for block 0 so height 1 has target 1.
	var emptyBuf [5]byte // BlockHeight=0 (4B) + count=0 (1B)
	emptyHash := sha256.Sum256(emptyBuf[:])
	if err := p.Modify([]utreexo.Leaf{{Hash: emptyHash}}, nil, utreexo.Proof{}); err != nil {
		return nil, err
	}
	if height <= 0 {
		return &p, nil
	}
	if idx.config.Pruned {
		return nil, fmt.Errorf("Cannot fetch ttl data as the node is pruned")
	}

	idx.ttlState.mtx.RLock()
	bestHeight := idx.ttlState.currentHeight
	if height > bestHeight {
		idx.ttlState.mtx.RUnlock()
		return nil, fmt.Errorf("Couldn't fetch ttl data for height %d", height)
	}
	var endOffset int64
	if height < bestHeight {
		endOffset = idx.ttlState.offsets[height+1]
	} else {
		endOffset = idx.ttlState.currentOffset
	}
	dataFile := idx.ttlState.dataFile
	idx.ttlState.mtx.RUnlock()

	sr := io.NewSectionReader(dataFile, 0, endOffset)
	br := bufio.NewReaderSize(sr, 4<<20)

	numWorkers := runtime.GOMAXPROCS(0)
	if numWorkers < 1 {
		numWorkers = 1
	}

	const (
		chunkMaxBlocks = 4096
		chunkMaxBytes  = 16 << 20
	)

	type recSpan struct {
		height int32
		off    int
		size   int
	}
	spans := make([]recSpan, 0, chunkMaxBlocks)
	rawBuf := make([]byte, 0, chunkMaxBytes)
	leaves := make([]utreexo.Leaf, chunkMaxBlocks)
	var recHdr [8]byte
	maxDeath := uint32(height)

	hashChunk := func(n int) {
		if n == 0 {
			return
		}
		workers := numWorkers
		if n < 64 {
			workers = 1
		} else if workers > n {
			workers = n
		}
		var wg sync.WaitGroup
		wg.Add(workers)
		for w := 0; w < workers; w++ {
			lo := w * n / workers
			hi := (w + 1) * n / workers
			go func(lo, hi int) {
				defer wg.Done()
				h256 := sha256.New()
				var prefix [16]byte
				var sum [32]byte
				var masked []byte
				for i := lo; i < hi; i++ {
					sp := spans[i]
					payload := rawBuf[sp.off : sp.off+sp.size]
					count := uint64(sp.size / ttlSize)

					h256.Reset()
					binary.LittleEndian.PutUint32(prefix[0:4], uint32(sp.height))
					pLen := 4
					switch {
					case count < 0xfd:
						prefix[pLen] = byte(count)
						pLen++
					case count <= 0xffff:
						prefix[pLen] = 0xfd
						binary.LittleEndian.PutUint16(prefix[pLen+1:pLen+3], uint16(count))
						pLen += 3
					case count <= 0xffffffff:
						prefix[pLen] = 0xfe
						binary.LittleEndian.PutUint32(prefix[pLen+1:pLen+5], uint32(count))
						pLen += 5
					default:
						prefix[pLen] = 0xff
						binary.LittleEndian.PutUint64(prefix[pLen+1:pLen+9], count)
						pLen += 9
					}
					_, _ = h256.Write(prefix[:pLen])

					// Fast path: check if any entry has DeathHeight > maxDeath.
					// If none do, hash raw bytes directly with zero copy.
					needsMask := false
					for off := 0; off+ttlSize <= len(payload); off += ttlSize {
						if byteOrder.Uint32(payload[off:off+uint32Size]) > maxDeath {
							needsMask = true
							break
						}
					}
					if !needsMask {
						_, _ = h256.Write(payload[:count*ttlSize])
					} else {
						needLen := int(count) * ttlSize
						if cap(masked) < needLen {
							masked = make([]byte, needLen)
						} else {
							masked = masked[:needLen]
						}
						copy(masked, payload[:needLen])
						for off := 0; off < needLen; off += ttlSize {
							if byteOrder.Uint32(masked[off:off+uint32Size]) > maxDeath {
								clear(masked[off : off+ttlSize])
							}
						}
						_, _ = h256.Write(masked)
					}

					h256.Sum(sum[:0])
					leaves[i] = utreexo.Leaf{Hash: sum}
				}
			}(lo, hi)
		}
		wg.Wait()
	}

	for h := int32(1); h <= height; h++ {
		if _, err := io.ReadFull(br, recHdr[:]); err != nil {
			return nil, fmt.Errorf("read ttl header at height %d: %w", h, err)
		}
		if recHdr[0] != magicBytes[0] || recHdr[1] != magicBytes[1] ||
			recHdr[2] != magicBytes[2] || recHdr[3] != magicBytes[3] {
			return nil, fmt.Errorf("Read wrong magic bytes. Expect %x but got %x",
				magicBytes, recHdr[:4])
		}
		size := int(binary.BigEndian.Uint32(recHdr[4:8]))

		if len(spans) > 0 && (len(spans) >= chunkMaxBlocks || len(rawBuf)+size > chunkMaxBytes) {
			hashChunk(len(spans))
			if err := p.Modify(leaves[:len(spans)], nil, utreexo.Proof{}); err != nil {
				return nil, err
			}
			spans = spans[:0]
			rawBuf = rawBuf[:0]
		}

		off := len(rawBuf)
		if cap(rawBuf) < off+size {
			newCap := cap(rawBuf) * 2
			if newCap < off+size {
				newCap = off + size
			}
			grown := make([]byte, off+size, newCap)
			copy(grown, rawBuf)
			rawBuf = grown
		} else {
			rawBuf = rawBuf[:off+size]
		}
		if size > 0 {
			if _, err := io.ReadFull(br, rawBuf[off:off+size]); err != nil {
				return nil, fmt.Errorf("read ttl payload at height %d: %w", h, err)
			}
		}
		spans = append(spans, recSpan{height: h, off: off, size: size})
	}

	if len(spans) > 0 {
		hashChunk(len(spans))
		if err := p.Modify(leaves[:len(spans)], nil, utreexo.Proof{}); err != nil {
			return nil, err
		}
	}

	return &p, nil
}
