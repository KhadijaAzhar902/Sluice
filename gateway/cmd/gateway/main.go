// Command gateway runs the Sluice gateway.
//
// Configuration comes from the YAML file named by -config or SLUICE_CONFIG, with
// environment overrides (SLUICE_LISTEN, SLUICE_REDIS_URL, SLUICE_DATABASE_URL,
// SLUICE_KEYS_FILE). Keys come from the control plane's database when a database URL
// is set, otherwise from a keys file.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	_ "net/http/pprof" // served only on SLUICE_DEBUG_LISTEN
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/redis/go-redis/v9"

	"sluice/gateway/internal/auth"
	"sluice/gateway/internal/cache"
	"sluice/gateway/internal/config"
	"sluice/gateway/internal/metrics"
	"sluice/gateway/internal/ratelimit"
	"sluice/gateway/internal/server"
	"sluice/gateway/internal/usage"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

// InvalidateChannel is where the control plane announces revoked or changed keys.
// The message is a key hash, or "*" for all keys.
const InvalidateChannel = "sluice:keys:invalidate"

func main() {
	if err := run(); err != nil {
		slog.Error("gateway stopped", "err", err)
		os.Exit(1)
	}
}

func newLogger() *slog.Logger {
	var level slog.Level
	if err := level.UnmarshalText([]byte(os.Getenv("SLUICE_LOG_LEVEL"))); err != nil {
		level = slog.LevelInfo // unset or unknown: info
	}
	opts := &slog.HandlerOptions{Level: level}
	if strings.EqualFold(os.Getenv("SLUICE_LOG_FORMAT"), "text") {
		return slog.New(slog.NewTextHandler(os.Stderr, opts))
	}
	return slog.New(slog.NewJSONHandler(os.Stderr, opts))
}

func run() error {
	configPath := flag.String("config", os.Getenv("SLUICE_CONFIG"), "path to the YAML config file")
	showVersion := flag.Bool("version", false, "print the version and exit")
	flag.Parse()
	if *showVersion {
		fmt.Println(version)
		return nil
	}
	log := newLogger()
	slog.SetDefault(log)

	cfg, err := config.Load(*configPath)
	if err != nil {
		return err
	}
	m := metrics.New()
	st, err := server.BuildState(cfg, m)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var rdb *redis.Client
	if cfg.RedisURL != "" {
		opts, err := redis.ParseURL(cfg.RedisURL)
		if err != nil {
			return fmt.Errorf("redis url: %w", err)
		}
		opts.PoolSize = 256
		rdb = redis.NewClient(opts)
		defer rdb.Close()
	}

	keys, closeKeys, pingKeys, err := buildKeys(ctx, cfg)
	if err != nil {
		return err
	}
	defer closeKeys()

	deps := server.Deps{Keys: keys, Metrics: m, Log: log, FailOpen: cfg.Limits.RedisFailOpen, Usage: usage.Discard{}}
	if rdb != nil {
		deps.Limiter = ratelimit.NewRedis(rdb)
		deps.Cache = cache.NewRedis(rdb)
		em := usage.NewEmitter(rdb, 50_000, 500, 200*time.Millisecond, 1_000_000, m.UsageDropped.Inc, log)
		defer func() {
			c, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			em.Close(c)
		}()
		deps.Usage = em
		if cs, ok := keys.(*auth.CachedStore); ok {
			go subscribeInvalidations(ctx, rdb, cs, log)
		}
	} else {
		log.Warn("no Redis configured: limits are per instance, no response cache, no usage events")
		deps.Limiter = ratelimit.NewLocal()
	}
	deps.Ready = func(ctx context.Context) error {
		if rdb != nil {
			if err := rdb.Ping(ctx).Err(); err != nil {
				return fmt.Errorf("redis: %w", err)
			}
		}
		if pingKeys != nil {
			if err := pingKeys(ctx); err != nil {
				return fmt.Errorf("database: %w", err)
			}
		}
		return nil
	}

	srv := server.New(st, deps)
	if *configPath != "" {
		go watchConfig(ctx, *configPath, srv, m, log)
	}

	httpSrv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: cfg.Server.ReadHeaderTimeout,
		IdleTimeout:       120 * time.Second,
	}
	if addr := os.Getenv("SLUICE_DEBUG_LISTEN"); addr != "" {
		// pprof on a separate, private listener; never expose it publicly.
		go func() {
			log.Info("debug listener (pprof)", "addr", addr)
			dbg := &http.Server{Addr: addr, Handler: http.DefaultServeMux, ReadHeaderTimeout: 10 * time.Second}
			if err := dbg.ListenAndServe(); err != nil {
				log.Error("debug listener stopped", "err", err)
			}
		}()
	}
	errc := make(chan error, 1)
	go func() {
		log.Info("gateway listening", "addr", cfg.Listen, "version", version, "routes", st.Router.Aliases())
		errc <- httpSrv.ListenAndServe()
	}()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	log.Info("shutting down: draining in-flight requests", "timeout", cfg.Server.ShutdownTimeout)
	sctx, cancel := context.WithTimeout(context.Background(), cfg.Server.ShutdownTimeout)
	defer cancel()
	if err := httpSrv.Shutdown(sctx); err != nil && !errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return nil
}

// buildKeys returns the key store: the database (cached) if configured, otherwise
// the keys file.
func buildKeys(ctx context.Context, cfg *config.Config) (auth.Store, func(), func(context.Context) error, error) {
	if cfg.DatabaseURL != "" {
		pg, err := auth.NewPostgresStore(ctx, cfg.DatabaseURL)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("database: %w", err)
		}
		return auth.NewCachedStore(pg, time.Minute, 10*time.Second, 100_000), pg.Close, pg.Ping, nil
	}
	if cfg.KeysFile == "" {
		return nil, nil, nil, errors.New("set database_url (control plane) or keys_file (standalone)")
	}
	st, err := auth.LoadStatic(cfg.KeysFile)
	if err != nil {
		return nil, nil, nil, err
	}
	return st, func() {}, nil, nil
}

// subscribeInvalidations drops cached keys when the control plane changes them, so a
// revoked key stops working immediately instead of after the cache TTL.
func subscribeInvalidations(ctx context.Context, rdb *redis.Client, cs *auth.CachedStore, log *slog.Logger) {
	for ctx.Err() == nil {
		sub := rdb.Subscribe(ctx, InvalidateChannel)
		// After a (re)connect anything may have changed while we were away.
		cs.Invalidate("")
		for msg := range sub.Channel() {
			if msg.Payload == "*" {
				cs.Invalidate("")
			} else {
				cs.Invalidate(msg.Payload)
			}
		}
		sub.Close()
		if ctx.Err() == nil {
			log.Warn("key invalidation subscription lost, reconnecting")
			time.Sleep(time.Second)
		}
	}
}

// watchConfig reloads the config file when it changes. Polling the modification time
// works the same on every platform and with Kubernetes ConfigMap symlink swaps.
func watchConfig(ctx context.Context, path string, srv *server.Server, m *metrics.Registry, log *slog.Logger) {
	last := modTime(path)
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		mt := modTime(path)
		if mt.Equal(last) {
			continue
		}
		last = mt
		cfg, err := config.Load(path)
		if err != nil {
			log.Error("config reload failed, keeping the previous config", "err", err)
			continue
		}
		st, err := server.BuildState(cfg, m)
		if err != nil {
			log.Error("config reload failed, keeping the previous config", "err", err)
			continue
		}
		srv.SetState(st)
		log.Info("config reloaded", "routes", st.Router.Aliases())
	}
}

func modTime(path string) time.Time {
	fi, err := os.Stat(path)
	if err != nil {
		return time.Time{}
	}
	return fi.ModTime()
}
