package tlscert

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/x509"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestMadeOnceAndReused(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "tls")
	cert, made, err := Load(dir, []string{"127.0.0.1", "kvm.example", "0.0.0.0", ""})
	if err != nil {
		t.Fatal(err)
	}
	if !made {
		t.Fatal("first load did not make a certificate")
	}
	st, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o700 {
		t.Errorf("directory mode %v, want 0700", st.Mode().Perm())
	}
	kst, err := os.Stat(filepath.Join(dir, KeyFile))
	if err != nil {
		t.Fatal(err)
	}
	if kst.Mode().Perm() != 0o600 {
		t.Errorf("key mode %v, want 0600", kst.Mode().Perm())
	}
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	if len(leaf.IPAddresses) != 1 || leaf.IPAddresses[0].String() != "127.0.0.1" {
		t.Errorf("IP addresses %v", leaf.IPAddresses)
	}
	if len(leaf.DNSNames) != 1 || leaf.DNSNames[0] != "kvm.example" {
		t.Errorf("DNS names %v", leaf.DNSNames)
	}
	pub, ok := leaf.PublicKey.(*ecdsa.PublicKey)
	if !ok || pub.Curve != elliptic.P256() {
		t.Errorf("key is not ECDSA P-256: %T", leaf.PublicKey)
	}
	if life := leaf.NotAfter.Sub(time.Now()); life < Validity-2*time.Hour || life > Validity {
		t.Errorf("valid for %v more", life)
	}
	if err := leaf.VerifyHostname("kvm.example"); err != nil {
		t.Error(err)
	}

	before, _ := os.ReadFile(filepath.Join(dir, CertFile))
	again, made, err := Load(dir, []string{"other.example"})
	if err != nil {
		t.Fatal(err)
	}
	if made {
		t.Fatal("second load made a new certificate")
	}
	after, _ := os.ReadFile(filepath.Join(dir, CertFile))
	if !bytes.Equal(before, after) || Fingerprint(again) != Fingerprint(cert) {
		t.Fatal("certificate changed on the second load")
	}
	if fp := Fingerprint(cert); len(fp) != 32*3-1 {
		t.Errorf("fingerprint %q", fp)
	}
}

func TestOneFileMissing(t *testing.T) {
	for _, gone := range []string{CertFile, KeyFile} {
		dir := t.TempDir()
		if _, _, err := Load(dir, []string{"localhost"}); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(filepath.Join(dir, gone)); err != nil {
			t.Fatal(err)
		}
		if _, _, err := Load(dir, nil); err == nil {
			t.Errorf("%s missing: no error", gone)
		}
		if _, err := os.Stat(filepath.Join(dir, gone)); err == nil {
			t.Errorf("%s missing: it was made again", gone)
		}
	}
}

func TestBrokenPairIsAnError(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, CertFile), []byte("not a cert"), 0o644)
	os.WriteFile(filepath.Join(dir, KeyFile), []byte("not a key"), 0o600)
	if _, _, err := Load(dir, nil); err == nil {
		t.Fatal("broken files accepted")
	}
}

func TestKeyModeChecked(t *testing.T) {
	for _, mode := range []os.FileMode{0o640, 0o604, 0o644, 0o660, 0o610} {
		dir := t.TempDir()
		if _, _, err := Load(dir, []string{"localhost"}); err != nil {
			t.Fatal(err)
		}
		key := filepath.Join(dir, KeyFile)
		if err := os.Chmod(key, mode); err != nil {
			t.Fatal(err)
		}
		_, _, err := Load(dir, []string{"localhost"})
		if err == nil {
			t.Fatalf("key mode %04o accepted", mode)
		}
		if !strings.Contains(err.Error(), key) || !strings.Contains(err.Error(), "chmod 600") {
			t.Errorf("key mode %04o: error %q does not name the file and chmod 600", mode, err)
		}
	}
	for _, mode := range []os.FileMode{0o600, 0o400} {
		dir := t.TempDir()
		if _, _, err := Load(dir, []string{"localhost"}); err != nil {
			t.Fatal(err)
		}
		os.Chmod(filepath.Join(dir, KeyFile), mode)
		if _, made, err := Load(dir, []string{"localhost"}); err != nil || made {
			t.Errorf("key mode %04o: made %v, %v", mode, made, err)
		}
	}
}

func TestWriteSyncsBeforeRename(t *testing.T) {
	var events []string
	oldFile, oldDir := syncFile, syncDir
	defer func() { syncFile, syncDir = oldFile, oldDir }()
	dir := filepath.Join(t.TempDir(), "tls")
	syncFile = func(f *os.File) error {
		name := filepath.Base(f.Name())
		final := filepath.Join(dir, strings.TrimSuffix(name, ".tmp"))
		if _, err := os.Stat(final); err == nil {
			t.Errorf("%s already in place when its file is synced", final)
		}
		if st, err := f.Stat(); err != nil || st.Size() == 0 {
			t.Errorf("%s synced empty", name)
		}
		events = append(events, "file "+name)
		return f.Sync()
	}
	syncDir = func(d string) error {
		if d != dir {
			t.Errorf("synced directory %s, want %s", d, dir)
		}
		ents, _ := os.ReadDir(d)
		var names []string
		for _, e := range ents {
			names = append(names, e.Name())
		}
		events = append(events, "dir "+strings.Join(names, ","))
		return oldDir(d)
	}
	if _, made, err := Load(dir, []string{"localhost"}); err != nil || !made {
		t.Fatalf("made %v: %v", made, err)
	}
	want := []string{"file key.pem.tmp", "dir key.pem", "file cert.pem.tmp", "dir cert.pem,key.pem"}
	if strings.Join(events, "|") != strings.Join(want, "|") {
		t.Fatalf("events %q, want %q", events, want)
	}

	// A failed sync leaves no file behind, so the next start is not stuck
	// with one of the two.
	dir2 := t.TempDir()
	syncFile = func(f *os.File) error { return errors.New("disk gone") }
	if _, _, err := Load(dir2, []string{"localhost"}); err == nil {
		t.Fatal("failed sync not reported")
	}
	if ents, _ := os.ReadDir(dir2); len(ents) != 0 {
		t.Fatalf("left %d files after a failed sync", len(ents))
	}
}

func TestMissingNames(t *testing.T) {
	dir := t.TempDir()
	cert, _, err := Load(dir, []string{"100.64.0.5", "KVMbox", "fd00::5"})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		names, missing []string
	}{
		{[]string{"100.64.0.5", "kvmbox", "fd00::5"}, nil},
		{[]string{"100.64.0.5", "kvmbox.", "KVMBOX", "[fd00::5]", "0.0.0.0", "::", ""}, nil},
		{[]string{"100.64.0.5", "kvmbox", "kvm.example", "10.0.0.9"}, []string{"kvm.example", "10.0.0.9"}},
		{[]string{"100.64.0.6"}, []string{"100.64.0.6"}},
	} {
		got, err := Missing(cert, c.names)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Join(got, ",") != strings.Join(c.missing, ",") {
			t.Errorf("names %v: missing %v, want %v", c.names, got, c.missing)
		}
	}
	// Reuse with other names keeps the pair as it is.
	before, _ := os.ReadFile(filepath.Join(dir, CertFile))
	if _, made, err := Load(dir, []string{"other.example"}); err != nil || made {
		t.Fatalf("reuse: made %v, %v", made, err)
	}
	after, _ := os.ReadFile(filepath.Join(dir, CertFile))
	if !bytes.Equal(before, after) {
		t.Fatal("certificate rewritten on reuse")
	}
}
