package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func clearEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{
		"PORT", "LOG_LEVEL", "ENV", "DB_HOST", "DB_PORT", "DB_USER",
		"DB_PASSWORD", "DB_PASSWORD_FILE", "DB_NAME", "DB_SSLMODE",
		"CORS_ALLOWED_ORIGINS", "PURGE_AFTER_DAYS",
		"AUTHENTIK_ISSUER", "AUTHENTIK_ISSUER_URL", "AUTHENTIK_CLIENT_ID",
		"AUTHENTIK_CLIENT_ID_FILE", "AUTHENTIK_CLIENT_SECRET",
		"AUTHENTIK_CLIENT_SECRET_FILE", "AUTHENTIK_REDIRECT_URL",
		"AUTHENTIK_REDIRECT_URI", "OIDC_ISSUER_URL", "OIDC_CLIENT_ID",
		"OIDC_CLIENT_ID_FILE", "OIDC_CLIENT_SECRET", "OIDC_CLIENT_SECRET_FILE",
		"OIDC_REDIRECT_URI", "SESSION_SECRET", "SESSION_SECRET_FILE",
		"GOOGLE_CLIENT_ID", "GOOGLE_CLIENT_ID_FILE", "GOOGLE_CLIENT_SECRET",
		"GOOGLE_CLIENT_SECRET_FILE", "GOOGLE_REDIRECT_URL", "GOOGLE_REDIRECT_URI",
		"GOOGLE_SYNC_DRY_RUN", "GOOGLE_PHOTO_SYNC_ENABLED", "TOKEN_ENCRYPTION_KEY", "TOKEN_ENCRYPTION_KEY_FILE",
	} {
		t.Setenv(k, "")
	}
	t.Setenv("AUTH_DISABLED", "true")
}

func TestEnvHelpers(t *testing.T) {
	t.Setenv("CONTACTS_TEST_GET", "value")
	if got := getEnv("CONTACTS_TEST_GET", "fallback"); got != "value" {
		t.Fatalf("getEnv = %q", got)
	}
	t.Setenv("CONTACTS_TEST_GET", "")
	if got := getEnv("CONTACTS_TEST_GET", "fallback"); got != "fallback" {
		t.Fatalf("getEnv fallback = %q", got)
	}
	if got := parseOrigins("https://a.example, https://b.example"); len(got) != 2 {
		t.Fatalf("parseOrigins = %+v", got)
	}
	t.Setenv("CONTACTS_TEST_PRIMARY", "")
	t.Setenv("CONTACTS_TEST_SECONDARY", "second")
	if got := firstEnv("CONTACTS_TEST_PRIMARY", "CONTACTS_TEST_SECONDARY"); got != "second" {
		t.Fatalf("firstEnv = %q, want second", got)
	}
	t.Setenv("CONTACTS_TEST_BOOL", "")
	if !getEnvBool("CONTACTS_TEST_BOOL", true) {
		t.Fatal("unset bool did not use fallback")
	}
	t.Setenv("CONTACTS_TEST_BOOL", "invalid")
	if getEnvBool("CONTACTS_TEST_BOOL", false) != false {
		t.Fatal("invalid bool did not use fallback")
	}
	t.Setenv("CONTACTS_TEST_BOOL", "1")
	if !getEnvBool("CONTACTS_TEST_BOOL", false) {
		t.Fatal("true bool parse failed")
	}
	t.Setenv("CONTACTS_TEST_BOOL", "0")
	if getEnvBool("CONTACTS_TEST_BOOL", true) {
		t.Fatal("false bool parse failed")
	}
}

func TestLoadAppliesDefaults(t *testing.T) {
	clearEnv(t)
	t.Setenv("DB_HOST", "localhost")
	t.Setenv("DB_USER", "app")
	t.Setenv("DB_PASSWORD", "secret")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Port != "8080" {
		t.Errorf("Port = %q, want 8080", cfg.Port)
	}
	if cfg.DBName != "postgres" {
		t.Errorf("DBName = %q, want postgres", cfg.DBName)
	}
	if cfg.PurgeAfterDays != 30 {
		t.Errorf("PurgeAfterDays = %d, want 30", cfg.PurgeAfterDays)
	}
	if len(cfg.CORSAllowedOrigins) != 2 {
		t.Errorf("CORSAllowedOrigins = %v, want 2 defaults", cfg.CORSAllowedOrigins)
	}
}

func TestGooglePhotoSyncConfig(t *testing.T) {
	for _, tc := range []struct {
		value   string
		enabled bool
		invalid bool
	}{
		{"", false, false},
		{"false", false, false},
		{"true", true, false},
		{"invalid", false, true},
	} {
		t.Run(tc.value, func(t *testing.T) {
			clearEnv(t)
			t.Setenv("DB_HOST", "localhost")
			t.Setenv("DB_USER", "app")
			t.Setenv("DB_PASSWORD", "secret")
			t.Setenv("GOOGLE_PHOTO_SYNC_ENABLED", tc.value)
			cfg, err := Load()
			if tc.invalid {
				if err == nil || !strings.Contains(err.Error(), "GOOGLE_PHOTO_SYNC_ENABLED") {
					t.Fatalf("error = %v, want invalid photo sync setting", err)
				}
				return
			}
			if err != nil || cfg.GooglePhotoSyncEnabled != tc.enabled {
				t.Fatalf("enabled = %t, error = %v; want %t", cfg.GooglePhotoSyncEnabled, err, tc.enabled)
			}
		})
	}
}

func TestLoadFailsWithoutRequired(t *testing.T) {
	clearEnv(t)
	t.Setenv("DB_PASSWORD", "secret")
	if _, err := Load(); err == nil {
		t.Fatal("expected error for missing DB_HOST/DB_USER")
	}
}

func TestLoadFailsWithoutPassword(t *testing.T) {
	clearEnv(t)
	t.Setenv("DB_HOST", "localhost")
	t.Setenv("DB_USER", "app")
	if _, err := Load(); err == nil {
		t.Fatal("expected error when no password provided")
	}
}

func TestPasswordFileTakesPrecedence(t *testing.T) {
	clearEnv(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "pw")
	if err := os.WriteFile(path, []byte("filesecret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DB_HOST", "localhost")
	t.Setenv("DB_USER", "app")
	t.Setenv("DB_PASSWORD", "envsecret")
	t.Setenv("DB_PASSWORD_FILE", path)

	cfg, err := Load()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.DBPassword != "filesecret" {
		t.Errorf("DBPassword = %q, want filesecret", cfg.DBPassword)
	}
}

func TestInvalidPurgeAfterDays(t *testing.T) {
	clearEnv(t)
	t.Setenv("DB_HOST", "localhost")
	t.Setenv("DB_USER", "app")
	t.Setenv("DB_PASSWORD", "secret")
	t.Setenv("PURGE_AFTER_DAYS", "-1")
	if _, err := Load(); err == nil {
		t.Fatal("expected error for negative PURGE_AFTER_DAYS")
	}
}

func TestDatabaseURL(t *testing.T) {
	cfg := Config{
		DBUser: "u", DBPassword: "p", DBHost: "h",
		DBPort: "5432", DBName: "postgres", DBSSLMode: "disable",
	}
	want := "postgres" + "://u:p@h:5432/postgres?sslmode=disable"
	if got := cfg.DatabaseURL(); got != want {
		t.Errorf("DatabaseURL() = %q, want %q", got, want)
	}
}

func TestIsProduction(t *testing.T) {
	for _, env := range []string{"production", "PROD", "prod"} {
		if !(Config{Env: env}).IsProduction() {
			t.Errorf("Env %q should be production", env)
		}
	}
	if (Config{Env: "development"}).IsProduction() {
		t.Error("development should not be production")
	}
}

func TestLoadIgnoresAuthentikSecretFilesWithoutIssuer(t *testing.T) {
	clearEnv(t)
	t.Setenv("DB_HOST", "localhost")
	t.Setenv("DB_USER", "app")
	t.Setenv("DB_PASSWORD", "secret")
	// Docker Compose always passes these, backed by /dev/null when SSO is unused.
	t.Setenv("AUTHENTIK_CLIENT_ID_FILE", "/dev/null")
	t.Setenv("AUTHENTIK_CLIENT_SECRET_FILE", "/dev/null")
	t.Setenv("SESSION_SECRET_FILE", "/dev/null")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.AuthentikIssuer != "" || cfg.AuthentikClientID != "" || cfg.AuthentikSecret != "" {
		t.Errorf("expected Authentik to be disabled, got %#v", cfg)
	}
}

func TestLoadFailsWithInlineAuthentikSecretOnly(t *testing.T) {
	clearEnv(t)
	t.Setenv("DB_HOST", "localhost")
	t.Setenv("DB_USER", "app")
	t.Setenv("DB_PASSWORD", "secret")
	t.Setenv("AUTHENTIK_CLIENT_SECRET", "inline-secret")

	if _, err := Load(); err == nil {
		t.Fatal("expected error when only an inline client secret is set")
	}
}

func TestLoadAuthentikConfigurationUsesSecretFiles(t *testing.T) {
	clearEnv(t)
	dir := t.TempDir()
	clientIDPath := filepath.Join(dir, "client-id")
	clientSecretPath := filepath.Join(dir, "client-secret")
	sessionPath := filepath.Join(dir, "session")
	for path, value := range map[string]string{
		clientIDPath: "client-id\n", clientSecretPath: "client-secret\n",
		sessionPath: "01234567890123456789012345678901\n",
	} {
		if err := os.WriteFile(path, []byte(value), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("DB_HOST", "localhost")
	t.Setenv("DB_USER", "app")
	t.Setenv("DB_PASSWORD", "secret")
	t.Setenv("AUTHENTIK_ISSUER", "https://auth.example/")
	t.Setenv("AUTHENTIK_CLIENT_ID_FILE", clientIDPath)
	t.Setenv("AUTHENTIK_CLIENT_SECRET_FILE", clientSecretPath)
	t.Setenv("AUTHENTIK_REDIRECT_URL", "https://contacts.example/auth/callback")
	t.Setenv("SESSION_SECRET_FILE", sessionPath)

	cfg, err := Load()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.AuthentikClientID != "client-id" || cfg.AuthentikSecret != "client-secret" {
		t.Fatalf("unexpected Authentik credentials: %#v", cfg)
	}
}

func TestLoadFailsWithPartialGoogleSyncConfiguration(t *testing.T) {
	clearEnv(t)
	t.Setenv("DB_HOST", "localhost")
	t.Setenv("DB_USER", "app")
	t.Setenv("DB_PASSWORD", "secret")
	t.Setenv("GOOGLE_CLIENT_ID", "google-client")

	if _, err := Load(); err == nil {
		t.Fatal("expected error when Google sync config is partial")
	}
}

func TestLoadGoogleSyncConfigurationUsesSecretFiles(t *testing.T) {
	clearEnv(t)
	dir := t.TempDir()
	clientIDPath := filepath.Join(dir, "google-client-id")
	clientSecretPath := filepath.Join(dir, "google-client-secret")
	if err := os.WriteFile(clientIDPath, []byte("gid\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(clientSecretPath, []byte("gsecret\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("DB_HOST", "localhost")
	t.Setenv("DB_USER", "app")
	t.Setenv("DB_PASSWORD", "secret")
	t.Setenv("GOOGLE_CLIENT_ID_FILE", clientIDPath)
	t.Setenv("GOOGLE_CLIENT_SECRET_FILE", clientSecretPath)
	t.Setenv("GOOGLE_REDIRECT_URL", "https://contacts.example/api/v1/sync/google/callback")

	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "TOKEN_ENCRYPTION_KEY") {
		t.Fatalf("expected Google sync without a token key to fail, got %v", err)
	}

	keyPath := filepath.Join(dir, "token-key")
	if err := os.WriteFile(keyPath, []byte(strings.Repeat("ab", 32)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TOKEN_ENCRYPTION_KEY_FILE", keyPath)
	cfg, err := Load()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.GoogleClientID != "gid" || cfg.GoogleClientSecret != "gsecret" {
		t.Fatalf("unexpected Google config: %#v", cfg)
	}
	if len(cfg.TokenEncryptionKey) != 32 || cfg.TokenEncryptionKey[0] != 0xab {
		t.Fatalf("unexpected token key: %x", cfg.TokenEncryptionKey)
	}
}

func TestLoadRejectsInvalidTokenKey(t *testing.T) {
	clearEnv(t)
	t.Setenv("DB_HOST", "localhost")
	t.Setenv("DB_USER", "app")
	t.Setenv("DB_PASSWORD", "secret")
	t.Setenv("TOKEN_ENCRYPTION_KEY", "too-short")

	if _, err := Load(); err == nil {
		t.Fatal("expected an invalid TOKEN_ENCRYPTION_KEY to fail")
	}
}

func TestLoadFailsClosedWithoutAuthentication(t *testing.T) {
	clearEnv(t)
	t.Setenv("AUTH_DISABLED", "")
	t.Setenv("DB_HOST", "localhost")
	t.Setenv("DB_USER", "app")
	t.Setenv("DB_PASSWORD", "secret")

	_, err := Load()
	if err == nil || !strings.Contains(err.Error(), "AUTH_DISABLED") {
		t.Fatalf("expected startup without Authentik or AUTH_DISABLED to fail, got %v", err)
	}

	t.Setenv("AUTH_DISABLED", "true")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !cfg.AuthDisabled {
		t.Fatal("expected AuthDisabled")
	}
}

func TestLoadGoogleSyncDryRun(t *testing.T) {
	clearEnv(t)
	t.Setenv("DB_HOST", "localhost")
	t.Setenv("DB_USER", "app")
	t.Setenv("DB_PASSWORD", "secret")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.GoogleSyncDryRun {
		t.Fatal("expected GoogleSyncDryRun to default to false")
	}

	t.Setenv("GOOGLE_SYNC_DRY_RUN", "true")
	cfg, err = Load()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !cfg.GoogleSyncDryRun {
		t.Fatal("expected GoogleSyncDryRun to be true when GOOGLE_SYNC_DRY_RUN=true")
	}
}
