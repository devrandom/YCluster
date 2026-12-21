package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeTempFile(t *testing.T, name, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadConfig(t *testing.T) {
	path := writeTempFile(t, "c.yaml", `
listen: ":4000"
backend:
  url: "http://localhost:8080"
`)
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Listen != ":4000" {
		t.Errorf("Listen = %q; want %q", cfg.Listen, ":4000")
	}
	if cfg.Backend.URL != "http://localhost:8080" {
		t.Errorf("Backend.URL = %q; want %q", cfg.Backend.URL, "http://localhost:8080")
	}
	if err := cfg.Validate(); err != nil {
		t.Errorf("Validate: %v", err)
	}
}

func TestAffinityConfigDefaultsAndOverrides(t *testing.T) {
	cases := []struct {
		name        string
		yaml        string
		wantEnabled bool
		wantSkew    int
	}{
		{
			name:        "unset enables with default skew",
			yaml:        "backend:\n  url: \"http://localhost:8080\"\n",
			wantEnabled: true,
			wantSkew:    DefaultAffinityMaxSkew,
		},
		{
			name:        "explicit disable",
			yaml:        "backend:\n  url: \"http://localhost:8080\"\naffinity: false\n",
			wantEnabled: false,
			wantSkew:    DefaultAffinityMaxSkew,
		},
		{
			name:        "skew override",
			yaml:        "backend:\n  url: \"http://localhost:8080\"\naffinity_max_skew: 4\n",
			wantEnabled: true,
			wantSkew:    4,
		},
		{
			name:        "negative skew clamps to zero",
			yaml:        "backend:\n  url: \"http://localhost:8080\"\naffinity_max_skew: -2\n",
			wantEnabled: true,
			wantSkew:    0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := LoadConfig(writeTempFile(t, "c.yaml", tc.yaml))
			if err != nil {
				t.Fatal(err)
			}
			if got := cfg.AffinityEnabled(); got != tc.wantEnabled {
				t.Errorf("AffinityEnabled() = %v; want %v", got, tc.wantEnabled)
			}
			if got := cfg.AffinitySkew(); got != tc.wantSkew {
				t.Errorf("AffinitySkew() = %d; want %d", got, tc.wantSkew)
			}
		})
	}
}

func TestLoadConfigMissingFile(t *testing.T) {
	_, err := LoadConfig(filepath.Join(t.TempDir(), "does-not-exist.yaml"))
	if err == nil {
		t.Fatal("want error for missing file")
	}
}

func TestLoadConfigMalformed(t *testing.T) {
	// Unclosed flow sequence — unambiguously invalid YAML.
	path := writeTempFile(t, "bad.yaml", "listen: [unclosed\n")
	_, err := LoadConfig(path)
	if err == nil {
		t.Fatal("want error for malformed YAML")
	}
}

func TestLoadConfigUnknownField(t *testing.T) {
	// yaml.v3 ignores unknown fields by default — this test documents that
	// behavior rather than asserting a failure. If we later enable strict
	// mode, flip the expectation.
	path := writeTempFile(t, "extra.yaml", `
listen: ":4000"
backend:
  url: "http://x"
unknown_future_field: 42
`)
	_, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("unexpected error on unknown field: %v", err)
	}
}

func TestValidateMissingListen(t *testing.T) {
	err := Config{Backend: Backend{URL: "http://x"}}.Validate()
	if err == nil || !strings.Contains(err.Error(), "listen") {
		t.Errorf("want listen error, got %v", err)
	}
}

func TestValidateNoSourceSet(t *testing.T) {
	err := Config{Listen: ":4000"}.Validate()
	if err == nil || !strings.Contains(err.Error(), "one of") {
		t.Errorf("want no-source error, got %v", err)
	}
}

func TestValidateMultipleSources(t *testing.T) {
	cfg := Config{
		Listen:   ":4000",
		Backend:  Backend{URL: "http://x"},
		Backends: []Mapping{{Model: "m", APIBase: "http://y"}},
	}
	err := cfg.Validate()
	if err == nil || !strings.Contains(err.Error(), "only one of") {
		t.Errorf("want multi-source error, got %v", err)
	}
}

func TestValidateEtcdMissingPrefix(t *testing.T) {
	cfg := Config{
		Listen: ":4000",
		Etcd:   &EtcdConfig{Endpoints: []string{"http://localhost:2379"}},
	}
	err := cfg.Validate()
	if err == nil || !strings.Contains(err.Error(), "etcd.prefix") {
		t.Errorf("want etcd.prefix error, got %v", err)
	}
}

func TestValidateAcceptsBackends(t *testing.T) {
	cfg := Config{
		Listen:   ":4000",
		Backends: []Mapping{{Model: "m", APIBase: "http://y"}},
	}
	if err := cfg.Validate(); err != nil {
		t.Errorf("Validate: %v", err)
	}
}

func TestValidateAcceptsEtcd(t *testing.T) {
	cfg := Config{
		Listen: ":4000",
		Etcd: &EtcdConfig{
			Endpoints: []string{"http://localhost:2379"},
			Prefix:    "/models/",
		},
	}
	if err := cfg.Validate(); err != nil {
		t.Errorf("Validate: %v", err)
	}
}

func TestValidateEtcdWithoutEndpoints(t *testing.T) {
	// Endpoints is defaulted at source construction; validate only
	// requires prefix.
	cfg := Config{
		Listen: ":4000",
		Etcd:   &EtcdConfig{Prefix: "/models/"},
	}
	if err := cfg.Validate(); err != nil {
		t.Errorf("Validate: %v", err)
	}
}

func TestLoadConfigOrDefaultMissingDefaultPath(t *testing.T) {
	cfg, err := LoadConfigOrDefault(DefaultConfigPath, "", "")
	if err != nil {
		t.Fatalf("missing default config path should fall back to defaults, got %v", err)
	}
	if cfg.Listen != ":4000" {
		t.Errorf("Listen = %q; want %q", cfg.Listen, ":4000")
	}
	if cfg.Backend.URL != "http://localhost:8080" {
		t.Errorf("Backend.URL = %q; want %q", cfg.Backend.URL, "http://localhost:8080")
	}
}

func TestLoadConfigOrDefaultMissingExplicitPathErrors(t *testing.T) {
	path := filepath.Join(t.TempDir(), "does-not-exist.yaml")
	_, err := LoadConfigOrDefault(path, "", "")
	if err == nil {
		t.Fatal("missing explicit config should error")
	}
}

func TestLoadConfigOrDefaultMissingExplicit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing.yaml")
	_, err := LoadConfigOrDefault(path, "", "")
	if err == nil {
		t.Fatal("missing explicit config should error")
	}
}

func TestLoadConfigOrDefaultWithOverrides(t *testing.T) {
	path := writeTempFile(t, "c.yaml", `
listen: ":4000"
backend:
  url: "http://localhost:8080"
`)
	cfg, err := LoadConfigOrDefault(path, ":5000", "http://override:9090")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Listen != ":5000" {
		t.Errorf("Listen = %q; want %q", cfg.Listen, ":5000")
	}
	if cfg.Backend.URL != "http://override:9090" {
		t.Errorf("Backend.URL = %q; want %q", cfg.Backend.URL, "http://override:9090")
	}
	if len(cfg.Backends) != 0 {
		t.Errorf("Backends should be cleared by --backend override")
	}
	if cfg.Etcd != nil {
		t.Errorf("Etcd should be cleared by --backend override")
	}
}

func TestLoadConfigOrDefaultMalformed(t *testing.T) {
	path := writeTempFile(t, "bad.yaml", "listen: [unclosed\n")
	_, err := LoadConfigOrDefault(path, "", "")
	if err == nil {
		t.Fatal("malformed config should error")
	}
}

func TestLoadConfigOrDefaultValidationFails(t *testing.T) {
	path := writeTempFile(t, "invalid.yaml", `
listen: ":4000"
`)
	_, err := LoadConfigOrDefault(path, "", "")
	if err == nil || !strings.Contains(err.Error(), "one of") {
		t.Errorf("validation error expected, got %v", err)
	}
}

// TestLoadConfigOrDefaultAppliesMaxRoutingBodyBytesDefault confirms that
// an unset MaxRoutingBodyBytes is filled in with DefaultMaxRoutingBodyBytes
// (128 MiB). This is the field operators rely on for raising the cap; a
// silent zero would mean the router falls back to the same default but
// in a less observable place (router.maxJSONBodyBytes).
func TestLoadConfigOrDefaultAppliesMaxRoutingBodyBytesDefault(t *testing.T) {
	path := writeTempFile(t, "c.yaml", `
listen: ":4000"
backend:
  url: "http://localhost:8080"
`)
	cfg, err := LoadConfigOrDefault(path, "", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.MaxRoutingBodyBytes != DefaultMaxRoutingBodyBytes {
		t.Errorf("MaxRoutingBodyBytes = %d; want default %d", cfg.MaxRoutingBodyBytes, DefaultMaxRoutingBodyBytes)
	}
}

// TestLoadConfigOrDefaultHonorsMaxRoutingBodyBytes verifies an explicit
// YAML value is preserved through LoadConfigOrDefault.
func TestLoadConfigOrDefaultHonorsMaxRoutingBodyBytes(t *testing.T) {
	path := writeTempFile(t, "c.yaml", `
listen: ":4000"
backend:
  url: "http://localhost:8080"
max_routing_body_bytes: 134217728
`)
	cfg, err := LoadConfigOrDefault(path, "", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.MaxRoutingBodyBytes != 134217728 {
		t.Errorf("MaxRoutingBodyBytes = %d; want 134217728", cfg.MaxRoutingBodyBytes)
	}
}

// TestLoadConfigOrDefaultAppliesMaxMultipartBodyBytesDefault confirms an
// unset MaxMultipartBodyBytes falls back to DefaultMaxMultipartBodyBytes.
func TestLoadConfigOrDefaultAppliesMaxMultipartBodyBytesDefault(t *testing.T) {
	path := writeTempFile(t, "c.yaml", `
listen: ":4000"
backend:
  url: "http://localhost:8080"
`)
	cfg, err := LoadConfigOrDefault(path, "", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.MaxMultipartBodyBytes != DefaultMaxMultipartBodyBytes {
		t.Errorf("MaxMultipartBodyBytes = %d; want default %d", cfg.MaxMultipartBodyBytes, DefaultMaxMultipartBodyBytes)
	}
}

// TestLoadConfigOrDefaultAuthHealthURLDefault confirms an unset
// AuthHealthURL defaults to the colocated auth sidecar. The proxy's
// /healthz depends on this by default.
func TestLoadConfigOrDefaultAuthHealthURLDefault(t *testing.T) {
	path := writeTempFile(t, "c.yaml", `
listen: ":4000"
backend:
  url: "http://localhost:8080"
`)
	cfg, err := LoadConfigOrDefault(path, "", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.AuthHealthURL != DefaultAuthHealthURL {
		t.Errorf("AuthHealthURL = %q; want default %q", cfg.AuthHealthURL, DefaultAuthHealthURL)
	}
}

// TestLoadConfigOrDefaultHonorsAuthHealthURL verifies an explicit YAML
// auth_health_url is preserved through LoadConfigOrDefault.
func TestLoadConfigOrDefaultHonorsAuthHealthURL(t *testing.T) {
	path := writeTempFile(t, "c.yaml", `
listen: ":4000"
backend:
  url: "http://localhost:8080"
auth_health_url: "http://auth.internal:4002/healthz"
`)
	cfg, err := LoadConfigOrDefault(path, "", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.AuthHealthURL != "http://auth.internal:4002/healthz" {
		t.Errorf("AuthHealthURL = %q; want override", cfg.AuthHealthURL)
	}
}

// TestLoadConfigOrDefaultMetricsListen verifies an explicit metrics_listen
// is preserved; empty defaults leave the field empty (metrics on main listener).
func TestLoadConfigOrDefaultMetricsListen(t *testing.T) {
	path := writeTempFile(t, "c.yaml", `
listen: "127.0.0.1:4001"
metrics_listen: ":4010"
backend:
  url: "http://localhost:8080"
`)
	cfg, err := LoadConfigOrDefault(path, "", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Listen != "127.0.0.1:4001" {
		t.Errorf("Listen = %q; want 127.0.0.1:4001", cfg.Listen)
	}
	if cfg.MetricsListen != ":4010" {
		t.Errorf("MetricsListen = %q; want :4010", cfg.MetricsListen)
	}
}

// TestUserModelConcurrencyLimitDefault confirms the per-user, per-model
// cap defaults to 4 when unset and that an explicit 0 disables it.
func TestUserModelConcurrencyLimitDefault(t *testing.T) {
	var cfg Config
	if got := cfg.UserModelConcurrencyLimit(); got != 4 {
		t.Errorf("unset limit = %d; want %d", got, DefaultMaxConcurrentPerUserModel)
	}

	zero := 0
	cfg.MaxConcurrentPerUserModel = &zero
	if got := cfg.UserModelConcurrencyLimit(); got != 0 {
		t.Errorf("explicit zero = %d; want 0 (disabled)", got)
	}

	seven := 7
	cfg.MaxConcurrentPerUserModel = &seven
	if got := cfg.UserModelConcurrencyLimit(); got != 7 {
		t.Errorf("explicit limit = %d; want 7", got)
	}
}

func TestValidateRejectsNegativeUserConcurrencyLimit(t *testing.T) {
	neg := -1
	cfg := Config{
		Listen:                    ":4000",
		Backend:                   Backend{URL: "http://x"},
		MaxConcurrentPerUserModel: &neg,
	}
	err := cfg.Validate()
	if err == nil || !strings.Contains(err.Error(), "max_concurrent_per_user_model") {
		t.Errorf("want max_concurrent_per_user_model error, got %v", err)
	}
}

func TestLoadConfigOrDefaultHonorsUserConcurrencyLimit(t *testing.T) {
	path := writeTempFile(t, "c.yaml", `
listen: ":4000"
backend:
  url: "http://localhost:8080"
max_concurrent_per_user_model: 6
`)
	cfg, err := LoadConfigOrDefault(path, "", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.UserModelConcurrencyLimit() != 6 {
		t.Errorf("limit = %d; want 6", cfg.UserModelConcurrencyLimit())
	}
}

// TestUserModelQueueDepthDefault confirms the per-user, per-model wait
// queue defaults to 4 when unset and that an explicit 0 disables
// queueing (over-cap requests are rejected immediately).
func TestUserModelQueueDepthDefault(t *testing.T) {
	var cfg Config
	if got := cfg.UserModelQueueDepth(); got != 4 {
		t.Errorf("unset queue depth = %d; want %d", got, DefaultMaxQueuedPerUserModel)
	}

	zero := 0
	cfg.MaxQueuedPerUserModel = &zero
	if got := cfg.UserModelQueueDepth(); got != 0 {
		t.Errorf("explicit zero = %d; want 0 (no queueing)", got)
	}

	six := 6
	cfg.MaxQueuedPerUserModel = &six
	if got := cfg.UserModelQueueDepth(); got != 6 {
		t.Errorf("explicit queue depth = %d; want 6", got)
	}
}

func TestValidateRejectsNegativeUserQueueDepth(t *testing.T) {
	neg := -1
	cfg := Config{
		Listen:                ":4000",
		Backend:               Backend{URL: "http://x"},
		MaxQueuedPerUserModel: &neg,
	}
	err := cfg.Validate()
	if err == nil || !strings.Contains(err.Error(), "max_queued_per_user_model") {
		t.Errorf("want max_queued_per_user_model error, got %v", err)
	}
}

func TestLoadConfigOrDefaultHonorsUserQueueDepth(t *testing.T) {
	path := writeTempFile(t, "c.yaml", `
listen: ":4000"
backend:
  url: "http://localhost:8080"
max_queued_per_user_model: 2
`)
	cfg, err := LoadConfigOrDefault(path, "", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.UserModelQueueDepth() != 2 {
		t.Errorf("queue depth = %d; want 2", cfg.UserModelQueueDepth())
	}
}

func TestLoadConfigOrDefaultHonorsUserConcurrencyOverrides(t *testing.T) {
	path := writeTempFile(t, "c.yaml", `
listen: ":4000"
backend:
  url: "http://localhost:8080"
user_concurrency:
  alice@example.com:
    max_concurrent: 16
    max_queued: 2
  bob@example.com:
    max_concurrent: 0
`)
	cfg, err := LoadConfigOrDefault(path, "", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(cfg.UserConcurrency) != 2 {
		t.Fatalf("got %d overrides; want 2", len(cfg.UserConcurrency))
	}
	alice := cfg.UserConcurrency["alice@example.com"]
	if alice.MaxConcurrent == nil || *alice.MaxConcurrent != 16 || alice.MaxQueued == nil || *alice.MaxQueued != 2 {
		t.Errorf("alice override = %+v; want max_concurrent 16, max_queued 2", alice)
	}
	bob := cfg.UserConcurrency["bob@example.com"]
	if bob.MaxConcurrent == nil || *bob.MaxConcurrent != 0 || bob.MaxQueued != nil {
		t.Errorf("bob override = %+v; want explicit max_concurrent 0 and no queue override", bob)
	}
}

func TestValidateRejectsBadUserConcurrencyOverrides(t *testing.T) {
	neg := -1
	zero := 0
	cases := []struct {
		name string
		ov   map[string]UserConcurrencyOverride
		want string
	}{
		{"negative cap", map[string]UserConcurrencyOverride{"alice": {MaxConcurrent: &neg}}, "max_concurrent"},
		{"negative queue", map[string]UserConcurrencyOverride{"alice": {MaxQueued: &neg}}, "max_queued"},
		{"empty override", map[string]UserConcurrencyOverride{"alice": {}}, "at least one"},
		{"empty user", map[string]UserConcurrencyOverride{"": {MaxConcurrent: &zero}}, "user"},
		{"whitespace user", map[string]UserConcurrencyOverride{"a b": {MaxConcurrent: &zero}}, "whitespace"},
		{"slash user", map[string]UserConcurrencyOverride{"a/b": {MaxConcurrent: &zero}}, "slash"},
	}
	for _, tc := range cases {
		cfg := Config{
			Listen:          ":4000",
			Backend:         Backend{URL: "http://x"},
			UserConcurrency: tc.ov,
		}
		err := cfg.Validate()
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: Validate() = %v; want error containing %q", tc.name, err, tc.want)
		}
	}
}
