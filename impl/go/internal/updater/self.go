package updater

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strings"
)

// SignedBuild is what CheckSelf found out about a signed build.
type SignedBuild struct {
	Tag   string // the release the signature names, e.g. r37
	KeyID string // the signing key's id, as minisign shows it
}

// CheckSelf reports whether the binary at exe is a signed release: the signature the updater
// keeps next to it (exe + SignatureSuffix) must verify against pk, and its trusted comment must
// name this exact binary's checksum and a tag that version (main.version, "r37-<sha>") starts
// with. The error says why a build doesn't count as signed; a hand-built or copied binary just
// has no signature file.
func CheckSelf(exe string, pk PublicKey, version string) (SignedBuild, error) {
	sigText, err := os.ReadFile(exe + SignatureSuffix)
	if errors.Is(err, os.ErrNotExist) {
		return SignedBuild{}, errors.New("no signature next to the binary")
	}
	if err != nil {
		return SignedBuild{}, err
	}
	sig, err := ParseSignature(string(sigText))
	if err != nil {
		return SignedBuild{}, err
	}
	bin, err := os.ReadFile(exe)
	if err != nil {
		return SignedBuild{}, err
	}
	comment, err := Verify(pk, bin, sig)
	if err != nil {
		return SignedBuild{}, err
	}
	tag, ok := commentTag(comment)
	if !ok {
		return SignedBuild{}, fmt.Errorf("signature is for %q, not a release", comment)
	}
	sum := sha256.Sum256(bin)
	if exp := TrustedComment(tag, DefaultAsset, hex.EncodeToString(sum[:])); comment != exp {
		return SignedBuild{}, fmt.Errorf("signature is for %q, expected %q", comment, exp)
	}
	if !strings.HasPrefix(version, tag+"-") {
		return SignedBuild{}, fmt.Errorf("signature is for release %s, but this build is %q", tag, version)
	}
	return SignedBuild{Tag: tag, KeyID: FormatKeyID(pk.KeyID)}, nil
}

// commentTag returns the tag a TrustedComment names.
func commentTag(comment string) (string, bool) {
	rest, ok := strings.CutPrefix(comment, "ciabot-release tag=")
	if !ok {
		return "", false
	}
	tag, _, ok := strings.Cut(rest, " ")
	return tag, ok && tagNumber(tag) > 0
}
