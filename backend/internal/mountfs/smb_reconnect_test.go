package mountfs

import (
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hirochachacha/go-smb2"
)

// fakeServer hands out fakeShares over a shared set of files. Each dial is a
// new connection; drop() kills the current one the way a NAS that stops
// answering does: every later call on it returns a transport error.
type fakeServer struct {
	mu     sync.Mutex
	files  map[string]bool
	down   bool
	dials  int32
	shares []*fakeShare
}

type fakeShare struct {
	srv       *fakeServer
	dead      atomic.Bool
	abandoned atomic.Bool
	renames   atomic.Int32
}

var errTimedOut = &smb2.TransportError{Err: errors.New("read tcp: connection timed out")}

func (s *fakeServer) dial() (*smbConnection, error) {
	atomic.AddInt32(&s.dials, 1)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.down {
		return nil, errors.New("TCP dial: connection refused")
	}
	sh := &fakeShare{srv: s}
	s.shares = append(s.shares, sh)
	return &smbConnection{
		share:   sh,
		close:   func() error { return nil },
		abandon: func() { sh.abandoned.Store(true) },
	}, nil
}

func (s *fakeServer) current() *fakeShare {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.shares[len(s.shares)-1]
}

func (f *fakeShare) Stat(name string) (os.FileInfo, error) {
	if f.dead.Load() {
		return nil, &os.PathError{Op: "stat", Path: name, Err: errTimedOut}
	}
	f.srv.mu.Lock()
	defer f.srv.mu.Unlock()
	if !f.srv.files[name] {
		return nil, &os.PathError{Op: "stat", Path: name, Err: os.ErrNotExist}
	}
	return fakeInfo{name}, nil
}

func (f *fakeShare) Rename(o, n string) error {
	if f.dead.Load() {
		return errTimedOut
	}
	f.renames.Add(1)
	return nil
}

func (f *fakeShare) ReadDir(string) ([]os.FileInfo, error)      { return nil, nil }
func (f *fakeShare) Open(string) (io.ReadCloser, error)         { return nil, errors.New("unused") }
func (f *fakeShare) Create(string) (io.WriteCloser, error)      { return nil, errors.New("unused") }
func (f *fakeShare) MkdirAll(string, os.FileMode) error         { return nil }
func (f *fakeShare) Remove(string) error                        { return nil }
func (f *fakeShare) Chtimes(string, time.Time, time.Time) error { return nil }

type fakeInfo struct{ name string }

func (i fakeInfo) Name() string       { return i.name }
func (i fakeInfo) Size() int64        { return 1 }
func (i fakeInfo) Mode() os.FileMode  { return 0o644 }
func (i fakeInfo) ModTime() time.Time { return time.Time{} }
func (i fakeInfo) IsDir() bool        { return false }
func (i fakeInfo) Sys() any           { return nil }

func newFakeSMB(t *testing.T) (*SMBFS, *fakeServer) {
	t.Helper()
	srv := &fakeServer{files: map[string]bool{"film.mkv": true}}
	s := &SMBFS{root: ".", dial: srv.dial, downFor: time.Minute}
	c, err := srv.dial()
	if err != nil {
		t.Fatal(err)
	}
	s.cur = c
	atomic.StoreInt32(&srv.dials, 0)
	return s, srv
}

// A dropped connection is replaced and the call retried, so the run carries
// on instead of failing every remaining file.
func TestSMB_ReconnectsAfterDroppedConnection(t *testing.T) {
	s, srv := newFakeSMB(t)
	first := srv.current()
	first.dead.Store(true)

	if _, err := s.Stat("film.mkv"); err != nil {
		t.Fatalf("Stat after drop: %v", err)
	}
	if srv.dials != 1 {
		t.Errorf("dials = %d, want 1", srv.dials)
	}
	if !first.abandoned.Load() {
		t.Error("dead connection was not closed")
	}
	if _, err := s.Stat("film.mkv"); err != nil || srv.dials != 1 {
		t.Errorf("next Stat: err=%v dials=%d, want the new connection reused", err, srv.dials)
	}
}

// "Not found" is an answer from a live server, not a dead connection.
func TestSMB_NotFoundDoesNotReconnect(t *testing.T) {
	s, srv := newFakeSMB(t)
	_, err := s.Stat("gone.mkv")
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("err = %v, want ErrNotExist", err)
	}
	if srv.dials != 0 {
		t.Errorf("dials = %d, want 0", srv.dials)
	}
}

// Rename may already have happened when the connection died, so it is not
// repeated; it reconnects so the next call works.
func TestSMB_RenameIsNotRetried(t *testing.T) {
	s, srv := newFakeSMB(t)
	srv.current().dead.Store(true)

	err := s.Rename("film.mkv", ".tidemarq-quarantine/film.mkv")
	if !isConnError(err) {
		t.Fatalf("Rename err = %v, want the connection error", err)
	}
	if n := srv.current().renames.Load(); n != 0 {
		t.Errorf("rename repeated on the new connection %d time(s)", n)
	}
	if _, err := s.Stat("film.mkv"); err != nil || srv.dials != 1 {
		t.Errorf("Stat after Rename: err=%v dials=%d, want the reconnected session", err, srv.dials)
	}
}

// A server that stays down is not redialled for every remaining file: after
// the failed attempts, calls fail at once until downFor has passed.
func TestSMB_UnreachableServerFailsFastThenRecovers(t *testing.T) {
	s, srv := newFakeSMB(t)
	s.backoff = []time.Duration{time.Millisecond}
	s.downFor = 50 * time.Millisecond
	srv.current().dead.Store(true)
	srv.down = true

	_, err := s.Stat("film.mkv")
	if err == nil || !strings.Contains(err.Error(), "unreachable") {
		t.Fatalf("err = %v, want unreachable", err)
	}
	if srv.dials != 2 {
		t.Errorf("dials = %d, want 2 (first try + one backoff)", srv.dials)
	}
	if _, err := s.Stat("film.mkv"); err == nil || srv.dials != 2 {
		t.Errorf("second Stat: err=%v dials=%d, want fail fast without dialling", err, srv.dials)
	}

	srv.mu.Lock()
	srv.down = false
	srv.mu.Unlock()
	time.Sleep(60 * time.Millisecond)
	if _, err := s.Stat("film.mkv"); err != nil {
		t.Fatalf("Stat once the server is back: %v", err)
	}
}

// Parallel calls that all see the dead connection share one reconnect.
func TestSMB_ConcurrentCallsReconnectOnce(t *testing.T) {
	s, srv := newFakeSMB(t)
	srv.current().dead.Store(true)

	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := s.Stat("film.mkv"); err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("Stat: %v", err)
	}
	if srv.dials != 1 {
		t.Errorf("dials = %d, want 1", srv.dials)
	}
}
