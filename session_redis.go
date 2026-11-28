package mcp

// RedisSessionManager provides distributed session storage using Redis.
//
// # Why This Is Commented Out
//
// This is a REFERENCE IMPLEMENTATION for SessionManager using Redis.
// It is intentionally commented out to avoid adding Redis as a required dependency
// for users who don't need it. Most deployments should use JWTSessionManager
// which is stateless and requires no external dependencies.
//
// # When To Use Redis Sessions
//
// Use Redis sessions when you need:
//   - Session revocation (logout, security incidents)
//   - Session listing (admin dashboards)
//   - Custom session metadata storage
//   - Strict session lifecycle control
//
// # How To Use
//
// 1. Copy this implementation to your project
// 2. Add the Redis dependency: go get github.com/redis/go-redis/v9
// 3. Uncomment and adapt the code below
//
// Example:
//
//	import "github.com/redis/go-redis/v9"
//
//	rdb := redis.NewClient(&redis.Options{
//		Addr: "localhost:6379",
//	})
//	sessionMgr := NewRedisSessionManager(rdb, 30*time.Minute)
//	server.SetSessionManager(sessionMgr)

/*
import (
	"encoding/json"

	"github.com/redis/go-redis/v9"
)

type RedisSessionManager struct {
	client      *redis.Client
	sessionTTL  time.Duration
}

// NewRedisSessionManager creates a new Redis-based session manager
func NewRedisSessionManager(client *redis.Client, sessionTTL time.Duration) *RedisSessionManager {
	return &RedisSessionManager{
		client:     client,
		sessionTTL: sessionTTL,
	}
}

func (m *RedisSessionManager) generateSessionID() (string, error) {
	bytes := make([]byte, 16)
	if _, err := rand.Read(bytes); err != nil {
		return "", err
	}
	return hex.EncodeToString(bytes), nil
}

func (m *RedisSessionManager) CreateSession(ctx context.Context, protocolVersion string, showAll bool) (string, error) {
	return m.CreateSessionWithCapabilities(ctx, protocolVersion, showAll, nil)
}

// CreateSessionWithCapabilities is CreateSession that also keeps the client's
// elicitation capability (SessionCapabilityStore).
func (m *RedisSessionManager) CreateSessionWithCapabilities(ctx context.Context, protocolVersion string, showAll bool, capabilities map[string]any) (string, error) {
	sessionID, err := m.generateSessionID()
	if err != nil {
		return "", err
	}

	// Store session data in Redis with TTL
	key := fmt.Sprintf("mcp:session:%s", sessionID)
	protoKey := fmt.Sprintf("mcp:session:%s:protocol", sessionID)
	showAllKey := fmt.Sprintf("mcp:session:%s:show_all", sessionID)

	pipe := m.client.Pipeline()
	pipe.Set(ctx, key, time.Now().Unix(), m.sessionTTL)
	pipe.Set(ctx, protoKey, protocolVersion, m.sessionTTL)
	pipe.Set(ctx, showAllKey, showAll, m.sessionTTL)
	if caps := sessionCapabilities(capabilities); caps != nil {
		raw, err := json.Marshal(caps)
		if err != nil {
			return "", fmt.Errorf("failed to encode session capabilities: %w", err)
		}
		pipe.Set(ctx, fmt.Sprintf("mcp:session:%s:caps", sessionID), raw, m.sessionTTL)
	}

	if _, err := pipe.Exec(ctx); err != nil {
		return "", fmt.Errorf("failed to create session in Redis: %w", err)
	}

	return sessionID, nil
}

func (m *RedisSessionManager) ValidateSession(ctx context.Context, sessionID string) (bool, error) {
	key := fmt.Sprintf("mcp:session:%s", sessionID)

	// Check if session exists
	exists, err := m.client.Exists(ctx, key).Result()
	if err != nil {
		return false, fmt.Errorf("failed to check session: %w", err)
	}

	if exists == 0 {
		return false, nil
	}

	// Update last access time and refresh TTL, keeping the session's other
	// keys alive with it.
	now := time.Now().Unix()
	pipe := m.client.Pipeline()
	pipe.Set(ctx, key, now, m.sessionTTL)
	pipe.Expire(ctx, key+":protocol", m.sessionTTL)
	pipe.Expire(ctx, key+":show_all", m.sessionTTL)
	pipe.Expire(ctx, key+":caps", m.sessionTTL)
	if _, err := pipe.Exec(ctx); err != nil {
		return false, fmt.Errorf("failed to update session: %w", err)
	}

	return true, nil
}

func (m *RedisSessionManager) GetShowAll(ctx context.Context, sessionID string) (bool, error) {
	showAllKey := fmt.Sprintf("mcp:session:%s:show_all", sessionID)

	showAllStr, err := m.client.Get(ctx, showAllKey).Result()
	if err == redis.Nil {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("failed to get show all mode: %w", err)
	}

	// Parse as bool
	showAll := showAllStr == "true" || showAllStr == "1"
	return showAll, nil
}

func (m *RedisSessionManager) DeleteSession(ctx context.Context, sessionID string) error {
	key := fmt.Sprintf("mcp:session:%s", sessionID)
	protoKey := fmt.Sprintf("mcp:session:%s:protocol", sessionID)
	showAllKey := fmt.Sprintf("mcp:session:%s:show_all", sessionID)

	pipe := m.client.Pipeline()
	pipe.Del(ctx, key)
	pipe.Del(ctx, protoKey)
	pipe.Del(ctx, showAllKey)
	pipe.Del(ctx, key+":caps")

	if _, err := pipe.Exec(ctx); err != nil {
		return fmt.Errorf("failed to delete session: %w", err)
	}

	return nil
}

// SessionCapabilities returns the protocol and capabilities kept for a
// session (SessionCapabilityStore).
func (m *RedisSessionManager) SessionCapabilities(ctx context.Context, sessionID string) (string, map[string]any, error) {
	key := fmt.Sprintf("mcp:session:%s", sessionID)
	protocol, err := m.client.Get(ctx, key+":protocol").Result()
	if err != nil && err != redis.Nil {
		return "", nil, fmt.Errorf("failed to get session protocol: %w", err)
	}
	raw, err := m.client.Get(ctx, key+":caps").Bytes()
	if err == redis.Nil {
		return protocol, nil, nil
	}
	if err != nil {
		return "", nil, fmt.Errorf("failed to get session capabilities: %w", err)
	}
	var caps map[string]any
	if err := json.Unmarshal(raw, &caps); err != nil {
		return "", nil, fmt.Errorf("failed to decode session capabilities: %w", err)
	}
	return protocol, caps, nil
}

func (m *RedisSessionManager) CleanupExpiredSessions(ctx context.Context, maxIdleTime time.Duration) error {
	// Redis automatically expires keys based on TTL, so this is a no-op
	// Could implement a scan-based cleanup if needed for additional housekeeping
	return nil
}
*/
