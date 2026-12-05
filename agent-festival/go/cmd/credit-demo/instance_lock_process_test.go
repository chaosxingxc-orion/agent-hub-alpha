package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"
)

// instanceLockHelperEnv marks the child half of TestInstanceLockHeldUntilTheHolderDies.
const instanceLockHelperEnv = "CREDIT_INSTANCE_LOCK_HELPER"

// TestInstanceLockHelperProcess is the child half of
// TestInstanceLockHeldUntilTheHolderDies: it opens a service on the data
// directory named by the environment, reports that it holds the lock, and
// then waits to be killed. It does nothing when run on its own.
func TestInstanceLockHelperProcess(t *testing.T) {
	dir := os.Getenv(instanceLockHelperEnv)
	if dir == "" {
		t.Skip("runs only as the helper of TestInstanceLockHeldUntilTheHolderDies")
	}
	s, err := openFixtureService(t, dir)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Println("LOCKED")
	// A timer keeps the runtime from calling this a deadlock, and the service
	// stays reachable so that nothing collects it and closes its lock.
	time.Sleep(time.Hour)
	runtime.KeepAlive(s)
}

// TestInstanceLockHeldUntilTheHolderDies is the process-level evidence for the
// instance lock. A second process opens the data directory and holds it. This
// process is refused meanwhile, and is admitted as soon as the holder dies
// without running any cleanup.
func TestInstanceLockHeldUntilTheHolderDies(t *testing.T) {
	if os.Getenv(instanceLockHelperEnv) != "" {
		t.Skip("the holder process runs its own test")
	}
	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	child := exec.CommandContext(ctx, os.Args[0], "-test.run", "^TestInstanceLockHelperProcess$", "-test.count=1")
	child.Env = append(os.Environ(), instanceLockHelperEnv+"="+dir)
	out, err := child.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	child.Stderr = &stderr
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	stopChild := func() string {
		_ = child.Process.Kill()
		_ = child.Wait()
		return stderr.String()
	}
	t.Cleanup(func() { stopChild() })
	lines, readErr := make(chan string), make(chan error, 1)
	go func() {
		in := bufio.NewReader(out)
		for {
			line, err := in.ReadString('\n')
			if err != nil {
				close(lines)
				readErr <- err
				return
			}
			lines <- strings.TrimSpace(line)
		}
	}()
	if err := awaitHolder(lines, readErr, ctx); err != nil {
		t.Fatalf("the holder never reported its lock: %v\n%s", err, stopChild())
	}
	go func() {
		for range lines {
		}
	}()
	if _, err := openFixtureService(t, dir); !errors.Is(err, errInstanceHeld) {
		t.Fatalf("the data directory was admitted while another process holds it: %v", err)
	}
	if err := child.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := child.Wait(); ctx.Err() != nil {
		t.Fatalf("the holder outlived the test deadline: %v", err)
	} else if err == nil {
		t.Fatal("the holder was not killed")
	}
	s, err := openFixtureService(t, dir)
	if err != nil {
		t.Fatalf("the data directory stayed locked after its holder was killed: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
}

// awaitHolder reads the holder's output until it reports the lock.
func awaitHolder(lines <-chan string, readErr <-chan error, ctx context.Context) error {
	for {
		select {
		case line, ok := <-lines:
			if !ok {
				return fmt.Errorf("the holder stopped before reporting its lock: %v", <-readErr)
			}
			if line == "LOCKED" {
				return nil
			}
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}
