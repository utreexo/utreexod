// Copyright (c) 2026 The utreexo developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package indexers

import (
	"bufio"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/utreexo/utreexo"
	"github.com/utreexo/utreexo/forest"
	"github.com/utreexo/utreexod/bip182"
	"github.com/utreexo/utreexod/bip183"
	"github.com/utreexo/utreexod/blockchain"
	"github.com/utreexo/utreexod/btcutil"
)

const (
	// bulkIngestBatchBlocks bounds Pass-1 sub-batch RAM before scattering to
	// forest.BulkSession and flushing leafdata/TTL events.
	bulkIngestBatchBlocks = 512

	// bulkDeferredFlushBytes bounds chunk size when replaying deferred framed
	// leafdata from scratch into leafDataState.StoreBatchFramed.
	bulkDeferredFlushBytes = 4 << 20
)

// bulkBudget derives all super-window RAM, disk, and parallelism settings from
// MaxMemoryUsage so low-memory nodes stay within budget while high-memory nodes
// maximize Pass 1 <-> Pass 2+3 overlap.
type bulkBudget struct {
	windowMaxOps    int64
	firstWinMaxOps  int64
	maxWindowBlocks int
	numStripes      int
	blockBucketSize int
	prefetchWorkers int
	prefetchChunk   int
	prefetchRing    int
	ttl             ttlBudget
}

func computeBulkBudget(maxMem int64, totalBlocks int32, maxEpochBlocks int) bulkBudget {
	var windowMaxOps int64
	if maxMem >= 512<<20 {
		windowMaxOps = maxMem / 22
		if windowMaxOps < 36_000_000 {
			windowMaxOps = 36_000_000
		}
		if windowMaxOps > 45_000_000 {
			windowMaxOps = 45_000_000
		}
	} else {
		windowMaxOps = maxMem / 8
		if windowMaxOps < 64_000 {
			windowMaxOps = 64_000
		}
		if windowMaxOps > 45_000_000 {
			windowMaxOps = 45_000_000
		}
	}

	// Start Window 0 at ~24M ops on large chains so Window 0 Pass 1 finishes
	// quickly (~3s) while Window 0 Pass 2+3 (~4s) overlaps 1:1 with Window 1 Pass 1!
	firstWinMaxOps := windowMaxOps
	if totalBlocks > 50_000 && firstWinMaxOps > 24_000_000 {
		firstWinMaxOps = 24_000_000
	}

	// 16 stripes (8 historical + 8 growth) keeps >= 38 chunks per growth
	// stripe so 32-thread CPUs stay saturated without stripe-barrier starvation.
	numStripes := 16
	blockBucketSize := 512
	if windowMaxOps < 1_000_000 || (totalBlocks > 0 && totalBlocks < 4096) {
		numStripes = 8
		blockBucketSize = 64
	}

	prefetchWorkers := runtime.GOMAXPROCS(0)
	maxPrefetch := 16
	if maxMem < 512<<20 {
		maxPrefetch = 6
	}
	if maxMem < 64<<20 {
		maxPrefetch = 2
	}
	if prefetchWorkers > maxPrefetch {
		prefetchWorkers = maxPrefetch
	}
	if prefetchWorkers < 1 {
		prefetchWorkers = 1
	}

	prefetchChunk := 32
	prefetchRing := 16
	if maxMem < 256<<20 {
		prefetchRing = 8
	}
	if maxMem < 64<<20 {
		prefetchChunk = 16
		prefetchRing = 4
	}

	return bulkBudget{
		windowMaxOps:    windowMaxOps,
		firstWinMaxOps:  firstWinMaxOps,
		maxWindowBlocks: maxEpochBlocks,
		numStripes:      numStripes,
		blockBucketSize: blockBucketSize,
		prefetchWorkers: prefetchWorkers,
		prefetchChunk:   prefetchChunk,
		prefetchRing:    prefetchRing,
		ttl:             computeTTLBudget(maxMem),
	}
}

// bulkBlkMeta holds pointer-free per-block metadata retained across a window.
type bulkBlkMeta struct {
	hash      chainhash.Hash
	height    int32
	numAdds   int32
	numDels   uint32
	ldSize    uint32
	txCount   int32
	timestamp int64
}

// bulkPreprocessedBlock is the transient Pass-1 output for one block; its
// payload and createHeights slices are released immediately after each
// bulkIngestBatchBlocks sub-batch.
type bulkPreprocessedBlock struct {
	input           forest.BlockInput
	leafDataPayload []byte
	createHeights   []int32
	meta            bulkBlkMeta
}

// bulkPreprocessWorker holds reusable per-worker state pooled across
// preprocessBlocksParallel sub-batches so BlockUtreexoScratch maps/slices,
// LeafHasher digests, and hash scratch buffers are never reallocated per batch.
type bulkPreprocessWorker struct {
	lh        *bip182.LeafHasher
	scratch   blockchain.BlockUtreexoScratch
	hashBatch [][32]byte
}

var bulkPreprocessWorkerPool = sync.Pool{
	New: func() any {
		return &bulkPreprocessWorker{
			lh: bip182.NewLeafHasher(),
		}
	},
}

// preprocessBlocksParallel decodes UTXO adds/dels, hashes leaves in multi-buffer
// SIMD batches with reusable per-worker LeafHashers and BlockUtreexoScratch, and
// immediately encodes compact leafdata payloads so no []bip182.LeafData
// (PkScript []byte) pointers survive past this sub-batch.
//
// When reusableWorkers has length >= workers, it is used directly (surviving GC
// cycles across all sub-batches of a catch-up run!); otherwise temporary worker
// state is borrowed from bulkPreprocessWorkerPool.
func preprocessBlocksParallel(
	chain *blockchain.BlockChain,
	blockHashes []chainhash.Hash,
	blocks []blockchain.PrefetchedBlock,
	pruned bool,
	workers int,
	reusableWorkers []bulkPreprocessWorker,
) ([]bulkPreprocessedBlock, error) {
	n := len(blocks)
	if n == 0 {
		return nil, nil
	}
	out := make([]bulkPreprocessedBlock, n)
	if workers < 1 {
		workers = 1
	}
	if workers > n {
		workers = n
	}

	var nextIdx atomic.Int64
	var firstErr atomic.Value
	var wg sync.WaitGroup
	wg.Add(workers)

	for w := 0; w < workers; w++ {
		wIdx := w
		go func() {
			defer wg.Done()
			var pw *bulkPreprocessWorker
			if wIdx < len(reusableWorkers) {
				pw = &reusableWorkers[wIdx]
				if pw.lh == nil {
					pw.lh = bip182.NewLeafHasher()
				}
			} else {
				pw = bulkPreprocessWorkerPool.Get().(*bulkPreprocessWorker)
				defer bulkPreprocessWorkerPool.Put(pw)
			}
			lh := pw.lh
			for {
				if firstErr.Load() != nil {
					return
				}
				i := int(nextIdx.Add(1) - 1)
				if i >= n {
					return
				}
				pb := &blocks[i]
				blk := pb.Block
				height := pb.Height

				adds, dels, err := blockchain.ExtractBlockUtreexoLeaves(
					&pw.scratch, blk, pb.Hash, pb.SpentTxos, blockHashes, chain,
				)
				if err != nil {
					pw.scratch.ClearLeaves()
					firstErr.CompareAndSwap(nil, fmt.Errorf("BlockToDelLeaves at height %d: %w", height, err))
					return
				}

				var delHashes []utreexo.Hash
				if len(dels) > 0 {
					if cap(pw.hashBatch) < len(dels) {
						pw.hashBatch = make([][32]byte, len(dels))
					}
					hb := pw.hashBatch[:len(dels)]
					lh.HashLeaves(dels, hb)
					delHashes = make([]utreexo.Hash, len(dels))
					for j := range hb {
						delHashes[j] = hb[j]
					}
				}
				var addLeaves []utreexo.Leaf
				if len(adds) > 0 {
					if cap(pw.hashBatch) < len(adds) {
						pw.hashBatch = make([][32]byte, len(adds))
					}
					hb := pw.hashBatch[:len(adds)]
					lh.HashLeaves(adds, hb)
					addLeaves = make([]utreexo.Leaf, len(adds))
					for j := range hb {
						addLeaves[j] = utreexo.Leaf{Hash: hb[j], Remember: false}
					}
				}

				var ldPayload []byte
				var createHeights []int32
				var ldSize uint32
				if !pruned {
					ldPayload, err = bip183.AppendUtxoData(nil, dels)
					if err != nil {
						pw.scratch.ClearLeaves()
						firstErr.CompareAndSwap(nil, fmt.Errorf("AppendUtxoData at height %d: %w", height, err))
						return
					}
					ldSize = uint32(len(ldPayload))
					if len(dels) > 0 {
						createHeights = make([]int32, len(dels))
						for j := range dels {
							createHeights[j] = dels[j].Height
						}
					}
				}

				out[i] = bulkPreprocessedBlock{
					input: forest.BlockInput{
						Adds:      addLeaves,
						DelHashes: delHashes,
					},
					leafDataPayload: ldPayload,
					createHeights:   createHeights,
					meta: bulkBlkMeta{
						hash:      pb.Hash,
						height:    height,
						numAdds:   int32(len(adds)),
						numDels:   uint32(len(dels)),
						ldSize:    ldSize,
						txCount:   int32(len(blk.MsgBlock().Transactions)),
						timestamp: blk.MsgBlock().Header.Timestamp.Unix(),
					},
				}

				// Release raw block + stxo + PkScript pointers immediately.
				pw.scratch.ClearLeaves()
				pb.Block = nil
				pb.SpentTxos = nil
			}
		}()
	}
	wg.Wait()

	if v := firstErr.Load(); v != nil {
		return nil, v.(error)
	}
	return out, nil
}

// deferredWinFlatFiles buffers framed leafdata and TTL spend events into a
// window's scratch directory while Window W+1's Pass 1 overlaps with Window
// W's Pass 2+3 + checkpoint. Once Window W commits its checkpoint, replay()
// streams them cleanly into real flat files concurrently with Window W+1's
// Pass 2+3.
type deferredWinFlatFiles struct {
	startHeight int32
	pruned      bool

	ldPath   string
	ldFile   *os.File
	ldWriter *bufio.Writer
	ldLens   []uint32

	ttlPath   string
	ttlFile   *os.File
	ttlWriter *bufio.Writer

	numBlocks int
}

func newDeferredWinFlatFiles(scratchDir string, startHeight int32, pruned bool) (*deferredWinFlatFiles, error) {
	d := &deferredWinFlatFiles{
		startHeight: startHeight,
		pruned:      pruned,
	}
	if pruned {
		return d, nil
	}
	if err := os.MkdirAll(scratchDir, 0o700); err != nil {
		return nil, err
	}
	d.ldPath = filepath.Join(scratchDir, "leafdata.framed")
	f, err := os.OpenFile(d.ldPath, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o600)
	if err != nil {
		return nil, err
	}
	d.ldFile = f
	d.ldWriter = bufio.NewWriterSize(f, 1<<20)

	d.ttlPath = filepath.Join(scratchDir, "ttl_events.tmp")
	tf, err := os.OpenFile(d.ttlPath, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o600)
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	d.ttlFile = tf
	d.ttlWriter = bufio.NewWriterSize(tf, 1<<20)
	return d, nil
}

func (d *deferredWinFlatFiles) appendBatch(
	pre []bulkPreprocessedBlock,
	addIndexes [][]int32,
) error {
	d.numBlocks += len(pre)
	if d.pruned {
		return nil
	}

	var framed []byte
	var hdr [12]byte
	var intBuf [4]byte

	for i := range pre {
		framed = AppendFramedRecord(framed[:0], pre[i].leafDataPayload)
		if _, err := d.ldWriter.Write(framed); err != nil {
			return err
		}
		d.ldLens = append(d.ldLens, uint32(len(pre[i].leafDataPayload)))

		ch := pre[i].createHeights
		ci := addIndexes[i]
		binary.LittleEndian.PutUint32(hdr[0:4], uint32(pre[i].meta.height))
		binary.LittleEndian.PutUint32(hdr[4:8], uint32(pre[i].meta.numAdds))
		binary.LittleEndian.PutUint32(hdr[8:12], uint32(len(ch)))
		if _, err := d.ttlWriter.Write(hdr[:]); err != nil {
			return err
		}
		for _, h := range ch {
			binary.LittleEndian.PutUint32(intBuf[:], uint32(h))
			if _, err := d.ttlWriter.Write(intBuf[:]); err != nil {
				return err
			}
		}
		for _, idx := range ci {
			binary.LittleEndian.PutUint32(intBuf[:], uint32(idx))
			if _, err := d.ttlWriter.Write(intBuf[:]); err != nil {
				return err
			}
		}
	}
	return nil
}

func (d *deferredWinFlatFiles) seal() error {
	var firstErr error
	if d.ldWriter != nil {
		if err := d.ldWriter.Flush(); err != nil && firstErr == nil {
			firstErr = err
		}
		d.ldWriter = nil
	}
	if d.ldFile != nil {
		if err := d.ldFile.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
		d.ldFile = nil
	}
	if d.ttlWriter != nil {
		if err := d.ttlWriter.Flush(); err != nil && firstErr == nil {
			firstErr = err
		}
		d.ttlWriter = nil
	}
	if d.ttlFile != nil {
		if err := d.ttlFile.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
		d.ttlFile = nil
	}
	return firstErr
}

func (d *deferredWinFlatFiles) abort() {
	_ = d.seal()
	if d.ldPath != "" {
		_ = os.Remove(d.ldPath)
	}
	if d.ttlPath != "" {
		_ = os.Remove(d.ttlPath)
	}
}

// replay streams deferred empty undo records, framed leafdata records, and TTL
// events into the real flat files and deletes the temporary scratch files.
func (d *deferredWinFlatFiles) replay(idx *FlatUtreexoProofIndex, ttlWriter *ttlBatchWriter) error {
	if d.numBlocks == 0 {
		return nil
	}

	// 1. Write empty placeholder undo records in one StoreBatchFramed call.
	if err := storeEmptyUndoBatch(&idx.undoState, d.startHeight, d.numBlocks); err != nil {
		return err
	}
	if d.pruned {
		return nil
	}

	// 2. Stream leafdata.framed in ~4 MiB chunks into leafDataState.StoreBatchFramed.
	if err := func() error {
		f, err := os.Open(d.ldPath)
		if err != nil {
			return err
		}
		defer func() {
			_ = f.Close()
			_ = os.Remove(d.ldPath)
		}()
		br := bufio.NewReaderSize(f, 2<<20)

		curHeight := d.startHeight
		chunkBuf := make([]byte, 0, bulkDeferredFlushBytes)
		chunkLens := make([]uint32, 0, 2048)

		flushLD := func() error {
			if len(chunkLens) == 0 {
				return nil
			}
			if err := idx.leafDataState.StoreBatchFramed(curHeight, [][]byte{chunkBuf}, chunkLens); err != nil {
				return err
			}
			curHeight += int32(len(chunkLens))
			chunkBuf = chunkBuf[:0]
			chunkLens = chunkLens[:0]
			return nil
		}

		for _, recLen := range d.ldLens {
			framedLen := int(recLen) + 8
			if len(chunkLens) > 0 && len(chunkBuf)+framedLen > bulkDeferredFlushBytes {
				if err := flushLD(); err != nil {
					return err
				}
			}
			off := len(chunkBuf)
			if cap(chunkBuf) < off+framedLen {
				grown := make([]byte, off+framedLen, max(cap(chunkBuf)*2, off+framedLen))
				copy(grown, chunkBuf)
				chunkBuf = grown
			} else {
				chunkBuf = chunkBuf[:off+framedLen]
			}
			if _, err := io.ReadFull(br, chunkBuf[off:off+framedLen]); err != nil {
				return fmt.Errorf("read deferred leafdata: %w", err)
			}
			chunkLens = append(chunkLens, recLen)
		}
		return flushLD()
	}(); err != nil {
		return err
	}

	// 3. Stream ttl_events.tmp into ttlWriter.
	return func() error {
		f, err := os.Open(d.ttlPath)
		if err != nil {
			return err
		}
		defer func() {
			_ = f.Close()
			_ = os.Remove(d.ttlPath)
		}()
		br := bufio.NewReaderSize(f, 2<<20)
		var hdr [12]byte
		var rawInts []byte
		var createHeights []int32
		var createIndexes []int32
		addCounts := make([]int32, 0, 1024)
		var addStartHeight int32

		// Collect spends for blocks in the current AppendEmptyBlocks batch so
		// RecordSpends always sees the newly appended empty TTL records.
		type pendingSpend struct {
			deathHeight int32
			ch          []int32
			ci          []int32
		}
		var spends []pendingSpend

		flushTTLBatch := func() error {
			if len(addCounts) == 0 {
				return nil
			}
			if err := ttlWriter.AppendEmptyBlocks(addStartHeight, addCounts); err != nil {
				return err
			}
			for _, sp := range spends {
				if err := ttlWriter.RecordSpends(sp.deathHeight, sp.ch, sp.ci); err != nil {
					return err
				}
			}
			addCounts = addCounts[:0]
			spends = spends[:0]
			return nil
		}

		for i := 0; i < d.numBlocks; i++ {
			if _, err := io.ReadFull(br, hdr[:]); err != nil {
				return fmt.Errorf("read deferred ttl header: %w", err)
			}
			h := int32(binary.LittleEndian.Uint32(hdr[0:4]))
			nAdds := int32(binary.LittleEndian.Uint32(hdr[4:8]))
			nDels := int(binary.LittleEndian.Uint32(hdr[8:12]))

			if len(addCounts) == 0 {
				addStartHeight = h
			}
			addCounts = append(addCounts, nAdds)

			if nDels > 0 {
				need := nDels * 8
				if cap(rawInts) < need {
					rawInts = make([]byte, need)
				} else {
					rawInts = rawInts[:need]
				}
				if _, err := io.ReadFull(br, rawInts); err != nil {
					return fmt.Errorf("read deferred ttl payload: %w", err)
				}
				createHeights = make([]int32, nDels)
				createIndexes = make([]int32, nDels)
				for j := 0; j < nDels; j++ {
					createHeights[j] = int32(binary.LittleEndian.Uint32(rawInts[j*4 : (j+1)*4]))
				}
				base := nDels * 4
				for j := 0; j < nDels; j++ {
					createIndexes[j] = int32(binary.LittleEndian.Uint32(rawInts[base+j*4 : base+(j+1)*4]))
				}
				spends = append(spends, pendingSpend{
					deathHeight: h,
					ch:          createHeights,
					ci:          createIndexes,
				})
			}

			if len(addCounts) >= 1024 {
				if err := flushTTLBatch(); err != nil {
					return err
				}
			}
		}
		return flushTTLBatch()
	}()
}

// storeEmptyUndoBatch appends count empty placeholder undo records starting at
// startHeight in a single StoreBatchFramed call.
func storeEmptyUndoBatch(undoFF *FlatFileState, startHeight int32, count int) error {
	if count == 0 {
		return nil
	}
	framed := make([]byte, count*8)
	lens := make([]uint32, count)
	for i := 0; i < count; i++ {
		copy(framed[i*8:i*8+4], magicBytes[:])
		// big-endian length 0 is already zeroed
	}
	return undoFF.StoreBatchFramed(startHeight, [][]byte{framed}, lens)
}

// writeDirectPass1FlatFiles writes empty undo records, framed leafdata records,
// and TTL empty blocks + spends directly during Window 0's Pass 1 (when no
// previous window is pending checkpoint).
func writeDirectPass1FlatFiles(
	idx *FlatUtreexoProofIndex,
	ttlWriter *ttlBatchWriter,
	pre []bulkPreprocessedBlock,
	addIndexes [][]int32,
) error {
	if len(pre) == 0 {
		return nil
	}
	startHeight := pre[0].meta.height
	if err := storeEmptyUndoBatch(&idx.undoState, startHeight, len(pre)); err != nil {
		return fmt.Errorf("store undoblock batch at height %d: %w", startHeight, err)
	}
	if idx.config.Pruned {
		return nil
	}

	// Frame leafdata batch and write in one StoreBatchFramed call.
	totalLDBytes := 0
	for i := range pre {
		totalLDBytes += 8 + len(pre[i].leafDataPayload)
	}
	ldFramed := make([]byte, 0, totalLDBytes)
	ldLens := make([]uint32, len(pre))
	numAdds := make([]int32, len(pre))
	for i := range pre {
		ldFramed = AppendFramedRecord(ldFramed, pre[i].leafDataPayload)
		ldLens[i] = uint32(len(pre[i].leafDataPayload))
		numAdds[i] = pre[i].meta.numAdds
	}
	if err := idx.leafDataState.StoreBatchFramed(startHeight, [][]byte{ldFramed}, ldLens); err != nil {
		return fmt.Errorf("store leafdata batch at height %d: %w", startHeight, err)
	}

	if err := ttlWriter.AppendEmptyBlocks(startHeight, numAdds); err != nil {
		return fmt.Errorf("append empty ttls at height %d: %w", startHeight, err)
	}
	for i := range pre {
		if len(pre[i].createHeights) > 0 {
			if err := ttlWriter.RecordSpends(pre[i].meta.height, pre[i].createHeights, addIndexes[i]); err != nil {
				return fmt.Errorf("record ttl spends at height %d: %w", pre[i].meta.height, err)
			}
		}
	}
	return nil
}

// storePass3Bucket encodes roots (and proof + target in archival mode) in
// parallel directly into per-worker framed chunks (zero intermediate per-block
// buffers and zero second copy), writes all three flat files concurrently via
// StoreBatchFramed, appends root commitments to utreexoRootsState in one
// batched Modify, and updates ProofStats in O(1) per block.
func (idx *FlatUtreexoProofIndex) storePass3Bucket(
	metas []bulkBlkMeta,
	results []forest.BlockResult,
	progressLogger *blockProgressLogger,
) error {
	n := len(results)
	if n == 0 {
		return nil
	}
	startHeight := metas[0].height
	pruned := idx.config.Pruned

	workers := runtime.GOMAXPROCS(0)
	if workers > 16 {
		workers = 16
	}
	if n < 32 {
		workers = 1
	} else if workers > n {
		workers = n
	}

	rootLeaves := make([]utreexo.Leaf, n)
	rootChunks := make([][]byte, workers)
	rootLens := make([]uint32, n)

	var proofChunks [][]byte
	var proofLens []uint32
	var targetChunks [][]byte
	var targetLens []uint32
	if !pruned {
		proofChunks = make([][]byte, workers)
		proofLens = make([]uint32, n)
		targetChunks = make([][]byte, workers)
		targetLens = make([]uint32, n)
	}

	var wg sync.WaitGroup
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		lo := w * n / workers
		hi := (w + 1) * n / workers
		go func(w, lo, hi int) {
			defer wg.Done()
			// Pre-calculate exact capacities for this worker's slice so each
			// framed chunk allocates ONCE with zero growth copies.
			var rCap, pCap, tCap int
			for i := lo; i < hi; i++ {
				res := &results[i]
				rCap += 8 + 8 + len(res.Roots)*chainhash.HashSize
				if !pruned {
					pCap += 8 + 9 + len(res.Proof.Proof)*32
					tCap += 8 + 9 + len(res.Proof.Targets)*5
				}
			}

			rBuf := make([]byte, 0, rCap)
			var pBuf, tBuf []byte
			if !pruned {
				pBuf = make([]byte, 0, pCap)
				tBuf = make([]byte, 0, tCap)
			}

			for i := lo; i < hi; i++ {
				res := &results[i]

				// Frame roots record inline: [magic(4) | bigEndianLen(4) | numLeaves(8 LE) | roots...]
				rPayloadLen := 8 + len(res.Roots)*chainhash.HashSize
				rOff := len(rBuf)
				rBuf = rBuf[:rOff+8+rPayloadLen]
				copy(rBuf[rOff:rOff+4], magicBytes[:])
				binary.BigEndian.PutUint32(rBuf[rOff+4:rOff+8], uint32(rPayloadLen))
				byteOrder.PutUint64(rBuf[rOff+8:rOff+16], res.NumLeaves)
				for ri, root := range res.Roots {
					copy(rBuf[rOff+16+ri*chainhash.HashSize:], root[:])
				}
				rootLens[i] = uint32(rPayloadLen)
				rootLeaves[i] = utreexo.Leaf{Hash: sha256.Sum256(rBuf[rOff+8 : rOff+8+rPayloadLen])}

				if !pruned {
					// Frame proof record inline.
					pHdrOff := len(pBuf)
					pBuf = append(pBuf, magicBytes[0], magicBytes[1], magicBytes[2], magicBytes[3], 0, 0, 0, 0)
					pBuf = bip183.AppendProofHashes(pBuf, res.Proof.Proof)
					pLen := uint32(len(pBuf) - pHdrOff - 8)
					binary.BigEndian.PutUint32(pBuf[pHdrOff+4:pHdrOff+8], pLen)
					proofLens[i] = pLen

					// Frame target record inline.
					tHdrOff := len(tBuf)
					tBuf = append(tBuf, magicBytes[0], magicBytes[1], magicBytes[2], magicBytes[3], 0, 0, 0, 0)
					tBuf = bip183.AppendProofTargets(tBuf, res.Proof.Targets)
					tLen := uint32(len(tBuf) - tHdrOff - 8)
					binary.BigEndian.PutUint32(tBuf[tHdrOff+4:tHdrOff+8], tLen)
					targetLens[i] = tLen
				}
			}

			rootChunks[w] = rBuf
			if !pruned {
				proofChunks[w] = pBuf
				targetChunks[w] = tBuf
			}
		}(w, lo, hi)
	}
	wg.Wait()

	// Write roots (and proof + target in archival mode) concurrently.
	if pruned {
		if err := idx.rootsState.StoreBatchFramed(startHeight, rootChunks, rootLens); err != nil {
			return fmt.Errorf("store roots batch at height %d: %w", startHeight, err)
		}
	} else {
		var rErr, pErr, tErr error
		var wwg sync.WaitGroup
		wwg.Add(3)
		go func() {
			defer wwg.Done()
			rErr = idx.rootsState.StoreBatchFramed(startHeight, rootChunks, rootLens)
		}()
		go func() {
			defer wwg.Done()
			pErr = idx.proofState.StoreBatchFramed(startHeight, proofChunks, proofLens)
		}()
		go func() {
			defer wwg.Done()
			tErr = idx.targetState.StoreBatchFramed(startHeight, targetChunks, targetLens)
		}()
		wwg.Wait()
		if rErr != nil {
			return fmt.Errorf("store roots batch at height %d: %w", startHeight, rErr)
		}
		if pErr != nil {
			return fmt.Errorf("store proof batch at height %d: %w", startHeight, pErr)
		}
		if tErr != nil {
			return fmt.Errorf("store target batch at height %d: %w", startHeight, tErr)
		}
	}

	// Append all root leaf commitments to utreexoRootsState in one Modify call.
	if err := idx.utreexoRootsState.Modify(rootLeaves, nil, utreexo.Proof{}); err != nil {
		return fmt.Errorf("update roots state at height %d: %w", startHeight, err)
	}

	// Update ProofStats in O(1) per block (matching storeEpoch: only blocks with dels > 0).
	if !pruned {
		for i := 0; i < n; i++ {
			m := &metas[i]
			if m.numDels == 0 {
				continue
			}
			res := &results[i]
			idx.pStats.UpdateBlockSizes(
				uint64(m.numDels),
				uint64(len(res.Proof.Targets)),
				uint64(targetLens[i]),
				uint64(m.numDels),
				uint64(m.ldSize),
				uint64(len(res.Proof.Proof)),
				uint64(proofLens[i]),
				uint64(m.height),
			)
		}
	}

	if progressLogger != nil {
		var txs int64
		for i := range metas {
			txs += int64(metas[i].txCount)
		}
		last := &metas[n-1]
		progressLogger.LogProgressBatch(int64(n), txs, last.height, time.Unix(last.timestamp, 0))
	}
	return nil
}

// syncNonTTLFlatFiles fsyncs all flat files other than ttlState concurrently
// so NVMe/SSD flushes overlap instead of serializing 12 sequential fsync calls.
func (idx *FlatUtreexoProofIndex) syncNonTTLFlatFiles() error {
	states := []*FlatFileState{
		&idx.undoState,
		&idx.rootsState,
	}
	if !idx.config.Pruned {
		states = append(states, &idx.targetState, &idx.proofState,
			&idx.leafDataState, &idx.proofStatsState)
	}
	var firstErr atomic.Value
	var wg sync.WaitGroup
	wg.Add(len(states))
	for _, s := range states {
		st := s
		go func() {
			defer wg.Done()
			if err := st.Sync(); err != nil {
				firstErr.CompareAndSwap(nil, err)
			}
		}()
	}
	wg.Wait()
	if v := firstErr.Load(); v != nil {
		return v.(error)
	}
	return nil
}

// CatchUpRange implements RangeCatchUper for solo FlatUtreexoProofIndex
// catch-up using the overlapped 2-slot Super-Window 3-Pass engine:
//   - Pass 1(W+1) overlaps concurrently with Pass 2 + Pass 3 + Checkpoint(W).
//   - Pass 2 (fused Tier-0+Tier-1) overlaps concurrently with Pass 3 via the
//     Ascending-Chunk Watermark across 4,096-block buckets.
//   - Final window's ttlBatchWriter.MaterializeAll overlaps concurrently with
//     forest.Flush after LevelDB tip + FlushMainDB become durable.
//   - In pruned mode, bulk catch-up stops before the trailing 288-block
//     prunedUndoBlockWindow and cleanly runs synchronous ConnectBlock for the
//     trailing blocks so real undo records are persisted.
func (idx *FlatUtreexoProofIndex) CatchUpRange(
	chain *blockchain.BlockChain,
	startHeight, endHeight int32,
	commitTip func(hash chainhash.Hash, height int32) error,
	interrupt <-chan struct{},
) error {
	if startHeight > endHeight {
		return nil
	}

	// Genesis block (height 0) is skipped by FlatUtreexoProofIndex; advance tip to 0.
	if startHeight == 0 {
		genHash, err := chain.BlockHashByHeight(0)
		if err != nil {
			return err
		}
		idx.setStoredTip(*genHash, 0)
		if err := commitTip(*genHash, 0); err != nil {
			return err
		}
		startHeight = 1
		if startHeight > endHeight {
			return nil
		}
	}

	// In pruned mode, reserve the trailing 288 blocks for synchronous
	// ConnectBlock so real undo records are written.
	bulkEndHeight := endHeight
	if idx.config.Pruned {
		undoStart := endHeight - (prunedUndoBlockWindow - 1)
		if undoStart < 1 {
			undoStart = 1
		}
		if undoStart <= bulkEndHeight {
			bulkEndHeight = undoStart - 1
		}
	}

	progressLogger := newBlockProgressLogger("Indexed", log)

	if startHeight <= bulkEndHeight {
		if err := idx.catchUpBulkSuperWindows(
			chain, startHeight, bulkEndHeight, commitTip, progressLogger, interrupt,
		); err != nil {
			return err
		}
	}

	// Trailing synchronous ConnectBlock pass for pruned mode's 288-block undo window.
	if bulkEndHeight < endHeight {
		syncStart := bulkEndHeight + 1
		if syncStart < startHeight {
			syncStart = startHeight
		}
		idx.catchUpUndoStartHeight = syncStart
		defer func() { idx.catchUpUndoStartHeight = 0 }()

		var lastHash chainhash.Hash
		var hasLast bool
		for h := syncStart; h <= endHeight; h++ {
			if interruptRequested(interrupt) {
				if hasLast {
					if err := idx.Flush(&lastHash, blockchain.FlushRequired, true); err != nil {
						log.Errorf("Error flushing pruned trailing window on interrupt: %v", err)
					}
				}
				return errInterruptRequested
			}

			blk, err := chain.BlockByHeight(h)
			if err != nil {
				return err
			}
			stxos, err := chain.FetchSpendJournal(blk.Block)
			if err != nil {
				return err
			}
			if err := idx.ConnectBlock(nil, blk.Block, stxos); err != nil {
				return err
			}
			lastHash = *blk.Hash()
			hasLast = true
			if err := commitTip(lastHash, h); err != nil {
				return err
			}
			progressLogger.LogBlockHeight(blk.Block)
		}
		if hasLast {
			if err := idx.Flush(&lastHash, blockchain.FlushRequired, true); err != nil {
				return err
			}
		}
	}

	return nil
}

func (idx *FlatUtreexoProofIndex) catchUpBulkSuperWindows(
	chain *blockchain.BlockChain,
	startHeight, endHeight int32,
	commitTip func(hash chainhash.Hash, height int32) error,
	progressLogger *blockProgressLogger,
	interrupt <-chan struct{},
) error {
	totalBlocks := endHeight - startHeight + 1
	budget := computeBulkBudget(idx.config.MaxMemoryUsage, totalBlocks, idx.maxEpochBlocks)

	blockHashes, err := chain.BlockHashSnapshot(endHeight)
	if err != nil {
		return err
	}

	var ttlWriter *ttlBatchWriter
	if !idx.config.Pruned {
		ttlWriter = newTTLBatchWriter(&idx.ttlState, idx.config.DataDir, budget.ttl)
		defer func() { _ = ttlWriter.Close() }()
	}

	prefetcher := newBlockPrefetcher(
		chain, startHeight, endHeight, true,
		budget.prefetchWorkers, budget.prefetchChunk, budget.prefetchRing,
	)
	defer prefetcher.Stop()

	preWorkers := runtime.GOMAXPROCS(0)
	if preWorkers < 1 {
		preWorkers = 1
	}

	// Background execution slot for Window W while Window W+1 runs Pass 1.
	type runningWindow struct {
		win  *forest.BulkWindow
		done chan struct{}
		err  error
	}
	var prevRun *runningWindow

	waitPrev := func() error {
		if prevRun == nil {
			return nil
		}
		<-prevRun.done
		err := prevRun.err
		prevRun = nil
		return err
	}

	launchWindow := func(
		winID int,
		win *forest.BulkWindow,
		metas []bulkBlkMeta,
		deferred *deferredWinFlatFiles,
		isFinal bool,
		pass1Dur time.Duration,
		winOps int64,
	) *runningWindow {
		rw := &runningWindow{
			win:  win,
			done: make(chan struct{}),
		}
		go func() {
			defer close(rw.done)
			defer func() { _ = win.Close() }()
			tExecStart := time.Now()

			// When overlapped, replay deferred leafdata/undo/TTL files concurrently
			// with win.Execute (Pass 2+3 only touches proof/target/roots/pStats!).
			var defErr error
			var defWg sync.WaitGroup
			if deferred != nil {
				defWg.Add(1)
				go func() {
					defer defWg.Done()
					defErr = deferred.replay(idx, ttlWriter)
				}()
			}

			execErr := win.Execute(func(startBlk, endBlk int, results []forest.BlockResult) error {
				return idx.storePass3Bucket(metas[startBlk:endBlk], results, progressLogger)
			})
			defWg.Wait()
			if execErr != nil {
				if deferred != nil {
					deferred.abort()
				}
				rw.err = execErr
				return
			}
			if defErr != nil {
				rw.err = defErr
				return
			}
			execDur := time.Since(tExecStart)
			tFlushStart := time.Now()

			// Atomic Window Checkpoint:
			// 1. WritePStats + Sync(flat files + TTL spool)
			if !idx.config.Pruned {
				if err := idx.pStats.WritePStats(&idx.proofStatsState); err != nil {
					rw.err = err
					return
				}
				if err := ttlWriter.CheckpointSync(); err != nil {
					rw.err = err
					return
				}
			}
			if err := idx.syncNonTTLFlatFiles(); err != nil {
				rw.err = err
				return
			}

			// 2. Commit LevelDB tip + FlushMainDB (LevelDB now durable at winEndHeight)
			last := &metas[len(metas)-1]
			idx.setStoredTip(last.hash, last.height)
			if err := commitTip(last.hash, last.height); err != nil {
				rw.err = err
				return
			}
			if err := idx.config.FlushMainDB(); err != nil {
				rw.err = err
				return
			}

			// 3. forest.Flush(winEndHash) last, overlapped with ttlWriter.MaterializeAll
			// when this is the final window or the spool reached 2 GiB!
			var matErr error
			var matWg sync.WaitGroup
			if !idx.config.Pruned && (isFinal || ttlWriter.NeedsCompaction()) {
				matWg.Add(1)
				go func() {
					defer matWg.Done()
					matErr = ttlWriter.MaterializeAll()
				}()
			}
			flushErr := idx.flushUtreexoState(&last.hash)
			matWg.Wait()
			if flushErr != nil {
				rw.err = flushErr
				return
			}
			if matErr != nil {
				rw.err = matErr
				return
			}
			idx.lastFlushTime = time.Now()
			log.Debugf("Bulk window %d (%d..%d, %d ops): pass1=%s pass2+3=%s checkpoint+flush=%s",
				winID, metas[0].height, last.height, winOps,
				pass1Dur.Round(time.Millisecond), execDur.Round(time.Millisecond),
				time.Since(tFlushStart).Round(time.Millisecond))
		}()
		return rw
	}

	// Stage 1A goroutine: continuously pulls chunks from blockPrefetcher,
	// runs preprocessBlocksParallel (dedupe + fast txid + LeafHasher +
	// compact leafdata), and feeds bounded 2-slot preCh so Stage 1A overlaps
	// completely with Stage 1B (sess.IngestBatch + flatfile/deferred writes)!
	type preBatchItem struct {
		blocks []bulkPreprocessedBlock
		err    error
	}
	preCh := make(chan preBatchItem, 2)
	stopPre := make(chan struct{})
	var preWg sync.WaitGroup
	preWg.Add(1)
	go func() {
		defer preWg.Done()
		defer close(preCh)
		var rawCarry []blockchain.PrefetchedBlock
		subRaw := make([]blockchain.PrefetchedBlock, 0, bulkIngestBatchBlocks)
		preWorkerState := make([]bulkPreprocessWorker, preWorkers)
		eof := false

		for {
			select {
			case <-stopPre:
				return
			default:
			}
			if interruptRequested(interrupt) {
				return
			}

			for len(subRaw) < bulkIngestBatchBlocks && !eof {
				if len(rawCarry) == 0 {
					chunk, ok, ferr := prefetcher.NextChunk()
					if ferr != nil {
						select {
						case preCh <- preBatchItem{err: ferr}:
						case <-stopPre:
						}
						return
					}
					if !ok {
						eof = true
						break
					}
					rawCarry = chunk
				}
				take := len(rawCarry)
				if rem := bulkIngestBatchBlocks - len(subRaw); take > rem {
					take = rem
				}
				subRaw = append(subRaw, rawCarry[:take]...)
				rawCarry = rawCarry[take:]
			}

			if len(subRaw) == 0 {
				return
			}

			pre, perr := preprocessBlocksParallel(chain, blockHashes, subRaw, idx.config.Pruned, preWorkers, preWorkerState)
			subRaw = subRaw[:0]
			if perr != nil {
				select {
				case preCh <- preBatchItem{err: perr}:
				case <-stopPre:
				}
				return
			}
			select {
			case preCh <- preBatchItem{blocks: pre}:
			case <-stopPre:
				return
			}
			if eof && len(rawCarry) == 0 {
				return
			}
		}
	}()
	defer func() {
		close(stopPre)
		prefetcher.Stop()
		for range preCh {
		}
		preWg.Wait()
	}()

	var preCarry []bulkPreprocessedBlock
	preEOF := false
	interrupted := false
	winSeq := 0
	bulkTmpBase := filepath.Join(utreexoBasePath(idx.config), "bulk_tmp")

	for (!preEOF || len(preCarry) > 0) && !interrupted {
		if interruptRequested(interrupt) {
			interrupted = true
			break
		}

		winSeq++
		tPass1Start := time.Now()
		targetWinOps := budget.windowMaxOps
		if winSeq == 1 {
			targetWinOps = budget.firstWinMaxOps
		}
		winScratch := filepath.Join(bulkTmpBase, fmt.Sprintf("win_%d", winSeq))
		bulkOpts := forest.BulkOptions{
			ScratchDir:        winScratch,
			GenerateProofs:    !idx.config.Pruned,
			GenerateRoots:     true,
			NumStripes:        budget.numStripes,
			BlockBucketSize:   budget.blockBucketSize,
			ExpectedNewLeaves: uint64(targetWinOps / 2),
		}

		directWrite := prevRun == nil
		var sess *forest.BulkSession
		var err error
		if prevRun == nil {
			sess, err = idx.utreexoState.state.BeginBulkWindow(bulkOpts)
		} else {
			sess, err = idx.utreexoState.state.BeginNextBulkWindow(prevRun.win, bulkOpts)
		}
		if err != nil {
			_ = waitPrev()
			return err
		}

		var deferred *deferredWinFlatFiles
		var metas []bulkBlkMeta
		var winOps int64

		abortPass1 := func(cause error) error {
			if deferred != nil {
				deferred.abort()
			}
			_ = sess.Abort()
			_ = waitPrev()
			return cause
		}

		ingestPreSlice := func(pre []bulkPreprocessedBlock) error {
			if len(pre) == 0 {
				return nil
			}
			if !directWrite && deferred == nil {
				var derr error
				deferred, derr = newDeferredWinFlatFiles(winScratch, pre[0].meta.height, idx.config.Pruned)
				if derr != nil {
					return derr
				}
			}

			inputs := make([]forest.BlockInput, len(pre))
			for i := range pre {
				inputs[i] = pre[i].input
				winOps += int64(pre[i].meta.numAdds) + int64(pre[i].meta.numDels)
			}

			addIndexes, err := sess.IngestBatch(inputs)
			if err != nil {
				return err
			}

			if directWrite {
				if err := writeDirectPass1FlatFiles(idx, ttlWriter, pre, addIndexes); err != nil {
					return err
				}
			} else {
				if err := deferred.appendBatch(pre, addIndexes); err != nil {
					return err
				}
			}

			for i := range pre {
				metas = append(metas, pre[i].meta)
			}
			return nil
		}

		for {
			if interruptRequested(interrupt) {
				interrupted = true
				break
			}

			if len(preCarry) == 0 && !preEOF {
				item, ok := <-preCh
				if !ok {
					preEOF = true
				} else if item.err != nil {
					return abortPass1(item.err)
				} else {
					preCarry = item.blocks
				}
			}

			if len(preCarry) > 0 {
				take := len(preCarry)
				if budget.maxWindowBlocks > 0 {
					remWin := budget.maxWindowBlocks - len(metas)
					if remWin <= 0 {
						break
					}
					if take > remWin {
						take = remWin
					}
				}
				batch := preCarry[:take]
				preCarry = preCarry[take:]
				if err := ingestPreSlice(batch); err != nil {
					return abortPass1(err)
				}
			}

			if (preEOF && len(preCarry) == 0) ||
				winOps >= targetWinOps ||
				(budget.maxWindowBlocks > 0 && len(metas) >= budget.maxWindowBlocks) {
				break
			}
		}

		if len(metas) == 0 {
			_ = sess.Abort()
			break
		}

		if deferred != nil {
			if err := deferred.seal(); err != nil {
				return abortPass1(err)
			}
		}

		win, err := sess.SealPass1()
		if err != nil {
			return abortPass1(err)
		}
		pass1Dur := time.Since(tPass1Start)

		// Wait for previous window's Pass 2+3 + Atomic Checkpoint BEFORE
		// launching this window's Execute + deferred flatfile replay!
		if err := waitPrev(); err != nil {
			if deferred != nil {
				deferred.abort()
			}
			_ = win.Abort()
			return err
		}

		isFinal := (preEOF && len(preCarry) == 0) || interrupted
		prevRun = launchWindow(winSeq, win, metas, deferred, isFinal, pass1Dur, winOps)
	}

	// Wait for the final window to finish its Execute + Checkpoint.
	if err := waitPrev(); err != nil {
		return err
	}

	// If interrupted between windows before launching a final window, ensure any
	// remaining TTL spool from the prior committed window is materialized.
	if !idx.config.Pruned && ttlWriter != nil {
		if err := ttlWriter.MaterializeAll(); err != nil {
			return err
		}
	}

	_ = os.RemoveAll(bulkTmpBase)

	if interrupted {
		return errInterruptRequested
	}

	if !idx.config.Pruned {
		if err := idx.updateBlockTTLState(endHeight); err != nil {
			return err
		}
	}

	log.Infof("Bulk catch-up complete: %d leaves, %d roots",
		idx.utreexoState.state.GetNumLeaves(),
		len(idx.utreexoState.state.GetRoots()))
	return nil
}

// -----------------------------------------------------------------------------
// Co-indexed ProofPipeliner implementation (bulkPipeline)
//
// Used when sibling indexers (e.g. CfIndex, TxIndex, UtreexoProofIndex) are
// catching up alongside FlatUtreexoProofIndex. Accumulates blocks fed via
// ConnectBlock into the same BulkSession + ttlBatchWriter + StoreBatchFramed
// engine, flushing whenever pendingOps reaches windowMaxOps, maxEpochBlocks
// is hit, or DrainProofPipeline / StopProofPipeline is called.
// -----------------------------------------------------------------------------

type bulkPipeline struct {
	idx         *FlatUtreexoProofIndex
	budget      bulkBudget
	ttlWriter   *ttlBatchWriter
	blockHashes []chainhash.Hash

	rawBuf       []blockchain.PrefetchedBlock
	hasUnflushed bool

	sess       *forest.BulkSession
	metas      []bulkBlkMeta
	winOps     int64
	winSeq     int
	bulkTmpDir string
}

func newBulkPipeline(idx *FlatUtreexoProofIndex) (*bulkPipeline, error) {
	var bestHeight int32
	var hashes []chainhash.Hash
	if idx.chain != nil {
		bestHeight = idx.chain.BestSnapshot().Height
		if bestHeight >= 0 {
			var err error
			hashes, err = idx.chain.BlockHashSnapshot(bestHeight)
			if err != nil {
				hashes = nil
			}
		}
	}

	budget := computeBulkBudget(idx.config.MaxMemoryUsage, bestHeight, idx.maxEpochBlocks)
	var ttlW *ttlBatchWriter
	if !idx.config.Pruned {
		ttlW = newTTLBatchWriter(&idx.ttlState, idx.config.DataDir, budget.ttl)
	}
	return &bulkPipeline{
		idx:         idx,
		budget:      budget,
		ttlWriter:   ttlW,
		blockHashes: hashes,
		bulkTmpDir:  filepath.Join(utreexoBasePath(idx.config), "bulk_tmp"),
	}, nil
}

func (bp *bulkPipeline) ensureSession() error {
	if bp.sess != nil {
		return nil
	}
	bp.winSeq++
	opts := forest.BulkOptions{
		ScratchDir:        filepath.Join(bp.bulkTmpDir, fmt.Sprintf("pipe_%d", bp.winSeq)),
		GenerateProofs:    !bp.idx.config.Pruned,
		GenerateRoots:     true,
		NumStripes:        bp.budget.numStripes,
		BlockBucketSize:   bp.budget.blockBucketSize,
		ExpectedNewLeaves: uint64(bp.budget.windowMaxOps / 2),
	}
	sess, err := bp.idx.utreexoState.state.BeginBulkWindow(opts)
	if err != nil {
		return err
	}
	bp.sess = sess
	bp.metas = bp.metas[:0]
	bp.winOps = 0
	return nil
}

func (bp *bulkPipeline) ingestBuffered() error {
	if len(bp.rawBuf) == 0 {
		return nil
	}
	if err := bp.ensureSession(); err != nil {
		return err
	}

	workers := runtime.GOMAXPROCS(0)
	if workers < 1 {
		workers = 1
	}
	pre, err := preprocessBlocksParallel(bp.idx.chain, bp.blockHashes, bp.rawBuf, bp.idx.config.Pruned, workers, nil)
	bp.rawBuf = bp.rawBuf[:0]
	if err != nil {
		return err
	}

	inputs := make([]forest.BlockInput, len(pre))
	for i := range pre {
		inputs[i] = pre[i].input
		bp.winOps += int64(pre[i].meta.numAdds) + int64(pre[i].meta.numDels)
	}

	addIndexes, err := bp.sess.IngestBatch(inputs)
	if err != nil {
		return err
	}
	if err := writeDirectPass1FlatFiles(bp.idx, bp.ttlWriter, pre, addIndexes); err != nil {
		return err
	}
	for i := range pre {
		bp.metas = append(bp.metas, pre[i].meta)
	}
	return nil
}

func (bp *bulkPipeline) executeCurrentWindow() error {
	if err := bp.ingestBuffered(); err != nil {
		if bp.sess != nil {
			_ = bp.sess.Abort()
			bp.sess = nil
		}
		return err
	}
	if bp.sess == nil || len(bp.metas) == 0 {
		return nil
	}

	win, err := bp.sess.SealPass1()
	bp.sess = nil
	if err != nil {
		return err
	}
	defer func() { _ = win.Close() }()

	metas := bp.metas
	bp.metas = nil
	bp.winOps = 0

	if err := win.Execute(func(startBlk, endBlk int, results []forest.BlockResult) error {
		return bp.idx.storePass3Bucket(metas[startBlk:endBlk], results, nil)
	}); err != nil {
		return err
	}

	if !bp.idx.config.Pruned {
		if err := bp.idx.pStats.WritePStats(&bp.idx.proofStatsState); err != nil {
			return err
		}
	}

	last := &metas[len(metas)-1]
	bp.idx.setStoredTip(last.hash, last.height)
	return nil
}

func (bp *bulkPipeline) feed(block *btcutil.Block, stxos []blockchain.SpentTxOut) error {
	blockHash := *block.Hash()
	blockCopy := btcutil.NewBlock(block.MsgBlock())
	blockCopy.SetHeight(block.Height())

	bp.rawBuf = append(bp.rawBuf, blockchain.PrefetchedBlock{
		Block:     blockCopy,
		Hash:      blockHash,
		Height:    block.Height(),
		SpentTxos: stxos,
	})
	bp.hasUnflushed = true

	inWindow := len(bp.metas) + len(bp.rawBuf)
	if len(bp.rawBuf) >= bulkIngestBatchBlocks ||
		(bp.budget.maxWindowBlocks > 0 && inWindow >= bp.budget.maxWindowBlocks) {
		if err := bp.ingestBuffered(); err != nil {
			if bp.sess != nil {
				_ = bp.sess.Abort()
				bp.sess = nil
			}
			return err
		}
	}

	if bp.winOps >= bp.budget.windowMaxOps ||
		(bp.budget.maxWindowBlocks > 0 && len(bp.metas) >= bp.budget.maxWindowBlocks) {
		return bp.executeCurrentWindow()
	}
	return nil
}

func (bp *bulkPipeline) drain() error {
	if !bp.hasUnflushed && bp.sess == nil && len(bp.rawBuf) == 0 {
		return nil
	}
	if err := bp.executeCurrentWindow(); err != nil {
		return err
	}
	if !bp.idx.config.Pruned && bp.ttlWriter != nil {
		if err := bp.ttlWriter.CheckpointSync(); err != nil {
			return err
		}
	}
	bp.hasUnflushed = false
	return nil
}

func (bp *bulkPipeline) stop() error {
	err := bp.executeCurrentWindow()
	if !bp.idx.config.Pruned && bp.ttlWriter != nil {
		if err == nil {
			err = bp.ttlWriter.MaterializeAll()
		}
		_ = bp.ttlWriter.Close()
		bp.ttlWriter = nil
	}
	_ = os.RemoveAll(bp.bulkTmpDir)
	if err != nil {
		return err
	}
	if !bp.idx.config.Pruned {
		if _, h, valid := bp.idx.StoredTip(); valid && h > 0 {
			if err := bp.idx.updateBlockTTLState(h); err != nil {
				return err
			}
		}
	}
	return nil
}

// replayForestFastForward fast-forwards an lagging forest state from
// startHeight..tipHeight using BulkSession with GenerateProofs: false,
// GenerateRoots: false (skipping proof generation and intermediate per-block
// hashing). In archival mode when ttlIdx != nil, any TTL spends in the replayed
// range are also idempotently painted via ttlBatchWriter.
func replayForestFastForward(
	us *UtreexoState,
	chain *blockchain.BlockChain,
	ttlIdx *FlatFileState,
	startHeight, tipHeight int32,
) error {
	if startHeight <= 0 {
		startHeight = 1
	}
	if startHeight > tipHeight {
		return nil
	}

	totalBlocks := tipHeight - startHeight + 1
	budget := computeBulkBudget(us.config.MaxMemoryUsage, totalBlocks, 0)

	blockHashes, err := chain.BlockHashSnapshot(tipHeight)
	if err != nil {
		return err
	}

	var ttlWriter *ttlBatchWriter
	if !us.config.Pruned && ttlIdx != nil && ttlIdx.mtx != nil {
		ttlWriter = newTTLBatchWriter(ttlIdx, us.config.DataDir, budget.ttl)
		defer func() { _ = ttlWriter.Close() }()
	}

	prefetcher := newBlockPrefetcher(
		chain, startHeight, tipHeight, true,
		budget.prefetchWorkers, budget.prefetchChunk, budget.prefetchRing,
	)
	defer prefetcher.Stop()

	preWorkers := runtime.GOMAXPROCS(0)
	if preWorkers < 1 {
		preWorkers = 1
	}
	bulkTmpBase := filepath.Join(utreexoBasePath(us.config), "bulk_tmp_recovery")
	defer func() { _ = os.RemoveAll(bulkTmpBase) }()

	var carry []blockchain.PrefetchedBlock
	prefetchEOF := false
	winSeq := 0

	for !prefetchEOF {
		winSeq++
		sess, err := us.state.BeginBulkWindow(forest.BulkOptions{
			ScratchDir:        filepath.Join(bulkTmpBase, fmt.Sprintf("rec_%d", winSeq)),
			GenerateProofs:    false,
			GenerateRoots:     false,
			NumStripes:        budget.numStripes,
			BlockBucketSize:   budget.blockBucketSize,
			ExpectedNewLeaves: uint64(budget.windowMaxOps / 2),
		})
		if err != nil {
			return err
		}

		var winOps int64
		var winEndHash chainhash.Hash
		var hasBlocks bool
		var subRaw []blockchain.PrefetchedBlock

		flushSub := func() error {
			if len(subRaw) == 0 {
				return nil
			}
			pre, err := preprocessBlocksParallel(chain, blockHashes, subRaw, us.config.Pruned, preWorkers, nil)
			subRaw = subRaw[:0]
			if err != nil {
				return err
			}
			inputs := make([]forest.BlockInput, len(pre))
			for i := range pre {
				inputs[i] = pre[i].input
				winOps += int64(pre[i].meta.numAdds) + int64(pre[i].meta.numDels)
			}
			addIndexes, err := sess.IngestBatch(inputs)
			if err != nil {
				return err
			}
			if ttlWriter != nil {
				for i := range pre {
					if len(pre[i].createHeights) > 0 {
						if err := ttlWriter.RecordSpends(pre[i].meta.height, pre[i].createHeights, addIndexes[i]); err != nil {
							return err
						}
					}
				}
			}
			winEndHash = pre[len(pre)-1].meta.hash
			hasBlocks = true
			return nil
		}

		for {
			if len(carry) == 0 && !prefetchEOF {
				chunk, ok, ferr := prefetcher.NextChunk()
				if ferr != nil {
					_ = sess.Abort()
					return ferr
				}
				if !ok {
					prefetchEOF = true
				} else {
					carry = chunk
				}
			}
			if len(carry) > 0 {
				take := len(carry)
				if rem := bulkIngestBatchBlocks - len(subRaw); take > rem {
					take = rem
				}
				subRaw = append(subRaw, carry[:take]...)
				carry = carry[take:]
			}
			if (len(subRaw) >= bulkIngestBatchBlocks || (prefetchEOF && len(carry) == 0)) && len(subRaw) > 0 {
				if err := flushSub(); err != nil {
					_ = sess.Abort()
					return err
				}
			}
			if (prefetchEOF && len(carry) == 0) || winOps >= budget.windowMaxOps {
				break
			}
		}

		if !hasBlocks {
			_ = sess.Abort()
			break
		}

		win, err := sess.SealPass1()
		if err != nil {
			_ = sess.Abort()
			return err
		}
		if err := win.Execute(nil); err != nil {
			_ = win.Close()
			return err
		}
		_ = win.Close()

		if ttlWriter != nil {
			if err := ttlWriter.MaterializeAll(); err != nil {
				return err
			}
		}

		if us.state.FlushNeeded() || (prefetchEOF && len(carry) == 0) {
			log.Infof("Flushing the utreexo state to disk...")
			if err := us.state.Flush(winEndHash); err != nil {
				return err
			}
		}
	}

	return nil
}
