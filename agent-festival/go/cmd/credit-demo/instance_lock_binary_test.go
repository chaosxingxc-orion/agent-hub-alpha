package main

import (
	"bytes"
	"context"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// Real-binary evidence: the service binary itself, started twice on one data
// directory. The second copy gets a port of its own, so only the lock can stop
// it; it must exit before it serves. After the first copy is killed, a third
// copy starts on the same data directory.
func TestInstanceLockBinaryRefusesASecondInstance(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the service binary")
	}
	bin := buildServiceBinary(t)
	dir := t.TempDir()
	rel := filepath.Join("..", "..", "..", "schema", "examples", "judgment", "valid", "judgment-spec-credit.json")
	spec, err := filepath.Abs(rel)
	if err != nil {
		t.Fatal(err)
	}
	first := startServiceBinary(t, bin, dir, freeLocalAddr(t), spec)
	t.Cleanup(func() { _ = first.stop() })
	waitServing(t, first.addr)
	if _, err := os.Stat(filepath.Join(dir, instanceLockFileName)); err != nil {
		t.Fatalf("lock file while the service runs: %v", err)
	}
	secondAddr := freeLocalAddr(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	second := exec.CommandContext(ctx, bin)
	second.Env = serviceBinaryEnv(dir, secondAddr, spec)
	out, err := second.CombinedOutput()
	if err == nil {
		t.Fatalf("a second instance ran on the held data directory:\n%s", out)
	}
	if !strings.Contains(string(out), errInstanceHeld.Error()) || !strings.Contains(string(out), dir) {
		t.Fatalf("the second instance did not report the held data directory:\n%s", out)
	}
	if serving(secondAddr) {
		t.Fatal("the second instance listened on its port")
	}
	if !serving(first.addr) {
		t.Fatalf("the first instance stopped when the second was refused:\n%s", first.stop())
	}
	_ = first.stop()
	if serving(first.addr) {
		t.Fatal("the first instance still answers after it was stopped")
	}
	third := startServiceBinary(t, bin, dir, secondAddr, spec)
	t.Cleanup(func() { _ = third.stop() })
	waitServing(t, third.addr)
}

// serviceBinary is one running copy of the service binary.
type serviceBinary struct {
	cmd    *exec.Cmd
	addr   string
	stdout bytes.Buffer
	stderr bytes.Buffer
}

// startServiceBinary starts the service on addr and returns before it serves.
func startServiceBinary(t *testing.T, bin, dir, addr, spec string) *serviceBinary {
	t.Helper()
	s := &serviceBinary{cmd: exec.Command(bin), addr: addr}
	s.cmd.Env = serviceBinaryEnv(dir, addr, spec)
	s.cmd.Stdout, s.cmd.Stderr = &s.stdout, &s.stderr
	if err := s.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	return s
}

// stop kills the copy the way a crash would, waits for it and returns its output.
// Calling it twice is harmless.
func (s *serviceBinary) stop() string {
	_ = s.cmd.Process.Kill()
	_ = s.cmd.Wait()
	return s.stdout.String() + s.stderr.String()
}

// serviceBinaryEnv names only what the binary needs to start: the data
// directory, its address and the judgment spec.
func serviceBinaryEnv(dir, addr, spec string) []string {
	return []string{"CREDIT_DATA=" + dir, "CREDIT_ADDR=" + addr, "CREDIT_SPEC=" + spec}
}

// buildServiceBinary builds the service into a temporary file.
func buildServiceBinary(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "credit-demo")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	goTool := filepath.Join(runtime.GOROOT(), "bin", "go")
	out, err := exec.CommandContext(ctx, goTool, "build", "-o", bin, ".").CombinedOutput()
	if err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	return bin
}

// freeLocalAddr returns a local address that was free a moment ago.
func freeLocalAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

// healthClient bounds one health check, so a copy that never answers cannot
// hang the test.
var healthClient = &http.Client{Timeout: 2 * time.Second}

// serving says whether the service answers its health check on addr now.
func serving(addr string) bool {
	resp, err := healthClient.Get("http://" + addr + "/healthz")
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

// waitServing fails the test unless the copy answers its health check in time.
func waitServing(t *testing.T, addr string) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for !serving(addr) {
		if time.Now().After(deadline) {
			t.Fatalf("the service did not answer on %s", addr)
		}
		time.Sleep(50 * time.Millisecond)
	}
}
