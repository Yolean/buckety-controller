package mailbridge

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// accountsFile is mailbridge's accounts file (its SPEC, Accounts;
// its README, Accounts file):
//
//	{"accounts": [{"id": "...", "sha256": "<hex>", "senders": ["..."]}]}
//
// The bridge refuses unknown fields, a duplicate id or hash, an entry
// without senders, and keeps what it had loaded; the driver refuses
// the same before it writes, so that it never makes a file the bridge
// would ignore.
type accountsFile struct {
	Accounts []account `json:"accounts"`
}

type account struct {
	ID      string   `json:"id"`
	SHA256  string   `json:"sha256"`
	Senders []string `json:"senders"`
}

// parseAccounts reads the file; empty data is a file with no
// accounts.
func parseAccounts(data []byte) (*accountsFile, error) {
	f := &accountsFile{}
	if len(bytes.TrimSpace(data)) == 0 {
		return f, nil
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(f); err != nil {
		return nil, fmt.Errorf("the accounts file does not parse: %w", err)
	}
	if err := f.check(); err != nil {
		return nil, err
	}
	return f, nil
}

// check applies the bridge's rules.
func (f *accountsFile) check() error {
	ids := map[string]bool{}
	hashes := map[string]bool{}
	for i, a := range f.Accounts {
		switch {
		case a.ID == "":
			return fmt.Errorf("the accounts file's entry %d has no id", i)
		case ids[a.ID]:
			return fmt.Errorf("the accounts file has id %q more than once", a.ID)
		case hashes[strings.ToLower(a.SHA256)]:
			return fmt.Errorf("the accounts file has the sha256 of account %q more than once", a.ID)
		case len(a.Senders) == 0:
			return fmt.Errorf("the accounts file's account %q has no senders", a.ID)
		}
		if raw, err := hex.DecodeString(a.SHA256); err != nil || len(raw) != sha256.Size {
			return fmt.Errorf("the accounts file's account %q: sha256 must be 64 hex characters", a.ID)
		}
		ids[a.ID] = true
		hashes[strings.ToLower(a.SHA256)] = true
	}
	return nil
}

// marshal writes the file the way the driver always does, so that a
// file it wrote reads back byte for byte.
func (f *accountsFile) marshal() []byte {
	if f.Accounts == nil {
		f.Accounts = []account{}
	}
	b, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		// Only strings and slices of strings: cannot fail.
		panic(err)
	}
	return append(b, '\n')
}

// upsert sets the entry id to hash and senders. It refuses a hash
// that another entry has, which would make the bridge refuse the
// file. It reports whether the file changed.
func (f *accountsFile) upsert(id, hash string, senders []string) (bool, error) {
	for _, a := range f.Accounts {
		if a.ID != id && strings.EqualFold(a.SHA256, hash) {
			return false, fmt.Errorf("account %q already has this key's hash; refusing to give one key to two accounts", a.ID)
		}
	}
	for i, a := range f.Accounts {
		if a.ID == id {
			if a.SHA256 == hash && slices.Equal(a.Senders, senders) {
				return false, nil
			}
			f.Accounts[i] = account{ID: id, SHA256: hash, Senders: senders}
			return true, nil
		}
	}
	f.Accounts = append(f.Accounts, account{ID: id, SHA256: hash, Senders: senders})
	return true, nil
}

// remove drops the entry id and reports whether there was one.
func (f *accountsFile) remove(id string) bool {
	n := len(f.Accounts)
	f.Accounts = slices.DeleteFunc(f.Accounts, func(a account) bool { return a.ID == id })
	return len(f.Accounts) != n
}

// hasSender reports whether an entry lists the address as a sender,
// case-insensitively, as the bridge matches. A domain sender (no @)
// does not count: it is a platform's account for a whole domain, not
// the sender of a Buckety.
func (f *accountsFile) hasSender(address string) bool {
	for _, a := range f.Accounts {
		for _, s := range a.Senders {
			if strings.EqualFold(strings.TrimSpace(s), address) {
				return true
			}
		}
	}
	return false
}

// hashKey is the hex SHA-256 of a key, as the accounts file holds it.
func hashKey(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}
