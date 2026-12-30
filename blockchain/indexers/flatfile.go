// Copyright (c) 2021 The utreexo developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package indexers

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

const (
	// flatFileNameSuffix is the suffix for any flat files.  The data
	// that is stored here is prepended to this value to form the
	// full flatfile name
	flatFileNameSuffix = "flat"

	// offsetFileName is the name given to the offsetFile in any given
	// FlatFileState.
	offsetFileName = "offset.dat"

	// dataFileSuffix is the suffix given to the dataFile name.
	dataFileSuffix = ".dat"
)

var (
	// magicBytes are the bytes prepended to any entry in the dataFiles.
	magicBytes = [4]byte{0xaa, 0xff, 0xaa, 0xff}
)

// FlatFileState is the shared state for storing flatfiles.  It is specifically designed
// for the utreexo proofs and stores data as a [key-value] of [height-data].
type FlatFileState struct {
	// The latest height.
	currentHeight int32

	// The latest offset.
	currentOffset int64

	// mtx controls concurrent access to the dataFile and offsetFile.
	mtx *sync.RWMutex

	// dataFile is where the actual data is kept.
	dataFile *os.File

	// offsetFile is where all the offset are kept for the dataFile.
	offsetFile *os.File

	// offsets contain all the byte offset information for the where each of the
	// blocks can be found in the dataFile.  On exit, all the offsets are flushed
	// to the offsetFile.
	//
	// NOTE Since we account for the genesis block in the offsets, to fetch data for
	// height x, you'd do 'offsets[x]' and not 'offsets[x-1]'.
	offsets []int64
}

// recoverOffsetFile recovers the offset file to the latest readable offset.
func (ff *FlatFileState) recoverOffsetFile(fileSize int64) error {
	offsetFileSize := (fileSize / 8) * 8
	return ff.offsetFile.Truncate(offsetFileSize)
}

// recover recovers the flat file state to a readable state by rolling back to the latest
// reable stored data.
func (ff *FlatFileState) recover() error {
	log.Infof("Recovering flatfile as it's not consistent")
	buf := make([]byte, 8)
	for ; ff.currentHeight > 0; ff.currentHeight-- {
		// Read from the dataFile.  This read will grab the magic bytes and the
		// size bytes.
		offset := ff.offsets[ff.currentHeight]

		_, err := ff.dataFile.ReadAt(buf, offset)
		if err == nil && bytes.Equal(buf[:4], magicBytes[:]) {
			// Size of the actual data we want to fetch.
			size := binary.BigEndian.Uint32(buf[4:])

			// Read the data.
			dataBuf := make([]byte, size)
			read, err := ff.dataFile.ReadAt(dataBuf, offset+8)
			if err == nil && uint32(read) == size {
				_, err := ff.FetchData(ff.currentHeight)
				if err == nil {
					// The next write must start immediately after the last
					// readable record.  In particular, do not retain the offset
					// from a corrupt entry that was removed below.
					ff.currentOffset = offset + 8 + int64(size)
					if err := ff.dataFile.Truncate(ff.currentOffset); err != nil {
						return err
					}

					// If we're able to read the data bytes, then return here.
					return nil
				}
			}
		}

		// Truncating when the offset is bigger will append 0s.
		// Only truncate when the offset is less than the data file size.
		dataFileSize, err := ff.dataFile.Seek(0, 2)
		if err != nil {
			return err
		}
		if offset < dataFileSize {
			err = ff.dataFile.Truncate(offset)
			if err != nil {
				return err
			}
		}

		offsetFileSize, err := ff.offsetFile.Seek(0, 2)
		if err != nil {
			return err
		}
		// Each offset is 8 bytes.
		err = ff.offsetFile.Truncate(offsetFileSize - 8)
		if err != nil {
			return err
		}

		// Pop the offset in memory.
		ff.offsets = ff.offsets[:len(ff.offsets)-1]
	}

	// No record survived. Reset the append cursor as well as the file so a
	// subsequent store cannot leave a hole at the beginning of the index.
	ff.currentOffset = 0
	return ff.dataFile.Truncate(0)
}

// Init initializes the FlatFileState.  If resuming, it loads the offsets onto memory.
// If starting new, it creates an offsetFile and a dataFile along with the directories
// those belong in.
func (ff *FlatFileState) Init(path, dataName string) error {
	// Call MkdirAll before doing anything.  This will just do nothing if
	// the directories are already there.
	err := os.MkdirAll(path, 0700)
	if err != nil {
		return err
	}

	offsetPath := filepath.Join(path, offsetFileName)
	ff.offsetFile, err = os.OpenFile(offsetPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}

	dataPath := filepath.Join(path, dataName+dataFileSuffix)
	ff.dataFile, err = os.OpenFile(dataPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}

	// Seek to end to get the number of offsets in the file (# of blocks).
	offsetFileSize, err := ff.offsetFile.Seek(0, 2)
	if err != nil {
		return err
	}

	// Offsets are always 8 bytes each.
	if offsetFileSize%8 != 0 {
		log.Infof("Recovering flatfile offsets as it's not consistent")
		// recover the offsetfile if it's not in 8 byte increments.
		err = ff.recoverOffsetFile(offsetFileSize)
		if err != nil {
			return err
		}
	}

	// If the file size is bigger than 0, we're resuming and will read all
	// existing offsets to ff.offsets.
	if offsetFileSize > 0 {
		// -1 since we have to account for the genesis block of height 0.
		ff.currentHeight = int32(offsetFileSize/8) - 1

		// Seek back to the file start / block "0".
		_, err := ff.offsetFile.Seek(0, 0)
		if err != nil {
			return err
		}
		ff.offsets = make([]int64, offsetFileSize/8)

		// Go through the entire offset file and read&store every offset in memory.
		for i := int32(0); i <= ff.currentHeight; i++ {
			err = binary.Read(ff.offsetFile, binary.BigEndian, &ff.currentOffset)
			if err != nil {
				return err
			}

			ff.offsets[i] = ff.currentOffset
		}

		// Set the currentOffset to the end of the data file.
		ff.currentOffset, err = ff.dataFile.Seek(0, 2)
		if err != nil {
			return err
		}

	} else {
		// We don't save block 0 with utreexo proof index.  Just append
		// 0s since we don't keep it.
		_, err = ff.offsetFile.Write(make([]byte, 8))
		if err != nil {
			return err
		}

		// Do the same with the in-ram slice.
		ff.offsets = make([]int64, 1)
	}

	// Test if we can fetch the last stored data.
	lastData, err := ff.FetchData(ff.currentHeight)
	if err == nil {
		// Trim any orphan trailing bytes written to dataFile before
		// offsetFile was published (e.g., an interrupted batch write).
		// Note: proofStatsState stores raw unframed ProofStats at offset 0
		// without publishing height > 0 offsets, so at currentHeight == 0 we
		// only truncate orphan framed records that start with magicBytes.
		if ff.currentHeight > 0 {
			exactEnd := ff.offsets[ff.currentHeight] + 8 + int64(len(lastData))
			if ff.currentOffset > exactEnd {
				if err := ff.dataFile.Truncate(exactEnd); err != nil {
					return err
				}
				ff.currentOffset = exactEnd
			}
		} else if ff.currentOffset >= 4 {
			var hdr [4]byte
			if n, rerr := ff.dataFile.ReadAt(hdr[:], 0); rerr == nil && n == 4 && bytes.Equal(hdr[:], magicBytes[:]) {
				if err := ff.dataFile.Truncate(0); err != nil {
					return err
				}
				ff.currentOffset = 0
			}
		}
		return nil
	}

	// If we can't fetch the last stored data, recover to the last readable data.
	return ff.recover()
}

// StoreData stores the given byte slice as a new entry in the dataFile.
// Two important things to note:
//
// 1: The height passed in should be of the corresponding Bitcoin block
//
//	height and it is used as a key to later fetch the stored data.
//
// 2: The height and data passed in should be for the next Bitcoin block in
//
//	sequence.  If data for block 50 was stored last, then data for block
//	51 should be passed in.
//
// This function is safe for concurrent access.
func (ff *FlatFileState) StoreData(height int32, data []byte) error {
	ff.mtx.Lock()
	defer ff.mtx.Unlock()

	// We only accept the next block in seqence.
	if height != ff.currentHeight+1 || height <= 0 {
		return fmt.Errorf("Passed in height not the next block in sequence. "+
			"Expected height of %d but got %d", ff.currentHeight+1, height)
	}

	// An 8-byte stack array serves both fixed-size writes, so StoreData
	// keeps no reusable scratch on the struct.
	var buf [8]byte

	// Write the magic and size header, then the data itself, to the data
	// file at adjacent offsets. FetchData reads them back as the same two
	// pieces, and writing the data straight through avoids copying it into
	// a combined buffer.
	copy(buf[:4], magicBytes[:])
	binary.BigEndian.PutUint32(buf[4:8], uint32(len(data)))
	if _, err := ff.dataFile.WriteAt(buf[:], ff.currentOffset); err != nil {
		return err
	}
	if _, err := ff.dataFile.WriteAt(data, ff.currentOffset+8); err != nil {
		return err
	}

	// Publish the offset only after the complete framed record has been
	// written. This avoids publishing a record after a failed data write.
	// Write ordering alone does not guarantee persistence ordering; callers
	// must also sync the files at their durability boundary.
	binary.BigEndian.PutUint64(buf[:], uint64(ff.currentOffset))
	if _, err := ff.offsetFile.WriteAt(buf[:], int64(height)*8); err != nil {
		return err
	}
	ff.offsets = append(ff.offsets, ff.currentOffset)

	// Increment the current offset.  +8 to account for the magic bytes and size.
	ff.currentOffset += int64(len(data)) + 8

	// Finally, increment the currentHeight.
	ff.currentHeight++

	return nil
}

// AppendFramedRecord appends a single FlatFileState framed record
// ([magicBytes(4) | bigEndianLen(4) | payload]) directly to dst.
func AppendFramedRecord(dst []byte, payload []byte) []byte {
	dst = append(dst, magicBytes[:]...)
	dst = binary.BigEndian.AppendUint32(dst, uint32(len(payload)))
	return append(dst, payload...)
}

// StoreBatchFramed writes a contiguous batch of pre-framed records starting at
// startHeight to dataFile, then publishes all offsets in a single offsetFile
// WriteAt call only after every data chunk succeeds.
//
// Each record in framedChunks must be framed via AppendFramedRecord and the sum
// of len(chunk) across framedChunks must equal sum(8 + recordLens[i]).
//
// This function is safe for concurrent access.
func (ff *FlatFileState) StoreBatchFramed(startHeight int32, framedChunks [][]byte,
	recordLens []uint32) error {

	if len(recordLens) == 0 {
		return nil
	}

	ff.mtx.Lock()
	defer ff.mtx.Unlock()

	if startHeight != ff.currentHeight+1 || startHeight <= 0 {
		return fmt.Errorf("Passed in height not the next block in sequence. "+
			"Expected height of %d but got %d", ff.currentHeight+1, startHeight)
	}

	var expectedBytes int64
	for _, rl := range recordLens {
		expectedBytes += int64(rl) + 8
	}
	var actualBytes int64
	for _, chunk := range framedChunks {
		actualBytes += int64(len(chunk))
	}
	if actualBytes != expectedBytes {
		return fmt.Errorf("StoreBatchFramed byte mismatch at height %d: framed=%d, expected=%d",
			startHeight, actualBytes, expectedBytes)
	}

	// Write all framed data chunks sequentially before publishing any offsets.
	writeOff := ff.currentOffset
	for _, chunk := range framedChunks {
		if len(chunk) == 0 {
			continue
		}
		if _, err := ff.dataFile.WriteAt(chunk, writeOff); err != nil {
			return err
		}
		writeOff += int64(len(chunk))
	}

	// Build and publish all offsets in a single WriteAt syscall.
	offsetBuf := make([]byte, len(recordLens)*8)
	curOff := ff.currentOffset
	for i, rl := range recordLens {
		binary.BigEndian.PutUint64(offsetBuf[i*8:(i+1)*8], uint64(curOff))
		curOff += int64(rl) + 8
	}
	if _, err := ff.offsetFile.WriteAt(offsetBuf, int64(startHeight)*8); err != nil {
		return err
	}

	curOff = ff.currentOffset
	for _, rl := range recordLens {
		ff.offsets = append(ff.offsets, curOff)
		curOff += int64(rl) + 8
	}
	ff.currentOffset = curOff
	ff.currentHeight += int32(len(recordLens))
	return nil
}

// OverWrite overwrites the given data at the height and offset.
func (ff *FlatFileState) OverWrite(height, offset int32, data []byte) error {
	ff.mtx.Lock()
	defer ff.mtx.Unlock()
	return ff.overwriteLocked(height, offset, data)
}

// overwriteLocked overwrites the given data at the height and offset. The
// caller must hold ff.mtx. It is separate from OverWrite so a caller writing
// many records in a row can hold the lock once across the batch instead of
// reacquiring it for every record.
func (ff *FlatFileState) overwriteLocked(height, offset int32, data []byte) error {
	// If the height requsted is greater than the best height, return an error.
	if height > ff.currentHeight || height <= 0 {
		return fmt.Errorf("Best height is %v, can't overwrite at height %v",
			ff.currentHeight, height)
	}

	// Grab the offset for where the data is in the dataFile.
	fOffset := ff.offsets[height]
	// Only the first stored record can start at byte zero. Reject a zero
	// offset for later heights so a corrupt lookup cannot overwrite it.
	if fOffset < 0 || (height > 1 && fOffset == 0) {
		return fmt.Errorf("cannot overwrite height %d: invalid record offset %d", height, fOffset)
	}
	// Compute the payload bound directly from in-memory offsets instead of
	// allocating a header buffer and issuing a pread syscall before every write.
	var nextOffset int64
	if height < ff.currentHeight {
		nextOffset = ff.offsets[height+1]
	} else {
		nextOffset = ff.currentOffset
	}
	recordSize := nextOffset - fOffset - 8
	if recordSize < 0 {
		return fmt.Errorf("cannot overwrite height %d: invalid record span [%d, %d)",
			height, fOffset, nextOffset)
	}
	// Keep the entire write inside the payload; an unchecked TTL offset could
	// otherwise overwrite this record's header or the following record.
	if offset < 0 || int64(offset)+int64(len(data)) > recordSize {
		return fmt.Errorf("overwrite outside height %d record: offset %d, size %d, record size %d",
			height, offset, len(data), recordSize)
	}
	writeOffset := fOffset + 8 + int64(offset)

	_, err := ff.dataFile.WriteAt(data, writeOffset)
	return err
}

// FetchData fetches the data stored for the given block height.  Returns
// nil if the requested height is greater than the one it stored.  Also
// returns nil if asked to fetch height 0.
//
// This function is safe for concurrent access.
func (ff *FlatFileState) FetchData(height int32) ([]byte, error) {
	ff.mtx.RLock()
	defer ff.mtx.RUnlock()

	// If the height requsted is greater than the one we have saved,
	// just return nil.
	if height > ff.currentHeight || height <= 0 {
		return nil, nil
	}

	// Grab the offset for where the data is in the dataFile.
	offset := ff.offsets[height]

	// Read from the dataFile.  This read will grab the magic bytes and the
	// size bytes.
	buf := make([]byte, 8)
	_, err := ff.dataFile.ReadAt(buf, offset)
	if err != nil {
		return nil, err
	}

	// Sanity check.  If wrong magic was read, then error out.
	if !bytes.Equal(buf[:4], magicBytes[:]) {
		return nil, fmt.Errorf("Read wrong magic bytes. Expect %x but got %x",
			magicBytes, buf[:4])
	}

	// Size of the actual data we want to fetch.
	size := binary.BigEndian.Uint32(buf[4:])

	// Now do the actual read of the data from the dataFile.
	dataBuf := make([]byte, size)
	_, err = ff.dataFile.ReadAt(dataBuf, offset+8)
	if err != nil {
		return nil, err
	}

	return dataBuf, nil
}

// DisconnectBlock is used during reorganizations and it deletes the last data
// stored to the FlatFileState.  The height given is only used to check that
// the height that is requested to be deleted matches the last data stored.
//
// This function is safe for concurrent access.
func (ff *FlatFileState) DisconnectBlock(height int32) error {
	ff.mtx.Lock()
	defer ff.mtx.Unlock()

	if height != ff.currentHeight {
		return fmt.Errorf("FlatFileState: Lastest block saved is %d but was asked to disconnect height %d",
			ff.currentHeight, height)
	}

	offset := ff.offsets[height]
	buf := make([]byte, 8)

	// Read from the dataFile to get the size of the data.
	_, err := ff.dataFile.ReadAt(buf, offset)
	if err != nil {
		return err
	}

	if !bytes.Equal(buf[:4], magicBytes[:]) {
		return fmt.Errorf("read wrong magic of %x", buf[:4])
	}

	size := int64(binary.BigEndian.Uint32(buf[4:]))

	dataFileSize, err := ff.dataFile.Seek(0, 2)
	if err != nil {
		return err
	}

	err = ff.dataFile.Truncate(dataFileSize - (size + 8))
	if err != nil {
		return err
	}

	offsetFileSize, err := ff.offsetFile.Seek(0, 2)
	if err != nil {
		return err
	}

	// Each offset is 8 bytes.
	err = ff.offsetFile.Truncate(offsetFileSize - 8)
	if err != nil {
		return err
	}

	// Set the currentOffset as the last offset.
	ff.currentOffset = ff.offsets[len(ff.offsets)-1]

	// Pop the offset in memory.
	ff.offsets = ff.offsets[:len(ff.offsets)-1]

	// Go back one height.
	ff.currentHeight--

	return nil
}

// BestHeight returns the current latest height of the flat file state.
func (ff *FlatFileState) BestHeight() int32 {
	return ff.currentHeight
}

// Sync flushes record data before its offset table. Callers must coordinate
// external database commits separately; this is not a multi-file transaction.
func (ff *FlatFileState) Sync() error {
	ff.mtx.Lock()
	defer ff.mtx.Unlock()
	if err := ff.dataFile.Sync(); err != nil {
		return err
	}
	return ff.offsetFile.Sync()
}

// Close closes the underlying data and offset files if open.
func (ff *FlatFileState) Close() error {
	if ff == nil || ff.mtx == nil {
		return nil
	}
	ff.mtx.Lock()
	defer ff.mtx.Unlock()

	var dataErr, offsetErr error
	if ff.dataFile != nil {
		dataErr = ff.dataFile.Close()
		ff.dataFile = nil
	}
	if ff.offsetFile != nil {
		offsetErr = ff.offsetFile.Close()
		ff.offsetFile = nil
	}
	return errors.Join(dataErr, offsetErr)
}

// deleteFileFile removes the flat file state directory and all the contents
// in it.
func deleteFlatFile(path string) error {
	_, err := os.Stat(path)
	if err == nil {
		log.Infof("Deleting the flatfiles at directory %s", path)
	} else {
		log.Infof("No flatfiles to delete")
	}
	return os.RemoveAll(path)
}

// NewFlatFileState returns a new but uninitialized FlatFileState.
func NewFlatFileState() *FlatFileState {
	return &FlatFileState{
		mtx: new(sync.RWMutex),
	}
}
