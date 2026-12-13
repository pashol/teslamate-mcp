package main

import (
	"context"
	bolt "go.etcd.io/bbolt"
	"net/url"
	"strconv"
	"testing"
	"time"
)

func TestRegistrationSaturation(t *testing.T) {
	f := setupFlow(t)
	_, refresh := f.exchange(f.authorize())
	// Fill with real sealed rows over several commits, as public registration would.
	full := false
	for i := 0; i < 4200 && !full; i += 100 {
		err := f.b.db.Update(func(tx *bolt.Tx) error {
			for n := i; n < i+100; n++ {
				if err := f.b.put(tx, "client", strconv.Itoa(n), "test", time.Hour); err != nil {
					full = true
					return nil // commit the rows that fit
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	f.request("POST", "/register", `{"redirect_uris":["`+redirect+`"]}`, 503)
	access, next := f.exchange(refresh)
	f.list(access, 200)
	f.request("POST", "/revoke", url.Values{"client_id": {f.id}, "token": {next.Get("refresh_token")}}.Encode(), 200)
	f.list(access, 401)
}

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
