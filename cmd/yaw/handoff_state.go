package main

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"time"

	"github.com/moby/moby/api/types/container"
)

type handoffPhase string

const (
	preparing handoffPhase = "Preparing"
	granted   handoffPhase = "Granted"
	claimed   handoffPhase = "Claimed"
	completed handoffPhase = "Completed"
	revoked   handoffPhase = "Revoked"
)

type transfer struct {
	Phase   handoffPhase
	Token   string
	From    string
	To      string
	Name    string
	Restart container.RestartPolicy
	Until   time.Time
	// A promoted updater retains its token across restarts and later transfers.
	Owners map[string]string
}

func validToken(token string) bool {
	raw, err := hex.DecodeString(token)
	return err == nil && len(raw) == 16
}

func (h transfer) validate() error {
	if !validToken(h.Token) || h.From == "" || h.Name == "" || h.From == h.To {
		return errors.New("invalid handoff identity")
	}
	switch h.Phase {
	case preparing, revoked:
	case granted, claimed, completed:
		if h.To == "" || h.Until.IsZero() {
			return errors.New("incomplete handoff grant")
		}
	default:
		return errors.New("unknown handoff phase")
	}
	return nil
}

func (u *updater) loadTransfer() (transfer, error) {
	var h transfer
	data, err := os.ReadFile(u.statePath("handoff.json"))
	if errors.Is(err, os.ErrNotExist) {
		return h, nil
	}
	if err != nil {
		return h, err
	}
	if err := json.Unmarshal(data, &h); err != nil {
		return h, errors.New("invalid handoff data")
	}
	return h, h.validate()
}

// Only the scan lock holder may change the record. After a failed directory
// sync the replacement may already be visible, so callers must reload it.
func (u *updater) transition(h *transfer, next handoffPhase) error {
	allowed := false
	switch h.Phase {
	case "":
		allowed = next == preparing
	case preparing:
		allowed = next == granted || next == revoked
	case granted:
		allowed = next == claimed || next == revoked
	case claimed:
		allowed = next == completed
	}
	if !allowed {
		return errors.New("invalid handoff transition")
	}
	updated := *h
	updated.Phase = next
	if err := updated.validate(); err != nil {
		return err
	}
	data, err := json.Marshal(updated)
	if err != nil {
		return err
	}
	if err := u.writeState("handoff.json", data); err != nil {
		return errors.New("cannot persist handoff state")
	}
	*h = updated
	u.log.Info("handoff phase changed", "phase", next, "previous_container", h.From, "candidate_id", h.To)
	return nil
}
