package main

import (
	"errors"
	"fmt"
	"os"
	"time"

	"gopkg.in/yaml.v3"
)

// DefaultHealthCheckInterval is used when health_check_interval is unset.
const DefaultHealthCheckInterval = 30 * time.Second

// DefaultAuthHealthURL is the auth sidecar's /healthz endpoint, on the
// same host as the proxy (both are leader-elected together). The proxy's
// /healthz probes it and reports auth status, returning 503 when the
// auth service is down. The sidecar always listens on 127.0.0.1:4002.
const DefaultAuthHealthURL = "http://127.0.0.1:4002/healthz"

// Config is the top-level YAML schema. Exactly one of backend, backends,
// or etcd must be set.
type Config struct {
	Listen string `yaml:"listen"`

	// MetricsListen is an optional separate listener (addr) that serves
	// only /metrics for Prometheus scraping, e.g. ":9101". When set, /metrics
	// is served from this listener and removed from the main listen address,
	// letting the API listener bind to loopback only while Prometheus still
	// scrapes cross-host. Empty (default) keeps /metrics on the main listener.
	MetricsListen string `yaml:"metrics_listen,omitempty"`

	// Backend: single upstream. All requests forwarded there regardless
	// of model. Useful for a one-vLLM-many-models setup.
	Backend Backend `yaml:"backend"`

	// Backends: static YAML list of model → backend mappings. The proxy
	// reads the "model" field from each request body to pick a backend.
	Backends []Mapping `yaml:"backends"`

	// Etcd: watch an etcd prefix for model → backend mappings. Each key
	// under the prefix is a model name; the JSON value is etcdValue.
	Etcd *EtcdConfig `yaml:"etcd"`

	// HealthCheckInterval is how often the proxy polls each backend's
	// /v1/models endpoint. Zero disables health checks. Default 30s.
	// Only meaningful in model-routed modes (backends or etcd).
	HealthCheckInterval time.Duration `yaml:"health_check_interval"`

	// AuthHealthURL is the auth service's /healthz endpoint. The proxy's
	// own /healthz probes it and reports auth status, returning 503 when
	// the auth service is down. Defaults to the colocated sidecar at
	// DefaultAuthHealthURL; the yaml field is only for non-default
	// deployments.
	AuthHealthURL string `yaml:"auth_health_url,omitempty"`

	// TrustedProxies lists CIDRs whose requests may set X-User-Id
	// (used by downstream logging and, eventually, per-user routing).
	// Requests from any other address get their X-User-Id stripped so
	// clients can't forge identity. Empty/unset defaults to loopback
	// only ("127.0.0.1/32", "::1/128").
	TrustedProxies []string `yaml:"trusted_proxies,omitempty"`

	// ACL is optional per-model access control. When unset (or with
	// default="allow" and no model rules), the proxy is fully open.
	// See acl.go for semantics.
	ACL *ACLConfig `yaml:"acl,omitempty"`

	// MaxQueuedPerUserModel bounds how many requests may wait for a
	// (X-User-Id, model) slot. Unset uses
	// DefaultMaxQueuedPerUserModel (4); an explicit 0 disables queueing
	// so over-cap requests are rejected immediately.
	MaxQueuedPerUserModel *int `yaml:"max_queued_per_user_model,omitempty"`

	// MaxConcurrentPerUserModel caps in-flight requests per
	// (X-User-Id, model) pair. Unset uses
	// DefaultMaxConcurrentPerUserModel (4); an explicit 0 disables the
	// cap. Requests without a trusted X-User-Id are never limited.
	// Excess requests wait in MaxQueuedPerUserModel slots; a full queue
	// returns HTTP 429 (rate_limit_error).
	MaxConcurrentPerUserModel *int `yaml:"max_concurrent_per_user_model,omitempty"`

	// UserConcurrency optionally overrides the two limits above for
	// individual users, keyed by the exact X-User-Id value (the gateway
	// API key owner email, or "root" for the master key). Omitted fields
	// inherit the global values; an explicit 0 disables that limit for
	// the user. In etcd mode the user_concurrency_prefix tree overlays
	// these values at runtime (hot-reloaded).
	UserConcurrency map[string]UserConcurrencyOverride `yaml:"user_concurrency,omitempty"`

	// MaxRoutingBodyBytes caps the size of a JSON request body the
	// router will buffer to find the `model` field. Defaults to
	// DefaultMaxRoutingBodyBytes (128 MiB). Sized for multimodal
	// chat-completion requests with base64-encoded images; the
	// previous hard-coded 8 MiB cap routinely hit for multi-image
	// prompts. Increase further if you serve heavier payloads.
	// Multipart audio uploads have a separate cap (see router.go).
	MaxRoutingBodyBytes int64 `yaml:"max_routing_body_bytes,omitempty"`

	// MaxMultipartBodyBytes caps the size of a multipart request body
	// (audio transcription, document extraction). Defaults to
	// DefaultMaxMultipartBodyBytes (200 MiB). Must not exceed nginx's
	// client_max_body_size for the inference vhosts.
	MaxMultipartBodyBytes int64 `yaml:"max_multipart_body_bytes,omitempty"`

	// Affinity pins conversation-keyed requests to one backend so the
	// engine's prefix cache stays warm across turns. Unset enables it;
	// `affinity: false` routes purely by load. Only meaningful in
	// model-routed modes with more than one backend per model.
	Affinity *bool `yaml:"affinity,omitempty"`

	// AffinityMaxSkew is how many more in-flight requests the pinned
	// backend may carry than the least-loaded candidate before a
	// request is rebalanced away. Unset uses
	// DefaultAffinityMaxSkew (1); 0 pins only while the pinned backend
	// is not busier than any peer. Raise it for stronger stickiness.
	AffinityMaxSkew *int `yaml:"affinity_max_skew,omitempty"`

	// BackendKinds optionally overrides the backend family inferred from
	// /v1/models owned_by, keyed by backend URL. Used when a fork reports
	// an unexpected owner. Supported values: vllm, sglang, exo, llamacpp.
	BackendKinds map[string]string `yaml:"backend_kinds,omitempty"`
}

// AffinityEnabled reports whether conversation affinity is on. It is on
// unless explicitly disabled.
func (c Config) AffinityEnabled() bool {
	return c.Affinity == nil || *c.Affinity
}

// AffinitySkew resolves the effective affinity skew, clamping negative
// values to 0.
func (c Config) AffinitySkew() int {
	if c.AffinityMaxSkew == nil {
		return DefaultAffinityMaxSkew
	}
	if *c.AffinityMaxSkew < 0 {
		return 0
	}
	return *c.AffinityMaxSkew
}

// DefaultTrustedProxies applies when trusted_proxies is unset in YAML.
var DefaultTrustedProxies = []string{"127.0.0.1/32", "::1/128"}

type Backend struct {
	URL string `yaml:"url"`
}

type Mapping struct {
	Model   string `yaml:"model"`
	APIBase string `yaml:"api_base"`
}

type EtcdConfig struct {
	Endpoints []string `yaml:"endpoints"`
	Prefix    string   `yaml:"prefix"`
	Username  string   `yaml:"username,omitempty"`
	Password  string   `yaml:"password,omitempty"`
	// DisabledPrefix is the etcd prefix under which each key is the
	// URL of a backend the operator has marked as known-down. Defaults
	// to DefaultDisabledPrefix. Set empty to disable the feature.
	DisabledPrefix string `yaml:"disabled_prefix,omitempty"`

	// UserConcurrencyPrefix is the etcd prefix for per-user concurrency
	// overrides. Defaults to DefaultUserConcurrencyPrefix.
	UserConcurrencyPrefix string `yaml:"user_concurrency_prefix,omitempty"`
}

// UserModelConcurrencyLimit resolves the effective per-(user, model)
// in-flight cap: DefaultMaxConcurrentPerUserModel when unset, 0 when
// explicitly disabled.
func (c Config) UserModelConcurrencyLimit() int {
	if c.MaxConcurrentPerUserModel == nil {
		return DefaultMaxConcurrentPerUserModel
	}
	if *c.MaxConcurrentPerUserModel < 0 {
		return 0
	}
	return *c.MaxConcurrentPerUserModel
}

// UserModelQueueDepth resolves the per-(user, model) wait-queue depth:
// DefaultMaxQueuedPerUserModel when unset, 0 when explicitly disabled.
func (c Config) UserModelQueueDepth() int {
	if c.MaxQueuedPerUserModel == nil {
		return DefaultMaxQueuedPerUserModel
	}
	if *c.MaxQueuedPerUserModel < 0 {
		return 0
	}
	return *c.MaxQueuedPerUserModel
}

func LoadConfig(path string) (Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("read %s: %w", path, err)
	}
	var cfg Config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return Config{}, fmt.Errorf("parse %s: %w", path, err)
	}
	return cfg, nil
}

func LoadConfigOrDefault(configPath, addr, backendURL string) (Config, error) {
	cfg := Config{
		Listen:  ":4000",
		Backend: Backend{URL: "http://localhost:8080"},
	}
	if _, err := os.Stat(configPath); err == nil {
		loaded, err := LoadConfig(configPath)
		if err != nil {
			return Config{}, err
		}
		cfg = loaded
	} else if !errors.Is(err, os.ErrNotExist) || configPath != DefaultConfigPath {
		return Config{}, fmt.Errorf("config %s: %v", configPath, err)
	}
	if addr != "" {
		cfg.Listen = addr
	}
	if backendURL != "" {
		cfg.Backend.URL = backendURL
		cfg.Backends = nil
		cfg.Etcd = nil
	}
	if cfg.MaxRoutingBodyBytes <= 0 {
		cfg.MaxRoutingBodyBytes = DefaultMaxRoutingBodyBytes
	}
	if cfg.MaxMultipartBodyBytes <= 0 {
		cfg.MaxMultipartBodyBytes = DefaultMaxMultipartBodyBytes
	}
	if cfg.AuthHealthURL == "" {
		cfg.AuthHealthURL = DefaultAuthHealthURL
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func (c Config) Validate() error {
	if c.Listen == "" {
		return fmt.Errorf("listen is required")
	}
	sources := 0
	if c.Backend.URL != "" {
		sources++
	}
	if len(c.Backends) > 0 {
		sources++
	}
	if c.Etcd != nil {
		sources++
	}
	if sources == 0 {
		return fmt.Errorf("one of backend, backends, or etcd must be set")
	}
	if sources > 1 {
		return fmt.Errorf("only one of backend, backends, or etcd may be set")
	}
	if c.Etcd != nil && c.Etcd.Prefix == "" {
		return fmt.Errorf("etcd.prefix is required")
	}
	if err := c.ACL.Validate(); err != nil {
		return err
	}
	if c.MaxConcurrentPerUserModel != nil && *c.MaxConcurrentPerUserModel < 0 {
		return fmt.Errorf("max_concurrent_per_user_model must be >= 0 (0 disables the cap)")
	}
	if c.MaxQueuedPerUserModel != nil && *c.MaxQueuedPerUserModel < 0 {
		return fmt.Errorf("max_queued_per_user_model must be >= 0 (0 disables queueing)")
	}
	for user, ov := range c.UserConcurrency {
		if err := validateUserConcurrencyUser(user); err != nil {
			return fmt.Errorf("user_concurrency: %v", err)
		}
		if err := ov.Validate(); err != nil {
			return fmt.Errorf("user_concurrency[%q]: %v", user, err)
		}
	}
	return nil
}
