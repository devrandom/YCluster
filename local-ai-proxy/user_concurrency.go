package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"

	mvccpb "go.etcd.io/etcd/api/v3/mvccpb"
	clientv3 "go.etcd.io/etcd/client/v3"
)

// DefaultUserConcurrencyPrefix is the sibling of the models and disabled
// prefixes under the ycluster inference tree. Keys are exact X-User-Id
// values (the gateway API key owner email, or "root" for the master
// key); values are JSON UserConcurrencyOverride objects.
const DefaultUserConcurrencyPrefix = "/cluster/config/inference/user-concurrency/"

// UserConcurrencyOverride is a per-user override of the global
// max_concurrent_per_user_model and max_queued_per_user_model knobs.
// A nil field inherits the global value; an explicit 0 disables that
// limit for the user.
type UserConcurrencyOverride struct {
	MaxConcurrent *int `yaml:"max_concurrent,omitempty" json:"max_concurrent,omitempty"`
	MaxQueued     *int `yaml:"max_queued,omitempty" json:"max_queued,omitempty"`
}

// Validate rejects negative limits and empty overrides.
func (o UserConcurrencyOverride) Validate() error {
	if o.MaxConcurrent == nil && o.MaxQueued == nil {
		return fmt.Errorf("at least one of max_concurrent or max_queued is required")
	}
	if o.MaxConcurrent != nil && *o.MaxConcurrent < 0 {
		return fmt.Errorf("max_concurrent must be >= 0 (0 disables the cap)")
	}
	if o.MaxQueued != nil && *o.MaxQueued < 0 {
		return fmt.Errorf("max_queued must be >= 0 (0 disables queueing)")
	}
	return nil
}

// validateUserConcurrencyUser rejects identities that cannot be stored as
// an etcd key suffix or that are almost certainly argument mistakes.
func validateUserConcurrencyUser(user string) error {
	if user == "" {
		return fmt.Errorf("user must not be empty")
	}
	if strings.ContainsAny(user, " \t\n\r/") {
		return fmt.Errorf("user %q must not contain whitespace or slash", user)
	}
	return nil
}

// userConcurrencyPrefixFor resolves the etcd prefix for per-user
// concurrency overrides, matching the gateway's resolution in
// newServeResources. The CLI must agree with the gateway or a
// `concurrency set` lands where the gateway never looks.
func userConcurrencyPrefixFor(cfg *EtcdConfig) string {
	if cfg != nil && cfg.UserConcurrencyPrefix != "" {
		return cfg.UserConcurrencyPrefix
	}
	return DefaultUserConcurrencyPrefix
}

// UserConcurrencyTable merges static YAML overrides with the hot-reloaded
// etcd snapshot. An etcd field wins over the same YAML field; fields
// absent from both inherit the global defaults.
type UserConcurrencyTable struct {
	static map[string]UserConcurrencyOverride

	dynamic atomic.Pointer[map[string]UserConcurrencyOverride]

	mu       sync.Mutex
	onChange func()
}

func NewUserConcurrencyTable(static map[string]UserConcurrencyOverride) *UserConcurrencyTable {
	return &UserConcurrencyTable{static: static}
}

// Override returns the merged override for user. It satisfies
// UserConcurrencyResolver.
func (t *UserConcurrencyTable) Override(user string) (UserConcurrencyOverride, bool) {
	if t == nil || user == "" {
		return UserConcurrencyOverride{}, false
	}
	var out UserConcurrencyOverride
	found := false
	if ov, ok := t.static[user]; ok {
		out = ov
		found = true
	}
	if mp := t.dynamic.Load(); mp != nil {
		if ov, ok := (*mp)[user]; ok {
			if ov.MaxConcurrent != nil {
				out.MaxConcurrent = ov.MaxConcurrent
			}
			if ov.MaxQueued != nil {
				out.MaxQueued = ov.MaxQueued
			}
			found = true
		}
	}
	return out, found
}

// Count returns the number of users with at least one override.
func (t *UserConcurrencyTable) Count() int {
	if t == nil {
		return 0
	}
	seen := make(map[string]struct{}, len(t.static))
	for u := range t.static {
		seen[u] = struct{}{}
	}
	if mp := t.dynamic.Load(); mp != nil {
		for u := range *mp {
			seen[u] = struct{}{}
		}
	}
	return len(seen)
}

// SetDynamic replaces the etcd-side snapshot and notifies the limiter so
// queued waiters are re-evaluated when a limit rises.
func (t *UserConcurrencyTable) SetDynamic(m map[string]UserConcurrencyOverride) {
	if t == nil {
		return
	}
	t.dynamic.Store(&m)
	t.mu.Lock()
	fn := t.onChange
	t.mu.Unlock()
	if fn != nil {
		fn()
	}
}

// SetOnChange registers the callback fired after SetDynamic.
func (t *UserConcurrencyTable) SetOnChange(fn func()) {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.onChange = fn
	t.mu.Unlock()
}

// parseUserConcurrencyValue decodes one etcd value for user.
func parseUserConcurrencyValue(user string, value []byte) (UserConcurrencyOverride, error) {
	if err := validateUserConcurrencyUser(user); err != nil {
		return UserConcurrencyOverride{}, err
	}
	var ov UserConcurrencyOverride
	if err := json.Unmarshal(value, &ov); err != nil {
		return UserConcurrencyOverride{}, fmt.Errorf("user %q: invalid JSON: %v", user, err)
	}
	if err := ov.Validate(); err != nil {
		return UserConcurrencyOverride{}, fmt.Errorf("user %q: %v", user, err)
	}
	return ov, nil
}

// decodeUserConcurrencyKVs builds the override map from an etcd listing.
// Invalid entries are skipped and reported as warnings.
func decodeUserConcurrencyKVs(prefix string, kvs []*mvccpb.KeyValue) (map[string]UserConcurrencyOverride, []string) {
	m := make(map[string]UserConcurrencyOverride, len(kvs))
	var warnings []string
	for _, kv := range kvs {
		user, err := userConcurrencyKey(prefix, kv.Key)
		if err != nil {
			warnings = append(warnings, err.Error())
			continue
		}
		ov, err := parseUserConcurrencyValue(user, kv.Value)
		if err != nil {
			warnings = append(warnings, err.Error())
			continue
		}
		m[user] = ov
	}
	return m, warnings
}

// userConcurrencyKey strips prefix and validates the user suffix.
func userConcurrencyKey(prefix string, key []byte) (string, error) {
	if !strings.HasPrefix(string(key), prefix) {
		return "", fmt.Errorf("key %q is not under prefix %q", key, prefix)
	}
	user := strings.TrimPrefix(string(key), prefix)
	if err := validateUserConcurrencyUser(user); err != nil {
		return "", fmt.Errorf("key %q: %v", key, err)
	}
	return user, nil
}

// applyUserConcurrencyEvents folds watch events into a copy of cur so
// readers see an immutable snapshot. Invalid puts leave the existing
// entry intact and report a warning.
func applyUserConcurrencyEvents(cur map[string]UserConcurrencyOverride, prefix string, events []*clientv3.Event) (map[string]UserConcurrencyOverride, []string) {
	next := make(map[string]UserConcurrencyOverride, len(cur)+len(events))
	for k, v := range cur {
		next[k] = v
	}
	var warnings []string
	for _, ev := range events {
		user, err := userConcurrencyKey(prefix, ev.Kv.Key)
		if err != nil {
			warnings = append(warnings, err.Error())
			continue
		}
		switch ev.Type {
		case clientv3.EventTypePut:
			ov, err := parseUserConcurrencyValue(user, ev.Kv.Value)
			if err != nil {
				warnings = append(warnings, err.Error())
				continue
			}
			next[user] = ov
		case clientv3.EventTypeDelete:
			delete(next, user)
		}
	}
	return next, warnings
}

// EtcdUserConcurrency watches the per-user concurrency override prefix and
// swaps the table's dynamic snapshot on changes, so override edits take
// effect without restarting the proxy.
type EtcdUserConcurrency struct {
	client *clientv3.Client
	prefix string
	table  *UserConcurrencyTable
	logger *slog.Logger

	cancel context.CancelFunc
	done   chan struct{}
}

func NewEtcdUserConcurrency(client *clientv3.Client, prefix string, table *UserConcurrencyTable, logger *slog.Logger) *EtcdUserConcurrency {
	return &EtcdUserConcurrency{client: client, prefix: prefix, table: table, logger: logger}
}

func (e *EtcdUserConcurrency) Start(ctx context.Context) error {
	resp, err := e.client.Get(ctx, e.prefix, clientv3.WithPrefix())
	if err != nil {
		return fmt.Errorf("initial etcd get %s: %w", e.prefix, err)
	}
	m, warnings := decodeUserConcurrencyKVs(e.prefix, resp.Kvs)
	e.logWarnings(warnings)
	e.table.SetDynamic(m)
	e.logger.Info("etcd user concurrency overrides loaded", "prefix", e.prefix, "users", len(m))

	watchCtx, cancel := context.WithCancel(context.Background())
	e.cancel = cancel
	e.done = make(chan struct{})
	go e.watch(watchCtx, resp.Header.Revision+1, m)
	return nil
}

func (e *EtcdUserConcurrency) watch(ctx context.Context, startRev int64, cur map[string]UserConcurrencyOverride) {
	defer close(e.done)
	ch := e.client.Watch(ctx, e.prefix, clientv3.WithPrefix(), clientv3.WithRev(startRev))
	for wresp := range ch {
		if err := wresp.Err(); err != nil {
			e.logger.Warn("etcd user concurrency watch error", "err", err.Error())
			continue
		}
		if len(wresp.Events) == 0 {
			continue
		}
		next, warnings := applyUserConcurrencyEvents(cur, e.prefix, wresp.Events)
		e.logWarnings(warnings)
		cur = next
		e.table.SetDynamic(cur)
		e.logger.Info("etcd user concurrency overrides updated", "prefix", e.prefix, "users", len(cur))
	}
}

func (e *EtcdUserConcurrency) logWarnings(warnings []string) {
	for _, w := range warnings {
		e.logger.Warn("user concurrency override ignored", "prefix", e.prefix, "err", w)
	}
}

func (e *EtcdUserConcurrency) Close() error {
	if e.cancel != nil {
		e.cancel()
	}
	if e.done != nil {
		<-e.done
	}
	return nil
}
