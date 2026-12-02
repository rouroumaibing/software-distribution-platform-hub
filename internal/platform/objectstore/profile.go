// Package objectstore implements the platform-admin switchable artifact object
// store. Connection metadata lives in platform_settings; credentials are
// encrypted at rest with a key held only by the hub process and are never
// returned by the read API.
package objectstore

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"regexp"
	"strings"

	artifactstorage "github.com/rouroumaibing/software-distribution-platform-hub/internal/artifact/storage"
)

const SettingKey = "objectStorage"

var (
	ErrNoCipher      = errors.New("objectstore: ARTIFACT_STORE_ENC_KEY is not configured")
	ErrBadConfig     = errors.New("objectstore: invalid configuration")
	ErrNoCredentials = errors.New("objectstore: credentials are required")
)

var bucketRe = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)

// Config is the administrator-facing view. AccessKey/SecretKey/SessionToken
// are write-only: an empty value on PUT means "keep the stored credential".
type Config struct {
	Profile          string `json:"profile"`
	Driver           string `json:"driver"`
	Endpoint         string `json:"endpoint"`
	Bucket           string `json:"bucket"`
	Region           string `json:"region,omitempty"`
	Secure           bool   `json:"secure"`
	AutoCreateBucket bool   `json:"autoCreateBucket"`
	AccessKey        string `json:"accessKey,omitempty"`
	SecretKey        string `json:"secretKey,omitempty"`
	SessionToken     string `json:"sessionToken,omitempty"`
}

// PublicView is what GET returns — credentials are represented by a boolean.
type PublicView struct {
	Config
	CredentialsSet bool   `json:"credentialsSet"`
	Revision       string `json:"revision"`
}

// Credentials is the decrypted secret material, never persisted in plaintext.
type Credentials struct {
	AccessKey    string
	SecretKey    string
	SessionToken string
}

// Stored is the encrypted at-rest form. Plaintext credential fields must never
// be added here: this struct is serialized straight into platform_settings.
type Stored struct {
	Profile          string `json:"profile"`
	Driver           string `json:"driver"`
	Endpoint         string `json:"endpoint"`
	Bucket           string `json:"bucket"`
	Region           string `json:"region,omitempty"`
	Secure           bool   `json:"secure"`
	AutoCreateBucket bool   `json:"autoCreateBucket"`
	AccessKeyEnc     string `json:"accessKeyEnc,omitempty"`
	SecretKeyEnc     string `json:"secretKeyEnc,omitempty"`
	SessionTokenEnc  string `json:"sessionTokenEnc,omitempty"`
	Revision         string `json:"revision"`
}

// Cipher encrypts credential fields with AES-GCM. The key is derived from the
// hub-only ARTIFACT_STORE_ENC_KEY value, so database dumps cannot reveal AK/SK.
type Cipher struct{ aead cipher.AEAD }

func NewCipher(secret string) (*Cipher, error) {
	if secret == "" {
		return nil, ErrNoCipher
	}
	key := sha256.Sum256([]byte(secret))
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &Cipher{aead: aead}, nil
}

func (c *Cipher) seal(s string) (string, error) {
	if s == "" {
		return "", nil
	}
	nonce := make([]byte, c.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	out := c.aead.Seal(nonce, nonce, []byte(s), nil)
	return base64.StdEncoding.EncodeToString(out), nil
}

func (c *Cipher) open(s string) (string, error) {
	if s == "" {
		return "", nil
	}
	raw, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return "", err
	}
	if len(raw) < c.aead.NonceSize() {
		return "", errors.New("objectstore: credential ciphertext is truncated")
	}
	out, err := c.aead.Open(nil, raw[:c.aead.NonceSize()], raw[c.aead.NonceSize():], nil)
	if err != nil {
		return "", err
	}
	return string(out), nil
}

// Validate rejects unusable profiles before anything is persisted or swapped.
func Validate(c Config) error {
	if strings.TrimSpace(c.Profile) == "" {
		return fmt.Errorf("%w: profile is required", ErrBadConfig)
	}
	if c.Driver != "s3" {
		return fmt.Errorf("%w: driver must be s3 (MinIO and cloud object stores are both S3-compatible)", ErrBadConfig)
	}
	endpoint := strings.TrimSpace(c.Endpoint)
	if endpoint == "" || strings.Contains(endpoint, "://") {
		return fmt.Errorf("%w: endpoint must be host[:port] without scheme", ErrBadConfig)
	}
	if !bucketRe.MatchString(c.Bucket) {
		return fmt.Errorf("%w: invalid bucket name %q", ErrBadConfig, c.Bucket)
	}
	return nil
}

// Encode persists a profile, keeping old ciphertext for credentials the caller
// did not resend. A fresh revision is minted on every write so other hub
// replicas notice the change on their next poll.
func Encode(c Config, prev *Stored, enc *Cipher, revision string) (string, error) {
	if enc == nil {
		return "", ErrNoCipher
	}
	ak, sk, tok := c.AccessKey, c.SecretKey, c.SessionToken
	if prev != nil {
		if ak == "" {
			var err error
			if ak, err = enc.open(prev.AccessKeyEnc); err != nil {
				return "", err
			}
		}
		if sk == "" {
			var err error
			if sk, err = enc.open(prev.SecretKeyEnc); err != nil {
				return "", err
			}
		}
		if tok == "" {
			var err error
			if tok, err = enc.open(prev.SessionTokenEnc); err != nil {
				return "", err
			}
		}
	}
	if ak == "" || sk == "" {
		return "", ErrNoCredentials
	}
	akEnc, err := enc.seal(ak)
	if err != nil {
		return "", err
	}
	skEnc, err := enc.seal(sk)
	if err != nil {
		return "", err
	}
	tokEnc, err := enc.seal(tok)
	if err != nil {
		return "", err
	}
	s := Stored{
		Profile: c.Profile, Driver: c.Driver, Endpoint: c.Endpoint, Bucket: c.Bucket,
		Region: c.Region, Secure: c.Secure, AutoCreateBucket: c.AutoCreateBucket,
		AccessKeyEnc: akEnc, SecretKeyEnc: skEnc, SessionTokenEnc: tokEnc,
		Revision: revision,
	}
	return marshalStored(s)
}

// Decrypt returns the credential material for activation.
func (s Stored) Decrypt(enc *Cipher) (Credentials, error) {
	if enc == nil {
		return Credentials{}, ErrNoCipher
	}
	ak, err := enc.open(s.AccessKeyEnc)
	if err != nil {
		return Credentials{}, err
	}
	sk, err := enc.open(s.SecretKeyEnc)
	if err != nil {
		return Credentials{}, err
	}
	tok, err := enc.open(s.SessionTokenEnc)
	if err != nil {
		return Credentials{}, err
	}
	return Credentials{AccessKey: ak, SecretKey: sk, SessionToken: tok}, nil
}

// Public hides secrets but keeps the connection metadata readable.
func (s Stored) Public() PublicView {
	return PublicView{
		Config: Config{
			Profile: s.Profile, Driver: s.Driver, Endpoint: s.Endpoint, Bucket: s.Bucket,
			Region: s.Region, Secure: s.Secure, AutoCreateBucket: s.AutoCreateBucket,
		},
		CredentialsSet: s.AccessKeyEnc != "" && s.SecretKeyEnc != "",
		Revision:       s.Revision,
	}
}

// Client builds the concrete driver described by a stored profile.
func (s Stored) Client(enc *Cipher) (artifactstorage.Client, error) {
	creds, err := s.Decrypt(enc)
	if err != nil {
		return nil, err
	}
	return artifactstorage.NewS3(artifactstorage.S3Config{
		Endpoint: s.Endpoint, AccessKey: creds.AccessKey, SecretKey: creds.SecretKey,
		SessionToken: creds.SessionToken, Bucket: s.Bucket, Region: s.Region,
		Secure: s.Secure,
	})
}
