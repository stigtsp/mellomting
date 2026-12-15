package acme

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"errors"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/mholt/acmez/v3/acme"
)

const fileNextKey = "account.next.key"

// Persist both signers before keyChange. After a lost response only the CA
// can tell us which signer owns the account. GetAccount never creates one.
func (m *Manager) rollAccount(ctx context.Context, old acme.Account) (acme.Account, error) {
	path := filepath.Join(m.store.root, fileNextKey)
	b, err := readPrivate(path)
	var next *ecdsa.PrivateKey
	switch {
	case errors.Is(err, fs.ErrNotExist):
		next, err = ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
		if err != nil {
			return acme.Account{}, err
		}
		b, err = encodeKey(next)
		if err != nil {
			return acme.Account{}, err
		}
		if err := writeFileAtomic(m.store.root, fileNextKey, b); err != nil {
			return acme.Account{}, localf("storage: staging account key: %w", err)
		}
	case err != nil:
		return acme.Account{}, localf("storage: staged account key: %w", err)
	default:
		next, err = parseKey(b)
		if err != nil || legacyKey(next) {
			return acme.Account{}, localf("invalid staged P-384 account key")
		}
		found, err := m.client.GetAccount(ctx, acme.Account{PrivateKey: next})
		if err == nil {
			if found.Location == "" || (old.Location != "" && old.Location != found.Location) {
				return acme.Account{}, localf("staged key belongs to an unexpected ACME account")
			}
			found.PrivateKey = next
			return m.promoteAccount(found)
		}
		if !isProblemType(err, acme.ProblemTypeAccountDoesNotExist) {
			return acme.Account{}, err
		}
	}

	// A reset CA can lose the account. Also handle a crash between
	// registration and saving its URL without creating a second account.
	found, err := m.client.GetAccount(ctx, acme.Account{PrivateKey: old.PrivateKey})
	if isProblemType(err, acme.ProblemTypeAccountDoesNotExist) {
		if err := m.store.SaveAccountURL(""); err != nil {
			return acme.Account{}, localf("storage: clearing stale account URL: %w", err)
		}
		if err := m.store.promoteKey(); err != nil {
			return acme.Account{}, err
		}
		return m.register(ctx, next)
	}
	if err != nil {
		return acme.Account{}, err
	}
	if found.Location == "" || (old.Location != "" && old.Location != found.Location) {
		return acme.Account{}, localf("CA returned an unexpected account URL")
	}
	old.Location = found.Location
	dir, err := m.client.GetDirectory(ctx)
	if err != nil {
		return acme.Account{}, err
	}
	if dir.KeyChange == "" {
		return acme.Account{}, localf("CA does not advertise account key rollover")
	}
	changed, err := m.client.AccountKeyRollover(ctx, old, next)
	if err != nil {
		return acme.Account{}, err
	}
	return m.promoteAccount(changed)
}

func (s *Store) promoteKey() error {
	if err := os.Rename(filepath.Join(s.root, fileNextKey), filepath.Join(s.root, fileAcctKey)); err != nil {
		return localf("storage: replacing account key: %w", err)
	}
	return syncDir(s.root)
}

func (m *Manager) promoteAccount(a acme.Account) (acme.Account, error) {
	if err := m.store.SaveAccountURL(a.Location); err != nil {
		return acme.Account{}, localf("storage: saving account URL: %w", err)
	}
	if err := m.store.promoteKey(); err != nil {
		return acme.Account{}, err
	}
	m.account = &a
	m.log.Info("acme account key rotated to P-384", "issuer", m.issuerHost)
	return a, nil
}
