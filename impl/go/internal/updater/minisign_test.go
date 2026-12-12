package updater

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/blake2b"
)

// testKey is a minisign key pair made in the test; nothing here is a real key.
type testKey struct {
	id   [8]byte
	pub  ed25519.PublicKey
	priv ed25519.PrivateKey
}

func newTestKey(t *testing.T) testKey {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	var k testKey
	if _, err := rand.Read(k.id[:]); err != nil {
		t.Fatal(err)
	}
	k.pub, k.priv = pub, priv
	return k
}

// pubFile renders the key the way `minisign -G` writes minisign.pub.
func (k testKey) pubFile() string {
	raw := append([]byte("Ed"), k.id[:]...)
	raw = append(raw, k.pub...)
	return "untrusted comment: minisign public key\n" + base64.StdEncoding.EncodeToString(raw) + "\n"
}

// sign renders a .minisig the way `minisign -S -t comment` writes it ("ED", prehashed),
// or the legacy unhashed form with alg "Ed".
func (k testKey) sign(msg []byte, comment string, alg string) string {
	signed := msg
	if alg == "ED" {
		h := blake2b.Sum512(msg)
		signed = h[:]
	}
	sig := ed25519.Sign(k.priv, signed)
	raw := append([]byte(alg), k.id[:]...)
	raw = append(raw, sig...)
	global := ed25519.Sign(k.priv, append(append([]byte{}, sig...), comment...))
	return "untrusted comment: signature from minisign secret key\n" +
		base64.StdEncoding.EncodeToString(raw) + "\n" +
		"trusted comment: " + comment + "\n" +
		base64.StdEncoding.EncodeToString(global) + "\n"
}

func mustParse(t *testing.T, k testKey, sigText string) (PublicKey, Signature) {
	t.Helper()
	pk, err := ParsePublicKey(k.pubFile())
	if err != nil {
		t.Fatalf("ParsePublicKey: %v", err)
	}
	sig, err := ParseSignature(sigText)
	if err != nil {
		t.Fatalf("ParseSignature: %v", err)
	}
	return pk, sig
}

func TestVerifyAcceptsPrehashedAndLegacySignatures(t *testing.T) {
	k := newTestKey(t)
	msg := []byte("binary contents")
	for _, alg := range []string{"ED", "Ed"} {
		t.Run(alg, func(t *testing.T) {
			pk, sig := mustParse(t, k, k.sign(msg, "hello world", alg))
			got, err := Verify(pk, msg, sig)
			if err != nil || got != "hello world" {
				t.Fatalf("Verify = %q, %v; want %q, nil", got, err, "hello world")
			}
		})
	}
}

func TestVerifyAcceptsCRLFFiles(t *testing.T) {
	k := newTestKey(t)
	msg := []byte("x")
	pk, err := ParsePublicKey(strings.ReplaceAll(k.pubFile(), "\n", "\r\n"))
	if err != nil {
		t.Fatal(err)
	}
	sig, err := ParseSignature(strings.ReplaceAll(k.sign(msg, "c", "ED"), "\n", "\r\n"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Verify(pk, msg, sig); err != nil {
		t.Fatalf("Verify: %v", err)
	}
}

func TestVerifyRefuses(t *testing.T) {
	k := newTestKey(t)
	other := newTestKey(t)
	msg := []byte("binary contents")

	t.Run("tampered file", func(t *testing.T) {
		pk, sig := mustParse(t, k, k.sign(msg, "c", "ED"))
		if _, err := Verify(pk, []byte("binary contentz"), sig); err == nil {
			t.Fatal("want error")
		}
	})
	t.Run("different key", func(t *testing.T) {
		pk, sig := mustParse(t, k, other.sign(msg, "c", "ED"))
		if _, err := Verify(pk, msg, sig); err == nil || !strings.Contains(err.Error(), "key id") {
			t.Fatalf("want key id error, got %v", err)
		}
	})
	t.Run("different key with the pinned key id", func(t *testing.T) {
		forged := other
		forged.id = k.id
		pk, sig := mustParse(t, k, forged.sign(msg, "c", "ED"))
		if _, err := Verify(pk, msg, sig); err == nil {
			t.Fatal("want error")
		}
	})
	t.Run("edited trusted comment", func(t *testing.T) {
		text := strings.Replace(k.sign(msg, "tag=r1", "ED"), "tag=r1", "tag=r9", 1)
		pk, sig := mustParse(t, k, text)
		if _, err := Verify(pk, msg, sig); err == nil || !strings.Contains(err.Error(), "trusted comment") {
			t.Fatalf("want trusted comment error, got %v", err)
		}
	})
	t.Run("unknown algorithm", func(t *testing.T) {
		pk, sig := mustParse(t, k, k.sign(msg, "c", "ED"))
		sig.Algorithm = [2]byte{'X', 'X'}
		if _, err := Verify(pk, msg, sig); err == nil {
			t.Fatal("want error")
		}
	})
}

func TestParseSignatureRejectsMalformed(t *testing.T) {
	k := newTestKey(t)
	good := k.sign([]byte("m"), "c", "ED")
	lines := strings.Split(strings.TrimRight(good, "\n"), "\n")
	cases := map[string]string{
		"empty":               "",
		"three lines":         strings.Join(lines[:3], "\n"),
		"no trusted prefix":   strings.Join([]string{lines[0], lines[1], "comment: c", lines[3]}, "\n"),
		"bad base64":          strings.Join([]string{lines[0], "!!!", lines[2], lines[3]}, "\n"),
		"short signature":     strings.Join([]string{lines[0], base64.StdEncoding.EncodeToString([]byte("EDshort")), lines[2], lines[3]}, "\n"),
		"short global":        strings.Join([]string{lines[0], lines[1], lines[2], base64.StdEncoding.EncodeToString([]byte("x"))}, "\n"),
		"no untrusted prefix": strings.Join([]string{"comment", lines[1], lines[2], lines[3]}, "\n"),
	}
	for name, text := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := ParseSignature(text); err == nil {
				t.Fatal("want error")
			}
		})
	}
}

func TestParsePublicKeyRejectsMalformed(t *testing.T) {
	cases := map[string]string{
		"empty":         "",
		"bad base64":    "untrusted comment: x\n!!!\n",
		"wrong length":  "untrusted comment: x\n" + base64.StdEncoding.EncodeToString([]byte("Edshort")) + "\n",
		"wrong alg":     "untrusted comment: x\n" + base64.StdEncoding.EncodeToString(append([]byte("XX"), make([]byte, 40)...)) + "\n",
		"secret-ish id": "untrusted comment: x\n" + base64.StdEncoding.EncodeToString(make([]byte, 104)) + "\n",
	}
	for name, text := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := ParsePublicKey(text); err == nil {
				t.Fatal("want error")
			}
		})
	}
}

// The committed key is the maintainer's: it parses, and its id is the one its own comment names.
// A placeholder here would make every updater and sign-release refuse to run.
func TestCommittedKeyIsARealKey(t *testing.T) {
	text, err := os.ReadFile(filepath.Join("..", "..", "deploy", "minisign.pub"))
	if err != nil {
		t.Fatal(err)
	}
	pk, err := ParsePublicKey(string(text))
	if err != nil {
		t.Fatalf("ParsePublicKey(deploy/minisign.pub) = %v", err)
	}
	if id := FormatKeyID(pk.KeyID); !strings.Contains(string(text), id) {
		t.Errorf("the key's id is %s, which its comment line doesn't name", id)
	}
}

// A placeholder in the key's place is refused, whatever else the file holds.
func TestPlaceholderKeyIsRefused(t *testing.T) {
	text := "untrusted comment: " + PlaceholderMarker + " - not a key\n" + PlaceholderMarker + "-REPLACE-ME\n"
	if _, err := ParsePublicKey(text); !errors.Is(err, ErrPlaceholderKey) {
		t.Fatalf("ParsePublicKey(placeholder) err = %v, want ErrPlaceholderKey", err)
	}
}

// minisign displays key ids as a little-endian uint64, so the bytes print reversed.
func TestFormatKeyIDUsesMinisignByteOrder(t *testing.T) {
	id := [8]byte{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0xAB}

	if got, want := FormatKeyID(id), "AB07060504030201"; got != want {
		t.Fatalf("FormatKeyID = %s, want %s", got, want)
	}
}
