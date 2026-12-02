package portalauth

import (
	"strconv"
	"testing"
	"time"
)

type countingResolver struct {
	calls int
	valid map[string]Principal
}

func (c *countingResolver) Resolve(token string) (Principal, bool) {
	c.calls++
	p, ok := c.valid[token]
	return p, ok
}

func TestCachingResolverCachesSuccessesForTTL(t *testing.T) {
	inner := &countingResolver{valid: map[string]Principal{"av_good": {UserID: "u1", CustomerID: "c1"}}}
	c := NewCachingResolver(inner, time.Minute, 10)
	now := time.Unix(1000, 0)
	c.now = func() time.Time { return now }

	for i := 0; i < 5; i++ {
		p, ok := c.Resolve("av_good")
		if !ok || p.UserID != "u1" {
			t.Fatalf("resolve %d = %+v %v", i, p, ok)
		}
	}
	if inner.calls != 1 {
		t.Fatalf("inner called %d times, want 1", inner.calls)
	}

	// Failures are never cached.
	for i := 0; i < 3; i++ {
		if _, ok := c.Resolve("av_bad"); ok {
			t.Fatal("bad token resolved")
		}
	}
	if inner.calls != 4 {
		t.Fatalf("inner calls = %d, want 4", inner.calls)
	}

	// Revocation shows up once the TTL passes.
	delete(inner.valid, "av_good")
	now = now.Add(59 * time.Second)
	if _, ok := c.Resolve("av_good"); !ok {
		t.Fatal("within TTL: should still resolve from cache")
	}
	now = now.Add(2 * time.Second)
	if _, ok := c.Resolve("av_good"); ok {
		t.Fatal("after TTL: revoked token still resolves")
	}
}

func TestCachingResolverBounded(t *testing.T) {
	inner := &countingResolver{valid: map[string]Principal{}}
	for i := 0; i < 50; i++ {
		inner.valid["av_"+strconv.Itoa(i)] = Principal{UserID: strconv.Itoa(i)}
	}
	c := NewCachingResolver(inner, time.Minute, 10)
	now := time.Unix(1000, 0)
	c.now = func() time.Time { return now }
	for i := 0; i < 50; i++ {
		now = now.Add(time.Millisecond)
		if _, ok := c.Resolve("av_" + strconv.Itoa(i)); !ok {
			t.Fatal("resolve failed")
		}
		if c.Len() > 10 {
			t.Fatalf("cache grew to %d", c.Len())
		}
	}
	// The most recent token is still cached.
	before := inner.calls
	c.Resolve("av_49")
	if inner.calls != before {
		t.Error("most recent token was evicted")
	}
}
