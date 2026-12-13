package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/yaswanthvuppala/url-shortener/internal/config"
	"github.com/yaswanthvuppala/url-shortener/internal/db"
	"github.com/yaswanthvuppala/url-shortener/internal/handlers"
)

func main() {
	count := flag.Int("count", 5000, "Number of cold short codes to seed")
	outPath := flag.String("out", filepath.Join("benchmarks", "cold_codes.txt"), "Output file path for generated short codes")
	mode := flag.String("mode", "db", "Seeding mode: 'db' (direct DB insert, bypasses Redis) or 'http' (POST /shorten, follow with redis-cli FLUSHDB)")
	dsnFlag := flag.String("dsn", "", "Optional DATABASE_URL override for 'db' mode")
	baseURL := flag.String("base-url", "http://localhost:8000", "Target base URL for 'http' mode")
	flag.Parse()

	if *count <= 0 {
		log.Fatalf("count must be > 0, got %d", *count)
	}

	var codes []string
	var err error

	switch strings.ToLower(strings.TrimSpace(*mode)) {
	case "db":
		codes, err = seedDirectDB(*count, *dsnFlag)
	case "http":
		codes, err = seedViaHTTP(*count, strings.TrimRight(*baseURL, "/"))
	default:
		log.Fatalf("unknown mode %q (expected 'db' or 'http')", *mode)
	}
	if err != nil {
		log.Fatalf("seeding failed: %v", err)
	}

	if dir := filepath.Dir(*outPath); dir != "." && dir != "" {
		if mkErr := os.MkdirAll(dir, 0755); mkErr != nil {
			log.Fatalf("failed to create output directory %s: %v", dir, mkErr)
		}
	}

	f, err := os.Create(*outPath)
	if err != nil {
		log.Fatalf("failed creating %s: %v", *outPath, err)
	}
	defer f.Close()

	w := bufio.NewWriter(f)
	for _, code := range codes {
		if _, wErr := fmt.Fprintln(w, code); wErr != nil {
			log.Fatalf("failed writing code: %v", wErr)
		}
	}
	if err := w.Flush(); err != nil {
		log.Fatalf("failed flushing %s: %v", *outPath, err)
	}

	log.Printf("Seeded %d codes via %s mode -> %s", len(codes), *mode, *outPath)
}

func seedDirectDB(count int, dsnOverride string) ([]string, error) {
	cfg := config.Load()
	dsn := cfg.DatabaseURL
	if strings.TrimSpace(dsnOverride) != "" {
		dsn = dsnOverride
	}

	database, err := db.Connect(dsn)
	if err != nil {
		return nil, fmt.Errorf("db connect: %w", err)
	}
	defer database.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin tx: %w", err)
	}
	defer func() {
		_ = tx.Rollback()
	}()

	query := "INSERT INTO url_mappings (short_code, long_url, clicks, created_at) VALUES (?, ?, 0, CURRENT_TIMESTAMP) ON CONFLICT (short_code) DO NOTHING"
	if database.IsPostgres {
		query = "INSERT INTO url_mappings (short_code, long_url, clicks, created_at) VALUES ($1, $2, 0, NOW()) ON CONFLICT (short_code) DO NOTHING"
	}

	stmt, err := tx.PrepareContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("prepare insert: %w", err)
	}
	defer stmt.Close()

	seen := make(map[string]struct{}, count)
	codes := make([]string, 0, count)

	for len(codes) < count {
		code, genErr := handlers.GenerateShortCode(6)
		if genErr != nil {
			return nil, genErr
		}
		if _, dup := seen[code]; dup {
			continue
		}
		seen[code] = struct{}{}

		longURL := fmt.Sprintf("https://example.com/cold-benchmark/%d/%s", len(codes), code)
		if _, execErr := stmt.ExecContext(ctx, code, longURL); execErr != nil {
			return nil, fmt.Errorf("insert code %s: %w", code, execErr)
		}
		codes = append(codes, code)
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit tx: %w", err)
	}
	return codes, nil
}

func seedViaHTTP(count int, baseURL string) ([]string, error) {
	client := &http.Client{Timeout: 5 * time.Second}
	codes := make([]string, 0, count)

	for i := 0; i < count; i++ {
		payload := fmt.Sprintf(`{"long_url":"https://example.com/cold-benchmark/%d"}`, i)
		resp, err := client.Post(baseURL+"/shorten", "application/json", bytes.NewBufferString(payload))
		if err != nil {
			return nil, fmt.Errorf("POST /shorten #%d: %w", i, err)
		}

		var body struct {
			ShortURL string `json:"short_url"`
		}
		decodeErr := json.NewDecoder(resp.Body).Decode(&body)
		resp.Body.Close()

		if resp.StatusCode != http.StatusCreated || decodeErr != nil || body.ShortURL == "" {
			return nil, fmt.Errorf("POST /shorten #%d failed (status=%d, err=%v)", i, resp.StatusCode, decodeErr)
		}

		parts := strings.Split(strings.TrimRight(body.ShortURL, "/"), "/")
		codes = append(codes, parts[len(parts)-1])
	}

	return codes, nil
}
