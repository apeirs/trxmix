package main

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/apeirs/trxmix/nym"
)

// The tests below run the real command line in a child process, with this test
// binary also standing in for nym-socks5-client.
func TestMain(m *testing.M) {
	switch os.Getenv("NYMCMD_TEST_AS") {
	case "cli":
		main()
		os.Exit(0)
	case "client":
		fakeClient(os.Args[1], os.Args[2:])
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// fakeClient does what nym-socks5-client does around its port: when it can't
// bind, it logs the error, reports a finished startup anyway and keeps running.
func fakeClient(cmd string, args []string) {
	flags := map[string]string{}
	for i := 0; i+1 < len(args); i += 2 {
		flags[args[i]] = args[i+1]
	}
	cfg := nym.ConfigPath(flags["--id"])
	if cmd == "init" {
		os.MkdirAll(filepath.Dir(cfg), 0o700)
		os.WriteFile(cfg, []byte("bind_address = '127.0.0.1:"+flags["--port"]+"'\n"), 0o600)
		return
	}
	term := make(chan os.Signal, 1)
	signal.Notify(term, syscall.SIGTERM)
	if os.Getenv("NYMCMD_TEST_SLOW") != "" {
		time.Sleep(2 * time.Second)
	}
	b, _ := os.ReadFile(cfg)
	if _, err := net.Listen("tcp", regexp.MustCompile(`127[^']+`).FindString(string(b))); err != nil {
		fmt.Println("ERROR Failed to bind to address:", err)
	}
	fmt.Println("INFO Client startup finished!")
	select {
	case <-term:
		time.Sleep(300 * time.Millisecond) // shutting down takes a moment
	case <-time.After(time.Minute):
	}
}

type nymCLI struct {
	t      *testing.T
	env    []string
	binary string
}

func newNymCLI(t *testing.T) nymCLI {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, "state"))
	c := nymCLI{t: t, env: append(os.Environ(), "NYMCMD_TEST_AS=cli"), binary: filepath.Join(home, "client.sh")}
	script := fmt.Sprintf("#!/bin/sh\nNYMCMD_TEST_AS=client exec '%s' \"$@\"\n", os.Args[0])
	if err := os.WriteFile(c.binary, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.run("stop") })
	return c
}

func (c nymCLI) run(sub string, args ...string) (string, error) {
	if sub != "stop" {
		args = append(args, "--binary", c.binary)
	}
	if sub == "setup" {
		args = append(args, "--provider", "test") // no nym-api lookup
	}
	cmd := exec.Command(os.Args[0], append([]string{"nym", sub}, args...)...)
	cmd.Env = c.env
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func (c nymCLI) ok(sub string, args ...string) {
	c.t.Helper()
	if out, err := c.run(sub, args...); err != nil {
		c.t.Fatalf("nym %s %v: %v\n%s", sub, args, err, out)
	}
}

func (c nymCLI) portTaken(port, sub string, args ...string) {
	c.t.Helper()
	out, err := c.run(sub, args...)
	if err == nil || !strings.Contains(out, "port "+port+" ") || !strings.Contains(out, "--port") {
		c.t.Fatalf("nym %s %v with port %s taken: err = %v, want a failure naming the port and --port\n%s", sub, args, port, err, out)
	}
	if pid := nym.RunningPID(nym.DefaultID); pid != 0 {
		c.t.Fatalf("nym %s left a client running (pid %d)", sub, pid)
	}
}

// hold listens on a free port, like another tool's client.
func hold(t *testing.T) (net.Listener, string) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	return l, strconv.Itoa(l.Addr().(*net.TCPAddr).Port)
}

func TestNymSetupPortTaken(t *testing.T) {
	c := newNymCLI(t)
	other, port := hold(t)
	c.portTaken(port, "setup", "--port", port)
	// Nothing was initialised, so --port alone picks another one.
	free, port2 := hold(t)
	free.Close()
	c.ok("setup", "--port", port2)
	c.ok("stop")
	// --force must not drop the old identity for a port it can't have.
	c.portTaken(port, "setup", "--force", "--port", port)
	if st, err := nym.GetStatus(nym.DefaultID); err != nil || st.SOCKS5 != "127.0.0.1:"+port2 {
		t.Fatalf("old config gone: %+v, %v", st, err)
	}
	other.Close()
	c.ok("setup", "--force", "--port", port)
}

func TestNymStartPortTaken(t *testing.T) {
	c := newNymCLI(t)
	free, port := hold(t)
	free.Close()
	c.ok("setup", "--port", port)
	c.ok("stop")
	time.Sleep(time.Second)
	other, err := net.Listen("tcp", "127.0.0.1:"+port)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	c.portTaken(port, "start")
	c.portTaken(port, "setup") // already initialised: only starts
	other.Close()
	c.ok("start")
}

// The tool's own client on the port is not a conflict.
func TestNymOwnClientRunning(t *testing.T) {
	c := newNymCLI(t)
	free, port := hold(t)
	free.Close()
	c.ok("setup", "--port", port)
	pid := nym.RunningPID(nym.DefaultID)
	c.ok("setup", "--port", port)
	c.ok("start")
	if got := nym.RunningPID(nym.DefaultID); pid == 0 || got != pid {
		t.Fatalf("pid %d, then %d; want the same client", pid, got)
	}
	c.ok("setup", "--force", "--port", port) // stops it and takes the port again
	c.ok("stop")
	c.ok("start") // the stopped client may still be shutting down
	if got := nym.RunningPID(nym.DefaultID); got == 0 || got == pid {
		t.Fatalf("pid %d after a restart, was %d", got, pid)
	}
}

// A client that runs but never got its port (started by an older version) is not
// "already running": calls would go to whatever holds the port.
func TestNymOwnClientWithoutPort(t *testing.T) {
	c := newNymCLI(t)
	free, port := hold(t)
	free.Close()
	c.ok("setup", "--port", port)
	c.ok("stop")
	time.Sleep(time.Second)
	other, err := net.Listen("tcp", "127.0.0.1:"+port)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	log, err := os.Create(nym.LogFile(nym.DefaultID))
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	old := exec.Command(c.binary, "run", "--id", nym.DefaultID)
	old.Stdout = log
	if err := old.Start(); err != nil {
		t.Fatal(err)
	}
	go old.Wait()
	t.Cleanup(func() { old.Process.Kill() })
	pidFile := filepath.Join(nym.StateDir(), nym.DefaultID+".pid")
	if err := os.WriteFile(pidFile, []byte(strconv.Itoa(old.Process.Pid)), 0o600); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Second)
	c.portTaken(port, "setup")
	other.Close()
	c.ok("setup")
}

// The port can also go while the client starts up, which takes a while.
func TestNymPortTakenDuringStartup(t *testing.T) {
	c := newNymCLI(t)
	free, port := hold(t)
	free.Close()
	c.env = append(c.env, "NYMCMD_TEST_SLOW=1")
	go func() {
		time.Sleep(time.Second)
		if l, err := net.Listen("tcp", "127.0.0.1:"+port); err == nil {
			time.Sleep(20 * time.Second)
			l.Close()
		}
	}()
	c.portTaken(port, "setup", "--port", port)
}
