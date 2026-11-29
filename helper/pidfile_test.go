package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func TestTakeOverNoFile(t *testing.T) {
	if err := TakeOver(filepath.Join(t.TempDir(), "helper.pid")); err != nil {
		t.Fatal(err)
	}
}

func TestTakeOverStalePid(t *testing.T) {
	p := filepath.Join(t.TempDir(), "helper.pid")
	os.WriteFile(p, []byte("999999"), 0o644) // beyond macOS pid range
	if err := TakeOver(p); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(p); !os.IsNotExist(err) {
		t.Fatal("stale pidfile not removed")
	}
}

func TestTakeOverLiveProcess(t *testing.T) {
	cmd := exec.Command("/bin/sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Process.Kill()
	p := filepath.Join(t.TempDir(), "helper.pid")
	os.WriteFile(p, []byte(strconv.Itoa(cmd.Process.Pid)), 0o644)
	if err := TakeOver(p); err != nil {
		t.Fatal(err)
	}
	// SIGTERM should have landed
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case <-done:
	case <-time.After(4 * time.Second):
		t.Fatal("predecessor still alive after TakeOver")
	}
}

// A fresh directory is claimable and the returned release removes the file.
func TestAcquirePidfileFresh(t *testing.T) {
	p := filepath.Join(t.TempDir(), "helper.pid")
	release, err := AcquirePidfile(p)
	if err != nil {
		t.Fatalf("AcquirePidfile: %v", err)
	}
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("pidfile not written: %v", err)
	}
	if pid, _ := strconv.Atoi(string(b)); pid != os.Getpid() {
		t.Fatalf("pidfile = %q, want this process %d", b, os.Getpid())
	}
	release()
	if _, err := os.Stat(p); !os.IsNotExist(err) {
		t.Fatal("release did not remove the pidfile")
	}
}

// A pidfile owned by a live process must be refused: the newcomer may neither
// serve the same directory nor sweep its files.
func TestAcquirePidfileRefusesLiveOwner(t *testing.T) {
	cmd := exec.Command("/bin/sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Process.Kill()
	dir := t.TempDir()
	p := filepath.Join(dir, "helper.pid")
	os.WriteFile(p, []byte(strconv.Itoa(cmd.Process.Pid)), 0o644)
	// A cast artifact belonging to the live owner.
	os.WriteFile(filepath.Join(dir, "seg_0000.m4s"), []byte("owned"), 0o644)

	_, err := AcquirePidfile(p)
	if !errors.Is(err, ErrPidfileHeld) {
		t.Fatalf("got %v, want ErrPidfileHeld", err)
	}
	if b, rerr := os.ReadFile(p); rerr != nil || string(b) != strconv.Itoa(cmd.Process.Pid) {
		t.Fatal("the live owner's pidfile must be left untouched")
	}
	if _, err := os.Stat(filepath.Join(dir, "seg_0000.m4s")); err != nil {
		t.Fatal("the live owner's cast files must be left untouched")
	}
}

// Two processes racing to claim an empty directory: exactly one wins.
func TestAcquirePidfileSerializesRacers(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "helper.pid")
	release, err := AcquirePidfile(p)
	if err != nil {
		t.Fatalf("first AcquirePidfile: %v", err)
	}
	if _, err := AcquirePidfile(p); !errors.Is(err, ErrPidfileHeld) {
		t.Fatalf("second AcquirePidfile while first holds it: got %v, want ErrPidfileHeld", err)
	}
	release()
	// Once released the directory is claimable again.
	release2, err := AcquirePidfile(p)
	if err != nil {
		t.Fatalf("re-acquire after release: %v", err)
	}
	release2()
}

// A pidfile whose owner is dead is reaped and claimed, not refused.
func TestAcquirePidfileReapsDeadOwner(t *testing.T) {
	cmd := exec.Command("/bin/sleep", "1")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	p := filepath.Join(dir, "helper.pid")
	os.WriteFile(p, []byte(strconv.Itoa(cmd.Process.Pid)), 0o644)
	cmd.Wait() // owner now dead

	release, err := AcquirePidfile(p)
	if err != nil {
		t.Fatalf("dead owner should be reaped, got %v", err)
	}
	if b, _ := os.ReadFile(p); string(b) != strconv.Itoa(os.Getpid()) {
		t.Fatalf("pidfile not replaced with this process: %q", b)
	}
	release()
}

// A corrupt pidfile is treated as stale and reclaimed.
func TestAcquirePidfileReclaimsGarbage(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "helper.pid")
	os.WriteFile(p, []byte("not-a-pid"), 0o644)
	release, err := AcquirePidfile(p)
	if err != nil {
		t.Fatalf("garbage pidfile should be reclaimed, got %v", err)
	}
	release()
}

// release must not delete a pidfile a successor already replaced.
func TestReleasePidfileKeepsSuccessor(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "helper.pid")
	release, err := AcquirePidfile(p)
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(p, []byte("424242"), 0o644) // successor took over
	release()
	if b, rerr := os.ReadFile(p); rerr != nil || string(b) != "424242" {
		t.Fatalf("release removed a successor's pidfile: %q %v", b, rerr)
	}
}
