// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 kept contributors

// Command rules is a self-hostable event detector (state machines over JSON
// inputs), a small replacement for AWS IoT Events.
package main

import (
	"crypto/subtle"
	"encoding/json"
	"log"
	"net/http"
	"os"
	"strings"
	"time"
)

const (
	serviceName = "rules"
	version     = "0.1.0"
)

// Config holds everything read from the environment.
type Config struct {
	APIKey  string
	Port    string
	DataDir string
}

func envOr(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

// ConfigFromEnv reads the service configuration from environment variables.
func ConfigFromEnv() Config {
	return Config{
		APIKey:  os.Getenv("KEPT_API_KEY"),
		Port:    envOr("PORT", "8084"),
		DataDir: envOr("KEPT_DATA", "./data"),
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// requireKey enforces KEPT_API_KEY on every route except /healthz.
func requireKey(key string, next http.Handler) http.Handler {
	if key == "" {
		return next
	}
	want := []byte("Bearer " + key)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			next.ServeHTTP(w, r)
			return
		}
		got := []byte(r.Header.Get("Authorization"))
		if subtle.ConstantTimeCompare(got, want) != 1 {
			writeError(w, http.StatusUnauthorized, "missing or invalid API key")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func main() {
	cfg := ConfigFromEnv()
	srv, err := NewServer(cfg)
	if err != nil {
		log.Fatalf("rules: %v", err)
	}
	addr := ":" + cfg.Port
	log.Printf("rules %s listening on %s", version, addr)
	hs := &http.Server{Addr: addr, Handler: srv.Handler(), ReadHeaderTimeout: 10 * time.Second}
	log.Fatal(hs.ListenAndServe())
}
