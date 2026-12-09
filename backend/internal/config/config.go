package config

import (
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/viper"
)

type Config struct {
	Server      ServerConfig      `mapstructure:"server"`
	Database    DatabaseConfig    `mapstructure:"database"`
	TLS         TLSConfig         `mapstructure:"tls"`
	Auth        AuthConfig        `mapstructure:"auth"`
	Admin       AdminConfig       `mapstructure:"admin"`
	Credentials CredentialsConfig `mapstructure:"credentials"`
}

type ServerConfig struct {
	HTTPPort  int    `mapstructure:"http_port"`
	HTTPSPort int    `mapstructure:"https_port"`
	DataDir   string `mapstructure:"data_dir"`
	StaticDir string `mapstructure:"static_dir"`
}

type DatabaseConfig struct {
	Path string `mapstructure:"path"`
}

type TLSConfig struct {
	CertFile string `mapstructure:"cert_file"`
	KeyFile  string `mapstructure:"key_file"`
}

type AuthConfig struct {
	JWTSecret       string          `mapstructure:"jwt_secret"`
	JWTTTL          time.Duration   `mapstructure:"jwt_ttl"`
	LoginRateLimit  LoginRateLimit  `mapstructure:"login_rate_limit"`
}

// LoginRateLimit bounds how aggressively the /auth/login endpoint accepts
// repeat attempts from a single IP. The defaults (5 per minute) slow a
// password-spray without rejecting a legitimate operator fat-fingering a
// password; raise MaxAttempts to a large value in e2e environments where
// the suite logs in repeatedly from 127.0.0.1.
type LoginRateLimit struct {
	MaxAttempts int           `mapstructure:"max_attempts"`
	Window      time.Duration `mapstructure:"window"`
}

type AdminConfig struct {
	Username string `mapstructure:"username"`
	Password string `mapstructure:"password"`
}

// CredentialsConfig holds the secret used to derive the AES-256 key that
// encrypts stored mount credentials. It is distinct from Auth.JWTSecret so
// that rotating the JWT signing key does not render encrypted blobs
// unrecoverable, and so a compromise of one secret does not automatically
// compromise the other.
type CredentialsConfig struct {
	AESSecret string `mapstructure:"aes_secret"`
}

func Load(path string) (*Config, error) {
	v := viper.New()

	v.SetDefault("server.http_port", 8716)
	v.SetDefault("server.https_port", 8717)
	v.SetDefault("server.data_dir", "/data")
	v.SetDefault("server.static_dir", "/app/frontend/dist")
	v.SetDefault("database.path", "/data/tidemarq.db")
	v.SetDefault("tls.cert_file", "/data/certs/server.crt")
	v.SetDefault("tls.key_file", "/data/certs/server.key")
	v.SetDefault("auth.jwt_secret", "")
	v.SetDefault("auth.jwt_ttl", 24*time.Hour)
	v.SetDefault("auth.login_rate_limit.max_attempts", 5)
	v.SetDefault("auth.login_rate_limit.window", time.Minute)
	v.SetDefault("credentials.aes_secret", "")
	v.SetDefault("admin.username", "admin")
	// No compiled-in default password. Operators must set admin.password in
	// the config file or TIDEMARQ_ADMIN_PASSWORD; seedAdmin refuses to start
	// otherwise. See cmd/tidemarq/main.go:seedAdmin.
	v.SetDefault("admin.password", "")

	if path != "" {
		v.SetConfigFile(path)
		if err := v.ReadInConfig(); err != nil {
			return nil, fmt.Errorf("reading config: %w", err)
		}
	}

	v.SetEnvPrefix("TIDEMARQ")
	v.SetEnvKeyReplacer(strings.NewReplacer(".", "_"))
	v.AutomaticEnv()

	var cfg Config
	if err := v.Unmarshal(&cfg); err != nil {
		return nil, fmt.Errorf("unmarshaling config: %w", err)
	}

	return &cfg, nil
}

// EnsureJWTSecret guarantees cfg.Auth.JWTSecret is set to a non-empty value.
// If the config/env already provides one it is used unchanged.
// Otherwise the secret is loaded from (or generated and saved to)
// <data_dir>/.jwt_secret so it survives restarts without user intervention.
func EnsureJWTSecret(cfg *Config) error {
	if cfg.Auth.JWTSecret != "" {
		return nil
	}

	secretFile := filepath.Join(cfg.Server.DataDir, ".jwt_secret")

	data, err := os.ReadFile(secretFile)
	if err == nil {
		cfg.Auth.JWTSecret = strings.TrimSpace(string(data))
		return nil
	}
	if !os.IsNotExist(err) {
		return fmt.Errorf("reading jwt secret file: %w", err)
	}

	// Generate a new 32-byte random secret and persist it.
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return fmt.Errorf("generating jwt secret: %w", err)
	}
	secret := base64.StdEncoding.EncodeToString(raw)

	if err := os.MkdirAll(cfg.Server.DataDir, 0o700); err != nil {
		return fmt.Errorf("creating data dir: %w", err)
	}
	if err := os.WriteFile(secretFile, []byte(secret+"\n"), 0o600); err != nil {
		return fmt.Errorf("writing jwt secret file: %w", err)
	}

	cfg.Auth.JWTSecret = secret
	return nil
}

// EnsureCredentialSecret guarantees cfg.Credentials.AESSecret is set to a
// non-empty value. Resolution order:
//
//  1. An explicit value in the config or TIDEMARQ_CREDENTIALS_AES_SECRET env.
//  2. <data_dir>/.crypt_secret, if present.
//  3. Back-compat: <data_dir>/.jwt_secret, if present and .crypt_secret is
//     not — migrates the JWT secret into .crypt_secret so existing encrypted
//     mount credentials remain decryptable after the split. Operators can then
//     rotate the JWT secret safely.
//  4. A newly generated 32-byte random secret, persisted to .crypt_secret.
//
// Must be called after EnsureJWTSecret so the back-compat path can see the
// legacy secret file.
func EnsureCredentialSecret(cfg *Config) error {
	if cfg.Credentials.AESSecret != "" {
		return nil
	}

	cryptFile := filepath.Join(cfg.Server.DataDir, ".crypt_secret")

	data, err := os.ReadFile(cryptFile)
	if err == nil {
		cfg.Credentials.AESSecret = strings.TrimSpace(string(data))
		return nil
	}
	if !os.IsNotExist(err) {
		return fmt.Errorf("reading credentials secret file: %w", err)
	}

	// Back-compat: adopt the JWT secret as the credential secret on first
	// upgrade. Before this split the two shared a value, so this keeps
	// previously-encrypted mount blobs readable.
	legacyFile := filepath.Join(cfg.Server.DataDir, ".jwt_secret")
	if legacyData, legacyErr := os.ReadFile(legacyFile); legacyErr == nil {
		legacy := strings.TrimSpace(string(legacyData))
		if legacy != "" {
			if err := os.MkdirAll(cfg.Server.DataDir, 0o700); err != nil {
				return fmt.Errorf("creating data dir: %w", err)
			}
			if err := os.WriteFile(cryptFile, []byte(legacy+"\n"), 0o600); err != nil {
				return fmt.Errorf("writing credentials secret file: %w", err)
			}
			cfg.Credentials.AESSecret = legacy
			return nil
		}
	}

	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return fmt.Errorf("generating credentials secret: %w", err)
	}
	secret := base64.StdEncoding.EncodeToString(raw)

	if err := os.MkdirAll(cfg.Server.DataDir, 0o700); err != nil {
		return fmt.Errorf("creating data dir: %w", err)
	}
	if err := os.WriteFile(cryptFile, []byte(secret+"\n"), 0o600); err != nil {
		return fmt.Errorf("writing credentials secret file: %w", err)
	}

	cfg.Credentials.AESSecret = secret
	return nil
}
