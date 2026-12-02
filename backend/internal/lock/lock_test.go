package lock

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

type memItem struct {
	owner     string
	expiresAt time.Time
}

type memLockStore struct {
	mu     sync.Mutex
	items  map[string]memItem
	fences map[string]uint64
	renews int
}

func newMemLockStore() *memLockStore {
	return &memLockStore{
		items:  map[string]memItem{},
		fences: map[string]uint64{},
	}
}

func (m *memLockStore) SetNX(_ context.Context, key, owner string, ttl time.Duration) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	if cur, ok := m.items[key]; ok && now.Before(cur.expiresAt) {
		return false, nil
	}
	m.items[key] = memItem{owner: owner, expiresAt: now.Add(ttl)}
	return true, nil
}

func (m *memLockStore) AcquireFenced(_ context.Context, key, owner string, ttl time.Duration) (bool, uint64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	if cur, ok := m.items[key]; ok && now.Before(cur.expiresAt) {
		return false, 0, nil
	}
	m.items[key] = memItem{owner: owner, expiresAt: now.Add(ttl)}
	m.fences[key]++
	return true, m.fences[key], nil
}

func (m *memLockStore) Renew(_ context.Context, key, owner string, ttl time.Duration) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, ok := m.items[key]
	if !ok || time.Now().After(cur.expiresAt) || cur.owner != owner {
		return false, nil
	}
	m.items[key] = memItem{owner: owner, expiresAt: time.Now().Add(ttl)}
	m.renews++
	return true, nil
}

func (m *memLockStore) Unlock(_ context.Context, key, owner string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, ok := m.items[key]
	if !ok || cur.owner != owner {
		return false, nil
	}
	delete(m.items, key)
	return true, nil
}

func TestDistributedLock_WatchdogAndAntiAccidentalDelete(t *testing.T) {
	store := newMemLockStore()
	ctx := context.Background()

	lease1, err := Acquire(ctx, store, "settle:board1", 150*time.Millisecond)
	if err != nil {
		t.Fatalf("acquire 1 failed: %v", err)
	}

	// Second caller cannot acquire while lease1 is active.
	if _, err := Acquire(ctx, store, "settle:board1", 150*time.Millisecond); !errors.Is(err, ErrNotAcquired) {
		t.Fatalf("expected ErrNotAcquired, got %v", err)
	}

	// Wait long enough for Watchdog to renew multiple times past initial TTL.
	time.Sleep(260 * time.Millisecond)

	store.mu.Lock()
	renews := store.renews
	store.mu.Unlock()
	if renews < 2 {
		t.Fatalf("expected watchdog to renew at least twice, got %d", renews)
	}

	// Simulate lease1 lost / stolen by another owner -> Release must NOT delete owner2's lock.
	store.mu.Lock()
	store.items["settle:board1"] = memItem{owner: "other-owner", expiresAt: time.Now().Add(time.Minute)}
	store.mu.Unlock()

	if err := lease1.Release(ctx); err != nil {
		t.Fatalf("release failed: %v", err)
	}
	store.mu.Lock()
	cur := store.items["settle:board1"]
	store.mu.Unlock()
	if cur.owner != "other-owner" {
		t.Fatalf("owner check failed: lease1 deleted another holder's lock")
	}
}

func TestDistributedLock_FencingTokenMonotonicity(t *testing.T) {
	store := newMemLockStore()
	ctx := context.Background()

	l1, err := Acquire(ctx, store, "settle:season2", 150*time.Millisecond)
	if err != nil {
		t.Fatalf("acquire 1 failed: %v", err)
	}
	t1 := l1.FencingToken()
	if err := l1.Release(ctx); err != nil {
		t.Fatalf("release 1 failed: %v", err)
	}

	l2, err := Acquire(ctx, store, "settle:season2", 150*time.Millisecond)
	if err != nil {
		t.Fatalf("acquire 2 failed: %v", err)
	}
	t2 := l2.FencingToken()
	_ = l2.Release(ctx)

	if t1 == 0 || t2 <= t1 {
		t.Fatalf("expected strictly monotonic fencing tokens, got t1=%d t2=%d", t1, t2)
	}
}

func TestRedisStoreSlotKeyHashTagsMatch(t *testing.T) {
	base := "mv:lock:settle:sky-island:weekly:s1"
	lockKey := slotKey(base)
	fenceKey := slotKey(base) + ":fence"
	if lockKey != "{"+base+"}" {
		t.Fatalf("unexpected slotKey: %q", lockKey)
	}
	extractTag := func(k string) string {
		s := 0
		for i := 0; i < len(k); i++ {
			if k[i] == '{' {
				s = i + 1
			} else if k[i] == '}' && s > 0 {
				return k[s:i]
			}
		}
		return ""
	}
	if extractTag(lockKey) == "" || extractTag(lockKey) != extractTag(fenceKey) {
		t.Fatalf("lock key %q and fence key %q must share identical Redis Cluster hash tag", lockKey, fenceKey)
	}
}
