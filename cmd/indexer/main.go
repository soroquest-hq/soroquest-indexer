package main

import (
	"context"
	"log"
	"os"
	"os/signal"
	"strconv"
	"syscall"

	"github.com/joho/godotenv"
	"github.com/soroquest-hq/soroquest-indexer/internal/api"
	"github.com/soroquest-hq/soroquest-indexer/internal/db"
	"github.com/soroquest-hq/soroquest-indexer/internal/ingest"
	"github.com/soroquest-hq/soroquest-indexer/internal/stellar"
)

func main() {
	_ = godotenv.Load() // load .env if present, ignore error in prod

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	// Database
	database, err := db.Connect(ctx, mustEnv("DATABASE_URL"))
	if err != nil {
		log.Fatalf("db: %v", err)
	}
	defer database.Close()

	contractID := mustEnv("CONTRACT_ID")
	if err := database.EnsureContractID(ctx, contractID); err != nil {
		log.Fatalf("db: %v", err)
	}

	// Stellar RPC client
	passphrase := os.Getenv("NETWORK_PASSPHRASE")
	if passphrase == "" {
		passphrase = mustEnv("STELLAR_NETWORK_PASSPHRASE")
	}

	stellarClient := stellar.NewClient(
		mustEnv("STELLAR_RPC_URL"),
		contractID,
		passphrase,
	)

	// Ingestion loop (runs in background)
	startLedger := uint64(0)
	if raw := os.Getenv("START_LEDGER"); raw != "" {
		v, err := strconv.ParseUint(raw, 10, 64)
		if err != nil {
			log.Fatalf("START_LEDGER %q is not a valid non-negative integer: %v", raw, err)
		}
		startLedger = v
	}
	indexer := ingest.New(database, stellarClient, startLedger) // 5 second poll interval
	go func() {
		if err := indexer.Run(ctx); err != nil {
			log.Printf("ingest: %v", err)
		}
	}()

	// HTTP API
	port := getEnv("PORT", "8080")
	server := api.NewServer(database, port)
	if err := server.Run(ctx); err != nil {
		log.Fatalf("api: %v", err)
	}
}

func mustEnv(key string) string {
	v := os.Getenv(key)
	if v == "" {
		log.Fatalf("required env var %q is not set", key)
	}
	return v
}

func getEnv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
