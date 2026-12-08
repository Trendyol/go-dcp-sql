package couchbase

import (
	"testing"
	"time"
)

func TestEventConstructors(t *testing.T) {
	now := time.Now().UTC()
	m := NewMutateEvent(nil, []byte("k1"), []byte("v1"), "orders", now, 11, 2)
	if !m.IsMutated || m.IsDeleted || m.IsExpired || string(m.Key) != "k1" || string(m.Value) != "v1" || m.Cas != 11 || m.VbID != 2 {
		t.Fatalf("unexpected mutate event: %+v", m)
	}
	d := NewDeleteEvent(nil, []byte("k2"), []byte("body"), "orders", now, 12, 3)
	if !d.IsDeleted || d.IsMutated || d.IsExpired || string(d.Value) != "body" {
		t.Fatalf("unexpected delete event: %+v", d)
	}
	e := NewExpireEvent(nil, []byte("k3"), nil, "orders", now, 13, 4)
	if !e.IsExpired || e.IsMutated || e.IsDeleted || e.CollectionName != "orders" {
		t.Fatalf("unexpected expire event: %+v", e)
	}
}
