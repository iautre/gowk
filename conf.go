package gowk

import (
	"os"
	"strconv"
	"strings"
	"time"
)

var (
	baseURL        = getEnv("BASE_URL", "http://localhost:3030")
	databaseDsn    = getEnv("DATABASE_DSN", "")
	databaseDriver = getEnv("DATABASE_DRIVER", "")
	sqlitePath     = getEnv("SQLITE_PATH", "./data/sqlite.db")
	// sqliteReadConns 是 SQLite 读池连接数。SQLite 只有单写者，写由单连接串行，
	// 读并发完全取决于这里；设置过大只会白占 fd，一般 4~16 足够。
	sqliteReadConns = getEnvInt("SQLITE_READ_CONNS", 8)
	redisAddr       = getEnv("REDIS_ADDR", "")
	redisPassword   = getEnv("REDIS_PASSWORD", "")
	redisDB         = mustAtoi(getEnv("REDIS_DB", "0"))

	// dbEnabled 来自 DATABASE_ENABLED，默认 true。显式设为 false 时完全禁用数据库，
	// Postgres(ctx) / SQLite(ctx) 恒为 nil。
	dbEnabled = getEnvBool("DATABASE_ENABLED", true)

	// dbDriver 是最终生效的数据库类型：postgres / sqlite / none。
	// 规则：DATABASE_DRIVER 显式指定优先；未指定时按 DATABASE_DSN 是否为空自动判断
	// （有 DSN 走 PostgreSQL，无 DSN 走 SQLite）；DATABASE_ENABLED=false 强制 none。
	dbDriver = resolveDBDriver(databaseDriver, databaseDsn, dbEnabled)

	// cookieSecure 决定浏览器会话 cookie（oidc_jwt）是否带 Secure 标记。
	// COOKIE_SECURE 优先；未设置时按 BASE_URL 的协议推导——http 部署下必须为
	// false，否则浏览器会直接丢弃 cookie，登录态永远写不进去。
	cookieSecure = getEnvBool("COOKIE_SECURE", !strings.HasPrefix(BaseURL(), "http://"))
)

// 后台重试参数。均走 time.ParseDuration 解析；未设置、解析失败或 <= 0 时回落到默认值。
// 语义：每轮 attempt 失败后 sleep = min(backoff, max)，随后 backoff *= 2，最终被 max 封顶。
var (
	pgRetryBaseInterval = getEnvDuration("DATABASE_RETRY_BASE_INTERVAL", 2*time.Second)
	pgRetryMaxInterval  = getEnvDuration("DATABASE_RETRY_MAX_INTERVAL", 30*time.Second)
	pgPingTimeout       = getEnvDuration("DATABASE_PING_TIMEOUT", 5*time.Second)

	redisRetryBaseInterval = getEnvDuration("REDIS_RETRY_BASE_INTERVAL", 2*time.Second)
	redisRetryMaxInterval  = getEnvDuration("REDIS_RETRY_MAX_INTERVAL", 30*time.Second)
	redisPingTimeout       = getEnvDuration("REDIS_PING_TIMEOUT", 5*time.Second)

	// gRPC 健康状态刷新间隔：后台按此周期把"已配置依赖是否就绪"同步到 grpc.health.v1.Health。
	grpcHealthRefreshInterval = getEnvDuration("GRPC_HEALTH_REFRESH_INTERVAL", 2*time.Second)

	// 数据库迁移建立独立连接的总超时：在此时间内带重试连接 DB，超时仍连不上则迁移失败（fail-fast）。
	migrationConnectTimeout = getEnvDuration("DATABASE_MIGRATION_CONNECT_TIMEOUT", 30*time.Second)
)

var (
	httpServerAddr = getEnv("HTTP_SERVER_ADDR", ":3030")
	grpcServerAddr = getEnv("GRPC_SERVER_ADDR", "")
)

// resolveDBDriver 归一化 DATABASE_DRIVER 并推导最终数据库类型。
func resolveDBDriver(explicit, dsn string, enabled bool) DBKind {
	if !enabled {
		return DBKindNone
	}
	switch strings.ToLower(strings.TrimSpace(explicit)) {
	case "":
		if dsn != "" {
			return DBKindPostgres
		}
		return DBKindSQLite
	case "postgres", "postgresql", "pg":
		return DBKindPostgres
	case "sqlite", "sqlite3":
		return DBKindSQLite
	case "none", "off", "disabled":
		return DBKindNone
	default:
		return DBKind("invalid")
	}
}

// DatabaseDriver 返回当前生效的数据库类型（postgres / sqlite / none）。
func DatabaseDriver() string { return string(dbDriver) }

// HasDatabase 报告是否启用了可用的数据库后端。
func HasDatabase() bool {
	return dbDriver == DBKindPostgres || dbDriver == DBKindSQLite
}

func getEnv(key, defaultValue string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return defaultValue
}

func getEnvDuration(key string, defaultValue time.Duration) time.Duration {
	if v := os.Getenv(key); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			return d
		}
	}
	return defaultValue
}

// getEnvBool 读取布尔开关，语义与 getEnv 一致：未设置或无法解析时用默认值。
// 接受 strconv.ParseBool 的全部写法（1/0、t/f、true/false 及其大小写变体）。
func getEnvBool(key string, defaultValue bool) bool {
	if v := os.Getenv(key); v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			return b
		}
	}
	return defaultValue
}

// getEnvInt 读取正整数，未设置、无法解析或 <= 0 时用默认值。
func getEnvInt(key string, defaultValue int) int {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return defaultValue
}

func mustAtoi(s string) int {
	if v, err := strconv.Atoi(s); err == nil {
		return v
	}
	return 0
}

func HasRedis() bool { return redisAddr != "" }
func HasGRPC() bool  { return grpcServerAddr != "" }

func BaseURL() string {
	return strings.TrimSuffix(baseURL, "/")
}

// CookieSecure 返回会话 cookie 是否带 Secure 标记。
func CookieSecure() bool { return cookieSecure }

// SetCookieSecure 覆盖 cookie 的 Secure 标记，供测试与特殊部署形态使用。
func SetCookieSecure(secure bool) { cookieSecure = secure }
