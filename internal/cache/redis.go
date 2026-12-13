package cache

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

const clickKeyPrefix = "clicks:"

// ErrCacheUnavailable indicates Redis is not configured or unreachable.
var ErrCacheUnavailable = errors.New("redis cache unavailable")

// Cacher defines the caching interface used by handlers.
type Cacher interface {
	Get(ctx context.Context, key string) (string, bool)
	Set(ctx context.Context, key string, value string, ttl time.Duration)
	IncrClicksBatch(ctx context.Context, deltas map[string]int64) error
	GetClickDelta(ctx context.Context, shortCode string) int64
	DrainClickDeltas(ctx context.Context) (map[string]int64, error)
	Close() error
}

// RedisCache wraps a Redis client with resilient fallback behavior.
type RedisCache struct {
	client *redis.Client
}

// NewRedisCache creates a new RedisCache instance.
// If Redis is not available, it logs a warning and returns a cache instance
// that degrades gracefully without crashing the application.
func NewRedisCache(redisURL string) *RedisCache {
	if redisURL == "" {
		log.Println("Redis URL is empty. Operating in database-only mode.")
		return &RedisCache{client: nil}
	}

	opt, err := redis.ParseURL(redisURL)
	if err != nil {
		log.Printf("Warning: Failed to parse Redis URL (%s): %v. Proceeding without cache.", redisURL, err)
		return &RedisCache{client: nil}
	}

	client := redis.NewClient(opt)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	if err := client.Ping(ctx).Err(); err != nil {
		log.Printf("Warning: Redis unreachable at %s: %v. Running in graceful fallback mode (DB only).", opt.Addr, err)
	} else {
		log.Printf("Connected successfully to Redis at %s", opt.Addr)
	}

	return &RedisCache{client: client}
}

// Get attempts to retrieve a value from Redis.
// Returns (value, true) on cache hit.
// If the key is not found, or if Redis is offline/fails, it returns ("", false)
// so the caller can seamlessly fall back to the database.
func (c *RedisCache) Get(ctx context.Context, key string) (string, bool) {
	if c == nil || c.client == nil {
		return "", false
	}

	ctxTimeout, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancel()

	val, err := c.client.Get(ctxTimeout, key).Result()
	if err != nil {
		if err != redis.Nil {
			log.Printf("Redis GET error for key '%s': %v (falling back to database)", key, err)
		}
		return "", false
	}
	return val, true
}

// Set stores a key-value pair in Redis with a TTL.
// If Redis is offline or fails, the error is logged without failing the request.
func (c *RedisCache) Set(ctx context.Context, key string, value string, ttl time.Duration) {
	if c == nil || c.client == nil {
		return
	}

	ctxTimeout, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancel()

	if err := c.client.Set(ctxTimeout, key, value, ttl).Err(); err != nil {
		log.Printf("Redis SET error for key '%s': %v (cache write skipped)", key, err)
	}
}

// IncrClicksBatch pipelines INCRBY operations for accumulated click deltas under clicks:<shortCode>.
func (c *RedisCache) IncrClicksBatch(ctx context.Context, deltas map[string]int64) error {
	if len(deltas) == 0 {
		return nil
	}
	if c == nil || c.client == nil {
		return ErrCacheUnavailable
	}

	ctxTimeout, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()

	pipe := c.client.Pipeline()
	hasCmds := false
	for code, delta := range deltas {
		if delta > 0 {
			pipe.IncrBy(ctxTimeout, clickKeyPrefix+code, delta)
			hasCmds = true
		}
	}
	if !hasCmds {
		return nil
	}

	if _, err := pipe.Exec(ctxTimeout); err != nil {
		return fmt.Errorf("redis pipeline INCRBY clicks failed: %w", err)
	}
	return nil
}

// GetClickDelta returns the unflushed click delta stored in Redis for shortCode (0 if absent or unavailable).
func (c *RedisCache) GetClickDelta(ctx context.Context, shortCode string) int64 {
	if c == nil || c.client == nil || shortCode == "" {
		return 0
	}

	ctxTimeout, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancel()

	val, err := c.client.Get(ctxTimeout, clickKeyPrefix+shortCode).Int64()
	if err != nil {
		if err != redis.Nil {
			log.Printf("Redis GET click delta error for '%s': %v", shortCode, err)
		}
		return 0
	}
	return val
}

// DrainClickDeltas atomically pops all clicks:* deltas from Redis using SCAN + pipelined GETDEL.
func (c *RedisCache) DrainClickDeltas(ctx context.Context) (map[string]int64, error) {
	if c == nil || c.client == nil {
		return nil, nil
	}

	ctxTimeout, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	var keys []string
	var cursor uint64
	for {
		batch, nextCursor, err := c.client.Scan(ctxTimeout, cursor, clickKeyPrefix+"*", 500).Result()
		if err != nil {
			return nil, fmt.Errorf("redis SCAN clicks:* failed: %w", err)
		}
		keys = append(keys, batch...)
		cursor = nextCursor
		if cursor == 0 {
			break
		}
	}

	if len(keys) == 0 {
		return nil, nil
	}

	pipe := c.client.Pipeline()
	cmds := make([]*redis.StringCmd, len(keys))
	for i, key := range keys {
		cmds[i] = pipe.GetDel(ctxTimeout, key)
	}
	_, err := pipe.Exec(ctxTimeout)
	if err != nil && !errors.Is(err, redis.Nil) {
		return nil, fmt.Errorf("redis pipeline GETDEL clicks failed: %w", err)
	}

	deltas := make(map[string]int64, len(keys))
	for i, cmd := range cmds {
		raw, cmdErr := cmd.Result()
		if cmdErr != nil {
			continue
		}
		n, parseErr := strconv.ParseInt(raw, 10, 64)
		if parseErr != nil || n <= 0 {
			continue
		}
		code := strings.TrimPrefix(keys[i], clickKeyPrefix)
		if code != "" {
			deltas[code] += n
		}
	}

	return deltas, nil
}

// Close closes the Redis client connection.
func (c *RedisCache) Close() error {
	if c != nil && c.client != nil {
		return c.client.Close()
	}
	return nil
}
