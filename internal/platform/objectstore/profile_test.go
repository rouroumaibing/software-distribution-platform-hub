package objectstore

import (
	"errors"
	"strings"
	"testing"

	"gorm.io/gorm"
)

type memoryStore struct {
	values map[string]string
}

func (m *memoryStore) Get(key string) (string, error) {
	v, ok := m.values[key]
	if !ok {
		return "", gorm.ErrRecordNotFound
	}
	return v, nil
}

func (m *memoryStore) Put(key, value string) error {
	m.values[key] = value
	return nil
}

func testCipher(t *testing.T) *Cipher {
	t.Helper()
	c, err := NewCipher("unit-test-encryption-key")
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestEncodeKeepsCredentialsWhenNotResent(t *testing.T) {
	c := testCipher(t)
	in := Config{
		Profile: "minio", Driver: "s3", Endpoint: "minio:9000", Bucket: "sdp-artifacts",
		AccessKey: "ak-old", SecretKey: "sk-old", AutoCreateBucket: true,
	}
	raw, err := Encode(in, nil, c, "rev-1")
	if err != nil {
		t.Fatal(err)
	}
	prev, err := Unmarshal(raw)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(raw, "ak-old") || strings.Contains(raw, "sk-old") {
		t.Fatalf("plaintext credential leaked into stored JSON: %s", raw)
	}
	in.AccessKey, in.SecretKey = "", ""
	in.Endpoint = "obs.example.com:443"
	raw2, err := Encode(in, &prev, c, "rev-2")
	if err != nil {
		t.Fatal(err)
	}
	next, err := Unmarshal(raw2)
	if err != nil {
		t.Fatal(err)
	}
	if next.Endpoint != "obs.example.com:443" || next.Revision != "rev-2" {
		t.Fatalf("metadata not updated: %+v", next)
	}
	creds, err := next.Decrypt(c)
	if err != nil {
		t.Fatal(err)
	}
	if creds.AccessKey != "ak-old" || creds.SecretKey != "sk-old" {
		t.Fatalf("credentials were not retained: %+v", creds)
	}
}

func TestValidateRejectsInvalidProfiles(t *testing.T) {
	valid := Config{Profile: "minio", Driver: "s3", Endpoint: "minio:9000", Bucket: "sdp-artifacts"}
	if err := Validate(valid); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}
	cases := []Config{
		valid,
		{Profile: "minio", Driver: "local", Endpoint: "minio:9000", Bucket: "sdp-artifacts"},
		{Profile: "minio", Driver: "s3", Endpoint: "https://minio:9000", Bucket: "sdp-artifacts"}, // allow-hardcode: invalid scheme fixture
		{Profile: "minio", Driver: "s3", Endpoint: "minio:9000", Bucket: "INVALID"},
	}
	wantErr := []bool{false, true, true, true}
	for i, in := range cases {
		err := Validate(in)
		if wantErr[i] && err == nil {
			t.Fatalf("case %d: expected error", i)
		}
		if !wantErr[i] && err != nil {
			t.Fatalf("case %d: unexpected error %v", i, err)
		}
	}
}

func TestLoadMissingSettingIsNotError(t *testing.T) {
	store := &memoryStore{values: map[string]string{}}
	_, found, err := Load(store)
	if err != nil || found {
		t.Fatalf("missing setting: found=%v err=%v", found, err)
	}
	if err := Save(store, `{"profile":"minio"}`); err != nil {
		t.Fatal(err)
	}
	s, found, err := Load(store)
	if err != nil || !found || s.Profile != "minio" {
		t.Fatalf("saved setting: found=%v profile=%q err=%v", found, s.Profile, err)
	}
}

func TestNewCipherRequiresKey(t *testing.T) {
	if _, err := NewCipher(""); !errors.Is(err, ErrNoCipher) {
		t.Fatalf("expected ErrNoCipher, got %v", err)
	}
}
