package collector

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"sync"
)

// TailMissingClosePolls is the number of consecutive polls a followed path
// may be missing (after its old descriptor was drained to EOF) before the
// descriptor is closed, so a deleted file's disk space is released.
const TailMissingClosePolls = 3

const (
	tailChunk           = 32 * 1024
	defaultTailMaxLine  = 2048
	defaultTailMaxBytes = 4 << 20
)

// Tailer follows a growing text file, returning only lines appended after the
// first successful open (or the whole file if it did not exist on the first
// attempt and appeared later; a file that existed but was unreadable, e.g.
// EACCES, is treated like a normal first open once readable: from EOF). It handles rotation (path now points to a
// different inode: the old file is drained first, then the new one is read
// from the start) and truncation (size below the read offset: restart at 0).
//
// Memory is bounded: lines longer than maxLine bytes are truncated (the rest
// of the line is skipped), and at most maxBytes are read per ReadLines call.
//
// Reads are serialised by a mutex so that Close may be called concurrently
// with an in-flight read (shutdown): Close then waits for the read, which is
// bounded by maxBytes and honours its context. After Close, reads return an
// error wrapping os.ErrClosed instead of reopening the file. The callback
// passed to ReadLines must not call back into the Tailer.
type Tailer struct {
	path     string
	maxLine  int
	maxBytes int64

	mu          sync.Mutex // guards every field below
	closed      bool
	f           *os.File
	fi          os.FileInfo
	offset      int64
	initialized bool // opened once, or found missing (then read from 0)
	partial     []byte
	discarding  bool // skipping the tail of an over-long line
	buf         []byte
	missing     int   // consecutive polls with the path missing
	startBack   int64 // first open: start this many bytes before EOF
}

// NewTailer returns a tailer for path. maxLine <= 0 defaults to 2048 bytes,
// maxBytes <= 0 to 4 MiB per call.
func NewTailer(path string, maxLine int, maxBytes int64) *Tailer {
	if maxLine <= 0 {
		maxLine = defaultTailMaxLine
	}
	if maxBytes <= 0 {
		maxBytes = defaultTailMaxBytes
	}
	return &Tailer{path: path, maxLine: maxLine, maxBytes: maxBytes}
}

// SetStartBack makes the first successful open start up to n bytes before the
// end of file instead of at the end (the first, possibly partial, line of
// that window is skipped). It must be called before the first ReadLines.
func (t *Tailer) SetStartBack(n int64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if n > 0 {
		t.startBack = n
	}
}

// ReadLines calls fn for every complete new line (without the trailing
// newline / CR). The slice passed to fn is only valid during the call.
// A missing file is reported as an error wrapping os.ErrNotExist.
func (t *Tailer) ReadLines(ctx context.Context, fn func(line []byte)) error {
	return t.ReadLinesUntil(ctx, func(line []byte) bool { fn(line); return true })
}

// ReadLinesUntil is ReadLines whose callback can stop reading by returning
// false: the read offset then stays right after that line, so the following
// lines are returned by the next call instead of being lost.
func (t *Tailer) ReadLinesUntil(ctx context.Context, fn func(line []byte) bool) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return fmt.Errorf("tail %s: %w", t.path, os.ErrClosed)
	}
	if t.f == nil {
		if err := t.open(); err != nil {
			return err
		}
	}
	budget := t.maxBytes

	// Detect rotation / truncation / deletion by looking at what the path
	// points to now.
	cur, statErr := os.Stat(t.path)
	switch {
	case statErr != nil:
		// Path gone (mid-rotation or deleted): keep draining the old
		// descriptor; once drained and still gone for a while, close it so
		// the deleted file's space is released, and wait for a new file.
		t.missing++
		eof, err := t.read(ctx, fn, &budget)
		if err != nil || !eof {
			return err
		}
		if t.missing >= TailMissingClosePolls {
			t.flushPartial(fn)
			_ = t.f.Close()
			t.f = nil
		}
		return nil
	case !os.SameFile(cur, t.fi):
		t.missing = 0
		eof, err := t.read(ctx, fn, &budget)
		if err != nil || !eof {
			return err // keep draining the old file on the next call
		}
		t.flushPartial(fn)
		_ = t.f.Close()
		t.f = nil
		if err := t.openAt(0); err != nil {
			return err
		}
	case cur.Size() < t.offset:
		t.missing = 0
		t.offset = 0
		t.partial = t.partial[:0]
		t.discarding = false
		t.fi = cur
	default:
		t.missing = 0
	}
	_, err := t.read(ctx, fn, &budget)
	return err
}

// Close releases the open file, if any. It waits for an in-flight read and
// is idempotent; later reads fail with os.ErrClosed.
func (t *Tailer) Close() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.closed = true
	if t.f == nil {
		return nil
	}
	err := t.f.Close()
	t.f = nil
	if err != nil {
		return fmt.Errorf("close %s: %w", t.path, err)
	}
	return nil
}

// open opens the path for the first time or again after it went away. The
// first successful open starts at the end of file, like tail -f, except when
// an earlier attempt found the path missing: a file created after start-up
// holds only new lines and is read from the start. Any other first-open
// failure (EACCES, EIO, ...) leaves the tailer uninitialised, so when the
// file later becomes readable its existing content is not replayed as new.
func (t *Tailer) open() error {
	if t.initialized {
		return t.openAt(0)
	}
	err := t.openAt(-1)
	if err == nil || errors.Is(err, fs.ErrNotExist) {
		t.initialized = true
	}
	return err
}

// openAt opens the path at offset (-1 = end of file).
func (t *Tailer) openAt(offset int64) error {
	f, err := os.Open(t.path)
	if err != nil {
		return fmt.Errorf("tail open %s: %w", t.path, err)
	}
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return fmt.Errorf("tail stat %s: %w", t.path, err)
	}
	discard := false
	if offset < 0 {
		offset = fi.Size()
		if t.startBack > 0 && offset > 0 {
			// Start one byte early in discarding mode: if that byte is a
			// newline the first window line is kept, otherwise the partial
			// first line is skipped.
			offset = max(0, offset-t.startBack-1)
			discard = offset > 0
		}
	}
	t.f, t.fi, t.offset = f, fi, offset
	t.partial = t.partial[:0]
	t.discarding = discard
	t.missing = 0
	return nil
}

// read consumes new bytes from the current descriptor within the budget and
// reports whether EOF was reached.
func (t *Tailer) read(ctx context.Context, fn func([]byte) bool, budget *int64) (bool, error) {
	if t.buf == nil {
		t.buf = make([]byte, tailChunk)
	}
	for *budget > 0 {
		if err := ctx.Err(); err != nil {
			return false, fmt.Errorf("tail %s: %w", t.path, err)
		}
		chunk := t.buf
		if int64(len(chunk)) > *budget {
			chunk = chunk[:*budget]
		}
		n, err := t.f.ReadAt(chunk, t.offset)
		if n > 0 {
			used, stop := t.consume(chunk[:n], fn)
			t.offset += int64(used)
			*budget -= int64(used)
			if stop {
				return false, nil
			}
		}
		if errors.Is(err, io.EOF) {
			return true, nil
		}
		if err != nil {
			return false, fmt.Errorf("tail read %s: %w", t.path, err)
		}
	}
	return false, nil
}

// consume splits b into lines and reports how many bytes were consumed and
// whether fn asked to stop (then the bytes after the stopping line are left
// unconsumed).
func (t *Tailer) consume(b []byte, fn func([]byte) bool) (int, bool) {
	pos := 0
	for pos < len(b) {
		rest := b[pos:]
		i := bytes.IndexByte(rest, '\n')
		seg := rest
		if i >= 0 {
			seg = rest[:i]
		}
		if !t.discarding {
			room := t.maxLine - len(t.partial)
			if len(seg) > room {
				t.partial = append(t.partial, seg[:room]...)
				t.discarding = true
				if !t.emit(fn) {
					return pos + room, true
				}
			} else {
				t.partial = append(t.partial, seg...)
			}
		}
		if i < 0 {
			return len(b), false
		}
		pos += i + 1
		if t.discarding {
			t.discarding = false
			continue
		}
		if !t.emit(fn) {
			return pos, true
		}
	}
	return pos, false
}

// emit passes the pending line to fn (empty lines are skipped) and reports
// whether to continue.
func (t *Tailer) emit(fn func([]byte) bool) bool {
	line := bytes.TrimRight(t.partial, "\r")
	cont := true
	if len(line) > 0 {
		cont = fn(line)
	}
	t.partial = t.partial[:0]
	return cont
}

// flushPartial emits an unterminated last line of a rotated-away file.
func (t *Tailer) flushPartial(fn func([]byte) bool) {
	if !t.discarding && len(t.partial) > 0 {
		t.emit(fn)
	}
	t.partial = t.partial[:0]
	t.discarding = false
}
