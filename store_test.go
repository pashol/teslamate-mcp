package main

import (
	"context"
	bolt "go.etcd.io/bbolt"
	"testing"
	"time"
)

func TestCorruptRecord(t *testing.T) {
	googleEnv(t)
	cfg, err := loadProvider()
	if err != nil {
		t.Fatal(err)
	}
	s, err := openStore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer s.db.Close()
	err = s.update(context.Background(), func(ctx context.Context) error {
		tx := txFrom(ctx)
		if err := s.put(tx, "test", "first", "value", time.Minute); err != nil {
			return err
		}
		b := tx.Bucket(bucket)
		raw := append([]byte(nil), b.Get(recordKey("test", "first"))...)
		if err := b.Put(recordKey("test", "second"), raw); err != nil {
			return err
		}
		raw2 := append([]byte(nil), raw...)
		raw2[len(raw2)-1] ^= 1
		return b.Put(recordKey("test", "first"), raw2)
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.db.View(func(tx *bolt.Tx) error {
		for _, id := range []string{"first", "second"} {
			var value string
			if s.read(tx, "test", id, &value) == nil {
				t.Fatal("accepted corrupt or swapped record")
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
