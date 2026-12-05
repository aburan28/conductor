package main

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/aburan28/conductor/internal/client"
)

// shortProbes makes the machine probes fast enough to test; every test here restores it.
func shortProbes(t *testing.T) {
	t.Helper()
	saved := machineProbeTimeout
	machineProbeTimeout = 200 * time.Millisecond
	t.Cleanup(func() { machineProbeTimeout = saved })
}

// The wall a bounded probe must stay under, with room for a loaded test machine.
const probeWall = 5 * time.Second

// A Docker daemon that never answers must not hold `conductor up` or doctor forever, and
// the client it left waiting must not outlive the probe.
func TestDockerProbeEndsWhenTheDaemonHangs(t *testing.T) {
	shortProbes(t)
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "pid")
	script := "#!/bin/sh\necho $$ > " + pidFile + "\nexec /bin/sleep 30\n"
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)

	start := time.Now()
	if dockerAvailable() {
		t.Fatal("a daemon that never answered reported as available")
	}
	if elapsed := time.Since(start); elapsed > probeWall {
		t.Fatalf("the probe took %s: the deadline is not in force", elapsed)
	}
	raw, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("the fake docker client never ran: %v", err)
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err := syscall.Kill(pid, 0); err == nil {
		t.Fatalf("the hung docker client (pid %d) outlived the probe", pid)
	}
}

// Doctor prints nothing until every check has returned, so each command it runs to describe
// the machine is bounded, including the one behind the test seam.
func TestDoctorProbeOutputEndsWhenACommandHangs(t *testing.T) {
	shortProbes(t)
	start := time.Now()
	if _, err := realDoctorEnv().output("sh", "-c", "/bin/sleep 30"); err == nil {
		t.Fatal("a command that never answered reported no error")
	}
	if elapsed := time.Since(start); elapsed > probeWall {
		t.Fatalf("the probe took %s: the deadline is not in force", elapsed)
	}
	if out, err := realDoctorEnv().output("sh", "-c", "echo git version 2.43.0"); err != nil || out != "git version 2.43.0" {
		t.Fatalf("a command that answers should still work: out=%q err=%v", out, err)
	}
}

// A control plane that answers /v1/health and then stalls is reported as slow, in seconds,
// rather than holding the report for the client's whole retry ladder.
func TestDoctorReportsAStrugglingControlPlaneAsSlow(t *testing.T) {
	shortProbes(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/health":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"ok","version":"v0.3.0"}`))
		default:
			<-r.Context().Done() // who never comes back
		}
	}))
	t.Cleanup(srv.Close)

	start := time.Now()
	out := collectDoctor(context.Background(), client.Credentials{Endpoint: srv.URL, Token: "token"}, "", fakeDoctorEnv("v0.3.0"))
	if elapsed := time.Since(start); elapsed > probeWall {
		t.Fatalf("doctor took %s on a control plane that answers nothing", elapsed)
	}
	if !out.serverHealthy || !out.Slow || out.Reachable {
		t.Fatalf("healthy=%v slow=%v reachable=%v: want healthy, slow, and not reachable",
			out.serverHealthy, out.Slow, out.Reachable)
	}
	var buf bytes.Buffer
	printDoctor(&buf, out)
	if !strings.Contains(buf.String(), "running, but slow") {
		t.Fatalf("printed report does not say the control plane is slow:\n%s", buf.String())
	}

	// Once it answers again, nothing in the report mentions slowness.
	fast := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/whoami":
			_, _ = w.Write([]byte(`{"principal":{"handle":"ada"},"projects":[]}`))
		default:
			_, _ = w.Write([]byte(`{"status":"ok","version":"v0.3.0"}`))
		}
	}))
	t.Cleanup(fast.Close)
	out = collectDoctor(context.Background(), client.Credentials{Endpoint: fast.URL, Token: "token"}, "", fakeDoctorEnv("v0.3.0"))
	if out.Slow || !out.Reachable || out.Principal != "ada" {
		t.Fatalf("slow=%v reachable=%v principal=%q: want a reachable control plane", out.Slow, out.Reachable, out.Principal)
	}
}
