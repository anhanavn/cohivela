//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly

package login

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/anhanavn/cohivela/internal/platform/errs"
)

// supported is true where syscall.Flock exists (09 §9.6, Systems).
const supported = true

// Flags of the opens of this file. A symbolic link in the last element is
// refused by the open itself (O_NOFOLLOW), so there is no gap between a check
// and the use. O_NONBLOCK keeps the open of a FIFO from waiting for a writer:
// the file is fstat-ed, and refused when it is not regular, before any read.
const (
	readFlags = os.O_RDONLY | syscall.O_NOFOLLOW | syscall.O_NONBLOCK
	lockFlags = readFlags | os.O_CREATE
	tempFlags = os.O_WRONLY | os.O_CREATE | os.O_EXCL | syscall.O_NOFOLLOW
	dirFlags  = os.O_RDONLY | syscall.O_DIRECTORY | syscall.O_NOFOLLOW
)

func newStore(dir string) *Store {
	return &Store{dir: dir, uid: uint32(os.Getuid()), ownerOf: statOwner, lockTimeout: lockWait}
}

// statOwner reads the owner from a stat result.
func statOwner(info fs.FileInfo) (uint32, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return st.Uid, true
}

func (s *Store) path(name string) string { return filepath.Join(s.dir, name) }

// private reports whether info belongs to the user and has no group or other
// permissions. Access control lists are not looked at (09 §9.10).
func (s *Store) private(info fs.FileInfo) bool {
	uid, ok := s.ownerOf(info)
	return ok && uid == s.uid && info.Mode().Perm()&0o077 == 0
}

// safeFile is the rule of login.json and login.lock: a regular file of at
// most 64 KiB, owned by the user, with no group or other permissions.
func (s *Store) safeFile(info fs.FileInfo) bool {
	return info.Mode().IsRegular() && info.Size() <= maxFileBytes && s.private(info)
}

// cause keeps the errno of a file-system error and drops the *fs.PathError
// around it, which holds the path (09 §9.6: no path is shown).
func cause(err error) error {
	var errno syscall.Errno
	if errors.As(err, &errno) {
		return errno
	}
	return err
}

// isLink reports the answers of the open of a symbolic link with O_NOFOLLOW
// (ELOOP; EMLINK on FreeBSD), and of O_DIRECTORY on something else (ENOTDIR).
func isLink(err error) bool {
	return errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.EMLINK) || errors.Is(err, syscall.ENOTDIR)
}

// openDir opens the directory without following a symbolic link and refuses
// it unless it is a directory owned by the user without group or other
// permissions. A missing directory is ErrNotLoggedIn. Directories above it are
// not checked (09 §9.6). The returned file is the one to sync after a rename.
func (s *Store) openDir(op string) (*os.File, error) {
	d, err := os.OpenFile(s.dir, dirFlags, 0)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, notLoggedIn(op)
	case err != nil && (isLink(err) || errors.Is(err, fs.ErrPermission)):
		return nil, unsafeFile(op)
	case err != nil:
		return nil, unwritable(op, cause(err))
	}
	info, err := d.Stat()
	if err != nil {
		_ = d.Close()
		return nil, unwritable(op, cause(err))
	}
	if !info.IsDir() || !s.private(info) {
		_ = d.Close()
		return nil, unsafeFile(op)
	}
	return d, nil
}

// createDir makes the directory, with any missing parents, 0700, when there is
// nothing at its path, and then opens it like openDir. Whatever is already
// there is judged by openDir and never repaired.
func (s *Store) createDir(op string) (*os.File, error) {
	if _, err := os.Lstat(s.dir); errors.Is(err, fs.ErrNotExist) {
		if err := os.MkdirAll(s.dir, dirMode); err != nil {
			return nil, unwritable(op, cause(err))
		}
	}
	return s.openDir(op)
}

// readFile reads login.json. It never reads a file it has not found safe.
func (s *Store) readFile(op string) (Login, error) {
	f, err := os.OpenFile(s.path(fileName), readFlags, 0)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return Login{}, notLoggedIn(op)
	case err != nil && (isLink(err) || errors.Is(err, fs.ErrPermission)):
		return Login{}, unsafeFile(op)
	case err != nil:
		return Login{}, unwritable(op, cause(err))
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return Login{}, unwritable(op, cause(err))
	}
	if !s.safeFile(info) {
		return Login{}, unsafeFile(op)
	}
	// One byte more than the limit shows a file that grew after the stat.
	data, err := io.ReadAll(io.LimitReader(f, maxFileBytes+1))
	if err != nil {
		return Login{}, unwritable(op, cause(err))
	}
	if len(data) > maxFileBytes {
		return Login{}, unsafeFile(op)
	}
	return decode(op, data)
}

// requireSafeExisting refuses an existing login.json that is not safe, without
// reading it, so a write never replaces what the person must look at first.
func (s *Store) requireSafeExisting(op string) error {
	f, err := os.OpenFile(s.path(fileName), readFlags, 0)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil && (isLink(err) || errors.Is(err, fs.ErrPermission)):
		return unsafeFile(op)
	case err != nil:
		return unwritable(op, cause(err))
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return unwritable(op, cause(err))
	}
	if !s.safeFile(info) {
		return unsafeFile(op)
	}
	return nil
}

// lock takes the exclusive lock of login.lock and returns the function that
// releases it. The file is opened under the rules of login.json, created 0600
// when it is not there, and never removed, so every process locks the same
// file. flock belongs to the open file description: two descriptors of one
// process exclude each other like two processes. Taking it is tried without
// blocking and repeated until it is free, the context ends or lockTimeout has
// passed (GO-CTX-06; no goroutine is started, GO-CONC-01).
func (s *Store) lock(ctx context.Context, op string) (release func(), err error) {
	f, err := os.OpenFile(s.path(lockName), lockFlags, fileMode)
	switch {
	case err != nil && isLink(err):
		return nil, unsafeFile(op)
	case err != nil:
		return nil, unwritable(op, cause(err))
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, unwritable(op, cause(err))
	}
	if !s.safeFile(info) {
		_ = f.Close()
		return nil, unsafeFile(op)
	}
	raw, err := f.SyscallConn()
	if err != nil {
		_ = f.Close()
		return nil, unwritable(op, cause(err))
	}
	waitCtx, cancel := context.WithTimeout(ctx, s.lockTimeout)
	defer cancel()
	for {
		var lockErr error
		if err := raw.Control(func(fd uintptr) {
			lockErr = syscall.Flock(int(fd), syscall.LOCK_EX|syscall.LOCK_NB)
		}); err != nil {
			_ = f.Close()
			return nil, unwritable(op, cause(err))
		}
		switch {
		case lockErr == nil:
			// Closing the descriptor releases the lock, also when the process dies.
			return func() { _ = f.Close() }, nil
		case errors.Is(lockErr, syscall.EINTR):
			continue
		case !errors.Is(lockErr, syscall.EWOULDBLOCK):
			_ = f.Close()
			return nil, unwritable(op, cause(lockErr))
		}
		if s.hooks.contended != nil {
			s.hooks.contended()
		}
		timer := time.NewTimer(lockPollInterval)
		select {
		case <-waitCtx.Done():
			timer.Stop()
			_ = f.Close()
			if ctx.Err() != nil {
				return nil, ctxError(ctx, op)
			}
			return nil, ruleError(errs.Unavailable, op, RuleLoginLocked, nil)
		case <-timer.C:
		}
	}
}

// write replaces login.json with data: a new file in the same directory,
// created exclusively with mode 0600, synced, renamed over the old one, and
// then the directory is synced. A reader sees the old login or the new one,
// never a part, and a failure before the rename leaves the old file as it was.
// The caller holds the lock, so a temp file that is already there is a
// leftover of a crash.
func (s *Store) write(op string, dir *os.File, data []byte) error {
	tmp := s.path(tempName)
	f, err := os.OpenFile(tmp, tempFlags, fileMode)
	if errors.Is(err, fs.ErrExist) {
		if rmErr := os.Remove(tmp); rmErr != nil && !errors.Is(rmErr, fs.ErrNotExist) {
			return unwritable(op, cause(rmErr))
		}
		f, err = os.OpenFile(tmp, tempFlags, fileMode)
	}
	if err != nil {
		return unwritable(op, cause(err))
	}
	abandon := func(err error) error {
		_ = f.Close()
		_ = os.Remove(tmp) // best effort: the old login.json is untouched
		return unwritable(op, cause(err))
	}
	// The umask only removes bits; this makes the mode exactly 0600.
	if err := f.Chmod(fileMode); err != nil {
		return abandon(err)
	}
	if _, err := f.Write(data); err != nil {
		return abandon(err)
	}
	if err := f.Sync(); err != nil {
		return abandon(err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return unwritable(op, cause(err))
	}
	if s.hooks.beforeRename != nil {
		if err := s.hooks.beforeRename(); err != nil {
			_ = os.Remove(tmp)
			return unwritable(op, err)
		}
	}
	if err := os.Rename(tmp, s.path(fileName)); err != nil {
		_ = os.Remove(tmp)
		return unwritable(op, cause(err))
	}
	if err := dir.Sync(); err != nil {
		return unwritable(op, cause(err))
	}
	return nil
}

// Load returns the stored login when it is for key. It takes no lock: a write
// replaces the file in one rename, so Load reads the old login or the new one.
//
// Errors: unauthenticated with RuleNotLoggedIn (ErrNotLoggedIn) when there is
// no login, or it is for another server, issuer or client ID than key names;
// invalid with RuleLoginFileUnsafe or RuleLoginFileMalformed; unavailable
// with RuleLoginFileUnwritable or RuleCanceled.
func (s *Store) Load(ctx context.Context, key Key) (Login, error) {
	const op = "login.Load"
	if err := ctxError(ctx, op); err != nil {
		return Login{}, err
	}
	dir, err := s.openDir(op)
	if err != nil {
		return Login{}, err
	}
	_ = dir.Close() // only checked here: Load writes nothing
	l, err := s.readFile(op)
	if err != nil {
		return Login{}, err
	}
	if !key.matches(l) {
		return Login{}, notLoggedIn(op)
	}
	return l, nil
}

// Save stores l, replacing any login, whoever's it was (one login per
// operating-system user). The directory is created 0700 with any missing
// parents. It holds the lock only to store (09 §9.6, Lock). An existing
// login.json that is not safe is refused, not replaced; a safe one is replaced
// without being read, malformed or not.
//
// Errors: invalid with RuleLoginFileMalformed for an l that cannot be written
// as the document, RuleLoginFileUnsafe; unavailable with RuleLoginLocked,
// RuleLoginFileUnwritable or RuleCanceled.
func (s *Store) Save(ctx context.Context, l Login) error {
	const op = "login.Save"
	if err := ctxError(ctx, op); err != nil {
		return err
	}
	data, err := encode(op, l)
	if err != nil {
		return err
	}
	dir, err := s.createDir(op)
	if err != nil {
		return err
	}
	defer dir.Close()
	release, err := s.lock(ctx, op)
	if err != nil {
		return err
	}
	defer release()
	if err := s.requireSafeExisting(op); err != nil {
		return err
	}
	return s.write(op, dir, data)
}

// Update is the renewal: under the lock it reads login.json again, checks it is
// for key, calls renew with it, and stores the tokens renew returns. The lock
// is held for the whole call, so of several processes that find a login about
// to expire one renews it and the others use what it stored (09 §9.6,
// Renewal). Pass the key of the login the command started with; a login that
// is gone, or is for another server, issuer or client ID, ends as
// RuleNotLoggedIn and renew is not called.
//
// renew returns nil tokens to leave the file as it is (another process has
// renewed it already) and an error to end without writing; Update returns that
// error unchanged. renew may call Load, which takes no lock, but not Save,
// Update or Delete of a Store for this directory: this call holds the lock,
// and they would wait for it until they time out. Update returns the login now
// stored, which is the one renew was given when it returned nil tokens.
//
// Errors: those of Load; unavailable with RuleLoginLocked; and renew's own.
func (s *Store) Update(ctx context.Context, key Key, renew func(ctx context.Context, current Login) (*Tokens, error)) (Login, error) {
	const op = "login.Update"
	if err := ctxError(ctx, op); err != nil {
		return Login{}, err
	}
	dir, err := s.openDir(op)
	if err != nil {
		return Login{}, err
	}
	defer dir.Close()
	release, err := s.lock(ctx, op)
	if err != nil {
		return Login{}, err
	}
	defer release()
	current, err := s.readFile(op)
	if err != nil {
		return Login{}, err
	}
	if !key.matches(current) {
		return Login{}, notLoggedIn(op)
	}
	next, err := renew(ctx, current)
	if err != nil {
		return Login{}, err
	}
	if next == nil {
		return current, nil
	}
	updated := current
	updated.IDToken, updated.RefreshToken = next.IDToken, next.RefreshToken
	data, err := encode(op, updated)
	if err != nil {
		return Login{}, err
	}
	if err := s.write(op, dir, data); err != nil {
		return Login{}, err
	}
	return updated, nil
}

// Delete is logout's removal: under the lock it removes login.json, whatever
// login it holds, and a leftover temp file. An unsafe login.json is removed
// without being read and a malformed one is removed too (09 §9.6, Safe or
// refused); an unsafe directory or lock file is not, the person removes it. A
// missing directory or file is success with Removed false. The lock file is
// never removed.
//
// Errors: invalid with RuleLoginFileUnsafe (the directory or the lock);
// unavailable with RuleLoginLocked, RuleLoginFileUnwritable or RuleCanceled.
func (s *Store) Delete(ctx context.Context) (Deleted, error) {
	const op = "login.Delete"
	if err := ctxError(ctx, op); err != nil {
		return Deleted{}, err
	}
	dir, err := s.openDir(op)
	if errors.Is(err, ErrNotLoggedIn) {
		return Deleted{}, nil
	}
	if err != nil {
		return Deleted{}, err
	}
	defer dir.Close()
	release, err := s.lock(ctx, op)
	if err != nil {
		return Deleted{}, err
	}
	defer release()

	var out Deleted
	switch l, err := s.readFile(op); {
	case err == nil:
		out = Deleted{Removed: true, Login: &l}
	case errors.Is(err, ErrNotLoggedIn):
	case errs.KindOf(err) == errs.Unavailable:
		return Deleted{}, err
	default: // invalid: unsafe or malformed, removed and not read further
		out = Deleted{Removed: true}
	}
	changed := false
	if out.Removed {
		if err := os.Remove(s.path(fileName)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return Deleted{}, unwritable(op, cause(err))
		}
		changed = true
	}
	if err := os.Remove(s.path(tempName)); err == nil {
		changed = true
	} else if !errors.Is(err, fs.ErrNotExist) {
		return Deleted{}, unwritable(op, cause(err))
	}
	if changed {
		if err := dir.Sync(); err != nil {
			return Deleted{}, unwritable(op, cause(err))
		}
	}
	return out, nil
}
