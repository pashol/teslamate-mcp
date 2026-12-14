package main

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/go-jose/go-jose/v3"
	"github.com/ory/fosite"
	bolt "go.etcd.io/bbolt"
)

// Each issuance or rotation uses a single writable transaction. Fosite calls
// multiple storage methods in it; nothing is returned until commit succeeds.
type txKey struct{}
type store struct {
	db   *bolt.DB
	seal cipher.AEAD
	cfg  *providerConfig
}

var bucket = []byte("oauth-v1")
var invalid = errors.New("invalid authorization")

const refreshLife = 30 * 24 * time.Hour

// refreshReplayGrace bounds the window in which presenting a just-rotated
// refresh token again returns the pair it was rotated into, instead of
// revoking the family. Parallel clients (ChatGPT's connector workers) race
// one rotation; the loser must not kill the winner's grant.
const refreshReplayGrace = 30 * time.Second

// spentRecord is what a rotated refresh token leaves behind: the family it
// belonged to (kept for the token's full life so a late replay is still
// treated as theft) plus, for the grace window, the pair it rotated into.
type spentRecord struct {
	Family      string
	Access      string
	Refresh     string
	Scope       string
	ExpiresIn   int64
	At          int64
	ReplayUntil int64
}

func (s *store) readSpent(tx *bolt.Tx, sig string) (spentRecord, bool) {
	var rec spentRecord
	if err := s.read(tx, "spent", sig, &rec); err == nil && (rec.Family != "" || rec.Access != "") {
		return rec, true
	}
	// Records written before spentRecord existed hold the bare family ID.
	var family string
	if err := s.read(tx, "spent", sig, &family); err == nil {
		return spentRecord{Family: family}, true
	}
	return spentRecord{}, false
}

func openStore(cfg *providerConfig) (*store, error) {
	block, err := aes.NewCipher(cfg.key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return nil, err
	}
	if err = os.MkdirAll(cfg.dir, 0700); err != nil {
		return nil, err
	}
	db, err := bolt.Open(filepath.Join(cfg.dir, "oidc-v1.db"), 0600, &bolt.Options{Timeout: time.Second})
	if err != nil {
		return nil, err
	}
	s := &store{db, aead, cfg}
	// Policy changes invalidate old sessions permanently, including switch-back.
	emails := make([]string, 0, len(cfg.allowed))
	for e := range cfg.allowed {
		emails = append(emails, e)
	}
	sort.Strings(emails)
	policy, _ := json.Marshal([]any{cfg.base, cfg.issuer, cfg.id, emails, sha256.Sum256([]byte(cfg.signing))})
	err = db.Update(func(tx *bolt.Tx) error {
		if tx.Bucket(bucket) != nil {
			var old string
			if err := s.read(tx, "policy", "v1", &old); err != nil {
				return errors.New("cannot authenticate OAuth store; check storage key")
			}
			if old == string(policy) {
				return nil
			}
			if err := tx.DeleteBucket(bucket); err != nil {
				return err
			}
		}
		if _, err := tx.CreateBucket(bucket); err != nil {
			return err
		}
		return s.put(tx, "policy", "v1", string(policy), 0)
	})
	if err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}
func recordKey(kind, id string) []byte {
	sum := sha256.Sum256([]byte(kind + ":" + id))
	return append([]byte(kind+":"), sum[:]...)
}

// Reserve capacity independently for public clients, short-lived codes and
// authenticated grants. A family owns one access/refresh pair; rotation replaces
// that pair atomically, and revocation only deletes records.
func reserve(b *bolt.Bucket, kind string) error {
	var limit int
	switch kind {
	case "client":
		limit = 512
	case "code":
		limit = 128
	case "family":
		limit = 1024
	case "spent":
		limit = 4096
	default:
		return nil
	}
	prefix := []byte(kind + ":")
	c := b.Cursor()
	var oldest []byte
	var expiry uint64
	for k, v := c.Seek(prefix); bytes.HasPrefix(k, prefix); k, v = c.Next() {
		limit--
		if kind == "spent" {
			if len(v) < 8 {
				return invalid
			}
			if exp := binary.BigEndian.Uint64(v); oldest == nil || exp < expiry {
				oldest = append(oldest[:0], k...)
				expiry = exp
			}
		}
	}
	if limit > 0 {
		return nil
	}
	// Evicted spent tokens are still invalid. Only the association used to
	// revoke a family on replay has a bounded history.
	if kind == "spent" {
		return b.Delete(oldest)
	}
	return errors.New("OAuth storage limit")
}
func (s *store) put(tx *bolt.Tx, kind, id string, value any, ttl time.Duration) error {
	b := tx.Bucket(bucket)
	if err := reserve(b, kind); err != nil {
		return err
	}
	plain, err := json.Marshal(value)
	if err != nil {
		return err
	}
	var exp uint64
	if ttl > 0 {
		exp = uint64(time.Now().Add(ttl).Unix())
	}
	header := binary.BigEndian.AppendUint64(nil, exp)
	key := recordKey(kind, id)
	return b.Put(key, s.seal.Seal(header, nil, plain, append(key, header...)))
}
func (s *store) read(tx *bolt.Tx, kind, id string, out any) error {
	key := recordKey(kind, id)
	raw := tx.Bucket(bucket).Get(key)
	if len(raw) < 8 {
		return fosite.ErrNotFound
	}
	exp := binary.BigEndian.Uint64(raw)
	if exp != 0 && exp <= uint64(time.Now().Unix()) {
		return fosite.ErrNotFound
	}
	plain, err := s.seal.Open(nil, nil, raw[8:], append(key, raw[:8]...))
	if err != nil {
		return invalid
	}
	return json.Unmarshal(plain, out)
}
func (s *store) update(ctx context.Context, fn func(context.Context) error) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucket)
		now := uint64(time.Now().Unix())
		var stale [][]byte
		if err := b.ForEach(func(k, v []byte) error {
			if len(v) < 8 {
				return invalid
			}
			if exp := binary.BigEndian.Uint64(v); exp > 0 && exp <= now {
				stale = append(stale, append([]byte(nil), k...))
			}
			return nil
		}); err != nil {
			return err
		}
		for _, k := range stale {
			if err := b.Delete(k); err != nil {
				return err
			}
		}
		return fn(context.WithValue(ctx, txKey{}, tx))
	})
}
func txFrom(ctx context.Context) *bolt.Tx { return ctx.Value(txKey{}).(*bolt.Tx) }
func (s *store) GetClient(ctx context.Context, id string) (fosite.Client, error) {
	if m := chatGPTID.FindStringSubmatch(id); m != nil {
		keys, _ := ctx.Value(assertionKeys{}).(*jose.JSONWebKeySet)
		return &fosite.DefaultOpenIDConnectClient{
			DefaultClient:           &fosite.DefaultClient{ID: id, RedirectURIs: []string{"https://chatgpt.com/connector/oauth/" + m[1]}, Scopes: scopes, GrantTypes: []string{"authorization_code", "refresh_token"}, ResponseTypes: []string{"code"}},
			TokenEndpointAuthMethod: "private_key_jwt", TokenEndpointAuthSigningAlgorithm: "RS256", JSONWebKeys: keys,
		}, nil
	}
	var c fosite.DefaultClient
	err := s.read(txFrom(ctx), "client", id, &c)
	return &c, err
}

func (*store) ClientAssertionJWTValid(ctx context.Context, id string) error {
	if txFrom(ctx).Bucket(bucket).Get(recordKey("assertion", id)) != nil {
		return invalid
	}
	return nil
}
func (s *store) SetClientAssertionJWT(ctx context.Context, id string, exp time.Time) error {
	ttl := time.Until(exp)
	if ttl <= 0 || ttl > time.Hour {
		return invalid
	}
	return s.put(txFrom(ctx), "assertion", id, true, ttl+time.Second)
}
func (s *store) load(ctx context.Context, kind, id string) (fosite.Requester, error) {
	r := fosite.NewRequest()
	r.Session = &fosite.DefaultSession{}
	if err := s.read(txFrom(ctx), kind, id, r); err != nil {
		return nil, err
	}
	if r.Session.GetSubject() == "" || !s.cfg.allowed[r.Session.GetUsername()] {
		return nil, invalid
	}
	return r, nil
}
func (s *store) save(ctx context.Context, kind, id string, r fosite.Requester, ttl time.Duration) error {
	return s.put(txFrom(ctx), kind, id, r, ttl)
}
func remove(ctx context.Context, kind, id string) error {
	return txFrom(ctx).Bucket(bucket).Delete(recordKey(kind, id))
}
func (s *store) CreateAuthorizeCodeSession(ctx context.Context, id string, r fosite.Requester) error {
	return s.save(ctx, "code", id, r, 2*time.Minute)
}
func (s *store) GetAuthorizeCodeSession(ctx context.Context, id string, _ fosite.Session) (fosite.Requester, error) {
	return s.load(ctx, "code", id)
}
func (s *store) InvalidateAuthorizeCodeSession(ctx context.Context, id string) error {
	return remove(ctx, "code", id)
}
func (s *store) CreatePKCERequestSession(ctx context.Context, id string, r fosite.Requester) error {
	return s.save(ctx, "pkce", id, r, 2*time.Minute)
}
func (s *store) GetPKCERequestSession(ctx context.Context, id string, _ fosite.Session) (fosite.Requester, error) {
	return s.load(ctx, "pkce", id)
}
func (s *store) DeletePKCERequestSession(ctx context.Context, id string) error {
	return remove(ctx, "pkce", id)
}
func (s *store) CreateAccessTokenSession(ctx context.Context, id string, r fosite.Requester) error {
	return s.save(ctx, "access", id, r, time.Hour)
}
func (s *store) GetAccessTokenSession(ctx context.Context, id string, _ fosite.Session) (fosite.Requester, error) {
	return s.load(ctx, "access", id)
}
func (s *store) DeleteAccessTokenSession(ctx context.Context, id string) error {
	return remove(ctx, "access", id)
}

type tokenPair struct{ Access, Refresh string }

func (s *store) CreateRefreshTokenSession(ctx context.Context, id, access string, r fosite.Requester) error {
	if err := s.put(txFrom(ctx), "family", r.GetID(), tokenPair{access, id}, refreshLife); err != nil {
		return err
	}
	return s.save(ctx, "refresh", id, r, refreshLife)
}
func (s *store) GetRefreshTokenSession(ctx context.Context, id string, _ fosite.Session) (fosite.Requester, error) {
	return s.load(ctx, "refresh", id)
}
func (s *store) DeleteRefreshTokenSession(ctx context.Context, id string) error {
	return remove(ctx, "refresh", id)
}
func (s *store) RotateRefreshToken(ctx context.Context, requestID, id string) error {
	if err := s.put(txFrom(ctx), "spent", id, spentRecord{Family: requestID}, refreshLife); err != nil {
		return err
	}
	return s.RevokeRefreshToken(ctx, requestID)
}
func (s *store) RevokeRefreshToken(ctx context.Context, id string) error {
	var pair tokenPair
	err := s.read(txFrom(ctx), "family", id, &pair)
	if errors.Is(err, fosite.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := remove(ctx, "access", pair.Access); err != nil {
		return err
	}
	if err := remove(ctx, "refresh", pair.Refresh); err != nil {
		return err
	}
	return remove(ctx, "family", id)
}
func (s *store) RevokeAccessToken(ctx context.Context, id string) error {
	return s.RevokeRefreshToken(ctx, id)
}
