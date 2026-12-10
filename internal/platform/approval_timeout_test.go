package platform

import (
	"testing"
	"time"

	"gorm.io/gorm"
)

type fakeSettingStore struct {
	values map[string]string
	getErr error
}

func (f *fakeSettingStore) Get(key string) (string, error) {
	if f.getErr != nil {
		return "", f.getErr
	}
	v, ok := f.values[key]
	if !ok {
		return "", gorm.ErrRecordNotFound
	}
	return v, nil
}

func (f *fakeSettingStore) Put(key, value string) error {
	if f.values == nil {
		f.values = map[string]string{}
	}
	f.values[key] = value
	return nil
}

func TestLoadAgentOpApprovalTimeout_DefaultWhenUnset(t *testing.T) {
	store := &fakeSettingStore{}
	d, err := LoadAgentOpApprovalTimeout(store)
	if err != nil || d != DefaultAgentOpApprovalTimeout {
		t.Fatalf("unset: got (%v, %v), want (%v, nil)", d, err, DefaultAgentOpApprovalTimeout)
	}
}

func TestLoadAgentOpApprovalTimeout_FailOpenOnStoreError(t *testing.T) {
	store := &fakeSettingStore{getErr: gorm.ErrInvalidDB}
	d, err := LoadAgentOpApprovalTimeout(store)
	if err == nil || d != DefaultAgentOpApprovalTimeout {
		t.Fatalf("store error: got (%v, %v), want (default, err)", d, err)
	}
}

func TestLoadAgentOpApprovalTimeout_FailOpenOnCorruptJSON(t *testing.T) {
	store := &fakeSettingStore{values: map[string]string{
		"agent_op_approval_timeout": "not-json",
	}}
	d, err := LoadAgentOpApprovalTimeout(store)
	if err == nil || d != DefaultAgentOpApprovalTimeout {
		t.Fatalf("corrupt: got (%v, %v), want (default, err)", d, err)
	}
}

func TestLoadAgentOpApprovalTimeout_ClampsOutOfBounds(t *testing.T) {
	for raw, want := range map[string]time.Duration{
		`{"timeoutSeconds":1}`:       MinAgentOpApprovalTimeout,
		`{"timeoutSeconds":9999999}`: MaxAgentOpApprovalTimeout,
		`{"timeoutSeconds":7200}`:    2 * time.Hour,
	} {
		store := &fakeSettingStore{values: map[string]string{"agent_op_approval_timeout": raw}}
		d, err := LoadAgentOpApprovalTimeout(store)
		if err != nil || d != want {
			t.Fatalf("%s: got (%v, %v), want (%v, nil)", raw, d, err, want)
		}
	}
}

func TestSaveAgentOpApprovalTimeout_RejectsOutOfBounds(t *testing.T) {
	store := &fakeSettingStore{}
	if err := SaveAgentOpApprovalTimeout(store, AgentOpApprovalTimeout{TimeoutSeconds: 1}); err == nil {
		t.Fatal("below min: want error")
	}
	if err := SaveAgentOpApprovalTimeout(store, AgentOpApprovalTimeout{TimeoutSeconds: 0}); err == nil {
		t.Fatal("zero: want error")
	}
	if err := SaveAgentOpApprovalTimeout(store, AgentOpApprovalTimeout{TimeoutSeconds: int(MaxAgentOpApprovalTimeout/time.Second) + 1}); err == nil {
		t.Fatal("above max: want error")
	}
	if err := SaveAgentOpApprovalTimeout(store, AgentOpApprovalTimeout{TimeoutSeconds: 3600}); err != nil {
		t.Fatalf("valid 1h: %v", err)
	}
	d, err := LoadAgentOpApprovalTimeout(store)
	if err != nil || d != time.Hour {
		t.Fatalf("round-trip: got (%v, %v), want (1h, nil)", d, err)
	}
}
