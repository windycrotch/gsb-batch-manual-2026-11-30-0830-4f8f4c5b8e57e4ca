package main

import (
	"errors"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// ErrPidfileHeld means another live helper already owns the output directory.
// Unlike a stale pidfile this is not something a new instance may clear: the
// existing cast is still serving its own files, and sweeping them (or claiming
// readiness from the same directory) would break the cast the TV is playing.
var ErrPidfileHeld = errors.New("another helper is already serving this output directory")

func processAlive(pid int) bool {
	return syscall.Kill(pid, 0) == nil
}

// AcquirePidfile claims dir's pidfile exclusively for this process. A missing
// or stale (dead owner) pidfile is created and claimed; a pidfile whose owner
// is still alive returns ErrPidfileHeld and leaves the directory untouched.
//
// The exclusive-create (O_EXCL) makes the decision atomic: two helpers
// starting against the same directory cannot both pass the check, because the
// first one to create the file wins and the other fails its create. A stale
// owner is removed only after its death is confirmed, so a live cast's files
// are never swept by a newcomer. The returned release removes the file only if
// it still carries this process's pid — never a successor's.
func AcquirePidfile(path string) (release func(), err error) {
	pid := os.Getpid()
	for attempt := 0; ; attempt++ {
		f, ferr := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if ferr == nil {
			if _, werr := f.WriteString(strconv.Itoa(pid)); werr != nil {
				f.Close()
				os.Remove(path)
				return nil, werr
			}
			f.Close()
			return releasePidfile(path, pid), nil
		}
		if !errors.Is(ferr, os.ErrExist) {
			return nil, ferr
		}

		owner, perr := readPidfileOwner(path)
		if perr != nil {
			// Unreadable (corrupt, permissions): treat as stale rather than
			// live, but do not loop forever on a persistent IO error.
			if attempt > 0 {
				return nil, perr
			}
			owner = 0
		}
		if owner > 0 && processAlive(owner) {
			return nil, ErrPidfileHeld
		}
		// Dead owner or garbage pidfile: clear the stale entry and retry the
		// atomic create. The retry is what serializes two newcomers racing a
		// dead directory — only one wins the O_EXCL create.
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	}
}

func readPidfileOwner(path string) (int, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || pid <= 0 {
		return 0, err
	}
	return pid, nil
}

// releasePidfile removes path only while it still names ownerPid, so an
// instance can never delete a pidfile a successor already replaced.
func releasePidfile(path string, ownerPid int) func() {
	return func() {
		if owner, err := readPidfileOwner(path); err == nil && owner != ownerPid {
			return
		}
		os.Remove(path)
	}
}

// TakeOver is used by the `stop` subcommand: signal the helper owning path,
// wait for it to exit, and remove the pidfile. The serving instance normally
// removes the pidfile itself as part of its own graceful shutdown; that race
// is a success, not a failure — the goal is "no stale pidfile survives".
func TakeOver(path string) error {
	b, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err == nil && pid > 0 && processAlive(pid) {
		syscall.Kill(pid, syscall.SIGTERM)
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) && processAlive(pid) {
			time.Sleep(100 * time.Millisecond)
		}
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}
