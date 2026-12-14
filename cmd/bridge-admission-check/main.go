// bridge-admission-check collects transport evidence only. It never starts the
// bridge server or any migration, seed, reconciliation or maintenance worker.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"time"

	"wechat-observatory/internal/bridge"
	"wechat-observatory/internal/config"
	mysqlstore "wechat-observatory/internal/storage/mysql"
)

type checkStore interface {
	bridge.Persistence
	Close() error
}

type openCheckStore func(context.Context, string) (checkStore, error)

func main() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	code := run(ctx, os.Stdout, os.Stderr, config.LoadFromEnv, func(ctx context.Context, dsn string) (checkStore, error) {
		// Open only connects/pings. In particular, do not use normal writer startup.
		return mysqlstore.Open(ctx, dsn)
	})
	os.Exit(code)
}

func run(ctx context.Context, stdout, stderr io.Writer, load func() (config.Config, error), open openCheckStore) int {
	unavailable := func() int {
		_, _ = fmt.Fprintln(stderr, `{"ok":false,"code":"admission_unavailable","message":"admission authority unavailable"}`)
		return 1
	}
	cfg, err := load()
	if err != nil || !cfg.MySQL.Enabled() {
		return unavailable()
	}
	store, err := open(ctx, cfg.MySQL.DSN)
	if err != nil {
		return unavailable()
	}
	// No cfg/APIKeys snapshot or normal initialization: durable readers are the
	// sole authority. Even AUTO_MIGRATE=true must have no effect in this command.
	service := bridge.NewService(bridge.Config{OfflineAfter: cfg.ModuleOfflineAfter}, bridge.WithPersistence(store))
	snapshot, err := service.AdmissionCoverage(ctx)
	closeErr := store.Close()
	if err != nil || closeErr != nil {
		return unavailable()
	}
	if err := json.NewEncoder(stdout).Encode(snapshot); err != nil {
		return unavailable()
	}
	if !snapshot.Complete {
		return 1
	}
	// A complete empty/unapproved inventory also exits zero. Gateway owns the
	// business coverage verdict, not this producer/checker.
	return 0
}
