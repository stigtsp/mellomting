package acme

import (
	"crypto"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"mellomting/internal/securefile"
)

// maxFileSize bounds every read from the storage directory.
const maxFileSize = 1 << 20

const (
	fileCert     = "certificate.pem"
	fileKey      = "certificate.key"
	fileMeta     = "certificate.json"
	fileOrder    = "order.json"
	fileAttempts = "attempts.json"
	fileAcctKey  = "account.key"
	fileAcctURL  = "account.json"
)

// IssuerDir names the per-issuer directory: the directory URL's host, kept
// readable, then a hash of the host, port and path, so two directory URLs
// never share a directory. A port other than 443 is kept as host_port.
// Anything outside a conservative character set becomes "_", so the name is
// always one path element.
func IssuerDir(directoryURL string) string {
	u, err := url.Parse(directoryURL)
	if err != nil || u.Hostname() == "" {
		return "issuer"
	}
	host := strings.ToLower(u.Hostname())
	if p := u.Port(); p != "" && p != "443" {
		host += ":" + p
	}
	sum := sha256.Sum256([]byte(host + strings.TrimRight(u.Path, "/")))
	name := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '.', r == '-':
			return r
		}
		return '_'
	}, host)
	return name + "-" + hex.EncodeToString(sum[:8])
}

// Store is the on-disk state of one issuer under one storage directory. It
// does no locking: one goroutine owns all issuance, and one Mellomting owns
// the directory.
type Store struct {
	parent string // storage_dir
	issuer string // IssuerDir name
	root   string // parent/issuer
}

// OpenStore creates storageDir/<issuer>/<domain> (0700) for every domain.
// Directories are made here and nowhere else: the sandbox applied afterwards
// denies mkdir. Existing ones must be owned by the effective user and not
// writable by group or others; a group or world read bit is tightened.
func OpenStore(storageDir, directoryURL string, domains []string) (*Store, error) {
	if !filepath.IsAbs(storageDir) {
		return nil, fmt.Errorf("acme storage_dir %q is not absolute", storageDir)
	}
	issuer := IssuerDir(directoryURL)
	s := &Store{
		parent: filepath.Clean(storageDir),
		issuer: issuer,
		root:   filepath.Join(filepath.Clean(storageDir), issuer),
	}
	// What exists is checked before anything is created, since MkdirAll
	// would follow a symlinked storage_dir and make the issuer directory
	// wherever it points. storage_dir may be a symlink (serve's P1 check
	// compares what it resolves to); the directories below it may not.
	if err := requireExistingOwnDir(s.parent, os.Stat); err != nil {
		return nil, err
	}
	if err := requireExistingOwnDir(s.root, os.Lstat); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(s.root, 0o700); err != nil {
		return nil, fmt.Errorf("acme storage: %w", err)
	}
	fi, err := os.Stat(s.parent)
	if err != nil {
		return nil, fmt.Errorf("acme storage: %w", err)
	}
	if err := requireOwnDir(s.parent, fi); err != nil {
		return nil, err
	}
	if err := requireDir(s.root); err != nil {
		return nil, err
	}
	if err := os.Chmod(s.root, 0o700); err != nil {
		return nil, fmt.Errorf("acme storage: %w", err)
	}
	for _, d := range domains {
		if d == "" || d == "." || d == ".." || strings.ContainsAny(d, "/\\\x00") || strings.Contains(d, "..") {
			return nil, fmt.Errorf("acme storage: %q is not a usable directory name", d)
		}
		dir := filepath.Join(s.root, d)
		fi, err := os.Lstat(dir)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			if err := os.Mkdir(dir, 0o700); err != nil {
				return nil, fmt.Errorf("acme storage: %w", err)
			}
			// The zero record goes down with the directory: startup can
			// still fail after this (a bind, the sandbox), and the next
			// start must not read the empty directory as a failed attempt.
			if err := s.SaveAttempts(d, Attempts{}); err != nil {
				return nil, fmt.Errorf("acme storage: %w", err)
			}
		case err != nil:
			return nil, fmt.Errorf("acme storage: %w", err)
		case !fi.IsDir():
			return nil, fmt.Errorf("acme storage: %s is not a directory", dir)
		default:
			if err := requireOwnDir(dir, fi); err != nil {
				return nil, err
			}
			if err := os.Chmod(dir, 0o700); err != nil {
				return nil, fmt.Errorf("acme storage: %w", err)
			}
		}
	}
	return s, nil
}

func requireDir(p string) error {
	fi, err := os.Lstat(p)
	if err != nil {
		return fmt.Errorf("acme storage: %w", err)
	}
	if !fi.IsDir() {
		return fmt.Errorf("acme storage: %s is not a directory", p)
	}
	return requireOwnDir(p, fi)
}

// requireExistingOwnDir applies requireOwnDir to p if stat finds it; a p
// that does not exist yet passes.
func requireExistingOwnDir(p string, stat func(string) (fs.FileInfo, error)) error {
	fi, err := stat(p)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return fmt.Errorf("acme storage: %w", err)
	case !fi.IsDir():
		return fmt.Errorf("acme storage: %s is not a directory", p)
	}
	return requireOwnDir(p, fi)
}

// requireOwnDir refuses a directory another user could have put files in:
// one owned by someone else, or writable by group or others. What is found
// there is read as Mellomting's own state.
func requireOwnDir(p string, fi fs.FileInfo) error {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && int(st.Uid) != os.Geteuid() {
		return fmt.Errorf("acme storage: %s is owned by uid %d, not this process's %d", p, st.Uid, os.Geteuid())
	}
	if fi.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("acme storage: %s has mode %04o: it must not be writable by group or others", p, fi.Mode().Perm())
	}
	return nil
}

func (s *Store) domainDir(domain string) string { return filepath.Join(s.root, domain) }

// tempSuffix is a variable so tests can force a collision.
var tempSuffix = func() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// writeFileAtomic writes name in dir through a fresh temporary file that is
// fsynced and renamed into place, then fsyncs dir: a rename lost in a power
// cut would bring back the older file, and an older attempts.json is valid
// yet omits the order just placed. The temporary is created O_EXCL and never
// truncated, so a leftover cannot be clobbered or followed.
func writeFileAtomic(dir, name string, data []byte) (err error) {
	var f *os.File
	var tmp string
	for range 8 {
		tmp = filepath.Join(dir, "."+name+".tmp-"+tempSuffix())
		f, err = os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if !errors.Is(err, fs.ErrExist) {
			break
		}
	}
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = os.Remove(tmp)
		}
	}()
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if err = os.Rename(tmp, filepath.Join(dir, name)); err != nil {
		return err
	}
	return syncDir(dir)
}

// syncDir is a variable so a test can see it called.
var syncDir = func(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	err = d.Sync()
	if cerr := d.Close(); err == nil {
		err = cerr
	}
	return err
}

// readPrivate reads a file holding key material. It refuses a symlink, a
// non-regular file and any group or world permission bit, checked on the open
// descriptor so the file cannot change between check and read.
func readPrivate(path string) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", filepath.Base(path))
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("%s has mode %04o: key files must not be accessible by group or others", filepath.Base(path), fi.Mode().Perm())
	}
	b, err := io.ReadAll(io.LimitReader(f, maxFileSize+1))
	if err != nil {
		return nil, err
	}
	if len(b) > maxFileSize {
		return nil, fmt.Errorf("%s exceeds %d bytes", filepath.Base(path), maxFileSize)
	}
	return b, nil
}

// CertMeta is certificate.json.
type CertMeta struct {
	NotAfter time.Time `json:"not_after"`
	ARI      *Window   `json:"ari,omitempty"`
	RenewAt  time.Time `json:"renew_at"`
}

func parseCertMeta(b []byte) (CertMeta, error) {
	var m CertMeta
	if err := json.Unmarshal(b, &m); err != nil {
		return CertMeta{}, err
	}
	return m, nil
}

// SaveCert stores the chain, the key and the metadata, in that order, each
// by rename. A crash before the chain rename leaves the old pair intact. A
// crash between the chain and key renames leaves the new chain beside the old
// key; LoadCert recovers by trying the new key saved in order.json (and
// NewManager writes it back), so the caller must clear the order only after
// SaveCert returns nil. A crash before the metadata rename leaves metadata
// LoadCert ignores because its expiry is not the chain's.
func (s *Store) SaveCert(domain string, chainPEM, keyPEM []byte, meta CertMeta) error {
	dir := s.domainDir(domain)
	mb, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	if err := writeFileAtomic(dir, fileCert, chainPEM); err != nil {
		return err
	}
	if err := writeFileAtomic(dir, fileKey, keyPEM); err != nil {
		return err
	}
	return writeFileAtomic(dir, fileMeta, mb)
}

// Preserve the serving pair before a future-dated renewal replaces it on disk.
func (s *Store) saveFallback(domain string, c *tls.Certificate) error {
	key, err := encodeKey(c.PrivateKey)
	if err != nil {
		return err
	}
	bundle := key
	for _, der := range c.Certificate {
		bundle = append(bundle, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})...)
	}
	return writeFileAtomic(s.domainDir(domain), "previous.pem", bundle)
}

func (s *Store) fallback(domain string, now time.Time) *tls.Certificate {
	b, err := readPrivate(filepath.Join(s.domainDir(domain), "previous.pem"))
	if err != nil {
		return nil
	}
	c, err := loadPair(domain, b, b)
	if err != nil || now.Before(c.Leaf.NotBefore) || !now.Before(c.Leaf.NotAfter) {
		return nil
	}
	return c
}

// SaveMeta replaces certificate.json alone, for a renewal window that moved.
func (s *Store) SaveMeta(domain string, meta CertMeta) error {
	mb, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	return writeFileAtomic(s.domainDir(domain), fileMeta, mb)
}

// LoadCert reads the domain's certificate. It refuses one whose leaf does
// not name exactly the domain. Metadata that is unreadable, or whose expiry
// differs from the leaf's (left over from another certificate), is ignored:
// the metadata falls back to the leaf's expiry with no ARI window and no
// renewal time, so the scheduler uses its default rule rather than a stale
// renewal time. If the stored key does not match the chain, the key saved in
// order.json is tried, which covers a crash between the chain and key writes;
// recovered is then that key, nil when certificate.key matched.
func (s *Store) LoadCert(domain string) (cert *tls.Certificate, meta CertMeta, recovered []byte, err error) {
	return loadCertFrom(s.domainDir(domain), domain)
}

func loadCertFrom(dir, domain string) (cert *tls.Certificate, meta CertMeta, recovered []byte, err error) {
	chain, err := securefile.ReadPublic(filepath.Join(dir, fileCert), maxFileSize)
	if err != nil {
		return nil, CertMeta{}, nil, err
	}
	key, err := readPrivate(filepath.Join(dir, fileKey))
	if err != nil {
		return nil, CertMeta{}, nil, err
	}
	cert, err = loadPair(domain, chain, key)
	if err != nil {
		ob, oerr := readPrivate(filepath.Join(dir, fileOrder))
		var o orderFile
		if oerr != nil || json.Unmarshal(ob, &o) != nil {
			return nil, CertMeta{}, nil, err
		}
		var err2 error
		if cert, err2 = loadPair(domain, chain, []byte(o.Key)); err2 != nil {
			return nil, CertMeta{}, nil, err
		}
		recovered = []byte(o.Key)
	}
	leaf := cert.Leaf
	meta = CertMeta{NotAfter: leaf.NotAfter}
	if mb, err := securefile.ReadPublic(filepath.Join(dir, fileMeta), maxFileSize); err == nil {
		if m, err := parseCertMeta(mb); err == nil && m.NotAfter.Equal(leaf.NotAfter) {
			meta = m
		}
	}
	return cert, meta, recovered, nil
}

// saveKey finishes a SaveCert cut short between the chain and key renames.
func (s *Store) saveKey(domain string, keyPEM []byte) error {
	return writeFileAtomic(s.domainDir(domain), fileKey, keyPEM)
}

// parseAttempts decodes attempts.json. On any error it returns Lost(now)
// alongside it, so a caller that only logs the error is still safe.
func parseAttempts(b []byte, now time.Time) (Attempts, error) {
	var a Attempts
	if err := json.Unmarshal(b, &a); err != nil || a.Failures < 0 {
		if err == nil {
			err = errors.New("negative failure count")
		}
		return Lost(now), err
	}
	return a, nil
}

// LoadAttempts returns the domain's record. OpenStore writes a zero record
// with every directory it creates, so a missing or unreadable record means a
// lost or damaged write, which is read as Lost(now): a restart never resets
// the backoff or the ceilings. The error is for logging and the value is
// always safe to use.
func (s *Store) LoadAttempts(domain string, now time.Time) (Attempts, error) {
	b, err := securefile.ReadPublic(filepath.Join(s.domainDir(domain), fileAttempts), maxFileSize)
	if err != nil {
		return Lost(now), err
	}
	return parseAttempts(b, now)
}

func (s *Store) SaveAttempts(domain string, a Attempts) error {
	b, err := json.Marshal(a)
	if err != nil {
		return err
	}
	return writeFileAtomic(s.domainDir(domain), fileAttempts, b)
}

type orderFile struct {
	URL     string    `json:"url"`
	Key     string    `json:"key"`
	Created time.Time `json:"created,omitzero"`
}

// StoredOrder is order.json: the in-flight order, the certificate key chosen
// for it, and when it was placed, so a stored order that never resolves is
// eventually given up.
type StoredOrder struct {
	URL     string
	Key     []byte
	Created time.Time
}

// SaveOrder records the in-flight order so a restart can resume rather than
// place a second order.
func (s *Store) SaveOrder(domain string, o StoredOrder) error {
	b, err := json.Marshal(orderFile{URL: o.URL, Key: string(o.Key), Created: o.Created})
	if err != nil {
		return err
	}
	return writeFileAtomic(s.domainDir(domain), fileOrder, b)
}

// LoadOrder returns the stored order. ok is false when there is none or it
// cannot be trusted (unreadable, malformed, or readable by others, since it
// carries a private key).
func (s *Store) LoadOrder(domain string) (StoredOrder, bool) {
	b, err := readPrivate(filepath.Join(s.domainDir(domain), fileOrder))
	if err != nil {
		return StoredOrder{}, false
	}
	var o orderFile
	if json.Unmarshal(b, &o) != nil || o.URL == "" || o.Key == "" {
		return StoredOrder{}, false
	}
	return StoredOrder{URL: o.URL, Key: []byte(o.Key), Created: o.Created}, true
}

// ClearOrder removes the stored order; a missing one is not an error.
func (s *Store) ClearOrder(domain string) error {
	err := os.Remove(filepath.Join(s.domainDir(domain), fileOrder))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

func (s *Store) SaveAccountKey(key crypto.Signer) error {
	b, err := encodeKey(key)
	if err != nil {
		return fmt.Errorf("account key: %w", err)
	}
	return writeFileAtomic(s.root, fileAcctKey, b)
}

func (s *Store) SaveAccountURL(accountURL string) error {
	b, err := json.Marshal(struct {
		URL string `json:"url"`
	}{accountURL})
	if err != nil {
		return err
	}
	return writeFileAtomic(s.root, fileAcctURL, b)
}

// LoadAccount returns the account key and URL. A missing key is an error
// wrapping fs.ErrNotExist. A key without a URL is returned with an empty URL:
// the key is written before registering, so that is the state after a crash
// in between.
func (s *Store) LoadAccount() (key crypto.Signer, accountURL string, err error) {
	kb, err := readPrivate(filepath.Join(s.root, fileAcctKey))
	if err != nil {
		return nil, "", err
	}
	k, err := parseKey(kb)
	if err != nil {
		return nil, "", fmt.Errorf("account key: %w", err)
	}
	ub, err := securefile.ReadPublic(filepath.Join(s.root, fileAcctURL), maxFileSize)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return k, "", nil
		}
		return nil, "", err
	}
	var a struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal(ub, &a); err != nil {
		return nil, "", fmt.Errorf("account url: %w", err)
	}
	return k, a.URL, nil
}

// PreviousIssuerCerts returns, for the given domains, certificates stored
// under other issuer directories of the same storage directory that are still
// valid at now and name exactly that domain. It is what keeps serving after
// directory_url changes. Where several issuers hold one, the latest expiry
// wins. Only real directories are scanned, one level deep.
func (s *Store) PreviousIssuerCerts(domains []string, now time.Time) map[string]*tls.Certificate {
	out := map[string]*tls.Certificate{}
	ents, err := os.ReadDir(s.parent)
	if err != nil {
		return out
	}

	for _, e := range ents {
		if !e.IsDir() || e.Name() == s.issuer {
			continue
		}
		for _, d := range domains {
			dir := filepath.Join(s.parent, e.Name(), d)
			if fi, err := os.Lstat(dir); err != nil || !fi.IsDir() {
				continue
			}
			cert, _, _, err := loadCertFrom(dir, d)
			if err != nil || now.Before(cert.Leaf.NotBefore) || !cert.Leaf.NotAfter.After(now) {
				continue
			}
			if cur := out[d]; cur == nil || cert.Leaf.NotAfter.After(cur.Leaf.NotAfter) {
				out[d] = cert
			}
		}
	}
	return out
}
