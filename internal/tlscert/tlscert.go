// Package tlscert loads the server certificate from a directory, and makes
// a self-signed one there the first time.
package tlscert

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// File names inside the directory.
const (
	CertFile = "cert.pem"
	KeyFile  = "key.pem"
)

// Validity of a certificate made here.
const Validity = 10 * 365 * 24 * time.Hour

// Load reads dir/cert.pem and dir/key.pem. When both are missing it makes
// dir (mode 0700) and a self-signed ECDSA P-256 certificate valid for 10
// years that names every entry of names, with the key in mode 0600; made is
// then true. When only one of the two files exists it returns an error, and
// so it does when an existing key.pem has any group or other permission bit.
// Load never checks the names of an existing certificate; see Missing.
func Load(dir string, names []string) (cert tls.Certificate, made bool, err error) {
	certPath, keyPath := filepath.Join(dir, CertFile), filepath.Join(dir, KeyFile)
	certOK, err := exists(certPath)
	if err != nil {
		return cert, false, err
	}
	keyOK, err := exists(keyPath)
	if err != nil {
		return cert, false, err
	}
	switch {
	case certOK && keyOK:
		if err := checkKeyMode(keyPath); err != nil {
			return cert, false, err
		}
		cert, err = tls.LoadX509KeyPair(certPath, keyPath)
		if err != nil {
			return cert, false, fmt.Errorf("load %s and %s: %w", certPath, keyPath, err)
		}
		return cert, false, nil
	case certOK:
		return cert, false, fmt.Errorf("%s exists but %s is missing; restore it or remove both to make a new pair", certPath, keyPath)
	case keyOK:
		return cert, false, fmt.Errorf("%s exists but %s is missing; restore it or remove both to make a new pair", keyPath, certPath)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return cert, false, err
	}
	certPEM, keyPEM, err := Generate(names, time.Now())
	if err != nil {
		return cert, false, err
	}
	// The key goes first: a cert without its key is the error case above,
	// and both are written under a temporary name and renamed into place.
	if err := writeNew(keyPath, keyPEM, 0o600); err != nil {
		return cert, false, err
	}
	if err := writeNew(certPath, certPEM, 0o644); err != nil {
		return cert, false, err
	}
	cert, err = tls.X509KeyPair(certPEM, keyPEM)
	return cert, err == nil, err
}

func exists(p string) (bool, error) {
	_, err := os.Stat(p)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return false, err
}

// checkKeyMode refuses a key file that a group or other users can read or
// write.
func checkKeyMode(p string) error {
	st, err := os.Stat(p)
	if err != nil {
		return err
	}
	if perm := st.Mode().Perm(); perm&0o077 != 0 {
		return fmt.Errorf("%s has mode %04o, so other users can reach the private key; run chmod 600 %s", p, perm, p)
	}
	return nil
}

// syncFile and syncDir flush a file and a directory to disk. Tests replace
// them to see the order of the calls.
var (
	syncFile = func(f *os.File) error { return f.Sync() }
	syncDir  = func(dir string) error {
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
)

// writeNew writes data under a temporary name, flushes it, renames it to p
// and flushes the directory, so a power cut leaves either no file or the
// whole file, never an empty one.
func writeNew(p string, data []byte, mode os.FileMode) error {
	tmp := p + ".tmp"
	os.Remove(tmp)
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	fail := func(err error) error {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Chmod(mode); err != nil {
		return fail(err)
	}
	if _, err := f.Write(data); err != nil {
		return fail(err)
	}
	if err := syncFile(f); err != nil {
		return fail(err)
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, p); err != nil {
		os.Remove(tmp)
		return err
	}
	return syncDir(filepath.Dir(p))
}

// Missing returns the entries of names that the leaf certificate of cert
// does not carry, compared the way Generate fills them in: an IP address
// against the IP addresses, any other entry against the DNS names, case
// and one trailing dot ignored. Empty entries and unspecified addresses are
// skipped.
func Missing(cert tls.Certificate, names []string) ([]string, error) {
	if len(cert.Certificate) == 0 {
		return nil, errors.New("no certificate")
	}
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		return nil, err
	}
	dns := map[string]bool{}
	for _, d := range leaf.DNSNames {
		dns[canonName(d)] = true
	}
	var missing []string
	seen := map[string]bool{}
	for _, n := range names {
		n = strings.TrimSpace(n)
		if n == "" || seen[canonName(n)] {
			continue
		}
		seen[canonName(n)] = true
		if ip := net.ParseIP(strings.Trim(n, "[]")); ip != nil {
			if ip.IsUnspecified() {
				continue
			}
			found := false
			for _, have := range leaf.IPAddresses {
				if have.Equal(ip) {
					found = true
					break
				}
			}
			if !found {
				missing = append(missing, n)
			}
			continue
		}
		if !dns[canonName(n)] {
			missing = append(missing, n)
		}
	}
	return missing, nil
}

func canonName(n string) string {
	return strings.ToLower(strings.TrimSuffix(n, "."))
}

// Generate makes a self-signed ECDSA P-256 certificate and its key, both
// PEM encoded. An entry of names that parses as an IP address goes in the
// IP addresses of the certificate, any other entry in the DNS names.
// Empty entries and unspecified addresses (0.0.0.0, ::) are skipped.
func Generate(names []string, now time.Time) (certPEM, keyPEM []byte, err error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		return nil, nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "neokvmd"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(Validity),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
	}
	seen := map[string]bool{}
	for _, n := range names {
		n = strings.TrimSpace(n)
		if n == "" || seen[strings.ToLower(n)] {
			continue
		}
		seen[strings.ToLower(n)] = true
		if ip := net.ParseIP(strings.Trim(n, "[]")); ip != nil {
			if !ip.IsUnspecified() {
				tmpl.IPAddresses = append(tmpl.IPAddresses, ip)
			}
			continue
		}
		tmpl.DNSNames = append(tmpl.DNSNames, n)
	}
	if len(tmpl.DNSNames) > 0 {
		tmpl.Subject.CommonName = tmpl.DNSNames[0]
	} else if len(tmpl.IPAddresses) > 0 {
		tmpl.Subject.CommonName = tmpl.IPAddresses[0].String()
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, nil, err
	}
	kder, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, nil, err
	}
	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kder})
	return certPEM, keyPEM, nil
}

// Fingerprint is the SHA-256 of the leaf certificate, as colon separated
// upper case hex, the form browsers show.
func Fingerprint(cert tls.Certificate) string {
	if len(cert.Certificate) == 0 {
		return ""
	}
	sum := sha256.Sum256(cert.Certificate[0])
	parts := make([]string, len(sum))
	for i, b := range sum {
		parts[i] = fmt.Sprintf("%02X", b)
	}
	return strings.Join(parts, ":")
}
