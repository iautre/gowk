package gowk

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/gin-gonic/gin"
)

type ServerConfig struct {
	HttpEngine *gin.Engine
	GrpcServer *GrpcServer
}

func Run(config *ServerConfig) {
	// migrate / migrate-status 子命令：需要业务方已通过 AddMigrations 注册（故在此分发，
	// 而非 healthcheck 那种 init() 早期分发）。执行完即退出，不启动业务服务。
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "migrate":
			if err := runMigrations(context.Background()); err != nil {
				slog.Error("数据库迁移失败", "err", err)
				os.Exit(1)
			}
			os.Exit(0)
		case "migrate-status":
			os.Exit(migrationStatus(context.Background()))
		}
	}

	// 按 DATABASE_DRIVER / DATABASE_DSN 选后端并同步初始化。建池放在迁移之前，
	// 保证迁移和对外服务都跑在一个已就绪的连接池上。
	if err := InitDatabase(); err != nil {
		slog.Error("数据库初始化失败，进程退出", "err", err)
		os.Exit(1)
	}

	// 注册了迁移则在对外服务前同步执行：连接不上或迁移失败一律 fail-fast，
	// 避免表结构未就绪就对外提供服务。未注册迁移的服务跳过此步。
	if hasMigrations() {
		if err := runMigrations(context.Background()); err != nil {
			slog.Error("数据库迁移失败，进程退出", "err", err)
			os.Exit(1)
		}
	}

	// Redis 是可选依赖：未配置则跳过，配置了必须主动触发后台重试，
	// 否则后台重试不启动、healthHandler 会永远判其未连上。
	if HasRedis() {
		InitRedis()
	}

	var httpServer *HttpServer
	var grpcServer *GrpcServer

	if config.HttpEngine != nil {
		httpServer = &HttpServer{Engine: config.HttpEngine}
		if err := httpServer.ServerRun(); err != nil {
			slog.Error("HTTP 启动失败，进程退出", "err", err)
			// 监听都没成功，无需 Shutdown HTTP；顺手清理已触发的依赖初始化。
			closeDatabase()
			closeRedis()
			os.Exit(1)
		}
	}

	if config.GrpcServer != nil {
		grpcServer = config.GrpcServer
		if err := grpcServer.ServerRun(); err != nil {
			slog.Error("gRPC 启动失败，进程退出", "err", err)
			// HTTP 可能已经起来了，先优雅关掉避免端口残留。
			if httpServer != nil {
				httpServer.ServerStop()
			}
			closeDatabase()
			closeRedis()
			os.Exit(1)
		}
	}

	quit := make(chan os.Signal, 1)
	// 同时监听 SIGINT（Ctrl+C）和 SIGTERM（Docker/K8s 停止信号）
	signal.Notify(quit, os.Interrupt, syscall.SIGTERM)
	<-quit

	slog.Info("Shutting down servers...")

	if grpcServer != nil {
		grpcServer.ServerStop()
		slog.Info("gRPC server stopped")
	}
	if httpServer != nil {
		httpServer.ServerStop()
		slog.Info("HTTP server stopped")
	}

	closeDatabase()
	closeRedis()
	slog.Info("All servers stopped")
}

func RunHTTP(engine *gin.Engine) {
	Run(&ServerConfig{HttpEngine: engine})
}

func RunGRPC(grpcServer *GrpcServer) {
	Run(&ServerConfig{GrpcServer: grpcServer})
}

func RunBoth(engine *gin.Engine, grpcServer *GrpcServer) {
	Run(&ServerConfig{HttpEngine: engine, GrpcServer: grpcServer})
}

// InitDatabase 按当前驱动初始化数据库。保留 InitPostgres 供老代码直接调用。
func InitDatabase() error {
	// 显式选了 sqlite/none 却又配了 DATABASE_DSN，属于容易误部署的配置，明确告警而不是静默忽略。
	if dbDriver != DBKindPostgres && databaseDsn != "" {
		slog.Warn("当前数据库驱动不是 postgres，已忽略配置的 DATABASE_DSN", "driver", dbDriver)
	}
	switch DBKind(dbDriver) {
	case DBKindPostgres:
		return InitPostgres()
	case DBKindSQLite:
		return InitSQLite()
	case DBKindNone:
		return nil
	default:
		return fmt.Errorf("无效的 DATABASE_DRIVER=%q（可选 postgres/sqlite/none）", dbDriver)
	}
}

func closeDatabase() {
	closePostgres()
	closeSQLite()
}

// InitPostgres 同步初始化 Postgres 连接池。仅当最终驱动为 postgres 时才真正建池；
// 必须在 migrationConnectTimeout 内连上，否则返回错误。非 postgres 模式下返回 nil
// 且 Postgres(ctx) 恒为 nil。
func InitPostgres() error {
	pgInitOnce.Do(func() { pgInitErr = initPostgres() })
	return pgInitErr
}

// InitRedis 触发 Redis 的 sync.Once 初始化路径。
// 只会启动后台重试 goroutine，本身非阻塞；连接失败不会退出进程，
// 在连接成功之前 Redis() 返回 nil。
func InitRedis() {
	Redis()
}
