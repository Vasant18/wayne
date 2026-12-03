// Package journal stores a WAYNE run journal in an append-only file.
//
// Each record is one line: a CRC-32 of the JSON, a space, the JSON. Every
// append is fsynced before it returns, so an acknowledged record survives a
// crash or a power cut.
//
// A crash can still leave the last line half written. The checksum catches
// that even when the half that reached the disk happens to end in a
// newline, so Open cuts a bad last line off and carries on. A bad line
// anywhere else cannot come from a crash, so Open refuses the file.
package journal

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"sync"

	"github.com/Vasant18/wayne"
)

// File is a journal on disk. One process at a time may hold it open.
type File struct {
	mu   sync.Mutex
	f    *os.File
	recs []wayne.Record
	err  error // after a failed write the file is suspect; stop appending
}

var _ wayne.Journal = (*File)(nil)

// Open opens or creates the journal at path. It reads what is there,
// cutting off a torn last line, and takes an exclusive lock on the file.
func Open(path string) (*File, error) {
	_, statErr := os.Stat(path)
	created := errors.Is(statErr, os.ErrNotExist)

	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	if err := lock(f); err != nil {
		f.Close()
		return nil, fmt.Errorf("journal %s is in use by another process: %w", path, err)
	}
	if created {
		// A new file's name lives in its directory; sync that too, or a
		// crash can lose the whole file along with records "safely" in it.
		if err := syncDir(filepath.Dir(path)); err != nil {
			f.Close()
			return nil, err
		}
	}
	j := &File{f: f}
	if err := j.load(); err != nil {
		f.Close()
		return nil, fmt.Errorf("journal %s: %w", path, err)
	}
	return j, nil
}

func (j *File) load() error {
	r := bufio.NewReader(j.f)
	var good int64 // bytes of intact records so far
	for n := 1; ; n++ {
		line, err := r.ReadBytes('\n')
		if err == io.EOF {
			if len(line) > 0 {
				return j.cut(good) // torn: the crash came before the newline
			}
			return nil
		}
		if err != nil {
			return err
		}
		rec, perr := parse(line)
		if perr != nil {
			if _, peek := r.Peek(1); peek == io.EOF {
				return j.cut(good) // torn last line that still got its newline
			}
			return fmt.Errorf("line %d is damaged and is not the last line: %w", n, perr)
		}
		j.recs = append(j.recs, rec)
		good += int64(len(line))
	}
}

// cut drops everything after the last intact record, so the next append
// starts on a clean line.
func (j *File) cut(size int64) error {
	if err := j.f.Truncate(size); err != nil {
		return err
	}
	if err := j.f.Sync(); err != nil {
		return err
	}
	_, err := j.f.Seek(size, io.SeekStart)
	return err
}

func parse(line []byte) (wayne.Record, error) {
	var rec wayne.Record
	line = bytes.TrimSuffix(line, []byte("\n"))
	sum, body, ok := bytes.Cut(line, []byte(" "))
	if !ok || len(sum) != 8 {
		return rec, errors.New("no checksum")
	}
	var want uint32
	if _, err := fmt.Sscanf(string(sum), "%08x", &want); err != nil {
		return rec, errors.New("bad checksum field")
	}
	if crc32.ChecksumIEEE(body) != want {
		return rec, errors.New("checksum mismatch")
	}
	return rec, json.Unmarshal(body, &rec)
}

// Append writes rec and fsyncs it. json.Marshal escapes newlines inside
// strings, so a record is always exactly one line.
func (j *File) Append(rec wayne.Record) error {
	body, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	line := fmt.Appendf(nil, "%08x %s\n", crc32.ChecksumIEEE(body), body)

	j.mu.Lock()
	defer j.mu.Unlock()
	if j.err != nil {
		return j.err
	}
	if _, err := j.f.Write(line); err != nil {
		j.err = fmt.Errorf("journal write failed, refusing further appends: %w", err)
		return j.err
	}
	// On macOS, File.Sync is F_FULLFSYNC: through the drive's own cache
	// too. Plain fsync there only reaches the drive.
	if err := j.f.Sync(); err != nil {
		j.err = fmt.Errorf("journal sync failed, refusing further appends: %w", err)
		return j.err
	}
	j.recs = append(j.recs, rec)
	return nil
}

// Records returns every record read at Open and appended since.
func (j *File) Records() ([]wayne.Record, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	return append([]wayne.Record(nil), j.recs...), nil
}

// Close releases the lock and the file.
func (j *File) Close() error { return j.f.Close() }

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
