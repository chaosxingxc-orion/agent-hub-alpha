package main

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// The lock belongs to the open file description, so two instances in one
// process contend for it exactly as two processes do. These tests use that
// to cover the lock without a second process; instance_lock_process_test.go
// and instance_lock_binary_test.go add the process-level evidence.

// openFixtureService opens a service on dir against the repository's example
// judgment spec.
func openFixtureService(t *testing.T, dir string) (*Service, error) {
	t.Helper()
	spec := filepath.Join("..", "..", "..", "schema", "examples", "judgment", "valid", "judgment-spec-credit.json")
	return OpenService(Config{DataDir: dir, SpecPath: spec, Model: "fixture-model"})
}

func TestInstanceLockSecondAcquireIsRefused(t *testing.T) {
	dir := t.TempDir()
	first, err := acquireInstanceLock(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = first.Close() })
	second, err := acquireInstanceLock(dir)
	if !errors.Is(err, errInstanceHeld) || second != nil {
		t.Fatalf("second acquire on one data directory: got %v, %v; want errInstanceHeld, nil", second, err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	third, err := acquireInstanceLock(dir)
	if err != nil {
		t.Fatalf("acquire after Close: %v", err)
	}
	if err := third.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestInstanceLockIsPerDataDirectory(t *testing.T) {
	first, err := acquireInstanceLock(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = first.Close() })
	second, err := acquireInstanceLock(t.TempDir())
	if err != nil {
		t.Fatalf("a second data directory must open while the first is held: %v", err)
	}
	if err := second.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestInstanceLockFileStaysAfterClose(t *testing.T) {
	dir := t.TempDir()
	lock, err := acquireInstanceLock(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	// The lock is the open file description, not the file's presence. The file
	// stays so that no later process can lock a new file under the same name.
	if _, err := os.Stat(filepath.Join(dir, instanceLockFileName)); err != nil {
		t.Fatalf("lock file after Close: %v", err)
	}
}

func TestInstanceLockMissingDirectoryIsNotMistakenForAHeldLock(t *testing.T) {
	_, err := acquireInstanceLock(filepath.Join(t.TempDir(), "missing"))
	if err == nil || errors.Is(err, errInstanceHeld) {
		t.Fatalf("acquire on a missing directory: got %v; want a lock error other than errInstanceHeld", err)
	}
}

func TestOpenServiceRefusesASecondInstanceOnOneDataDirectory(t *testing.T) {
	dir := t.TempDir()
	first, err := openFixtureService(t, dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = first.Close() })
	second, err := openFixtureService(t, dir)
	if !errors.Is(err, errInstanceHeld) || second != nil {
		t.Fatalf("second service on one data directory: got %v, %v; want errInstanceHeld, nil", second, err)
	}
	if !strings.Contains(err.Error(), filepath.Join(dir, instanceLockFileName)) {
		t.Fatalf("the refusal does not name the lock file: %v", err)
	}
	other, err := openFixtureService(t, t.TempDir())
	if err != nil {
		t.Fatalf("another data directory must open: %v", err)
	}
	t.Cleanup(func() { _ = other.Close() })
}

// TestOpenServiceRefusalPrecedesAnyWrite pins the order: the lock is taken
// before anything is loaded or written. The refused start offers another
// judgment spec, which a start that loaded first would have archived.
func TestOpenServiceRefusalPrecedesAnyWrite(t *testing.T) {
	dir := t.TempDir()
	holder, err := openFixtureService(t, dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = holder.Close() })
	before := dataDirEntries(t, dir)
	otherSpec := ar04Spec(t, t.TempDir(), "2.0.0", "RULE-V2")
	refused := Config{DataDir: dir, SpecPath: otherSpec, Model: "fixture-model"}
	if _, err := OpenService(refused); !errors.Is(err, errInstanceHeld) {
		t.Fatalf("the data directory was admitted while it is held: %v", err)
	}
	if after := dataDirEntries(t, dir); !reflect.DeepEqual(before, after) {
		t.Fatalf("a refused start wrote into the data directory:\nbefore %v\nafter  %v", before, after)
	}
}

// dataDirEntries lists every file below dir, by path relative to dir.
func dataDirEntries(t *testing.T, dir string) []string {
	t.Helper()
	var names []string
	walk := func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			names = append(names, filepath.ToSlash(strings.TrimPrefix(p, dir)))
		}
		return nil
	}
	if err := filepath.WalkDir(dir, walk); err != nil {
		t.Fatal(err)
	}
	return names
}

func TestOpenServiceFailedStartReleasesTheDataDirectory(t *testing.T) {
	dir := t.TempDir()
	if s, err := OpenService(Config{DataDir: dir, SpecPath: filepath.Join(dir, "missing.json")}); err == nil || s != nil {
		_ = s.Close()
		t.Fatal("the service opened without a judgment spec")
	}
	s, err := openFixtureService(t, dir)
	if err != nil {
		t.Fatalf("the data directory stayed locked after a failed start: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
}

func TestServiceCloseReleasesTheDataDirectory(t *testing.T) {
	dir := t.TempDir()
	s, err := openFixtureService(t, dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	reopened, err := openFixtureService(t, dir)
	if err != nil {
		t.Fatalf("the data directory stayed locked after Close: %v", err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
}

func TestServiceBuiltWithoutADataDirectoryClosesCleanly(t *testing.T) {
	if err := (&Service{}).Close(); err != nil {
		t.Fatalf("Close on a service without an instance lock: %v", err)
	}
}
