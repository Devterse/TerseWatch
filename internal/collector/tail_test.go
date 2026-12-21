package collector

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func appendFile(t *testing.T, path, s string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(s); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func readAll(t *testing.T, tl *Tailer) []string {
	t.Helper()
	var out []string
	if err := tl.ReadLines(context.Background(), func(b []byte) { out = append(out, string(b)) }); err != nil {
		t.Fatalf("ReadLines: %v", err)
	}
	return out
}

func eq(t *testing.T, got []string, want ...string) {
	t.Helper()
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestTailerOnlyNewLinesAndPartial(t *testing.T) {
	p := filepath.Join(t.TempDir(), "app.log")
	appendFile(t, p, "old line\n")
	tl := NewTailer(p, 0, 0)
	defer tl.Close()
	eq(t, readAll(t, tl))
	appendFile(t, p, "new 1\r\nnew 2\npart")
	eq(t, readAll(t, tl), "new 1", "new 2")
	appendFile(t, p, "ial\n")
	eq(t, readAll(t, tl), "partial")
	eq(t, readAll(t, tl))
}

func TestTailerRotation(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "app.log")
	appendFile(t, p, "")
	tl := NewTailer(p, 0, 0)
	defer tl.Close()
	eq(t, readAll(t, tl))
	appendFile(t, p, "a\nunterminated")
	if err := os.Rename(p, p+".1"); err != nil {
		t.Fatal(err)
	}
	// Path missing mid-rotation: old fd drained, partial kept.
	eq(t, readAll(t, tl), "a")
	appendFile(t, p, "b\n")
	eq(t, readAll(t, tl), "unterminated", "b")
	appendFile(t, p, "c\n")
	eq(t, readAll(t, tl), "c")
}

func TestTailerTruncation(t *testing.T) {
	p := filepath.Join(t.TempDir(), "app.log")
	appendFile(t, p, "")
	tl := NewTailer(p, 0, 0)
	defer tl.Close()
	eq(t, readAll(t, tl))
	appendFile(t, p, "one long line here\n")
	eq(t, readAll(t, tl), "one long line here")
	if err := os.Truncate(p, 0); err != nil {
		t.Fatal(err)
	}
	appendFile(t, p, "x\n")
	eq(t, readAll(t, tl), "x")
}

func TestTailerMaxLineAndBudget(t *testing.T) {
	p := filepath.Join(t.TempDir(), "app.log")
	appendFile(t, p, "")
	tl := NewTailer(p, 5, 8)
	defer tl.Close()
	eq(t, readAll(t, tl))
	appendFile(t, p, "abcdefghij\nxy\n")
	// budget 8 bytes per call
	got := readAll(t, tl)
	got = append(got, readAll(t, tl)...)
	got = append(got, readAll(t, tl)...)
	eq(t, got, "abcde", "xy")
}

func TestTailerMissingThenCreated(t *testing.T) {
	p := filepath.Join(t.TempDir(), "later.log")
	tl := NewTailer(p, 0, 0)
	defer tl.Close()
	err := tl.ReadLines(context.Background(), func([]byte) {})
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("want ErrNotExist, got %v", err)
	}
	appendFile(t, p, "first\n")
	eq(t, readAll(t, tl), "first") // created after start => read from beginning
}

// Regression (A1 R1): a file that exists but is unreadable at the first open
// must not be replayed from byte 0 once it becomes readable; its old lines
// are not new. Only lines appended after it became readable are returned.
func TestTailerUnreadableThenReadableStartsAtEnd(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores file permissions")
	}
	p := filepath.Join(t.TempDir(), "app.log")
	appendFile(t, p, "old 1\nold 2\nold 3\n")
	if err := os.Chmod(p, 0o000); err != nil {
		t.Fatal(err)
	}
	tl := NewTailer(p, 0, 0)
	defer tl.Close()
	err := tl.ReadLines(context.Background(), func([]byte) { t.Error("no line expected while unreadable") })
	if !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("want ErrPermission, got %v", err)
	}
	// Still unreadable on the next poll: same error, still not initialised.
	if err := tl.ReadLines(context.Background(), func([]byte) {}); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("want ErrPermission again, got %v", err)
	}
	if err := os.Chmod(p, 0o600); err != nil {
		t.Fatal(err)
	}
	eq(t, readAll(t, tl)) // old lines are not replayed
	appendFile(t, p, "new\n")
	eq(t, readAll(t, tl), "new")
}

// A file missing at first, then present but unreadable, then readable was
// still created after start-up: it is read from the start.
func TestTailerMissingThenUnreadableThenReadable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores file permissions")
	}
	p := filepath.Join(t.TempDir(), "later.log")
	tl := NewTailer(p, 0, 0)
	defer tl.Close()
	if err := tl.ReadLines(context.Background(), func([]byte) {}); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("want ErrNotExist, got %v", err)
	}
	appendFile(t, p, "first\n")
	if err := os.Chmod(p, 0o000); err != nil {
		t.Fatal(err)
	}
	if err := tl.ReadLines(context.Background(), func([]byte) {}); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("want ErrPermission, got %v", err)
	}
	if err := os.Chmod(p, 0o600); err != nil {
		t.Fatal(err)
	}
	eq(t, readAll(t, tl), "first")
}

func TestTailerContextCancelled(t *testing.T) {
	p := filepath.Join(t.TempDir(), "app.log")
	appendFile(t, p, "")
	tl := NewTailer(p, 0, 0)
	defer tl.Close()
	_ = readAll(t, tl)
	appendFile(t, p, "x\n")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := tl.ReadLines(ctx, func([]byte) {}); !errors.Is(err, context.Canceled) {
		t.Fatalf("want context.Canceled, got %v", err)
	}
}

func TestTailerReadLinesUntilKeepsUnread(t *testing.T) {
	p := filepath.Join(t.TempDir(), "app.log")
	appendFile(t, p, "")
	tl := NewTailer(p, 4, 0)
	defer tl.Close()
	eq(t, readAll(t, tl))
	appendFile(t, p, "a\nb\nlonglongline\nc\nd\n")
	readN := func(n int) []string {
		var out []string
		err := tl.ReadLinesUntil(context.Background(), func(b []byte) bool {
			out = append(out, string(b))
			return len(out) < n
		})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	eq(t, readN(2), "a", "b")
	eq(t, readN(1), "long") // stop on a truncated line: its tail is still skipped
	eq(t, readN(10), "c", "d")
	eq(t, readN(10))
}

func TestTailerClosesDeletedFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "app.log")
	appendFile(t, p, "")
	tl := NewTailer(p, 0, 0)
	defer tl.Close()
	eq(t, readAll(t, tl))
	appendFile(t, p, "last\n")
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	eq(t, readAll(t, tl), "last") // missing poll 1
	for i := 2; i < TailMissingClosePolls; i++ {
		eq(t, readAll(t, tl))
		if tl.f == nil {
			t.Fatalf("closed too early at poll %d", i)
		}
	}
	eq(t, readAll(t, tl)) // missing poll N
	if tl.f != nil {
		t.Fatal("descriptor of a deleted file must be closed after the missing polls")
	}
	if err := tl.ReadLines(context.Background(), func([]byte) {}); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("want ErrNotExist while missing, got %v", err)
	}
	appendFile(t, p, "reborn\n")
	eq(t, readAll(t, tl), "reborn") // recreated file read from the start
}

func TestTailerStartBack(t *testing.T) {
	p := filepath.Join(t.TempDir(), "app.log")
	appendFile(t, p, "first-line\nsecond\nthird\n")
	tl := NewTailer(p, 0, 0)
	tl.SetStartBack(int64(len("second\nthird\n")) + 3) // window starts inside "first-line"
	defer tl.Close()
	eq(t, readAll(t, tl), "second", "third")

	exact := filepath.Join(t.TempDir(), "b.log")
	appendFile(t, exact, "x\nsecond\n")
	tl2 := NewTailer(exact, 0, 0)
	tl2.SetStartBack(int64(len("second\n"))) // window starts right after a newline
	defer tl2.Close()
	eq(t, readAll(t, tl2), "second")

	small := filepath.Join(t.TempDir(), "c.log")
	appendFile(t, small, "only\n")
	tl3 := NewTailer(small, 0, 0)
	tl3.SetStartBack(1 << 20) // larger than the file: from the start
	defer tl3.Close()
	eq(t, readAll(t, tl3), "only")
}

// Regression (verify A/D3): Close racing with an in-flight read must neither
// race nor use a nil *os.File; the read finishes first and later reads fail
// with os.ErrClosed instead of reopening the file.
func TestTailerCloseConcurrentWithRead(t *testing.T) {
	p := filepath.Join(t.TempDir(), "app.log")
	appendFile(t, p, "")
	tl := NewTailer(p, 0, 0)
	eq(t, readAll(t, tl)) // open at EOF
	appendFile(t, p, strings.Repeat("ERROR boom 123\n", 200000))

	started := make(chan struct{})
	readErr := make(chan error, 1)
	go func() {
		var once bool
		readErr <- tl.ReadLines(context.Background(), func([]byte) {
			if !once {
				once = true
				close(started)
			}
		})
	}()
	<-started
	if err := tl.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := <-readErr; err != nil {
		t.Fatalf("in-flight read: %v", err)
	}
	if err := tl.ReadLines(context.Background(), func([]byte) {}); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("read after Close = %v, want os.ErrClosed", err)
	}
	if err := tl.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}
