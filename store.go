package main

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"sync"
	"syscall"
	"time"
)

// Key is one user's API key. Only the SHA-256 of the token is stored: keys are
// 256 random bits, so a fast hash is enough and nothing at rest can be replayed.
type Key struct {
	ID      string    `json:"id"`
	Hash    string    `json:"hash"`   // hex sha256 of the full token
	Prefix  string    `json:"prefix"` // first characters of the token, for support
	Owner   string    `json:"owner"`  // who it belongs to, e.g. "github:octocat" once sign-in exists
	Label   string    `json:"label,omitempty"`
	Created time.Time `json:"created"`
	Revoked time.Time `json:"revoked,omitzero"`
	// RevokedWhy: one of the why constants. It decides who may ask for the
	// balance of a revoked key; empty (keys revoked before 2026-12-23) = a person.
	RevokedWhy string `json:"revoked_why,omitempty"`
	// Suspended: refused until this time, with Reason shown to the caller.
	// Strikes counts suspensions; the guard bridge revokes on the second.
	Suspended time.Time `json:"suspended,omitzero"`
	Reason    string    `json:"reason,omitempty"`
	Strikes   int       `json:"strikes,omitempty"`
	// RefusedBy: providers' nodes that reported this key. Its requests do not go
	// to them; everything else works as before.
	RefusedBy []string `json:"refused_by,omitempty"`
	// Per-key overrides; 0 means the server default.
	MaxConcurrent int   `json:"max_concurrent,omitempty"`
	DailyTokens   int64 `json:"daily_tokens,omitempty"`
	// FreeUntil: DailyTokens applies until then, the server default after.
	FreeUntil time.Time `json:"free_until,omitzero"`
	// Claimed: the date in the message a staker signed for this key. Only a
	// newer message can replace the key, so a used signature is worthless.
	Claimed time.Time `json:"claimed,omitzero"`
	// Via: a keyed hash of the linked wallet that claimed it (linked.go);
	// empty = the withdrawal address itself.
	Via string `json:"via,omitempty"`
}

func (k *Key) Active() bool { return k.Revoked.IsZero() }

// Why a key was revoked. Ending a key does not take the money its holder
// prepaid, so the key can still ask it back; but a leaked key may be in a
// thief's hands, so there a person sends the balance to its owner.
const (
	whyAbuse  = "abuse"  // by the abuse checks or a trusted node's report, or by hand
	whyClosed = "closed" // no longer wanted
	whyLeaked = "leaked" // its owner says it leaked or was stolen
)

// SelfRefund: whoever has this revoked key may ask for its balance.
func (k *Key) SelfRefund() bool {
	return !k.Active() && (k.RevokedWhy == whyAbuse || k.RevokedWhy == whyClosed)
}

const tokenPrefix = "sk-bitllm-"

func hashToken(tok string) string {
	h := sha256.Sum256([]byte(tok))
	return hex.EncodeToString(h[:])
}

type keyFile struct {
	Keys []*Key `json:"keys"`
}

// Authenticator turns a presented token into a key. KeyStore is the only one
// today; a GitHub sign-in flow would issue keys through KeyStore.Create with
// Owner "github:<login>" and needs no change here.
type Authenticator interface {
	Lookup(token string) (*Key, bool)
	// LookupEnded finds a revoked key, for its balance only.
	LookupEnded(token string) (*Key, bool)
}

// KeyStore keeps keys in a JSON file. The admin CLI (and later the sign-up
// flow) writes it under an flock with an atomic rename; the server only
// reads it and reloads it when it is replaced, so a revoke takes
// effect within a second without a restart.
type KeyStore struct {
	path string

	mu      sync.Mutex
	byHash  map[string]*Key
	file    os.FileInfo // what byHash was read from
	checked time.Time
	logged  time.Time // the last failed reload in the log
}

func OpenKeyStore(path string) (*KeyStore, error) {
	s := &KeyStore{path: path, byHash: map[string]*Key{}}
	if err := s.reload(true); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *KeyStore) reload(force bool) error {
	st, err := os.Stat(s.path)
	if errors.Is(err, os.ErrNotExist) {
		s.byHash = map[string]*Key{}
		s.file = nil
		return nil
	}
	if err != nil {
		return err
	}
	// Every write is a new file, also when it has the time and size of the last.
	if !force && s.file != nil && os.SameFile(st, s.file) && st.ModTime().Equal(s.file.ModTime()) && st.Size() == s.file.Size() {
		return nil
	}
	kf, err := readKeyFile(s.path)
	if err != nil {
		return err
	}
	m := make(map[string]*Key, len(kf.Keys))
	for _, k := range kf.Keys {
		m[k.Hash] = k
	}
	s.byHash, s.file = m, st
	return nil
}

func (s *KeyStore) Lookup(token string) (*Key, bool) {
	k, ok := s.find(token)
	if !ok || !k.Active() {
		return nil, false
	}
	return k, true
}

func (s *KeyStore) LookupEnded(token string) (*Key, bool) {
	k, ok := s.find(token)
	if !ok || k.Active() {
		return nil, false
	}
	return k, true
}

func (s *KeyStore) find(token string) (*Key, bool) {
	if token == "" {
		return nil, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if now := time.Now(); now.Sub(s.checked) >= time.Second {
		s.checked = now
		if err := s.reload(false); err != nil {
			// Keep serving the last good set rather than lock everyone out.
			if now.Sub(s.logged) >= time.Minute { // anybody can cause a look
				s.logged = now
				logger.Error("key file reload failed", "err", err)
			}
			s.checked = time.Time{} // look again next time: what it says now may be old
		}
	}
	k, ok := s.byHash[hashToken(token)]
	if !ok { // perhaps issued a moment ago
		if err := s.reload(false); err == nil {
			k, ok = s.byHash[hashToken(token)]
		}
	}
	return k, ok
}

func readKeyFile(path string) (*keyFile, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return &keyFile{}, nil
	}
	if err != nil {
		return nil, err
	}
	var kf keyFile
	if err := json.Unmarshal(b, &kf); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &kf, nil
}

// editKeys runs fn on the key file under an exclusive lock and writes the
// result atomically.
func editKeys(path string, fn func(*keyFile) error) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	lf, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer lf.Close()
	if err := syscall.Flock(int(lf.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	defer syscall.Flock(int(lf.Fd()), syscall.LOCK_UN)
	kf, err := readKeyFile(path)
	if err != nil {
		return err
	}
	if err := fn(kf); err != nil {
		return err
	}
	return writeJSONAtomic(path, kf)
}

func writeJSONAtomic(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(path, append(b, '\n'))
}

func writeFileAtomic(path string, b []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return err
	}
	// Sync the parent so the rename itself survives a power loss; some
	// filesystems cannot sync a directory, and Windows cannot open one for it.
	if runtime.GOOS != "windows" {
		d, err := os.Open(filepath.Dir(path))
		if err == nil {
			err = d.Sync()
			if cerr := d.Close(); err == nil {
				err = cerr
			}
		}
		// The new file is in place either way: report this, but never as a
		// failed write, or a caller would undo a change that is on disk.
		if err != nil && !errors.Is(err, syscall.EINVAL) && !errors.Is(err, syscall.ENOTSUP) {
			logger.Warn("cannot sync directory after save", "path", path, "err", err)
		}
	}
	return nil
}

func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

// CreateKey adds a key and returns it with the plaintext token, which is never
// stored and must be shown to the user once.
func CreateKey(path, owner, label string) (*Key, string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return nil, "", err
	}
	k, tok := newKey(raw, owner, label)
	err := editKeys(path, func(kf *keyFile) error {
		kf.Keys = append(kf.Keys, k)
		return nil
	})
	if err != nil {
		return nil, "", err
	}
	return k, tok, nil
}

func newKey(raw []byte, owner, label string) (*Key, string) {
	tok := tokenPrefix + base64.RawURLEncoding.EncodeToString(raw)
	return &Key{
		ID:      "k_" + randomHex(6),
		Hash:    hashToken(tok),
		Prefix:  tok[:len(tokenPrefix)+4],
		Owner:   owner,
		Label:   label,
		Created: time.Now().UTC().Truncate(time.Second),
	}, tok
}

// RevokeKey ends a key for good, or corrects why an ended one was ended.
func RevokeKey(path, id, why string) error {
	if why != whyAbuse && why != whyClosed && why != whyLeaked {
		return fmt.Errorf("say why the key is revoked: %s, %s or %s", whyAbuse, whyClosed, whyLeaked)
	}
	return editKeys(path, func(kf *keyFile) error {
		for _, k := range kf.Keys {
			if k.ID == id {
				if !k.Active() && k.RevokedWhy == why {
					return fmt.Errorf("%s is already revoked (%s)", id, why)
				}
				if !k.Active() && k.RevokedWhy == whyLeaked && why != whyLeaked {
					// Reopening it would send held refunds to whoever has the key.
					return fmt.Errorf("%s was revoked as leaked, which cannot be changed; refund its owner through the admin API", id)
				}
				if k.Active() {
					k.Revoked = time.Now().UTC().Truncate(time.Second)
				}
				k.RevokedWhy = why
				return nil
			}
		}
		return fmt.Errorf("no key %s", id)
	})
}

// SuspendKey refuses a key for d and counts a strike; with revoke it is
// revoked for good instead. Returns the strikes after this one.
func SuspendKey(path, id string, d time.Duration, reason string, revoke bool) (int, error) {
	strikes := 0
	err := editKeys(path, func(kf *keyFile) error {
		for _, k := range kf.Keys {
			if k.ID == id {
				now := time.Now().UTC().Truncate(time.Second)
				k.Strikes++
				strikes = k.Strikes
				k.Reason = reason
				if revoke {
					if k.Active() {
						k.Revoked, k.RevokedWhy = now, whyAbuse
					}
					return nil
				}
				k.Suspended = now.Add(d)
				return nil
			}
		}
		return fmt.Errorf("no key %s", id)
	})
	return strikes, err
}

// maxRefusedBy bounds the nodes that can refuse one key.
const maxRefusedBy = 50

// RefuseKey keeps a key's requests from a provider's node, from now on.
func RefuseKey(path, id, node string) error {
	return editKeys(path, func(kf *keyFile) error {
		for _, k := range kf.Keys {
			if k.ID != id {
				continue
			}
			if slices.Contains(k.RefusedBy, node) {
				return nil
			}
			if len(k.RefusedBy) >= maxRefusedBy {
				return fmt.Errorf("%d nodes refuse this key already, the most there can be: write to the pool's operator", maxRefusedBy)
			}
			k.RefusedBy = append(k.RefusedBy, node)
			return nil
		}
		return fmt.Errorf("no key %s", id)
	})
}

// --- usage ---

type Counts struct {
	Requests int64 `json:"requests"`
	Input    int64 `json:"input_tokens"`
	Output   int64 `json:"output_tokens"`
}

func (c Counts) Total() int64 { return c.Input + c.Output }

// Usage counts tokens per key per UTC day. The server is its only writer; it
// keeps the counts in memory and writes them out every few seconds and at
// shutdown, so the admin CLI sees them a few seconds late.
type Usage struct {
	path string
	keep int // days kept

	mu    sync.Mutex
	days  map[string]map[string]*Counts // "2006-01-02" -> key id -> counts
	dirty bool
}

func day(t time.Time) string { return t.UTC().Format(time.DateOnly) }

func OpenUsage(path string) (*Usage, error) {
	u := &Usage{path: path, keep: 35, days: map[string]map[string]*Counts{}}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return u, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, &u.days); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return u, nil
}

func (u *Usage) Today(id string) Counts {
	u.mu.Lock()
	defer u.mu.Unlock()
	if c := u.days[day(time.Now())][id]; c != nil {
		return *c
	}
	return Counts{}
}

func (u *Usage) Add(id string, in, out int64) {
	u.mu.Lock()
	defer u.mu.Unlock()
	d := day(time.Now())
	m := u.days[d]
	if m == nil {
		m = map[string]*Counts{}
		u.days[d] = m
	}
	c := m[id]
	if c == nil {
		c = &Counts{}
		m[id] = c
	}
	c.Requests++
	c.Input += in
	c.Output += out
	u.dirty = true
}

func (u *Usage) Flush() error {
	u.mu.Lock()
	if !u.dirty || u.path == "" {
		u.mu.Unlock()
		return nil
	}
	var ds []string
	for d := range u.days {
		ds = append(ds, d)
	}
	sort.Strings(ds)
	for len(ds) > u.keep {
		delete(u.days, ds[0])
		ds = ds[1:]
	}
	var v any
	b, err := json.Marshal(u.days)
	if err == nil {
		err = json.Unmarshal(b, &v) // a snapshot, so the write runs unlocked
	}
	u.dirty = false
	u.mu.Unlock()
	if err == nil {
		err = writeJSONAtomic(u.path, v)
	}
	if err != nil {
		u.mu.Lock()
		u.dirty = true
		u.mu.Unlock()
	}
	return err
}

// Snapshot returns a copy of all kept days.
func (u *Usage) Snapshot() map[string]map[string]Counts {
	u.mu.Lock()
	defer u.mu.Unlock()
	out := map[string]map[string]Counts{}
	for d, m := range u.days {
		out[d] = map[string]Counts{}
		for id, c := range m {
			out[d][id] = *c
		}
	}
	return out
}

// refundHolds reads the key file and tells for which keys refunds they asked
// for themselves must wait for a person: ended for a reason that leaves the
// holder in doubt, or not on file. When the file cannot be read, all wait.
func refundHolds(path string) func(id string) bool {
	pay := map[string]bool{}
	if kf, err := readKeyFile(path); err != nil {
		logger.Error("refunds held: cannot read keys", "err", err)
	} else {
		for _, k := range kf.Keys {
			pay[k.ID] = k.Active() || k.SelfRefund()
		}
	}
	return func(id string) bool { return !pay[id] }
}
