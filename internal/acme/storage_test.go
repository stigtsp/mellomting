package acme

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"io/fs"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const testDirectory = "https://ca.example/directory"

type testCert struct {
	chain, key []byte
	notAfter   time.Time
}

func makeCert(t *testing.T, notAfter time.Time, names ...string) testCert {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: names[0]},
		DNSNames:     names,
		NotBefore:    notAfter.Add(-90 * 24 * time.Hour),
		NotAfter:     notAfter,
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &k.PublicKey, k)
	if err != nil {
		t.Fatal(err)
	}
	kd, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		t.Fatal(err)
	}
	return testCert{
		chain:    pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		key:      pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kd}),
		notAfter: notAfter.UTC().Truncate(time.Second),
	}
}

func openTestStore(t *testing.T, dir string, domains ...string) *Store {
	t.Helper()
	return openTestStoreFor(t, dir, testDirectory, domains...)
}

func openTestStoreFor(t *testing.T, dir, directoryURL string, domains ...string) *Store {
	t.Helper()
	s, err := OpenStore(dir, directoryURL, domains)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestIssuerDir(t *testing.T) {
	le := IssuerDir("https://acme-v02.api.letsencrypt.org/directory")
	if !strings.HasPrefix(le, "acme-v02.api.letsencrypt.org-") || len(le) != len("acme-v02.api.letsencrypt.org-")+16 {
		t.Errorf("IssuerDir = %q, want the host and a 16-digit hash", le)
	}
	if got := IssuerDir("https://ca.example:8443/acme/dir/"); !strings.HasPrefix(got, "ca.example_8443-") {
		t.Errorf("IssuerDir = %q, want the port kept", got)
	}
	for _, same := range [][2]string{
		{"https://ca.example/", "https://ca.example"},
		{"https://ca.example:443/directory", "https://CA.example/directory"},
	} {
		if IssuerDir(same[0]) != IssuerDir(same[1]) {
			t.Errorf("%q and %q map to different directories", same[0], same[1])
		}
	}
	// The old "/" as "-" mapping gave these one directory.
	for _, diff := range [][2]string{
		{"https://ca.example/a/b", "https://ca.example/a-b"},
		{"https://ca.example/dir", "https://ca.example:8443/dir"},
	} {
		if IssuerDir(diff[0]) == IssuerDir(diff[1]) {
			t.Errorf("%q and %q share a directory", diff[0], diff[1])
		}
	}
}

func TestOpenStoreCreates(t *testing.T) {
	root := t.TempDir()
	openTestStore(t, root, "a.example", "b.example")
	for _, d := range []string{"a.example", "b.example"} {
		fi, err := os.Stat(filepath.Join(root, IssuerDir(testDirectory), d))
		if err != nil || !fi.IsDir() || fi.Mode().Perm() != 0o700 {
			t.Fatalf("%s: %v %v", d, fi, err)
		}
	}
}

func TestOpenStoreRefuses(t *testing.T) {
	if _, err := OpenStore("relative/dir", testDirectory, []string{"a.example"}); err == nil {
		t.Error("relative storage dir accepted")
	}
	for _, bad := range []string{"", "a/b", "..", ".", "a..b/c"} {
		if _, err := OpenStore(t.TempDir(), testDirectory, []string{bad}); err == nil {
			t.Errorf("domain %q accepted", bad)
		}
	}
	root := t.TempDir()
	issuer := filepath.Join(root, IssuerDir(testDirectory))
	if err := os.MkdirAll(issuer, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(issuer, "file.example"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenStore(root, testDirectory, []string{"file.example"}); err == nil {
		t.Error("regular file as domain dir accepted")
	}
	target := t.TempDir()
	if err := os.Symlink(target, filepath.Join(issuer, "link.example")); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenStore(root, testDirectory, []string{"link.example"}); err == nil {
		t.Error("symlink as domain dir accepted")
	}
}

func TestAtomicWritePerms(t *testing.T) {
	dir := t.TempDir()
	if err := writeFileAtomic(dir, "f", []byte("one")); err != nil {
		t.Fatal(err)
	}
	if err := writeFileAtomic(dir, "f", []byte("two")); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(filepath.Join(dir, "f"))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("%v %v", fi, err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "f")); string(b) != "two" {
		t.Errorf("content %q", b)
	}
	ents, _ := os.ReadDir(dir)
	if len(ents) != 1 {
		t.Errorf("leftover files: %v", ents)
	}
}

// The rename is made durable: the directory is fsynced after the file is in
// place.
func TestAtomicWriteSyncsDirectory(t *testing.T) {
	dir := t.TempDir()
	old := syncDir
	t.Cleanup(func() { syncDir = old })
	var synced []string
	syncDir = func(d string) error {
		if _, err := os.Stat(filepath.Join(d, "f")); err != nil {
			t.Errorf("directory synced before the rename: %v", err)
		}
		synced = append(synced, d)
		return old(d)
	}
	if err := writeFileAtomic(dir, "f", []byte("x")); err != nil {
		t.Fatal(err)
	}
	if len(synced) != 1 || synced[0] != dir {
		t.Fatalf("synced %v, want [%s]", synced, dir)
	}
}

func TestAtomicWriteNoTruncate(t *testing.T) {
	dir := t.TempDir()
	old := tempSuffix
	defer func() { tempSuffix = old }()
	n := 0
	tempSuffix = func() string {
		n++
		if n == 1 {
			return "fixed"
		}
		return "fresh"
	}
	victim := filepath.Join(dir, ".f.tmp-fixed")
	if err := os.WriteFile(victim, []byte("precious"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeFileAtomic(dir, "f", []byte("data")); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(victim); string(b) != "precious" {
		t.Errorf("existing temp file was touched: %q", b)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "f")); string(b) != "data" {
		t.Errorf("content %q", b)
	}
}

func TestAtomicWriteGivesUp(t *testing.T) {
	dir := t.TempDir()
	old := tempSuffix
	defer func() { tempSuffix = old }()
	tempSuffix = func() string { return "same" }
	if err := os.WriteFile(filepath.Join(dir, ".f.tmp-same"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeFileAtomic(dir, "f", []byte("x")); err == nil {
		t.Fatal("expected error")
	}
}

func TestAtomicWriteCleansUpOnFailure(t *testing.T) {
	dir := t.TempDir()
	// Renaming a file over a non-empty directory fails.
	if err := os.MkdirAll(filepath.Join(dir, "f", "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeFileAtomic(dir, "f", []byte("x")); err == nil {
		t.Fatal("expected error")
	}
	ents, _ := os.ReadDir(dir)
	if len(ents) != 1 {
		t.Errorf("temp file left behind: %v", ents)
	}
}

func TestCertRoundTrip(t *testing.T) {
	s := openTestStore(t, t.TempDir(), "a.example")
	c := makeCert(t, time.Now().Add(48*time.Hour), "a.example")
	meta := CertMeta{
		NotAfter: c.notAfter,
		ARI:      &Window{Start: t0, End: t0.Add(time.Hour)},
		RenewAt:  t0.Add(30 * time.Minute),
	}
	if err := s.SaveCert("a.example", c.chain, c.key, meta); err != nil {
		t.Fatal(err)
	}
	cert, got, _, err := s.LoadCert("a.example")
	if err != nil {
		t.Fatal(err)
	}
	if cert.Leaf == nil || got.ARI == nil || !got.ARI.Start.Equal(meta.ARI.Start) || !got.RenewAt.Equal(meta.RenewAt) || !got.NotAfter.Equal(meta.NotAfter) {
		t.Errorf("round trip: %+v", got)
	}
	fi, _ := os.Stat(filepath.Join(s.root, "a.example", "certificate.key"))
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("key mode %v", fi.Mode())
	}
}

func TestSaveMetaKeepsPair(t *testing.T) {
	s := openTestStore(t, t.TempDir(), "a.example")
	c := makeCert(t, time.Now().Add(48*time.Hour), "a.example")
	if err := s.SaveCert("a.example", c.chain, c.key, CertMeta{NotAfter: c.notAfter}); err != nil {
		t.Fatal(err)
	}
	meta := CertMeta{NotAfter: c.notAfter, ARI: &Window{Start: t0, End: t0.Add(time.Hour)}, RenewAt: t0}
	if err := s.SaveMeta("a.example", meta); err != nil {
		t.Fatal(err)
	}
	cert, got, _, err := s.LoadCert("a.example")
	if err != nil {
		t.Fatal(err)
	}
	if got.ARI == nil || !got.RenewAt.Equal(t0) || cert.Leaf.NotAfter.Unix() != c.notAfter.Unix() {
		t.Errorf("after SaveMeta: %+v", got)
	}
}

func TestLoadCertMissing(t *testing.T) {
	s := openTestStore(t, t.TempDir(), "a.example")
	if _, _, _, err := s.LoadCert("a.example"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("want ErrNotExist, got %v", err)
	}
}

func TestLoadCertNameMismatch(t *testing.T) {
	s := openTestStore(t, t.TempDir(), "b.example")
	c := makeCert(t, time.Now().Add(time.Hour), "a.example")
	if err := s.SaveCert("b.example", c.chain, c.key, CertMeta{NotAfter: c.notAfter}); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := s.LoadCert("b.example"); err == nil {
		t.Fatal("certificate for another name accepted")
	}
	two := makeCert(t, time.Now().Add(time.Hour), "b.example", "extra.example")
	if err := s.SaveCert("b.example", two.chain, two.key, CertMeta{NotAfter: two.notAfter}); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := s.LoadCert("b.example"); err == nil {
		t.Fatal("certificate with an extra name accepted")
	}
}

func TestLoadCertRefusesOpenKey(t *testing.T) {
	s := openTestStore(t, t.TempDir(), "a.example")
	c := makeCert(t, time.Now().Add(time.Hour), "a.example")
	if err := s.SaveCert("a.example", c.chain, c.key, CertMeta{NotAfter: c.notAfter}); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(s.root, "a.example", "certificate.key"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := s.LoadCert("a.example"); err == nil {
		t.Fatal("world-readable key accepted")
	}
}

func TestLoadCertBadMetaFallsBack(t *testing.T) {
	s := openTestStore(t, t.TempDir(), "a.example")
	c := makeCert(t, time.Now().Add(time.Hour), "a.example")
	if err := s.SaveCert("a.example", c.chain, c.key, CertMeta{NotAfter: c.notAfter}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.root, "a.example", "certificate.json"), []byte("{garbage"), 0o600); err != nil {
		t.Fatal(err)
	}
	cert, meta, _, err := s.LoadCert("a.example")
	if err != nil || cert == nil {
		t.Fatalf("usable certificate refused over bad metadata: %v", err)
	}
	if !meta.NotAfter.Equal(c.notAfter) || !meta.RenewAt.IsZero() || meta.ARI != nil {
		t.Errorf("fallback meta %+v", meta)
	}
}

func TestAttemptsNewVsExisting(t *testing.T) {
	root := t.TempDir()
	p := filepath.Join(root, IssuerDir(testDirectory), "a.example", "attempts.json")
	s := openTestStore(t, root, "a.example")
	// A new directory gets a zero record at once, so a start that fails
	// after OpenStore (a bind, the sandbox) leaves no directory that the
	// next start would read as a failed attempt.
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("new dir has no record on disk: %v", err)
	}
	if a, err := parseAttempts(b, t0); err != nil || a.Failures != 0 || !a.NextAttempt.IsZero() || len(a.Orders) != 0 {
		t.Fatalf("new dir record: %+v %v", a, err)
	}
	a, err := s.LoadAttempts("a.example", t0)
	if err != nil || a.Failures != 0 || !a.NextAttempt.IsZero() {
		t.Fatalf("new dir: %+v %v", a, err)
	}

	s = openTestStore(t, root, "a.example") // directory now pre-exists
	a, err = s.LoadAttempts("a.example", t0)
	if err != nil || a.Failures != 0 || !a.NextAttempt.IsZero() {
		t.Fatalf("reopened after a start that never ordered: %+v %v", a, err)
	}

	// A record missing from an existing directory is a lost write: the
	// last attempt failed just now.
	want := Lost(t0)
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	s = openTestStore(t, root, "a.example")
	a, err = s.LoadAttempts("a.example", t0)
	if err == nil {
		t.Error("missing file should report an error for logging")
	}
	if a.Failures != want.Failures || !a.NextAttempt.Equal(want.NextAttempt) || len(a.Orders) != hourlyPerDomain {
		t.Errorf("missing file: %+v, want %+v", a, want)
	}
	if _, err := os.Stat(p); err == nil {
		t.Error("reopening an existing directory recreated its record")
	}

	if err := os.WriteFile(p, []byte("not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	a, err = s.LoadAttempts("a.example", t0)
	if err == nil || a.Failures != want.Failures || !a.NextAttempt.Equal(want.NextAttempt) || len(a.Orders) != hourlyPerDomain {
		t.Errorf("garbage: %+v %v", a, err)
	}
}

func TestAttemptsRoundTrip(t *testing.T) {
	root := t.TempDir()
	s := openTestStore(t, root, "a.example")
	in := Attempts{}.Ordered(t0).Failed(t0, 0, false)
	if err := s.SaveAttempts("a.example", in); err != nil {
		t.Fatal(err)
	}
	s = openTestStore(t, root, "a.example")
	out, err := s.LoadAttempts("a.example", t0.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if out.Failures != 1 || !out.NextAttempt.Equal(in.NextAttempt) || len(out.Orders) != 1 || !out.Orders[0].Equal(t0) {
		t.Errorf("%+v", out)
	}
}

func TestOrderRoundTrip(t *testing.T) {
	s := openTestStore(t, t.TempDir(), "a.example")
	if _, ok := s.LoadOrder("a.example"); ok {
		t.Fatal("order before save")
	}
	key := []byte("-----BEGIN PRIVATE KEY-----\nabc\n-----END PRIVATE KEY-----\n")
	if err := s.SaveOrder("a.example", StoredOrder{URL: "https://ca.example/order/1", Key: key}); err != nil {
		t.Fatal(err)
	}
	o, ok := s.LoadOrder("a.example")
	if !ok || o.URL != "https://ca.example/order/1" || string(o.Key) != string(key) {
		t.Errorf("%+v %v", o, ok)
	}
	created := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	if err := s.SaveOrder("a.example", StoredOrder{URL: o.URL, Key: o.Key, Created: created}); err != nil {
		t.Fatal(err)
	}
	if o, ok = s.LoadOrder("a.example"); !ok || !o.Created.Equal(created) {
		t.Errorf("%+v %v", o, ok)
	}
	if err := s.ClearOrder("a.example"); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.LoadOrder("a.example"); ok {
		t.Error("order after clear")
	}
	if err := s.ClearOrder("a.example"); err != nil {
		t.Errorf("clearing a missing order: %v", err)
	}
}

func TestOrderRefusesOpenKey(t *testing.T) {
	s := openTestStore(t, t.TempDir(), "a.example")
	if err := s.SaveOrder("a.example", StoredOrder{URL: "u", Key: []byte("k")}); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(s.root, "a.example", "order.json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.LoadOrder("a.example"); ok {
		t.Error("world-readable order accepted")
	}
}

func TestAccountRoundTrip(t *testing.T) {
	s := openTestStore(t, t.TempDir(), "a.example")
	if _, _, err := s.LoadAccount(); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("want ErrNotExist, got %v", err)
	}
	k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err := s.SaveAccountKey(k); err != nil {
		t.Fatal(err)
	}
	got, url, err := s.LoadAccount()
	if err != nil || url != "" {
		t.Fatalf("key only: %q %v", url, err)
	}
	if !got.(*ecdsa.PrivateKey).Equal(k) {
		t.Error("key differs")
	}
	if err := s.SaveAccountURL("https://ca.example/acct/7"); err != nil {
		t.Fatal(err)
	}
	got, url, err = s.LoadAccount()
	if err != nil || url != "https://ca.example/acct/7" || !got.(*ecdsa.PrivateKey).Equal(k) {
		t.Fatalf("%q %v", url, err)
	}
	fi, _ := os.Stat(filepath.Join(s.root, "account.key"))
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", fi.Mode())
	}
}

func TestAccountKeyRejections(t *testing.T) {
	s := openTestStore(t, t.TempDir(), "a.example")
	var _ crypto.Signer = (*ecdsa.PrivateKey)(nil)
	p384, _ := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err := s.SaveAccountKey(p384); err == nil {
		t.Error("P-384 key saved")
	}
	// A key that is not ECDSA must not be read back.
	if err := os.WriteFile(filepath.Join(s.root, "account.key"), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: []byte("junk")}), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.LoadAccount(); err == nil {
		t.Error("junk key accepted")
	}
	if err := os.WriteFile(filepath.Join(s.root, "account.key"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(s.root, "account.key"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.LoadAccount(); err == nil {
		t.Error("world-readable key accepted")
	}
}

func TestPreviousIssuerCerts(t *testing.T) {
	root := t.TempDir()
	now := time.Now()
	old := openTestStoreFor(t, root, "https://old.example/directory", "a.example", "b.example", "c.example", "d.example", "gone.example")
	valid := makeCert(t, now.Add(48*time.Hour), "a.example")
	expired := makeCert(t, now.Add(-time.Hour), "b.example")
	wrong := makeCert(t, now.Add(48*time.Hour), "other.example")
	gone := makeCert(t, now.Add(48*time.Hour), "gone.example")
	// gone.example is not in the configured list below and must not be loaded.
	for d, c := range map[string]testCert{"a.example": valid, "b.example": expired, "c.example": wrong, "gone.example": gone} {
		if err := old.SaveCert(d, c.chain, c.key, CertMeta{NotAfter: c.notAfter}); err != nil {
			t.Fatal(err)
		}
	}
	// A stray file next to the issuers is skipped.
	if err := os.WriteFile(filepath.Join(root, "stray"), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	cur := openTestStore(t, root, "a.example", "b.example", "c.example", "d.example")
	got := cur.PreviousIssuerCerts([]string{"a.example", "b.example", "c.example", "d.example"}, now)
	if len(got) != 1 || got["a.example"] == nil {
		t.Fatalf("got %v", got)
	}
	if got := cur.PreviousIssuerCerts([]string{"a.example"}, now.Add(72*time.Hour)); len(got) != 0 {
		t.Errorf("expired at now: %v", got)
	}
}

func TestSaveCertLeavesOnlyFinalFiles(t *testing.T) {
	s := openTestStore(t, t.TempDir(), "a.example")
	c := makeCert(t, time.Now().Add(time.Hour), "a.example")
	if err := s.SaveCert("a.example", c.chain, c.key, CertMeta{NotAfter: c.notAfter}); err != nil {
		t.Fatal(err)
	}
	ents, _ := os.ReadDir(filepath.Join(s.root, "a.example"))
	for _, e := range ents {
		if strings.Contains(e.Name(), "tmp") {
			t.Errorf("temp file %s", e.Name())
		}
	}
	// The chain, key and metadata, beside the attempt record OpenStore wrote.
	if len(ents) != 4 {
		t.Errorf("%d files", len(ents))
	}
}

func TestLoadCertIgnoresStaleMeta(t *testing.T) {
	s := openTestStore(t, t.TempDir(), "a.example")
	a := makeCert(t, time.Now().Add(24*time.Hour), "a.example")
	b := makeCert(t, time.Now().Add(72*time.Hour), "a.example")
	metaA := CertMeta{NotAfter: a.notAfter, RenewAt: t0, ARI: &Window{Start: t0, End: t0.Add(time.Hour)}}
	if err := s.SaveCert("a.example", a.chain, a.key, metaA); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(s.root, "a.example", "certificate.json")
	saved, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SaveCert("a.example", b.chain, b.key, CertMeta{NotAfter: b.notAfter, RenewAt: t0.Add(1000 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, saved, 0o600); err != nil { // crash before the metadata rename
		t.Fatal(err)
	}
	cert, meta, _, err := s.LoadCert("a.example")
	if err != nil {
		t.Fatal(err)
	}
	if !cert.Leaf.NotAfter.Equal(b.notAfter) || !meta.NotAfter.Equal(b.notAfter) || !meta.RenewAt.IsZero() || meta.ARI != nil {
		t.Errorf("stale metadata used: %+v", meta)
	}
}

func TestKeyFilesRefuseGroupBits(t *testing.T) {
	s := openTestStore(t, t.TempDir(), "a.example")
	c := makeCert(t, time.Now().Add(time.Hour), "a.example")
	k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err := s.SaveCert("a.example", c.chain, c.key, CertMeta{NotAfter: c.notAfter}); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveAccountKey(k); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveOrder("a.example", StoredOrder{URL: "u", Key: []byte("k")}); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{
		filepath.Join(s.root, "a.example", "certificate.key"),
		filepath.Join(s.root, "account.key"),
		filepath.Join(s.root, "a.example", "order.json"),
	} {
		if err := os.Chmod(p, 0o640); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, _, err := s.LoadCert("a.example"); err == nil || !strings.Contains(err.Error(), "mode 0640") {
		t.Errorf("0640 certificate.key: %v", err)
	}
	if _, _, err := s.LoadAccount(); err == nil || !strings.Contains(err.Error(), "mode 0640") {
		t.Errorf("0640 account.key: %v", err)
	}
	if _, ok := s.LoadOrder("a.example"); ok {
		t.Error("0640 order.json accepted")
	}
}

func TestLoadCertRecoversKeyFromOrder(t *testing.T) {
	s := openTestStore(t, t.TempDir(), "a.example")
	old := makeCert(t, time.Now().Add(24*time.Hour), "a.example")
	next := makeCert(t, time.Now().Add(72*time.Hour), "a.example")
	if err := s.SaveCert("a.example", old.chain, old.key, CertMeta{NotAfter: old.notAfter}); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveOrder("a.example", StoredOrder{URL: "https://ca.example/o/1", Key: next.key}); err != nil {
		t.Fatal(err)
	}
	// Crash after the chain rename, before the key rename.
	if err := writeFileAtomic(filepath.Join(s.root, "a.example"), "certificate.pem", next.chain); err != nil {
		t.Fatal(err)
	}
	cert, _, _, err := s.LoadCert("a.example")
	if err != nil {
		t.Fatalf("order key not tried: %v", err)
	}
	if !cert.Leaf.NotAfter.Equal(next.notAfter) {
		t.Errorf("got the old certificate")
	}
	if err := s.ClearOrder("a.example"); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := s.LoadCert("a.example"); err == nil {
		t.Error("mismatched pair accepted without the order key")
	}
}

// A directory someone else could write into is refused, not tightened: what
// was planted there before would still be read.
func TestOpenStoreRefusesWritableDirs(t *testing.T) {
	root := t.TempDir()
	issuer := filepath.Join(root, IssuerDir(testDirectory))
	dom := filepath.Join(issuer, "a.example")
	if err := os.MkdirAll(dom, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{root, issuer, dom} {
		for _, mode := range []os.FileMode{0o770, 0o707} {
			if err := os.Chmod(p, mode); err != nil {
				t.Fatal(err)
			}
			if _, err := OpenStore(root, testDirectory, []string{"a.example"}); err == nil || !strings.Contains(err.Error(), "writable") {
				t.Errorf("%s at %04o: err = %v", p, mode, err)
			}
			if err := os.Chmod(p, 0o700); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := OpenStore(root, testDirectory, []string{"a.example"}); err != nil {
		t.Fatalf("private dirs refused: %v", err)
	}
}

// A storage_dir that is a symlink to a directory OpenStore refuses gets
// nothing created there first.
func TestOpenStoreRefusesBeforeCreating(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "shared")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(target, 0o770); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "acme")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenStore(link, testDirectory, []string{"a.example"}); err == nil || !strings.Contains(err.Error(), "writable") {
		t.Fatalf("group-writable storage_dir: err = %v", err)
	}
	if entries, _ := os.ReadDir(target); len(entries) != 0 {
		t.Fatalf("OpenStore created %s in the directory it refused", entries[0].Name())
	}
}

func TestRequireOwnDirOwner(t *testing.T) {
	// The owner check reads the uid from the stat; root's own directory
	// stands in for another user's unless the test runs as root.
	if os.Geteuid() == 0 {
		t.Skip("running as root")
	}
	fi, err := os.Stat("/")
	if err != nil {
		t.Fatal(err)
	}
	if err := requireOwnDir("/", fi); err == nil || !strings.Contains(err.Error(), "owned by") {
		t.Fatalf("directory owned by root accepted: %v", err)
	}
}

func TestOpenStoreTightensDirModes(t *testing.T) {
	root := t.TempDir()
	issuer := filepath.Join(root, IssuerDir(testDirectory))
	dom := filepath.Join(issuer, "a.example")
	if err := os.MkdirAll(dom, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(issuer, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dom, 0o755); err != nil {
		t.Fatal(err)
	}
	openTestStore(t, root, "a.example")
	for _, p := range []string{issuer, dom} {
		if fi, _ := os.Stat(p); fi.Mode().Perm() != 0o700 {
			t.Errorf("%s mode %v", p, fi.Mode().Perm())
		}
	}
}
