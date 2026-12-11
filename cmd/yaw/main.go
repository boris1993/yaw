package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/moby/moby/client"
)

const (
	stateDir     = "/var/lib/yaw"
	stateVolume  = "yaw-state"
	updaterLabel = "io.yaw.updater"
	enableLabel  = "com.centurylinklabs.watchtower.enable"
	monitorLabel = "com.centurylinklabs.watchtower.monitor-only"
	handoffEnv   = "YAW_HANDOFF_TOKEN"
	handoffLabel = "io.yaw.handoff"
)

type settings struct {
	once, labelOnly                      bool
	interval, healthTimeout, observation time.Duration
}

func flags(args []string, output io.Writer) (settings, error) {
	var cfg settings
	set := flag.NewFlagSet("yaw", flag.ContinueOnError)
	set.SetOutput(output)
	hours := set.Int64("interval-hours", 24, "polling interval in whole hours")
	set.BoolVar(&cfg.once, "run-once", false, "scan business containers once")
	set.BoolVar(&cfg.labelOnly, "label-enable", false, "require the Watchtower enable label")
	set.DurationVar(&cfg.healthTimeout, "health-timeout", 2*time.Minute, "time to wait for container health")
	set.DurationVar(&cfg.observation, "observation-window", 10*time.Second, "observation window without a health check")
	if err := set.Parse(args); err != nil {
		return cfg, err
	}
	if set.NArg() != 0 || *hours < 1 || *hours > math.MaxInt64/int64(time.Hour) {
		return cfg, errors.New("expected options only and a positive interval in whole hours")
	}
	if cfg.healthTimeout <= 0 || cfg.observation <= 0 {
		return cfg, errors.New("health timeout and observation window must be positive")
	}
	cfg.interval = time.Duration(*hours) * time.Hour
	return cfg, nil
}

func main() {
	os.Exit(run())
}

func run() int {
	cfg, err := flags(os.Args[1:], os.Stderr)
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	engine, err := client.New(client.FromEnv)
	if err != nil {
		log.Error("engine configuration failed", "error", err)
		return 1
	}
	defer engine.Close()
	app := &updater{engine: engine, registry: anonymousRegistry{}, cfg: cfg, log: log, state: stateDir}
	if err := app.run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		log.Error("execution failed", "error", err)
		return 1
	}
	return 0
}

func delay(ctx context.Context, interval time.Duration) error {
	timer := time.NewTimer(interval)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
