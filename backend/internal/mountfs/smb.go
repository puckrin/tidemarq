package mountfs

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/hirochachacha/go-smb2"
)

// SMBConfig holds connection parameters for an SMB/CIFS mount.
type SMBConfig struct {
	Host     string
	Port     int
	Domain   string
	Username string
	Password string
	Share    string // share name, e.g. "backup"
	Root     string // sub-path within the share
}

// SMBFS is a MountFS backed by an SMB share.
//
// A long run can outlive its SMB connection: a NAS that stops answering
// mid-read leaves the session dead, and every later call fails with the same
// transport error. SMBFS therefore reconnects when an operation fails with a
// connection error. Operations that are safe to repeat (Stat, ReadDir, Open,
// Create, MkdirAll, Chtimes) are retried once on the new connection; Remove and
// Rename are not, because the first attempt may have taken effect before the
// connection died. An open file handle belongs to the connection it was opened
// on, so a read that fails mid-file still fails that file.
//
// When the server cannot be reached at all, SMBFS stops redialling for
// downFor after the failed attempts, so the remaining files of a run fail
// quickly rather than each waiting on dial timeouts.
type SMBFS struct {
	root string
	dial func() (*smbConnection, error)

	mu        sync.Mutex
	cur       *smbConnection // nil after a reconnect that failed
	gen       uint64         // bumped on each connection change
	downUntil time.Time
	lastErr   error

	backoff []time.Duration // waits before each redial after the first
	downFor time.Duration
}

// smbConnection is one SMB session with its share mounted.
type smbConnection struct {
	share smbShare
	// close ends the session in an orderly way (umount, then logoff, which
	// also closes the socket).
	close func() error
	// abandon drops a connection that is already dead: it closes the socket
	// without the SMB goodbye, which would only wait on a server that has
	// stopped answering.
	abandon func()
}

// smbShare is the part of *smb2.Share that SMBFS uses. It exists so the
// reconnect logic can be tested without an SMB server.
type smbShare interface {
	Stat(name string) (os.FileInfo, error)
	ReadDir(name string) ([]os.FileInfo, error)
	Open(name string) (io.ReadCloser, error)
	Create(name string) (io.WriteCloser, error)
	MkdirAll(name string, perm os.FileMode) error
	Remove(name string) error
	Rename(oldName, newName string) error
	Chtimes(name string, atime, mtime time.Time) error
}

type smb2Share struct{ s *smb2.Share }

func (a smb2Share) Stat(n string) (os.FileInfo, error)       { return a.s.Stat(n) }
func (a smb2Share) ReadDir(n string) ([]os.FileInfo, error)  { return a.s.ReadDir(n) }
func (a smb2Share) Open(n string) (io.ReadCloser, error)     { return a.s.Open(n) }
func (a smb2Share) Create(n string) (io.WriteCloser, error)  { return a.s.Create(n) }
func (a smb2Share) MkdirAll(n string, p os.FileMode) error   { return a.s.MkdirAll(n, p) }
func (a smb2Share) Remove(n string) error                    { return a.s.Remove(n) }
func (a smb2Share) Rename(o, n string) error                 { return a.s.Rename(o, n) }
func (a smb2Share) Chtimes(n string, at, mt time.Time) error { return a.s.Chtimes(n, at, mt) }

const smbDialTimeout = 30 * time.Second

// NewSMB dials the SMB server, authenticates, and mounts the share.
func NewSMB(cfg SMBConfig) (*SMBFS, error) {
	root := cfg.Root
	if root == "" {
		root = "."
	}
	s := &SMBFS{
		root:    root,
		dial:    func() (*smbConnection, error) { return dialSMB(cfg) },
		backoff: []time.Duration{2 * time.Second, 10 * time.Second},
		downFor: time.Minute,
	}
	c, err := s.dial()
	if err != nil {
		return nil, err
	}
	s.cur = c
	return s, nil
}

func dialSMB(cfg SMBConfig) (*smbConnection, error) {
	port := cfg.Port
	if port == 0 {
		port = 445
	}
	addr := net.JoinHostPort(cfg.Host, fmt.Sprintf("%d", port))

	conn, err := net.DialTimeout("tcp", addr, smbDialTimeout)
	if err != nil {
		return nil, fmt.Errorf("TCP dial %s: %w", addr, err)
	}

	dialer := &smb2.Dialer{
		Initiator: &smb2.NTLMInitiator{
			User:     cfg.Username,
			Password: cfg.Password,
			Domain:   cfg.Domain,
		},
	}
	sess, err := dialer.Dial(conn)
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("SMB negotiate/auth: %w", err)
	}

	share, err := sess.Mount(cfg.Share)
	if err != nil {
		// Logoff closes the underlying conn; no separate conn.Close() needed.
		_ = sess.Logoff()
		return nil, fmt.Errorf("SMB mount share %q: %w", cfg.Share, err)
	}

	return &smbConnection{
		share: smb2Share{share},
		close: func() error {
			_ = share.Umount()
			// Logoff sends the SMB2 LOGOFF request and closes the underlying
			// TCP connection. Calling conn.Close() afterwards would always
			// return "use of closed network connection".
			return sess.Logoff()
		},
		abandon: func() { _ = conn.Close() },
	}, nil
}

// isConnError reports whether err means the SMB connection itself is gone,
// as opposed to an error about the file (not found, access denied, ...).
func isConnError(err error) bool {
	if err == nil {
		return false
	}
	var te *smb2.TransportError
	var ne net.Error
	return errors.As(err, &te) || errors.As(err, &ne) ||
		errors.Is(err, net.ErrClosed) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}

// do runs op on the current connection. If op fails because the connection
// is gone, do reconnects, and when retry is set runs op once more on the new
// connection.
func (s *SMBFS) do(retry bool, op func(smbShare) error) error {
	s.mu.Lock()
	c, gen := s.cur, s.gen
	s.mu.Unlock()
	if c == nil {
		var err error
		if c, gen, err = s.reconnect(gen); err != nil {
			return err
		}
	}
	err := op(c.share)
	if !isConnError(err) {
		return err
	}
	c, _, rerr := s.reconnect(gen)
	if rerr != nil {
		return fmt.Errorf("%w (reconnect failed: %v)", err, rerr)
	}
	if !retry {
		return err
	}
	return op(c.share)
}

// reconnect replaces the connection of generation gen. If another caller has
// already replaced it, the newer connection is returned as is.
func (s *SMBFS) reconnect(gen uint64) (*smbConnection, uint64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.gen != gen && s.cur != nil {
		return s.cur, s.gen, nil
	}
	if s.cur != nil {
		s.cur.abandon()
		s.cur = nil
		s.gen++
	}
	if time.Now().Before(s.downUntil) {
		return nil, s.gen, fmt.Errorf("SMB server unreachable: %w", s.lastErr)
	}
	waits := append([]time.Duration{0}, s.backoff...)
	for _, w := range waits {
		time.Sleep(w)
		c, err := s.dial()
		if err == nil {
			s.cur = c
			s.gen++
			return c, s.gen, nil
		}
		s.lastErr = err
	}
	s.downUntil = time.Now().Add(s.downFor)
	return nil, s.gen, fmt.Errorf("SMB server unreachable: %w", s.lastErr)
}

// winPath joins relPath onto the SMB root, verifies the result is still within
// root, then converts POSIX separators to Windows backslashes as required by
// the SMB client library.
//
// root is always a relative POSIX path within the share (e.g. "backups/logs"
// or "."). path.Join is used internally; strings.ReplaceAll converts the
// result for the SMB wire protocol.
func (s *SMBFS) winPath(relPath string) (string, error) {
	if relPath == "" || relPath == "." {
		if s.root == "." {
			return "", nil
		}
		return strings.ReplaceAll(s.root, "/", `\`), nil
	}

	joined := path.Join(s.root, relPath)

	// Verify the joined path hasn't escaped the root. SMB roots are always
	// relative (within a share), so we use the relative-root confinement check.
	if !smbPathInRoot(joined, s.root) {
		return "", fmt.Errorf("path %q escapes SMB mount root", relPath)
	}

	if joined == "." {
		return "", nil
	}
	return strings.ReplaceAll(joined, "/", `\`), nil
}

// smbPathInRoot reports whether joined is still within root. Both are relative
// POSIX paths (within an SMB share); path.Join has already cleaned them.
//
// Two cases:
//   - root == "." : the share root; joined must not start with "..".
//   - any other  : joined must equal root or start with root+"/".
func smbPathInRoot(joined, root string) bool {
	root = path.Clean(root)
	joined = path.Clean(joined)
	switch root {
	case ".":
		return joined != ".." && !strings.HasPrefix(joined, "../")
	default:
		return joined == root || strings.HasPrefix(joined, root+"/")
	}
}

func (s *SMBFS) Stat(relPath string) (FileInfo, error) {
	p, err := s.winPath(relPath)
	if err != nil {
		return FileInfo{}, err
	}
	var fi os.FileInfo
	if err := s.do(true, func(sh smbShare) (e error) { fi, e = sh.Stat(p); return }); err != nil {
		return FileInfo{}, err
	}
	return FileInfo{
		Name:    fi.Name(),
		Size:    fi.Size(),
		ModTime: fi.ModTime(),
		IsDir:   fi.IsDir(),
		Mode:    fi.Mode(),
	}, nil
}

func (s *SMBFS) ReadDir(relPath string) ([]FileInfo, error) {
	p, err := s.winPath(relPath)
	if err != nil {
		return nil, err
	}
	var entries []os.FileInfo
	if err := s.do(true, func(sh smbShare) (e error) { entries, e = sh.ReadDir(p); return }); err != nil {
		return nil, err
	}
	infos := make([]FileInfo, 0, len(entries))
	for _, fi := range entries {
		infos = append(infos, FileInfo{
			Name:    fi.Name(),
			Size:    fi.Size(),
			ModTime: fi.ModTime(),
			IsDir:   fi.IsDir(),
			Mode:    fi.Mode(),
		})
	}
	return infos, nil
}

func (s *SMBFS) Open(relPath string) (io.ReadCloser, error) {
	p, err := s.winPath(relPath)
	if err != nil {
		return nil, err
	}
	var f io.ReadCloser
	err = s.do(true, func(sh smbShare) (e error) { f, e = sh.Open(p); return })
	return f, err
}

func (s *SMBFS) Create(relPath string) (io.WriteCloser, error) {
	p, err := s.winPath(relPath)
	if err != nil {
		return nil, err
	}
	// Ensure parent directory exists.
	parentDir := path.Dir(strings.ReplaceAll(p, `\`, "/"))
	var f io.WriteCloser
	err = s.do(true, func(sh smbShare) error {
		if parentDir != "" && parentDir != "." {
			if e := sh.MkdirAll(strings.ReplaceAll(parentDir, "/", `\`), 0o755); e != nil {
				return e
			}
		}
		var e error
		f, e = sh.Create(p)
		return e
	})
	return f, err
}

func (s *SMBFS) MkdirAll(relPath string) error {
	p, err := s.winPath(relPath)
	if err != nil {
		return err
	}
	return s.do(true, func(sh smbShare) error { return sh.MkdirAll(p, 0o755) })
}

// Remove is not retried after a connection error: the first attempt may have
// taken effect before the connection died.
func (s *SMBFS) Remove(relPath string) error {
	p, err := s.winPath(relPath)
	if err != nil {
		return err
	}
	return s.do(false, func(sh smbShare) error { return sh.Remove(p) })
}

// Rename is not retried after a connection error, for the same reason as Remove.
func (s *SMBFS) Rename(oldPath, newPath string) error {
	old, err := s.winPath(oldPath)
	if err != nil {
		return err
	}
	nw, err := s.winPath(newPath)
	if err != nil {
		return err
	}
	return s.do(false, func(sh smbShare) error { return sh.Rename(old, nw) })
}

// Chtimes sets the access and modification times of the file at relPath.
func (s *SMBFS) Chtimes(relPath string, mtime time.Time) error {
	p, err := s.winPath(relPath)
	if err != nil {
		return err
	}
	return s.do(true, func(sh smbShare) error { return sh.Chtimes(p, mtime, mtime) })
}

func (s *SMBFS) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cur == nil {
		return nil
	}
	c := s.cur
	s.cur = nil
	s.gen++
	return c.close()
}
