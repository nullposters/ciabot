package updater

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeBuild writes a binary and, unless sig is "", its signature next to it the way install does.
func writeBuild(t *testing.T, bin, sig string) string {
	t.Helper()
	exe := filepath.Join(t.TempDir(), BinaryName)
	if err := os.WriteFile(exe, []byte(bin), 0o755); err != nil {
		t.Fatal(err)
	}
	if sig != "" {
		if err := os.WriteFile(exe+SignatureSuffix, []byte(sig), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return exe
}

func releaseComment(tag, bin string) string {
	sum := sha256.Sum256([]byte(bin))
	return TrustedComment(tag, DefaultAsset, hex.EncodeToString(sum[:]))
}

func TestCheckSelf(t *testing.T) {
	k := newTestKey(t)
	pk, err := ParsePublicKey(k.pubFile())
	if err != nil {
		t.Fatal(err)
	}
	other := newTestKey(t)
	const bin = "bot binary r37"
	good := k.sign([]byte(bin), releaseComment("r37", bin), "ED")

	t.Run("signed release", func(t *testing.T) {
		got, err := CheckSelf(writeBuild(t, bin, good), pk, "r37-b60bc927c711")
		if err != nil {
			t.Fatal(err)
		}
		if got != (SignedBuild{Tag: "r37", KeyID: FormatKeyID(pk.KeyID)}) {
			t.Fatalf("CheckSelf = %+v", got)
		}
	})

	refused := []struct {
		name, bin, sig, version, want string
	}{
		{"no signature", bin, "", "r37-b60bc927c711", "no signature"},
		{"garbage signature", bin, "not a signature", "r37-b60bc927c711", "not a minisign signature"},
		{"another key", bin, other.sign([]byte(bin), releaseComment("r37", bin), "ED"), "r37-b60bc927c711", "key id"},
		{"binary changed after signing", bin + "!", good, "r37-b60bc927c711", "does not match"},
		{"version is another release", bin, good, "r36-b60bc927c711", "this build is"},
		{"dev build", bin, good, "dev", "this build is"},
		{"comment names another checksum", bin, k.sign([]byte(bin), releaseComment("r37", "other"), "ED"), "r37-b60bc927c711", "expected"},
		{"comment isn't a release", bin, k.sign([]byte(bin), "timestamp:1700000000", "ED"), "r37-b60bc927c711", "not a release"},
	}
	for _, tt := range refused {
		t.Run(tt.name, func(t *testing.T) {
			got, err := CheckSelf(writeBuild(t, tt.bin, tt.sig), pk, tt.version)
			if err == nil {
				t.Fatalf("CheckSelf = %+v, want an error", got)
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error %q does not contain %q", err, tt.want)
			}
		})
	}
}

func TestUpdateKeepsTheSignatureNextToTheBinary(t *testing.T) {
	k := newTestKey(t)
	r := signedRelease(k, "r3", "bin-3")
	g := newFakeGitHub(t, r)
	dir := t.TempDir()
	if _, err := newUpdater(t, g, k, dir).Update(t.Context()); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "current", BinaryName+SignatureSuffix))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != r.files[DefaultAsset+".minisig"] {
		t.Fatalf("kept signature = %q, want the release's", got)
	}
	pk, _ := ParsePublicKey(k.pubFile())
	if _, err := CheckSelf(filepath.Join(dir, "current", BinaryName), pk, "r3-0123456789ab"); err != nil {
		t.Fatalf("CheckSelf on the installed release = %v", err)
	}
}
