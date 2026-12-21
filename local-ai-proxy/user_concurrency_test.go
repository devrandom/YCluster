package main

import (
	"strings"
	"testing"

	mvccpb "go.etcd.io/etcd/api/v3/mvccpb"
	clientv3 "go.etcd.io/etcd/client/v3"
)

func intPtr(v int) *int { return &v }

func TestUserConcurrencyOverrideValidate(t *testing.T) {
	valid := []UserConcurrencyOverride{
		{MaxConcurrent: intPtr(0)},
		{MaxQueued: intPtr(0)},
		{MaxConcurrent: intPtr(8), MaxQueued: intPtr(4)},
	}
	for _, ov := range valid {
		if err := ov.Validate(); err != nil {
			t.Errorf("Validate(%+v) = %v, want nil", ov, err)
		}
	}

	invalid := []UserConcurrencyOverride{
		{},
		{MaxConcurrent: intPtr(-1)},
		{MaxQueued: intPtr(-1)},
		{MaxConcurrent: intPtr(2), MaxQueued: intPtr(-1)},
	}
	for _, ov := range invalid {
		if err := ov.Validate(); err == nil {
			t.Errorf("Validate(%+v) = nil, want error", ov)
		}
	}
}

func TestUserConcurrencyTableMergeAndCount(t *testing.T) {
	table := NewUserConcurrencyTable(map[string]UserConcurrencyOverride{
		"alice@example.com": {MaxConcurrent: intPtr(8), MaxQueued: intPtr(4)},
		"carol@example.com": {MaxQueued: intPtr(2)},
	})
	table.SetDynamic(map[string]UserConcurrencyOverride{
		"alice@example.com": {MaxConcurrent: intPtr(16)},
		"bob@example.com":   {MaxConcurrent: intPtr(1)},
	})

	ov, ok := table.Override("alice@example.com")
	if !ok || ov.MaxConcurrent == nil || *ov.MaxConcurrent != 16 {
		t.Fatalf("alice override = %+v (ok=%v); want max_concurrent 16", ov, ok)
	}
	if ov.MaxQueued == nil || *ov.MaxQueued != 4 {
		t.Fatalf("alice max_queued = %v; want inherited static 4", ov.MaxQueued)
	}

	ov, ok = table.Override("bob@example.com")
	if !ok || ov.MaxConcurrent == nil || *ov.MaxConcurrent != 1 || ov.MaxQueued != nil {
		t.Fatalf("bob override = %+v (ok=%v)", ov, ok)
	}

	ov, ok = table.Override("carol@example.com")
	if !ok || ov.MaxConcurrent != nil || ov.MaxQueued == nil || *ov.MaxQueued != 2 {
		t.Fatalf("carol override = %+v (ok=%v)", ov, ok)
	}

	if _, ok := table.Override("nobody@example.com"); ok {
		t.Fatal("unknown user reported an override")
	}
	if got := table.Count(); got != 3 {
		t.Errorf("Count = %d; want 3 (union of static and dynamic)", got)
	}
}

func TestUserConcurrencyTableNilSafe(t *testing.T) {
	var table *UserConcurrencyTable
	if _, ok := table.Override("alice@example.com"); ok {
		t.Fatal("nil table reported an override")
	}
	if table.Count() != 0 {
		t.Fatal("nil table Count != 0")
	}
	table.SetDynamic(map[string]UserConcurrencyOverride{"alice@example.com": {MaxConcurrent: intPtr(2)}})
	table.SetOnChange(func() {})
}

func TestDecodeUserConcurrencyKVs(t *testing.T) {
	prefix := "/prefix/"
	kvs := []*mvccpb.KeyValue{
		{Key: []byte(prefix + "alice@example.com"), Value: []byte(`{"max_concurrent":16,"max_queued":8}`)},
		{Key: []byte(prefix + "bob@example.com"), Value: []byte(`{"max_concurrent":0}`)},
		{Key: []byte(prefix + "bad-json"), Value: []byte(`not json`)},
		{Key: []byte(prefix + "negative"), Value: []byte(`{"max_concurrent":-1}`)},
		{Key: []byte(prefix + "empty"), Value: []byte(`{}`)},
		{Key: []byte("/elsewhere/carol@example.com"), Value: []byte(`{"max_concurrent":2}`)},
	}
	got, warnings := decodeUserConcurrencyKVs(prefix, kvs)
	if len(got) != 2 {
		t.Fatalf("got %d overrides (%+v); want 2", len(got), got)
	}
	if ov := got["alice@example.com"]; ov.MaxConcurrent == nil || *ov.MaxConcurrent != 16 || ov.MaxQueued == nil || *ov.MaxQueued != 8 {
		t.Errorf("alice override = %+v; want 16/8", ov)
	}
	if ov := got["bob@example.com"]; ov.MaxConcurrent == nil || *ov.MaxConcurrent != 0 {
		t.Errorf("bob override = %+v; want explicit 0", ov)
	}
	if len(warnings) != 4 {
		t.Errorf("warnings = %d (%v); want 4", len(warnings), warnings)
	}
}

func TestApplyUserConcurrencyEvents(t *testing.T) {
	prefix := "/prefix/"
	cur := map[string]UserConcurrencyOverride{
		"alice@example.com": {MaxConcurrent: intPtr(8)},
		"bob@example.com":   {MaxConcurrent: intPtr(4)},
	}
	events := []*clientv3.Event{
		{Type: clientv3.EventTypePut, Kv: &mvccpb.KeyValue{
			Key:   []byte(prefix + "alice@example.com"),
			Value: []byte(`{"max_concurrent":16}`),
		}},
		{Type: clientv3.EventTypeDelete, Kv: &mvccpb.KeyValue{
			Key: []byte(prefix + "bob@example.com"),
		}},
		{Type: clientv3.EventTypePut, Kv: &mvccpb.KeyValue{
			Key:   []byte(prefix + "carol@example.com"),
			Value: []byte(`{"max_queued":2}`),
		}},
	}
	next, warnings := applyUserConcurrencyEvents(cur, prefix, events)
	if len(warnings) != 0 {
		t.Fatalf("unexpected warnings: %v", warnings)
	}
	if got := *next["alice@example.com"].MaxConcurrent; got != 16 {
		t.Errorf("alice = %d; want 16", got)
	}
	if _, ok := next["bob@example.com"]; ok {
		t.Error("bob was not deleted")
	}
	if got := *next["carol@example.com"].MaxQueued; got != 2 {
		t.Errorf("carol = %d; want 2", got)
	}
	if got := *cur["alice@example.com"].MaxConcurrent; got != 8 {
		t.Errorf("applyUserConcurrencyEvents mutated the input map: alice = %d; want 8", got)
	}
	if _, ok := cur["bob@example.com"]; !ok {
		t.Error("applyUserConcurrencyEvents mutated the input map: bob was deleted")
	}

	// An invalid put leaves the existing entry intact.
	bad := []*clientv3.Event{
		{Type: clientv3.EventTypePut, Kv: &mvccpb.KeyValue{
			Key:   []byte(prefix + "alice@example.com"),
			Value: []byte(`{"max_concurrent":-2}`),
		}},
		{Type: clientv3.EventTypePut, Kv: &mvccpb.KeyValue{
			Key:   []byte("/elsewhere/x"),
			Value: []byte(`{"max_concurrent":1}`),
		}},
	}
	next, warnings = applyUserConcurrencyEvents(next, prefix, bad)
	if len(warnings) != 2 {
		t.Fatalf("warnings = %v; want 2", warnings)
	}
	if got := *next["alice@example.com"].MaxConcurrent; got != 16 {
		t.Errorf("invalid put changed alice = %d; want 16", got)
	}
	if _, ok := next["x"]; ok {
		t.Error("key outside the prefix was accepted")
	}
}

func TestUserConcurrencyPrefixFor(t *testing.T) {
	if got := userConcurrencyPrefixFor(nil); got != DefaultUserConcurrencyPrefix {
		t.Errorf("nil config prefix = %q; want %q", got, DefaultUserConcurrencyPrefix)
	}
	if got := userConcurrencyPrefixFor(&EtcdConfig{}); got != DefaultUserConcurrencyPrefix {
		t.Errorf("unset prefix = %q; want %q", got, DefaultUserConcurrencyPrefix)
	}
	if got := userConcurrencyPrefixFor(&EtcdConfig{UserConcurrencyPrefix: "/custom/"}); got != "/custom/" {
		t.Errorf("explicit prefix = %q; want /custom/", got)
	}
}

func TestUserConcurrencyWarningsMentionUser(t *testing.T) {
	_, warnings := decodeUserConcurrencyKVs("/p/", []*mvccpb.KeyValue{
		{Key: []byte("/p/bad"), Value: []byte("nope")},
	})
	if len(warnings) != 1 || !strings.Contains(warnings[0], "bad") {
		t.Errorf("warnings = %v; want one mentioning the user", warnings)
	}
}
