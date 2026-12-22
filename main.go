// agende schedules posts on one Mastodon instance. The instance stores and
// publishes them; this app keeps sessions, settings and an audit log. See README.md.
package main

import (
	"context"
	"embed"
	"flag"
	"fmt"
	"html/template"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"
	_ "time/tzdata" // the runtime image has no zoneinfo

	"github.com/redis/go-redis/v9"

	"gitlab.gutocarvalho.net/open/base/goweb/logkit"
	"gitlab.gutocarvalho.net/open/base/goweb/metrics"
)

//go:embed templates/*.html
var templateFS embed.FS

//go:embed assets
var assetFS embed.FS

const drainTimeout = 100 * time.Second

type config struct {
	listen        string
	baseURL       string
	instance      string
	domain        string
	clientID      string
	clientSecret  string
	encryptionKey string
	lang          string
	timezone      string
	markdown      bool
	localOnly     bool
	expiring      bool
	maxUpload     int64
	dbHost        string
	dbPort        string
	dbUser        string
	dbPassword    string
	dbName        string
	dbSSLMode     string
	redisAddr     string
	redisPassword string
	// Delegation is on when all three are set. It uses its own OAuth app, because
	// Mastodon reuses one token per account and app: signing out would revoke it.
	delegationClientID     string
	delegationClientSecret string
	delegationKey          string

	metrics metrics.Config // the /metrics listener; off when empty
}

func (c config) delegation() bool { return c.delegationKey != "" }

func env(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func loadConfig() (config, error) {
	c := config{
		listen:        env("AGENDE_LISTEN", ":8080"),
		baseURL:       strings.TrimRight(os.Getenv("AGENDE_BASE_URL"), "/"),
		instance:      strings.TrimRight(os.Getenv("AGENDE_INSTANCE"), "/"),
		clientID:      os.Getenv("AGENDE_CLIENT_ID"),
		clientSecret:  os.Getenv("AGENDE_CLIENT_SECRET"),
		encryptionKey: os.Getenv("AGENDE_ENCRYPTION_KEY"),
		lang:          env("AGENDE_LANG", "en"),
		timezone:      env("AGENDE_TIMEZONE", "UTC"),
		markdown:      os.Getenv("AGENDE_MARKDOWN") == "true",
		localOnly:     os.Getenv("AGENDE_LOCAL_ONLY") == "true",
		expiring:      os.Getenv("AGENDE_EXPIRING") == "true",
		dbHost:        os.Getenv("AGENDE_DB_HOST"),
		dbPort:        env("AGENDE_DB_PORT", "5432"),
		dbUser:        env("AGENDE_DB_USER", "agende"),
		dbPassword:    os.Getenv("AGENDE_DB_PASSWORD"),
		dbName:        env("AGENDE_DB_NAME", "agende"),
		dbSSLMode:     env("AGENDE_DB_SSLMODE", "prefer"),
		redisAddr:     os.Getenv("AGENDE_REDIS_ADDR"),
		redisPassword: os.Getenv("AGENDE_REDIS_PASSWORD"),

		delegationClientID:     os.Getenv("AGENDE_DELEGATION_CLIENT_ID"),
		delegationClientSecret: os.Getenv("AGENDE_DELEGATION_CLIENT_SECRET"),
		delegationKey:          os.Getenv("AGENDE_DELEGATION_KEY"),
	}
	c.metrics.Listen = os.Getenv("AGENDE_METRICS_LISTEN")
	if c.metrics.Check() != nil {
		return c, fmt.Errorf("AGENDE_METRICS_LISTEN must be host:port or :port, got %q", c.metrics.Listen)
	}
	mb, err := strconv.Atoi(env("AGENDE_MAX_UPLOAD_MB", "100"))
	if err != nil || mb < 1 {
		return c, fmt.Errorf("AGENDE_MAX_UPLOAD_MB must be a positive number")
	}
	c.maxUpload = int64(mb) << 20
	if u, err := url.Parse(c.instance); err != nil || u.Scheme != "https" || u.Host == "" {
		return c, fmt.Errorf("AGENDE_INSTANCE must be a URL like https://example.social")
	} else {
		c.domain = u.Host
	}
	if u, err := url.Parse(c.baseURL); err != nil || u.Scheme != "https" || u.Host == "" {
		return c, fmt.Errorf("AGENDE_BASE_URL must be an https URL")
	}
	if _, err := time.LoadLocation(c.timezone); err != nil {
		return c, fmt.Errorf("AGENDE_TIMEZONE: %w", err)
	}
	switch {
	case c.clientID == "" || c.clientSecret == "":
		return c, fmt.Errorf("AGENDE_CLIENT_ID and AGENDE_CLIENT_SECRET are required")
	case len(c.encryptionKey) < 32:
		return c, fmt.Errorf("AGENDE_ENCRYPTION_KEY must have at least 32 characters")
	case c.dbHost == "" || c.dbPassword == "":
		return c, fmt.Errorf("AGENDE_DB_HOST and AGENDE_DB_PASSWORD are required")
	case c.redisAddr == "":
		return c, fmt.Errorf("AGENDE_REDIS_ADDR is required")
	}
	set := 0
	for _, v := range []string{c.delegationClientID, c.delegationClientSecret, c.delegationKey} {
		if v != "" {
			set++
		}
	}
	switch {
	case set != 0 && set != 3:
		return c, fmt.Errorf("delegation needs AGENDE_DELEGATION_CLIENT_ID, AGENDE_DELEGATION_CLIENT_SECRET and AGENDE_DELEGATION_KEY together")
	case set == 3 && len(c.delegationKey) < 32:
		return c, fmt.Errorf("AGENDE_DELEGATION_KEY must have at least 32 characters")
	case set == 3 && c.delegationKey == c.encryptionKey:
		return c, fmt.Errorf("AGENDE_DELEGATION_KEY must differ from AGENDE_ENCRYPTION_KEY")
	case set == 3 && c.delegationClientID == c.clientID:
		return c, fmt.Errorf("delegation needs its own OAuth app: AGENDE_DELEGATION_CLIENT_ID must differ from AGENDE_CLIENT_ID")
	}
	return c, nil
}

func main() {
	healthcheck := flag.Bool("healthcheck", false, "probe the local server and exit")
	flag.Parse()
	if *healthcheck {
		resp, err := http.Get("http://127.0.0.1" + env("AGENDE_LISTEN", ":8080") + "/healthz")
		if err != nil || resp.StatusCode != http.StatusOK {
			os.Exit(1)
		}
		return
	}
	logkit.Init("agende", version) // one JSON object per line from here on
	cfg, err := loadConfig()
	if err != nil {
		logkit.Fatal(err)
	}
	ctx := context.Background()
	auditBox, err := newBox(cfg.encryptionKey, "audit")
	if err != nil {
		logkit.Fatal(err)
	}
	tokenBox, err := newBox(cfg.encryptionKey, "session-token")
	if err != nil {
		logkit.Fatal(err)
	}
	db, err := openStore(ctx, cfg, auditBox)
	if err != nil {
		logkit.Fatal(err)
	}
	if cfg.delegation() {
		if db.delegationBox, err = newBox(cfg.delegationKey, "delegation-token"); err != nil {
			logkit.Fatal(err)
		}
	}
	if err := db.check(ctx); err != nil {
		logkit.Fatal(fmt.Errorf("database: %w (was schema.sql applied?)", err))
	}
	rdb := redis.NewClient(&redis.Options{Addr: cfg.redisAddr, Password: cfg.redisPassword})
	if err := rdb.Ping(ctx).Err(); err != nil {
		logkit.Fatal(fmt.Errorf("redis: %w", err))
	}
	tmpl, err := parseTemplates()
	if err != nil {
		logkit.Fatal(err)
	}
	api := &mastodon{
		base:   cfg.instance,
		client: &http.Client{Timeout: 15 * time.Second},
		upload: &http.Client{Timeout: 5 * time.Minute},
	}
	s := newServer(cfg, tmpl, api, db, &sessions{rdb: rdb, box: tokenBox}, rdb)
	go func() {
		for range time.Tick(time.Minute) {
			s.sessions.sweep(ctx, s.revokeToken)
		}
	}()
	log.Printf("agende %s listening on %s for %s (delegation %t)", version, cfg.listen, cfg.domain, cfg.delegation())
	s.probes.Check("valkey", func(ctx context.Context) error { return rdb.Ping(ctx).Err() })
	s.probes.Check("database", db.pool.Ping)
	// A rollout must not cut a series in the middle: terminationGracePeriodSeconds covers it.
	s.probes.Finish(drainTimeout)
	m := s.newMetrics()
	m.Health(health(map[string]func(context.Context) error{
		"database": db.pool.Ping,
		"valkey":   func(ctx context.Context) error { return rdb.Ping(ctx).Err() },
	}))
	srv := &http.Server{
		Addr:              cfg.listen,
		Handler:           m.HTTP(s.routes()),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       5 * time.Minute,
		WriteTimeout:      15 * time.Minute,
		IdleTimeout:       60 * time.Second,
	}
	stop, cancel := signal.NotifyContext(ctx, syscall.SIGTERM, syscall.SIGINT)
	defer cancel()
	if err := m.Start(stop, cfg.metrics.Listen); err != nil {
		logkit.Fatal(err)
	}
	if err := s.probes.Serve(stop, srv); err != nil { // returns after the requests in flight end
		logkit.Fatal(err)
	}
}

func parseTemplates() (*template.Template, error) {
	return template.New("").Funcs(template.FuncMap{
		"inc": func(i int) int { return i + 1 },
	}).ParseFS(templateFS, "templates/*.html")
}
