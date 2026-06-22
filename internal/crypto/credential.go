// Package crypto provides the gateway's symmetric-encryption helper for
// upstream credentials (Phase 15 — Upstream Auth).
//
// Per-repo upstream tokens (e.g. an HTTPS PAT for the real Git host) must be
// stored encrypted at rest in repos.upstream_credential. This package derives a
// single global 256-bit credential key from the gateway's LETHE_SECRET master
// via HKDF-SHA256 (mirroring internal/engine/secret.go), then wraps stdlib
// AES-256-GCM for authenticated encryption.
//
// Design (D-03/D-04):
//   - No new operator env var: the key derives from the existing LETHE_SECRET.
//   - The credential key is GLOBAL (info string is fixed, not per-tenant) — the
//     ciphertext lives beside its repo row and is decrypted only inside the
//     gateway at clone/push time.
//   - Encrypt returns nonce-prefixed ciphertext; Decrypt authenticates it via
//     GCM and rejects any tampering with an error (never forged plaintext).
//
// Security: the derived key and the plaintext credential are key material.
// NEVER log them, never include them in an error message, never persist the
// plaintext — only the AES-256-GCM ciphertext crosses to disk.
package crypto

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"fmt"
)

// credentialSalt is the fixed, non-secret HKDF salt for credential-key
// derivation. Per RFC 5869 the salt need not be secret; a fixed application-
// scoped salt domain-separates this key from engine.DeriveTenantSecret's use of
// the same master. The "-v1" suffix reserves room to rotate the scheme without
// colliding with already-minted ciphertext.
var credentialSalt = []byte("lethe-upstream-credential-v1")

// credentialKeyLength is the derived key length in bytes (256-bit, AES-256).
const credentialKeyLength = 32

// credentialInfo is the fixed HKDF-Expand info string. It is NOT per-tenant:
// the credential key is global, derived once from the master.
const credentialInfo = "upstream-credential-v1"

// DeriveCredentialKey derives the deterministic 32-byte AES-256 credential key
// from the master secret using HKDF-SHA256 (RFC 5869, crypto/hkdf, Go 1.24+).
//
// Properties:
//   - Deterministic: the same master always yields the same 32 bytes — required
//     so a stored credential decrypts across gateway restarts.
//   - Fail-fast: an empty master is rejected (mirrors engine.DeriveTenantSecret).
//
// Security: the returned key is secret material — never log it, never put it in
// an error message, never persist it.
func DeriveCredentialKey(master []byte) ([]byte, error) {
	if len(master) == 0 {
		return nil, fmt.Errorf("crypto: master secret must not be empty")
	}
	key, err := hkdf.Key(sha256.New, master, credentialSalt, credentialInfo, credentialKeyLength)
	if err != nil {
		return nil, fmt.Errorf("crypto: derive credential key: %w", err)
	}
	return key, nil
}

// Encrypt seals plaintext under key with AES-256-GCM and returns the
// nonce-prefixed ciphertext (nonce || ciphertext || tag). A fresh random nonce
// is drawn per call, so two encryptions of the same plaintext differ.
//
// The plaintext is the secret upstream credential — it is never logged and
// never appears in an error message.
func Encrypt(key, plaintext []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("crypto: new cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("crypto: new gcm: %w", err)
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, fmt.Errorf("crypto: read nonce: %w", err)
	}
	// Seal appends the ciphertext+tag to the nonce prefix.
	return gcm.Seal(nonce, nonce, plaintext, nil), nil
}

// Decrypt opens nonce-prefixed AES-256-GCM ciphertext produced by Encrypt.
// A tampered or truncated input fails the GCM authentication tag and returns an
// error (never forged plaintext, never a panic).
func Decrypt(key, ciphertext []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("crypto: new cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("crypto: new gcm: %w", err)
	}
	if len(ciphertext) < gcm.NonceSize() {
		return nil, fmt.Errorf("crypto: ciphertext too short")
	}
	nonce, ct := ciphertext[:gcm.NonceSize()], ciphertext[gcm.NonceSize():]
	plaintext, err := gcm.Open(nil, nonce, ct, nil)
	if err != nil {
		return nil, fmt.Errorf("crypto: decrypt credential: %w", err)
	}
	return plaintext, nil
}
