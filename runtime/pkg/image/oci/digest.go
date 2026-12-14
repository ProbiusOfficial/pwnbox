// Package oci provides minimal OCI image-spec and digest types to avoid external deps.
package oci

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"hash"
	"io"
	"strings"
)

// Digest is a content hash in "algorithm:hex" form (typically sha256).
type Digest string

// Algorithm names the digest algorithm prefix.
type Algorithm string

func (a Algorithm) String() string { return string(a) }

// Parse validates and returns a Digest.
func Parse(s string) (Digest, error) {
	d := Digest(s)
	if err := d.validate(); err != nil {
		return "", err
	}
	return d, nil
}

// Validate checks that d is a canonical sha256 digest safe for URL and path use.
func (d Digest) Validate() error {
	return d.validate()
}

func (d Digest) validate() error {
	algo, hexstr, ok := d.split()
	if !ok || algo != "sha256" || len(hexstr) != 64 {
		return fmt.Errorf("invalid digest: %s", d)
	}
	for _, c := range hexstr {
		switch {
		case c >= '0' && c <= '9', c >= 'a' && c <= 'f':
		default:
			return fmt.Errorf("invalid digest: %s", d)
		}
	}
	return nil
}

func (d Digest) split() (algo, hexstr string, ok bool) {
	s := string(d)
	i := strings.IndexByte(s, ':')
	if i <= 0 {
		return "", "", false
	}
	return s[:i], s[i+1:], true
}

// String returns the canonical digest string.
func (d Digest) String() string { return string(d) }

// Algorithm returns the digest algorithm portion.
func (d Digest) Algorithm() Algorithm {
	algo, _, ok := d.split()
	if !ok {
		return ""
	}
	return Algorithm(algo)
}

// Hex returns the hex portion without algorithm prefix.
func (d Digest) Hex() string {
	_, h, ok := d.split()
	if !ok {
		return ""
	}
	return h
}

// FromBytes computes a sha256 digest for data.
func FromBytes(b []byte) Digest {
	sum := sha256.Sum256(b)
	return Digest("sha256:" + hex.EncodeToString(sum[:]))
}

// FromString is only used in tests / invalid refs.
func FromString(s string) Digest { return Digest(s) }

// Verifier returns a writer that checks streamed content against this digest (sha256 only).
func (d Digest) Verifier() Verifier {
	return &sha256Verifier{want: d, h: sha256.New()}
}

// Verifier verifies streamed bytes against a digest.
type Verifier interface {
	io.Writer
	Verified() bool
}

type sha256Verifier struct {
	want Digest
	h    hash.Hash
}

func (v *sha256Verifier) Write(p []byte) (int, error) { return v.h.Write(p) }

func (v *sha256Verifier) Verified() bool {
	sum := v.h.Sum(nil)
	got := Digest("sha256:" + hex.EncodeToString(sum))
	return got == v.want
}
