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
	holder := startLockHolder(t, dir)
	awaitLockHolder(t, holder)
	if _, err := openFixtureService(t, dir); !errors.Is(err, errInstanceHeld) {
		t.Fatalf("the data directory was admitted while another process holds it: %v", err)
	}
	waitErr, stderr := holder.kill()
	if holder.ctx.Err() != nil {
		t.Fatalf("the holder outlived the test deadline: %v\n%s", holder.ctx.Err(), stderr)
	}
	if waitErr == nil {
		t.Fatalf("the holder was not killed\n%s", stderr)
	}
	s, err := openFixtureService(t, dir)
	if err != nil {
		t.Fatalf("the data directory stayed locked after its holder was killed: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
}

// lockHolder is a child process that opened a service on a data directory and
// so holds its instance lock. lines carries what the holder writes to stdout.
type lockHolder struct {
	cmd     *exec.Cmd
	ctx     context.Context
	cancel  context.CancelFunc
	stderr  bytes.Buffer
	lines   chan string
	readErr chan error
}

// startLockHolder starts a child process that opens a service on dir and
// waits to be killed. The child has two minutes; after that it is ended.
func startLockHolder(t *testing.T, dir string) *lockHolder {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	h := &lockHolder{
		cmd:     exec.CommandContext(ctx, os.Args[0], "-test.run", "^TestInstanceLockHelperProcess$", "-test.count=1"),
		ctx:     ctx,
		cancel:  cancel,
		lines:   make(chan string),
		readErr: make(chan error, 1),
	}
	t.Cleanup(cancel)
	h.cmd.Env = append(os.Environ(), instanceLockHelperEnv+"="+dir)
	out, err := h.cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	h.cmd.Stderr = &h.stderr
	if err := h.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = h.kill() })
	go func() {
		in := bufio.NewReader(out)
		for {
			line, err := in.ReadString('\n')
			if err != nil {
				close(h.lines)
				h.readErr <- err
				return
			}
			h.lines <- strings.TrimSpace(line)
		}
	}()
	return h
}

// awaitLockHolder waits until the holder reports its lock. From then on what
// the holder writes is drained, not read.
func awaitLockHolder(t *testing.T, h *lockHolder) {
	t.Helper()
	for {
		select {
		case line, ok := <-h.lines:
			if !ok {
				_, stderr := h.kill()
				t.Fatalf("the holder stopped before reporting its lock: %v\n%s", <-h.readErr, stderr)
			}
			if line == "LOCKED" {
				go func() {
					for range h.lines {
					}
				}()
				return
			}
		case <-h.ctx.Done():
			_, stderr := h.kill()
			t.Fatalf("the holder never reported its lock: %v\n%s", h.ctx.Err(), stderr)
		}
	}
}

// kill ends the holder without any cleanup and waits for it. waitErr is what
// Wait returned; stderr is what the holder wrote there.
func (h *lockHolder) kill() (waitErr error, stderr string) {
	_ = h.cmd.Process.Kill()
	waitErr = h.cmd.Wait()
	return waitErr, h.stderr.String()
}
