package main

import (
	"log/slog"
	"os"
	"testing"
	"time"
)

func TestDurableTransferDecisions(t *testing.T) {
	for _, path := range [][]handoffPhase{{preparing, granted, claimed, completed}, {preparing, granted, revoked}, {preparing, revoked}} {
		u := updater{state: t.TempDir(), log: slog.Default()}
		h, err := u.loadTransfer()
		if err != nil || h.Phase != "" {
			t.Fatal("unexpected initial transfer")
		}
		h.Token, h.From, h.Name = nonce(), "old", "/yaw"
		for _, phase := range path {
			if phase == granted {
				h.To = "new"
				h.Until = time.Now().Add(time.Minute)
			}
			if err := u.transition(&h, phase); err != nil {
				t.Fatal(err)
			}
			h, err = u.loadTransfer()
			if err != nil || h.Phase != phase {
				t.Fatalf("reload %s: %v", phase, err)
			}
		}
		for _, next := range []handoffPhase{claimed, revoked} {
			if u.transition(&h, next) == nil {
				t.Fatalf("terminal state %s permitted %s", h.Phase, next)
			}
		}
	}
}

func TestUnreadableTransferStopsRecovery(t *testing.T) {
	u := updater{state: t.TempDir()}
	for _, data := range []string{`{`, `{}`, `{"Phase":"Granted","From":"old","Name":"yaw","Token":"0123456789abcdef0123456789abcdef"}`} {
		if err := os.WriteFile(u.statePath("handoff.json"), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := u.loadTransfer(); err == nil {
			t.Fatal("accepted damaged handoff")
		}
	}
	u.state = u.statePath("missing")
	h := transfer{Token: nonce(), From: "old", Name: "yaw"}
	if u.transition(&h, preparing) == nil || h.Phase != "" {
		t.Fatal("failed write advanced state")
	}
}
