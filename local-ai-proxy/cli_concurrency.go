package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"sort"
	"strings"
	"time"

	clientv3 "go.etcd.io/etcd/client/v3"
)

func runConcurrency(args []string, configPath string) {
	subcmd, rest := popSubcommand(args, "concurrency <ls|set|clear>")
	switch subcmd {
	case "ls", "list":
		concurrencyLs(rest, configPath)
	case "set":
		concurrencySet(rest, configPath)
	case "clear", "rm", "remove":
		concurrencyClear(rest, configPath)
	default:
		fatalUsage("concurrency <ls|set|clear>")
	}
}

// mustEtcdForCLIConcurrency mirrors mustEtcdForCLIDisabled: the CLI must
// resolve the same override prefix the gateway watches.
func mustEtcdForCLIConcurrency(path string) (*clientv3.Client, string) {
	cfg := mustLoadConfig(path)
	if cfg.Etcd == nil || cfg.Etcd.Prefix == "" {
		fatal("CLI requires etcd-backed config (no etcd section in %s)", path)
	}
	client := mustEtcdClient(cfg.Etcd)
	return client, userConcurrencyPrefixFor(cfg.Etcd)
}

func concurrencySet(args []string, configPath string) {
	fs := flag.NewFlagSet("concurrency set", flag.ExitOnError)
	maxConcurrent := fs.Int("max-concurrent", -1, "max in-flight requests per (user, model); 0 disables the cap")
	maxQueued := fs.Int("max-queued", -1, "max queued requests per (user, model); 0 disables queueing")
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: local-ai-proxy concurrency set --max-concurrent N [--max-queued N] <user>")
	}
	_ = fs.Parse(args)
	user, patch, err := parseConcurrencySetArgs(fs.Args(), *maxConcurrent, *maxQueued)
	if err != nil {
		fatal("%v", err)
	}

	client, prefix := mustEtcdForCLIConcurrency(configPath)
	defer client.Close()
	key := prefix + user
	base, _, err := readUserConcurrencyOverride(client, key)
	if err != nil {
		fatal("%v", err)
	}
	merged := mergeUserConcurrencyOverride(base, patch)
	if err := merged.Validate(); err != nil {
		fatal("%v", err)
	}
	if err := putUserConcurrencyOverride(client, key, merged); err != nil {
		fatal("%v", err)
	}
	fmt.Printf("Set per-user concurrency override for %s: %s\n", user, formatUserConcurrencyOverride(merged))
}

// parseConcurrencySetArgs validates the user position and turns the flag
// values into an override. -1 is the "not specified" sentinel; 0 is a
// valid explicit disable.
func parseConcurrencySetArgs(rest []string, maxConcurrent, maxQueued int) (string, UserConcurrencyOverride, error) {
	if len(rest) != 1 {
		return "", UserConcurrencyOverride{}, fmt.Errorf("expected exactly one user (usage: local-ai-proxy concurrency set --max-concurrent N [--max-queued N] <user>)")
	}
	user := rest[0]
	if err := validateUserConcurrencyUser(user); err != nil {
		return "", UserConcurrencyOverride{}, err
	}
	var ov UserConcurrencyOverride
	switch {
	case maxConcurrent >= 0:
		v := maxConcurrent
		ov.MaxConcurrent = &v
	case maxConcurrent != -1:
		return "", UserConcurrencyOverride{}, fmt.Errorf("--max-concurrent must be >= 0")
	}
	switch {
	case maxQueued >= 0:
		v := maxQueued
		ov.MaxQueued = &v
	case maxQueued != -1:
		return "", UserConcurrencyOverride{}, fmt.Errorf("--max-queued must be >= 0")
	}
	if ov.MaxConcurrent == nil && ov.MaxQueued == nil {
		return "", UserConcurrencyOverride{}, fmt.Errorf("specify --max-concurrent and/or --max-queued")
	}
	return user, ov, nil
}

func mergeUserConcurrencyOverride(base, patch UserConcurrencyOverride) UserConcurrencyOverride {
	if patch.MaxConcurrent != nil {
		base.MaxConcurrent = patch.MaxConcurrent
	}
	if patch.MaxQueued != nil {
		base.MaxQueued = patch.MaxQueued
	}
	return base
}

func readUserConcurrencyOverride(client *clientv3.Client, key string) (UserConcurrencyOverride, bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	resp, err := client.Get(ctx, key)
	if err != nil {
		return UserConcurrencyOverride{}, false, fmt.Errorf("etcd get %s: %w", key, err)
	}
	if len(resp.Kvs) == 0 {
		return UserConcurrencyOverride{}, false, nil
	}
	var ov UserConcurrencyOverride
	if err := json.Unmarshal(resp.Kvs[0].Value, &ov); err != nil {
		return UserConcurrencyOverride{}, true, fmt.Errorf("existing value at %s is not JSON: %w", key, err)
	}
	if err := ov.Validate(); err != nil {
		return UserConcurrencyOverride{}, true, fmt.Errorf("existing value at %s: %w", key, err)
	}
	return ov, true, nil
}

func putUserConcurrencyOverride(client *clientv3.Client, key string, ov UserConcurrencyOverride) error {
	buf, err := json.Marshal(ov)
	if err != nil {
		return fmt.Errorf("marshal: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := client.Put(ctx, key, string(buf)); err != nil {
		return fmt.Errorf("etcd put %s: %w", key, err)
	}
	return nil
}

func concurrencyClear(args []string, configPath string) {
	if len(args) != 1 {
		fatalUsage("concurrency clear <user>")
	}
	user := args[0]
	if err := validateUserConcurrencyUser(user); err != nil {
		fatal("%v", err)
	}
	client, prefix := mustEtcdForCLIConcurrency(configPath)
	defer client.Close()
	key := prefix + user
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	resp, err := client.Delete(ctx, key)
	if err != nil {
		fatal("etcd delete %s: %v", key, err)
	}
	if resp.Deleted == 0 {
		fmt.Printf("No override for: %s\n", user)
		return
	}
	fmt.Printf("Cleared per-user concurrency override for %s\n", user)
}

func concurrencyLs(args []string, configPath string) {
	if len(args) != 0 {
		fatalUsage("concurrency ls")
	}
	cfg := mustLoadConfig(configPath)
	requireEtcdConfig(cfg, configPath)
	client := mustEtcdClient(cfg.Etcd)
	defer client.Close()
	prefix := userConcurrencyPrefixFor(cfg.Etcd)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	resp, err := client.Get(ctx, prefix, clientv3.WithPrefix())
	if err != nil {
		fatal("etcd get %s: %v", prefix, err)
	}
	overrides, warnings := decodeUserConcurrencyKVs(prefix, resp.Kvs)
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	for _, w := range warnings {
		logger.Warn("ignoring override", "prefix", prefix, "err", w)
	}
	if len(overrides) == 0 {
		fmt.Println("No per-user concurrency overrides.")
		return
	}
	users := make([]string, 0, len(overrides))
	for u := range overrides {
		users = append(users, u)
	}
	sort.Strings(users)
	for _, u := range users {
		fmt.Printf("  %s  %s\n", u, formatUserConcurrencyOverride(overrides[u]))
	}
}

func formatUserConcurrencyOverride(ov UserConcurrencyOverride) string {
	var parts []string
	if ov.MaxConcurrent != nil {
		parts = append(parts, fmt.Sprintf("max_concurrent=%d", *ov.MaxConcurrent))
	}
	if ov.MaxQueued != nil {
		parts = append(parts, fmt.Sprintf("max_queued=%d", *ov.MaxQueued))
	}
	if len(parts) == 0 {
		return "(empty)"
	}
	return strings.Join(parts, " ")
}
