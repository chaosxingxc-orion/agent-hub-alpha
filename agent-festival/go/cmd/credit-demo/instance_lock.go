package main

import (
	"errors"
	"fmt"
	"path/filepath"

	"github.com/gofrs/flock"
)

// instanceLockFileName is the lock file that makes a data directory
// single-instance. It lives next to state.json and is not removed while the
// service runs: a removed lock file lets a later process lock a new one.
const instanceLockFileName = "instance.lock"

// errInstanceHeld says another live process already has this data directory open.
var errInstanceHeld = errors.New("data directory already in use")

// instanceLock is the operating system's exclusive lock on one data directory.
//
// The ledger keeps one in-memory writer per file and the startup
// reconciliation writes state, so two processes on one directory can lose
// events and dispatch one o twice. The lock is taken before anything is read
// and is held until Close. The kernel also releases it when the process dies,
// so a crash leaves no stale lock behind. It is advisory: a tool that writes
// the directory without taking it is not stopped.
//
// Until claims per o are deployed this lock is the only enforcement of the
// one-live-instance rule. Afterwards it stays as the fallback where those
// claims are not available.
type instanceLock struct {
	fl *flock.Flock
}

// acquireInstanceLock takes the data directory's lock without waiting.
func acquireInstanceLock(dataDir string) (*instanceLock, error) {
	fl := flock.New(filepath.Join(dataDir, instanceLockFileName))
	locked, err := fl.TryLock()
	if err != nil {
		return nil, fmt.Errorf("instance lock %s: %w", fl.Path(), err)
	}
	if !locked {
		return nil, fmt.Errorf("%w: %s is held by another process", errInstanceHeld, fl.Path())
	}
	return &instanceLock{fl: fl}, nil
}

// Close releases the lock. Calling it twice is harmless.
func (l *instanceLock) Close() error {
	if l == nil || l.fl == nil {
		return nil
	}
	fl := l.fl
	l.fl = nil
	return fl.Unlock()
}
