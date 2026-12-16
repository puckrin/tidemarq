package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"

	"github.com/tidemarq/tidemarq/internal/api"
	"github.com/tidemarq/tidemarq/internal/audit"
	"github.com/tidemarq/tidemarq/internal/auth"
	"github.com/tidemarq/tidemarq/internal/config"
	"github.com/tidemarq/tidemarq/internal/conflicts"
	"github.com/tidemarq/tidemarq/internal/db"
	"github.com/tidemarq/tidemarq/internal/engine"
	"github.com/tidemarq/tidemarq/internal/jobs"
	"github.com/tidemarq/tidemarq/internal/manifest"
	"github.com/tidemarq/tidemarq/internal/mounts"
	"github.com/tidemarq/tidemarq/internal/versions"
	"github.com/tidemarq/tidemarq/internal/watch"
	"github.com/tidemarq/tidemarq/internal/ws"
	"github.com/tidemarq/tidemarq/migrations"
)

func main() {
	configPath := flag.String("config", "", "path to config file (default: TIDEMARQ_CONFIG env var or tidemarq.yaml)")
	flag.Parse()

	if *configPath == "" {
		if v := os.Getenv("TIDEMARQ_CONFIG"); v != "" {
			*configPath = v
		}
	}

	if err := run(*configPath); err != nil {
		log.Fatalf("fatal: %v", err)
	}
}

func run(configPath string) error {
	cfg, err := config.Load(configPath)
	if err != nil {
		return fmt.Errorf("loading config: %w", err)
	}

	if err := config.EnsureJWTSecret(cfg); err != nil {
		return fmt.Errorf("ensuring jwt secret: %w", err)
	}
	if err := config.EnsureCredentialSecret(cfg); err != nil {
		return fmt.Errorf("ensuring credentials secret: %w", err)
	}

	database, err := db.Open(cfg.Database.Path)
	if err != nil {
		return fmt.Errorf("opening database: %w", err)
	}
	defer database.Close()

	if err := database.Migrate(migrations.FS); err != nil {
		return fmt.Errorf("running migrations: %w", err)
	}

	if err := seedAdmin(database, cfg); err != nil {
		return fmt.Errorf("seeding admin: %w", err)
	}

	// Derive storage directories from the database path.
	dataDir := filepath.Dir(cfg.Database.Path)
	versionsDir := filepath.Join(dataDir, "versions")

	watcher, err := watch.New()
	if err != nil {
		return fmt.Errorf("creating file watcher: %w", err)
	}

	hub := ws.New()
	authSvc := auth.NewService(cfg.Auth.JWTSecret, cfg.Auth.JWTTTL)
	manifestStore := manifest.New(database)
	syncEngine := engine.New(manifestStore)
	conflictsSvc := conflicts.New(database)
	versionsSvc := versions.New(database, versionsDir)
	mountsSvc := mounts.New(database, cfg.Credentials.AESSecret)
	versionsSvc.ConfigureMounts(mountsSvc, filepath.Join(dataDir, "quarantine"))
	auditSvc := audit.New(database)
	conflictsSvc.OnDetected(func(ctx context.Context, c *db.Conflict) {
		name := ""
		if j, err := database.GetJobByID(ctx, c.JobID); err == nil {
			name = j.Name
		}
		msg := "Conflict detected — waiting for you to resolve it"
		if c.Strategy != "ask-user" {
			msg = "Conflict detected — resolved automatically (" + c.Strategy + ")"
		}
		auditSvc.LogJob(ctx, c.JobID, name, "system", "conflict_detected", msg, c.RelPath)
	})
	jobsSvc := jobs.New(database, syncEngine, hub, watcher, versionsSvc, conflictsSvc, mountsSvc, auditSvc)

	if err := jobsSvc.Start(context.Background()); err != nil {
		return fmt.Errorf("starting job service: %w", err)
	}
	defer jobsSvc.Stop()

	srv := api.NewServer(cfg, database, authSvc, jobsSvc, hub, conflictsSvc, versionsSvc, mountsSvc, auditSvc)

	log.Printf("tidemarq %s starting — https://localhost:%d", api.Version, cfg.Server.HTTPSPort)
	return srv.Run()
}

func seedAdmin(database *db.DB, cfg *config.Config) error {
	count, err := database.UserCount(context.Background())
	if err != nil {
		return err
	}
	if count > 0 {
		return nil
	}

	if cfg.Admin.Password == "" {
		return fmt.Errorf("no admin account exists and admin.password is not set: " +
			"set TIDEMARQ_ADMIN_PASSWORD (or admin.password in the config file) " +
			"to a value of at least 8 characters before first start")
	}
	if len(cfg.Admin.Password) < 8 {
		return fmt.Errorf("admin.password must be at least 8 characters (got %d)", len(cfg.Admin.Password))
	}
	// Refuse the well-known seeded default documented in older README and
	// docker-compose examples. Anyone deploying with this value loses a
	// first-mover race to the /auth/change-password endpoint — see security
	// review H2 (project-review 2026-12-08).
	if cfg.Admin.Password == "admin123" {
		return fmt.Errorf("admin.password must not be the documented default 'admin123': " +
			"pick a strong unique password and set TIDEMARQ_ADMIN_PASSWORD")
	}

	log.Printf("no users found — creating default admin account (%q)", cfg.Admin.Username)

	hash, err := auth.HashPassword(cfg.Admin.Password)
	if err != nil {
		return err
	}

	// Force the seeded admin to change its password on first login so even
	// an operator-set bootstrap value cannot remain in use indefinitely.
	_, err = database.CreateUser(context.Background(), cfg.Admin.Username, hash, "admin", true)
	return err
}
