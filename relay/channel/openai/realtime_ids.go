package openai

import (
	"encoding/binary"
	"errors"
	"os"
)

// The first 1024 digests stay in memory. Longer sessions use one private,
// connection-scoped file for subsequent IDs. Discarding old IDs would let
// a replay charge a completed turn again. Only the upstream reader adds IDs.
const realtimeMemoryIDs = 1024

type realtimeIDs struct {
	first map[[32]byte]struct{}
	spill *realtimeIDFile
}

type realtimeIDFile struct {
	file *os.File
	path string
	// Each bucket holds a one-based file offset. Each record is a digest
	// followed by the previous offset in its bucket. Zero ends the chain.
	heads [8192]uint64
	size  uint64
}

// The boolean reports proven novelty, even if saving that new ID fails.
// Any error is terminal: another frame would require a complete index.
func (ids *realtimeIDs) add(id [32]byte) (bool, error) {
	if _, ok := ids.first[id]; ok {
		return false, nil
	}
	if len(ids.first) < realtimeMemoryIDs {
		if ids.first == nil {
			ids.first = make(map[[32]byte]struct{})
		}
		ids.first[id] = struct{}{}
		return true, nil
	}
	if ids.spill == nil {
		f, err := os.CreateTemp("", "apimeter-realtime-*")
		if err != nil {
			return true, err // no disk IDs exist yet
		}
		ids.spill = &realtimeIDFile{file: f}
		// On Unix, closing the last descriptor (including on process exit)
		// releases the unlinked file. Other platforms may require close first.
		if err := os.Remove(f.Name()); err != nil {
			ids.spill.path = f.Name()
		}
	}
	return ids.spill.add(id)
}

func (s *realtimeIDFile) add(id [32]byte) (bool, error) {
	bucket := int(binary.LittleEndian.Uint16(id[:2])) % len(s.heads)
	var row [40]byte
	for pos := s.heads[bucket]; pos != 0; {
		if _, err := s.file.ReadAt(row[:], int64(pos-1)); err != nil {
			return false, err
		}
		if [32]byte(row[:32]) == id {
			return false, nil
		}
		next := binary.LittleEndian.Uint64(row[32:])
		if next >= pos {
			return false, errors.New("invalid realtime ID chain")
		}
		pos = next
	}
	copy(row[:32], id[:])
	binary.LittleEndian.PutUint64(row[32:], s.heads[bucket])
	if _, err := s.file.WriteAt(row[:], int64(s.size)); err != nil {
		return true, err // the entire bucket was checked
	}
	s.heads[bucket] = s.size + 1
	s.size += uint64(len(row))
	return true, nil
}

func (ids *realtimeIDs) close() error {
	if ids.spill == nil {
		return nil
	}
	err := ids.spill.file.Close()
	if ids.spill.path != "" {
		err = errors.Join(err, os.Remove(ids.spill.path))
	}
	return err
}
