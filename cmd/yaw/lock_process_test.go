package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// The parent controls two barriers through stdin. A scan stops at the first
// inventory request (inside the lock), or before scheduling a retry (outside it).
func TestScanProcessHelper(t *testing.T) {
	state := os.Getenv("YAW_TEST_LOCK_DIR")
	if state == "" {
		return
	}
	once := os.Getenv("YAW_TEST_MODE") == "once"
	ctx, cancel := context.WithCancel(t.Context())
	input := bufio.NewScanner(os.Stdin)
	wait := func(event string) {
		fmt.Println(event)
		if !input.Scan() || input.Text() != "resume" {
			os.Exit(3)
		}
	}
	app, _ := apiTestUpdater(t, func(w http.ResponseWriter, req *http.Request) {
		switch req.Method + " " + strings.TrimPrefix(req.URL.Path, "/v1.56") {
		case "HEAD /_ping":
			w.Header().Set("API-Version", "1.56")
		case "GET /containers/yaw/json":
			writeEngineJSON(t, w, updaterService("yaw"))
		case "GET /info":
			fmt.Fprint(w, `{}`)
		case "GET /containers/json":
			wait("scanning")
			writeContainerList(t, w)
			if !once {
				cancel()
			}
		default:
			fmt.Fprintln(os.Stderr, "unexpected engine request", req.Method, req.URL.Path)
			os.Exit(3)
		}
	})
	app.state = state
	if phase, ok := strings.CutPrefix(os.Getenv("YAW_TEST_MODE"), "crash-"); ok {
		lock, err := app.lockState()
		if err != nil {
			t.Fatal(err)
		}
		defer unlockState(lock)
		h := transfer{From: "yaw", Name: "/yaw", Token: nonce()}
		if err := app.transition(&h, preparing); err != nil {
			t.Fatal(err)
		}
		if phase != "Preparing" {
			h.To = "candidate"
			h.Until = time.Now().Add(time.Minute)
			if err := app.transition(&h, granted); err != nil {
				t.Fatal(err)
			}
			if phase == "Claimed" {
				if err := app.transition(&h, claimed); err != nil {
					t.Fatal(err)
				}
			}
		}
		wait(string(h.Phase))
		os.Exit(3)
	}
	app.cfg = settings{once: once, interval: time.Millisecond}
	app.log = slog.New(slog.NewJSONHandler(scheduleBarrier{wait}, nil))
	err := app.run(ctx)
	cancel()
	// Exit directly so an instrumented helper doesn't evaluate the entire
	// suite's branch coverage in this isolated process.
	switch {
	case once && errors.Is(err, errBusy):
		fmt.Println("busy")
		os.Exit(1)
	case once && err == nil, !once && errors.Is(err, context.Canceled):
		os.Exit(0)
	default:
		fmt.Fprintln(os.Stderr, "unexpected scan result", err)
		os.Exit(3)
	}
}

type scheduleBarrier struct{ wait func(string) }

func (b scheduleBarrier) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte(`"msg":"scan ended"`)) {
		if !bytes.Contains(p, []byte(errBusy.Error())) {
			os.Exit(3)
		}
		b.wait("busy")
	}
	return len(p), nil
}

type scanProcess struct {
	cmd    *exec.Cmd
	events *bufio.Scanner
	resume func()
}

func startScanProcess(t *testing.T, dir, mode string) *scanProcess {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	t.Cleanup(cancel)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, exe, "-test.run=^TestScanProcessHelper$")
	cmd.Env = append(os.Environ(), "YAW_TEST_LOCK_DIR="+dir, "YAW_TEST_MODE="+mode,
		"YAW_CONTAINER=yaw", handoffEnv+"=", "TMPDIR="+dir)
	cmd.Stderr = os.Stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		in.Close()
		if cmd.ProcessState == nil {
			cancel()
			_ = cmd.Wait()
		}
	})
	return &scanProcess{cmd, bufio.NewScanner(out), func() {
		if _, err := fmt.Fprintln(in, "resume"); err != nil {
			t.Fatal(err)
		}
	}}
}

func (p *scanProcess) expect(t *testing.T, event string) {
	t.Helper()
	if !p.events.Scan() || p.events.Text() != event {
		t.Fatalf("pid %d: expected %s, got %q (%v)", p.cmd.Process.Pid, event, p.events.Text(), p.events.Err())
	}
}

func (p *scanProcess) exit(t *testing.T, code int) {
	t.Helper()
	err := p.cmd.Wait()
	if p.cmd.ProcessState == nil || p.cmd.ProcessState.ExitCode() != code {
		t.Fatalf("expected exit %d, got %v (%v)", code, p.cmd.ProcessState, err)
	}
}

func TestScanProcessesShareLock(t *testing.T) {
	for _, tc := range []struct {
		name, holder, contender string
		kill                    bool
	}{
		{"two persistent scanners", "persistent", "persistent", false},
		{"one-shot refuses contention", "persistent", "once", false},
		{"persistent retries after one-shot", "once", "persistent", false},
		{"kernel releases lock on crash", "once", "once", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			owner := startScanProcess(t, dir, tc.holder)
			owner.expect(t, "scanning")
			next := startScanProcess(t, dir, tc.contender)
			next.expect(t, "busy")
			if tc.contender == "once" {
				next.exit(t, 1)
			}
			if tc.kill {
				if err := owner.cmd.Process.Kill(); err != nil {
					t.Fatal(err)
				}
				owner.exit(t, -1)
			} else {
				owner.resume()
				owner.exit(t, 0)
			}
			if tc.contender == "once" {
				next = startScanProcess(t, dir, "once")
			} else {
				next.resume()
			}
			next.expect(t, "scanning")
			next.resume()
			next.exit(t, 0)
		})
	}
}

func TestRecoveryAfterOwnerProcessKilled(t *testing.T) {
	for _, phase := range []handoffPhase{preparing, granted, claimed} {
		t.Run(string(phase), func(t *testing.T) {
			e := newHandoffEngine(t)
			worker := startScanProcess(t, e.app.state, "crash-"+string(phase))
			worker.expect(t, string(phase))
			if err := e.app.scan(t.Context()); !errors.Is(err, errBusy) {
				t.Fatalf("lock not held: %v", err)
			}
			if err := worker.cmd.Process.Kill(); err != nil {
				t.Fatal(err)
			}
			worker.exit(t, -1)
			h, err := e.app.loadTransfer()
			if err != nil || h.Phase != phase {
				t.Fatalf("lost %s after crash: %v", phase, err)
			}
			if phase == granted {
				if err := e.app.scan(t.Context()); !errors.Is(err, errWaiting) || e.scans != 0 {
					t.Fatalf("old updater did not respect grant: %v", err)
				}
			}
			if phase != preparing {
				c := updaterService(h.To)
				c.Config.Labels[handoffLabel] = h.Token
				c.Name = "/yaw-stage-recovery"
				e.containers[c.ID] = c
				e.app.self = h.To
				t.Setenv(handoffEnv, h.Token)
				if err := e.app.awaitHandoff(t.Context(), h.Token); err != nil {
					t.Fatal(err)
				}
			}
			if err := e.app.scan(t.Context()); err != nil || e.scans != 1 {
				t.Fatalf("restart did not resume: %v", err)
			}
			final, err := e.app.loadTransfer()
			want := completed
			if phase == preparing {
				want = revoked
			}
			if err != nil || final.Phase != want {
				t.Fatalf("recovered %s, want %s: %v", final.Phase, want, err)
			}
		})
	}
}
