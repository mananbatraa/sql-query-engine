package storage

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
)

// The write-ahead log is redo-only and physical: a committing transaction
// appends a full after-image of every page it dirtied, then a commit record,
// then fsyncs. Data-file pages are written later (eviction or checkpoint), so
// the policy is no-force; uncommitted pages never reach the data file
// (no-steal), so no undo information is logged.
//
// Record framing:
//
//	u32 payloadLen | u32 crc32c(payload) | payload
//	payload := u8 type | u64 txid | (type==page: u32 pageID | PageSize bytes)
//
// Recovery replays page images of transactions whose commit record is intact
// and stops at the first torn or corrupt record.

const (
	walRecPage   byte = 1
	walRecCommit byte = 2

	walHeaderSize = 8
)

var crcTable = crc32.MakeTable(crc32.Castagnoli)

// WAL appends records to a log file.
type WAL struct {
	f    File
	size int64
	buf  []byte
}

func openWAL(f File) (*WAL, error) {
	sz, err := f.Size()
	if err != nil {
		return nil, err
	}
	return &WAL{f: f, size: sz}, nil
}

// Size is the current length of the log in bytes.
func (w *WAL) Size() int64 { return w.size }

func (w *WAL) appendRecord(typ byte, txid uint64, pid PageID, page []byte) {
	payloadLen := 1 + 8
	if typ == walRecPage {
		payloadLen += 4 + PageSize
	}
	start := len(w.buf)
	w.buf = binary.BigEndian.AppendUint32(w.buf, uint32(payloadLen))
	w.buf = binary.BigEndian.AppendUint32(w.buf, 0) // crc placeholder
	w.buf = append(w.buf, typ)
	w.buf = binary.BigEndian.AppendUint64(w.buf, txid)
	if typ == walRecPage {
		w.buf = binary.BigEndian.AppendUint32(w.buf, uint32(pid))
		w.buf = append(w.buf, page...)
	}
	crc := crc32.Checksum(w.buf[start+walHeaderSize:], crcTable)
	binary.BigEndian.PutUint32(w.buf[start+4:], crc)
}

// flush writes buffered records and fsyncs the log.
func (w *WAL) flush() error {
	if len(w.buf) == 0 {
		return nil
	}
	if _, err := w.f.WriteAt(w.buf, w.size); err != nil {
		return fmt.Errorf("wal write: %w", err)
	}
	if err := w.f.Sync(); err != nil {
		return fmt.Errorf("wal sync: %w", err)
	}
	w.size += int64(len(w.buf))
	w.buf = w.buf[:0]
	return nil
}

// discard drops buffered, unflushed records.
func (w *WAL) discard() { w.buf = w.buf[:0] }

// reset truncates the log after a checkpoint.
func (w *WAL) reset() error {
	if err := w.f.Truncate(0); err != nil {
		return err
	}
	if err := w.f.Sync(); err != nil {
		return err
	}
	w.size = 0
	return nil
}

// RecoveryStats describes what recovery found in the log.
type RecoveryStats struct {
	Records        int   // intact records read
	CommittedTxns  int   // transactions replayed
	PagesReplayed  int   // page images applied
	DiscardedTxns  int   // transactions without a commit record
	TornTailBytes  int64 // bytes after the last intact record
	LogBytesBefore int64
}

// recover replays committed page images from the log into the data file via
// apply, in log order.
func (w *WAL) recover(apply func(pid PageID, page []byte) error) (RecoveryStats, error) {
	st := RecoveryStats{LogBytesBefore: w.size}
	pending := map[uint64][]walPage{}
	var off int64
	hdr := make([]byte, walHeaderSize)
	for off < w.size {
		if _, err := w.f.ReadAt(hdr, off); err != nil {
			break
		}
		n := int64(binary.BigEndian.Uint32(hdr))
		crc := binary.BigEndian.Uint32(hdr[4:])
		if n < 9 || n > 9+4+PageSize || off+walHeaderSize+n > w.size {
			break
		}
		payload := make([]byte, n)
		if _, err := w.f.ReadAt(payload, off+walHeaderSize); err != nil && !errors.Is(err, io.EOF) {
			return st, err
		}
		if crc32.Checksum(payload, crcTable) != crc {
			break
		}
		typ, txid := payload[0], binary.BigEndian.Uint64(payload[1:9])
		switch typ {
		case walRecPage:
			if n != 9+4+PageSize {
				return st, fmt.Errorf("wal: bad page record length %d", n)
			}
			pid := PageID(binary.BigEndian.Uint32(payload[9:13]))
			pending[txid] = append(pending[txid], walPage{pid, payload[13:]})
		case walRecCommit:
			for _, p := range pending[txid] {
				if err := apply(p.id, p.data); err != nil {
					return st, err
				}
				st.PagesReplayed++
			}
			delete(pending, txid)
			st.CommittedTxns++
		default:
			return st, fmt.Errorf("wal: unknown record type %d", typ)
		}
		st.Records++
		off += walHeaderSize + n
	}
	st.DiscardedTxns = len(pending)
	st.TornTailBytes = w.size - off
	return st, nil
}

type walPage struct {
	id   PageID
	data []byte
}
