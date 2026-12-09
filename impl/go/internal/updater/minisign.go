package updater

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"

	"golang.org/x/crypto/blake2b"
)

// Minisign key and signature formats, from https://jedisct1.github.io/minisign/:
//
//	public key:  "Ed" | key id (8) | Ed25519 public key (32), base64, after an untrusted comment line
//	signature:   "ED" (or legacy "Ed") | key id (8) | Ed25519 signature (64), base64
//	             "trusted comment: <text>"
//	             global signature (64) over signature | <text>, base64
//
// "ED" signs the BLAKE2b-512 hash of the file (what minisign 0.11+ always writes);
// legacy "Ed" signs the file itself.

const (
	untrustedPrefix = "untrusted comment:"
	trustedPrefix   = "trusted comment: "
	// PlaceholderMarker is in the committed impl/go/deploy/minisign.pub until the maintainer
	// replaces it with their real public key.
	PlaceholderMarker = "PLACEHOLDER"
)

// ErrPlaceholderKey means the public key file is still the committed placeholder.
var ErrPlaceholderKey = errors.New("the minisign public key is still the placeholder: replace it with the maintainer's real key")

// PublicKey is a parsed minisign public key.
type PublicKey struct {
	KeyID [8]byte
	Key   ed25519.PublicKey
}

// FormatKeyID formats a key id the way minisign displays it: the 8 bytes read as a
// little-endian uint64, in upper-case hex.
func FormatKeyID(id [8]byte) string {
	return fmt.Sprintf("%016X", binary.LittleEndian.Uint64(id[:]))
}

// Signature is a parsed minisign signature file.
type Signature struct {
	Algorithm      [2]byte
	KeyID          [8]byte
	Signature      []byte
	TrustedComment string
	GlobalSig      []byte
}

// ParsePublicKey parses a minisign public key file (or just its base64 line).
func ParsePublicKey(text string) (PublicKey, error) {
	if strings.Contains(text, PlaceholderMarker) {
		return PublicKey{}, ErrPlaceholderKey
	}
	var line string
	for _, l := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		l = strings.TrimSpace(l)
		if l == "" || strings.HasPrefix(l, untrustedPrefix) {
			continue
		}
		line = l
		break
	}
	raw, err := base64.StdEncoding.DecodeString(line)
	if err != nil || len(raw) != 2+8+ed25519.PublicKeySize {
		return PublicKey{}, errors.New("not a minisign public key")
	}
	if raw[0] != 'E' || raw[1] != 'd' {
		return PublicKey{}, fmt.Errorf("unsupported public key algorithm %q", raw[:2])
	}
	var pk PublicKey
	copy(pk.KeyID[:], raw[2:10])
	pk.Key = ed25519.PublicKey(bytes.Clone(raw[10:]))
	return pk, nil
}

// ParseSignature parses a minisign .minisig file.
func ParseSignature(text string) (Signature, error) {
	lines := strings.Split(strings.TrimRight(strings.ReplaceAll(text, "\r\n", "\n"), "\n"), "\n")
	if len(lines) != 4 || !strings.HasPrefix(lines[0], untrustedPrefix) || !strings.HasPrefix(lines[2], trustedPrefix) {
		return Signature{}, errors.New("not a minisign signature: want 4 lines (untrusted comment, signature, trusted comment, global signature)")
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(lines[1]))
	if err != nil || len(raw) != 2+8+ed25519.SignatureSize {
		return Signature{}, errors.New("malformed minisign signature line")
	}
	global, err := base64.StdEncoding.DecodeString(strings.TrimSpace(lines[3]))
	if err != nil || len(global) != ed25519.SignatureSize {
		return Signature{}, errors.New("malformed minisign global signature line")
	}
	var s Signature
	copy(s.Algorithm[:], raw[:2])
	copy(s.KeyID[:], raw[2:10])
	s.Signature = bytes.Clone(raw[10:])
	s.TrustedComment = strings.TrimPrefix(lines[2], trustedPrefix)
	s.GlobalSig = global
	return s, nil
}

// Verify checks sig over msg with pk, including the signature over the trusted comment.
// It returns the trusted comment, which is only trustworthy when err is nil.
func Verify(pk PublicKey, msg []byte, sig Signature) (string, error) {
	if sig.KeyID != pk.KeyID {
		return "", fmt.Errorf("signed with key id %s, but the pinned key is %s", FormatKeyID(sig.KeyID), FormatKeyID(pk.KeyID))
	}
	signed := msg
	switch string(sig.Algorithm[:]) {
	case "ED":
		h := blake2b.Sum512(msg)
		signed = h[:]
	case "Ed":
	default:
		return "", fmt.Errorf("unsupported signature algorithm %q", sig.Algorithm[:])
	}
	if !ed25519.Verify(pk.Key, signed, sig.Signature) {
		return "", errors.New("signature does not match the file")
	}
	if !ed25519.Verify(pk.Key, append(bytes.Clone(sig.Signature), sig.TrustedComment...), sig.GlobalSig) {
		return "", errors.New("trusted comment signature is invalid")
	}
	return sig.TrustedComment, nil
}
