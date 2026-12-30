// Copyright (c) 2026 The utreexo developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package indexers

import (
	"runtime"
	"sync"
	"sync/atomic"

	"github.com/utreexo/utreexod/blockchain"
)

type prefetchRingSlot struct {
	ready  bool
	blocks []blockchain.PrefetchedBlock
	err    error
}

// blockPrefetcher fetches and decodes contiguous chunks of blocks (and
// optional spend journals) in parallel across a bounded worker pool using
// chain.FetchBlockChunk, delivering chunks to a single consumer in strictly
// ascending height order with bounded in-flight memory.
type blockPrefetcher struct {
	chain       *blockchain.BlockChain
	startHeight int32
	endHeight   int32
	needInputs  bool
	chunkBlocks int32
	totalSlots  int64

	nextTask atomic.Int64
	stopped  atomic.Bool

	mu       sync.Mutex
	cond     *sync.Cond
	ring     []prefetchRingSlot
	ringSize int64
	consume  int64

	wg sync.WaitGroup
}

func newBlockPrefetcher(chain *blockchain.BlockChain, startHeight, endHeight int32,
	needInputs bool, workers, chunkBlocks, ringSize int) *blockPrefetcher {

	if workers <= 0 {
		workers = runtime.GOMAXPROCS(0)
		if workers > 6 {
			workers = 6
		}
		if workers < 1 {
			workers = 1
		}
	}
	if chunkBlocks <= 0 {
		chunkBlocks = 32
	}
	if ringSize < workers {
		ringSize = workers
	}
	if ringSize < 4 {
		ringSize = 4
	}

	var totalSlots int64
	if startHeight <= endHeight {
		totalBlocks := int64(endHeight) - int64(startHeight) + 1
		totalSlots = (totalBlocks + int64(chunkBlocks) - 1) / int64(chunkBlocks)
	}
	if int64(workers) > totalSlots && totalSlots > 0 {
		workers = int(totalSlots)
	}

	p := &blockPrefetcher{
		chain:       chain,
		startHeight: startHeight,
		endHeight:   endHeight,
		needInputs:  needInputs,
		chunkBlocks: int32(chunkBlocks),
		totalSlots:  totalSlots,
		ring:        make([]prefetchRingSlot, ringSize),
		ringSize:    int64(ringSize),
	}
	p.cond = sync.NewCond(&p.mu)

	if totalSlots == 0 {
		return p
	}

	p.wg.Add(workers)
	for w := 0; w < workers; w++ {
		go p.worker()
	}
	return p
}

func (p *blockPrefetcher) worker() {
	defer p.wg.Done()
	for {
		if p.stopped.Load() {
			return
		}
		slotIdx := p.nextTask.Add(1) - 1
		if slotIdx >= p.totalSlots {
			return
		}

		// Wait for ring backpressure before reading more blocks into RAM.
		p.mu.Lock()
		for !p.stopped.Load() && slotIdx-p.consume >= p.ringSize {
			p.cond.Wait()
		}
		if p.stopped.Load() {
			p.mu.Unlock()
			return
		}
		p.mu.Unlock()

		lo := p.startHeight + int32(slotIdx)*p.chunkBlocks
		count := p.chunkBlocks
		if rem := p.endHeight - lo + 1; count > rem {
			count = rem
		}

		blocks, err := p.chain.FetchBlockChunk(lo, count, 0, p.needInputs)

		p.mu.Lock()
		if p.stopped.Load() {
			p.mu.Unlock()
			return
		}
		idx := slotIdx % p.ringSize
		p.ring[idx] = prefetchRingSlot{
			ready:  true,
			blocks: blocks,
			err:    err,
		}
		p.cond.Broadcast()
		p.mu.Unlock()

		if err != nil {
			return
		}
	}
}

// NextChunk returns the next ordered chunk of prefetched blocks. Returns
// (nil, false, nil) once all blocks through endHeight have been delivered.
func (p *blockPrefetcher) NextChunk() ([]blockchain.PrefetchedBlock, bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.consume >= p.totalSlots {
		return nil, false, nil
	}
	idx := p.consume % p.ringSize
	for !p.ring[idx].ready && !p.stopped.Load() {
		p.cond.Wait()
	}
	if !p.ring[idx].ready {
		return nil, false, nil
	}

	slot := p.ring[idx]
	p.ring[idx] = prefetchRingSlot{}
	p.consume++
	p.cond.Broadcast()

	if slot.err != nil {
		return nil, false, slot.err
	}
	return slot.blocks, true, nil
}

// Stop cancels any in-flight prefetching and waits for all worker goroutines
// to exit cleanly. Safe to call multiple times.
func (p *blockPrefetcher) Stop() {
	if !p.stopped.Swap(true) {
		p.mu.Lock()
		p.cond.Broadcast()
		p.mu.Unlock()
	}
	p.wg.Wait()
	p.mu.Lock()
	clear(p.ring)
	p.mu.Unlock()
}
